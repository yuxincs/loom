import XCTest

#if targetEnvironment(simulator)

/// These platform checks run after the shared scenarios on the same disposable simulator.
extension LoomUITests {
    private func checkCount(_ count: Int) {
        let label = count == 1 ? "1 document" : "\(count) documents"
        let matches = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "label == %@", label), object: app.staticTexts["library.count"]
        )
        XCTAssertEqual(XCTWaiter.wait(for: [matches], timeout: 8), .completed, "Expected \(label)")
    }

    @objc func testLedgerAndStarred() throws {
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

    @objc func testReaderCache() throws {
        app.launchEnvironment["LOOM_TEST_READER_CACHE"] = "1"
        try openLibrary()
        // The disposable app counts detail and file GETs separately. Use two
        // cache slots so the third file evicts a recently visited PDF.
        func open(_ name: String, reads: Int) {
            tap("document.\(id(name))")
            wait(app.buttons["reader.share"])
            wait(app.buttons["reader.requests.\(reads).\(reads)"])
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
        closeReader()
        // The navigation stack may keep the library mounted while reading.
        // Change filters to force its cover views to mount again.
        select("sidebar.starred")
        wait(app.navigationBars["Starred"])
        select("sidebar.all")
        wait(card("ledger"))
        open("bicycle", reads: 2)
        closeReader()
        open("ledger", reads: 2)
        checkThumbnails(reused: true)
        tap("OCR Text")
        wait(app.staticTexts["Planting tray"].firstMatch)
        closeReader()
        open("hotel", reads: 3)
        closeReader()
        // Reopening the ledger promoted it. The receipt should be evicted.
        open("ledger", reads: 3)
        closeReader()
        open("bicycle", reads: 4)
        tap("OCR Text")
        wait(app.staticTexts["Serial VIOLET-71"])
    }

    @objc func testNativeMergeAndExport() throws {
        try openLibrary()
        tap("library.options")
        tap("library.merge")
        wait(app.buttons["merge.submit"])
        XCTAssertFalse(app.buttons["merge.submit"].isEnabled)
        XCTAssertEqual(app.switches["merge.deleteSources"].firstMatch.value as? String, "1")
        tap("merge.cancel")

        // Check draft cancellation and export choices on a separate disposable copy.
        try merge(["hotel", "bicycle"])
        wait(app.navigationBars["Northwind Hotel Receipt"])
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
        try merge(["hotel", "ledger"])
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
        try deleteCopy(resultID)
        checkCount(documents.count)
        wait(card("bicycle"))
        wait(card("hotel"))
    }

    private func checkSignedOut(keepingListLayout: Bool = false) {
        wait(app.textFields["login.server"])
        relaunch("LOOM_TEST_CHECK_CLEANUP")
        wait(app.textFields["login.server"])
        let result = app.buttons["login.submit"].value as? String
        XCTAssertTrue(result == "Cleared" || result == "Cleared, list layout")
        if keepingListLayout { XCTAssertEqual(result, "Cleared, list layout") }
    }

    @objc func testForgetLoginAfterFailedRestore() throws {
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

    @objc func testVerifyConnectionSecurity() throws {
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
}
#endif
