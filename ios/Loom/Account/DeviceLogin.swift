import Foundation
import Security

/// The opaque ID namespaces local stars and pending uploads to this login.
struct DeviceLogin: Codable {
    let id: UUID
    let server: URL
    let token: String

    private static var query: [String: Any] {
        [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: Bundle.main.bundleIdentifier ?? "org.loomdocs.Loom",
            kSecAttrAccount as String: "Core"
        ]
    }

    enum StorageError: LocalizedError {
        case inaccessible

        var errorDescription: String? {
            "Couldn’t access your device’s Keychain. Unlock this device and try again."
        }
    }

    static func restore() async throws -> Self? {
        var query = Self.query
        query[kSecReturnData as String] = true
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = result as? Data,
              let login = try? JSONDecoder().decode(Self.self, from: data)
        else { throw StorageError.inaccessible }
        #if DEBUG && targetEnvironment(simulator)
        if login.server.host == "127.0.0.1", ProcessInfo.processInfo.environment["LOOM_TEST_RESTORE_FAILURE"] == "1" {
            throw StorageError.inaccessible
        }
        #endif
        return login
    }

    func save() async throws {
        var item = Self.query
        item[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        item[kSecValueData as String] = try JSONEncoder().encode(self)
        guard SecItemAdd(item as CFDictionary, nil) == errSecSuccess else {
            throw StorageError.inaccessible
        }
    }

    static func forget() async throws {
        let result = SecItemDelete(query as CFDictionary)
        guard result == errSecSuccess || result == errSecItemNotFound else {
            throw StorageError.inaccessible
        }
    }
}
