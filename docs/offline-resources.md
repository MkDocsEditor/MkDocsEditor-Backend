# Offline resources (design draft)

Status: draft for review, nothing implemented. Written by the backend session together with the
Android and web sessions. Companion design: [pdf.md](pdf.md).

MkDocsEditor must be usable offline: that is why documents are Automerge documents. Text already
works offline (see [sync-protocol.md](sync-protocol.md), "Guarantee: edits are never lost").
Files do not: adding an image to a page needs the server today, and images that were never
downloaded are missing offline. This design closes that gap. While offline, a user can add,
replace and delete images and other files, see them in the page right away, and everything syncs
when the server can be reached again. Working offline should feel as if the backend were not
needed, except for what only the backend can do.

## Contents

1. [Decisions](#1-decisions)
2. [Today](#2-today)
3. [Overview](#3-overview)
4. [Staging on the client](#4-staging-on-the-client)
5. [The uploads API](#5-the-uploads-api)
6. [Where the file goes](#6-where-the-file-goes)
7. [Name conflicts: rename and reference rewrite](#7-name-conflicts-rename-and-reference-rewrite)
8. [Order on reconnect](#8-order-on-reconnect)
9. [What other clients show](#9-what-other-clients-show)
10. [Rejected uploads](#10-rejected-uploads)
11. [Replacing and deleting offline](#11-replacing-and-deleting-offline)
12. [Not offline: moves, folder and page operations](#12-not-offline-moves-folder-and-page-operations)
13. [Expiry and cleanup](#13-expiry-and-cleanup)
14. [Offline reading: prefetch](#14-offline-reading-prefetch)
15. [Android](#15-android)
16. [Web](#16-web)
17. [Backend implementation](#17-backend-implementation)
18. [Compatibility](#18-compatibility)
19. [Phases, PRs and tests](#19-phases-prs-and-tests)

## 1. Decisions

Markus decided two points on which the clients disagreed:

1. **Name conflicts are solved by the server.** If the name an offline client used is taken by
   a different file when the upload arrives, the server stores the upload under a free name and
   rewrites the links to it (section 7). The client gets the final path and id back and never
   rewrites the link itself.
2. **Clients register their pending uploads before their documents sync.** On reconnect, a
   client first sends the metadata of everything it staged (path, sha256, size, uploader). Only
   then do its documents sync, and only then does it send the bytes. Other clients show "Waiting
   for upload from Anna" for such a link instead of a broken image (section 9). Registrations
   that never complete expire (section 13).

Decided by this design:

3. **One upload path for online and offline, in every client.** A client always stages a file
   locally first, writes the link, and registers and uploads it through the queue. Online this
   happens within a second; offline it waits. Both clients drop today's direct upload. Old
   clients against new servers and new clients against old servers are out of scope (Markus,
   section 18).
4. **Files are addressed by path, not id.** Resource ids are a hash of the absolute server path
   (section 2), which a client cannot compute, so the uploads API works with paths and returns
   the id.
5. **Moves, renames and deletes of folders and pages stay online-only** (section 12). Replacing
   and deleting files work offline with a condition on the version (section 11).
6. **Web goes as far as an IndexedDB queue without a service worker** (section 16).

## 2. Today

**Resources** are all files in the docs folder that are not pages (`.md`). The tree
(`GET /section/`) lists them with `id`, `name`, `path`, `filesize`, `modtime`, `mimeType`,
`kind`, `thumbnail`, `model` and `modelRevision` ([references.md](references.md) section 9).

**Ids** are `xxhash64` of the **absolute server path** (`wiki.TreeManager.GenerateID`), so a
client cannot compute an id from a path. Both clients resolve the relative link of a page
against their copy of the tree and take the id from there (Android `WikiTree.resolve`, web
`services/treeIndex.ts`). A move changes the id. The redirect table maps old ids to new ones
([references.md](references.md) section 7).

**Upload:** `POST /resource/{sectionId}/{name}/`, multipart field `file`.
`TreeManager.CreateResource` creates the file with `O_EXCL`. An existing name gives
`409 conflict`. Then the tree is rebuilt, a commit made, and the answer is the resource JSON.
There is no content hash, no size limit on this route (the MCP upload URL has
`server.maxUploadBytes`, default 64 MiB), and no resume. Clients pick a unique name against
their cached tree before uploading, and shrink large photos.

**Replace** exists only in the MCP tool `upload_resource` (`TreeManager.ReplaceResource`,
atomic). **Delete:** `DELETE /resource/{id}/`. **Move/rename:** `POST /move/`, with the move
engine rewriting references in all pages ([references.md](references.md) section 5). The late
fix rewrites references that offline clients bring to old paths of moved items when a page is
written (section 6 there).

**What breaks offline:**

| | Android | Web |
|---|---|---|
| Add a file to a page | fails ("Adding images needs the page on the server") | fails ("Upload failed"), nothing kept |
| See an image never viewed | "missing" placeholder | missing (no image bytes kept across reloads) |
| See an image viewed before | from `filesDir/resources` | only until the tab reloads |
| Replace/delete a file | fails | fails |
| Others see a link to a file still on its way | broken image | broken image |

## 3. Overview

```
 client (offline)                         client (back online)                     server
 ────────────────                         ────────────────────                     ──────
 pick/paste file
 shrink, sha256, uploadId
 store bytes in staging
 insert link (Automerge edit)
 preview from staging
                                          1. POST /uploads/ (metadata of all) ───▶ reserve paths,
                                             ◀── final path + id per upload        rename on conflict
                                          2. documents sync (link text arrives) ─▶ rewrite links if renamed
                                          3. PUT /uploads/{id}/content/ (chunks) ▶ verify sha256, write file,
                                             ◀── resource JSON                     commit, tree-changed
                                          drop the staged copy once the tree has it
```

Other clients see a registered upload in `GET /uploads/` and show a placeholder until the file is
in the tree.

## 4. Staging on the client

A **staged file** is a file the client holds for upload. It stays until the server has it (or the
user gives up). It has:

| Field | Meaning |
|---|---|
| `uploadId` | UUID v4 made by the client when the file is staged. The idempotency key of everything that follows |
| `sha256` | of the bytes as uploaded (after shrinking), lowercase hex |
| `size`, `mimeType` | of those bytes |
| `path` | the intended path relative to the docs folder, e.g. `garten/bilder/beet.jpg`. The client picks the name as today: sanitised, unique against its tree and its other staged files |
| `documents` | the pages the client inserted a link into: `{id, epoch, path}` at the time, plus the link destination as written (`bilder/beet.jpg`) |
| `mode` | `create`, or `replace` with the base version (section 11) |
| `state` | `staged` → `registered` → `uploading` → `done`, or `failed` (+ reason), `conflict` (replace only) |
| `finalPath`, `finalId` | from the server's answer |

The link is inserted at once as a normal Automerge edit, so the text sync needs no change. The
client's tree overlay resolves the link to the staged file, so the editor, the rendered view, the
pickers and printing ([pdf.md](pdf.md)) show it from the local copy, with a small "not uploaded
yet" badge for the uploader.

If the user pastes the same link into another page while it is still staged, the client adds
that page to `documents` and registers again (registration is idempotent and merges the list).

The bytes are content-addressed (`<staging>/<sha256>`), so the same file staged twice is
stored once. The queue record and the bytes are deleted when the tree has the resource with that
path and the client has re-keyed its caches to `finalId`.

**An explicit sign-out clears all local data of the account: staged files, page copies with
unsynced edits, the cached tree and texts.** Staged files and the links to them in the page
copies belong together; clearing one without the other would leave links to files that never
arrive. **This is a change on both clients:** today Android's sign-out removes only the token and
role and keeps the account's scope (unsynced copies upload at the next sign-in), and web keeps
unsaved edits in its offline store across sign-out.

- Before clearing, when the account has unsynced data, the client shows a dialog that lists
  what would be lost: "3 pages have changes and 2 files are not uploaded yet. Signing out
  deletes them." with **Sign out anyway** and **Cancel**, plus **Sync now** while online (it
  runs the text upload and the upload queue right away and closes the dialog when nothing is
  unsynced any more). Android shows the same dialog when a server is removed.
- Only an **explicit** sign-out clears data and shows the dialog. An expired or revoked
  session (a `401`, a re-auth prompt, the server ending the session) deletes nothing: the data
  waits for the next sign-in, as today. Otherwise an expired cookie during an offline week
  would act like a sign-out.
- So staged files never outlive the account that staged them, and the next account on the
  device or browser never sees or sends them.

**Staging and the link edit may reach the server in either order.** Offline, the registration
comes first (section 8). Online, the link edit of an already connected page may reach the
server before the registration; the server handles both (section 7).

## 5. The uploads API

New endpoints. They need the `editor` or `admin` role
(app tokens: `write`), except `GET /uploads/`, which any role can read.

### Register: `POST /uploads/`

Body: up to 100 uploads per call. Clients send everything not yet `done` in one call on reconnect.

```json
{
  "device": "Pixel 8",
  "uploads": [
    {
      "uploadId": "5b0c8f0e-…",
      "path": "garten/bilder/beet.jpg",
      "sha256": "9f86d08…",
      "size": 1834201,
      "mimeType": "image/jpeg",
      "mode": "create",
      "documents": [
        { "id": "1893…", "epoch": "k2…", "path": "garten/index.md", "destination": "bilder/beet.jpg" }
      ]
    }
  ]
}
```

Answer `200`, one result per upload in the same order:

```json
{
  "results": [
    {
      "uploadId": "5b0c8f0e-…",
      "state": "registered",
      "path": "garten/bilder/beet-2.jpg",
      "id": "4471…",
      "renamed": true,
      "received": 0
    }
  ]
}
```

| `state` | Meaning |
|---|---|
| `registered` | the path is reserved for this upload. `received` bytes are already there (resume) |
| `done` | nothing to send: the file is already at `path` with this sha256 (a retry after a lost answer, or another client uploaded the same file). `resource` holds the resource JSON |
| `rejected` | not possible, `reason` and `message` say why (section 10). The registration is kept so other clients see "failed" |
| `conflict` | `replace` only: the file changed since the base version (section 11) |

`path` and `id` are final: the id is the one the resource will have, so clients can key their
caches now. `GET /resource/{id}/…` answers `404` until the upload is done. `renamed` is true
when `path` differs from the requested one (sections 6 and 7).

Registering again with the same `uploadId` returns the current state and never reserves a
second path. A changed `sha256` or `size` is allowed while nothing has been received (the user
re-shrank the photo); afterwards it is `409`. An `uploadId` belongs to the account that
registered it.

### Send the bytes: `PUT /uploads/{uploadId}/content/`

The whole file in one request, or in chunks with
`Content-Range: bytes <first>-<last>/<size>` (at most 8 MiB per chunk). A chunk must start at
the current offset, else `409` with `details.received`. `HEAD /uploads/{uploadId}/` answers
`Upload-Received: <bytes>`.

Each chunk is answered with `204` and `Upload-Received`. The last chunk is answered once the
server has checked size and sha256 and written, committed and indexed the file: `201` with the
resource JSON. A wrong sha256 gives `422` with `reason: "hash-mismatch"`, and the received
bytes are dropped. A `PUT` after `done` answers `200` with the resource JSON, so a lost answer is
harmless.

### List: `GET /uploads/`

All registrations that are not finished (`registered`, `receiving`, `rejected`), and those that
finished (`done`, `expired`, `cancelled`) in the last 24 hours:

```json
{
  "uploads": [
    {
      "uploadId": "5b0c8f0e-…", "path": "garten/bilder/beet-2.jpg", "id": "4471…",
      "state": "receiving", "size": 1834201, "received": 524288, "mimeType": "image/jpeg",
      "uploader": { "accountId": "k3x8…", "displayName": "Anna", "color": "#e8590c" },
      "device": "Pixel 8", "createdAt": "…", "updatedAt": "…", "expiresAt": "…",
      "reason": null
    }
  ]
}
```

The events websocket sends `{"type": "uploads-changed"}` (debounced to at most one per second)
when this list changes, and `tree-changed` when an upload is done, as for every change in the
docs folder.

### Cancel: `DELETE /uploads/{uploadId}/`

The uploader (or an admin) gives up an upload: the reservation and the received bytes are dropped.
`204`, also when it is already gone. The links stay in the text. Removing them is a normal edit
of the user.

### Existing routes

- `POST /resource/{sectionId}/{name}/` stays only for the deployment window: the backend ships
  first (section 18), and the clients in use keep calling it until their new versions arrive.
  Meanwhile it answers `409` when the path is reserved by a registration with a different
  sha256, and it gets the size limit `server.maxUploadBytes` (`413`). It is removed once both
  clients upload through `/uploads/` (B4).
- `DELETE /resource/{id}/` gets an optional condition (section 11).

## 6. Where the file goes

The server decides the final path when the upload is registered, in this order:

1. **The page moved meanwhile.** For uploads with `documents`, the server finds each page's
   current path through the redirect table (id + epoch, as for document websockets). The link
   destination as written is resolved against the page's **current** path. Then the link text
   stays correct without a rewrite, because relative links move with the page. With several
   documents, the first one decides, and the others get rewrites if needed (section 7).
2. **The target folder moved meanwhile.** If the resolved folder does not exist, but the folder
   at the path the client asked for was moved (redirect table), the file goes into the moved
   folder, and the link is rewritten (section 7).
3. **The target folder was deleted or never existed.** The folders are created (`mkdir -p`,
   validated names, inside the docs folder). The user put the file there on purpose. An empty
   section with one image is no harm.
4. **Name taken.** Another file at the path with a different sha256, or a registration of
   another upload with a different sha256. The server picks a free name, `<stem>-2.<ext>`,
   `<stem>-3.<ext>`, …, and marks the upload `renamed`. The same sha256 at the path is no
   conflict: the upload is `done` (a file is there) or joins the other registration, and
   whichever sends the bytes first completes both.
5. **Invalid path.** Outside the docs folder, a hidden or blacklisted name (`mkdocs.yml`
   and the other names the move validation refuses, see [references.md](references.md)
   section 5 "Validation"), or a `.md` name
   (pages are not resources). Rejected (section 10).

The decision is recorded with the registration and checked again when the last chunk arrives,
under the tree lock. A registration reserves its path: no other upload, REST upload, move or
MCP tool can put a different file there meanwhile. A move of the folder that holds a
reservation moves the reservation with it (the move engine maps reserved paths like tree paths).

## 7. Name conflicts: rename and reference rewrite

When the final path differs from what the client wrote into its pages (`renamed`, or a moved
folder), the **server** rewrites the links, as the move engine does. The client must not do
it as well: two identical replacements of the same text by two actors would merge into
duplicated text.

Unlike a move, the old path is not free: another file may live there, with links to it that
are correct. So the rewrite is scoped:

- only in the pages listed in `documents` of the registration (Android and web track where
  they inserted the link, section 4);
- only links whose destination resolves to the requested path;
- only links whose characters were written by the uploading account (per-character authorship,
  [sync-protocol.md](sync-protocol.md) section 7). A link to the same path written by someone
  else points to the other file and stays.

**When.** The link text usually reaches the server *after* the registration, with the page's
sync (section 8). So the server keeps an **upload rename** for each such upload
(`uploadId`, account, documents, requested path, final path). It applies it:

- at registration, to pages that already contain the link;
- in the late-fix step that runs before a page is written to disk
  (`docSession.fixMovedReferencesLocked`, [references.md](references.md) section 6
  "Late fixes"), as a change of the server actor, which reaches all clients through sync;
- once more when the upload is done.

An upload rename stays active until 30 days after the upload is done. The rewrite uses the
move engine's reference edits (`references.ReferenceEdits`/`SpliceEdits`), so the style of the
link is kept (angle brackets, titles, attributes like `{ width="300" }`).

**The uploader's client** re-keys its staged file to `finalPath`/`finalId` when the answer
arrives, and resolves both the requested and the final path to the staged file until the
rewritten link reaches it through sync. When the upload is done, it seeds its image cache with
the staged bytes under `finalId` and the version from the resource JSON (web: the blob URL in
`services/resourceUrls.ts`; Android: `PreviewFileCache` and the resource store), then drops
the staged record. The preview switches to the tree item without downloading the file again
and without a flicker.

## 8. Order on reconnect

The client does this, in this order, whenever it reconnects (and right away when a file is
staged while online):

1. **Register** the staged uploads in state `staged`, i.e. never registered or changed since
   (re-shrunk), with one `POST /uploads/`. This is a **gate**: a function behind a mutex, per
   server scope, which whoever comes first runs (a document session, the text upload worker,
   the file upload worker), while the others wait for the same result. With nothing in state
   `staged`, which is the normal case, it opens at once without a request. Entries already
   `registered` need no new registration before text sync; registering them again after an
   expiry is the upload worker's job. The gate opens after the answer, or after 10 seconds or
   an error, so a failing uploads endpoint never blocks text sync. Text sync must never depend
   on files. Edits of an open page still go into the local copy at once; only the network
   connect waits. A session that is already connected is never held back: online, the link
   edit may then reach the server before the registration, and the server handles that order
   too (section 7, "at registration, to pages that already contain the link").
2. **Sync documents** as today. The link text arrives at the server, which applies upload
   renames if any (section 7).
3. **Send the bytes** in the background, oldest first, images before other files, one upload at
   a time, resuming at `received`. Large files never hold back text.

If a client skips step 1 (an old version, a crash in between), nothing breaks. Others see a
broken link until the file arrives, as today.

## 9. What other clients show

A client resolves a link to a file in this order:

1. The tree has the path → the resource, as today.
2. Its own staging has the path → the local copy (uploader only).
3. `GET /uploads/` has a registration for the path:
   - `registered`/`receiving`: a placeholder box with the alt text, a cloud icon and "Waiting
     for upload from Anna (Pixel 8)". With `received > 0`, a progress bar.
   - `rejected`: "Upload from Anna failed: file too large" (the `reason` text).
4. Otherwise → missing, as today.

Clients refetch `GET /uploads/` on connect, on `uploads-changed` and on `tree-changed`, and
check the links of open pages again after each refetch (see also the client rule in
[references.md](references.md) section 12 "After a move"). The file panels (Android resource
picker, web Files panel) list pending uploads under "Uploading" and not under "Broken links".
The link checks (`GET /references/broken/`) report such links with `pending: true` and the
upload's state.

## 10. Rejected uploads

| `reason` | When | Retry? |
|---|---|---|
| `forbidden` | the account is a reader now, or the token only has `read` | no |
| `too-large` | `size` > `server.maxUploadBytes` | with a smaller file |
| `quota` | the account's pending bytes would exceed `server.uploads.maxPendingBytes` (default 1 GiB) | later |
| `invalid-name`, `blacklisted` | see section 6, step 5 | with another name |
| `hash-mismatch` | the bytes did not match the sha256 (from `PUT`) | yes, automatically, from 0 |

**The link text is never removed by the server.** The uploader's client marks the staged file
`failed` and shows the reason on the image (in the editor and the rendered view) and in the
uploads list, with actions:

- **Try again**, for reasons that may pass later.
- **Use a smaller version**, for `too-large` images: re-shrink, new sha256, register again with
  the same `uploadId`.
- **Choose another name** (`invalid-name`, `blacklisted`): the client edits its own link here,
  because the server did not touch it. This is a user edit, not a rename by the server, so
  there is no duplication.
- **Remove from page**: deletes the link (a normal edit) and cancels the upload.
- **Save file elsewhere**: hands the staged bytes to the system (share sheet, download), so
  nothing is lost.

Other clients show the failed state (section 9) until the uploader acts or the registration
expires.

## 11. Replacing and deleting offline

**Replace** (a new version of an existing file, same path and id): the client stages with
`mode: "replace"` and the base version it replaced, `base: {"sha256": "…"}` when it holds the
old bytes, else `base: {"size": …, "modtime": "…"}` from its tree. The server compares at
registration and again under the tree lock at the last chunk:

- base matches → `registered`, and on completion the file is replaced atomically
  (`ReplaceResource`), so links and id stay.
- base differs (someone else changed the file meanwhile) → `conflict` with `details.current`
  (size, modtime, uploader of the last change). The client asks: **overwrite anyway** (register
  again with the current version as base), **keep both** (stage as a new file
  `<stem>-2.<ext>` with `mode: "create"`; the link stays on the old file and the user decides),
  or **discard** the local version.
- the file is gone (deleted or moved) → `conflict` with `details.current: null` and, if moved,
  `details.movedTo`. Same choices, "overwrite" meaning "create it again".

The server hashes existing files on demand for this comparison. Hashes are cached by path, size
and modtime in `<stateDir>/hashes/`.

**Delete:** the client queues the delete with the version the user saw and the backlinks
(`GET /resource/{id}/backlinks/`) it showed in the confirmation. On reconnect, it fetches the
backlinks again. If new pages link to the file, it asks again ("2 more pages use this image
now"). Then it sends `DELETE /resource/{id}/` with `If-Match: "sha256:<hex>"` or
`If-Unmodified-Since: <modtime>`:

- `204` deleted.
- `412` the file changed since → ask the user again, showing the new version.
- `404` with `details.movedTo` → it moved; ask again with the new path.
- `404` without → already gone, done.

Deleting a staged file that was never uploaded is a local cancel (`DELETE /uploads/{id}/` if it
was registered).

## 12. Not offline: moves, folder and page operations

Out of scope, on purpose:

- **Moving or renaming** files, pages or folders. The move engine rewrites references in every
  page of the wiki, also those the client does not have or that others are editing right now,
  and it validates against the current tree. Replaying a queued move later can conflict with
  moves and edits made meanwhile in ways that need the user's decision anyway. Late fixes
  already repair what offline edits bring to moved items.
- **Deleting pages or folders.** It is destructive. The client cannot see what others added
  meanwhile, and a page's Automerge history would end on the word of a stale client.
- **Creating pages and folders.** A new page needs an Automerge document that the server
  creates today (`POST /document/`). Doing it offline means client-made document identities
  (UUID and epoch) and path reservations like the ones above. It is the most valuable next
  step, but it gets its own design. Folders come into existence offline only as targets of
  uploads (section 6).

While offline, clients disable these actions with a hint "Needs a connection to the server"
and do not queue them.

## 13. Expiry and cleanup

- A registration expires when nothing happened for `server.uploads.pendingDays` (default 30):
  no chunk, no new registration. Its partial bytes are deleted, its reservation is released,
  and it shows as `expired` in `GET /uploads/` for 24 hours. After that its links count as
  broken, as today.
- The uploader is not hurt by an expiry. Its client still has the staged file and registers
  again with the same `uploadId`, which creates a new registration (and may rename if the path
  was taken meanwhile).
- `done`, `rejected` and `cancelled` registrations leave `GET /uploads/` after 24 hours. The
  table keeps `uploadId` → final path and sha256 for 90 days, so late retries are still
  answered `done`.
- On start, the server deletes partial files without a registration and registrations without
  their partial file (then `received: 0`).
- Upload renames stay active until 30 days after `done` (section 7).
- Clients drop a staged file when the tree has it. A `failed` file stays until the user acts. The
  client lists it in its uploads screen, so it is not forgotten.

## 14. Offline reading: prefetch

Offline reading needs the files of the pages the client keeps locally, not only those it happened
to show.

**Backend:** `GET /references/resources/` lists every resource linked from at least one page,
with `id`, `path`, `filesize`, `modtime`, `kind`, `thumbnail`, `model` and the number of linking
pages, from the reference index ([references.md](references.md) section 4). Clients diff it
with their cache instead of parsing every page.

**Android:**

- Its own unique work `prefetch-resources` with `NetworkType.UNMETERED` by default (a setting
  allows mobile data). It is not part of `OfflineSyncWorker`, which keeps caching page texts on
  any connection; the constraint would hold those back too. It downloads the listed images
  (`kind: image`) into the per-server resource store (below), newest pages first.
- Images up to 10 MB are fetched as originals. Larger ones are fetched as
  `thumbnail/?size=1024`, stored under their own key (`<id>@<modtime>/thumb-1024`), with the
  original loaded on demand. `DownloadResourceUseCase` never returns a thumbnail as the file for
  open, download or share; only the preview and printing may use it. 3D models get their still
  (`thumbnail/`); the STL loads on demand. Other kinds (PDF, ZIP, video) are not prefetched; a
  setting "Keep all files offline" includes them.
- Budget: a setting with 250 MB / 1 GB (default) / 5 GB / unlimited / off. When it is full,
  the least recently shown files go first, by a timestamp the app stores with each file when
  the preview loads it (file atime is unreliable on Android). Staged files never count and are
  never evicted.
- **Fix:** `AppStorageManager` writes `filesDir/resources/<resourceId>/<name>` for all servers
  together. It moves into the server scope (`WikiScope`), keyed by id and modtime. The old
  directory is dropped on upgrade (it is only a cache).

**Web:** no prefetch. Without a service worker the app does not load offline at all, and image
bytes are kept only in memory (section 16). Offline reading on web means a tab that is already
open.

## 15. Android

Written with the Android session. Paths: `app/…` = `app/src/main/java/de/markusressel/mkdocseditor/`,
`rest/…` = `rest/src/main/java/de/markusressel/mkdocsrestclient/`.

- **Staging store**, per server scope (`WikiScope`): one `StagedUploadEntity` per `uploadId` in
  the per-scope ObjectBox `WikiDatabase` with the fields of section 4. It follows the scope
  switch for free, and its queries feed the uploads screen and the per-file badges as flows.
  The bytes are files in `filesDir/pending-<directory>/<sha256>`, next to
  `automerge-<directory>`; the legacy scope `ScopeDirectories.EXISTING` uses `filesDir/pending`.
  EXISTING can hold data of several servers (that is why `StoredDocument` has `origin`), so
  records carry `origin`, and the worker and the gate only take records of the current origin.
  Blobs are shared by sha256, so a blob is deleted only when no record references it.
- **Sign-out wipes the account's scope** (new; today `AuthRepository.signOut` only removes the
  token and role). Like `WikiScope.forget` does for a server, but only for this (server,
  account) directory: ObjectBox data, Automerge copies, `StagedUploadEntity` records and their
  blobs, the `pending-<directory>` folder. In EXISTING only the records and copies of that
  origin go (`deleteCopiesOf(origin)`).
- **Explicit sign-outs only:** `AccountViewModel.signOut`, revoking the own session in the
  sessions list (it calls `signOut`), and `BackendConfigEditViewModel.signOut`. An expired or
  revoked session (`401`, `UnsyncedUploadWatcher.Result.SignedOut`, the server ending the
  session) deletes nothing.
- **The dialog** before sign-out and before removing a server (`WikiScope.forget(backendId,
  origin)`; `BackendConfigEditViewModel` → `DeleteBackendConfigUseCase`) counts staged files
  next to `unsyncedPages()` ("N pages hold edits and M files are not uploaded yet"), with Sign
  out / Remove anyway, Cancel, and Sync now while online. **Sync now** runs
  `UploadUnsyncedChanges` and `upload-staged-files` right away and closes the dialog when
  `PendingUploads`, the open pages' unsynced state and the staged records are all empty.
  `deleteUnused()` also removes the `pending-<directory>` folders of unused scopes at the next
  start.
- **Insert:** `UploadFilesUseCase` splits into *stage* (shrink, hash, store, choose the name
  against the tree plus the staging store, insert the Markdown) and *send* (the worker). The
  "append images" button (PR #254), the resource picker's Upload tab and the file browser
  upload all stage; the file browser stages with `documents: []`. `documents[].epoch` comes
  from `StoredDocument.epoch` of the page's local copy. Non-image files are copied from the
  content URI into staging as a stream while hashing, never as a whole `ByteArray` (today
  `EditorFiles.read` reads everything into memory; images still need that for shrinking).
  Camera photos (`cacheDir/camera`) are deleted after the copy into staging, not after the
  upload. The offline message "Adding images needs the page on the server" goes away.
- **Tree overlay:** one merged tree instead of patches in several places:
  `WikiTree.withPending(staged, othersPending)` adds synthetic `WikiItem.Resource` entries,
  flagged as staged (own) or pending (others, with uploader and state). The pickers, the link
  checks, `resolve`, `imageGeneration` and printing see them without changes.
  `EditorResources.load` only branches on the flag: bytes from staging, or the placeholder of
  section 9 for others. `imageGeneration` thereby includes staged entries, so the preview swaps
  to the server copy after the upload. `ServerEvents` learns `uploads-changed`.
- **Gate:** an app-scoped `PendingRegistrations` per server scope with
  `suspend fun awaitRegistered()` behind a mutex (section 8). `AutomergeDocumentSyncManager`
  lives in the `rest` module, which cannot see app code, and reconnects from a `Handler`. So
  `rest` gets `fun interface ConnectGate { suspend fun awaitOpen() }`, injected through
  `SyncedDocumentFactory` and awaited before every websocket open, reconnects included.
  `UploadUnsyncedChanges` and the file upload worker call the same gate.
- **Worker:** WorkManager unique work `upload-staged-files` next to `upload-unsynced-changes`
  (needs CONNECTED, linear backoff 1 min, re-enqueued on network and session changes). It passes
  the gate, then streams each file from the staging store in 4 MiB chunks, resuming at
  `received`. `RequestManager` gets a streaming body (no whole `ByteArray` in memory). No
  foreground service: Android 16 limits `dataSync` foreground services, and the chunked resume
  makes one unnecessary. A run sends chunks for at most about 8 minutes (WorkManager stops a run
  at 10), then returns `retry` and resumes at `received` next time.
- **Uploads screen**, opened from the file browser's top bar (the main screen) and from the
  editor's overflow menu, each with a badge while something is staged or failed. It offers
  Try again / Use a smaller version / Save file elsewhere / Cancel upload, plus "Open page" for
  the rest. **"Remove from page" exists only in the editor**, on the image: editing a page that
  is not open would change its Automerge copy behind the editor's back. The editor and the
  preview show a badge on the image with the actions of section 10.
- **Optional:** an `ACTION_SEND`/`SEND_MULTIPLE` receiver for images ("Add to page…"), which
  stages into a picked page. Not needed for the rest.
- **Prefetch and the per-scope resource store:** section 14.

## 16. Web

Written with the web session. Paths are relative to `src/`.

**Scope:** an IndexedDB upload queue that survives reloads and runs whenever the app is open,
with no service worker. A service worker / app shell (loading the app offline) is out of scope:

- web is desktop-first, and Android is the offline and mobile client;
- the common web case is a connection lost while the tab is open, which this covers, because
  documents already persist;
- a service worker brings app-shell versions against backend API versions and stale-bundle
  update problems on a `:latest` k3s deployment;
- Background Sync is Chromium-only.

The queue is plain IndexedDB records with no tab-only state, so a service worker could drive it
later.

- **Store:** two object stores in `mkdocseditor-wiki`, scoped per account like the rest of the
  wiki copy: `blobs`, keyed by sha256 (content-addressed), and `queue`, keyed by `uploadId`,
  with the fields of section 4 and the API base URL. One origin can point to different servers
  through `config.json` (`backendUrl`), so the runner skips records of another base URL.
  Sign-out (`stores/signOut.ts`) clears them with the wiki copy, and now also deletes the
  account's stored copies in the offline store (the `accountStore` of `sync/localCopies.ts`,
  `mkdocseditor` `documents`), which it keeps today on purpose; unowned records stay. Before
  that, `signOut` shows the dialog of section 4 when the offline store has unsynced edits or
  the queue is not empty. Only an explicit sign-out does this: an expiring session, a `401`,
  the re-auth prompt (`stores/reauth.ts`) and the app's `onUnauthorized` never clear the queue
  or the stored copies. Blob keys carry the account (`<account>/<sha256>`), so sign-out clears
  by prefix.
- **Open question for Markus: the database.** Markus decided against a separate database. The
  web session points out a risk of putting the stores into `mkdocseditor-wiki`: the new stores
  need a version upgrade, and `sync/idb.ts` handles neither `onblocked` nor `onversionchange`.
  A tab still running the deployed build holds a version 1 connection and never closes it, so
  the first tab with the new build waits in `blocked` until every old tab is reloaded, and the
  wiki copy (tree, page texts, search) hangs with it. A database of its own
  (`mkdocseditor-uploads`, version 1, stores `blobs` + `queue`) avoids the upgrade, and it
  still meets the decision: scoped per account and cleared by sign-out together with the wiki
  copy. Either way, `idb.ts` starts closing on `versionchange` and reporting `blocked` now, so
  later upgrades are safe.
- **Sign-out dialog on web:** "Sync now" runs the upload queue. Web has no background sync of
  pages that are not open (a stored copy syncs only while its page is open), so the unsynced
  pages are listed with their titles as links, "Open to sync", instead of being synced by the
  dialog. The dialog closes once the queue is empty and no unsynced pages remain; otherwise it
  stays open with the "Open to sync" links. A headless sync of unsynced stored copies (one short-lived session per copy) would
  cost about 1 day more and is left out of W1a.
  `sync/idb.ts` gets support for several stores per database (today one store, version 1),
  with a version upgrade of `mkdocseditor-wiki`.
- **Storage:** `navigator.storage.persist()` is called when the first file is staged, so the
  browser does not evict the data under pressure. If IndexedDB refuses the Blob (quota),
  staging stops with a clear error, and the file is uploaded directly when online. The sha256
  (`crypto.subtle.digest`) needs the whole file in memory, which is fine up to
  `server.maxUploadBytes` (64 MiB). Chunks are `Blob.slice` + `PUT`, with progress through the
  XHR path in `api/client.ts`.
- **Tabs:** any tab may stage; a record is written once, by the tab that staged it. Sending
  runs in one tab, under `navigator.locks.request('mkdocseditor-upload-runner', …)`; when that
  tab closes, another one takes over. Registration runs in every tab before its own document
  sessions connect (it is idempotent and cheap), so the gate needs no coordination between
  tabs. Tabs tell each other about changes over a `BroadcastChannel`, so the overlay stays
  current. (No claim like `sync/storedCopy.ts`: that one exists because an actor id must never
  be live twice, which does not apply to uploads.)
- **Gate:** a promise that `sync/connection.ts` awaits before a session's first connect (at most
  10 s, open on error), only when the account has entries in state `staged` (never registered,
  or changed since); with none, sessions connect without any wait (section 8).
- **Insert:** `stores/tree.ts` `uploadFiles` splits into stage + send. Paste and drop in the
  editor (`editor/upload.ts`), the Files panel, "Upload files…" and dropping onto a folder all
  stage, with names from `services/upload.ts` `uniqueName` against the tree plus staged
  entries. Offline uploads no longer fail.
- **Overlay:** staged entries and `GET /uploads/` entries merge into the tree index
  (`services/treeIndex.ts`) with a marker `pending: { uploadId, state, uploader?, received? }`.
  Their id is `staged:<uploadId>` before registration and `finalId` after it. A real tree entry
  always wins (section 9). Because `GET /resource/{finalId}/…` answers `404` until the upload is
  done, `loadImages()` takes the stored Blob for own uploads and never fetches them, and shows
  the placeholder of section 9 for others' pending uploads instead of `.preview-image-missing`.
- **UI:** the folder list (`SectionView`) and search show staged and pending files with the
  subtitle "Waiting to upload" / "Uploading 40 %" / "Failed", and count them in the item count.
  The link and image pickers offer staged files. `ResourceView` of a staged file shows it from
  the Blob and offers only "Save file elsewhere" (a download) and "Cancel upload". The Files
  panel lists them under "Uploading", and its "Broken" list leaves out links to pending uploads.
- **Runner:** on connect and on the `online` event; passes the gate, then sends one file at a
  time in 4 MiB chunks with progress in `stores/transfers.ts`. `sync/events.ts` learns
  `uploads-changed`.
- **No prefetch,** and image bytes stay in the in-memory cache (`services/resourceUrls.ts`).

## 17. Backend implementation

- **New package `internal/uploads`**: the registration table (SQLite in `activity.db` or its own
  `uploads.db` in the state directory), partial files in `<stateDir>/uploads/<uploadId>.part`,
  the path decision of section 6, expiry, and the hash cache. It depends on `wiki` (tree,
  `CreateResource`/`ReplaceResource`, `LockFS`) and reaches `collab` through a small interface
  for upload renames, so `collab` asks `uploads` for active renames in its late-fix step. The
  dependency direction of AGENTS.md holds: `api` → `uploads` → `wiki`, `collab` ↔ `uploads`
  only through an interface defined in `collab`.
- **Completion** under the tree lock: check the reservation, write the file atomically
  (`wiki.WriteFileFrom`, temp file + rename), rebuild the tree, commit
  ("Upload garten/bilder/beet-2.jpg", the uploader as author, with "renamed from beet.jpg: name
  taken" in the body), the same audit entry as REST uploads, `tree-changed`. Git LFS rules apply
  as for every file.
- **Move engine:** reservations inside a moved folder move with it, and a reservation's path
  counts as taken in move validation (`MoveReasonExists`).
- **References:** `GET /references/broken/` marks links to reserved paths `pending: true`.
  `GET /references/resources/` for prefetch (section 14).
- **Configuration:** `server.maxUploadBytes` (exists, default 64 MiB) now applies to all uploads;
  `server.uploads.maxPendingBytes` (1 GiB per account); `server.uploads.pendingDays` (30).
- **Metrics:** registrations by state, bytes received, completions, renames, rejections by reason.
- **OpenAPI** and [sync-protocol.md](sync-protocol.md) (event `uploads-changed`) are updated in
  the same PRs.

## 18. Compatibility

Markus decided that no backwards compatibility is needed: old clients against new servers and new
clients against old servers are out of scope. Clients need no feature check for `uploads`.

**Deployment order:** the backend ships first, then the clients. During the short window in
which the backend runs the new API and the clients in use are still the old versions, those
keep working as today: `POST /resource/…` stays until both clients have moved (section 5,
"Existing routes"), and they ignore `uploads-changed`, because both clients ignore unknown event
types. Links to pending uploads look broken to them, as they do today.

## 19. Phases, PRs and tests

| Phase | Repo | PR |
|---|---|---|
| B1 | backend | `internal/uploads`: register/list/cancel, chunked `PUT` with resume and sha256 check, completion and commit, idempotency, limits, expiry and startup cleanup, `uploads-changed`; `POST /resource/…` respects reservations and the size limit for the deployment window; docs and OpenAPI |
| B2 | backend | path decision (page moved, folder moved/deleted, name taken), upload renames with scoped reference rewrite in the late-fix step, move engine and reservations, `pending` in broken links |
| B3 | backend | `mode: replace` with base versions and the hash cache; conditional `DELETE /resource/{id}/`; `GET /references/resources/` |
| B4 | backend | remove `POST /resource/{sectionId}/{name}/` once both clients upload through `/uploads/` |
| A1 | Android | resource store per server scope, prefetch worker and settings |
| A2a | Android | staging store, stage/send split (the direct upload goes), worker, gate, the sign-out wipe of the account's scope and the sign-out/removal dialog (touches auth/account code too): offline adding works for the uploader |
| A2b | Android | merged tree with pending entries, placeholders, uploads screen, `uploads-changed` |
| A3 | Android | replace and delete offline |
| W1a | web | `blobs` + `queue` stores, stage/send split, runner + gate, overlay for own staged files, Files panel and folder states, the sign-out dialog and clearing the offline store on explicit sign-out |
| W1b | web | others' pending uploads: `GET /uploads/`, `uploads-changed` in `sync/events.ts`, preview placeholders |
| W2 | web | replace and delete offline |

The backend ships first: B1 and B2 before A2a and W1a, B3 before A1 and A3/W2, B4 last.

**Backend tests (e2e in `internal/api`, like `move_sync_test.go`):**

- register → chunks → done; the resource is in the tree, the commit has the uploader as author;
- a lost answer: a repeated registration and a repeated last `PUT` answer `done` with the same
  resource; resume after a dropped connection at `received`;
- same sha256 at the same path from two clients: one file, both `done`;
- name taken: `renamed` with `-2`, and a connected test client of the page receives the
  rewritten link; a link to the old path written by another account stays unchanged;
- the link text arrives after the registration: rewritten in the late-fix step;
- the page moved meanwhile: the file goes next to the page's new path, no rewrite; the folder
  moved meanwhile: into the moved folder, with a rewrite; the folder deleted: recreated;
- rejections: reader, too large, quota, blacklisted, `.md`, a path outside the docs folder,
  hash mismatch;
- a reservation blocks `POST /resource/…` (409) and moves (`exists`), and moves with its folder;
- expiry and startup cleanup;
- replace with a matching and a stale base; conditional delete with `412` and `404` +
  `movedTo`;
- `GET /uploads/` and `uploads-changed` for another client; the gate timing does not block
  document sync when `/uploads/` fails.

**Client tests:** staging and overlay resolution (staged, others pending, failed, missing), the
gate order (registration before document sessions, with a timeout), resume, re-keying after a
rename, eviction never touching staged files (Android). Web adds: the queue survives a reload
and the sign-out dialog lists queued files and unsynced pages; the runner runs in one tab only (two pages, Web Locks); re-keying seeds the
cache (no second download); the gate is skipped with an empty queue; a Playwright offline test
(`context.setOffline(true)`, paste an image, the preview shows it, back online, it lands in the
tree).
