import SwiftUI

struct CollectionEditor: View {
    let collection: LoomCollection?
    let selectOnCreate: Bool

    @Environment(Library.self) private var library
    @Environment(\.dismiss) private var dismiss
    @State private var name: String
    @State private var description: String
    @State private var saving = false
    @State private var confirmingDelete = false
    @State private var failure: String?
    @FocusState private var editingDescription: Bool

    init(collection: LoomCollection?, selectOnCreate: Bool = true) {
        self.collection = collection
        self.selectOnCreate = selectOnCreate
        _name = State(initialValue: collection?.name ?? "")
        _description = State(initialValue: collection?.description ?? "")
    }

    private var trimmedName: String { name.trimmingCharacters(in: .whitespacesAndNewlines) }
    private var criteria: String? {
        let value = description.trimmingCharacters(in: .whitespacesAndNewlines)
        return value.isEmpty ? nil : value
    }

    private var validationError: String? {
        if trimmedName.contains("\0") || criteria?.contains("\0") == true {
            return "Remove null characters from the name or description."
        }
        if trimmedName.unicodeScalars.count > 100 { return "Use at most 100 characters for the name." }
        if let criteria, criteria.unicodeScalars.count > 1500 {
            return "Use at most 1,500 characters for the description."
        }
        return nil
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    TextField("Name", text: $name)
                        .accessibilityIdentifier("collection.name")
                        .submitLabel(.next)
                        .onSubmit { editingDescription = true }
                    TextField("Description (optional)", text: $description, axis: .vertical)
                        .lineLimit(3...8)
                        .focused($editingDescription)
                        .accessibilityLabel("Description")
                        .accessibilityIdentifier("collection.description")
                } footer: {
                    if collection?.description != nil && criteria == nil {
                        Text("Removing the description stops automatic matching and keeps current documents.")
                    } else {
                        Text("Loom automatically adds documents that match the description.")
                    }
                }

                if let message = validationError ?? failure {
                    Label(message, systemImage: "exclamationmark.circle").foregroundStyle(.red)
                }

                if let collection {
                    Button("Delete Collection", role: .destructive) { confirmingDelete = true }
                        .accessibilityIdentifier("collection.delete")
                        .confirmationDialog(
                            "Delete “\(collection.name)”?", isPresented: $confirmingDelete, titleVisibility: .visible
                        ) {
                            Button("Delete", role: .destructive) { commit(deleting: true) }
                                .accessibilityIdentifier("collection.confirmDelete")
                        } message: {
                            Text("All documents will stay in your library.")
                        }
                }
            }
            .disabled(saving)
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle(collection == nil ? "New Collection" : "Edit Collection")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                        .accessibilityIdentifier("collection.cancel")
                        .disabled(saving)
                }
                ToolbarItem(placement: .confirmationAction) {
                    if saving {
                        ProgressView()
                    } else {
                        Button(collection == nil ? "Create" : "Save") { commit() }
                            .accessibilityIdentifier("collection.save")
                            .disabled(trimmedName.isEmpty || validationError != nil)
                    }
                }
            }
        }
        .interactiveDismissDisabled(saving)
    }

    private func commit(deleting: Bool = false) {
        guard !saving else { return }
        saving = true
        failure = nil
        Task {
            defer { saving = false }
            do {
                var createdID: Int64?
                if let collection {
                    if deleting {
                        try await library.api.deleteCollection(id: collection.id)
                    } else {
                        _ = try await library.api.updateCollection(
                            id: collection.id, name: trimmedName, description: criteria
                        )
                    }
                } else {
                    let created = try await library.api.createCollection(name: trimmedName, description: criteria)
                    createdID = created.id
                }
                await library.updateCollections()
                if selectOnCreate, let createdID { library.select(.collection(createdID)) }
                library.invalidate()
                dismiss()
            } catch {
                failure = error.localizedDescription
            }
        }
    }
}

struct MembershipSheet: View {
    let documentID: Int64
    let collectionIDs: [Int64]
    let onChanged: ([Int64]) -> Void

    @Environment(Library.self) private var library
    @Environment(\.dismiss) private var dismiss
    @State private var members: Set<Int64>
    @State private var changing: Int64?
    @State private var creating = false
    @State private var failure: String?

    init(documentID: Int64, collectionIDs: [Int64], onChanged: @escaping ([Int64]) -> Void) {
        self.documentID = documentID
        self.collectionIDs = collectionIDs
        self.onChanged = onChanged
        _members = State(initialValue: Set(collectionIDs))
    }

    var body: some View {
        NavigationStack {
            List {
                Section {
                    Button { creating = true } label: {
                        Label("New Collection", systemImage: "folder.badge.plus")
                    }
                    .accessibilityIdentifier("membership.new")
                }

                if let message = failure ?? library.collectionError {
                    Label(message, systemImage: "exclamationmark.circle").foregroundStyle(.red)
                    if library.collectionError != nil {
                        Button("Reload Collections") { Task { await library.updateCollections() } }
                    }
                }

                Section {
                    ForEach(library.collections) { collection in
                        membershipRow(collection)
                    }
                }
            }
            .disabled(changing != nil)
            .refreshable { await library.updateCollections() }
            .navigationTitle("Collections")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .confirmationAction) {
                    Button("Done") { dismiss() }
                        .accessibilityIdentifier("membership.done")
                        .disabled(changing != nil)
                }
            }
        }
        .interactiveDismissDisabled(changing != nil)
        .onChange(of: collectionIDs) { _, ids in
            if changing == nil { members = Set(ids) }
        }
        .sheet(isPresented: $creating) {
            CollectionEditor(collection: nil, selectOnCreate: false)
        }
    }

    private func membershipRow(_ collection: LoomCollection) -> some View {
        let included = members.contains(collection.id)
        return Button {
            setMembership(!included, in: collection.id)
        } label: {
            HStack {
                Label(collection.name, systemImage: collection.description == nil ? "folder" : "folder.badge.gearshape")
                Spacer()
                if changing == collection.id {
                    ProgressView()
                } else if included {
                    Image(systemName: "checkmark").foregroundStyle(.tint)
                }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(collection.name)
        .accessibilityValue(included ? "Added" : "Not added")
        .accessibilityAddTraits(included ? .isSelected : [])
        .accessibilityHint(included ? "Remove from collection" : "Add to collection")
        .accessibilityIdentifier("membership.\(collection.id)")
    }

    private func setMembership(_ included: Bool, in id: Int64) {
        guard changing == nil else { return }
        changing = id
        failure = nil
        Task {
            defer { changing = nil }
            do {
                if included {
                    try await library.api.addCollectionDocument(id: id, documentId: documentID)
                    members.insert(id)
                } else {
                    try await library.api.removeCollectionDocument(id: id, documentId: documentID)
                    members.remove(id)
                }
                onChanged(members.sorted())
                await library.updateCollections()
                library.invalidate()
            } catch {
                failure = error.localizedDescription
            }
        }
    }
}
