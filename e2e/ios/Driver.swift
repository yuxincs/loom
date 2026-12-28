import XCTest

#if targetEnvironment(simulator)

/// Native diagnostics receive IDs from this simulator’s completed uploads.
private struct Fixtures: Decodable {
    let documents: [String: Int64]
}

/// Go sends one action at a time and owns all shared expectations.
private struct Input: Decodable {
    enum Action: String, Decodable {
        case start, relaunch, search, open, read, collect, createCollection, checkCollection, deleteCollection
        case page, reprocess, upload, inspectScan, checkDuplicate, duplicates, merge, editPages, deleteCreated
    }

    let action: Action
    let ids: [String: Int64]?
    let query, document, name, description, file, title: String?
    let number: Int?
    let documents: [String]?
    let order: [Int]?
}

private struct Reply: Decodable {
    let done: Bool?
    let seq: Int?
    let scenario: String?
    let input: Input?
}

private struct DriverError: Error, CustomStringConvertible {
    let description: String
    init(_ message: String) { description = message }
}

/// Keep the capability URL inside this runner. Do not follow redirects,
/// use ambient credentials or include a failed request URL in test logs.
private final class LocalDriver: NSObject, URLSessionTaskDelegate {
    let endpoint: URL

    init(environment: [String: String]) throws {
        guard let address = environment["LOOM_DRIVER_URL"],
              address.wholeMatch(of: /http:\/\/127\.0\.0\.1:[1-9][0-9]{0,4}\/[A-Za-z0-9_-]+\/(?:iphone|ipad)/) != nil,
              let endpoint = URL(string: address), let port = endpoint.port, port <= 65535 else {
            throw DriverError("Use the loopback test driver from go run ./e2e --ios")
        }
        self.endpoint = endpoint
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    func session() -> URLSession {
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]
        config.httpShouldSetCookies = false
        config.urlCredentialStorage = nil
        config.urlCache = nil
        // Go may still be checking indexing and storage before the next action.
        config.timeoutIntervalForRequest = 60
        config.timeoutIntervalForResource = 65
        return URLSession(configuration: config, delegate: self, delegateQueue: nil)
    }

    func exchange(_ payload: Data, using session: URLSession) async throws -> Reply {
        var request = URLRequest(url: endpoint)
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = payload
        let data: Data, response: URLResponse
        do {
            (data, response) = try await session.data(for: request)
        } catch {
            throw DriverError("Test driver connection failed (code \((error as NSError).code))")
        }
        guard let http = response as? HTTPURLResponse else { throw DriverError("Invalid test driver response") }
        guard http.statusCode == 200 else {
            let key = endpoint.deletingLastPathComponent().lastPathComponent
            let detail = String(decoding: data, as: UTF8.self).replacingOccurrences(of: key, with: "[redacted]")
            throw DriverError("Test driver returned HTTP \(http.statusCode) · \(detail.prefix(1200))")
        }
        return try JSONDecoder().decode(Reply.self, from: data)
    }
}

/// Run with go run ./e2e --ios. Only the Go harness provisions the library,
/// certificate, login and disposable simulators.
@MainActor final class LoomUITests: XCTestCase {
    let app = XCUIApplication()
    private(set) var documents: [String: Int64] = [:]
    private var currentStep = ""

    private typealias Observation = [String: Any]
    private struct Temporary {
        let id: Int64
        let imported: Bool
    }
    private var copy: Temporary?
    private var collection: String?

    private func setDocuments(_ ids: [String: Int64]) throws {
        guard ids.values.allSatisfy({ $0 > 0 }), Set(ids.values).count == ids.count else {
            throw DriverError("\(currentStep) Invalid or repeated fixture IDs")
        }
        documents = ids
    }

    private var librarySummary: XCUIElement {
        app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier == 'library.count' OR label IN {'No documents yet', 'Empty collection'}"
        )).firstMatch
    }

    func openLibrary(shared: Bool = false) throws {
        continueAfterFailure = false
        let environment = ProcessInfo.processInfo.environment
        if !shared {
            let input = try XCTUnwrap(environment["LOOM_TEST_PLAN"], "Use go run ./e2e --ios")
            let fixtures = try JSONDecoder().decode(Fixtures.self, from: Data(input.utf8))
            try setDocuments(fixtures.documents)
            XCTAssertFalse(documents.isEmpty)
        }
        let server = try XCTUnwrap(environment["LOOM_TEST_URL"])
        let token = try XCTUnwrap(environment["LOOM_TEST_TOKEN"])
        guard server.wholeMatch(of: /https:\/\/127\.0\.0\.1:\d+/) != nil else {
            XCTFail("Expected the temporary loopback library")
            return
        }
        app.launchArguments = ["-AppleLanguages", "(en)", "-AppleLocale", "en_US"]
        app.launch()
        let address = app.textFields["login.server"]
        if librarySummary.waitForExistence(timeout: 2) { return }
        wait(address)
        capture("Connect")
        address.tap()
        address.typeText(server)
        let password = app.secureTextFields["login.token"]
        password.tap()
        // Use Go to submit as one keyboard interaction. A software keyboard
        // returning after XCTest types on iPad can move the form mid-tap.
        password.typeText(token + "\n")
        wait(librarySummary)
        let savePassword = app.sheets["Save Password?"]
        if savePassword.waitForExistence(timeout: 7) { savePassword.buttons["Not Now"].tap() }
        capture("Documents")
    }

    func testSharedScenarios() async throws {
        let driver = try LocalDriver(environment: ProcessInfo.processInfo.environment)
        let session = driver.session()
        defer { session.invalidateAndCancel() }
        try openLibrary(shared: true)
        var sequence = 0
        var observation: Observation = [:]
        while true {
            let message = try JSONSerialization.data(withJSONObject: ["seq": sequence, "result": observation])
            let command = try await driver.exchange(message, using: session)
            if command.done == true {
                guard sequence > 0 else { throw DriverError("No UI commands received") }
                return
            }
            guard command.seq == sequence + 1, let scenario = command.scenario, let input = command.input else {
                throw DriverError("Invalid UI command after \(currentStep)")
            }
            guard sequence > 0 || input.action == .start else {
                throw DriverError("Expected a scenario start before the first action")
            }
            sequence += 1
            currentStep = "\(scenario) · \(sequence) \(input.action.rawValue)"
            observation = try XCTContext.runActivity(named: currentStep) { _ in
                try perform(input, first: sequence == 1)
            }
        }
    }

    private func perform(_ input: Input, first: Bool) throws -> Observation {
        switch input.action {
        case .start, .relaunch:
            if input.action == .start {
                try setDocuments(XCTUnwrap(input.ids, currentStep))
            }
            // The first launch already signed in to the disposable library.
            if !first { relaunch() }
            return ["count": try countDocuments()]
        case .search:
            return try search(XCTUnwrap(input.query, currentStep))
        case .open:
            closeReaderIfNeeded()
            open(try XCTUnwrap(input.document, currentStep))
            return try currentDocument().observation
        case .read:
            return try readTranscript()
        case .collect, .createCollection:
            let name = try XCTUnwrap(input.name, currentStep)
            let description = input.action == .createCollection ? try XCTUnwrap(input.description, currentStep) : nil
            let label = try createCollection(name, description: description)
            collection = name
            return ["collection": label]
        case .checkCollection:
            let name = try XCTUnwrap(input.name, currentStep)
            sidebar()
            let entry = app.buttons.matching(NSPredicate(
                format: "identifier BEGINSWITH 'sidebar.collection.' AND label CONTAINS %@", name
            )).firstMatch
            wait(entry)
            entry.tap()
            wait(app.navigationBars[name])
            return try listedDocuments()
        case .deleteCollection:
            let name = try XCTUnwrap(input.name, currentStep)
            guard name == collection, app.navigationBars[name].exists else {
                throw DriverError("\(currentStep) Refusing to delete an unrelated collection")
            }
            tap("library.options")
            tap("library.edit")
            tap("collection.delete")
            tap("collection.confirmDelete")
            wait(app.navigationBars["Documents"])
            collection = nil
            return ["count": try countDocuments()]
        case .page:
            return ["page": try selectPage(XCTUnwrap(input.number, currentStep))]
        case .reprocess:
            tap("reader.more")
            tap("reader.reprocess")
            wait(app.descendants(matching: .any)["reader.reprocessed"], seconds: 20)
            return try currentDocument().observation
        case .upload:
            return try upload(XCTUnwrap(input.file, currentStep), title: XCTUnwrap(input.title, currentStep))
        case .inspectScan:
            return try inspectScan()
        case .checkDuplicate:
            tap("reader.duplicates")
            let first = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'duplicates.open.'")).firstMatch
            wait(first)
            capture("Possible duplicates")
            first.tap()
            wait(app.buttons["reader.share"])
            return try currentDocument().observation
        case .duplicates:
            relaunch()
            wait(app.descendants(matching: .any)["library.count"])
            select("sidebar.duplicates")
            wait(app.navigationBars["Duplicates"])
            return try listedDocuments()
        case .merge:
            try merge(XCTUnwrap(input.documents, currentStep))
            let doc = try currentDocument()
            try rememberCopy(doc, imported: false)
            return doc.observation
        case .editPages:
            guard let copy, try generatedDocumentID() == copy.id else {
                throw DriverError("\(currentStep) Refusing to edit an unrelated document")
            }
            try editPages(XCTUnwrap(input.order, currentStep))
            return try currentDocument().observation
        case .deleteCreated:
            let created = try XCTUnwrap(copy, "\(currentStep) No temporary document")
            try deleteCopy(created.id)
            copy = nil
            if created.imported {
                // A completed upload must not resume when reopening this sheet.
                select("sidebar.all")
                tap("library.import")
                wait(app.buttons["Choose File"])
                tap("Cancel")
            }
            return ["count": try countDocuments()]
        }
    }

    // MARK: - Library and reader

    private func number(_ identifier: String, prefix: String) throws -> Int64 {
        guard identifier.hasPrefix(prefix), let n = Int64(identifier.dropFirst(prefix.count)), n > 0 else {
            throw DriverError("\(currentStep) Invalid \(prefix) identifier \(identifier)")
        }
        return n
    }

    func id(_ name: String) -> Int64 {
        if name == "$created", let copy { return copy.id }
        guard let id = documents[name] else {
            XCTFail("\(currentStep) Unknown document \(name)")
            return -1
        }
        return id
    }

    func card(_ name: String) -> XCUIElement {
        app.buttons["document.\(id(name))"]
    }

    func open(_ name: String) {
        tap("document.\(id(name))")
        wait(app.buttons["reader.share"])
    }

    private var results: XCUIElementQuery {
        app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'document.'"))
    }

    private func countDocuments() throws -> Int {
        let count = librarySummary
        wait(count)
        if count.identifier != "library.count" { return 0 }
        return try XCTUnwrap(Int(count.label.filter(\.isNumber)), currentStep)
    }

    private func listedDocuments() throws -> Observation {
        let count = try countDocuments()
        if count > 0 { wait(results.firstMatch) }
        let ids = try results.allElementsBoundByIndex.map { try number($0.identifier, prefix: "document.") }
        return ["documents": ids, "count": count]
    }

    private func search(_ query: String) throws -> Observation {
        closeReaderIfNeeded()
        let field = app.searchFields.firstMatch
        wait(field)
        let clear = field.buttons["Clear text"]
        if clear.exists && clear.isHittable {
            clear.tap()
            // Restoring the unfiltered grid can dismiss the keyboard on
            // iPad. Let the library finish loading before focusing again.
            wait(librarySummary)
        }
        field.tap()
        field.typeText(query)
        // A long, horizontally scrolled query can hide the clear button.
        // Select the whole field, independent of cursor position.
        if field.value as? String != query {
            field.tap()
            field.typeKey("a", modifierFlags: .command)
            field.typeText(query)
        }
        guard field.value as? String == query else {
            throw DriverError("\(currentStep) Search field did not accept \(query)")
        }

        // The library only shows a summary or an empty state when its loaded
        // filter matches the current field. Neither is present during debounce.
        let outcome = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier == 'library.count' OR label BEGINSWITH[c] 'No Results'"
        )).firstMatch
        wait(outcome)
        let summary = try outcome.snapshot()
        capture("Search")
        guard summary.identifier == "library.count" else {
            return ["document": NSNull(), "text": "", "hits": [Int64]()]
        }
        let count = try XCTUnwrap(Int(summary.label.filter(\.isNumber)), currentStep)
        let limit = min(2, count)
        guard limit > 0 else { throw DriverError("\(currentStep) Invalid result count") }
        wait(results.element(boundBy: limit - 1))
        let rows = try (0..<limit).map { try results.element(boundBy: $0).snapshot() }
        let hits = try rows.map { try number($0.identifier, prefix: "document.") }
        return ["document": hits[0], "text": rows[0].label, "hits": hits]
    }

    private struct CurrentDocument {
        let id: Int64
        let title: String
        var observation: Observation { ["document": id, "title": title] }
    }

    private func currentDocument() throws -> CurrentDocument {
        tap("reader.more")
        tap("reader.info")
        let prefix = "info.title."
        let title = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier BEGINSWITH %@", prefix
        )).firstMatch
        wait(title)
        let node = try title.snapshot()
        let observed = CurrentDocument(id: try number(node.identifier, prefix: prefix), title: node.label)
        tap("Done")
        return observed
    }

    private func readTranscript() throws -> Observation {
        tap("OCR Text")
        let transcript = app.scrollViews["reader.ocr"]
        wait(transcript, seconds: 20)
        wait(transcript.staticTexts.firstMatch)
        guard transcript.activityIndicators.firstMatch.waitForNonExistence(timeout: 20) else {
            throw DriverError("\(currentStep) OCR images still loading")
        }
        // One accessibility snapshot avoids a separate UI query for each
        // cell of a long table. Exclude navigation and sidebar labels.
        var text: [String] = []
        var images: [String] = []
        func visit(_ node: any XCUIElementSnapshot) {
            switch node.elementType {
            case .staticText: text.append(node.label)
            case .image: images.append(node.label)
            default: node.children.forEach(visit)
            }
        }
        visit(try transcript.snapshot())
        capture("OCR")
        return ["text": text.joined(separator: "\n"), "images": images]
    }

    private func selectPage(_ pageNumber: Int) throws -> Int64 {
        tap("reader.thumbnails")
        let page = app.buttons["reader.page.\(pageNumber)"]
        wait(page)
        capture("Preview")
        page.tap()
        let changed = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            MainActor.assumeIsolated { !page.exists || page.isSelected }
        }, object: page)
        guard XCTWaiter.wait(for: [changed], timeout: 10) == .completed else {
            throw DriverError("\(currentStep) Page \(pageNumber) was not selected")
        }
        // On a compact screen choosing a thumbnail dismisses the overlay.
        // Reopen it to read the actual selection from PDFKit.
        if !page.exists { tap("reader.thumbnails") }
        wait(page)
        let prefix = "reader.page."
        let pages = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", prefix))
        let selected = try XCTUnwrap(pages.allElementsBoundByIndex.first(where: \.isSelected), currentStep)
        return try number(selected.identifier, prefix: prefix)
    }

    private func createCollection(_ name: String, description: String?) throws -> String {
        if description != nil {
            select("sidebar.create")
        } else {
            tap("reader.more")
            tap("reader.collections")
            tap("membership.new")
        }
        let field = app.textFields["collection.name"]
        wait(field)
        field.tap()
        field.typeText(name)
        if let description {
            let criteria = app.descendants(matching: .any)["collection.description"].firstMatch
            wait(criteria)
            criteria.tap()
            criteria.typeText(description)
        }
        tap("collection.save")
        if description != nil {
            let title = app.navigationBars[name]
            wait(title)
            return title.identifier
        }
        let row = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH 'membership.' AND label == %@", name
        )).firstMatch
        wait(row)
        row.tap()
        let added = XCTNSPredicateExpectation(predicate: NSPredicate(format: "value == 'Added'"), object: row)
        guard XCTWaiter.wait(for: [added], timeout: 10) == .completed else {
            throw DriverError("\(currentStep) Collection membership did not update")
        }
        let observed = row.label
        tap("membership.done")
        return observed
    }

    // MARK: - Imports and scan previews

    private func upload(_ file: String, title: String) throws -> Observation {
        guard file.wholeMatch(of: /[A-Za-z0-9_-]+\.(png|jpg|pdf)/) != nil else {
            throw DriverError("\(currentStep) Invalid fixture filename")
        }
        closeReaderIfNeeded()
        if file == "scan.png" {
            uploadPhoto(title: title)
        } else {
            tap("library.import")
            tap("Choose File")
            try chooseFile(file)
            submitUpload(title: title)
        }
        wait(app.buttons["reader.share"], seconds: 20)
        let reused = app.descendants(matching: .any)["reader.alreadyInLoom"].exists
        try waitForProcessing(file)
        let doc = try currentDocument()
        if file == "scan.png" && !reused { try rememberCopy(doc, imported: true) }
        var result = doc.observation
        result["duplicate"] = reused
        return result
    }

    private func waitForProcessing(_ source: String) throws {
        let progress = app.descendants(matching: .any)["reader.processing"]
        guard progress.waitForNonExistence(timeout: 30), !app.buttons["reader.retryReprocess"].exists else {
            throw DriverError("\(currentStep) Processing failed or timed out for \(source)")
        }
    }

    /// Files can remember the last folder or reopen on Recents. Its iPad
    /// sidebar and the iPhone Browse tab lead to the same local provider.
    private func chooseFile(_ name: String) throws {
        let stem = String(name.prefix(while: { $0 != "." }))
        let all = app.descendants(matching: .any)
        func matching(_ label: String) -> XCUIElementQuery {
            all.matching(NSPredicate(
                format: "label ==[c] %@ OR label BEGINSWITH[c] %@ OR identifier ==[c] %@",
                label, label + ",", label
            ))
        }
        func visible(_ labels: String...) -> XCUIElement? {
            for label in labels {
                if let element = matching(label).allElementsBoundByIndex.first(where: \.isHittable) {
                    return element
                }
            }
            return nil
        }
        func labels(in root: any XCUIElementSnapshot) -> [String] {
            var labels: [String] = []
            func collect(_ node: any XCUIElementSnapshot) {
                let label = node.label
                if root.frame.intersects(node.frame), !label.isEmpty, label.count <= 68, !label.contains("/") {
                    labels.append(label)
                }
                node.children.forEach(collect)
            }
            collect(root)
            return labels
        }

        var enteredDevice = false
        var previousPage: [String]?
        var towardEnd = true
        var navigation: [String] = []
        let local = ProcessInfo.processInfo.environment["LOOM_TARGET"] == "ipad" ? "On My iPad" : "On My iPhone"
        let deadline = Date.now.addingTimeInterval(25)
        while Date.now < deadline {
            // File extensions may be hidden. A cell may also announce its
            // kind and size after the name.
            if let item = visible(name, stem) {
                // The system sheet exposes items during its slide-in animation.
                // Wait for a stable, hittable element and let XCTest resolve the tap.
                let frame = item.frame
                guard item.isHittable, item.frame == frame else { continue }
                navigation.append("\(item.label) at \(frame)")
                item.tap()
                let preview = all["import.title"]
                if preview.waitForExistence(timeout: 3) { return }
                if let confirm = visible("Open", "Choose") {
                    confirm.tap()
                    if preview.waitForExistence(timeout: 8) { return }
                    break
                }
                // Files marks a partly covered cell as hittable, but its
                // toolbar can intercept the tap. Bring that row toward the
                // middle before retrying instead of tapping the same spot.
                if preview.exists { return }
                towardEnd = frame.midY > app.frame.midY
                previousPage = nil
                enteredDevice = true
            }
            if !enteredDevice {
                if app.navigationBars[local].exists || app.navigationBars.staticTexts[local].exists {
                    enteredDevice = true
                } else {
                    if let device = visible(local) {
                        navigation.append("device")
                        device.tap()
                        enteredDevice = true
                    } else if let browse = visible("Browse", "Show Sidebar", "Sidebar", "Locations") {
                        navigation.append(browse.label)
                        browse.tap()
                    }
                    _ = matching(stem).firstMatch.waitForExistence(timeout: 1)
                    continue
                }
            }

            // Files lazily creates cells and can restore any scroll position.
            // Scan overlapping screens, reversing at the edge. Use the rightmost
            // content pane on iPad so the gesture doesn't move its sidebar.
            let pane = app.collectionViews.allElementsBoundByIndex
                .filter(\.isHittable).max { $0.frame.midX < $1.frame.midX } ?? app
            let page = labels(in: try pane.snapshot())
            if page == previousPage { towardEnd.toggle() }
            previousPage = page
            navigation.append(towardEnd ? "down" : "up")
            let top = pane.coordinate(withNormalizedOffset: CGVector(dx: 0.6, dy: 0.28))
            let bottom = pane.coordinate(withNormalizedOffset: CGVector(dx: 0.6, dy: 0.72))
            let start = towardEnd ? bottom : top
            start.press(forDuration: 0.02, thenDragTo: towardEnd ? top : bottom,
                        withVelocity: 850, thenHoldForDuration: 0.12)
        }
        capture("Files picker")
        let items = (try? labels(in: app.snapshot())) ?? []
        throw DriverError("\(currentStep) Files could not select \(name). Navigation \(navigation.prefix(8)). Visible items \(items.prefix(45))")
    }

    func uploadPhoto(title name: String) {
        tap("library.import")
        wait(app.buttons["Choose File"])
        capture("Import")
        tap("Choose Photo")
        // The harness adds the newest photo to a fresh simulator.
        let photo = app.images.matching(NSPredicate(format: "label BEGINSWITH 'Photo,'")).firstMatch
        wait(photo)
        photo.tap()
        submitUpload(title: name)
    }

    private func submitUpload(title name: String) {
        let title = app.descendants(matching: .any)["import.title"]
        wait(title)
        if !name.isEmpty {
            title.tap()
            title.typeText(name)
        }
        tap("Upload")
    }

    private func inspectScan() throws -> Observation {
        tap("Original")
        let displayed = try imageOrientation()
        tap("reader.more")
        tap("reader.orientation")
        let original = try imageOrientation(changedFrom: displayed)
        tap("reader.more")
        tap("reader.orientation")
        guard try imageOrientation(changedFrom: original) == displayed else {
            throw DriverError("\(currentStep) Failed to restore the displayed scan")
        }
        return ["orientation": displayed, "originalOrientation": original]
    }

    private func imageOrientation(changedFrom previous: String? = nil) throws -> String {
        let image = app.images["reader.image"]
        let displayed = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            MainActor.assumeIsolated {
                guard image.exists, !image.frame.isEmpty else { return false }
                return Self.orientation(image.frame) != previous
            }
        }, object: image)
        guard XCTWaiter.wait(for: [displayed], timeout: 10) == .completed else {
            throw DriverError("\(currentStep) Preview did not load or change orientation")
        }
        return Self.orientation(image.frame)
    }

    private static func orientation(_ frame: CGRect) -> String {
        if frame.width == frame.height { return "square" }
        return frame.width < frame.height ? "portrait" : "landscape"
    }

    // MARK: - Editing and deleting verified copies

    private func rememberCopy(_ doc: CurrentDocument, imported: Bool) throws {
        guard copy == nil, !documents.values.contains(doc.id) else {
            throw DriverError("\(currentStep) Expected a new disposable document")
        }
        copy = Temporary(id: doc.id, imported: imported)
    }

    func generatedDocumentID() throws -> Int64 {
        let value = try currentDocument().id
        return try XCTUnwrap(!documents.values.contains(value) ? value : nil,
                             "\(currentStep) Refusing to modify a corpus document")
    }

    private func editPages(_ order: [Int]) throws {
        if !app.buttons["reader.editPages"].exists { tap("reader.thumbnails") }
        tap("reader.editPages")
        wait(app.buttons["reader.remove.1"])
        let total = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'reader.remove.'")).count
        guard !order.isEmpty, Set(order).count == order.count, order.allSatisfy({ $0 > 0 && $0 <= total }) else {
            throw DriverError("\(currentStep) Invalid page order \(order) for \(total) pages")
        }
        var pages = Array(1...total)
        for (target, page) in order.enumerated() {
            var from = try XCTUnwrap(pages.firstIndex(of: page), currentStep)
            while from > target {
                tap("reader.moveUp.\(from + 1)")
                pages.swapAt(from, from - 1)
                from -= 1
            }
        }
        while pages.count > order.count {
            tap("reader.remove.\(pages.count)")
            pages.removeLast()
        }
        tap("reader.savePages")
        wait(app.buttons["reader.share"])
    }

    func merge(_ documents: [String]) throws {
        guard documents.count >= 2, Set(documents).count == documents.count else {
            throw DriverError("\(currentStep) Expected distinct merge sources")
        }
        // Start with the last source and move each selection ahead of it.
        let last = try XCTUnwrap(documents.last, currentStep)
        open(last)
        tap("reader.more")
        tap("reader.merge")
        wait(app.buttons["merge.remove.\(id(last))"])
        for source in documents.dropLast() {
            tap("merge.source.\(id(source))")
            tap("merge.up.\(id(source))")
        }
        try mergeKeepingSources()
        // The source reader can still expose its toolbar behind the sheet.
        // Cancel stays present during the merge, unlike the submit button.
        guard app.buttons["merge.cancel"].waitForNonExistence(timeout: 20) else {
            throw DriverError("\(currentStep) Merge sheet did not close")
        }
        wait(app.buttons["reader.share"], seconds: 20)
        try waitForProcessing("merged document")
    }

    func deleteCopy(_ id: Int64) throws {
        guard try generatedDocumentID() == id else {
            throw DriverError("\(currentStep) Refusing to delete another document")
        }
        tap("reader.more")
        tap("reader.delete")
        tap("reader.confirmDelete")
        wait(app.navigationBars["Documents"])
        wait(app.staticTexts["library.count"])
    }

    private func mergeKeepingSources() throws {
        let toggle = app.switches["merge.deleteSources"].firstMatch
        wait(toggle)
        guard toggle.value as? String == "1" else {
            throw DriverError("\(currentStep) Unexpected merge default")
        }
        // SwiftUI's accessibility frame spans the label and the switch.
        // Tap the actual control at the trailing edge on both size classes.
        toggle.coordinate(withNormalizedOffset: CGVector(dx: 1, dy: 0.5))
            .withOffset(CGVector(dx: -22, dy: 0)).tap()
        let off = XCTNSPredicateExpectation(predicate: NSPredicate(format: "value == '0'"), object: toggle)
        guard XCTWaiter().wait(for: [off], timeout: 10) == .completed else {
            throw DriverError("\(currentStep) Refusing to merge without keeping both sources")
        }
        capture("Merge order")
        tap("merge.submit")
    }

    // MARK: - Shared XCTest helpers

    private func closeReaderIfNeeded() {
        if app.buttons["reader.share"].exists { closeReader() }
    }

    func closeReader() {
        let back = app.navigationBars.buttons.matching(NSPredicate(
            format: "label IN {'Back', 'Documents'} OR identifier IN {'Back', 'Documents'}"
        )).firstMatch
        XCTAssertTrue(back.waitForExistence(timeout: 10), "Missing back button when closing the reader")
        back.tap()
        wait(app.buttons["library.import"])
    }

    func relaunch(_ flags: String...) {
        app.terminate()
        app.launchEnvironment = Dictionary(uniqueKeysWithValues: flags.map { ($0, "1") })
        app.launch()
    }

    private func sidebar() {
        if app.buttons["library.sidebar"].exists { tap("library.sidebar") }
    }

    func select(_ identifier: String) {
        sidebar()
        tap(identifier)
    }

    func wait(_ element: XCUIElement, seconds: TimeInterval = 10,
                      file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertTrue(element.exists || element.waitForExistence(timeout: seconds),
                      "\(currentStep) Missing \(element) at line \(line)", file: file, line: line)
    }

    func tap(_ id: String, file: StaticString = #filePath, line: UInt = #line) {
        let element = app.buttons[id].firstMatch
        guard element.exists || element.waitForExistence(timeout: 10) else {
            return XCTFail("\(currentStep) Missing button \(id) at line \(line)", file: file, line: line)
        }
        element.tap()
    }

    func capture(_ name: String) {
        let image = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
        image.name = name
        image.lifetime = .keepAlways
        add(image)
    }
}
#endif
