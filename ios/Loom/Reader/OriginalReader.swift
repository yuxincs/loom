import Combine
import PDFKit
import SwiftUI

struct OriginalReader: View {
    let id: Int64
    let revision: String?
    let data: Data
    let mime: String
    @Binding var showThumbnails: Bool
    let editor: PageDraft?
    let corrections: [PageCorrection]
    let corrected: Bool
    @State private var preview: Preview?

    private struct Source: Equatable {
        let data: Data
        let corrected: Bool
    }

    private enum Preview {
        case pdf(PDFCanvas, Thumbnails)
        case image(UIImage, CGFloat)
        case unavailable
    }

    var body: some View {
        Group {
            switch preview {
            case .pdf(let canvas, let thumbnails):
                PDFReader(canvas: canvas, thumbnails: thumbnails, showThumbnails: $showThumbnails, editor: editor)
                    .id(ObjectIdentifier(canvas))
            case .image(let image, let angle):
                ZoomableImage(image: image, angle: angle)
                    .id(ObjectIdentifier(image))
            case .unavailable:
                ContentUnavailableView("Preview unavailable", systemImage: "doc.questionmark")
            case nil:
                ProgressView()
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Color(uiColor: .secondarySystemBackground))
        .task(id: Source(data: data, corrected: corrected)) {
            if mime.lowercased().hasPrefix("application/pdf") || data.starts(with: "%PDF".utf8) {
                let applied = corrected ? corrections : []
                guard let document = previewPDF(data: data, corrections: applied) else {
                    preview = .unavailable
                    return
                }
                let canvas = PDFCanvas(document: document, data: data, corrections: applied)
                if case .pdf(let previous, _) = preview { canvas.restorePosition(from: previous) }
                preview = .pdf(canvas, Thumbnails(id: id, revision: revision, data: data, corrections: applied))
            } else if let image = UIImage(data: data) {
                if let correction = corrections.first(where: { $0.page == 1 }), let pixels = image.cgImage {
                    // Corrections already account for EXIF. Use the raw pixels once.
                    let orientation: UIImage.Orientation = switch (corrected ? correction.clockwise : 0) {
                    case 90: .right
                    case 180: .down
                    case 270: .left
                    default: .up
                    }
                    let upright = UIImage(cgImage: pixels, scale: image.scale, orientation: orientation)
                    preview = .image(upright, corrected ? correction.angle : 0)
                } else {
                    preview = .image(image, 0)
                }
            } else {
                preview = .unavailable
            }
        }
    }
}

private extension PageCorrection {
    var angle: CGFloat { (-5...5).contains(deskew) ? CGFloat(deskew) * .pi / 180 : 0 }
}

// PDFKit reads the document lazily. Touch only the corrected source pages,
// before any draft exchanges, so the turns follow page identity through edits.
private func previewPDF(data: Data, corrections: [PageCorrection]) -> PDFDocument? {
    guard let document = PDFDocument(data: data), !document.isLocked, document.pageCount > 0 else { return nil }
    for correction in corrections where (1...document.pageCount).contains(correction.page) {
        let index = correction.page - 1
        guard let page = document.page(at: index) else { continue }
        if [90, 180, 270].contains(correction.clockwise) {
            page.rotation = (page.rotation + correction.clockwise) % 360
        }
        if correction.angle != 0, let straight = StraightenedPage(source: page, angle: correction.angle) {
            document.removePage(at: index)
            document.insert(straight, at: index)
        }
    }
    return document
}

// PDFPage.rotation accepts quarter turns only. For fine tilt, let PDFKit
// render the source at the current zoom into an expanded, display-only page.
private final class StraightenedPage: PDFPage {
    private let source: PDFPage
    private let transform: CGAffineTransform

    convenience init?(source: PDFPage, angle: CGFloat) {
        var size = source.bounds(for: .cropBox).size
        if source.rotation % 180 != 0 { size = CGSize(width: size.height, height: size.width) }
        // PDF space is y-up, so a clockwise angle has the opposite sign to UIKit.
        let rotation = CGAffineTransform(rotationAngle: -angle)
        let frame = CGRect(origin: .zero, size: size).applying(rotation)
        guard !frame.isEmpty, frame.width.isFinite, frame.height.isFinite else { return nil }
        let transform = rotation.concatenating(CGAffineTransform(translationX: -frame.minX, y: -frame.minY))
        self.init(source: source, transform: transform, size: frame.size)
    }

    private init(source: PDFPage, transform: CGAffineTransform, size: CGSize) {
        self.source = source
        self.transform = transform
        super.init()
        let bounds = CGRect(origin: .zero, size: size)
        setBounds(bounds, for: .mediaBox)
        setBounds(bounds, for: .cropBox)
    }

    override func draw(with box: PDFDisplayBox, to context: CGContext) {
        context.saveGState()
        context.concatenate(transform)
        source.draw(with: .cropBox, to: context)
        context.restoreGState()
    }

    override func copy(with zone: NSZone? = nil) -> Any {
        // Keep the source page available when undo restores a removed sheet.
        StraightenedPage(source: source, transform: transform, size: bounds(for: .cropBox).size)
    }

    override func thumbnail(of size: CGSize, for box: PDFDisplayBox) -> UIImage {
        let page = bounds(for: box).size
        let scale = min(size.width / page.width, size.height / page.height)
        let target = CGSize(width: page.width * scale, height: page.height * scale)
        return UIGraphicsImageRenderer(size: target).image { renderer in
            let context = renderer.cgContext
            context.setFillColor(CGColor(gray: 1, alpha: 1))
            context.fill(CGRect(origin: .zero, size: target))
            context.translateBy(x: 0, y: target.height)
            context.scaleBy(x: scale, y: -scale)
            draw(with: box, to: context)
        }
    }
}

private struct PDFReader: View {
    let canvas: PDFCanvas
    let thumbnails: Thumbnails
    @Binding var showThumbnails: Bool
    let editor: PageDraft?
    @State private var currentSource = 1
    @State private var previewFailed = false
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var editing: Bool { editor?.editing == true }
    private var order: [Int] {
        if let editor, editor.editing { return editor.order }
        return canvas.originalOrder
    }

    var body: some View {
        GeometryReader { geometry in
            // Leave at least a phone-width page beside a docked rail.
            let overlay = geometry.size.width < (editing ? 550 : 520)
            let visible = showThumbnails && canvas.originalOrder.count > 1
            let width: CGFloat = editing ? 164 : (overlay ? 118 : 136)
            ZStack(alignment: .leading) {
                PDFSurface(canvas: canvas)
                    .overlay {
                        if previewFailed {
                            ContentUnavailableView("Page preview unavailable", systemImage: "doc.questionmark")
                                .background(Color(uiColor: .secondarySystemBackground))
                        }
                    }
                    .padding(.leading, visible && !overlay ? width : 0)
                    .accessibilityHidden(overlay && visible)
                if visible {
                    if overlay {
                        Color.black.opacity(0.16)
                            .onTapGesture { showThumbnails = false }
                            .accessibilityLabel("Hide thumbnails")
                            .accessibilityAddTraits(.isButton)
                    }
                    rail(overlay: overlay)
                        .frame(width: width)
                        .background(.regularMaterial)
                        .overlay(alignment: .trailing) { Divider() }
                        .transition(.move(edge: .leading))
                }
            }
            .clipped()
            .animation(reduceMotion ? nil : .easeInOut(duration: 0.18), value: visible)
        }
        .onChange(of: order, initial: true) { _, pages in
            // Keep the selected sheet in view as it moves. If removed,
            // select its successor or the new last sheet.
            let previous = canvas.order.firstIndex(of: currentSource) ?? 0
            let index = pages.firstIndex(of: currentSource) ?? min(previous, pages.count - 1)
            previewFailed = !canvas.preview(pages, at: index)
            if !previewFailed { currentSource = pages[index] }
        }
        .onReceive(NotificationCenter.default.publisher(for: .PDFViewPageChanged, object: canvas.pdf)
            .receive(on: RunLoop.main)) { _ in
            if let source = canvas.currentSource { currentSource = source }
        }
    }

    private func rail(overlay: Bool) -> some View {
        let pages = order
        return VStack(spacing: 0) {
            if let editor, !editing, editor.order == canvas.originalOrder {
                Button { editor.start() } label: {
                    Label("Edit", systemImage: "pencil")
                        .font(.subheadline.weight(.semibold))
                        .frame(maxWidth: .infinity, minHeight: 44)
                        .contentShape(Rectangle())
                }
                .disabled(editor.saving)
                .accessibilityLabel("Edit pages")
                .accessibilityIdentifier("reader.editPages")
                Divider()
            }
            ScrollViewReader { scroll in
                ScrollView {
                    LazyVStack(spacing: 14) {
                        ForEach(Array(pages.enumerated()), id: \.element) { index, source in
                            VStack(spacing: 6) {
                                pageButton(index: index, source: source, total: pages.count, overlay: overlay)
                                if let editor, editing {
                                    pageActions(editor, at: index, source: source, total: pages.count)
                                }
                            }
                            .id(source)
                        }
                    }
                    .padding(14)
                }
                .onAppear { scroll.scrollTo(currentSource, anchor: .center) }
                .onChange(of: editing) { scroll.scrollTo(currentSource, anchor: .center) }
                .onChange(of: pages) { scroll.scrollTo(currentSource) }
                .onChange(of: currentSource) { _, source in
                    withAnimation(reduceMotion ? nil : .easeOut(duration: 0.16)) { scroll.scrollTo(source) }
                }
            }
        }
    }

    private func pageButton(index: Int, source: Int, total: Int, overlay: Bool) -> some View {
        let selected = currentSource == source
        return Button {
            guard canvas.go(to: source) else { return }
            currentSource = source
            if overlay { showThumbnails = false }
        } label: {
            VStack(spacing: 7) {
                PageThumbnail(store: thumbnails, index: source - 1)
                    .frame(maxWidth: 106)
                    .padding(3)
                    .overlay {
                        if selected { RoundedRectangle(cornerRadius: 5).stroke(.tint, lineWidth: 2.5) }
                    }
                Text((index + 1).formatted())
                    .font(.caption.weight(selected ? .bold : .medium))
                    .monospacedDigit()
                    .foregroundStyle(selected ? AnyShapeStyle(.tint) : AnyShapeStyle(.secondary))
            }
            .frame(maxWidth: .infinity)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(previewFailed)
        .accessibilityLabel("Page \(index + 1) of \(total)")
        .accessibilityIdentifier("reader.page.\(index + 1)")
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    private func pageActions(_ editor: PageDraft, at index: Int, source: Int, total: Int) -> some View {
        HStack(spacing: 0) {
            Button {
                currentSource = source
                editor.move(from: index, to: index - 1)
            } label: { actionIcon("arrow.up") }
            .disabled(index == 0)
            .accessibilityLabel("Move page \(index + 1) up")
            .accessibilityIdentifier("reader.moveUp.\(index + 1)")
            Button {
                currentSource = source
                editor.move(from: index, to: index + 1)
            } label: { actionIcon("arrow.down") }
            .disabled(index + 1 == total)
            .accessibilityLabel("Move page \(index + 1) down")
            .accessibilityIdentifier("reader.moveDown.\(index + 1)")
            Button(role: .destructive) {
                currentSource = source
                editor.remove(at: index)
            } label: { actionIcon("trash") }
            .accessibilityLabel("Remove page \(index + 1)")
            .accessibilityIdentifier("reader.remove.\(index + 1)")
        }
        .buttonStyle(.borderless)
        .disabled(editor.saving || total < 2)
        .background(.thinMaterial, in: RoundedRectangle(cornerRadius: 12))
    }

    private func actionIcon(_ systemImage: String) -> some View {
        Image(systemName: systemImage)
            .font(.body.weight(.medium))
            .frame(width: 44, height: 44)
            .contentShape(Rectangle())
    }
}

private struct PDFSurface: UIViewRepresentable {
    let canvas: PDFCanvas
    func makeUIView(context: Context) -> PDFCanvas { canvas }
    func updateUIView(_ uiView: PDFCanvas, context: Context) {}
}

// Keep the same PDFView while the sidebar or split view changes width. Capture
// the destination before PDFKit relays out its pages, including any pinch zoom.
private final class PDFCanvas: UIView, PDFViewDelegate {
    let pdf = PDFView()
    let originalOrder: [Int]
    private(set) var order: [Int]
    private let original: PDFDocument
    private let data: Data
    private let corrections: [PageCorrection]
    private var document: PDFDocument
    private var openingPage = 0
    private var openingZoom: CGFloat = 1

    init(document: PDFDocument, data: Data, corrections: [PageCorrection]) {
        let pages = Array(1...document.pageCount)
        original = document
        originalOrder = pages
        order = pages
        self.data = data
        self.corrections = corrections
        self.document = document
        super.init(frame: .zero)
        pdf.displayMode = .singlePageContinuous
        pdf.displayDirection = .vertical
        pdf.backgroundColor = .secondarySystemBackground
        pdf.pageBreakMargins = UIEdgeInsets(top: 6, left: 10, bottom: 6, right: 10)
        pdf.delegate = self
        addSubview(pdf)
    }

    required init?(coder: NSCoder) { nil }

    func restorePosition(from previous: PDFCanvas) {
        if let source = previous.currentSource, let offset = originalOrder.firstIndex(of: source) {
            openingPage = offset
            openingZoom = previous.relativeZoom
        }
    }

    var currentSource: Int? {
        guard let page = pdf.currentPage, page.document === document else { return nil }
        let index = document.index(for: page)
        return order.indices.contains(index) ? order[index] : nil
    }

    func go(to source: Int) -> Bool {
        guard let index = order.firstIndex(of: source), index < document.pageCount,
              let page = document.page(at: index) else { return false }
        pdf.go(to: page)
        return true
    }

    // Open a working document lazily on the first change. Moves and removals
    // then operate on its page tree. Cancel simply reattaches the original.
    func preview(_ pages: [Int], at index: Int) -> Bool {
        guard pages.indices.contains(index) else { return false }
        guard pages != order else { return true }
        let selected = Set(pages)
        guard selected.count == pages.count,
              pages.allSatisfy({ (1...original.pageCount).contains($0) }) else { return false }
        let zoom = relativeZoom
        if pages == originalOrder {
            document = original
        } else {
            let draft: PDFDocument
            if document === original {
                guard let copy = previewPDF(data: data, corrections: corrections),
                      copy.pageCount == original.pageCount else { return false }
                draft = copy
            } else {
                draft = document
            }
            // A PDFPage has exactly one owning document. Only an undo of a
            // removal needs a copy. Validate all insertions before mutating.
            var restored = [Int: PDFPage]()
            for source in selected.subtracting(order) {
                guard let page = original.page(at: source - 1)?.copy() as? PDFPage else { return false }
                restored[source] = page
            }
            pdf.document = nil
            var working = order
            for offset in working.indices.reversed() where !selected.contains(working[offset]) {
                draft.removePage(at: offset)
                working.remove(at: offset)
            }
            for (offset, source) in pages.enumerated() {
                if let page = restored[source] {
                    draft.insert(page, at: offset)
                    working.insert(source, at: offset)
                } else if working[offset] != source, let other = working.firstIndex(of: source) {
                    draft.exchangePage(at: offset, withPageAt: other)
                    working.swapAt(offset, other)
                }
            }
            document = draft
        }
        order = pages
        openingPage = index
        if !pdf.frame.isEmpty {
            pdf.document = document
            fitPages(zoom: zoom, destination: nil, startAt: index)
        }
        return true
    }

    private var relativeZoom: CGFloat {
        pdf.document == nil ? 1 : pdf.scaleFactor / max(pdf.minScaleFactor, 0.001)
    }

    override func layoutSubviews() {
        super.layoutSubviews()
        guard !bounds.isEmpty, pdf.frame != bounds else { return }
        let opening = pdf.document == nil
        let destination = pdf.currentDestination
        let zoom = opening ? openingZoom : relativeZoom
        pdf.frame = bounds
        if opening { pdf.document = document }
        fitPages(zoom: zoom, destination: destination, startAt: opening ? openingPage : nil)
    }

    private func fitPages(zoom: CGFloat, destination: PDFDestination?, startAt index: Int?) {
        pdf.layoutDocumentView()
        let fit = pdf.scaleFactorForSizeToFit
        guard fit.isFinite, fit > 0 else { return }
        pdf.minScaleFactor = fit
        pdf.maxScaleFactor = max(fit * 6, 4)
        pdf.scaleFactor = fit * zoom
        if let destination {
            destination.zoom = pdf.scaleFactor
            pdf.go(to: destination)
        } else if let index, let page = document.page(at: index) {
            // Zooming a wide view to fit can center it halfway down the sheet.
            // Use the visual top-left corner even if the PDF page is rotated.
            let rect = pdf.convert(page.bounds(for: pdf.displayBox), from: page)
            let start = pdf.convert(rect.origin, to: page)
            pdf.go(to: PDFDestination(page: page, at: start))
        }
    }

    // External links in imported documents should not leave the reader.
    nonisolated func pdfViewWillClick(onLink sender: PDFView, with url: URL) {}
}

// Rendering uses a separate PDFDocument, serialized off the UI thread.
private actor Thumbnails {
    let id: Int64
    let revision: String?
    let data: Data
    let corrections: [PageCorrection]
    private lazy var document = previewPDF(data: data, corrections: corrections)

    init(id: Int64, revision: String?, data: Data, corrections: [PageCorrection]) {
        self.id = id
        self.revision = revision
        self.data = data
        self.corrections = corrections
    }

    nonisolated func key(_ index: Int) -> ThumbnailKey {
        ThumbnailKey(id: id, revision: revision, kind: .page(index, corrected: !corrections.isEmpty))
    }

    func render(_ index: Int) -> UIImage? {
        guard !Task.isCancelled, let document, (0..<document.pageCount).contains(index) else { return nil }
        return document.page(at: index)?.thumbnail(of: ThumbnailKey.pageSize, for: .cropBox)
    }
}

private struct PageThumbnail: View {
    @Environment(Library.self) private var library
    let store: Thumbnails
    let index: Int
    @State private var image: UIImage?

    var body: some View {
        let key = store.key(index)
        Group {
            if let image {
                Image(uiImage: image).resizable().scaledToFit()
            } else {
                Color.white.aspectRatio(0.75, contentMode: .fit)
            }
        }
        .clipShape(RoundedRectangle(cornerRadius: 2))
        .shadow(color: .black.opacity(0.17), radius: 2, y: 1)
        .task(id: key) {
            let thumbnail = try? await library.readerCache.thumbnails.image(for: key) { [store, index] in
                guard let image = await store.render(index) else { throw LoomAPIError.invalidResponse }
                return image
            }
            if !Task.isCancelled { image = thumbnail }
        }
        .onDisappear { image = nil }
    }
}

private struct ZoomableImage: UIViewRepresentable {
    let image: UIImage
    let angle: CGFloat
    func makeUIView(context: Context) -> ImageCanvas { ImageCanvas(image: image, angle: angle) }
    func updateUIView(_ uiView: ImageCanvas, context: Context) {}
}

private final class ImageCanvas: UIScrollView, UIScrollViewDelegate {
    private let picture: UIView
    private var lastSize: CGSize = .zero

    init(image: UIImage, angle: CGFloat) {
        let view = UIImageView(image: image)
        view.isAccessibilityElement = true
        view.accessibilityLabel = "Document image"
        view.accessibilityIdentifier = "reader.image"
        view.accessibilityTraits = .image
        if angle == 0 {
            picture = view
        } else {
            // Keep the zoom transform separate from the scan's rotation.
            view.transform = CGAffineTransform(rotationAngle: angle)
            let surface = UIView(frame: CGRect(origin: .zero, size: view.frame.size))
            surface.backgroundColor = .white
            view.center = CGPoint(x: surface.bounds.midX, y: surface.bounds.midY)
            surface.addSubview(view)
            picture = surface
        }
        super.init(frame: .zero)
        contentInsetAdjustmentBehavior = .never
        delegate = self
        addSubview(picture)
        let tap = UITapGestureRecognizer(target: self, action: #selector(toggleZoom))
        tap.numberOfTapsRequired = 2
        addGestureRecognizer(tap)
    }

    required init?(coder: NSCoder) { nil }

    override func layoutSubviews() {
        super.layoutSubviews()
        guard !bounds.isEmpty, bounds.size != lastSize else { return }
        lastSize = bounds.size
        let relativeZoom = zoomScale / minimumZoomScale
        let size = picture.bounds.size
        let fit = min(bounds.width / size.width, bounds.height / size.height)
        minimumZoomScale = fit
        maximumZoomScale = max(4, fit * 6)
        zoomScale = relativeZoom * fit
        scrollViewDidZoom(self)
    }

    func viewForZooming(in scrollView: UIScrollView) -> UIView? { picture }

    func scrollViewDidZoom(_ scrollView: UIScrollView) {
        let x = max(0, (bounds.width - picture.frame.width) / 2)
        let y = max(0, (bounds.height - picture.frame.height) / 2)
        contentInset = UIEdgeInsets(top: y, left: x, bottom: y, right: x)
    }

    @objc private func toggleZoom(_ tap: UITapGestureRecognizer) {
        if zoomScale > minimumZoomScale * 1.01 {
            setZoomScale(minimumZoomScale, animated: true)
        } else {
            let center = tap.location(in: picture)
            let width = bounds.width / (minimumZoomScale * 2.5)
            let height = bounds.height / (minimumZoomScale * 2.5)
            zoom(to: CGRect(x: center.x - width / 2, y: center.y - height / 2, width: width, height: height), animated: true)
        }
    }
}
