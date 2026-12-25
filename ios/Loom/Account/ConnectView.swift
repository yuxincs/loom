import SwiftUI

struct LoomMark: View {
    var body: some View {
        GeometryReader { geometry in
            let w = geometry.size.width / 28
            let h = geometry.size.height / 29
            HStack(spacing: 2 * w) {
                ForEach(0..<3) { index in
                    Path { path in
                        path.move(to: CGPoint(x: 0, y: 7 * h))
                        path.addQuadCurve(to: CGPoint(x: 2 * w, y: 4 * h), control: CGPoint(x: 0, y: 5 * h))
                        path.addLine(to: CGPoint(x: 8 * w, y: 0))
                        path.addLine(to: CGPoint(x: 8 * w, y: 22 * h))
                        path.addQuadCurve(to: CGPoint(x: 6 * w, y: 25 * h), control: CGPoint(x: 8 * w, y: 24 * h))
                        path.addLine(to: CGPoint(x: 0, y: 29 * h))
                        path.closeSubpath()
                    }
                    .fill(Color.accentColor.opacity(1 - Double(index) * 0.18))
                    .frame(width: 8 * w)
                }
            }
        }
        .accessibilityHidden(true)
    }
}

struct ConnectView: View {
    @Environment(Account.self) private var account
    @State private var address = ""
    @State private var token = ""
    @State private var failure: String?
    @State private var connecting = false
    @FocusState private var editingToken: Bool

    var body: some View {
        GeometryReader { size in
            ScrollView {
                VStack(alignment: .leading, spacing: 32) {
                    VStack(alignment: .leading, spacing: 14) {
                        HStack(spacing: 12) {
                            LoomMark().frame(width: 39, height: 40)
                            Text("Loom").font(.system(size: 44, weight: .semibold, design: .rounded))
                        }
                        Text("Connect to your library")
                            .font(.title3)
                            .foregroundStyle(.secondary)
                    }
                    VStack(spacing: 20) {
                        field("Server", symbol: "server.rack") {
                            TextField("https://loom.example.com", text: $address)
                                .keyboardType(.URL)
                                .textContentType(.URL)
                                .accessibilityLabel("Server")
                                .accessibilityIdentifier("login.server")
                                .submitLabel(.next)
                                .onSubmit { editingToken = true }
                        }
                        field("Device token", symbol: "key") {
                            SecureField("Paste your token", text: $token)
                                .focused($editingToken)
                                .privacySensitive()
                                .accessibilityLabel("Device token")
                                .accessibilityIdentifier("login.token")
                                .submitLabel(.go)
                                .onSubmit(connect)
                        }
                    }
                    .autocorrectionDisabled()
                    .textInputAutocapitalization(.never)
                    .disabled(connecting)
                    VStack(alignment: .leading, spacing: 14) {
                        if let failure {
                            Label(failure, systemImage: "exclamationmark.circle")
                                .accessibilityIdentifier("login.error")
                                .font(.callout)
                                .foregroundStyle(.red)
                        }
                        Button(action: connect) {
                            ZStack {
                                Text("Connect").fontWeight(.semibold).opacity(connecting ? 0 : 1)
                                if connecting { ProgressView().tint(.white) }
                            }
                            .frame(maxWidth: .infinity, minHeight: 36)
                        }
                        .accessibilityIdentifier("login.submit")
                        #if DEBUG && targetEnvironment(simulator)
                        .accessibilityValue(cleanupProbe)
                        #endif
                        .buttonStyle(.borderedProminent)
                        .buttonBorderShape(.roundedRectangle(radius: 15))
                        .controlSize(.large)
                        .disabled(!canConnect)
                        Text("Use the HTTPS address and device token from your Loom Core server.")
                            .font(.footnote)
                            .foregroundStyle(.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
                .frame(maxWidth: 404)
                .padding(30)
                .frame(maxWidth: .infinity, minHeight: size.size.height)
            }
            .scrollDismissesKeyboard(.interactively)
        }
        .background {
            LinearGradient(colors: [.accentColor.opacity(0.09), .clear], startPoint: .topLeading, endPoint: .center)
                .ignoresSafeArea()
        }
    }

    private func field(_ name: String, symbol: String, @ViewBuilder input: () -> some View) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(name).font(.subheadline.weight(.medium))
            HStack(spacing: 12) {
                Image(systemName: symbol).frame(width: 22).foregroundStyle(.secondary)
                input()
            }
            .padding(.horizontal, 15)
            .frame(minHeight: 54)
            .background(Color(uiColor: .secondarySystemBackground), in: RoundedRectangle(cornerRadius: 14))
        }
    }

    #if DEBUG && targetEnvironment(simulator)
    // A new login gets a new UUID. Check storage across all logins instead
    // of relying on what the next library happens to show.
    private var cleanupProbe: String {
        guard ProcessInfo.processInfo.environment["LOOM_TEST_CHECK_CLEANUP"] == "1" else { return "" }
        let folder = URL.applicationSupportDirectory.appending(path: "PendingUploads")
        if FileManager.default.fileExists(atPath: folder.path) { return "Pending uploads remain" }
        if UserDefaults.standard.dictionaryRepresentation().keys.contains(where: { $0.hasPrefix("stars.") }) {
            return "Stars remain"
        }
        return UserDefaults.standard.bool(forKey: "library.list") ? "Cleared, list layout" : "Cleared"
    }
    #endif

    private var canConnect: Bool {
        !connecting && !address.isEmpty && !token.isEmpty
    }

    private func connect() {
        guard canConnect else { return }
        connecting = true
        failure = nil
        // Remove the credential from the form before leaving the view so it
        // isn't offered to Passwords as a reusable website login.
        let credential = token
        token = ""
        editingToken = false
        Task {
            defer { connecting = false }
            do {
                try await account.connect(address: address, token: credential)
            } catch {
                token = credential
                failure = error.localizedDescription
            }
        }
    }
}
