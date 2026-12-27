import ImageIO
import SwiftUI
import UniformTypeIdentifiers

struct OCRReader: View {
    let markdown: String
    let images: [DocumentImage]
    let loadImage: @Sendable (Int64) async throws -> Data
    @State private var blocks: [OCRBlock]?

    var body: some View {
        let content = OCRContent(markdown: markdown, images: images)
        Group {
            if let blocks {
                if blocks.isEmpty {
                    ContentUnavailableView("No OCR text", systemImage: "text.viewfinder")
                } else {
                    ScrollView {
                        LazyVStack(alignment: .leading, spacing: 14) {
                            ForEach(blocks.indices, id: \.self) { index in
                                block(blocks[index])
                            }
                        }
                        .lineSpacing(4)
                        .textSelection(.enabled)
                        .frame(maxWidth: 700, alignment: .leading)
                        .padding(22)
                        .frame(maxWidth: .infinity)
                    }
                    .accessibilityIdentifier("reader.ocr")
                }
            } else {
                ProgressView()
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Color(uiColor: .systemBackground))
        .task(id: content) {
            let result = await content.blocks()
            if !Task.isCancelled { blocks = result }
        }
    }

    @ViewBuilder private func block(_ block: OCRBlock) -> some View {
        switch block {
        case .divider:
            Divider()
        case .table(let rows):
            table(rows)
        case .flow(let style, let pieces):
            switch style {
            case .paragraph:
                flow(pieces)
            case .heading(let level):
                flow(pieces)
                    .font(level == 1 ? .title.bold() : level == 2 ? .title2.bold() : .headline)
                    .accessibilityAddTraits(.isHeader)
                    .padding(.top, 4)
            case .list(let marker, let depth):
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    Text(marker).foregroundStyle(.secondary).monospacedDigit()
                    flow(pieces)
                }
                .padding(.leading, CGFloat(min(depth, 6)) * 16)
            case .quote:
                flow(pieces)
                    .foregroundStyle(.secondary)
                    .padding(.leading, 14)
                    .overlay(alignment: .leading) { Capsule().fill(.tint).frame(width: 3) }
            case .code:
                ScrollView(.horizontal) {
                    flow(pieces).font(.callout.monospaced()).padding(12)
                }
                .background(Color(uiColor: .secondarySystemBackground), in: RoundedRectangle(cornerRadius: 10))
            }
        }
    }

    private func flow(_ pieces: [OCRBlock.Piece]) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            ForEach(pieces.indices, id: \.self) { index in
                switch pieces[index] {
                case .text(let value):
                    Text(value).fixedSize(horizontal: false, vertical: true)
                case .image(let figure):
                    OCRFigure(figure: figure, loadImage: loadImage)
                }
            }
        }
    }

    private func table(_ rows: [[OCRBlock.Cell]]) -> some View {
        ScrollView(.horizontal) {
            Grid(alignment: .leading, horizontalSpacing: 0, verticalSpacing: 0) {
                ForEach(rows.indices, id: \.self) { row in
                    GridRow {
                        ForEach(rows[row].indices, id: \.self) { column in
                            let cell = rows[row][column]
                            flow(cell.pieces)
                                .fontWeight(cell.header ? .semibold : .regular)
                                .frame(minWidth: 36, maxWidth: 300)
                                .padding(.horizontal, 12)
                                .padding(.vertical, 9)
                                .gridCellAnchor(cell.anchor)
                                .gridCellColumns(cell.span)
                        }
                    }
                    .background(row.isMultiple(of: 2) ? Color(uiColor: .secondarySystemBackground) : .clear)
                }
            }
            .font(.subheadline.monospacedDigit())
            .lineSpacing(2)
            .clipShape(RoundedRectangle(cornerRadius: 10))
            .overlay { RoundedRectangle(cornerRadius: 10).strokeBorder(.quaternary) }
        }
    }
}

private extension OCRBlock.Cell {
    var anchor: UnitPoint {
        switch alignment {
        case .left: .leading
        case .right: .trailing
        case .center: .center
        @unknown default: .leading
        }
    }
}

private struct OCRFigure: View {
    let figure: OCRBlock.Figure
    let loadImage: @Sendable (Int64) async throws -> Data
    @State private var image: UIImage?
    @State private var failed = false
    @State private var nearViewport = false
    @State private var decodedSize: CGSize?

    var body: some View {
        let size = figure.size ?? decodedSize ?? CGSize(width: 240, height: 120)
        let ratio = max(1, size.width) / max(1, size.height)
        Group {
            if failed {
                Label(figure.alt.isEmpty ? "Image unavailable" : figure.alt, systemImage: "photo")
                    .font(.callout)
                    .foregroundStyle(.secondary)
            } else {
                Color.clear
                    .aspectRatio(ratio, contentMode: .fit)
                    .frame(maxWidth: max(1, size.width), maxHeight: 580)
                    .overlay {
                        if let image {
                            Image(uiImage: image)
                                .resizable()
                                .scaledToFit()
                                .accessibilityLabel(figure.alt.isEmpty ? "Document image" : figure.alt)
                        } else {
                            ProgressView().controlSize(.small)
                        }
                    }
            }
        }
        // A Grid lays out every row, including offscreen figures. Defer their
        // requests until the reader approaches them in either scroll direction.
        .onGeometryChange(for: Bool.self) { proxy in
            let bounds = CGRect(origin: .zero, size: proxy.size)
            for axis in [Axis.vertical, .horizontal] {
                if let viewport = proxy.bounds(of: .scrollView(axis: axis)),
                   !bounds.intersects(viewport.insetBy(dx: -120, dy: -180)) { return false }
            }
            return true
        } action: { nearViewport = $0 }
        .task(id: nearViewport ? figure : nil) {
            image = nil
            guard nearViewport else { return }
            failed = false
            do {
                let decoded = try await figure.decode(loadImage)
                if !Task.isCancelled {
                    decodedSize = decoded.size
                    image = decoded
                }
            } catch {
                if !Task.isCancelled { failed = true }
            }
        }
        .onDisappear { image = nil }
    }
}

private extension OCRBlock.Figure {
    // Limit decoded memory even when a small compressed file declares a huge
    // canvas. Neither SVG nor other formats capable of external references load.
    func decode(_ loadImage: @Sendable (Int64) async throws -> Data) async throws -> UIImage {
        let data: Data
        switch source {
        case .asset(let id):
            data = try await loadImage(id)
        case .embedded(let base64):
            guard let bytes = Data(base64Encoded: base64) else { throw CocoaError(.fileReadCorruptFile) }
            data = bytes
        }
        try Task.checkCancellation()
        let options: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageAlways: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceThumbnailMaxPixelSize: 2048,
            kCGImageSourceShouldCacheImmediately: true
        ]
        guard let source = CGImageSourceCreateWithData(data as CFData, nil),
              let type = CGImageSourceGetType(source) as String?,
              type == UTType.png.identifier || type == UTType.jpeg.identifier,
              let image = CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary)
        else { throw CocoaError(.fileReadCorruptFile) }
        return UIImage(cgImage: image)
    }
}
