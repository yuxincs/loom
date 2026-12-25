import UIKit

struct ThumbnailKey: Hashable, Sendable {
    // Each rendering has a fixed size. Page indices refer to the source PDF,
    // independent of the page's current position in an unsaved draft.
    enum Kind: Hashable, Sendable {
        case cover
        case page(Int, corrected: Bool)
    }
    static let coverWidth = 440
    static let pageSize = CGSize(width: 112, height: 150)

    let id: Int64
    let revision: String?
    let kind: Kind
}

/// Covers and PDFKit thumbnails share a decoded-image budget per library.
@MainActor
final class ThumbnailCache {
    private struct Entry {
        let image: UIImage
        let cost: Int
    }

    @MainActor private final class Request {
        let task: Task<UIImage, Error>
        var users = 0

        init(_ load: @escaping @MainActor () async throws -> UIImage) {
            task = Task {
                try Task.checkCancellation()
                return try await load()
            }
        }
    }

    private let byteLimit = 40 * 1024 * 1024
    private let countLimit = 128
    private var entries: [ThumbnailKey: Entry] = [:]
    private var oldestFirst: [ThumbnailKey] = []
    private var bytes = 0
    private var pending: [ThumbnailKey: Request] = [:]

    func image(for key: ThumbnailKey, load: @escaping @MainActor () async throws -> UIImage) async throws -> UIImage {
        try Task.checkCancellation()
        guard let revision = key.revision, !revision.isEmpty else { return try await load() }
        if let entry = entries[key] {
            oldestFirst.removeAll { $0 == key }
            oldestFirst.append(key)
            #if DEBUG && targetEnvironment(simulator)
            ReaderCacheProbe.active?.thumbnailHit(key.kind)
            #endif
            return entry.image
        }

        // A second view may need the same image while the first disappears.
        let request = pending[key] ?? Request(load)
        pending[key] = request
        request.users += 1
        let result = await withTaskCancellationHandler {
            await request.task.result
        } onCancel: {
            Task { @MainActor in
                guard self.pending[key] === request else { return }
                request.users -= 1
                if request.users == 0 {
                    self.pending.removeValue(forKey: key)?.task.cancel()
                }
            }
        }
        // A purge or newer revision can invalidate a load before it finishes.
        if pending[key] === request {
            pending[key] = nil
            if case let .success(image) = result { insert(image, for: key) }
        }
        try Task.checkCancellation()
        guard !request.task.isCancelled else { throw CancellationError() }
        return try result.get()
    }

    func remove(_ id: Int64, keeping revision: String? = nil) {
        for key in oldestFirst where key.id == id && key.revision != revision {
            discard(key)
        }
        for key in pending.keys where key.id == id && key.revision != revision {
            pending.removeValue(forKey: key)?.task.cancel()
        }
    }

    func clear() {
        for request in pending.values { request.task.cancel() }
        pending.removeAll()
        entries.removeAll()
        oldestFirst.removeAll()
        bytes = 0
    }

    private func insert(_ image: UIImage, for key: ThumbnailKey) {
        guard let pixels = image.cgImage else { return }
        let cost = pixels.bytesPerRow * pixels.height
        guard cost > 0, cost <= byteLimit else { return }
        while entries.count >= countLimit || bytes + cost > byteLimit {
            guard let oldest = oldestFirst.first else { return }
            discard(oldest)
        }
        entries[key] = Entry(image: image, cost: cost)
        oldestFirst.append(key)
        bytes += cost
        #if DEBUG && targetEnvironment(simulator)
        ReaderCacheProbe.active?.thumbnailStored(key.kind)
        #endif
    }

    private func discard(_ key: ThumbnailKey) {
        guard let entry = entries.removeValue(forKey: key) else { return }
        bytes -= entry.cost
        oldestFirst.removeAll { $0 == key }
    }
}
