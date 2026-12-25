import SwiftUI

extension LoomDocument {
    var displayTitle: String {
        title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "Untitled document" : title
    }

    // Ready means there's a published transcript. A refresh can still be running.
    var processingLabel: String? {
        switch processingStage {
        case "ocr": "Recognizing text…"
        case "indexing": "Indexing…"
        case "matching": "Matching collections…"
        default: status == "processing" || processingStage != nil ? "Processing…" : nil
        }
    }

    var format: String {
        switch mime.lowercased() {
        case "application/pdf": "PDF"
        case "image/jpeg": "JPEG"
        case "image/png": "PNG"
        default: "File"
        }
    }

    var displayDate: String { Self.calendarDate(date) }

    static func calendarDate(_ date: String) -> String {
        // Core returns calendar dates. Don't shift the date by the phone's time zone.
        guard let day = try? Date(date, strategy: .iso8601.year().month().day()) else { return date }
        var style = Date.FormatStyle(date: .abbreviated, time: .omitted)
        style.timeZone = TimeZone(secondsFromGMT: 0) ?? .current
        return day.formatted(style)
    }

    var shortDescription: String { date.isEmpty ? format : displayDate }
}

struct DocumentResults: View {
    @Environment(Library.self) private var library
    @Environment(\.dynamicTypeSize) private var typeSize
    let list: Bool

    var body: some View {
        if list || typeSize.isAccessibilitySize {
            LazyVStack(spacing: 0) {
                ForEach(library.documents) { doc in
                    link(to: doc) {
                        HStack(alignment: .top, spacing: 14) {
                            if !typeSize.isAccessibilitySize {
                                Thumbnail(document: doc).frame(width: 65, height: 84)
                            }
                            metadata(doc, list: true)
                            Spacer(minLength: 0)
                            Image(systemName: "chevron.right")
                                .font(.caption.bold())
                                .foregroundStyle(.tertiary)
                                .padding(.top, 6)
                        }
                        .padding(.vertical, 14)
                    }
                    Divider()
                }
            }
        } else {
            LazyVGrid(columns: [GridItem(.adaptive(minimum: 150, maximum: 260), spacing: 18, alignment: .top)], spacing: 24) {
                ForEach(library.documents) { doc in
                    link(to: doc) {
                        VStack(alignment: .leading, spacing: 11) {
                            Color.clear.aspectRatio(0.86, contentMode: .fit)
                                .overlay { Thumbnail(document: doc) }
                                .overlay(alignment: .bottomLeading) {
                                    Text(doc.pages.map { $0 > 1 ? "\(doc.format) · \($0) pages" : doc.format } ?? doc.format)
                                        .font(.caption2.weight(.semibold))
                                        .padding(.horizontal, 8)
                                        .padding(.vertical, 5)
                                        .background(.thickMaterial, in: Capsule())
                                        .padding(8)
                                }
                            metadata(doc, list: false)
                        }
                    }
                }
            }
        }
    }

    private func link(to doc: LoomDocument, @ViewBuilder label: () -> some View) -> some View {
        Button { library.path = [doc.id] } label: {
            label().frame(maxWidth: .infinity, alignment: .leading).contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityIdentifier("document.\(doc.id)")
        .contextMenu {
            Button(library.stars.contains(doc.id) ? "Unstar" : "Star", systemImage: "star") {
                library.toggleStar(doc.id)
            }
        }
    }

    @ViewBuilder private func metadata(_ doc: LoomDocument, list: Bool) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            HStack(alignment: .firstTextBaseline, spacing: 5) {
                if library.stars.contains(doc.id) {
                    Image(systemName: "star.fill")
                        .font(.caption)
                        .foregroundStyle(.orange)
                        .accessibilityLabel("Starred")
                }
                Text(doc.displayTitle)
                    .font(list ? .headline : .subheadline.bold())
                    .lineLimit(typeSize.isAccessibilitySize ? nil : 2)
                    .fixedSize(horizontal: false, vertical: true)
                if let count = doc.duplicateCount, count > 0 {
                    Image(systemName: "square.on.square")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .accessibilityLabel(count == 1 ? "1 possible duplicate" : "\(count) possible duplicates")
                }
            }
            Text(doc.shortDescription)
                .font(.caption)
                .foregroundStyle(.secondary)
                .lineLimit(2)
            if let progress = doc.processingLabel {
                Label(progress, systemImage: "clock").font(.caption).foregroundStyle(.secondary)
            } else if doc.status == "failed" {
                Label("OCR failed", systemImage: "exclamationmark.circle").font(.caption).foregroundStyle(.orange)
            } else if list && !library.filter.query.isEmpty && !doc.snippet.isEmpty {
                Text(excerpt(doc))
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .lineLimit(3)
            }
        }
    }

    private func excerpt(_ doc: LoomDocument) -> AttributedString {
        var cleaned = doc.snippet.replacingOccurrences(
            of: #"!\[[^\]]*\]\([^)]*(?:\)|$)|</?[a-zA-Z][^>]*(?:>|$)|:?-{3,}:?|[#*|]+"#, with: " ", options: .regularExpression
        ).split(whereSeparator: \.isWhitespace).joined(separator: " ")
        while let prefix = cleaned.range(of: doc.displayTitle + " ", options: [.anchored, .caseInsensitive]) {
            cleaned.removeSubrange(prefix)
        }
        var text = AttributedString(cleaned)
        for word in library.filter.query.split(whereSeparator: \.isWhitespace) {
            if let range = text.range(of: String(word), options: [.caseInsensitive, .diacriticInsensitive]) {
                text[range].inlinePresentationIntent = .stronglyEmphasized
            }
        }
        return text
    }
}

private struct Thumbnail: View {
    @Environment(Library.self) private var library
    let document: LoomDocument
    @State private var image: UIImage?
    @State private var unavailable = false

    var body: some View {
        let key = document.original ? ThumbnailKey(id: document.id, revision: document.revision, kind: .cover) : nil
        RoundedRectangle(cornerRadius: 12)
            .fill(Color(uiColor: .secondarySystemBackground))
            .overlay {
                if let image {
                    Image(uiImage: image)
                        .resizable()
                        .scaledToFit()
                        .background(.white)
                        .shadow(color: .black.opacity(0.15), radius: 3, y: 2)
                        .padding(9)
                } else if !document.original || unavailable {
                    Image(systemName: "doc.text").font(.title2).foregroundStyle(.secondary)
                } else {
                    ProgressView().controlSize(.small)
                }
            }
            .clipShape(RoundedRectangle(cornerRadius: 12))
            .accessibilityHidden(true)
            .task(id: key) {
                image = nil
                unavailable = false
                guard let key else { return }
                do {
                    let decoded = try await library.readerCache.thumbnails.image(for: key) { [api = library.api] in
                        let data = try await api.getThumbnail(
                            id: key.id, width: ThumbnailKey.coverWidth, revision: key.revision
                        )
                        guard let preview = UIImage(data: data) else { throw LoomAPIError.invalidResponse }
                        return await preview.byPreparingForDisplay() ?? preview
                    }
                    try Task.checkCancellation()
                    image = decoded
                } catch {
                    if !Task.isCancelled { unavailable = true }
                }
            }
            .onDisappear { image = nil }
    }
}
