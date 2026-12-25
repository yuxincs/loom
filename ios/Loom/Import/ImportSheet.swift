import AVFoundation
import PhotosUI
import SwiftUI
import VisionKit

final class ImportSession: Identifiable {
    let id: UUID
    let api: LoomAPI

    @MainActor init(library: Library) {
        id = library.id
        api = library.api
    }
}

struct ImportSheet: View {
    let session: ImportSession
    let onUploaded: (LoomDocumentDetail) -> Void

    @Environment(Account.self) private var account
    @Environment(\.dismiss) private var dismiss
    @Environment(\.openURL) private var openURL
    @State private var showingFiles = false
    @State private var showingScanner = false
    @State private var showingCameraSettings = false
    @State private var confirmingDiscard = false
    @State private var photo: PhotosPickerItem?
    @State private var file: ImportFile?
    @State private var title = ""
    @State private var draft: ImportDraft?
    @State private var restoreFailed = false
    @State private var activity: Activity?
    @State private var operation: Task<Void, Never>?
    @State private var errorMessage: String?
    @FocusState private var editingTitle: Bool

    private enum Activity: String {
        case restoring = "Checking for pending uploads…"
        case preparing = "Preparing document…"
        case staging = "Saving upload…"
        case uploading = "Uploading…"
    }

    private var pending: Bool { draft != nil || restoreFailed }
    private var trimmedTitle: String { title.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var titleTooLong: Bool { trimmedTitle.unicodeScalars.count > 240 }

    var body: some View {
        NavigationStack {
            Form {
                if let file {
                    preview(file)
                } else if !restoreFailed && activity == nil {
                    sources
                }
                if let activity {
                    ProgressView(activity.rawValue)
                        .frame(maxWidth: .infinity)
                        .listRowBackground(Color.clear)
                } else if let errorMessage {
                    Label(errorMessage, systemImage: "exclamationmark.circle")
                        .foregroundStyle(.red)
                }
                if pending && activity == nil {
                    Button("Discard Upload", role: .destructive) { confirmingDiscard = true }
                        .confirmationDialog("Discard this upload?", isPresented: $confirmingDiscard) {
                            Button("Discard Upload", role: .destructive) { discard() }
                        } message: {
                            Text("This removes the local copy. A document already received by Loom will stay in your library.")
                        }
                }
            }
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle(pending ? "Pending Upload" : "Add Document")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(pending ? "Close" : "Cancel") {
                        operation?.cancel()
                        dismiss()
                    }
                    .disabled(activity == .restoring || activity == .staging)
                }
                if let file, activity == nil {
                    ToolbarItem(placement: .confirmationAction) {
                        Button(pending ? "Retry" : "Upload") { upload(file) }
                            .disabled(titleTooLong)
                    }
                }
            }
        }
        .interactiveDismissDisabled(activity != nil)
        .task { await restore() }
        .fileImporter(isPresented: $showingFiles, allowedContentTypes: [.pdf, .jpeg, .png]) { result in
            prepare { try await ImportFile.fromFiles(result.get()) }
        }
        .onChange(of: photo) { _, item in
            guard let item else { return }
            photo = nil
            prepare {
                guard let data = try await item.loadTransferable(type: Data.self) else {
                    throw ImportFailure.unreadable
                }
                return try await ImportFile.fromPhoto(data)
            }
        }
        .fullScreenCover(isPresented: $showingScanner) {
            DocumentScanner { result in
                showingScanner = false
                guard let result else { return }
                prepare {
                    let scan = try result.get()
                    return try await ImportFile.fromScan(pageCount: scan.pageCount) { index in
                        scan.imageOfPage(at: index)
                    }
                }
            }
            .ignoresSafeArea()
        }
        .alert("Allow Camera Access", isPresented: $showingCameraSettings) {
            Button("Open Settings") {
                if let url = URL(string: UIApplication.openSettingsURLString) { openURL(url) }
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Allow Loom to use the camera in Settings to scan documents.")
        }
    }

    private var sources: some View {
        Section {
            if VNDocumentCameraViewController.isSupported {
                Button {
                    switch AVCaptureDevice.authorizationStatus(for: .video) {
                    case .denied, .restricted: showingCameraSettings = true
                    default: showingScanner = true
                    }
                } label: {
                    Label("Scan Document", systemImage: "doc.viewfinder")
                }
            }
            Button { showingFiles = true } label: {
                Label("Choose File", systemImage: "folder")
            }
            PhotosPicker(selection: $photo, matching: .images, preferredItemEncoding: .current) {
                Label("Choose Photo", systemImage: "photo")
            }
        } footer: {
            Text("PDF, JPEG or PNG up to 32 MiB")
        }
    }

    @ViewBuilder private func preview(_ file: ImportFile) -> some View {
        Section {
            HStack(spacing: 16) {
                Image(uiImage: file.thumbnail)
                    .resizable()
                    .scaledToFit()
                    .frame(width: 76, height: 96)
                    .shadow(color: .black.opacity(0.15), radius: 3, y: 1)
                    .accessibilityHidden(true)
                VStack(alignment: .leading, spacing: 4) {
                    Text(file.name).font(.headline).foregroundStyle(.primary)
                        .lineLimit(3).truncationMode(.middle)
                    if let pages = file.pages {
                        Text(pages == 1 ? "1 page" : "\(pages) pages")
                    }
                    Text(file.data.count.formatted(.byteCount(style: .file)))
                }
                .font(.subheadline)
                .foregroundStyle(.secondary)
            }
            .accessibilityElement(children: .combine)
            if !pending && activity == nil {
                Button("Choose Another Document") {
                    self.file = nil
                    title = ""
                    errorMessage = nil
                }
            }
        }
        Section("Title") {
            if let draft {
                Text(draft.title ?? "Automatic")
            } else {
                TextField("Automatic", text: $title, axis: .vertical)
                    .accessibilityIdentifier("import.title")
                    .lineLimit(1...4)
                    .focused($editingTitle)
                    .disabled(activity != nil)
                if titleTooLong { Text("Use at most 240 characters.").foregroundStyle(.red) }
            }
        }
    }

    private func prepare(_ load: @escaping () async throws -> ImportFile) {
        activity = .preparing
        errorMessage = nil
        operation = Task {
            defer {
                activity = nil
                operation = nil
            }
            do {
                file = try await load()
            } catch let error as ImportFailure {
                errorMessage = error.localizedDescription
            } catch {
                errorMessage = "Couldn’t access this document. Try choosing it again."
            }
        }
    }

    private func restore() async {
        guard file == nil, activity == nil else { return }
        activity = .restoring
        defer { activity = nil }
        do {
            if let (draft, file) = try await ImportDraft.restore(sessionID: session.id) {
                self.draft = draft
                self.file = file
            }
        } catch {
            restoreFailed = true
            errorMessage = "Couldn’t read the pending upload. Reopen this sheet to try again."
        }
    }

    private func discard() {
        do {
            try ImportDraft.discard(sessionID: session.id)
            dismiss()
        } catch {
            errorMessage = "Couldn’t remove the pending upload. Try again."
        }
    }

    private func upload(_ file: ImportFile) {
        editingTitle = false
        activity = .staging
        errorMessage = nil
        operation = account.startUpload(for: session) {
            defer {
                activity = nil
                operation = nil
            }
            do {
                try Task.checkCancellation()
                if draft == nil {
                    draft = try await ImportDraft.stage(
                        file, title: trimmedTitle.isEmpty ? nil : trimmedTitle, sessionID: session.id
                    )
                }
                try Task.checkCancellation()
                guard let draft else { return }
                activity = .uploading
                let detail = try await session.api.addDocument(
                    file: draft.fileURL(sessionID: session.id),
                    title: draft.title, idempotencyKey: draft.key.uuidString
                )
                try Task.checkCancellation()
                try ImportDraft.discard(sessionID: session.id)
                onUploaded(detail)
                dismiss()
            } catch LoomAPIError.unauthorized {
                errorMessage = LoomAPIError.unauthorized.localizedDescription
            } catch let error as LoomAPIError {
                errorMessage = error.localizedDescription
            } catch {
                errorMessage = draft == nil
                    ? "Couldn’t save the upload. Check your available storage."
                    : "Couldn’t finish the upload. Retry to check whether Loom received it."
            }
        }
        if operation == nil {
            activity = nil
            errorMessage = "Reopen this sheet to try again."
        }
    }
}
