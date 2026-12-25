import Foundation

enum LoomAPIError: LocalizedError, Equatable {
    case invalidServer
    case invalidToken
    case unauthorized
    case invalidResponse
    case requestFailed(status: Int, detail: String?)
    case invalidUpload
    case fileTooLarge
    case invalidUploadKey

    var errorDescription: String? {
        switch self {
        case .invalidServer: "Enter a server address such as https://loom.example.org without a path or credentials."
        case .invalidToken: "Enter the device token issued by Loom Core."
        case .unauthorized: "This device token is invalid or has been revoked. Connect again with a valid token."
        case .invalidResponse: "The server returned an unexpected response. Check the Loom Core address and version."
        case let .requestFailed(status, detail): detail ?? "Loom Core returned HTTP \(status)."
        case .invalidUpload: "Choose a PDF, JPEG or PNG file."
        case .fileTooLarge: "Choose a document no larger than 32 MiB."
        case .invalidUploadKey: "This upload has an invalid retry key. Choose the document again."
        }
    }
}

struct LoomAPI: Sendable {
    let server: URL
    private let token: String

    init(server: URL, token: String) throws {
        guard server.baseURL == nil,
              var origin = URLComponents(url: server, resolvingAgainstBaseURL: false),
              origin.scheme?.lowercased() == "https",
              let host = origin.host, !host.isEmpty,
              origin.user == nil, origin.password == nil,
              origin.query == nil, origin.fragment == nil,
              origin.path.isEmpty || origin.path == "/",
              (1...65535).contains(origin.port ?? 443)
        else { throw LoomAPIError.invalidServer }

        guard !token.isEmpty, token.utf8.allSatisfy({ (33...126).contains($0) })
        else { throw LoomAPIError.invalidToken }

        origin.path = ""
        guard let url = origin.url else { throw LoomAPIError.invalidServer }
        self.server = url
        self.token = token
    }

    func listDocuments(
        q: String, semantic: Bool = true, collection: Int64?, ids: [Int64]?,
        sort: String, offset: Int, limit: Int, duplicates: Bool = false
    ) async throws -> DocumentPage {
        // Keep the library-wide duplicate count current even with no local stars.
        let empty = ids?.isEmpty == true
        let query = empty ? "" : q.trimmingCharacters(in: .whitespacesAndNewlines)
        let idFilter = empty ? "0" : ids?.map(String.init).joined(separator: ",")
        if !query.isEmpty {
            return try await searchDocuments(
                q: query, semantic: semantic, collection: collection, ids: idFilter,
                sort: sort, offset: offset, limit: limit, duplicates: duplicates
            )
        }
        return try await fetchDocumentPage(
            collection: collection, ids: idFilter,
            sort: sort, offset: offset, limit: limit, duplicates: duplicates
        )
    }

    private static let session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.urlCache = nil
        config.urlCredentialStorage = nil
        config.httpCookieStorage = nil
        config.httpShouldSetCookies = false
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        return URLSession(configuration: config, delegate: RejectRedirects(), delegateQueue: nil)
    }()

    func request(
        _ method: String, path: String, query: [String: String?] = [:],
        body: HTTPBody? = nil, headers: [String: String] = [:]
    ) async throws -> Data {
        guard var endpoint = URLComponents(url: server, resolvingAgainstBaseURL: false)
        else { throw LoomAPIError.invalidServer }
        endpoint.path = path
        if !query.isEmpty {
            endpoint.queryItems = query.compactMap { name, value in
                value.map { URLQueryItem(name: name, value: $0) }
            }
            // Core decodes form-style query strings where an unescaped plus means space.
            endpoint.percentEncodedQuery = endpoint.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
        }
        guard let url = endpoint.url else { throw LoomAPIError.invalidServer }
        var request = URLRequest(url: url)
        request.httpMethod = method
        for (field, value) in headers {
            guard (1...128).contains(value.utf8.count),
                  value.range(of: #"[^A-Za-z0-9._~-]"#, options: .regularExpression) == nil
            else { throw LoomAPIError.invalidUploadKey }
            request.setValue(value, forHTTPHeaderField: field)
        }
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        if let body {
            request.setValue(body.contentType, forHTTPHeaderField: "Content-Type")
            request.httpBody = body.data
        }

        #if DEBUG && targetEnvironment(simulator)
        if method == "GET", server.host == "127.0.0.1" { await ReaderCacheProbe.active?.record(path: path) }
        if method == "POST", path == "/api/v1/documents", server.host == "127.0.0.1",
           ProcessInfo.processInfo.environment["LOOM_TEST_INTERRUPT_UPLOAD"] == "1" {
            throw URLError(.networkConnectionLost)
        }
        #endif
        let (data, response) = try await Self.session.data(for: request)
        guard let response = response as? HTTPURLResponse else { throw LoomAPIError.invalidResponse }
        switch response.statusCode {
        case 200..<300: return data
        case 401: throw LoomAPIError.unauthorized
        case 300..<400: throw LoomAPIError.invalidServer
        default:
            let detail = try? JSONDecoder().decode(CoreProblem.self, from: data).detail
            throw LoomAPIError.requestFailed(status: response.statusCode, detail: detail)
        }
    }

    func decode<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
        do { return try JSONDecoder().decode(type, from: data) }
        catch { throw LoomAPIError.invalidResponse }
    }
}

private final class RejectRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(
        _ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void
    ) {
        // Never forward a token or a document to a redirect target.
        completionHandler(nil)
    }
}

struct HTTPBody {
    let data: Data
    let contentType: String

    static func json(_ value: some Encodable) throws -> HTTPBody {
        HTTPBody(data: try JSONEncoder().encode(value), contentType: "application/json")
    }

    static func multipart(file: URL, title: String?) throws -> HTTPBody {
        let limit = 32 * 1024 * 1024
        guard file.isFileURL else { throw LoomAPIError.invalidUpload }
        let info = try file.resourceValues(forKeys: [.fileSizeKey, .isRegularFileKey])
        guard info.isRegularFile == true else { throw LoomAPIError.invalidUpload }
        guard (info.fileSize ?? 0) <= limit else { throw LoomAPIError.fileTooLarge }
        let bytes = try Data(contentsOf: file, options: .mappedIfSafe)
        guard bytes.count <= limit else { throw LoomAPIError.fileTooLarge }
        try Task.checkCancellation()

        let boundary = UUID().uuidString
        var data = Data()
        data.reserveCapacity(bytes.count + 1024)
        if let title {
            data.append(contentsOf: "--\(boundary)\r\nContent-Disposition: form-data; name=\"title\"\r\n\r\n\(title)\r\n".utf8)
        }
        // Core detects the format from bytes. Keep the local filename private.
        data.append(contentsOf: "--\(boundary)\r\nContent-Disposition: form-data; name=\"file\"; filename=\"document\"\r\n".utf8)
        data.append(contentsOf: "Content-Type: application/octet-stream\r\n\r\n".utf8)
        data.append(bytes)
        data.append(contentsOf: "\r\n--\(boundary)--\r\n".utf8)
        return HTTPBody(data: data, contentType: "multipart/form-data; boundary=\(boundary)")
    }
}
