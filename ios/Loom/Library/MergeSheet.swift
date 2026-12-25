import SwiftUI

extension LoomDocument {
    var canMerge: Bool {
        original && status == "ready" && processingStage != "ocr" && revision?.isEmpty == false
            && ["application/pdf", "image/png", "image/jpeg"].contains(mime)
    }
}

struct MergeSheet: View {
    @Environment(Library.self) private var library
    @Environment(\.dismiss) private var dismiss
    @Environment(\.scenePhase) private var phase
    private let onMerged: (Int64, [MergeSource]) -> Void
    private let limit = 100
    @State private var order: [LoomDocument] = []
    @State private var expanded = true
    @State private var search = ""
    @State private var documents: [LoomDocument] = []
    @State private var nextOffset: Int?
    @State private var generation = 0
    @State private var loading = false
    @State private var loadError: String?
    @State private var deleteSources = true
    @State private var merging = false
    @State private var mergeError: String?
    @State private var stale: Set<Int64> = []
    @State private var attempt: (sources: [MergeSource], deleteSources: Bool, key: String)?

    init(initial: LoomDocument? = nil, onMerged: @escaping (Int64, [MergeSource]) -> Void) {
        self.onMerged = onMerged
        if let initial, initial.canMerge { _order = State(initialValue: [initial]) }
    }

    private var query: String { search.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var ready: Bool { (2...limit).contains(order.count) && stale.isEmpty && !merging }
    private var pending: [Int64] {
        guard phase == .active else { return [] }
        return Array(documents.lazy.filter { $0.processingLabel != nil }.prefix(limit).map(\.id))
    }

    var body: some View {
        NavigationStack {
            List {
                if !order.isEmpty { selectedDocuments }
                Section {
                    ForEach(documents) { doc in source(doc) }
                    if let loadError {
                        Text(loadError).foregroundStyle(.secondary)
                        Button("Try Again") { Task { await load() } }
                    } else if let nextOffset {
                        ProgressView().frame(maxWidth: .infinity)
                            .task(id: nextOffset) { await load(offset: nextOffset) }
                    } else if loading {
                        ProgressView().frame(maxWidth: .infinity)
                    } else if documents.isEmpty {
                        Text("No documents found.").foregroundStyle(.secondary)
                    }
                } header: {
                    Text(order.count == limit ? "100 document limit" : "Documents")
                }
            }
            .disabled(merging)
            .safeAreaInset(edge: .bottom, spacing: 0) {
                VStack(alignment: .leading, spacing: 5) {
                    Toggle("Delete Source Documents", isOn: $deleteSources)
                        .disabled(merging)
                        .accessibilityIdentifier("merge.deleteSources")
                    Text(deleteSources
                         ? "Removes the selected documents and their originals after merging."
                         : "Keeps the selected documents alongside the new PDF.")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
                .padding(.horizontal, 20)
                .padding(.vertical, 12)
                .background(.regularMaterial)
                .overlay(alignment: .top) { Divider() }
            }
            .scrollDismissesKeyboard(.immediately)
            .refreshable { await load() }
            .searchable(text: $search, placement: .navigationBarDrawer(displayMode: .always),
                        prompt: "Search documents")
            .task(id: query) { await load(debounce: true) }
            .task(id: pending) { await watch(pending) }
            .navigationTitle("Merge Documents")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                        .disabled(merging)
                        .accessibilityIdentifier("merge.cancel")
                }
                ToolbarItem(placement: .confirmationAction) {
                    if merging {
                        ProgressView().accessibilityLabel("Merging documents")
                    } else {
                        Button("Merge") { merge() }
                            .disabled(!ready)
                            .accessibilityIdentifier("merge.submit")
                    }
                }
            }
        }
        .interactiveDismissDisabled(merging)
        .alert("Couldn’t merge documents", isPresented: Binding(
            get: { mergeError != nil }, set: { if !$0 { mergeError = nil } }
        )) {
            Button("OK", role: .cancel) {}
        } message: { Text(mergeError ?? "") }
    }

    private var selectedDocuments: some View {
        Section {
            if expanded {
                ForEach(Array(order.enumerated()), id: \.element.id) { index, doc in
                    HStack(spacing: 0) {
                        Text("\(index + 1)").monospacedDigit().foregroundStyle(.secondary).padding(.trailing, 8)
                        title(doc, caption: stale.contains(doc.id) ? "Select again" : doc.format)
                        moveButton(doc, up: true).disabled(index == 0)
                        moveButton(doc, up: false).disabled(index + 1 == order.count)
                        Button(role: .destructive) {
                            remove(doc)
                        } label: {
                            Image(systemName: "minus.circle").frame(width: 44, height: 44).contentShape(Rectangle())
                        }
                        .accessibilityLabel("Remove \(doc.displayTitle)")
                        .accessibilityIdentifier("merge.remove.\(doc.id)")
                    }
                    .buttonStyle(.borderless)
                }
                .onMove { order.move(fromOffsets: $0, toOffset: $1) }
            }
        } header: {
            Button {
                withAnimation { expanded.toggle() }
            } label: {
                HStack {
                    Text("Merge order (\(order.count))")
                    Spacer()
                    Image(systemName: expanded ? "chevron.up" : "chevron.down")
                }
            }
            .accessibilityIdentifier("merge.order")
        }
    }

    private func moveButton(_ doc: LoomDocument, up: Bool) -> some View {
        let direction = up ? "up" : "down"
        return Button {
            guard let index = order.firstIndex(where: { $0.id == doc.id }) else { return }
            let target = index + (up ? -1 : 1)
            if order.indices.contains(target) { withAnimation { order.swapAt(index, target) } }
        } label: {
            Image(systemName: "chevron.\(direction)").frame(width: 44, height: 44).contentShape(Rectangle())
        }
        .accessibilityLabel("Move \(doc.displayTitle) \(direction)")
        .accessibilityIdentifier("merge.\(direction).\(doc.id)")
    }

    private func source(_ doc: LoomDocument) -> some View {
        let selected = order.contains { $0.id == doc.id }
        let caption = doc.processingLabel ?? (doc.canMerge ? doc.shortDescription : "Unavailable")
        return Button {
            if order.contains(where: { $0.id == doc.id }) { remove(doc) }
            else if doc.canMerge && order.count < limit { order.append(doc) }
        } label: {
            HStack {
                Image(systemName: selected ? "checkmark.circle.fill" : "circle")
                    .foregroundStyle(selected ? Color.accentColor : Color.secondary)
                    .accessibilityHidden(true)
                title(doc, caption: caption)
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(!selected && (!doc.canMerge || order.count == limit))
        .accessibilityAddTraits(selected ? .isSelected : [])
        .accessibilityIdentifier("merge.source.\(doc.id)")
    }

    private func title(_ doc: LoomDocument, caption: String) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(doc.displayTitle).lineLimit(2)
            Text(caption).font(.caption).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func remove(_ doc: LoomDocument) {
        order.removeAll { $0.id == doc.id }
        stale.remove(doc.id)
    }

    // The picker searches the whole library without changing the underlying view.
    private func load(offset: Int = 0, debounce: Bool = false) async {
        guard offset == 0 || (offset == nextOffset && !loading) else { return }
        let term = query
        generation += 1
        let request = generation
        if offset == 0 {
            documents = []
            nextOffset = nil
        }
        loading = true
        loadError = nil
        defer { if request == generation { loading = false } }
        do {
            if debounce && !term.isEmpty { try await Task.sleep(for: .milliseconds(220)) }
            let page = try await library.api.listDocuments(
                q: term, semantic: false, collection: nil, ids: nil, sort: "recent", offset: offset, limit: 40
            )
            guard request == generation, query == term, !Task.isCancelled else { return }
            var known = Set(documents.map(\.id))
            documents += page.documents.filter { known.insert($0.id).inserted }
            let next = offset + page.documents.count
            nextOffset = next < page.total && next > offset ? next : nil
        } catch {
            if request == generation && !Task.isCancelled { loadError = error.localizedDescription }
        }
    }

    private func fetch(_ ids: [Int64]) async throws -> [Int64: LoomDocument] {
        let page = try await library.api.fetchDocumentPage(
            collection: nil, ids: ids.map(String.init).joined(separator: ","), limit: limit
        )
        return Dictionary(page.documents.map { ($0.id, $0) }, uniquingKeysWith: { _, latest in latest })
    }

    // Poll only the processing summaries. As sources become ready, the task
    // restarts with the shorter list and stops when there is nothing pending.
    private func watch(_ ids: [Int64]) async {
        guard !ids.isEmpty else { return }
        let watched = Set(ids)
        do {
            while !Task.isCancelled {
                try await Task.sleep(for: .seconds(3))
                let current = try await fetch(ids)
                try Task.checkCancellation()
                documents = documents.compactMap { watched.contains($0.id) ? current[$0.id] : $0 }
            }
        } catch {
            if !Task.isCancelled { loadError = error.localizedDescription }
        }
    }

    private func merge() {
        guard ready else { return }
        let sources = order.compactMap { doc in
            doc.revision.map { MergeSource(id: doc.id, revision: $0) }
        }
        guard sources.count == order.count else { return }
        let deleting = deleteSources
        let key: String
        if let attempt, attempt.sources == sources, attempt.deleteSources == deleting {
            key = attempt.key
        } else {
            key = UUID().uuidString
            attempt = (sources, deleting, key)
        }
        merging = true
        Task {
            defer { merging = false }
            do {
                let result = try await library.api.mergeDocuments(
                    sources: sources, deleteSources: deleting, idempotencyKey: key
                )
                library.readerCache.store(result)
                onMerged(result.id, deleting ? sources : [])
                dismiss()
            } catch let LoomAPIError.requestFailed(status, detail) where status == 404 || status == 409 {
                // Never silently replace a chosen revision with a newer document.
                if let current = try? await fetch(order.map(\.id)) {
                    stale = Set(order.filter {
                        current[$0.id]?.canMerge != true || current[$0.id]?.revision != $0.revision
                    }.map(\.id))
                }
                expanded = true
                mergeError = stale.isEmpty
                    ? detail ?? "Try again."
                    : "Some documents changed. Remove them and select them again."
                await load()
            } catch {
                mergeError = error.localizedDescription
            }
        }
    }
}
