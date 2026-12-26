import XCTest

#if targetEnvironment(simulator)

/// The Rust runner resolves corpus names to IDs after uploading the fixtures.
private struct Plan: Decodable {
    let documents: [String: Int64]
    let scenarios: [Scenario]

    struct Scenario: Decodable {
        let name: String
        let steps: [Step]
    }

    struct Step: Decodable {
        let action: String
        let document, name, query, snippet, text, image, title: String?
        let number: Int?
        let documents: [String]?
        let order: [Int]?
    }
}

/// Run with cargo e2e --ios. Only the Rust harness provisions the library,
/// certificate, login and disposable simulators.
@MainActor final class LoomUITests: XCTestCase {
    private let app = XCUIApplication()
    private var plan: Plan!
    private var currentStep = ""

    private func id(_ name: String) -> Int64 {
        guard let id = plan.documents[name] else {
            XCTFail("\(currentStep) Unknown document \(name)")
            return -1
        }
        return id
    }

    private func card(_ name: String) -> XCUIElement {
        app.buttons["document.\(id(name))"]
    }

    private func open(_ name: String) {
        tap("document.\(id(name))")
        wait(app.buttons["reader.share"])
    }

    private func checkCount(_ count: Int) {
        let label = count == 1 ? "1 document" : "\(count) documents"
        let matches = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label == %@", label), object: app.staticTexts["library.count"]
        )
        XCTAssertEqual(XCTWaiter.wait(for: [matches], timeout: 8), .completed, "\(currentStep) Expected \(label)")
    }

    private func openLibrary() throws {
        continueAfterFailure = false
        let environment = ProcessInfo.processInfo.environment
        let input = try XCTUnwrap(environment["LOOM_TEST_PLAN"], "Use cargo e2e --ios")
        plan = try JSONDecoder().decode(Plan.self, from: Data(input.utf8))
        XCTAssertFalse(plan.documents.isEmpty)
        XCTAssertFalse(plan.scenarios.isEmpty)
        let server = try XCTUnwrap(environment["LOOM_TEST_URL"])
        let token = try XCTUnwrap(environment["LOOM_TEST_TOKEN"])
        guard server.wholeMatch(of: /https:\/\/127\.0\.0\.1:\d+/) != nil else {
            XCTFail("Expected the temporary loopback library")
            return
        }
        app.launchArguments = ["-AppleLanguages", "(en)", "-AppleLocale", "en_US"]
        app.launch()
        let address = app.textFields["login.server"]
        if card("ledger").waitForExistence(timeout: 2) { return }
        wait(address)
        capture("Connect")
        address.tap()
        address.typeText(server)
        let password = app.secureTextFields["login.token"]
        password.tap()
        // Use Go to submit as one keyboard interaction. A software keyboard
        // returning after XCTest types on iPad can move the form mid-tap.
        password.typeText(token + "\n")
        wait(card("ledger"))
        let savePassword = app.sheets["Save Password?"]
        if savePassword.waitForExistence(timeout: 7) { savePassword.buttons["Not Now"].tap() }
        capture("Documents")
        checkCount(plan.documents.count)
    }

    // MARK: - Shared procedures

    private struct ScenarioState {
        var collection: String?
        var createdID: Int64?
        var uploadTitle: String?
    }

    func testSharedScenarios() throws {
        try openLibrary()
        for (index, scenario) in plan.scenarios.enumerated() {
            if index > 0 { relaunch() }
            wait(card("ledger"))
            checkCount(plan.documents.count)
            XCTAssertFalse(scenario.steps.isEmpty, scenario.name)
            var state = ScenarioState()
            for (i, step) in scenario.steps.enumerated() {
                currentStep = "\(scenario.name) · step \(i + 1) \(step.action)"
                try XCTContext.runActivity(named: currentStep) { _ in
                    try perform(step, state: &state)
                }
            }
            XCTAssertNil(state.createdID, "\(scenario.name) left a temporary document")
            XCTAssertNil(state.collection, "\(scenario.name) left a temporary collection")
        }
    }

    private func perform(_ step: Plan.Step, state: inout ScenarioState) throws {
        switch step.action {
        case "search":
            let field = app.searchFields.firstMatch
            wait(field)
            field.tap()
            field.typeText(try XCTUnwrap(step.query, currentStep))
            let result = card(try XCTUnwrap(step.document, currentStep))
            wait(result)
            let matched = NSPredicate(format: "label CONTAINS[c] %@", try XCTUnwrap(step.snippet, currentStep))
            let highlighted = XCTNSPredicateExpectation(predicate: matched, object: result)
            XCTAssertEqual(XCTWaiter.wait(for: [highlighted], timeout: 8), .completed, currentStep)
            capture("Search")
        case "open":
            open(try XCTUnwrap(step.document, currentStep))
        case "read":
            tap("OCR Text")
            wait(app.staticTexts[try XCTUnwrap(step.text, currentStep)].firstMatch, seconds: 20)
            if let image = step.image { wait(app.images[image]) }
            capture("OCR")
        case "collect":
            let name = try XCTUnwrap(step.name, currentStep)
            collect(name)
            state.collection = name
        case "relaunch":
            relaunch()
            wait(card("ledger"))
        case "checkCollection":
            let name = try XCTUnwrap(step.name, currentStep)
            sidebar()
            let collection = app.buttons.matching(NSPredicate(
                format: "identifier BEGINSWITH 'sidebar.collection.' AND label CONTAINS %@", name
            )).firstMatch
            wait(collection)
            collection.tap()
            wait(app.navigationBars[name])
            wait(card(try XCTUnwrap(step.document, currentStep)))
            checkCount(1)
        case "deleteCollection":
            let name = try XCTUnwrap(step.name, currentStep)
            guard name == state.collection, app.navigationBars[name].exists else {
                return XCTFail("\(currentStep) Refusing to delete an unrelated collection")
            }
            tap("library.options")
            tap("library.edit")
            tap("collection.delete")
            tap("collection.confirmDelete")
            wait(app.navigationBars["Documents"])
            wait(card("ledger"))
            checkCount(plan.documents.count)
            state.collection = nil
        case "page":
            selectPage(try XCTUnwrap(step.number, currentStep))
        case "reprocess":
            tap("reader.more")
            tap("reader.reprocess")
            // The fixture can finish too fast to observe intermediate stages.
            wait(app.descendants(matching: .any)["reader.reprocessed"], seconds: 20)
            XCTAssertFalse(app.buttons["reader.retryReprocess"].exists, currentStep)
        case "upload":
            let title = try XCTUnwrap(step.title, currentStep)
            uploadPhoto(title: title)
            wait(app.navigationBars[title])
            wait(app.buttons["reader.share"])
            XCTAssertFalse(app.descendants(matching: .any)["reader.alreadyInLoom"].exists, currentStep)
            state.uploadTitle = title
            state.createdID = try generatedDocumentID()
        case "checkDuplicate":
            try checkDuplicate(of: XCTUnwrap(step.document, currentStep), copy: XCTUnwrap(state.createdID, currentStep))
        case "repeatUpload":
            let title = try XCTUnwrap(state.uploadTitle, currentStep)
            uploadPhoto(title: try XCTUnwrap(step.title, currentStep))
            wait(app.descendants(matching: .any)["reader.alreadyInLoom"])
            wait(app.navigationBars[title])
            XCTAssertEqual(try generatedDocumentID(), state.createdID, currentStep)
        case "merge":
            try merge(XCTUnwrap(step.documents, currentStep), title: XCTUnwrap(step.title, currentStep))
            state.createdID = try generatedDocumentID()
        case "editPages":
            guard try generatedDocumentID() == state.createdID else {
                return XCTFail("\(currentStep) Refusing to edit an unrelated document")
            }
            try editPages(XCTUnwrap(step.order, currentStep), title: XCTUnwrap(step.title, currentStep))
        case "deleteCreated":
            try deleteCopy(XCTUnwrap(state.createdID, currentStep))
            state.createdID = nil
            if state.uploadTitle != nil {
                sidebar()
                XCTAssertFalse(app.buttons["sidebar.duplicates"].exists, currentStep)
                tap("sidebar.all")
                tap("library.import")
                wait(app.buttons["Choose File"])
                tap("Cancel")
            }
        default:
            XCTFail("Unsupported shared step \(currentStep)")
        }
    }

    private func selectPage(_ number: Int) {
        tap("reader.thumbnails")
        let page = app.buttons["reader.page.\(number)"]
        wait(page)
        capture("Preview")
        page.tap()
        let changed = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            MainActor.assumeIsolated { !page.exists || page.isSelected }
        }, object: page)
        XCTAssertEqual(XCTWaiter.wait(for: [changed], timeout: 5), .completed, currentStep)
    }

    private func collect(_ name: String) {
        tap("reader.more")
        tap("reader.collections")
        tap("membership.new")
        let field = app.textFields["collection.name"]
        wait(field)
        field.tap()
        field.typeText(name)
        tap("collection.save")
        let row = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH 'membership.' AND label == %@", name
        )).firstMatch
        wait(row)
        row.tap()
        let added = XCTNSPredicateExpectation(predicate: NSPredicate(format: "value == 'Added'"), object: row)
        XCTAssertEqual(XCTWaiter.wait(for: [added], timeout: 8), .completed, currentStep)
        tap("membership.done")
    }

    private func checkDuplicate(of name: String, copy: Int64) throws {
        // The scan is sideways. Only the displayed version should turn.
        tap("Original")
        waitForImage(portrait: true)
        tap("reader.more")
        tap("reader.orientation")
        waitForImage(portrait: false)
        tap("reader.more")
        tap("reader.orientation")
        waitForImage(portrait: true)
        tap("reader.duplicates")
        let match = app.buttons["duplicates.open.\(id(name))"]
        wait(match)
        XCTAssertTrue(match.label.contains("Possible text match"), currentStep)
        capture("Possible duplicates")
        match.tap()
        wait(app.buttons["reader.share"])
        XCTAssertEqual(try currentDocumentID(), id(name), currentStep)
        relaunch()
        wait(card("ledger"))
        select("sidebar.duplicates")
        wait(card(name))
        wait(app.buttons["document.\(copy)"])
        checkCount(2)
    }

    private func editPages(_ order: [Int], title: String) throws {
        if !app.buttons["reader.editPages"].exists { tap("reader.thumbnails") }
        tap("reader.editPages")
        wait(app.buttons["reader.remove.1"])
        let total = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'reader.remove.'")).count
        guard !order.isEmpty, Set(order).count == order.count, order.allSatisfy({ $0 > 0 && $0 <= total }) else {
            return XCTFail("\(currentStep) Invalid page order \(order) for \(total) pages")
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
        wait(app.navigationBars[title])
        wait(app.buttons["reader.share"])
    }

    private func merge(_ documents: [String], title: String) throws {
        guard documents.count >= 2, Set(documents).count == documents.count else {
            return XCTFail("\(currentStep) Expected distinct merge sources")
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
        mergeKeepingSources()
        wait(app.navigationBars[title])
        wait(app.buttons["reader.share"])
    }

    private func deleteCopy(_ id: Int64) throws {
        guard try generatedDocumentID() == id else {
            return XCTFail("\(currentStep) Refusing to delete another document")
        }
        tap("reader.more")
        tap("reader.delete")
        tap("reader.confirmDelete")
        wait(app.navigationBars["Documents"])
        wait(card("ledger"))
        checkCount(plan.documents.count)
    }

    // MARK: - iOS-specific behavior

    func testLedgerAndStarred() throws {
        try openLibrary()
        open("ledger")
        tap("reader.star")
        XCTAssertEqual(app.buttons["reader.star"].label, "Unstar")
        tap("reader.more")
        tap("reader.save")
        wait(app.buttons["Save"].firstMatch)
        capture("Export PDF")
        tap("Cancel")
        // Keychain login and device-local stars must both survive a cold launch.
        app.terminate()
        app.launch()
        wait(card("ledger"))
        select("sidebar.starred")
        wait(card("ledger"))
        checkCount(1)
        select("sidebar.all")
        wait(card("bicycle"))
        XCUIDevice.shared.orientation = .landscapeLeft
        defer { XCUIDevice.shared.orientation = .portrait }
        XCTAssertTrue(card("ledger").waitForExistence(timeout: 5))
        XCTAssertGreaterThan(app.frame.width, app.frame.height)
        capture("Landscape library")
        let ledger = card("ledger")
        XCTAssertTrue(ledger.isHittable, "Landscape card \(ledger.frame) in \(app.frame)")
        ledger.tap()
        let share = app.buttons["reader.share"]
        wait(share)
        capture("Landscape reader")
        XCTAssertTrue(share.isHittable && app.frame.contains(share.frame), "Share button \(share.frame) in \(app.frame)")
    }

    func testReaderCache() throws {
        app.launchEnvironment["LOOM_TEST_READER_CACHE"] = "1"
        try openLibrary()
        // The disposable app counts detail and file GETs separately. Use two
        // cache slots so the third file evicts a recently visited PDF.
        func open(_ name: String, reads: Int) {
            tap("document.\(id(name))")
            wait(app.buttons["reader.share"])
            wait(app.buttons["reader.requests.\(reads).\(reads)"])
        }
        func close() {
            let back = app.navigationBars.buttons.matching(NSPredicate(
                format: "label IN {'Back', 'Documents'} OR identifier IN {'Back', 'Documents'}"
            )).firstMatch
            XCTAssertTrue(back.waitForExistence(timeout: 10), "Missing back button when closing the cached reader")
            back.tap()
            wait(card("ledger"))
        }
        func checkThumbnails(reused: Bool) {
            tap("reader.thumbnails")
            wait(app.buttons["reader.page.1"])
            // SwiftUI can recreate a row before the first assertion. A hit
            // already implies the initial render finished.
            let condition = reused
                ? "identifier == 'reader.thumbnails.page.reused.cover.reused'"
                : "identifier BEGINSWITH 'reader.thumbnails.page.rendered.' OR identifier BEGINSWITH 'reader.thumbnails.page.reused.'"
            let toggle = app.buttons.matching(NSPredicate(format: condition)).firstMatch
            guard toggle.waitForExistence(timeout: 10) else {
                let actual = app.buttons.matching(NSPredicate(
                    format: "identifier BEGINSWITH 'reader.thumbnails'"
                )).firstMatch
                let observed = actual.exists ? actual.identifier : "missing thumbnail toggle"
                let expected = reused ? "a cover and page cache hit" : "a rendered PDF thumbnail"
                return XCTFail("Expected \(expected), observed \(observed)")
            }
            toggle.tap()
        }
        open("ledger", reads: 1)
        checkThumbnails(reused: false)
        close()
        // The navigation stack may keep the library mounted while reading.
        // Change filters to force its cover views to mount again.
        select("sidebar.starred")
        wait(app.navigationBars["Starred"])
        select("sidebar.all")
        wait(card("ledger"))
        open("bicycle", reads: 2)
        close()
        open("ledger", reads: 2)
        checkThumbnails(reused: true)
        tap("OCR Text")
        wait(app.staticTexts["Planting tray"].firstMatch)
        close()
        open("hotel", reads: 3)
        close()
        // Reopening the ledger promoted it. The receipt should be evicted.
        open("ledger", reads: 3)
        close()
        open("bicycle", reads: 4)
        tap("OCR Text")
        wait(app.staticTexts["Serial VIOLET-71"])
    }

    func testNativeMergeAndExport() throws {
        try openLibrary()
        tap("library.options")
        tap("library.merge")
        wait(app.buttons["merge.submit"])
        XCTAssertFalse(app.buttons["merge.submit"].isEnabled)
        XCTAssertEqual(app.switches["merge.deleteSources"].firstMatch.value as? String, "1")
        tap("merge.cancel")

        // Check draft cancellation and export choices on a separate disposable copy.
        try merge(["hotel", "bicycle"], title: "Northwind Hotel Receipt")
        let editedID = try generatedDocumentID()
        tap("reader.thumbnails")
        tap("reader.editPages")
        if app.buttons["sidebar.starred"].exists {
            XCTAssertFalse(app.buttons["sidebar.starred"].isEnabled)
        }
        XCTAssertFalse(app.buttons["reader.savePages"].isEnabled)
        tap("reader.moveDown.1")
        tap("reader.remove.2")
        XCTAssertFalse(app.buttons["reader.remove.1"].isEnabled)
        tap("reader.undoPages")
        wait(app.buttons["reader.page.2"])
        capture("Editable thumbnails")
        tap("reader.cancelPages")
        wait(app.navigationBars["Northwind Hotel Receipt"])
        if app.buttons["sidebar.starred"].exists {
            XCTAssertTrue(app.buttons["sidebar.starred"].isEnabled)
        }
        tap("reader.editPages")
        tap("reader.remove.1")
        tap("OCR Text")
        wait(app.staticTexts["Serial VIOLET-71"])
        XCTAssertFalse(app.staticTexts["Guest room 204"].exists)
        tap("reader.savePages")
        wait(app.buttons["reader.share"])
        wait(app.staticTexts["Serial VIOLET-71"])
        wait(app.images["stamp"])
        tap("Original")
        XCTAssertFalse(app.buttons["reader.thumbnails"].exists)
        tap("reader.share")
        wait(app.buttons["reader.shareModified"])
        wait(app.buttons["reader.shareOriginal"])
        capture("Share version")
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.18, dy: 0.8)).tap()
        tap("reader.more")
        wait(app.buttons["reader.saveModified"])
        tap("reader.saveOriginal")
        wait(app.buttons["Save"].firstMatch)
        tap("Cancel")
        tap("reader.more")
        tap("reader.saveModified")
        wait(app.buttons["Save"].firstMatch)
        let title = "Juniper Bicycle Workshop"
        let savedName = app.textFields.matching(NSPredicate(
            format: "value == %@ OR value == %@", title, title + ".pdf"
        )).firstMatch
        wait(savedName)
        tap("Cancel")
        XCTAssertEqual(try generatedDocumentID(), editedID)
        tap("reader.star")

        // Create a second disposable PDF while retaining the corpus.
        app.terminate()
        app.launch()
        wait(card("bicycle"))
        wait(card("hotel"))
        try merge(["hotel", "ledger"], title: "Northwind Hotel Receipt")
        let secondID = try generatedDocumentID()

        // Exercise the default only with two positively identified test copies.
        tap("reader.more")
        tap("reader.merge")
        tap("merge.source.\(editedID)")
        tap("merge.up.\(editedID)")
        let prefix = "merge.remove."
        let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", prefix)).allElementsBoundByIndex
        let selected = Set(rows.compactMap { Int64($0.identifier.dropFirst(prefix.count)) })
        guard editedID != secondID, rows.count == 2, selected == Set([editedID, secondID]),
              app.switches["merge.deleteSources"].firstMatch.value as? String == "1" else {
            return XCTFail("Refusing to delete any document outside the two generated copies")
        }
        tap("merge.submit")
        wait(app.navigationBars["Juniper Bicycle Workshop"])
        let resultID = try generatedDocumentID()
        guard !selected.contains(resultID) else { return XCTFail("Expected a new merged document") }
        try deleteCopy(resultID)
        wait(card("bicycle"))
        wait(card("hotel"))
    }

    private func generatedDocumentID() throws -> Int64 {
        let value = try currentDocumentID()
        return try XCTUnwrap(value > 0 && !plan.documents.values.contains(value) ? value : nil,
                             "\(currentStep) Refusing to modify a corpus document")
    }

    private func currentDocumentID() throws -> Int64 {
        tap("reader.more")
        tap("reader.info")
        let prefix = "info.title."
        let title = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier BEGINSWITH %@", prefix
        )).firstMatch
        wait(title)
        let id = try XCTUnwrap(Int64(title.identifier.dropFirst(prefix.count)))
        tap("Done")
        return id
    }

    private func mergeKeepingSources() {
        let toggle = app.switches["merge.deleteSources"].firstMatch
        wait(toggle)
        XCTAssertEqual(toggle.value as? String, "1")
        // SwiftUI's accessibility frame spans the label and the switch.
        // Tap the actual control at the trailing edge on both size classes.
        toggle.coordinate(withNormalizedOffset: CGVector(dx: 1, dy: 0.5))
            .withOffset(CGVector(dx: -22, dy: 0)).tap()
        let off = XCTNSPredicateExpectation(predicate: NSPredicate(format: "value == '0'"), object: toggle)
        guard XCTWaiter().wait(for: [off], timeout: 3) == .completed else {
            return XCTFail("Refusing to merge corpus documents without keeping both sources")
        }
        capture("Merge order")
        tap("merge.submit")
    }

    private func waitForImage(portrait: Bool) {
        let image = app.images["reader.image"]
        let displayed = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            MainActor.assumeIsolated {
                guard image.exists, !image.frame.isEmpty else { return false }
                return portrait ? image.frame.height > image.frame.width : image.frame.width > image.frame.height
            }
        }, object: image)
        XCTAssertEqual(XCTWaiter.wait(for: [displayed], timeout: 8), .completed)
    }

    private func uploadPhoto(title name: String) {
        tap("library.import")
        wait(app.buttons["Choose File"])
        capture("Import")
        tap("Choose Photo")
        // The harness adds the newest photo to a fresh simulator.
        let photo = app.images.matching(NSPredicate(format: "label BEGINSWITH 'Photo,'")).firstMatch
        wait(photo)
        photo.tap()
        let title = app.descendants(matching: .any)["import.title"]
        wait(title)
        title.tap()
        title.typeText(name)
        tap("Upload")
    }

    private func relaunch(_ flags: String...) {
        app.terminate()
        app.launchEnvironment = Dictionary(uniqueKeysWithValues: flags.map { ($0, "1") })
        app.launch()
    }

    private func checkSignedOut(keepingListLayout: Bool = false) {
        wait(app.textFields["login.server"])
        relaunch("LOOM_TEST_CHECK_CLEANUP")
        wait(app.textFields["login.server"])
        let result = app.buttons["login.submit"].value as? String
        XCTAssertTrue(result == "Cleared" || result == "Cleared, list layout")
        if keepingListLayout { XCTAssertEqual(result, "Cleared, list layout") }
    }

    func testForgetLoginAfterFailedRestore() throws {
        try openLibrary()
        tap("document.\(id("bicycle"))")
        let star = app.buttons["reader.star"]
        wait(star)
        if star.label == "Star" { star.tap() }
        XCTAssertEqual(star.label, "Unstar")

        // Interrupt the request after the app has staged the real photo and receipt.
        relaunch("LOOM_TEST_INTERRUPT_UPLOAD")
        wait(card("ledger"))
        uploadPhoto(title: "Unsent scan")
        wait(app.buttons["Retry"])

        relaunch("LOOM_TEST_RESTORE_FAILURE", "LOOM_TEST_CLEANUP_FAILURE")
        tap("login.forget")
        let warning = app.staticTexts.matching(NSPredicate(format: "label CONTAINS 'Pending uploads will be deleted'"))
        wait(warning.firstMatch)
        if app.buttons["Cancel"].exists {
            tap("Cancel")
        } else {
            // On iPad the popover is cancelled by tapping outside it.
            app.coordinate(withNormalizedOffset: CGVector(dx: 0.1, dy: 0.1)).tap()
        }
        XCTAssertFalse(app.buttons["login.confirmForget"].exists)
        tap("login.forget")
        tap("login.confirmForget")
        wait(app.staticTexts["login.cleanupError"])

        // Both the credential and the retry copy must survive a failed reset.
        relaunch()
        wait(card("ledger"))
        select("sidebar.starred")
        wait(card("bicycle"))
        tap("library.import")
        wait(app.staticTexts["Unsent scan"])
        wait(app.buttons["Retry"])

        relaunch("LOOM_TEST_RESTORE_FAILURE")
        tap("login.forget")
        tap("login.confirmForget")
        checkSignedOut()
    }

    func testVerifyConnectionSecurity() throws {
        try openLibrary()
        tap("library.options")
        tap("List")
        select("sidebar.settings")
        XCTAssertTrue(app.buttons["settings.disconnect"].waitForExistence(timeout: 8))
        tap("settings.disconnect")
        tap("settings.confirmDisconnect")
        checkSignedOut(keepingListLayout: true)
        let server = app.textFields["login.server"]
        wait(server)
        server.tap()
        server.typeText("http://127.0.0.1:1")
        let token = app.secureTextFields["login.token"]
        token.tap()
        token.typeText("test")
        let submit = app.buttons["login.submit"]
        XCTAssertTrue(submit.waitForExistence(timeout: 5))
        submit.tap()
        wait(app.descendants(matching: .any)["login.error"])
    }

    private func sidebar() {
        if app.buttons["library.sidebar"].exists { tap("library.sidebar") }
    }

    private func select(_ identifier: String) {
        sidebar()
        tap(identifier)
    }

    private func wait(_ element: XCUIElement, seconds: TimeInterval = 10,
                      file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertTrue(element.exists || element.waitForExistence(timeout: seconds),
                      "\(currentStep) Missing \(element) at line \(line)", file: file, line: line)
    }

    private func tap(_ id: String, file: StaticString = #filePath, line: UInt = #line) {
        let element = app.buttons[id].firstMatch
        guard element.exists || element.waitForExistence(timeout: 10) else {
            return XCTFail("\(currentStep) Missing button \(id) at line \(line)", file: file, line: line)
        }
        element.tap()
    }

    private func capture(_ name: String) {
        let image = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
        image.name = name
        image.lifetime = .keepAlways
        add(image)
    }
}
#endif
