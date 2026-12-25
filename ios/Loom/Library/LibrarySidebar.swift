import SwiftUI

struct LibrarySidebar: View {
    @Environment(Library.self) private var library
    @Environment(\.dismiss) private var dismiss
    @State private var settings = false
    @State private var creating = false
    @State private var editing: LoomCollection?
    var compact = false

    var body: some View {
        List {
            Section {
                destination("All Documents", symbol: "doc.on.doc", scope: .all)
                    .accessibilityIdentifier("sidebar.all")
                destination("Starred", symbol: "star", scope: .starred)
                    .accessibilityIdentifier("sidebar.starred")
                if library.duplicateTotal > 0 {
                    destination("Duplicates", symbol: "square.on.square", scope: .duplicates, count: library.duplicateTotal)
                        .accessibilityIdentifier("sidebar.duplicates")
                }
            }
            Section {
                ForEach(library.collections) { collection in
                    destination(
                        collection.name,
                        symbol: collection.description == nil ? "folder" : "folder.badge.gearshape",
                        scope: .collection(collection.id),
                        count: collection.count,
                        pending: collection.pending > 0
                    )
                    .accessibilityIdentifier("sidebar.collection.\(collection.id)")
                    .contextMenu {
                        Button("Edit Collection", systemImage: "pencil") { editing = collection }
                    }
                }
                if let error = library.collectionError {
                    Button { Task { await library.updateCollections() } } label: {
                        Label("Reload Collections", systemImage: "arrow.clockwise")
                    }
                    .accessibilityHint(error)
                }
                Button { creating = true } label: {
                    Label("New Collection", systemImage: "plus")
                }
                .accessibilityIdentifier("sidebar.create")
            } header: {
                Text("Collections")
            }
        }
        .listStyle(.sidebar)
        .refreshable { await library.updateCollections() }
        .safeAreaInset(edge: .bottom, spacing: 0) {
            Button {
                settings = true
            } label: {
                Label("Settings", systemImage: "gearshape")
                    .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                    .padding(.horizontal, 28)
                    .padding(.vertical, 8)
            }
            .accessibilityIdentifier("sidebar.settings")
        }
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .principal) {
                HStack(spacing: 8) {
                    LoomMark().frame(width: 21, height: 22)
                    Text("Loom").font(.title2.weight(.semibold).width(.standard))
                }
            }
            if compact {
                ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } }
            }
        }
        .sheet(isPresented: $settings) { SettingsView() }
        .sheet(isPresented: $creating) { CollectionEditor(collection: nil) }
        .sheet(item: $editing) { collection in CollectionEditor(collection: collection) }
        .onChange(of: library.scope) { if compact { dismiss() } }
    }

    private func destination(
        _ name: String, symbol: String, scope: LibraryScope, count: Int? = nil, pending: Bool = false
    ) -> some View {
        let selected = library.scope == scope
        return Button {
            if compact && selected { dismiss() }
            library.select(scope)
        } label: {
            HStack {
                Label(name, systemImage: symbol)
                    .lineLimit(2)
                    .symbolVariant(selected ? .fill : .none)
                Spacer()
                if pending { ProgressView().controlSize(.small).accessibilityLabel("Matching documents") }
                if let count { Text(count, format: .number).foregroundStyle(.secondary).font(.subheadline) }
            }
            .fontWeight(selected ? .semibold : .regular)
            .foregroundStyle(selected ? Color.accentColor : Color.primary)
            .contentShape(Rectangle())
            .frame(minHeight: 28)
        }
        .accessibilityAddTraits(selected ? .isSelected : [])
        .listRowBackground(
            RoundedRectangle(cornerRadius: 12)
                .fill(selected ? Color.accentColor.opacity(0.12) : Color.clear)
        )
    }
}

private struct SettingsView: View {
    @Environment(Library.self) private var library
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            Form {
                Section("Connected server") {
                    Text(library.api.server.absoluteString)
                        .textSelection(.enabled)
                    DisconnectButton()
                }
                Section {
                    LabeledContent("Starred on this device", value: "\(library.stars.count)")
                    LabeledContent("Collections", value: "\(library.collections.count)")
                }
            }
            .navigationTitle("Settings")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) { Button("Done") { dismiss() } }
            }
        }
    }
}
