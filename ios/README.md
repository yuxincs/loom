# Loom for iPhone and iPad

Open [Loom.xcodeproj](Loom.xcodeproj), choose the **Loom** scheme and select
an iPhone or iPad running iOS or iPadOS 17 or later. The universal SwiftUI
app uses Swift 6, PDFKit, VisionKit and PhotosUI. It has no third-party
runtime dependencies. To run on a physical device, select your development
team in Signing & Capabilities and use a bundle identifier you control.

## Connect a device

1. Enable [Core’s HTTPS listener](../README.md#device-access) with a
   certificate trusted by the device and valid for the server hostname.
2. On the Core host, create one token per device in the correct library.
   For example, run `backend/target/release/loom device create "My iPad"`
   with the same `LOOM_DATA` as the server.
3. Enter the server origin, such as `https://loom.example.com:8443`, and the
   `token` value printed by the command. The app adds `/api/v1` automatically.
   Tap **Connect**. Allow local network access when using a LAN address.

The token grants full library access, including deletion. Loom stores a
validated login in the device-only Keychain. Requests to Core attach the
bearer token, including for previews, originals and OCR images. The client
rejects redirects and uses system TLS validation. It never connects to AI.
Keep the unauthenticated loopback listener private.

**Settings → Disconnect** removes the saved login, local stars and all pending
uploads from this device. If Loom can’t open a saved login, **Try Again**
preserves those pending uploads. **Forget Login** performs the same cleanup
as Disconnect. A pending scan may be your only copy. Retry the upload before
disconnecting if you want to keep it.

After confirmation, Loom cancels the active upload and waits for local writes
to finish. It removes pending files before deleting the Keychain login. If file
cleanup fails, the login stays in place so you can retry. Documents already
received by Core stay in the library. To invalidate the token on the server,
use `loom device list` and `loom device revoke <id>`. Revoke a lost device
immediately.

## Use the library

- Browse by grid or list and scroll to load more. Search uses the same
  relevance ranking as the web app. Change the sort order in View Options.
- Open the sidebar to switch between all documents, device-local stars and
  collections. A collection description enables automatic matching. Manage
  membership from a document’s **More → Collections** menu.
- Switch between the original and **OCR Text**. PDFs scroll continuously.
  Multi-page PDFs have a collapsible thumbnail rail. Share or save either
  the original or the modified document after edits or scan corrections.
  A modified export uses the Loom title and the file's extension.
  OCR text supports Markdown, tables and on-demand
  figures. External links and arbitrary HTML are inactive.
- In the reader choose **More → Reprocess & Replace Title** to rerun OCR,
  scan correction, title generation, indexing and smart collection matching.
  This replaces a custom title too. You can keep reading while Core works.
  If extraction fails, the previous version stays available and you can retry.
- Open the thumbnail rail and tap **Edit** to move or remove PDF pages.
  Preview the draft in **Original** or **OCR Text**. Use **Undo** for the
  last change, **Cancel** to discard the draft or **Save** to update Loom.
  Editing requires a complete OCR page map. Core regenerates the title and
  reuses existing OCR and matching search vectors.
- Choose **Merge Documents** in the library’s View Options or the reader’s
  More menu. Select the sources, arrange them in merge order and tap
  **Merge**. **Delete Source Documents** is on by default. Turn it off to
  keep the individual originals. The combined PDF opens as a new document.
  See [editing and merging PDFs](../README.md#editing-and-merging-pdfs).
- Tap **+** to choose a PDF, JPEG or PNG, pick a photo or scan pages with a
  supported camera. An empty title lets Loom name the document. If an upload
  is interrupted, open **Resume Upload** in the toolbar and tap **Retry**.
  The protected pending copy keeps the same bytes, title and idempotency
  key across launches. It is excluded from backups and removed on success
  or discard. On iPad, finish or close an open import before starting one
  in another window.
- An exact repeat upload opens the existing document with **Already in Loom**.
  **Duplicates** in the library shows other files with matching text or
  existing byte-identical copies. Open a match in the reader to compare it.
- The reader applies scan corrections automatically. Choose **Show Original
  Orientation** in the reader menu to see the source. On a deskewed PDF page
  use that view for native text selection and links.

The reader keeps recently opened files and OCR results in memory for the
current library. Its least recently used cache holds up to 16 document IDs
and an estimated 64 MiB of payloads. A larger file still opens without being
cached. The list validates OCR details and file revisions independently, so
a new transcript can reuse unchanged PDF bytes. Reopening an unverified
transcript after five minutes checks Core again. Processing, returning to
the foreground and manual retries also request fresh details. A memory
warning or disconnect clears both reader and thumbnail caches. Sharing
and saving an edited document always requests the selected version from
Core.

Library covers and PDFKit page thumbnails share a separate in-memory LRU
cache per library, limited to 128 images and 40 MiB of decoded pixels.
Previews follow the document's file revision. Reordering a draft reuses
the source page's preview, and switching orientation uses a distinct
preview. Updating OCR alone keeps the previews.

## Development

The Swift models and endpoint methods in
[`Core.generated.swift`](Loom/Networking/Core.generated.swift) are generated
from [`api/core.json`](../api/core.json). The generated source is included
so ordinary Xcode builds need no Node installation. After contract changes,
run `npm ci --prefix api` and `npm run build --prefix api` from the repository
root to regenerate both clients and the API site.

For an unsigned device build and the end-to-end UI checks, run the following
from the repository root with Xcode selected.

```sh
xcodebuild -project ios/Loom.xcodeproj -scheme Loom -configuration Release \
  -destination 'generic/platform=iOS' CODE_SIGNING_ALLOWED=NO build
cargo e2e --ios
```

The UI checks require the [backend test prerequisites](../README.md#development)
and an installed iOS simulator runtime for iPhone 17 Pro and 11-inch iPad Air
(M3). Run `cargo e2e --ios --scenario find-hotel` for just the initial
uploads and hotel search on both device sizes.

The [Rust runner](../e2e/ios/mod.rs) creates one disposable simulator at a time
with `xcrun simctl` and launches XCUITest with `xcodebuild`. Each gets a
fresh HTTPS library, a temporary test CA, deterministic model fixtures and
[synthetic documents](../e2e/testdata/) in Files and Photos. The driver
removes each device and its test data on exit.

The [Swift adapter](../e2e/ios/Driver.swift) receives one action at a time
over a private loopback connection. For `upload` it opens Choose File, uses
the system picker and reads the document ID and title from the app.
The runner checks the [same expectations](../e2e/scenarios/) as HTTP and
Chrome. See the [adapter protocol](../e2e/README.md#how-rust-invokes-the-adapters).

The full iOS run also exercises [native regressions](../e2e/ios/Regressions.swift)
such as interrupted uploads, login and deletion failures, and pending
files and star preferences across cold launches. The tests never use an existing library or physical device.
Camera capture needs a supported physical device.
