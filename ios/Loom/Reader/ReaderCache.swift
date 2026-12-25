import Foundation
import Observation

/// One cache per signed-in library. The source bytes for PDFKit can differ
/// from either export. Thumbnails have their own independent budget.
@MainActor
final class ReaderCache {
    let thumbnails = ThumbnailCache()

    private struct Entry {
        let revision: String?
        var detail: LoomDocumentDetail?
        var detailCost = 0
        var verified: ContinuousClock.Instant = .now
        var source: Data?
        var cost: Int { detailCost + (source?.count ?? 0) }
    }

    private let byteLimit = 64 * 1024 * 1024
    private let countLimit: Int
    private var entries: [Int64: Entry] = [:]
    // At most 16 keys. A background list refresh must never promote them.
    private var oldestFirst: [Int64] = []

    // An in-flight request may finish after a purge, deletion or mutation.
    private(set) var generation = 0

    init() {
        #if DEBUG && targetEnvironment(simulator)
        countLimit = ReaderCacheProbe.active == nil ? 16 : 2
        #else
        countLimit = 16
        #endif
    }

    func detail(_ id: Int64) -> LoomDocumentDetail? {
        guard let entry = entries[id], let detail = entry.detail,
              entry.verified.duration(to: .now) < .seconds(300) else { return nil }
        touch(id)
        return detail
    }

    func source(_ id: Int64, revision: String?) -> Data? {
        guard let revision, let entry = entries[id], entry.revision == revision,
              let data = entry.source else { return nil }
        touch(id)
        return data
    }

    func store(_ document: LoomDocumentDetail) {
        thumbnails.remove(document.id, keeping: document.original ? document.revision : nil)
        var entry = Entry(revision: document.revision)
        // Older servers lack the separate OCR validator. Reopen those via
        // GET and keep using their revisioned file if it hasn't changed.
        if document.detailRevision != nil, document.status == "ready", document.processingStage == nil {
            let cost = document.cacheCost
            if cost <= byteLimit {
                entry.detail = document
                entry.detailCost = cost
            }
        }
        if document.original, let revision = document.revision, let old = entries[document.id],
           old.revision == revision, let source = old.source, entry.detailCost + source.count <= byteLimit {
            entry.source = source
        }
        insert(entry, for: document.id)
    }

    func store(_ source: Data, id: Int64, revision: String?) {
        guard let revision, !source.isEmpty else { return }
        var entry = entries[id] ?? Entry(revision: revision)
        // Oversized files are still readable and leave room for their OCR.
        guard entry.revision == revision, entry.detailCost + source.count <= byteLimit else { return }
        entry.source = source
        insert(entry, for: id)
    }

    func validate(_ summaries: [LoomDocument]) {
        for row in summaries {
            thumbnails.remove(row.id, keeping: row.original ? row.revision : nil)
            guard let entry = entries[row.id] else { continue }
            if entry.revision != row.revision || (!row.original && entry.source != nil) {
                generation += 1
                discard(row.id)
            } else if let detail = entry.detail {
                if detail.detailRevision == row.detailRevision, row.status == "ready", row.processingStage == nil {
                    entries[row.id]?.verified = .now
                } else {
                    invalidateDetail(row.id)
                }
            }
        }
    }

    func invalidateDetail(_ id: Int64) {
        generation += 1
        if entries[id]?.source == nil {
            discard(id)
        } else {
            entries[id]?.detail = nil
            entries[id]?.detailCost = 0
        }
    }

    func remove(_ id: Int64) {
        generation += 1
        thumbnails.remove(id)
        discard(id)
    }

    func clear() {
        generation += 1
        thumbnails.clear()
        entries.removeAll()
        oldestFirst.removeAll()
    }

    private func insert(_ entry: Entry, for id: Int64) {
        discard(id)
        guard entry.cost > 0 else { return }
        var total = entries.values.reduce(entry.cost) { $0 + $1.cost }
        while entries.count >= countLimit || total > byteLimit {
            guard let oldest = oldestFirst.first, let victim = entries[oldest] else { return }
            total -= victim.cost
            discard(oldest)
        }
        entries[id] = entry
        oldestFirst.append(id)
    }

    private func discard(_ id: Int64) {
        entries[id] = nil
        oldestFirst.removeAll { $0 == id }
    }

    private func touch(_ id: Int64) {
        oldestFirst.removeAll { $0 == id }
        oldestFirst.append(id)
    }
}

private extension LoomDocumentDetail {
    // Estimate the retained payload without re-encoding long transcripts.
    var cacheCost: Int {
        var bytes = MemoryLayout<Self>.stride + content.utf8.count + snippet.utf8.count
        bytes += title.utf8.count + collectionIds.count * MemoryLayout<Int64>.stride
        bytes += (pageRanges?.count ?? 0) * MemoryLayout<OcrPageRange>.stride
        bytes += (pageCorrections?.count ?? 0) * MemoryLayout<PageCorrection>.stride
        for image in images { bytes += MemoryLayout<DocumentImage>.stride + image.src.utf8.count }
        for match in duplicateMatches ?? [] { bytes += MemoryLayout<DuplicateMatch>.stride + match.title.utf8.count }
        return bytes
    }
}

#if DEBUG && targetEnvironment(simulator)
/// Count actual requests to the disposable UI test library without storing
/// identifiers, URLs or tokens. An A B A C sequence exercises a two-entry LRU.
@MainActor @Observable
final class ReaderCacheProbe {
    static let active = ProcessInfo.processInfo.environment["LOOM_TEST_READER_CACHE"] == "1" ? ReaderCacheProbe() : nil
    private var details = 0
    private var files = 0
    private var renderedPage = false
    private var reusedPage = false
    private var loadedCover = false
    private var reusedCover = false
    var identifier: String { "reader.requests.\(details).\(files)" }

    var thumbnailIdentifier: String {
        let page = reusedPage ? "reused" : (renderedPage ? "rendered" : "pending")
        let cover = reusedCover ? "reused" : (loadedCover ? "loaded" : "pending")
        return "reader.thumbnails.page.\(page).cover.\(cover)"
    }

    func thumbnailHit(_ kind: ThumbnailKey.Kind) {
        switch kind {
        case .cover: reusedCover = true
        case .page: reusedPage = true
        }
    }

    func thumbnailStored(_ kind: ThumbnailKey.Kind) {
        switch kind {
        case .cover: loadedCover = true
        case .page: renderedPage = true
        }
    }

    func record(path: String) {
        let parts = path.split(separator: "/")
        guard parts.starts(with: ["api", "v1", "documents"]), parts.count >= 4,
              Int64(parts[3]) != nil else { return }
        if parts.count == 4 { details += 1 }
        if parts.count == 5, parts[4] == "file" { files += 1 }
    }
}
#endif
