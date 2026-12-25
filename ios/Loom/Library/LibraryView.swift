import SwiftUI

struct LibraryView: View {
    @Environment(Account.self) private var account
    @Environment(Library.self) private var library
    @Environment(\.horizontalSizeClass) private var size
    @Environment(\.scenePhase) private var phase
    @State private var columns: NavigationSplitViewVisibility = .all
    @State private var showingSidebar = false
    @State private var importing: ImportSession?
    @State private var importBusy = false
    @State private var uploaded: Int64?
    @State private var pendingUpload = false
    @State private var editing: LoomCollection?
    @State private var mergeRequest: MergeRequest?
    @State private var merged: (id: Int64, deleted: [MergeSource])?
    @AppStorage("library.list") private var useList = false

    private struct MergeRequest: Identifiable {
        let id = UUID()
        let source: LoomDocument?
    }

    var body: some View {
        Group {
            if size == .compact {
                contents
                    .sheet(isPresented: $showingSidebar) {
                        NavigationStack { LibrarySidebar(compact: true) }
                    }
            } else {
                NavigationSplitView(columnVisibility: $columns) {
                    LibrarySidebar()
                        .disabled(library.editingPages)
                        .navigationSplitViewColumnWidth(min: 220, ideal: 270, max: 340)
                } detail: {
                    contents
                }
                .navigationSplitViewStyle(.balanced)
            }
        }
        .sheet(item: $importing, onDismiss: {
            if let uploaded {
                library.path = [uploaded]
                self.uploaded = nil
                library.invalidate()
            }
        }) { session in
            ImportSheet(session: session) { result in
                library.readerCache.store(result)
                library.duplicateUploadID = result.uploadDuplicate == true ? result.id : nil
                uploaded = result.id
            }
        }
        .alert("An import is already open", isPresented: $importBusy) {
            Button("OK", role: .cancel) {}
        } message: {
            Text("Finish or close the import in the other window first.")
        }
        .sheet(item: $editing) { collection in CollectionEditor(collection: collection) }
        .sheet(item: $mergeRequest, onDismiss: {
            if let merged {
                library.didMerge(merged.id, deleted: merged.deleted)
                self.merged = nil
            }
        }) { request in
            MergeSheet(initial: request.source) { merged = ($0, $1) }
        }
        .task(id: importing == nil) {
            if importing == nil { pendingUpload = await ImportDraft.hasPendingUpload(sessionID: library.id) }
        }
        .task(id: library.filter) { await library.load(debounce: true) }
        .task(id: library.revision) {
            if library.revision == 0 { await library.updateCollections() }
            else { await library.refresh() }
        }
        .task(id: refreshing) {
            while refreshing && !Task.isCancelled {
                do { try await Task.sleep(for: .seconds(3)) } catch { return }
                guard refreshing && !Task.isCancelled else { return }
                if !library.loading { await library.refresh() }
            }
        }
        .onChange(of: phase) { old, new in
            if old == .background && new != .background { library.invalidate() }
        }
        .onReceive(NotificationCenter.default.publisher(for: UIApplication.didReceiveMemoryWarningNotification)) { _ in
            library.releaseCaches()
        }
    }

    private func beginImport() {
        guard importing == nil else { return }
        guard let session = account.beginImport(for: library) else {
            importBusy = true
            return
        }
        importing = session
    }

    private var refreshing: Bool {
        phase == .active && library.path.isEmpty && library.shouldRefresh
    }

    private var contents: some View {
        @Bindable var library = library
        return NavigationStack(path: $library.path) {
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 16) {
                    if let error = library.failure, library.documents.isEmpty {
                        unavailable(error)
                    } else if library.loaded != library.filter {
                        ProgressView("Loading documents…").frame(maxWidth: .infinity, minHeight: 220)
                    } else if library.documents.isEmpty {
                        empty
                    } else {
                        resultSummary
                        DocumentResults(list: useList || !library.filter.query.isEmpty)
                        if let error = library.failure {
                            VStack(spacing: 10) {
                                Text(error).foregroundStyle(.secondary)
                                Button("Try Again") { Task { await library.load(more: library.nextOffset < library.total) } }
                            }
                            .frame(maxWidth: .infinity)
                        } else if library.nextOffset < library.total {
                            ProgressView()
                                .frame(maxWidth: .infinity)
                                .task(id: library.nextOffset) { await library.load(more: true) }
                        }
                    }
                }
                .padding(.horizontal, size == .compact ? 18 : 26)
                .padding(.vertical, 14)
            }
            .id(library.filter)
            .scrollDismissesKeyboard(.immediately)
            .refreshable { await library.refresh() }
            .navigationTitle(library.title)
            .navigationBarTitleDisplayMode(.large)
            .searchable(text: $library.searchText, placement: .navigationBarDrawer(displayMode: .always),
                        prompt: "Search documents")
            .toolbar { actions }
            .navigationDestination(for: Int64.self) { id in
                DocumentView(id: id) { mergeRequest = MergeRequest(source: $0) }
                    .id(id)
            }
        }
    }

    @ToolbarContentBuilder private var actions: some ToolbarContent {
        if size == .compact {
            ToolbarItem(placement: .topBarLeading) {
                Button("Library", systemImage: "sidebar.left") { showingSidebar = true }
                    .accessibilityIdentifier("library.sidebar")
            }
        }
        ToolbarItemGroup(placement: .topBarTrailing) {
            Menu {
                Button("Merge Documents", systemImage: "doc.on.doc") {
                    mergeRequest = MergeRequest(source: nil)
                }
                .accessibilityIdentifier("library.merge")
                if let collection = library.currentCollection {
                    Button("Edit Collection", systemImage: "pencil") { editing = collection }
                        .accessibilityIdentifier("library.edit")
                }
                if library.filter.query.isEmpty {
                    Picker("Layout", selection: $useList) {
                        Label("Grid", systemImage: "square.grid.2x2").tag(false)
                        Label("List", systemImage: "list.bullet").tag(true)
                    }
                }
                Picker("Sort by", selection: Bindable(library).sort) {
                    ForEach(SortOrder.allCases, id: \.self) { option in
                        if option != .relevance || !library.filter.query.isEmpty {
                            Text(option.label).tag(option)
                        }
                    }
                }
            } label: {
                Label("View Options", systemImage: "ellipsis.circle")
            }
            .accessibilityIdentifier("library.options")
            Button(pendingUpload ? "Resume Upload" : "Add Document",
                   systemImage: pendingUpload ? "arrow.up.doc" : "plus", action: beginImport)
                .accessibilityIdentifier("library.import")
        }
    }

    private var resultSummary: some View {
        HStack {
            Text(library.total == 1 ? "1 document" : "\(library.total.formatted()) documents")
                .accessibilityIdentifier("library.count")
            Spacer()
            if (library.currentCollection?.pending ?? 0) > 0 {
                Text("Finding matches…")
            } else if !library.filter.query.isEmpty && library.incompleteIndex {
                Text("Indexing…")
            }
        }
        .font(.subheadline)
        .foregroundStyle(.secondary)
    }

    @ViewBuilder private var empty: some View {
        if !library.filter.query.isEmpty {
            ContentUnavailableView.search(text: library.filter.query)
        } else if library.scope == .starred {
            ContentUnavailableView("No starred documents", systemImage: "star",
                                   description: Text("Star a document to find it here on this device."))
        } else if let collection = library.currentCollection {
            ContentUnavailableView(
                collection.pending > 0 ? "Finding matches…" : "Empty collection", systemImage: "folder",
                description: Text(collection.description ?? "Open a document to add it to this collection.")
            )
        } else {
            ContentUnavailableView {
                Label("No documents yet", systemImage: "doc.on.doc")
            } actions: {
                Button("Add Document", action: beginImport).buttonStyle(.borderedProminent)
            }
        }
    }

    private func unavailable(_ message: String) -> some View {
        ContentUnavailableView {
            Label("Couldn’t load documents", systemImage: "exclamationmark.triangle")
        } description: {
            Text(message)
        } actions: {
            Button("Try Again") { library.invalidate() }.buttonStyle(.borderedProminent)
        }
    }
}
