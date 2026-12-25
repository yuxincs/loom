import CoreGraphics
import Foundation

enum OCRBlock: Sendable {
    enum Style: Sendable {
        case paragraph, heading(Int), list(String, Int), quote, code
    }

    enum Piece: Sendable {
        case text(AttributedString)
        case image(Figure)
    }

    struct Figure: Sendable, Equatable {
        enum Source: Sendable, Equatable {
            case asset(Int64)
            case embedded(String)
        }
        var source: Source
        var alt: String
        var size: CGSize?
    }

    struct Cell: Sendable {
        var pieces: [Piece] = []
        var header = false
        var span = 1
        var alignment: PresentationIntent.TableColumn.Alignment = .left
    }

    case flow(Style, [Piece])
    case table([[Cell]])
    case divider
}

// Foundation parses Markdown without rendering it. Translate its block intents
// to native views and retain only inline font treatments, never links or URLs.
struct OCRContent: Equatable, Sendable {
    let markdown: String
    let images: [DocumentImage]

    func blocks() async -> [OCRBlock] {
        var parser = OCRParser(images: images)
        return parser.parse(markdown)
    }
}

private struct OCRParser {
    typealias Attributes = AttributeScopes.FoundationAttributes
    typealias Cell = OCRBlock.Cell
    typealias Piece = OCRBlock.Piece

    private var manifest: [String: ArraySlice<DocumentImage>]

    init(images: [DocumentImage]) {
        manifest = Dictionary(grouping: images, by: \.src).mapValues { $0[...] }
    }

    mutating func parse(_ source: String) -> [OCRBlock] {
        guard let text = try? AttributedString(markdown: source, options: .init(
            allowsExtendedAttributes: false, failurePolicy: .returnPartiallyParsedIfPossible
        )) else { return [.flow(.paragraph, [.text(AttributedString(source))])] }

        var blocks = [OCRBlock]()
        var rows = [[Cell]]()
        var tableID: Int?
        var rowID: Int?
        for (intent, range) in text.runs[Attributes.PresentationIntentAttribute.self] {
            if Task.isCancelled { return [] }
            let parts = intent?.components ?? []
            let slice = text[range]
            if !rows.isEmpty && tableID != parts.last?.identity {
                blocks.append(.table(rows))
                rows = []
            }
            if case .table(let columns) = parts.last?.kind,
               case .tableCell(let column) = parts.first?.kind, columns.indices.contains(column) {
                let row = parts[1]
                tableID = parts.last?.identity
                if rows.isEmpty || rowID != row.identity {
                    rows.append([])
                    rowID = row.identity
                }
                // Foundation omits empty cells. Keep subsequent values in their columns.
                let i = rows.count - 1
                while rows[i].count < column { rows[i].append(Cell()) }
                rows[i].append(Cell(pieces: pieces(slice), header: row.kind == .tableHeaderRow,
                                    alignment: columns[column].alignment))
                continue
            }
            if parts.isEmpty {
                blocks += htmlBlocks(String(slice.characters))
                continue
            }
            var style: OCRBlock.Style = .paragraph
            switch parts.first?.kind {
            case .thematicBreak:
                blocks.append(.divider)
                continue
            case .header(let level):
                style = .heading(level)
            case .codeBlock:
                style = .code
            default:
                if case .listItem(let ordinal) = parts.dropFirst().first?.kind {
                    let ordered = parts.dropFirst(2).first?.kind == .orderedList
                    style = .list(ordered ? "\(ordinal)." : "•", max(0, (parts.count - 3) / 2))
                } else if parts.last?.kind == .blockQuote {
                    style = .quote
                }
            }
            var content = pieces(slice)
            if case .list(_, let depth) = style, case .text(var value) = content.first {
                let prefix = String(value.characters.prefix(4)).lowercased()
                if prefix == "[x] " || prefix == "[ ] " {
                    style = .list(prefix == "[x] " ? "☑" : "☐", depth)
                    value.characters.removeFirst(4)
                    content[0] = .text(value)
                }
            }
            if !content.isEmpty { blocks.append(.flow(style, content)) }
        }
        if !rows.isEmpty { blocks.append(.table(rows)) }
        return blocks
    }

    private mutating func pieces(_ slice: AttributedSubstring) -> [Piece] {
        var result = [Piece]()
        var text = AttributedString()
        func flush() {
            if text.characters.contains(where: { !$0.isWhitespace }) { result.append(.text(text)) }
            text = AttributedString()
        }
        for run in slice.runs {
            let value = String(slice[run.range].characters)
            let intent = run[Attributes.InlinePresentationIntentAttribute.self] ?? []
            if let url = run[Attributes.ImageURLAttribute.self] {
                flush()
                result += image(src: url.absoluteString, alt: value)
            } else if intent.contains(.inlineHTML) || intent.contains(.blockHTML) {
                flush()
                result += htmlPieces(value)
            } else {
                var part = AttributedString(value)
                part[Attributes.InlinePresentationIntentAttribute.self] = intent
                text += part
            }
        }
        flush()
        return result
    }

    // MiniCPM restarts image numbering across sections. Resolve occurrences in
    // reading order, including table cells, before the lazy views are created.
    private mutating func image(src: String, alt: String) -> [Piece] {
        let label = alt == "\u{fffc}" || alt.lowercased() == "image" ? "" : alt
        if let image = manifest[src]?.first {
            if (manifest[src]?.count ?? 0) > 1 { manifest[src]?.removeFirst() }
            let size = CGSize(width: image.width, height: image.height)
            return [.image(.init(source: .asset(image.id), alt: label, size: size))]
        }
        if src.utf8.count <= 12 * 1024 * 1024,
           let prefix = src.firstMatch(of: #/(?i)^data:image\/(?:png|jpeg);base64,/#) {
            return [.image(.init(source: .embedded(String(src[prefix.range.upperBound...])), alt: label))]
        }
        return label.isEmpty ? [] : [.text(AttributedString(label))]
    }

    // Only read the table structure, plain text and image keys. No WebKit,
    // HTML importer, CSS evaluation or network-capable URL handling is involved.
    private mutating func htmlBlocks(_ html: String) -> [OCRBlock] {
        let source = html.replacing(#/(?is)<(script|style|iframe|object|svg|form|template)\b[^>]*>.*?<\/\1\s*>/#, with: "")
        var blocks = [OCRBlock]()
        var start = source.startIndex
        for table in source.matches(of: #/(?is)<table\b[^>]*>(.*?)<\/table\s*>/#) {
            let before = htmlPieces(String(source[start..<table.range.lowerBound]))
            if !before.isEmpty { blocks.append(.flow(.paragraph, before)) }
            var rows = [[Cell]]()
            for row in table.1.matches(of: #/(?is)<tr\b[^>]*>(.*?)<\/tr\s*>/#) {
                var cells = [Cell]()
                for cell in row.1.matches(of: #/(?is)<(td|th)\b([^>]*)>(.*?)<\/t[dh]\s*>/#) {
                    let attrs = attributes(cell.2)
                    let span = min(100, max(1, Int(attrs["colspan"] ?? "") ?? 1))
                    let align = attrs["align"]?.lowercased()
                    cells.append(Cell(pieces: htmlPieces(String(cell.3)), header: cell.1.lowercased() == "th",
                                      span: span, alignment: align == "right" ? .right : align == "center" ? .center : .left))
                }
                if !cells.isEmpty { rows.append(cells) }
            }
            if !rows.isEmpty { blocks.append(.table(rows)) }
            start = table.range.upperBound
        }
        let tail = htmlPieces(String(source[start...]))
        if !tail.isEmpty { blocks.append(.flow(.paragraph, tail)) }
        return blocks
    }

    private mutating func htmlPieces(_ html: String) -> [Piece] {
        var result = [Piece]()
        var start = html.startIndex
        func appendText(_ raw: Substring) {
            let plain = raw.replacing(#/(?i)<(?:br|\/p)\b[^>]*>/#, with: "\n")
                .replacing(#/<[^>]+>/#, with: "").trimmingCharacters(in: .whitespacesAndNewlines)
            guard !plain.isEmpty else { return }
            var text = (try? AttributedString(markdown: plain, options: .init(
                allowsExtendedAttributes: false, interpretedSyntax: .inlineOnlyPreservingWhitespace
            ))) ?? AttributedString(plain)
            text[Attributes.LinkAttribute.self] = nil
            text[Attributes.ImageURLAttribute.self] = nil
            result.append(.text(text))
        }
        for tag in html.matches(of: #/(?i)<img\b([^>]*)>/#) {
            appendText(html[start..<tag.range.lowerBound])
            let attrs = attributes(tag.1)
            result += image(src: attrs["src"] ?? "", alt: attrs["alt"] ?? "")
            start = tag.range.upperBound
        }
        appendText(html[start...])
        return result
    }

    private func attributes(_ source: Substring) -> [String: String] {
        var result = [String: String]()
        for attr in source.matches(of: #/(?i)\s(src|alt|align|colspan)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))/#) {
            result[attr.1.lowercased()] = String(attr.2 ?? attr.3 ?? attr.4 ?? "")
        }
        return result
    }
}
