import SwiftUI

@main
struct LoomApp: App {
    @State private var account = Account()

    var body: some Scene {
        WindowGroup {
            RootView()
                .environment(account)
        }
    }
}

@Observable @MainActor
final class Account {
    private(set) var library: Library?
    private(set) var restoring = true
    private(set) var restoreError: String?
    private(set) var changingLogin = false
    @ObservationIgnored private weak var importer: ImportSession?
    @ObservationIgnored private var upload: Task<Void, Never>?

    func restore() async {
        guard library == nil, !changingLogin else { return }
        changingLogin = true
        restoring = true
        restoreError = nil
        defer {
            restoring = false
            changingLogin = false
        }
        do {
            if let login = try await DeviceLogin.restore() {
                let api = try LoomAPI(server: login.server, token: login.token)
                library = Library(id: login.id, api: api)
            }
        } catch {
            restoreError = error.localizedDescription
        }
    }

    func connect(address: String, token: String) async throws {
        guard library == nil, !changingLogin else { return }
        changingLogin = true
        defer { changingLogin = false }
        let address = address.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let url = URL(string: address, encodingInvalidCharacters: false)
        else { throw LoomAPIError.invalidServer }
        let secret = token.trimmingCharacters(in: .whitespacesAndNewlines)
        let api = try LoomAPI(server: url, token: secret)
        let collections = try await api.listCollections()
        try Task.checkCancellation()
        let login = DeviceLogin(id: UUID(), server: api.server, token: secret)
        try await login.save()
        library = Library(id: login.id, api: api, collections: collections)
    }

    // The presenting window owns the sheet. Closing that window releases
    // its claim, even if the sheet never gets a dismissal callback.
    func beginImport(for library: Library) -> ImportSession? {
        guard self.library === library, !changingLogin, importer == nil, upload == nil else { return nil }
        let session = ImportSession(library: library)
        importer = session
        return session
    }

    // Register the writer before staging starts, across all windows.
    func startUpload(
        for session: ImportSession, perform: @escaping @MainActor () async -> Void
    ) -> Task<Void, Never>? {
        guard !changingLogin, importer === session, library?.id == session.id, upload == nil else { return nil }
        let task = Task {
            defer { upload = nil }
            await perform()
        }
        upload = task
        return task
    }

    func disconnect() async throws {
        guard !changingLogin else { return }
        changingLogin = true
        defer { changingLogin = false }
        // A cancelled task can still be finishing a synchronous file write.
        upload?.cancel()
        await upload?.value
        try await ImportDraft.discardAll()
        Library.clearAllStars()
        library?.clearLocalData()
        try await DeviceLogin.forget()
        importer = nil
        library = nil
        restoreError = nil
    }
}

private struct RootView: View {
    @Environment(Account.self) private var account
    @Environment(\.scenePhase) private var phase

    var body: some View {
        Group {
            if let library = account.library {
                LibraryView()
                    .environment(library)
                    .id(library.id)
            } else if account.restoring {
                ProgressView("Opening Loom…")
            } else if let error = account.restoreError {
                ContentUnavailableView {
                    Label("Library unavailable", systemImage: "lock")
                } description: {
                    Text(error)
                } actions: {
                    Button("Try Again") { Task { await account.restore() } }
                    DisconnectButton()
                }
            } else {
                ConnectView()
            }
        }
        .disabled(account.changingLogin)
        .task { if account.restoring { await account.restore() } }
        .overlay {
            if phase == .background {
                ZStack {
                    Color(uiColor: .systemBackground).ignoresSafeArea()
                    LoomMark().frame(width: 54, height: 54)
                }
            }
        }
    }
}

struct DisconnectButton: View {
    @Environment(Account.self) private var account
    @State private var confirming = false
    @State private var failure: String?

    var body: some View {
        let forgetting = account.library == nil
        let action = forgetting ? "Forget Login" : "Disconnect"
        Button(action, role: .destructive) { confirming = true }
            .accessibilityIdentifier(forgetting ? "login.forget" : "settings.disconnect")
            .disabled(account.changingLogin)
            .confirmationDialog(
                forgetting ? "Forget saved login?" : "Disconnect this device?",
                isPresented: $confirming, titleVisibility: .visible
            ) {
                Button(action, role: .destructive) {
                    Task {
                        failure = nil
                        do { try await account.disconnect() }
                        catch let error as DeviceLogin.StorageError { failure = error.localizedDescription }
                        catch { failure = "Couldn’t remove pending uploads. Unlock this device and try again." }
                    }
                }
                .accessibilityIdentifier(forgetting ? "login.confirmForget" : "settings.confirmDisconnect")
            } message: {
                Text("Pending uploads will be deleted, including scans that haven’t reached Loom. This also removes the saved login and stars from this device. Documents on the server stay in place.")
            }
        if let failure {
            Text(failure).foregroundStyle(.red).accessibilityIdentifier("login.cleanupError")
        }
    }
}
