import SwiftUI
import UniformTypeIdentifiers

struct DocumentView: View {
    let id: Int64
    let merge: (LoomDocument) -> Void
    @Environment(Library.self) private var library
    @Environment(\.scenePhase) private var phase
    @Environment(\.horizontalSizeClass) private var widthClass
    @State private var detail: LoomDocumentDetail?
    @State private var data: Data?
    @State private var editor: PageDraft?
    @State private var textMode = false
    @State private var correctOrientation = true
    @State private var showThumbnails = false
    @State private var showCollections = false
    @State private var showInfo = false
    @State private var showDuplicates = false
    @State private var matchToOpen: Int64?
    @State private var preparing: ExportRequest?
    @State private var shareFile: DocumentExport?
    @State private var saveFile: DocumentExport?
    @State private var confirmingDelete = false
    @State private var deleting = false
    @State private var reprocessing = Reprocessing.idle
    @State private var failure: String?
    @State private var fileFailure: String?
    @State private var actionFailure: String?
    @State private var refresh = 0
    @State private var retryFile = 0

    private enum Reprocessing {
        case idle, submitting, accepted, finished
    }

    private var awaitingReprocess: Bool { reprocessing == .submitting || reprocessing == .accepted }

    private var canReprocess: Bool {
        guard let detail, detail.original, !deleting, editor?.editing != true else { return false }
        return !awaitingReprocess && detail.document.processingLabel == nil
    }

    private struct ExportRequest: Equatable {
        enum Destination: Equatable { case share, files }
        let document: LoomDocument
        let variant: DocumentExport.Variant
        let destination: Destination
    }

    var body: some View {
        Group {
            if let detail {
                reader(detail)
                    .task(id: retryFile) {
                        if detail.original && data == nil { await download(revision: detail.revision) }
                    }
            } else if let failure {
                retry(failure) { refresh += 1 }
            } else {
                ProgressView("Opening document…")
            }
        }
        .navigationTitle(editor?.editing == true ? "Edit Pages" : detail?.document.displayTitle ?? "")
        .navigationBarTitleDisplayMode(.inline)
        .navigationBarBackButtonHidden(editor?.editing == true)
        .onChange(of: editor?.editing == true) { _, active in library.editingPages = active }
        .onDisappear {
            library.editingPages = false
            preparing = nil
            if reprocessing == .finished { reprocessing = .idle }
            if library.duplicateUploadID == id { library.duplicateUploadID = nil }
        }
        .overlay(alignment: .bottom) {
            if library.duplicateUploadID == id || reprocessing == .finished {
                let done = reprocessing == .finished
                Label(done ? "Document reprocessed" : "Already in Loom", systemImage: "checkmark.circle")
                    .font(.callout.weight(.medium))
                    .padding(.horizontal, 18)
                    .padding(.vertical, 12)
                    .background(.regularMaterial, in: Capsule())
                    .shadow(color: .black.opacity(0.12), radius: 5, y: 2)
                    .padding(16)
                    .allowsHitTesting(false)
                    .accessibilityIdentifier(done ? "reader.reprocessed" : "reader.alreadyInLoom")
                    .task(id: done) {
                        do { try await Task.sleep(for: .seconds(6)) } catch { return }
                        if done && reprocessing == .finished { reprocessing = .idle }
                        if library.duplicateUploadID == id { library.duplicateUploadID = nil }
                    }
            }
        }
        .toolbar {
            if let editor, editor.editing {
                pageActions(editor)
            } else if let detail {
                actions(detail)
            }
        }
        .task(id: refresh) { await fetch() }
        .onChange(of: phase) { _, next in
            if next == .active { refresh += 1 }
        }
        .onChange(of: library.documents.first { $0.id == id }?.detailRevision) { _, latest in
            // A list request can finish just after a cached open. Keep the
            // current draft or polling loop in control until it finishes.
            if let latest, let detail, latest != detail.detailRevision, !awaitingReprocess,
               detail.document.processingLabel == nil, editor?.editing != true {
                refresh += 1
            }
        }
        .sheet(isPresented: $showCollections) {
            if let detail {
                MembershipSheet(documentID: id, collectionIDs: detail.collectionIds) { ids in
                    self.detail?.collectionIds = ids
                    library.readerCache.invalidateDetail(id)
                }
            }
        }
        .sheet(isPresented: $showInfo) {
            if let detail {
                DocumentInfo(document: detail.document, reprocessFailed: detail.reprocessFailed == true)
                    .presentationDetents([.medium, .large])
            }
        }
        .sheet(isPresented: $showDuplicates, onDismiss: openMatch) {
            DuplicateMatches(matches: detail?.duplicateMatches ?? []) { match in
                matchToOpen = match.id
                showDuplicates = false
            }
            .presentationDetents([.medium, .large])
        }
        .onChange(of: detail?.duplicateMatches?.isEmpty ?? true) {
            if detail?.duplicateMatches?.isEmpty != false { showDuplicates = false }
        }
        .task(id: preparing) {
            if let preparing { await prepareExport(preparing) }
        }
        .sheet(item: $shareFile) { file in DocumentShareSheet(file: file) }
        .fileExporter(isPresented: Binding(
            get: { saveFile != nil }, set: { if !$0 { saveFile = nil } }
        ), item: saveFile, contentTypes: saveFile.map { [$0.type] } ?? [],
                      defaultFilename: saveFile?.name) { result in
            if case let .failure(error) = result { actionFailure = error.localizedDescription }
        }
        .alert("Delete document?", isPresented: $confirmingDelete) {
            Button("Cancel", role: .cancel) {}
            Button("Delete", role: .destructive) { delete() }.accessibilityIdentifier("reader.confirmDelete")
        } message: {
            Text("This permanently deletes “\(detail?.document.displayTitle ?? "")”, its original file, edits and indexed text from Loom on all devices.")
        }
        .alert("Couldn’t complete action", isPresented: Binding(
            get: { actionFailure != nil }, set: { if !$0 { actionFailure = nil } }
        )) {
            Button("OK", role: .cancel) {}
        } message: { Text(actionFailure ?? "") }
    }

    private func reader(_ doc: LoomDocumentDetail) -> some View {
        let showText = textMode || !doc.original
        let waitingForText = showText && doc.content.isEmpty && doc.status != "ready"
        return VStack(spacing: 0) {
            if doc.original {
                HStack(spacing: 10) {
                    if !textMode && doc.mime == "application/pdf" && (doc.pages ?? 0) > 1 {
                        Button {
                            if !showThumbnails && editor == nil { editor = PageDraft(doc) }
                            showThumbnails.toggle()
                        } label: {
                            Image(systemName: "sidebar.left")
                                .symbolVariant(showThumbnails ? .fill : .none)
                                .frame(width: 44, height: 44)
                                .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .foregroundStyle(Color.accentColor)
                        .accessibilityLabel(showThumbnails ? "Hide Thumbnails" : "Show Thumbnails")
                        #if DEBUG && targetEnvironment(simulator)
                        .accessibilityIdentifier(showThumbnails
                            ? (ReaderCacheProbe.active?.thumbnailIdentifier ?? "reader.thumbnails")
                            : "reader.thumbnails")
                        #else
                        .accessibilityIdentifier("reader.thumbnails")
                        #endif
                    }
                    Picker("View", selection: $textMode) {
                        Text("Original").tag(false)
                        Text("OCR Text").tag(true)
                    }
                    .pickerStyle(.segmented)
                    .frame(maxWidth: 360)
                }
                .padding(.horizontal, 18)
                .padding(.vertical, 6)
                Divider()
            }
            if editor?.editing != true, let matches = doc.duplicateMatches, !matches.isEmpty {
                Button {
                    showDuplicates = true
                    refresh += 1
                } label: {
                    HStack {
                        Label(matches.count == 1 ? "1 possible duplicate" : "\(matches.count) possible duplicates",
                              systemImage: "square.on.square")
                        Spacer()
                        Image(systemName: "chevron.right").font(.caption.bold())
                    }
                    .font(.subheadline)
                    .padding(.horizontal, 18)
                    .frame(minHeight: 44)
                    .contentShape(Rectangle())
                }
                .disabled(deleting)
                .accessibilityIdentifier("reader.duplicates")
                Divider()
            }
            if let failure {
                Button { refresh += 1 } label: {
                    Label(failure, systemImage: "arrow.clockwise")
                        .font(.footnote)
                }
                .padding(8)
            } else if !waitingForText {
                processingStatus(doc)
            }
            ZStack {
                if doc.original {
                    Group {
                        if let data {
                            OriginalReader(
                                id: doc.id, revision: doc.revision,
                                data: data, mime: doc.mime, showThumbnails: $showThumbnails,
                                editor: awaitingReprocess || doc.processingStage == "ocr" ? nil : editor,
                                corrections: doc.pageCorrections ?? [], corrected: correctOrientation
                            )
                            .id(doc.revision)
                        } else if let fileFailure {
                            retry(fileFailure) { retryFile += 1 }
                        } else {
                            ProgressView("Loading original…")
                        }
                    }
                    .opacity(textMode ? 0 : 1)
                    .allowsHitTesting(!textMode)
                    .accessibilityHidden(textMode)
                }
                if showText {
                    if waitingForText {
                        processingStatus(doc)
                    } else {
                        let draft = editor.flatMap { $0.dirty ? $0.transcript : nil }
                        OCRReader(markdown: draft?.markdown ?? doc.content, images: draft?.images ?? doc.images) { [api = library.api, id] imageID in
                            try await api.getDocumentImage(id: id, imageId: imageID)
                        }
                        .id(doc.revision)
                    }
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }

    @ViewBuilder private func processingStatus(_ doc: LoomDocumentDetail) -> some View {
        if let stage = doc.document.processingLabel ?? (awaitingReprocess ? "Reprocessing…" : nil) {
            HStack(spacing: 8) {
                ProgressView().controlSize(.small)
                Text(stage).font(.subheadline).foregroundStyle(.secondary)
            }
            .padding(8)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("reader.processing")
        } else if doc.reprocessFailed == true || doc.status == "failed" {
            HStack {
                Label(doc.status == "failed" ? "Text recognition failed" : "Reprocessing failed. Previous text kept.",
                      systemImage: "exclamationmark.circle")
                    .foregroundStyle(.secondary)
                if doc.original && editor?.editing != true {
                    Button("Retry") { reprocess(doc) }
                        .disabled(!canReprocess)
                        .frame(minHeight: 44)
                        .accessibilityHint("Regenerates the title and OCR text")
                        .accessibilityIdentifier("reader.retryReprocess")
                }
            }
            .font(.subheadline)
            .padding(.horizontal, 18)
        }
    }

    private func openMatch() {
        defer { matchToOpen = nil }
        guard let target = matchToOpen, library.path.last == id, !deleting, editor?.editing != true,
              detail?.duplicateMatches?.contains(where: { $0.id == target }) == true else { return }
        if let index = library.path.firstIndex(of: target) {
            library.path = Array(library.path.prefix(through: index))
        } else {
            library.path.append(target)
        }
    }

    @ToolbarContentBuilder private func pageActions(_ draft: PageDraft) -> some ToolbarContent {
        ToolbarItem(placement: .topBarLeading) {
            Button("Cancel") {
                draft.cancel()
                refresh += 1
            }
            .disabled(draft.saving)
            .accessibilityIdentifier("reader.cancelPages")
        }
        ToolbarItemGroup(placement: .topBarTrailing) {
            Button("Undo", systemImage: "arrow.uturn.backward") { draft.undo() }
                .disabled(!draft.canUndo)
                .accessibilityIdentifier("reader.undoPages")
            if draft.saving {
                ProgressView().accessibilityLabel("Saving pages")
            } else {
                Button("Save") { save(draft) }
                    .fontWeight(.semibold)
                    .disabled(!draft.dirty)
                    .accessibilityIdentifier("reader.savePages")
            }
        }
    }

    @ToolbarContentBuilder private func actions(_ doc: LoomDocumentDetail) -> some ToolbarContent {
        if widthClass == .compact {
            ToolbarItem(placement: .principal) {
                VStack(spacing: 0) {
                    Text(doc.document.displayTitle)
                        .font(.subheadline.weight(.semibold))
                        .multilineTextAlignment(.center)
                        .lineLimit(2)
                        .minimumScaleFactor(0.85)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityAddTraits(.isHeader)
                }
                .frame(maxWidth: 180, minHeight: 40)
            }
        }
        ToolbarItemGroup(placement: .topBarTrailing) {
            let starred = library.stars.contains(id)
            Button(starred ? "Unstar" : "Star", systemImage: starred ? "star.fill" : "star") {
                library.toggleStar(id)
            }
            #if DEBUG && targetEnvironment(simulator)
            .accessibilityIdentifier(ReaderCacheProbe.active?.identifier ?? "reader.star")
            #else
            .accessibilityIdentifier("reader.star")
            #endif
            if preparing != nil {
                ProgressView().accessibilityLabel("Preparing file")
            } else if doc.modified == true && doc.original {
                Menu {
                    exportOptions(doc.document, to: .share)
                } label: { Label("Share", systemImage: "square.and.arrow.up") }
                .accessibilityIdentifier("reader.share")
            } else if let data {
                ShareLink(item: DocumentExport(data: data, document: doc.document),
                          preview: SharePreview(doc.document.displayTitle, image: Image(systemName: "doc"))) {
                    Label("Share Original", systemImage: "square.and.arrow.up")
                }
                .accessibilityIdentifier("reader.share")
            }
            Menu {
                Button("Document Info", systemImage: "info.circle") { showInfo = true }
                    .accessibilityIdentifier("reader.info")
                Button("Collections", systemImage: "folder") { showCollections = true }
                    .accessibilityIdentifier("reader.collections")
                if doc.original, doc.pageCorrections?.isEmpty == false {
                    Button(correctOrientation ? "Show Original Orientation" : "Show Corrected Orientation",
                           systemImage: "rotate.right") {
                        correctOrientation.toggle()
                        textMode = false
                    }
                    .disabled(editor?.editing == true)
                    .accessibilityIdentifier("reader.orientation")
                }
                if doc.document.canMerge && !awaitingReprocess {
                    Button("Merge Documents", systemImage: "doc.on.doc") { merge(doc.document) }
                        .accessibilityIdentifier("reader.merge")
                }
                if doc.original {
                    Button("Reprocess & Replace Title", systemImage: "arrow.triangle.2.circlepath") { reprocess(doc) }
                        .disabled(!canReprocess)
                        .accessibilityIdentifier("reader.reprocess")
                    if doc.modified == true {
                        Divider()
                        exportOptions(doc.document, to: .files)
                    } else {
                        Button("Save to Files", systemImage: "square.and.arrow.down") {
                            if let data { saveFile = DocumentExport(data: data, document: doc.document) }
                        }
                        .disabled(data == nil)
                        .accessibilityIdentifier("reader.save")
                    }
                }
                Divider()
                Button("Delete Document", systemImage: "trash", role: .destructive) { confirmingDelete = true }
                    .disabled(reprocessing == .submitting)
                    .accessibilityIdentifier("reader.delete")
            } label: { Label("More", systemImage: "ellipsis.circle") }
            .disabled(deleting || preparing != nil)
            .accessibilityIdentifier("reader.more")
        }
    }

    @ViewBuilder private func exportOptions(_ document: LoomDocument, to destination: ExportRequest.Destination) -> some View {
        let sharing = destination == .share
        Button(sharing ? "Share Modified" : "Save Modified to Files", systemImage: "doc.badge.gearshape") {
            preparing = ExportRequest(document: document, variant: .modified, destination: destination)
        }
        .accessibilityIdentifier(sharing ? "reader.shareModified" : "reader.saveModified")
        Button(sharing ? "Share Original" : "Save Original to Files", systemImage: "doc") {
            preparing = ExportRequest(document: document, variant: .original, destination: destination)
        }
        .accessibilityIdentifier(sharing ? "reader.shareOriginal" : "reader.saveOriginal")
    }

    // PDFKit uses the editable source. Export the selected version with
    // the same revision the reader is displaying.
    private func prepareExport(_ request: ExportRequest) async {
        defer { if preparing == request { preparing = nil } }
        do {
            let bytes = try await library.api.downloadDocument(
                id: id, revision: request.document.revision, variant: request.variant.rawValue
            )
            try Task.checkCancellation()
            guard preparing == request, editor?.editing != true else { return }
            guard request.document.revision == detail?.revision else {
                actionFailure = "The document changed. Choose the version to export again."
                return
            }
            let file = DocumentExport(data: bytes, document: request.document, variant: request.variant)
            switch request.destination {
            case .share: shareFile = file
            case .files: saveFile = file
            }
        } catch LoomAPIError.requestFailed(status: 409, detail: _) {
            guard !Task.isCancelled else { return }
            actionFailure = "The document changed. Choose the version to export again."
            refresh += 1
        } catch {
            if !Task.isCancelled { actionFailure = error.localizedDescription }
        }
    }

    private func retry(_ message: String, action: @escaping () -> Void) -> some View {
        ContentUnavailableView {
            Label("Couldn’t open document", systemImage: "doc.badge.ellipsis")
        } description: { Text(message) } actions: {
            Button("Try Again", action: action).buttonStyle(.borderedProminent)
        }
    }

    private func fetch() async {
        guard editor?.editing != true, reprocessing != .submitting else { return }
        let generation = refresh
        let cache = library.readerCache
        failure = nil
        // Only the initial open can use a settled transcript. Explicit
        // retries, foreground refreshes and progress checks always reach Core.
        if generation == 0, detail == nil, let cached = cache.detail(id) {
            display(cached)
            return
        }
        do {
            repeat {
                let priorRevision = detail?.revision
                let cacheGeneration = cache.generation
                let current = try await library.api.getDocument(id: id)
                try Task.checkCancellation()
                guard current.id == id else { throw LoomAPIError.invalidResponse }
                // Reprocessing can start without changing the file revision.
                guard editor?.editing != true, detail?.revision == priorRevision,
                      generation == refresh, reprocessing != .submitting else { return }
                let finished = current.document.processingLabel == nil
                let previous = detail?.document ?? library.documents.first { $0.id == id }
                if (finished && reprocessing == .accepted) || previous?.revision != current.revision
                    || previous?.detailRevision != current.detailRevision
                    || previous?.status != current.status || previous?.processingStage != current.processingStage
                    || previous?.title != current.title || previous?.collectionIds != current.collectionIds
                    || previous?.duplicateCount != current.duplicateCount {
                    library.invalidate()
                }
                if cacheGeneration == cache.generation { cache.store(current) }
                display(current)
                if finished {
                    if reprocessing == .accepted {
                        reprocessing = current.status == "ready" && current.reprocessFailed != true ? .finished : .idle
                    }
                    return
                }
                try await Task.sleep(for: .seconds(2))
            } while phase == .active
        } catch {
            if !Task.isCancelled, generation == refresh, reprocessing != .submitting {
                if (error as? LoomAPIError) == .unauthorized {
                    library.releaseCaches()
                } else {
                    cache.remove(id)
                }
                failure = error.localizedDescription
            }
        }
    }

    private func reprocess(_ doc: LoomDocumentDetail) {
        guard canReprocess else { return }
        guard detail?.revision == doc.revision else {
            actionFailure = "This document changed. Review the latest version and try again."
            return
        }
        if library.duplicateUploadID == id { library.duplicateUploadID = nil }
        reprocessing = .submitting
        library.readerCache.invalidateDetail(id)
        failure = nil
        Task {
            defer {
                // The response can be lost after Core accepts the job. Resync
                // with GET in every case instead of resubmitting the request.
                library.invalidate()
                refresh += 1
            }
            do {
                let queued = try await library.api.reprocessDocument(id: id, revision: doc.revision)
                guard editor?.editing != true, detail?.revision == doc.revision else {
                    reprocessing = .idle
                    return
                }
                display(queued)
                reprocessing = .accepted
            } catch let LoomAPIError.requestFailed(status, message) where status == 409 {
                reprocessing = .idle
                actionFailure = message ?? "This document changed. Review the latest version and try again."
            } catch {
                reprocessing = .idle
                actionFailure = error.localizedDescription
            }
        }
    }

    private func display(_ document: LoomDocumentDetail) {
        let fileChanged = detail?.revision != document.revision || detail?.original != document.original
        if fileChanged {
            data = document.original ? library.readerCache.source(id, revision: document.revision) : nil
            fileFailure = nil
            retryFile += 1
            if (document.pages ?? 0) < 2 { showThumbnails = false }
        }
        if fileChanged || detail?.status != document.status || detail?.pageRanges != document.pageRanges
            || detail?.content != document.content || detail?.images != document.images {
            // Allocate per-sheet text only when the thumbnail rail is used.
            editor = showThumbnails ? PageDraft(document) : nil
        }
        detail = document
    }

    private func download(revision: String?) async {
        fileFailure = nil
        let cache = library.readerCache
        let generation = cache.generation
        do {
            let bytes = try await library.api.downloadDocument(id: id, revision: revision)
            try Task.checkCancellation()
            guard detail?.revision == revision, detail?.original == true else { return }
            if generation == cache.generation { cache.store(bytes, id: id, revision: revision) }
            data = bytes
        } catch LoomAPIError.requestFailed(status: 409, detail: _) {
            // Another client edited the PDF between the metadata and file requests.
            if !Task.isCancelled {
                cache.remove(id)
                refresh += 1
            }
        } catch {
            if !Task.isCancelled {
                if (error as? LoomAPIError) == .unauthorized { library.releaseCaches() }
                fileFailure = error.localizedDescription
            }
        }
    }

    private func save(_ draft: PageDraft) {
        guard draft.dirty, !draft.saving else { return }
        draft.saving = true
        Task {
            defer { draft.saving = false }
            do {
                let updated = try await library.api.editDocumentPages(id: id, revision: draft.revision, pages: draft.order)
                library.readerCache.store(updated)
                library.invalidate()
                guard editor === draft else { return }
                display(updated)
                if updated.processingStage != nil { refresh += 1 }
            } catch {
                library.readerCache.remove(id)
                actionFailure = error.localizedDescription
            }
        }
    }

    private func delete() {
        deleting = true
        Task {
            defer { deleting = false }
            do {
                try await library.api.deleteDocument(id: id)
                library.remove(id)
            } catch {
                actionFailure = error.localizedDescription
            }
        }
    }
}

private struct DuplicateMatches: View {
    let matches: [DuplicateMatch]
    let open: (DuplicateMatch) -> Void
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            List(matches) { match in
                Button { open(match) } label: {
                    HStack {
                        VStack(alignment: .leading, spacing: 5) {
                            Text(match.title.isEmpty ? "Untitled document" : match.title)
                                .font(.headline)
                                .foregroundStyle(.primary)
                            let kind = match.kind == "file" ? "Identical file" : "Possible text match"
                            Text([kind, LoomDocument.calendarDate(match.date)].filter { !$0.isEmpty }.joined(separator: " · "))
                                .font(.subheadline)
                                .foregroundStyle(.secondary)
                        }
                        Spacer()
                        Image(systemName: "chevron.right").font(.caption.bold()).foregroundStyle(.tertiary)
                    }
                    .frame(minHeight: 44)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("duplicates.open.\(match.id)")
            }
            .navigationTitle("Duplicates")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } }
            }
        }
    }
}

private struct DocumentInfo: View {
    let document: LoomDocument
    let reprocessFailed: Bool
    @Environment(\.dismiss) private var dismiss
    @Environment(Library.self) private var library

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    Text(document.displayTitle).font(.headline).textSelection(.enabled)
                        .accessibilityIdentifier("info.title.\(document.id)")
                    if !document.date.isEmpty { LabeledContent("Date", value: document.displayDate) }
                    LabeledContent("Format", value: document.format)
                    if let pages = document.pages { LabeledContent("Pages", value: "\(pages)") }
                    LabeledContent("Processing", value: document.processingLabel
                                   ?? (reprocessFailed ? "Reprocessing failed" : document.status.capitalized))
                }
                if !document.collectionIds.isEmpty {
                    Section("Collections") {
                        ForEach(library.collections.filter { document.collectionIds.contains($0.id) }) { collection in
                            Text(collection.name)
                        }
                    }
                }
            }
            .navigationTitle("Document Info")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } }
            }
        }
    }
}
