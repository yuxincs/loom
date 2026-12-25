import Foundation

/// One in-flight request per server/device login. Only the login's opaque
/// UUID is used for the directory name. No token or server URL is stored.
struct ImportDraft: Codable, Sendable {
    let key: UUID
    let title: String?
    private let format: ImportFile.Format
    private let name: String

    private static let root = URL.applicationSupportDirectory
        .appending(path: "PendingUploads", directoryHint: .isDirectory)

    private static func directory(for sessionID: UUID) -> URL {
        root.appending(path: sessionID.uuidString, directoryHint: .isDirectory)
    }

    func fileURL(sessionID: UUID) -> URL {
        Self.directory(for: sessionID).appending(path: "document.\(format.rawValue)")
    }

    static func stage(_ file: ImportFile, title: String?, sessionID: UUID) async throws -> ImportDraft {
        let draft = ImportDraft(key: UUID(), title: title, format: file.format, name: file.name)
        var folder = directory(for: sessionID)
        try FileManager.default.createDirectory(
            at: folder, withIntermediateDirectories: true,
            attributes: [.protectionKey: FileProtectionType.complete]
        )
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try folder.setResourceValues(values)

        // Publish the receipt last. No network request can start before both
        // writes succeed, so an interrupted write is safe to remove on load.
        let options: Data.WritingOptions = [.atomic, .completeFileProtection]
        do {
            try file.data.write(to: draft.fileURL(sessionID: sessionID), options: options)
            try JSONEncoder().encode(draft).write(to: folder.appending(path: "draft.json"), options: options)
            return draft
        } catch {
            try? discard(sessionID: sessionID)
            throw error
        }
    }

    static func hasPendingUpload(sessionID: UUID) async -> Bool {
        FileManager.default.fileExists(atPath: directory(for: sessionID).appending(path: "draft.json").path)
    }

    static func restore(sessionID: UUID) async throws -> (ImportDraft, ImportFile)? {
        let folder = directory(for: sessionID)
        let receipt: Data
        do {
            receipt = try Data(contentsOf: folder.appending(path: "draft.json"))
        } catch CocoaError.fileReadNoSuchFile {
            try discard(sessionID: sessionID)
            return nil
        }
        let draft = try JSONDecoder().decode(ImportDraft.self, from: receipt)
        let data = try Data(contentsOf: draft.fileURL(sessionID: sessionID))
        return (draft, try ImportFile.read(data, name: draft.name))
    }

    static func discard(sessionID: UUID) throws {
        try remove(directory(for: sessionID))
    }

    // Loom saves one login. An explicit reset must also remove partial writes
    // and folders whose login UUID can no longer be recovered from Keychain.
    static func discardAll() async throws {
        #if DEBUG && targetEnvironment(simulator)
        if ProcessInfo.processInfo.environment["LOOM_TEST_CLEANUP_FAILURE"] == "1" {
            throw CocoaError(.fileWriteNoPermission)
        }
        #endif
        try remove(root)
    }

    private static func remove(_ directory: URL) throws {
        do {
            try FileManager.default.removeItem(at: directory)
        } catch CocoaError.fileNoSuchFile {
            // Already clean, including a retry after interrupted cleanup.
        }
    }
}
