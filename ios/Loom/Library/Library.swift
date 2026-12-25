import SwiftUI

enum LibraryScope: Hashable {
    case all, starred, duplicates, collection(Int64)

    var collectionID: Int64? {
        guard case let .collection(id) = self else { return nil }
        return id
    }
}

enum SortOrder: String, CaseIterable {
    case relevance, recent, oldest, title

    var label: String {
        switch self {
        case .relevance: "Relevance"
        case .recent: "Newest first"
        case .oldest: "Oldest first"
        case .title: "Title"
        }
    }
}

struct DocumentFilter: Hashable {
    let scope: LibraryScope
    let query: String
    let order: SortOrder
    let ids: [Int64]?
}

@MainActor @Observable
final class Library {
    private static let starsPrefix = "stars."
    let id: UUID
    let api: LoomAPI
    let readerCache = ReaderCache()

    var path: [Int64] = []
    var duplicateUploadID: Int64?
    var editingPages = false
    private(set) var scope: LibraryScope = .all
    private(set) var stars: Set<Int64>
    private(set) var collections: [LoomCollection]
    private(set) var collectionError: String?
    private(set) var documents: [LoomDocument] = []
    private(set) var total = 0
    private(set) var duplicateTotal = 0
    private(set) var nextOffset = 0
    private(set) var loaded: DocumentFilter?
    private(set) var loading = false
    private(set) var failure: String?
    private(set) var incompleteIndex = false
    private(set) var revision = 0
    @ObservationIgnored private var requestNumber = 0
    @ObservationIgnored private var collectionRequest = 0
    @ObservationIgnored private var startTime: ContinuousClock.Instant?

    var sort: SortOrder = .recent
    var searchText = "" {
        didSet {
            let new = searchText.trimmingCharacters(in: .whitespacesAndNewlines)
            guard new != oldValue.trimmingCharacters(in: .whitespacesAndNewlines) else { return }
            sort = new.isEmpty ? .recent : .relevance
            startTime = new.isEmpty ? nil : .now
        }
    }

    init(id: UUID, api: LoomAPI, collections: [LoomCollection] = []) {
        self.id = id
        self.api = api
        self.collections = collections
        let saved = UserDefaults.standard.array(forKey: Self.starsPrefix + id.uuidString) as? [NSNumber] ?? []
        stars = Set(saved.map(\.int64Value))
    }

    var currentCollection: LoomCollection? {
        collections.first { $0.id == scope.collectionID }
    }

    var title: String {
        switch scope {
        case .all: "Documents"
        case .starred: "Starred"
        case .duplicates: "Duplicates"
        case .collection: currentCollection?.name ?? "Collection"
        }
    }

    var filter: DocumentFilter {
        DocumentFilter(
            scope: scope, query: searchText.trimmingCharacters(in: .whitespacesAndNewlines),
            order: sort, ids: scope == .starred ? stars.sorted() : nil
        )
    }

    var shouldRefresh: Bool {
        collections.contains { $0.pending > 0 }
            || documents.contains { $0.status == "processing" || $0.processingStage != nil }
    }

    func select(_ location: LibraryScope) {
        path = []
        scope = location
        searchText = ""
        sort = .recent
    }

    func toggleStar(_ documentID: Int64) {
        if !stars.insert(documentID).inserted { stars.remove(documentID) }
        UserDefaults.standard.set(Array(stars), forKey: Self.starsPrefix + id.uuidString)
    }

    func releaseCaches() {
        readerCache.clear()
    }

    static func clearAllStars() {
        let defaults = UserDefaults.standard
        for key in defaults.dictionaryRepresentation().keys where key.hasPrefix(starsPrefix) {
            guard UUID(uuidString: String(key.dropFirst(starsPrefix.count))) != nil else { continue }
            defaults.removeObject(forKey: key)
        }
    }

    func clearLocalData() {
        stars.removeAll()
        releaseCaches()
    }

    func invalidate() {
        revision += 1
    }

    func remove(_ documentID: Int64) {
        discard([documentID])
        path = []
        invalidate()
    }

    func didMerge(_ mergedID: Int64, deleted: [MergeSource]) {
        discard(Set(deleted.map(\.id)))
        select(.all)
        path = [mergedID]
        invalidate()
    }

    private func discard(_ deleted: Set<Int64>) {
        guard !deleted.isEmpty else { return }
        for id in deleted { readerCache.remove(id) }
        requestNumber += 1
        loading = false
        if !stars.isDisjoint(with: deleted) {
            stars.subtract(deleted)
            UserDefaults.standard.set(Array(stars), forKey: Self.starsPrefix + id.uuidString)
        }
        if let duplicateUploadID, deleted.contains(duplicateUploadID) { self.duplicateUploadID = nil }
        let loadedCount = documents.count
        documents.removeAll { deleted.contains($0.id) }
        let removedCount = loadedCount - documents.count
        total = max(0, total - removedCount)
        nextOffset = max(0, nextOffset - removedCount)
    }

    func updateCollections() async {
        collectionRequest += 1
        let current = collectionRequest
        do {
            let values = try await api.listCollections()
            guard current == collectionRequest, !Task.isCancelled else { return }
            collectionError = nil
            collections = values
            if scope.collectionID != nil && currentCollection == nil {
                // A collection may have been removed on another device.
                // Keep the open document in place until the edit finishes.
                if editingPages { scope = .all } else { select(.all) }
            }
        } catch {
            guard current == collectionRequest, !Task.isCancelled else { return }
            if (error as? LoomAPIError) == .unauthorized { releaseCaches() }
            collectionError = error.localizedDescription
        }
    }

    /// Superseded queries and scroll requests must never append to another result set.
    func load(more: Bool = false, debounce: Bool = false) async {
        let filters = filter
        if more && (loading || loaded != filters || nextOffset >= total) { return }
        let offset = more ? nextOffset : 0
        requestNumber += 1
        let current = requestNumber
        loading = true
        failure = nil
        defer {
            if current == requestNumber { loading = false }
        }
        if loaded != filters {
            documents = []
            total = 0
            nextOffset = 0
            incompleteIndex = false
            loaded = nil
        }
        do {
            if debounce && !filters.query.isEmpty && startTime != nil {
                try await Task.sleep(for: .milliseconds(240))
            }
            try Task.checkCancellation()
            let response = try await api.listDocuments(
                q: filters.query, collection: filters.scope.collectionID, ids: filters.ids,
                sort: filters.order.rawValue, offset: offset, limit: 40,
                duplicates: filters.scope == .duplicates
            )
            guard current == requestNumber, filters == filter, !Task.isCancelled else { return }
            readerCache.validate(response.documents)
            duplicateTotal = response.duplicateTotal ?? 0
            if scope == .duplicates && duplicateTotal == 0 {
                // A deletion or page edit resolved the last match. Reload the library
                // without replacing a reader or draft still on the navigation stack.
                scope = .all
                return
            }
            if more {
                var existing = Set(documents.map(\.id))
                documents += response.documents.filter { existing.insert($0.id).inserted }
            } else {
                documents = response.documents
            }
            loaded = filters
            total = response.total
            nextOffset = response.documents.isEmpty ? total : offset + response.documents.count
            incompleteIndex = response.indexedChunks < response.totalChunks
            if !more, let started = startTime {
                startTime = nil
                let elapsed = started.duration(to: .now).components
                let ms = Double(elapsed.seconds) * 1000 + Double(elapsed.attoseconds) / 1e15
                Task { [api] in try? await api.recordSearchLatency(durationMs: ms) }
            }
        } catch {
            guard current == requestNumber, filters == filter, !Task.isCancelled else { return }
            if (error as? LoomAPIError) == .unauthorized { releaseCaches() }
            failure = error.localizedDescription
            startTime = nil
        }
    }

    func refresh() async {
        async let categories: Void = updateCollections()
        await load()
        await categories
    }
}
