import ImageIO
import SwiftUI
import UniformTypeIdentifiers

/// A single immutable version. Only the selected bytes are shared, never
/// a temporary app path, the source URL or the server credentials.
struct DocumentExport: Transferable, Identifiable {
    enum Variant: String { case modified, original }

    let id = UUID()
    let data: Data
    let type: UTType
    let name: String

    init(data: Data, document: LoomDocument, variant: Variant? = nil) {
        self.data = data
        let original = UTType(mimeType: document.mime) ?? .data
        var format = original
        // Corrected HEIC scans can arrive as PNG. Inspect the container
        // without decoding a full-resolution bitmap.
        if variant != nil, original != .pdf,
           let image = CGImageSourceCreateWithData(data as CFData, nil),
           let identifier = CGImageSourceGetType(image), let detected = UTType(identifier as String) {
            format = detected
        }
        let supported: [UTType] = [.pdf, .jpeg, .png, .heic, .heif]
        let type = supported.contains(format) ? format : .data
        self.type = type

        let suffix = type.preferredFilenameExtension ?? "bin"
        var extensions: Set<String> = [suffix]
        if type == .jpeg { extensions.formUnion(["jpg", "jpeg"]) }
        if type == .png && (original == .heic || original == .heif) {
            extensions.formUnion(["heic", "heif"])
        }

        // Keep the title and Unicode graphemes intact, including emoji joiners.
        var stem = ""
        for scalar in document.title.unicodeScalars {
            if scalar.properties.generalCategory == .control || scalar == "/" || scalar == ":" || scalar == "\\" {
                stem.append("-")
            } else {
                stem.unicodeScalars.append(scalar)
            }
        }
        let trim = CharacterSet(charactersIn: ".").union(.whitespacesAndNewlines)
        stem = stem.trimmingCharacters(in: trim)
        while extensions.contains((stem as NSString).pathExtension.lowercased()) {
            stem = (stem as NSString).deletingPathExtension.trimmingCharacters(in: trim)
        }
        let version = variant == .original ? " - Original" : ""
        while stem.utf8.count + version.utf8.count > 240 { stem.removeLast() }
        stem = stem.trimmingCharacters(in: trim)
        if stem.isEmpty { stem = "Untitled" }
        name = "\(stem)\(version).\(suffix)"
    }

    static var transferRepresentation: some TransferRepresentation {
        content(.pdf)
        content(.jpeg)
        content(.png)
        content(.heic)
        content(.heif)
        content(.data)
    }

    private static func content(_ type: UTType) -> some TransferRepresentation<Self> {
        DataRepresentation(exportedContentType: type) { (file: Self) in file.data }
            .exportingCondition { $0.type == type }
            .suggestedFileName { $0.name }
    }
}

struct DocumentShareSheet: UIViewControllerRepresentable {
    let file: DocumentExport

    func makeUIViewController(context: Context) -> UIActivityViewController {
        let provider = NSItemProvider()
        provider.suggestedName = file.name
        provider.registerDataRepresentation(forTypeIdentifier: file.type.identifier, visibility: .all) { [data = file.data] deliver in
            deliver(data, nil)
            return nil
        }
        return UIActivityViewController(activityItemsConfiguration: UIActivityItemsConfiguration(itemProviders: [provider]))
    }

    func updateUIViewController(_ uiViewController: UIActivityViewController, context: Context) {}
}
