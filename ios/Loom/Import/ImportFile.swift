import ImageIO
import PDFKit
import UniformTypeIdentifiers
import UIKit

struct ImportFile: Sendable {
    enum Format: String, Codable {
        case pdf, jpg, png
    }

    let data: Data
    let name: String
    let format: Format
    let thumbnail: UIImage
    let pages: Int?

    private static let maxBytes = 32 * 1024 * 1024
    private static let maxPixels = 40_000_000
    private static let pageRange = 1...100

    static func fromFiles(_ url: URL) async throws -> ImportFile {
        let scoped = url.startAccessingSecurityScopedResource()
        defer { if scoped { url.stopAccessingSecurityScopedResource() } }
        // Let Files materialize cloud documents before reading a bounded copy.
        var coordinationError: NSError?
        var bytes: Data?
        NSFileCoordinator().coordinate(
            readingItemAt: url, options: .withoutChanges, error: &coordinationError
        ) { localURL in
            guard let handle = try? FileHandle(forReadingFrom: localURL) else { return }
            defer { try? handle.close() }
            bytes = try? handle.read(upToCount: maxBytes + 1)
        }
        if let coordinationError { throw coordinationError }
        guard let bytes else { throw ImportFailure.unreadable }
        return try read(bytes, name: url.lastPathComponent)
    }

    static func read(_ data: Data, name: String) throws -> ImportFile {
        guard data.count <= maxBytes else { throw ImportFailure.tooLarge }
        if data.starts(with: "%PDF-".utf8) {
            guard let pdf = PDFDocument(data: data), !pdf.isLocked,
                  pageRange.contains(pdf.pageCount), let page = pdf.page(at: 0)
            else { throw ImportFailure.invalidPDF }
            return ImportFile(
                data: data, name: name, format: .pdf,
                thumbnail: page.thumbnail(of: CGSize(width: 240, height: 300), for: .cropBox),
                pages: pdf.pageCount
            )
        }
        let image = try ImageSource(data)
        guard let format = image.format else { throw ImportFailure.unreadable }
        guard image.fits else { throw ImportFailure.tooManyPixels }
        return ImportFile(
            data: data, name: name, format: format,
            thumbnail: try image.thumbnail(maxSize: 300), pages: nil
        )
    }

    static func fromPhoto(_ data: Data) async throws -> ImportFile {
        let image = try ImageSource(data)
        if let format = image.format, image.fits, data.count <= maxBytes {
            return try read(data, name: "Photo.\(format.rawValue)")
        }

        // Photos may supply HEIF, RAW or a full-resolution 48 MP capture.
        let preview = try image.thumbnail(maxSize: 6000)
        guard let jpeg = preview.jpegData(compressionQuality: 0.9) else {
            throw ImportFailure.unreadable
        }
        return try read(jpeg, name: "Photo.jpg")
    }

    static func fromScan(pageCount: Int, imageAt: @MainActor @Sendable (Int) -> UIImage) async throws -> ImportFile {
        guard pageRange.contains(pageCount) else { throw ImportFailure.invalidPDF }
        let data = NSMutableData()
        guard let consumer = CGDataConsumer(data: data),
              let context = CGContext(consumer: consumer, mediaBox: nil, nil)
        else { throw ImportFailure.unreadable }
        for index in 0..<pageCount {
            try Task.checkCancellation()
            let image = await imageAt(index)
            try autoreleasepool {
                let size = image.size
                let scale = 792 / max(size.width, size.height)
                var page = CGRect(x: 0, y: 0, width: size.width * scale, height: size.height * scale)
                // Bake orientation into the pixels. PDF consumers may ignore
                // JPEG orientation, and a scan may mix portrait and landscape.
                let format = UIGraphicsImageRendererFormat()
                format.opaque = true
                format.scale = min(image.scale, 2400 / max(size.width, size.height))
                let renderer = UIGraphicsImageRenderer(size: size, format: format)
                let jpeg = renderer.jpegData(withCompressionQuality: 0.82) { _ in
                    image.draw(in: CGRect(origin: .zero, size: size))
                }
                guard let source = CGDataProvider(data: jpeg as CFData),
                      let pageImage = CGImage(
                        jpegDataProviderSource: source, decode: nil,
                        shouldInterpolate: true, intent: .defaultIntent
                      )
                else { throw ImportFailure.unreadable }
                let box = Data(bytes: &page, count: MemoryLayout<CGRect>.size)
                context.beginPDFPage([kCGPDFContextMediaBox: box] as CFDictionary)
                context.draw(pageImage, in: page)
                context.endPDFPage()
            }
            guard data.length <= maxBytes else { throw ImportFailure.tooLarge }
        }
        context.closePDF()
        return try read(data as Data, name: "Scan.pdf")
    }

    private struct ImageSource {
        let source: CGImageSource
        let format: Format?
        let fits: Bool

        init(_ data: Data) throws {
            guard let source = CGImageSourceCreateWithData(data as CFData, nil),
                  let type = CGImageSourceGetType(source) as String?,
                  let info = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any],
                  let width = info[kCGImagePropertyPixelWidth] as? Int, width > 0,
                  let height = info[kCGImagePropertyPixelHeight] as? Int, height > 0
            else { throw ImportFailure.unreadable }
            self.source = source
            fits = width <= maxPixels / height
            switch type {
            case UTType.jpeg.identifier: format = .jpg
            case UTType.png.identifier: format = .png
            default: format = nil
            }
        }

        func thumbnail(maxSize: Int) throws -> UIImage {
            let options: [CFString: Any] = [
                kCGImageSourceCreateThumbnailFromImageAlways: true,
                kCGImageSourceCreateThumbnailWithTransform: true,
                kCGImageSourceThumbnailMaxPixelSize: maxSize
            ]
            guard let image = CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary)
            else { throw ImportFailure.unreadable }
            return UIImage(cgImage: image)
        }
    }
}

enum ImportFailure: LocalizedError {
    case tooLarge, invalidPDF, tooManyPixels, unreadable

    var errorDescription: String? {
        switch self {
        case .tooLarge: "Choose a file up to 32 MiB or scan fewer pages."
        case .invalidPDF: "Choose an unlocked PDF with 1–100 pages."
        case .tooManyPixels: "Choose an image up to 40 megapixels."
        case .unreadable: "Loom couldn’t read this document. Choose another file or scan it again."
        }
    }
}
