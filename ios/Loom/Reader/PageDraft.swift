import Foundation
import Observation

/// Original sheet numbers stay fixed. The PDF, transcript and save request
/// all read the same order. Undo records just the sheet that moved.
@MainActor @Observable
final class PageDraft {
    private struct Change {
        let page: Int
        let from: Int
        let to: Int?
    }

    let revision: String
    private let sheets: [OCRContent]
    private let original: [Int]
    private var changes: [Change] = []
    private(set) var order: [Int]
    private(set) var editing = false
    var saving = false
    var dirty: Bool { order != original }
    var canUndo: Bool { !saving && !changes.isEmpty }

    init?(_ document: LoomDocumentDetail) {
        guard document.original, document.mime == "application/pdf", document.status == "ready",
              let revision = document.revision, !revision.isEmpty,
              let count = document.pages, count > 1,
              let text = Self.split(document, count: count) else { return nil }
        var figures = [[DocumentImage]](repeating: [], count: count)
        for image in document.images {
            guard let page = image.page, (1...count).contains(page) else { return nil }
            figures[page - 1].append(image)
        }
        self.revision = revision
        sheets = zip(text, figures).map { OCRContent(markdown: $0, images: $1) }
        original = Array(1...count)
        order = original
    }

    func start() { editing = true }

    func move(from: Int, to: Int) {
        guard editing, !saving, from != to, order.indices.contains(from), order.indices.contains(to) else { return }
        let page = order.remove(at: from)
        order.insert(page, at: to)
        changes.append(Change(page: page, from: from, to: to))
    }

    func remove(at index: Int) {
        guard editing, !saving, order.count > 1, order.indices.contains(index) else { return }
        changes.append(Change(page: order.remove(at: index), from: index, to: nil))
    }

    func undo() {
        guard !saving, let change = changes.popLast() else { return }
        if let to = change.to { order.remove(at: to) }
        order.insert(change.page, at: change.from)
    }

    func cancel() {
        guard !saving else { return }
        order = original
        changes.removeAll()
        editing = false
    }

    var transcript: OCRContent {
        let pages = order.map { sheets[$0 - 1] }
        return OCRContent(
            markdown: pages.map(\.markdown).filter { !$0.isEmpty }.joined(separator: "\n\n"),
            images: pages.flatMap(\.images)
        )
    }

    private static func split(_ doc: LoomDocumentDetail, count: Int) -> [String]? {
        var pages = [String]()
        if let ranges = doc.pageRanges, !ranges.isEmpty {
            guard ranges.count == count else { return nil }
            // Core offsets count Unicode scalars, including combining marks.
            let text = doc.content.unicodeScalars
            var cursor = text.startIndex
            var end = 0
            for range in ranges {
                guard range.page == pages.count + 1, range.start >= end, range.end >= range.start,
                      let from = text.index(cursor, offsetBy: range.start - end, limitedBy: text.endIndex),
                      let to = text.index(from, offsetBy: range.end - range.start, limitedBy: text.endIndex),
                      text[cursor..<from].allSatisfy({ $0.properties.isWhitespace }) else { return nil }
                pages.append(String(text[from..<to]))
                cursor = to
                end = range.end
            }
            guard cursor == text.endIndex else { return nil }
        } else {
            // Older OCR sometimes lost breaks at batch boundaries. Require
            // exactly one section per physical page, including blank sheets.
            let marker = "<!-- page-break -->"
            let lines = doc.content.replacingOccurrences(of: "\r\n", with: "\n").components(separatedBy: "\n")
            var start = 0
            for (index, line) in lines.enumerated() where line.hasPrefix(marker) &&
                line.dropFirst(marker.count).allSatisfy({ $0 == " " || $0 == "\t" }) {
                pages.append(lines[start..<index].joined(separator: "\n").trimmingCharacters(in: .whitespacesAndNewlines))
                start = index + 1
            }
            pages.append(lines[start...].joined(separator: "\n").trimmingCharacters(in: .whitespacesAndNewlines))
            guard pages.count == count else { return nil }
        }
        return pages
    }
}
