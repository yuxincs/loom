import XCTest

#if targetEnvironment(simulator)

/// Run with cargo backend-test -- --ios-ui. The Rust harness provisions
/// the certificate, server, login, documents and both disposable devices.
@MainActor final class LoomUITests: XCTestCase {
    private let app = XCUIApplication()

    private func openLibrary() throws {
        continueAfterFailure = false
        let environment = ProcessInfo.processInfo.environment
        let server = try XCTUnwrap(environment["LOOM_TEST_URL"], "Use cargo backend-test -- --ios-ui")
        let token = try XCTUnwrap(environment["LOOM_TEST_TOKEN"])
        guard server.wholeMatch(of: /https:\/\/127\.0\.0\.1:\d+/) != nil else {
            XCTFail("Expected the temporary loopback library")
            return
        }
        app.launchArguments = ["-AppleLanguages", "(en)", "-AppleLocale", "en_US"]
        app.launch()
        let address = app.textFields["login.server"]
        if app.buttons["document.5"].waitForExistence(timeout: 2) { return }
        wait(address)
        capture("Connect")
        address.tap()
        address.typeText(server)
        let password = app.secureTextFields["login.token"]
        password.tap()
        // Use Go to submit as one keyboard interaction. A software keyboard
        // returning after XCTest types on iPad can move the form mid-tap.
        password.typeText(token + "\n")
        wait(app.buttons["document.5"])
        let savePassword = app.sheets["Save Password?"]
        if savePassword.waitForExistence(timeout: 7) { savePassword.buttons["Not Now"].tap() }
        capture("Documents")
        XCTAssertEqual(app.staticTexts["library.count"].label, "5 documents")
    }

    func testLedgerAndStarred() throws {
        try openLibrary()
        tap("document.5")
        wait(app.buttons["reader.share"])
        tap("reader.thumbnails")
        let page = app.buttons["reader.page.2"]
        XCTAssertTrue(page.waitForExistence(timeout: 8))
        capture("Preview")
        page.tap()
        let changed = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            MainActor.assumeIsolated { !page.exists || page.isSelected }
        }, object: page)
        XCTAssertEqual(XCTWaiter.wait(for: [changed], timeout: 5), .completed)
        tap("OCR Text")
        wait(app.staticTexts["Planting tray"].firstMatch)
        capture("Recognized table")
        tap("reader.more")
        tap("reader.reprocess")
        // The fixture can finish too fast to observe intermediate stages.
        // Wait for the completed GET, not just the accepted request.
        wait(app.descendants(matching: .any)["reader.reprocessed"], seconds: 20)
        wait(app.staticTexts["Planting tray"].firstMatch)
        XCTAssertFalse(app.buttons["reader.retryReprocess"].exists)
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
        wait(app.buttons["document.5"])
        select("sidebar.starred")
        wait(app.buttons["document.5"])
        XCTAssertEqual(app.staticTexts["library.count"].label, "1 document")
        select("sidebar.all")
        wait(app.buttons["document.3"])
        XCUIDevice.shared.orientation = .landscapeLeft
        defer { XCUIDevice.shared.orientation = .portrait }
        XCTAssertTrue(app.buttons["document.5"].waitForExistence(timeout: 5))
        XCTAssertGreaterThan(app.frame.width, app.frame.height)
        capture("Landscape library")
        let card = app.buttons["document.5"]
        XCTAssertTrue(card.isHittable, "Landscape card \(card.frame) in \(app.frame)")
        card.tap()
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
        func open(_ id: Int, reads: Int) {
            tap("document.\(id)")
            wait(app.buttons["reader.share"])
            wait(app.buttons["reader.requests.\(reads).\(reads)"])
        }
        func close() {
            let back = app.navigationBars.buttons.matching(NSPredicate(
                format: "label IN {'Back', 'Documents'} OR identifier IN {'Back', 'Documents'}"
            )).firstMatch
            XCTAssertTrue(back.waitForExistence(timeout: 10), "Missing back button when closing the cached reader")
            back.tap()
            wait(app.buttons["document.5"])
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
        open(5, reads: 1)
        checkThumbnails(reused: false)
        close()
        // The navigation stack may keep the library mounted while reading.
        // Change filters to force its cover views to mount again.
        select("sidebar.starred")
        wait(app.navigationBars["Starred"])
        select("sidebar.all")
        wait(app.buttons["document.5"])
        open(3, reads: 2)
        close()
        open(5, reads: 2)
        checkThumbnails(reused: true)
        tap("OCR Text")
        wait(app.staticTexts["Planting tray"].firstMatch)
        close()
        open(4, reads: 3)
        close()
        // Reopening 5 promoted it, so 3 must have been the eviction victim.
        open(5, reads: 3)
        close()
        open(3, reads: 4)
        tap("OCR Text")
        wait(app.staticTexts["Serial VIOLET-71"])
    }

    func testMergeAndEditPages() throws {
        try openLibrary()
        tap("library.options")
        tap("library.merge")
        wait(app.buttons["merge.submit"])
        XCTAssertFalse(app.buttons["merge.submit"].isEnabled)
        XCTAssertEqual(app.switches["merge.deleteSources"].firstMatch.value as? String, "1")
        tap("merge.cancel")

        // Only edit the new copy. Leave both original fixtures for later checks.
        tap("document.3")
        wait(app.buttons["reader.share"])
        tap("reader.more")
        tap("reader.merge")
        wait(app.buttons["merge.remove.3"])
        tap("merge.source.4")
        tap("merge.up.4")
        mergeKeepingSources()
        wait(app.navigationBars["Northwind Hotel Receipt"])
        wait(app.buttons["reader.share"])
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
        tap("reader.moveDown.1")
        tap("reader.savePages")
        wait(app.navigationBars["Juniper Bicycle Workshop"])
        wait(app.buttons["reader.share"])
        tap("reader.editPages")
        tap("reader.remove.2")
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
        let editedID = try generatedDocumentID()
        tap("reader.star")

        // Create a second disposable PDF while retaining the corpus.
        app.terminate()
        app.launch()
        wait(app.buttons["document.3"])
        wait(app.buttons["document.4"])
        tap("document.5")
        wait(app.buttons["reader.share"])
        tap("reader.more")
        tap("reader.merge")
        tap("merge.source.4")
        tap("merge.up.4")
        mergeKeepingSources()
        wait(app.navigationBars["Northwind Hotel Receipt"])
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
        tap("reader.more")
        tap("reader.delete")
        tap("reader.confirmDelete")
        wait(app.buttons["document.3"])
        wait(app.buttons["document.4"])
        XCTAssertEqual(app.staticTexts["library.count"].label, "5 documents")
    }

    private func generatedDocumentID() throws -> Int64 {
        tap("reader.more")
        tap("reader.info")
        let prefix = "info.title."
        let title = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier BEGINSWITH %@", prefix
        )).firstMatch
        wait(title)
        let id = try XCTUnwrap(Int64(title.identifier.dropFirst(prefix.count)))
        tap("Done")
        return try XCTUnwrap(id > 5 ? id : nil, "Refusing to delete a corpus document")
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

    func testSearchAndCollections() throws {
        try openLibrary()
        let search = app.searchFields.firstMatch
        wait(search)
        search.tap()
        search.typeText("bicycle")
        let result = app.buttons["document.3"]
        wait(result)
        let matched = NSPredicate(format: "label CONTAINS[c] 'VIOLET-71'")
        let highlighted = XCTNSPredicateExpectation(predicate: matched, object: result)
        XCTAssertEqual(XCTWaiter.wait(for: [highlighted], timeout: 8), .completed)
        capture("Search")
        result.tap()
        wait(app.buttons["reader.share"])
        tap("OCR Text")
        wait(app.staticTexts["Serial VIOLET-71"])
        wait(app.images["stamp"])
        capture("OCR figure")
        tap("reader.more")
        tap("reader.collections")
        tap("membership.new")
        let name = app.textFields["collection.name"]
        wait(name)
        name.tap()
        name.typeText("Repairs")
        tap("collection.save")
        let row = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'membership.' AND label == 'Repairs'")).firstMatch
        wait(row)
        row.tap()
        let added = XCTNSPredicateExpectation(predicate: NSPredicate(format: "value == 'Added'"), object: row)
        XCTAssertEqual(XCTWaiter.wait(for: [added], timeout: 8), .completed)
        tap("membership.done")
        app.terminate()
        app.launch()
        wait(app.buttons["document.3"])
        sidebar()
        let collection = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'sidebar.collection.'")).firstMatch
        wait(collection)
        collection.tap()
        wait(app.navigationBars["Repairs"])
        wait(app.buttons["document.3"])
        XCTAssertEqual(app.staticTexts["library.count"].label, "1 document")
        tap("library.options")
        tap("library.edit")
        tap("collection.delete")
        tap("collection.confirmDelete")
        wait(app.navigationBars["Documents"])
        wait(app.buttons["document.5"])
    }

    func testUpload() throws {
        try openLibrary()
        // The fixture photo has new bytes but the same text as January.
        let copyTitle = "Library test copy"
        uploadPhoto(title: copyTitle)
        wait(app.navigationBars[copyTitle])
        wait(app.buttons["reader.share"])
        let alreadyInLoom = app.descendants(matching: .any)["reader.alreadyInLoom"]
        XCTAssertFalse(alreadyInLoom.exists)
        tap("OCR Text")
        wait(app.staticTexts["January service"], seconds: 20)
        // The photo was turned sideways. Only the display should turn it back.
        tap("Original")
        waitForImage(portrait: true)
        tap("reader.more")
        tap("reader.orientation")
        waitForImage(portrait: false)
        tap("reader.more")
        tap("reader.orientation")
        waitForImage(portrait: true)
        tap("reader.duplicates")
        let january = app.buttons["duplicates.open.1"]
        wait(january)
        XCTAssertTrue(january.label.contains("Possible text match"))
        capture("Possible duplicates")
        january.tap()
        wait(app.navigationBars["Orchard Power Invoice"])

        app.terminate()
        app.launch()
        wait(app.buttons["document.5"])
        select("sidebar.duplicates")
        wait(app.buttons["document.1"])
        XCTAssertEqual(app.staticTexts["library.count"].label, "2 documents")
        let copy = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH 'document.' AND label CONTAINS %@", copyTitle
        )).firstMatch
        wait(copy)
        let copyID = try XCTUnwrap(Int64(copy.identifier.dropFirst("document.".count)))
        guard copyID > 5 else { return XCTFail("Refusing to delete a corpus document") }

        // A new upload key with identical bytes must open the same copy and
        // leave its original title intact. Check its ID before deleting it.
        uploadPhoto(title: "This title must not replace the first")
        wait(alreadyInLoom)
        wait(app.navigationBars[copyTitle])
        tap("reader.more")
        tap("reader.info")
        guard app.descendants(matching: .any)["info.title.\(copyID)"].waitForExistence(timeout: 8) else {
            return XCTFail("The repeated upload opened a different document")
        }
        tap("Done")
        tap("reader.more")
        tap("reader.delete")
        tap("reader.confirmDelete")
        wait(app.navigationBars["Documents"])
        wait(app.buttons["document.5"])
        XCTAssertEqual(app.staticTexts["library.count"].label, "5 documents")
        sidebar()
        wait(app.buttons["sidebar.all"])
        XCTAssertFalse(app.buttons["sidebar.duplicates"].exists)
        tap("sidebar.all")
        tap("library.import")
        wait(app.buttons["Choose File"])
        tap("Cancel")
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
        tap("document.3")
        let star = app.buttons["reader.star"]
        wait(star)
        if star.label == "Star" { star.tap() }
        XCTAssertEqual(star.label, "Unstar")

        // Interrupt the request after the app has staged the real photo and receipt.
        relaunch("LOOM_TEST_INTERRUPT_UPLOAD")
        wait(app.buttons["document.5"])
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
        wait(app.buttons["document.5"])
        select("sidebar.starred")
        wait(app.buttons["document.3"])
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
                      "Missing \(element) at line \(line)", file: file, line: line)
    }

    private func tap(_ id: String, file: StaticString = #filePath, line: UInt = #line) {
        let element = app.buttons[id].firstMatch
        guard element.exists || element.waitForExistence(timeout: 10) else {
            return XCTFail("Missing button \(id) at line \(line)", file: file, line: line)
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
