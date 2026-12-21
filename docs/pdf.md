# Share as PDF (design draft)

Status: draft for review, nothing implemented. Written by the backend session together with the
Android and web sessions. Companion design: [offline-resources.md](offline-resources.md).

Users want to hand a page to someone outside the wiki as a PDF: send it by messenger or mail,
print it, keep it. The Android and web clients get a "Share as PDF" action wherever a page is
shown. The PDF looks like the rendered view of the clients, and it works offline, because
MkDocsEditor has to be usable without the server (see [offline-resources.md](offline-resources.md)).

## Contents

1. [Decision](#1-decision)
2. [What the clients have today](#2-what-the-clients-have-today)
3. [Options compared](#3-options-compared)
4. [The print stylesheet](#4-the-print-stylesheet)
5. [Android](#5-android)
6. [Web](#6-web)
7. [Folders (several pages in one PDF)](#7-folders-several-pages-in-one-pdf)
8. [Backend](#8-backend)
9. [Server rendering, if it is ever needed](#9-server-rendering-if-it-is-ever-needed)
10. [Phases, PRs and tests](#10-phases-prs-and-tests)

## 1. Decision

**The clients make the PDF themselves, with the print engine of the Chromium they already render
pages in. The backend renders nothing.**

- Android prints its rendered-view WebView through the public print API
  (`WebView.createPrintDocumentAdapter` + `PrintManager`). The system dialog saves a vector PDF
  ("Save as PDF") or sends it to a printer.
- Web prints the rendered page from a hidden same-origin iframe. The browser's print dialog
  saves it as PDF or prints it.
- Both use one print stylesheet, which lives in the shared renderer bundle of the web repo
  (section 4). The PDF therefore looks the same on both clients and matches the rendered view.

Why this, and not a server renderer:

- **It works offline for free.** Every hybrid design needs this path anyway as its offline
  fallback. With client printing, the fallback is the only path, so there is one code path
  per client instead of two.
- **The output is good.** Chromium's print engine is the one a server would run as well:
  selectable vector text, the same fonts, `@media print`, and `@page` with margin boxes for
  page numbers (Chromium 131 and later, which covers Android System WebView and current
  Chrome/Edge). The renderer is markdown-it with the clients' own plugins, so admonitions,
  code, tables, task lists and footnotes look as they do on screen. Images and 3D-model stills
  come through the loaders the clients already have.
- **It costs the deployment nothing.** A server renderer means headless Chromium in the
  backend image: about +425 MB, about 250 MB of RAM per render, and a third copy of the
  renderer bundle to keep in step. Section 9 has the measurements. That is a lot for a small
  k3s and for a feature that the clients can do offline anyway.
- **The price is one extra step.** Both clients go through the system print dialog and do
  not hand a file straight to a share sheet. Android has no public API that writes a print
  job to a file without the dialog: the `android.print` package hack uses hidden
  constructors, which the Android session rejects with minSdk 36. Drawing the WebView onto
  `android.graphics.pdf.PdfDocument` pages is public API, but the result is raster with no
  links, and it relies on WebView software drawing, which Chromium deprecated (section 5).
  On web, `navigator.share` with a file would need a server-made PDF or a JS PDF generator.

Both client sessions prefer a server PDF: Android for a direct share file and folder PDFs, web
for the Web Share API on phones. Android's second choice, if the server is too heavy, is a JS PDF
generator in the shared renderer bundle (pdfmake fed from the markdown-it tokens). It gives a
direct, offline share file on both clients. The web session tested it, and it falls short (see
"Test" below): a usable result needs a hand-written markdown-it → pdfmake mapping, which is a
second renderer to keep in step. This draft takes client printing (about 1 day per client)
because it is the least work for output that matches the rendered view, and it works offline.

**Test (web session, 2026-12-21).** One sample page from the renderer bundle (long table,
admonition, task list, 2 images, a 40-line Go block with long lines, a footnote, äöü/ß, an emoji),
checked with `pdffonts`/`pdftotext`/`pdfimages` and by eye:

- Chromium print with a draft print stylesheet (`page.pdf`, the engine of Chrome's "Save as
  PDF" and of Android WebView printing): 6 pages, 204 KB. Embedded TrueType text, code in Noto
  Sans Mono, color emoji. Images never split, table rows never split, the table header repeats
  on every page, long code wraps. **By far the best.**
- jsPDF 3 `.html()` + html2canvas: the original html2canvas aborts on our CSS ("unsupported color
  function color"). The html2canvas-pro fork gives 3.4 MB with content-stream errors, only the
  standard 14 fonts (the emoji came out as `Ø=ÞB`), code cut off at the right edge, and an image
  sliced at a page break. Not acceptable.
- pdfmake 0.3 + html-to-pdfmake: valid, 164 KB, real text, decent breaks, but the generic HTML
  conversion drops nearly all styling. The admonition is gone, the code is not monospace and
  not highlighted, and checkboxes and emoji are missing. Usable only with a hand-written token
  mapping plus about 2 MB of library and fonts.
Folder PDFs can be done on the clients too (section 7). Section 9 describes what a server
renderer would cost and when to add one: the API and the client UI below are laid out so it can
be added later without redesign.

## 2. What the clients have today

| | Android | Web |
|---|---|---|
| Renderer | WebView with `assets/preview/mkdocs-renderer.js/.css`, built from the web repo (`make updatePreview`). The app owns `preview.js`, `preview.css` and `PreviewPage` | `markdown/render.ts` (markdown-it 15 + attrs, deflist, footnote, mark, task-lists, own admonitions, a pymdownx subset, highlight.js with ~30 languages, DOMPurify). `markdown/rendererEntry.ts` builds the Android bundle |
| Images | `shouldInterceptRequest`: path → tree → `PreviewFileCache` → `GET /resource/{id}/content/` with the session's auth header. Offline: the stored copy in `filesDir/resources` | `holdImages()`/`loadImages()`: the tree gives the id, `fetch` with the cookie, a `blob:` URL |
| 3D models | PNG still from `GET /resource/{id}/thumbnail/` | interactive viewer (`ModelPreview`) |
| Print CSS | none | none for documents (only `QrPrintView`) |
| Not supported | mermaid, KaTeX (on both) | |

## 3. Options compared

| | Client print (chosen) | JS PDF generator in the bundle (pdfmake, tested) | Android `PdfDocument` + `WebView.draw` | Server Chromium + client print offline | Server WeasyPrint/Pandoc |
|---|---|---|---|---|---|
| Looks like the rendered view | yes, same renderer and CSS | only with a hand-written token mapping; generic HTML conversion drops the styling | yes, but as pictures | yes, if the server runs the same bundle | no: Python-Markdown and other CSS |
| Text | vector, selectable | vector, selectable | raster, not selectable | vector | vector |
| Links in the PDF | yes in Chrome; WebView unverified | yes | no | yes | yes |
| Offline | yes | yes | yes | only the fallback | no |
| Direct file for a share sheet | no, print dialog | yes | yes | yes, online | yes, online |
| Page breaks | CSS (`break-inside: avoid`) | its own, good | own slicing, cuts tall blocks | CSS | CSS |
| Client work | ~1 day each + shared CSS | 3–5 days web + ½ day Android | 3–4 days Android | 1 day each (fallback) + backend | as server Chromium |
| Backend image / RAM | +0 / 0 | +0 / 0 | +0 / 0 | +424 MB / ~250 MB per render (section 9) | +100–300 MB / ~150 MB |
| Code paths per client | 1 | 1 (+ print on Android) | 1 | 2 | 2 |

`PdfDocument` is out: raster output with no links, and it needs WebView software drawing, which
Chromium deprecated ("Software draw in WebView is deprecated and only maintained for backward
compatibility", `android_webview/docs/software_draw_deprecated.md`); drawing beyond the viewport
also needs `WebView.enableSlowWholeDocumentDraw()`, which slows every WebView of the app.
WeasyPrint/Pandoc is out because the output must match what users see. The JS generator is the
fallback plan if the print dialog turns out not to be good enough (section 9), but the test makes
it unattractive.

WeasyPrint/Pandoc is out: the output must match what users see, and they do not run the clients'
markdown-it plugins.

## 4. The print stylesheet

One file, `markdown/print.css` in the web repo, part of the renderer bundle, so Android gets it
with `make updatePreview`. It applies under `@media print`:

- **Light colors, always.** The `--md-*` variables are set to the light theme, whatever theme
  the app uses on screen. No app chrome.
- **Page:** `@page { size: A4; margin: 18mm 16mm 20mm }`. A4 is the default, Letter when the
  locale's paper size is Letter (the dialog can change it anyway). The page number goes in
  `@bottom-right` (`counter(page) " / " counter(pages)`), the page title in `@bottom-left`.
  Engines without margin boxes simply leave them out.
- **Breaks:** `break-inside: avoid` on `img`, `figure`, `pre`, table **rows** (`tr`, never the
  whole `table`: that pushed a long table to the next page and left a page mostly empty in the
  test), admonitions and task-list items. `thead { display: table-header-group }`, so the
  header row repeats. `break-after: avoid` on `h1`–`h4`. Very long code blocks may still
  break, which is better than clipping them.
- **Code:** `pre { white-space: pre-wrap; overflow-wrap: anywhere }`, so nothing runs off the
  page. highlight.js colors stay (light theme). Line numbers are hidden in print, because
  wrapped lines put the number gutter out of line.
- **Fonts:** the bundle ships its fonts (Noto Sans, Noto Sans Mono, as WOFF2) and names them in
  the print rules. In the test the app font was missing from the bundle and the print fell
  back to a serif. Emoji use the system's color emoji font.
- **Collapsible admonitions** (`??? note` → `<details>`) are printed open: the renderer adds
  `open` to every `details` before printing, because CSS cannot open them.
- **Images:** `max-width: 100%`, never wider than the page. The width attribute of the page
  (`{ width="300" }`) is kept.
- **Links:** external links show their URL after the text (`a[href^="http"]::after`). Links
  to other wiki pages stay plain text with their link; with `wikiUrl` set, clients rewrite
  them to the published URL first, so they work for the recipient.
- **Header block (optional, on by default):** the page title, and below it in small print the
  page path, "last changed <date> by <name>" and the published URL of the page when `wikiUrl`
  is set. It comes from the tree and the page metadata, which the clients have offline. The
  front matter is not printed.
- **3D models:** the still (`GET /resource/{id}/thumbnail/?size=1024`) in place of the viewer,
  with the file name below it.
- **Not supported in the source:** mermaid and KaTeX do not render on screen either; they
  print as code.

The stylesheet is shared, but the steps before `print()` are client code: open `details`, wait
for every image, swap model viewers for stills, add the header block. The renderer bundle gets
one function for this, `prepareForPrint(root, options): Promise<void>`, which resolves once all
images have loaded or failed. Both clients call it, so the steps stay the same.

## 5. Android

Written with the Android session.

**Entry points**

- Editor top bar overflow menu (`CodeEditorScreenContent.kt`, next to "Share link"):
  **"Share as PDF…"**.
- File browser, item menu of a document: **"Share as PDF…"**.
- File browser, item menu of a section: **"Share folder as PDF…"** (phase 2, section 7).
- Shown in both edit and view mode. It works offline. It is hidden only while the page has
  never been loaded on the device.

**Flow**

1. Render the page into an off-screen WebView with the print template: the same renderer
   bundle, `print.css`, the same `shouldInterceptRequest` image loader. Images come from
   `PreviewFileCache`/`DownloadResourceUseCase` as usual, so offline they come from the stored
   copies. Pending uploads come from staging (see [offline-resources.md](offline-resources.md)).
2. `prepareForPrint()` resolves, then `PrintManager.print(jobName, webView.createPrintDocumentAdapter(jobName), attrs)`.
   The job name is the page title, so "Save as PDF" proposes `<title>.pdf`. `attrs` default to
   A4 (Letter in Letter locales), portrait, color.
3. The system dialog saves or prints. With the "Save as PDF" printer, the user then shares the
   file from the save location. The dialog's own share target (on devices whose print service
   offers one) works too.

An image that could not load (offline and never downloaded) prints as a box with the alt text
and "Image not available offline", not as a broken-image icon. Before printing, the app shows a
snackbar "3 images are not available offline. Print anyway?".

**Considered and rejected**

- `PdfDocument` + `WebView.draw()`: public and dialog-free, but raster (about 200 dpi at 2–3x),
  no links, larger files, and a drawing path Chromium deprecated. Our own pagination would
  still cut blocks taller than a page. About 3–4 days for a worse result than the dialog.
- The `android.print` hidden-constructor hack: not public API, not with minSdk 36.
- A JS PDF generator (pdfmake) for a direct share file: tested by the web session, see
  section 1. It needs a second, hand-written renderer.
- Whether WebView's print keeps link annotations (Chrome's does) is not verified yet: check
  during phase 1.

## 6. Web

Written with the web session.

**Entry points**

- Document view ⋮ menu (`DocumentView.vue`, next to Versions / QR codes / Copy for an AI agent
  / View in the wiki): **"Print / save as PDF…"**.
- Folder actions (`ItemActionItems.vue`): **"Print folder / save as PDF…"** (phase 2, section 7).
- Ctrl+P is not taken over. The document view gets `@media print` rules instead (hide the app
  bar, side panels and editor; show the rendered page), so the browser's own print of the
  document view already gives a decent result.

**Flow**

1. Create a hidden same-origin iframe. Render the page into it with `render.ts`, `preview.css`
   and `print.css`. Images use the blob URLs of `services/resourceUrls.ts`, which work in a
   same-origin iframe. Pending uploads use the stored Blob (see
   [offline-resources.md](offline-resources.md)).
2. `await prepareForPrint(iframeDoc.body, options)`, set `iframeDoc.title` to the page title
   (Chrome proposes it as the file name), then `iframe.contentWindow.print()`, and remove the
   iframe after `afterprint`.
3. The browser dialog saves it as PDF or prints it.

Works in an open tab while offline, as long as the page and its images are loaded (the web
client keeps no image bytes across reloads, see [offline-resources.md](offline-resources.md)
section 9).

On a phone browser, the print dialog is clumsy, and there is no file for `navigator.share`.
That is accepted: web is desktop-first and Android is the mobile client. If a server PDF is
added later (section 9), the web menu item turns into "Share as PDF" with the file and the
user-activation rules the web session described (generate, then a "PDF ready, Share" snackbar
when the activation has expired).

## 7. Folders (several pages in one PDF)

Phase 2. One print job with all pages of a section, in the order of the navigation (the tree
order the clients show, which follows `mkdocs.yml` `nav` and `.pages`; see
[page-meta.md](page-meta.md)):

- First a contents page: the section title, then the page titles with their path, as links
  to anchors in the PDF.
- Every page starts on a new sheet (`break-before: page`), with its own header block.
- Links between pages of the section become anchors inside the PDF. Links to pages outside the
  section get the published URL (with `wikiUrl`) or stay text.
- Subsections are included recursively. A confirmation shows the number of pages and images
  first. Above 100 pages, or about 300 images, it warns and offers only the first level.

Both clients already have every page text locally: Android in `DocumentContentEntity`, web in
`mkdocseditor-wiki`. Images load through the usual loaders. Offline, images that were never
downloaded show the placeholder of section 5.

## 8. Backend

The chosen design needs **no backend change**. It uses only existing endpoints: the tree,
`GET /resource/{id}/content/`, `GET /resource/{id}/thumbnail/` for model stills and smaller
images, the page metadata, and `wikiUrl` from `GET /server-info/`.

Backend work only comes with section 9.

## 9. Server rendering, if it is ever needed

If the print dialog turns out not to be good enough, the next step is a direct share file.
After the web session's test, a server renderer is the realistic way to get one: the JS
generators need a second, hand-written renderer for usable output. A server renderer gives the
same output as the clients' print, but only online, so printing stays the offline path. Add it
when one of these becomes a real need: a direct share-sheet file on Android, "Share as PDF" with
a file on phone browsers, PDFs for agents through MCP, or folder PDFs too big for a phone.

### Measured cost

Measured on 2026-12-21 on the backend's runtime base `alpine:3.24` with Chromium 158, on a
desktop CPU (a k3s node will be slower). Each render started a new process (the cold start is
included). The test page had 35 A4 pages of text, code blocks and tables.

| | Result |
|---|---|
| Image: `alpine:3.24` + OpenSCAD (today) | 504 MB |
| + `chromium-headless-shell` + `font-noto` + `font-noto-emoji` | 928 MB (+424 MB) |
| + full `chromium` instead | 1.05 GB (+550 MB) |
| Without OpenSCAD, `chromium-headless-shell` + fonts | 806 MB |
| Render, 35 pages of text/code/tables | 0.75 s, peak 190 MB, PDF 0.3 MB |
| Same + 10 photos at 1024×768 | 0.94 s, peak 245 MB, PDF 2.7 MB |
| Same + 10 photos at 4000×3000 (7 MB JPEGs) | 7.8 s, peak 1.6 GB, PDF 73 MB |

So a server renderer must never hand original photos to Chromium. It uses the thumbnail
pipeline (`size=1024`, or 2048 for "print quality"), which keeps one render around 250 MB.

### Shape, if built

- `GET /document/{id}/pdf/?paper=A4|Letter&header=true|false` → `application/pdf`,
  `Content-Disposition: attachment; filename*=UTF-8''<title>.pdf`, any role (read).
  `GET /section/{id}/pdf/?recursive=true|false` for folders, with the contents page of section 7.
- Text from the live Automerge document when it is loaded, else from the file. The output is
  the same bundle and `print.css` as the clients, vendored into the backend with go:embed
  (`make updateRenderer`, like Android's `make updatePreview`).
- Chromium (`chromium-headless-shell`, one process per render, no idle process) loads the HTML
  over the DevTools protocol, waits for `prepareForPrint`, and calls `Page.printToPDF`.
  Network is off. Images and the bundle are served by request interception from disk and the
  thumbnail cache, so Chromium needs neither auth nor network.
- Limits: `server.pdf.concurrency` (default 1), a queue wait of 30 s then `503` with
  `Retry-After`, a timeout of 60 s per page and 5 min per folder, at most 300 pages per folder.
- Cache: the key is the document heads (or the file hash), the versions of the resources it
  uses, the bundle version and the options. Stored in `<stateDir>/pdf/` (LRU, 200 MB), answered
  with `ETag`, `Cache-Control: private, no-cache`.
- Build argument `PDF=true|false` like `OPENSCAD`. The feature `pdf` in `GET /server-info/`
  makes clients switch from "Print / save as PDF…" to "Share as PDF" while online and keep
  printing as the offline path.
- Alternative to Chromium in the backend image: a Gotenberg sidecar (Chromium behind an
  HTTP API, its own pod). It isolates the browser but does not save RAM, and it means another
  deployment in Markus's infrastructure repo.

## 10. Phases, PRs and tests

| Phase | Repo | PR |
|---|---|---|
| 1 | web | `print.css` + `prepareForPrint()` in the renderer bundle; `@media print` for the document view; the "Print / save as PDF…" menu item with the hidden iframe |
| 1 | Android | `make updatePreview` with the new bundle; "Share as PDF…" in the editor menu and the file browser with `PrintManager`; the offline image placeholder and the snackbar |
| 2 | web, Android | folder PDFs (section 7) |
| later | backend + clients | only if a trigger of section 9 applies |

**Tests**

- Web: unit tests for `prepareForPrint` (opens `details`, waits for images and gives up on
  failed ones, swaps model viewers for stills, header block on/off). A Playwright test prints a
  fixture page with `page.pdf()`, the same engine, and checks the page count, that the text is
  selectable (it extracts text from the PDF), and that a long code block wraps.
- Android: an instrumented test renders a fixture page in the print WebView and checks that
  `prepareForPrint` resolves with all images; a manual check of the dialog flow on a device.
- A shared fixture page in the web repo (admonitions, long code, a wide table, images, a
  model, footnotes, task lists, umlauts and emoji), used by both clients' tests and for
  checking by eye.

**Compatibility:** no protocol change. Old servers work, because client printing uses only
existing endpoints.
