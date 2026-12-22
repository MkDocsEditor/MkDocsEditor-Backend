# Offline files and pages (design draft)

Status: agreed design. Implemented: B1 (file reservations in the backend), B2 (rename records
and the link rewrite worker), B3 (pages and folders created offline) and B4 (replace, conditional
delete, the list of linked files), section 23; the exact API is in `openapi-description.yaml`. Written by the backend session together with the
Android and web sessions. Companion design: [pdf.md](pdf.md).

**Stable ids** ([stable-ids.md](stable-ids.md) section 7) changed this design: the
`reservationId` is the id of the page, folder or file a registration creates, from the
registration on, and items keep their ids through moves. Ids are no longer path hashes, there is
no redirect table (the path history of stable-ids.md section 4 replaced it), `documents[]` names
pages by `id`, and `uuid-exists` became `id-exists`. The client parts below that map
`local:<reservationId>` to a final id or re-key after a move are superseded by stable-ids.md
sections 7, 11 and 12: a page or file keeps its `reservationId` as its id, and only the joins of
stable-ids.md section 7 (a merged folder, the same file, a replace) answer another id.

MkDocsEditor must be usable offline: that is why documents are Automerge documents. Text already
works offline (see [sync-protocol.md](sync-protocol.md), "Guarantee: edits are never lost").
Files and new pages do not: adding an image or creating a page needs the server today, and
images that were never downloaded are missing offline. This design closes that gap. While
offline, a user can create pages (and the folders they live in), add, replace and delete images
and other files, see all of it right away, and everything syncs when the server can be reached
again. Working offline should feel as if the backend were not needed, except for what only the
backend can do.

## Contents

1. [Decisions](#1-decisions)
2. [Today](#2-today)
3. [Overview](#3-overview)
4. [Staging on the client](#4-staging-on-the-client)
5. [The reservations API](#5-the-reservations-api)
6. [Where an item goes](#6-where-an-item-goes)
7. [Pages created offline](#7-pages-created-offline)
8. [Link rewrites](#8-link-rewrites)
9. [Reservations, moves and the late fix](#9-reservations-moves-and-the-late-fix)
10. [Order on reconnect](#10-order-on-reconnect)
11. [What other clients show](#11-what-other-clients-show)
12. [Conflict handling](#12-conflict-handling)
13. [Rejections](#13-rejections)
14. [Replacing and deleting files offline](#14-replacing-and-deleting-files-offline)
15. [Not offline: moves, renames, deletes of pages and folders](#15-not-offline-moves-renames-deletes-of-pages-and-folders)
16. [Accounts and sign-out](#16-accounts-and-sign-out)
17. [Expiry and cleanup](#17-expiry-and-cleanup)
18. [Offline reading: prefetch](#18-offline-reading-prefetch)
19. [Android](#19-android)
20. [Web](#20-web)
21. [Backend implementation](#21-backend-implementation)
22. [Deployment](#22-deployment)
23. [Phases, PRs and tests](#23-phases-prs-and-tests)

## 1. Decisions

By Markus:

1. **Name conflicts are solved by the server.** If the name an offline client used is taken when
   its item arrives, the server picks a free name and rewrites the client's links to it
   (section 8). The client gets the final path and id back and never rewrites those links
   itself.
2. **Clients register what they created before their documents sync.** On reconnect a client
   first sends the metadata of everything it created offline. Only then do its documents sync,
   and only then does it send file bytes. Other clients show "Waiting for upload from Anna"
   instead of a broken image (section 11). Registrations that never complete expire (section 17).
3. **No backwards compatibility.** Old clients against new servers and new clients against old
   servers are out of scope. Every client has one path for uploads and for creating pages, also
   online; the backend ships first (section 22).
4. **Sign-out keeps everything.** Unsynced edits, staged files and pages created offline stay
   bound to the account and server and sync at the account's next sign-in (section 16).
5. **Offline page creation is in this round**, with the folders it implies. Moves, renames and
   deletes of pages and folders stay online-only (section 15). The web app does not start
   offline (no service worker), which is accepted.
6. **Conflicts are handled automatically wherever that is safe.** The user decides only where
   automation cannot, and then sees everything needed for a good decision, with a default that
   loses nothing (section 12).

By this design:

7. **One mechanism for everything created offline: the reservation.** A file, a page or a folder
   is registered with `type: resource | document | section` and a client-made `reservationId`
   (section 5).
8. **Items are addressed by path, not id.** The id of a new item is its `reservationId`; the
   server returns it with the final path (or the id of the item a registration joins).
9. **Collisions are rare by construction.** Clients pick collision-resistant names for files
   (section 4), so the rename of section 8 is a rare fallback, kept as simple and safe as
   possible: scoped by the client's actor ids, recorded once, never re-checked.

## 2. Today

**Resources** are all files in the docs folder that are not pages (`.md`). The tree
(`GET /section/`) lists them with `id`, `name`, `path`, `filesize`, `modtime`, `mimeType`,
`kind`, `thumbnail`, `model` and `modelRevision` ([references.md](references.md) section 9).

**Ids** are assigned once by the item registry and kept through moves
([stable-ids.md](stable-ids.md)). Both clients resolve the relative links of a page against their
copy of the tree and take the id from there (Android `WikiTree.resolve`, web
`services/treeIndex.ts`).

**Pages:** `POST /document/` creates the file with a front matter template
(`wiki.newDocumentContent`). The server creates the Automerge document when the file is first
opened; it alone creates the root key `content` (a Text object, the only key of the root), and
clients must never create it ([sync-protocol.md](sync-protocol.md) section 4). Each document
state has an internal `uuid` and an `epoch` (the lineage); clients do not see the uuid today.

**Actors:** the server binds every actor id to an account on first use and refuses changes of
actors bound to someone else. Its own changes use a fresh actor per change, bound to the server's
pseudo-user ([sync-protocol.md](sync-protocol.md) section 2).

**Upload:** `POST /resource/{sectionId}/{name}/`, multipart field `file`.
`TreeManager.CreateResource` creates the file with `O_EXCL` (an existing name gives `409`),
rebuilds the tree and commits. No content hash, no size limit on this route, no resume, no audit
entry. **Replace** exists only in the MCP tool `upload_resource`. **Delete:**
`DELETE /resource/{id}/` (`200`). **Move/rename:** `POST /move/` with the move engine
([references.md](references.md) section 5). The **late fix** rewrites links that offline clients
bring to old paths of moved items, before a page is written (section 6 there).

**The path `/uploads/` is taken:** `PUT /uploads/{token}/` is the MCP upload URL
(`EndpointPathUpload`, `mcpupload.go`), and the auth middleware skips authentication and CSRF for
the whole prefix. New endpoints must not live below it.

**What breaks offline today:**

| | Android | Web |
|---|---|---|
| Add a file to a page | fails ("Adding images needs the page on the server") | fails ("Upload failed"), nothing kept |
| Create a page or folder | fails | fails |
| See an image never viewed | "missing" placeholder | missing (no image bytes kept across reloads) |
| Replace/delete a file | fails | fails |
| Others see a link to a file still on its way | broken image | broken image |

## 3. Overview

```
 client (offline)                          client (back online)                      server
 ────────────────                          ────────────────────                      ──────
 create page (local Automerge doc)
 pick/paste file: shrink, sha256, store
 insert links (Automerge edits)
 everything shows from the local copies
                                           1. POST /reservations/ (folders, pages ─▶ decide final paths,
                                              with their state, then files)          adopt pages, reserve files
                                              ◀── final path, id (and epoch) each
                                              re-key local copies by reservationId
                                           2. documents sync (link text arrives) ──▶ rewrite the client's links
                                                                                     where paths changed
                                           3. PUT /reservations/{id}/content/    ──▶ verify sha256, write file,
                                              (file bytes, in chunks)                commit, tree-changed
                                              ◀── resource JSON
                                           drop the staged copy (done + sha256 match)
```

## 4. Staging on the client

A **staged item** is something the client created and the server does not have yet:

| Field | Meaning |
|---|---|
| `reservationId` | UUID v4 made by the client. The idempotency key of everything that follows. For a page it is also the uuid of its Automerge state |
| `type` | `resource`, `document` or `section` |
| `path` | the intended path relative to the docs folder |
| `sha256`, `size`, `mimeType` | files only: of the bytes as uploaded (after shrinking) |
| `documents` | files and pages: the pages the client inserted links to this item into, each `{id, actorId, path, destination}` (section 5) |
| `mode` | files only: `create`, or `replace` with a base (section 14) |
| `owner` | `{server, account}`: only that account on that server registers and sends it (section 16) |
| `state` | `staged` → `registered` → (`uploading`) → `done`, or `rejected` (+ reason) |
| `finalPath`, `finalId` | from the server's answer; final until a move changes them (section 9) |

**File names.** When the client stages offline, or the name is generic (a pasted `image.png`,
`screenshot`, `IMG_…`, a camera name), it appends 4 hex digits of the `reservationId`:
`image-3fa2.png`. Otherwise it keeps the name if it is free in the tree, in its own staged items
and in `GET /reservations/`. Page names stay as the user typed them; a page collision is
handled automatically (section 12).

**Links** are inserted at once as normal Automerge edits. The client's tree overlay resolves
links to staged items, so the editor, the rendered view, the pickers, search and printing
([pdf.md](pdf.md)) show them from the local copies, with a "not on the server yet" badge.

**The bytes** of files are content-addressed (`<staging>/<sha256>`), so the same file staged
twice is stored once.

**When a staged item goes.** Only when the server confirms `done` for that `reservationId` (for
files with the same sha256, from a registration answer, a `PUT` answer or `GET /reservations/`),
and the client has re-keyed its caches to `finalId`. Never because the tree shows something at
the requested path: if the answer "renamed to `-2`" was lost, the tree may show another user's
file there, and dropping the staged copy would lose the only copy. A replace that ended in
keep-both keeps its bytes until its notice is resolved or dismissed (section 12). A page's
record stays after `done` as the map from `local:<reservationId>` to the final id (section 7).

**Both orders are fine.** Offline, the registration comes before the link text (section 10).
Online, the link edit of an already connected page may reach the server first; the server
handles that too (section 8).

## 5. The reservations API

New endpoints below `/reservations/`, which the auth middleware does not bypass. They need the
`editor` or `admin` role (app tokens: `write`), except `GET /reservations/`, which any role can
read. A test checks that an unauthenticated `GET /reservations/` answers `401`.

### Register: `POST /reservations/`

Up to 100 items per call. Clients send everything in state `staged` in one call: folders first,
then pages, then files. The server places them in that order whatever the order of the items,
so a file can name a page of the same call by its uuid, and a page or file can lie in a folder of
the same call (section 6). The body is at most 16 MiB: a client sends pages whose states make a
call larger in calls of their own, with the files that name them.
A file whose `documents` name only pages that were rejected in the same call is rejected with
`page-rejected`; it stays staged and registers again with the page.

```json
{
  "device": "Pixel 8",
  "items": [
    {
      "reservationId": "0b6e…", "type": "document", "path": "garten/beete.md",
      "documentState": "<base64 of Automerge save()>"
    },
    {
      "reservationId": "5b0c…", "type": "resource", "path": "garten/bilder/beet-3fa2.jpg",
      "sha256": "9f86d08…", "size": 1834201, "mimeType": "image/jpeg", "mode": "create",
      "documents": [
        { "id": "0b6e…", "actorId": "a1f3…", "path": "garten/beete.md", "destination": "bilder/beet-3fa2.jpg" }
      ]
    }
  ]
}
```

`documents` entries name a page by its `id`: the id from the tree, or the `reservationId` of a
page created offline (also one registered in the same call). An `id` that is neither a canonical
UUID nor a decimal legacy id is `rejected` with `invalid-document` and `field`
`documents[i].id`, and nothing is stored. `actorId` is the client's actor in that page; it must be bound to the registering account, or
it is bound now (an actor bound to someone else rejects the item with `foreign-actor`).

**`reservationId`** is a UUID in canonical lowercase form (`8-4-4-4-12` hex digits with dashes,
as `crypto.randomUUID()` and `java.util.UUID` write it); anything else rejects the item with
`invalid` (below). It becomes
a file name on the server (the state files of a page, section 7, and `<reservationId>.part`), so
it is never used unchecked. Server-made uuids are 32 hex digits without dashes, so the two kinds
cannot be equal by chance. A `reservationId` that the reservations table already has for the
same account is a repeated registration (below); one of another account is `rejected` with
`foreign-reservation`, and the stored reservation stays as it is. Otherwise an item whose
`reservationId` is an item id the server has or had (live, missing or deleted), or the uuid of
a document state (active or deleted), is `rejected` with `id-exists`. The exceptions: a live
folder or file of the same type that a reservation of the same account created with this id
(an earlier try whose answer was lost, also after its reservation was pruned) is joined, `done`
at its current path, and nothing is created; a file only if it has the registered sha256, else
the item is `rejected` with `changed` and not stored; a page the adoption recovery finds as adopted for
the same account is answered the same way (section 7).

**Every item is answered on its own.** Clients send all staged items on every reconnect
(section 10), so one item must never block the others: whatever is wrong with an item is a
`rejected` result with its `reason`, and the other items of the call are registered. That
includes a malformed item: a `reservationId` that is no canonical UUID, an unknown `type` or
`mode`, a missing or wrong `base`, a path that is
empty or over 4096 bytes, a `sha256` that is no 64 lowercase hex digits, a size of 0 or above
1 TiB, a `mimeType` over 255 characters or with control characters, a page link with an invalid
`actorId`, without `id`, or over 8 KiB, links on a folder or a replace.
It is `rejected` with `invalid` and `field`, the field that is wrong, and nothing of it is
stored, also when the `reservationId` is already registered (that reservation stays as it was);
a file that names a malformed page of the same call is `page-rejected`. The names of `field` are
a stable contract: `reservationId`, `type`, `mode`, `base` (a `base` without a replace),
`base.sha256` (a replace without a valid base hash), `path`, `sha256`, `size`, `mimeType`,
`documents`, `documents[i]`, `documents[i].id` and `documents[i].actorId` (`i` is the index of
the link; a wrong `documents[i].id` comes with `invalid-document`). An
invalid `reservationId` is echoed cut to 64 bytes. `400` is only for a malformed request: a body
that is no JSON (or has a value of the wrong JSON type), more than 100 items, or a
`reservationId` twice in the call (a client bug: the results could not be told apart by id),
and then nothing is registered.
`403` is only for the account (a reader, a token with `read`), never for an item.

Answer `200`, one result per item in the same order:

```json
{
  "results": [
    { "reservationId": "0b6e…", "state": "done", "path": "garten/beete.md", "id": "0b6e…", "epoch": "k2…", "heads": ["…"], "renamed": false },
    { "reservationId": "5b0c…", "state": "registered", "path": "garten/bilder/beet-3fa2.jpg", "id": "5b0c…", "renamed": false, "received": 0 }
  ]
}
```

| `state` | Meaning |
|---|---|
| `registered` | files: the path is reserved, `received` bytes are already there (resume) |
| `done` | pages and folders: created (pages with `epoch` and `heads`, section 7). Files: already there with this sha256; `resource` holds the resource JSON |
| `rejected` | `reason` and `message` say why (section 13); the registration stays, so others see "failed" |

`id` is the `reservationId`, except where the registration joins an item that is there: a
folder whose path is an existing folder, a file whose path holds the same file (`done` at once),
a replace whose base matches or whose new version is there already. Then `id` is that item's id
([stable-ids.md](stable-ids.md) section 7). The id never changes; `path` is final until a move
changes it (section 9). `GET /resource/{id}/…` answers `404` until a file is done. `renamed` is
true when the server changed the name (section 6).

Registering again with the same `reservationId` returns the current state and never reserves a
second path. For a page that is the current path and id (`ByUUID(reservationId).Path`, the page
may have moved since), the epoch, and the heads adopted at the first registration (section 7). A changed `sha256` or `size` is allowed while nothing has been received (the user
re-shrank a photo); after bytes arrived, or once the file is done, the item is `rejected` with
`changed` (with `received`), and the stored reservation keeps its bytes or its file: the client
cancels it first or uses a new `reservationId`. `foreign-reservation` and `changed` are not
stored, so they are not listed and do not count towards the limits. A `reservationId` belongs
to the account that registered it.
After an epoch rebase of a page (which gives the client a new actor id there), the client marks
the items linked from that page `staged` again and registers them with the new `actorId`.
A repeated registration is checked again like a new one (size limit, quota, the pages in
`documents`, their actors): if it fails now, it is `rejected` with that reason, the reservation
is released and received bytes are dropped. An item that is `done` stays `done`: only its
`documents` are checked, and if they fail, or the item is no longer at its path, it gets no new
rename records (section 8). A rejected, expired or cancelled registration that
is registered again is decided anew (section 6), possibly at another path.

### Send file bytes: `PUT /reservations/{reservationId}/content/`

The whole file, or chunks with `Content-Range: bytes <first>-<last>/<size>`. The body is read
through `http.MaxBytesReader` (8 MiB per request). The total in `Content-Range` must equal the
registered size, bytes beyond it are refused, and a chunk must start at the current offset, else
`409` with `details.received`. One lock per `reservationId` serialises concurrent `PUT`s.
`HEAD /reservations/{reservationId}/` answers `Reservation-Received: <bytes>`.

Every `409` of a `PUT` has `details.reason` and `details.received`:

| `reason` | Meaning | Client |
|---|---|---|
| `offset` | the chunk does not start at `details.received` | resume there |
| `size` | another total in `Content-Range`, or more bytes than registered | register again |
| `state` | the registration was rejected, expired or cancelled | register again (same `reservationId`) |
| `changed` | the registration changed during the upload | register again |
| `parent-is-file`, `blocked`, `invalid-name` | at completion (section 6): the registration is rejected now | final, the user acts |

`404` means the server does not know the reservation (never registered, or removed 90 days after
it ended); the client registers again with the same `reservationId`, as after `state`. `403`
with `details.reason: "foreign-reservation"` means the `reservationId` belongs to another
account: the client stages the file again with a new `reservationId`, as after the same reason at
registration. `HEAD` answers it with `403` and the header `Reservation-Reason:
foreign-reservation` (a `HEAD` answer has no body), and `DELETE` without the file's `sha256`
(section 16) with `403` and the same `details.reason`. An admin may `HEAD` and `DELETE` another
account's reservation (`200` with `Reservation-Received`), but only the uploader may `PUT` its
bytes.

Each chunk is answered with `204` and `Reservation-Received`. The last chunk is answered once the
server has checked size and sha256 and written, committed and indexed the file: `201` with the
resource JSON. A wrong sha256 gives `422` with `reason: "hash-mismatch"` and drops the received
bytes; clients retry from 0 at most 3 times, then mark the item rejected. A `PUT` after `done`
answers `200` with the resource JSON, or with the reservation's result (`state: done`, `path`,
`id`) when the file has left the tree since. Every answer for a known reservation of the account
has `Reservation-Received`.

### List: `GET /reservations/`

All file registrations that are not finished (`registered`, `receiving`, `rejected`) and those
that finished in the last 24 hours (`done`, `expired`, `cancelled`), with `reservationId`,
`type`, `path`, `id`, `state`, `size`, `received`, `mimeType`, `uploader {accountId,
displayName, color}`, `device`, `createdAt`, `updatedAt`, `expiresAt`, `reason`. `device` is
plain text, at most 64 characters; clients show it escaped. Pages and folders are created at
registration, so they never show here as pending.

The events websocket sends `{"type": "reservations-changed"}` (debounced, at most one per
second) when this list changes, also when a move changed a reservation's path and id
(section 9), and `tree-changed` when an item is done.

### Cancel: `DELETE /reservations/{reservationId}/`

The uploader (or an admin) gives up a file: the reservation and the received bytes are dropped,
`204`, also when it is already gone. Links stay in the text.

Another editor may cancel a `registered` or `receiving` file with `?sha256=<hex>`, the hash of
the file. Only a device that has the bytes knows it: `GET /reservations/` and the registration
answers never show it. This is for a device that discards the staged files of another account
(section 16). The server compares the hashes in constant time; a wrong or missing hash answers
`403`, a malformed one `400`. Readers get `403`, and rejected registrations stay with their
uploader.

### Limits

- `server.maxUploadBytes` (default 64 MiB) for each file: registrations above it are rejected
  `too-large`. `GET /server-info/` reports it as `maxUploadBytes`, so a client can refuse a
  larger file before it copies it into staging.
- Per account: `server.reservations.maxPendingBytes` (1 GiB of the declared sizes of pending
  files, each counted at most as `maxUploadBytes`) and `server.reservations.maxPending` (500
  file registrations, pending and rejected). Rejected files count by number until they are
  cancelled or expire, so names cannot be squatted with tiny or failing registrations, but they
  hold no bytes: a rejected 2 GiB video does not block the account's next photo.
- A page's `documentState` is at most 4 MiB.
- Pages and folders are created at registration and hold nothing, so they never count towards
  the file limits. Each one is a row, though: `server.reservations.maxPages` (1000) limits the
  rows of pages and folders an account has in the table, created, rejected and expired ones,
  until they leave it: created ones 30 days after their registration, rejected ones 30 days
  after they expire (`pendingDays`). So an account can create about 1000 pages and folders
  offline in 30 days; one above the limit is answered `quota` and stores nothing, and a repeated
  registration of a stored one is no new row. 30 days is as long as their rename records are
  active (section 8); a later retry of a page still finds it by its state (section 7), and one
  of a folder merges with the folder that is there. The one case this loses: a folder the
  server renamed (`neu` became `neu-2`, another `neu` was there) whose answer the client never
  got. Retried after more than 30 days, it merges into the other `neu`, and the client's later
  items under `neu/` go there; its files that waited for the first answer have expired by then
  (`pendingDays`).

### Existing routes

- `POST /resource/{sectionId}/{name}/` and `POST /document/` stay only for the deployment window
  (section 22). The upload route respects reservations (`409`) and gets the size limit: the body
  goes through `http.MaxBytesReader` (the limit plus headroom for the multipart framing) before
  `FormFile`, and too large a file answers `413` with `details.maxBytes`, as `mcpupload.go` does.
- `DELETE /resource/{id}/` gets an optional condition (section 14).

## 6. Where an item goes

The server decides the final path when an item is registered, under the tree lock (`LockFS`), so
no REST or MCP creation can take the path between the check and the reservation:

1. **Map the requested path through the path history.** If the folder (or a parent) the client
   aimed at was moved meanwhile, the item goes where that folder is now, as a move would have
   taken it along. Targets stay put; links get rewritten (section 8). This also covers a page
   that moved alone: its offline link `bilder/beet.jpg` still means the old `garten/bilder/`,
   not a new folder next to the page's new path.
2. **Missing folders are created** (`mkdir -p`) when the folder never existed or was deleted.
   Each segment is checked with `ValidateName` and the blocked paths, and no parent may be a
   symlink. If every page in a file's `documents` was deleted meanwhile, the file is rejected
   with `page-deleted` (the staged copy stays, section 12), so no orphaned folder appears.
3. **Folder already there:** a folder registration whose path is an existing folder is `done`
   with that folder: the folders merge, nothing is renamed. Anna and Bob each create
   `garten/neu/` offline; Bob's pages and files land in the same `garten/neu/`, next to Anna's,
   and only their own names can collide (the next step). Only a file at the folder's path renames
   the folder (`garten/neu-2/`).
4. **Name taken** by another item or another reservation: the server picks `<stem>-2.<ext>`,
   `<stem>-3.<ext>`, … and sets `renamed`. For a file, the same sha256 at the path is no
   conflict: the item is `done`. The server hashes the existing file on demand. Two
   registrations with the same sha256 do not join: the second one gets `-2`.
5. **Invalid path:** outside the docs folder, a hidden or blocked name (`mkdocs.yml` and the
   other names the move validation refuses, [references.md](references.md) section 5
   "Validation"), a `.md` name for a file, or a non-`.md` name for a page: `rejected`.

**At completion** (the last chunk of a file), the server checks again under the tree lock. A
file that appeared meanwhile outside the server's control (an edit on disk, `git pull`) cannot be
blocked. If the path is taken now, the upload gets the next free name, counted on from the
registered one (`beet-2.jpg` becomes `beet-3.jpg`, not `beet-2-2.jpg`); the server rewrites links
as in section 8 and sends `reservations-changed`. If a parent has become a file, the upload is
rejected with `parent-is-file`. An existing file is only hashed when its size is the registered
size (this runs under the tree lock). The file is in the tree before its path is released, so a
late fix in between does not take a link to the path for an item that moved away from there.

**Folders** (`type: section`) are created at registration (`done` at once). Git does not track
empty folders, as for online folder creation today. Pages and files name their folder by path,
not by its `reservationId`. So the folder's record keeps the requested and the final path, and
when a folder was renamed (step 4, or step 1 for a moved parent), every later item of the same
account under the requested folder path maps through it: in the same call and in later calls,
before step 1. Two offline `index.md` pages for merged folders: the second one becomes
`index-2.md`, an ordinary page, and the page notice of section 12 says that the folder already
had an index page.

## 7. Pages created offline

Creating a page goes local-first on both clients, online too ("New page…" no longer calls
`POST /document/`); online, the registration follows within a second.

**On the client:**

- The client creates a new Automerge document with its own actor id. It creates the root key
  `content` (a Text object, the only root key) and fills it with the page template. This is the
  one case where a client creates `content`: the server adopts the whole history as a new
  lineage, so there is no second `content` to conflict with.
- **The page template** (front matter with the title) is specified in [page-meta.md](page-meta.md)
  and implemented three times: TypeScript in the web repo (`markdown/frontMatter.ts`), Kotlin on
  Android (the renderer bundle runs only inside the preview WebView, which "New page…" in the
  file browser does not have), and Go (`wiki.newDocumentContent`) for the server's MCP tools. A
  shared fixture, a JSON file of inputs and expected outputs, is read by all three test suites.
- It stores the document under the local id `local:<reservationId>`, with a placeholder epoch
  `local:<reservationId>` (the stores persist only copies with an epoch) that is never sent in
  `hello`, and `serverHeads = []`. No document websocket opens for a `local:` id, and the text
  upload (`UploadUnsyncedChanges` on Android) and the move lookups (`LocalCopyRedirects`,
  `followMoves`) skip `local:` ids; the registration covers them.
- The overlay shows the page in its folder (cloud-off icon, "Not on the server yet"), and
  editing, preview, search, links to it and from it, and printing work as for any page. A
  folder created offline shows the same way (`local:<reservationId>`, `type: section`).
- Until it is registered, the only extra action on such a page or folder is **Discard** (with a
  confirmation when it has text). Rename, move and delete stay online-only (section 15).

**Registration** sends the page with `documentState` (the Automerge `save()`). The server:

1. decides the final path (section 6; a taken name gets `-2`, section 12) and checks the
   `reservationId` (section 5);
2. checks the state. The 4 MiB limit of section 5 is on the saved bytes, whose columns are
   run-length encoded and deflated: a few kilobytes can hold millions of operations (insert
   20 million characters, then delete them), and loading costs about 2 µs and 1 KiB of memory
   per operation. So **before loading** the server scans the chunks of the format
   (`collab/docscan.go`): it reads the chunk headers, inflates deflated columns and compressed
   changes up to 16 MiB in total, and sums the run lengths of every column. A state with more
   than **1 000 000 operations**, 100 000 changes or 64 actors is rejected without loading it.
   At most two states are loaded at the same time. After loading: the text is at most
   **512 KiB** (a million operations leave room for its history), every change's dependencies
   are present (no missing changes), the root has exactly the key `content` with exactly one
   value, a Text object (no conflicting puts), the text has no `\r`, and the changes have at
   most 64 distinct actors. Every change's actor is bound to the registering account or unbound
   (unbound actors are bound now; one bound to someone else rejects the page with
   `foreign-actor`). Anything else is `invalid-document`;
3. adopts the bytes **as they are**, as a new document state with `uuid = reservationId`, the
   item id `reservationId` (the sidecar's `itemId`) and a new `epoch`, so the server's heads equal the heads of the bytes sent. Order, all under `s.mu`
   (then `fsLock`, section 21): save the state first (`DiskBaseHeads` = those heads, and the
   account and the adopted heads in `adoptedBy` and `adoptedHeads`), then write the file with
   exactly the text at those heads. `s.mu` is released after the pages of a call, before its
   files are placed and hashed. A concurrent open of the path then finds the
   indexed state: it neither starts another lineage (`openSession` makes a fresh uuid and epoch
   when no state is indexed) nor sees a `:disk` change, and `RestoreDeleted` does not bring back
   a deleted state of an older page at that path, since the path has an active state;
4. rebuilds the tree, commits ("Create garten/beete.md", the uploader as author), sends
   `tree-changed`;
5. runs the late fix once on the new page (`lateFixEdits`, as a server change after the adopted
   heads): its links to old paths of items moved meanwhile are repaired now, not only at its
   first edit, which is when `flushLocked` would run it;
6. answers `done` with the final `path`, `id` (the `reservationId`), `epoch` and the **adopted**
   `heads` (the late fix change arrives through normal sync).

A repeated registration with the same `reservationId` answers as in section 5 (current path and
id, the heads adopted first). It is answered from the state too: an active state with that uuid
adopted for the same account (`adoptedBy`) answers `done` with its path, the epoch of the
adoption (`adoptedEpoch`: a compaction may have started a new epoch since, see
[sync-protocol.md](sync-protocol.md#history-size-and-compaction)) and adopted heads, also when the registration row was never stored (a disk error or a crash after the
state was saved). A file missing after such a crash is written again from the state, but only
while the state is still the adopted one (its heads and the disk base are the adopted heads)
and its folder is there: otherwise the file was deleted outside the server (`git pull`) while
the page was not loaded, and the answer is `page-deleted`. If the server lost the state (a state
directory restored in part, a corrupt state) but still has the registration, the page is found
by its item id: the answer is `done` with its current path and the epoch and heads of the
adoption. The client has these heads and the server does not know the epoch, so the client
connects and rebases what it wrote since, as after a compaction without an archive. A uuid
that exists otherwise is `rejected` with `id-exists` (section 5). If the page was created and
**deleted** since, a repeated registration answers `rejected` with `page-deleted` and no path
or id: the path may hold another page by now, and re-keying onto its id would rebase the
client's text into it. The client keeps its copy and offers to create it again (a new
`reservationId`). A `reservationId` registered for another type of item is `rejected` with
`changed`. If the server cannot save the state or write the file, it answers `rejected` with
`internal`, removes what it saved, and the client registers again. If only the registration row
cannot be stored, the answer is still `done`.

**Implementation.** Steps 5 and the outgoing link rewrite below are one server change after the
adopted heads (`collab.FinishAdoption`): every link is read from the requested path; a link to
an item that is there points to it from the final path, a link to an old path of a moved item
points to where the item is now (the late fix, from the requested path), and links to reserved
paths and to the requested paths of the page's rename records stay. Broken links stay as
written. The checks of step 2 need two functions of the C library that automerge-go did not
expose; `third_party/automerge-go` has wrappers for them (its README).

**After the answer** (a rule for both clients, because a wrong epoch would make the client rebase
the text and lose the adopted history):

1. write `epoch` and `serverHeads` = `heads` **from the answer**, always, into the stored copy.
   After a lost answer and a registration with newer bytes, the server still answers with the
   heads of the bytes it adopted first, and the edits in between must stay unsynced. The client
   checks that its document contains those heads (`getHeads`/`hasHeads`). If not (it should not
   happen), it logs the error, connects without a valid epoch and receives `initial-content`.
   Because its `serverHeads` are not usable, the rebase takes the server's text as the base
   (`base = loaded.content`), so the result is exactly the client's local text. The normal
   rebase would be wrong: with `serverHeads = []` it loses or duplicates the edits, depending on
   the client (web takes the local text as the base and finds nothing unsynced; Android reads
   `""` at the empty heads and inserts the whole text again). Changes others made to the
   new page in that moment would be overwritten, which is accepted for a case that should not
   happen. Both clients add this branch to their rebase with a flag "serverHeads unusable",
   never through the empty-heads shortcut;
2. keep the id: it is the `reservationId` the copy is stored under (stable-ids.md section 7).
   Until stable ids, the copy was re-keyed from `local:<reservationId>` to the final id here; a
   page that is open goes through its live session for the epoch and heads, never behind it in
   the store. Details per client in sections 19 and 20 and stable-ids.md sections 11 and 12;
3. only then connect the document websocket. Edits made after the adopted state are ordinary
   unsynced changes on top of it and sync normally. A client never connects a page whose copy
   still has the placeholder epoch.

**The answer is stored first.** The client writes the answer into the staging record before it
does the steps above. Whoever next opens or claims the `local:` copy (another tab, the app after
a crash) first applies a stored answer that was not applied yet. The record keeps `local:<id>` →
final id for 30 days after `done`, so old routes (bookmarks, the back button, the back stack,
other tabs) that still name `local:<reservationId>` redirect to the final id.

**Discard after sending.** Once a registration was sent, a lost answer may mean that the server
has the page. Before discarding, the client registers again (or, offline, refuses to discard
until it can): if the answer is `done`, it tells the user that the page exists on the server
("The page is already on the server as garten/beete.md") and re-keys instead of deleting.
Deleting it there is a normal online delete.

**Links.** If the page landed elsewhere than requested:

- links **to** it from the client's other pages are rewritten by the server like links to a
  renamed file (section 8, the pages listing it in `documents`). The client never rewrites them;
- links **from** it: a rename within the same folder changes no relative link. When it landed in
  a moved folder (section 6 step 1), its own relative links are rewritten by the server with the
  move engine's edits for a moved document (`references.ReferenceEdits` with the requested and
  the final path).

**Order with files.** Files linked from a new page name it by its uuid in `documents`; the page
is registered first in the same call.

`initial-content` gets a new field `uuid` (the state uuid). Clients store it with the copy and
use it in `documents`; web also uses it to tell "same id, different document" (a path reused
after a delete) apart.

## 8. Link rewrites

When an item's final path differs from what the client wrote, the server rewrites the
**client's** links, as Markus decided. Unlike a move, the requested path may hold another,
legitimate item, with links to it that are correct. So the rewrite is scoped tightly:

- only in the pages listed in `documents` (by state uuid, so moves of the page do not matter);
- only links whose destination resolves to the requested path (or where a move took it,
  section 9);
- only links with at least one destination character inserted by the listed `actorId` of that
  page (the actor of the session that inserted the link; on web every tab has its own), and all
  others by that actor or by actors of the server's pseudo-user (a server rewrite in between,
  such as a folder move or an earlier run, leaves server characters in the destination). The
  text a page had when the server first loaded it, and text replaced over the API, are written
  by server actors too: a link without a character of the actor, like one that was in the file
  before, is never the actor's. A link to the same path typed on the same account's laptop has
  another actor id and stays, and so does everything under `server.auth.disabled`.

**Links typed later stay.** The requested path may be somebody else's page, and an author who has
seen the new name of the own page means that one with a link to it. So the first server change of the
worker for a record in a page is its **marker**: the correction of the actor's links, or an empty
change (`renames seen`) when there is nothing to correct. After it, a link to a path of the record is
rewritten only if

- at least one character the actor inserted in the destination comes from a change that is
  **concurrent** with the marker and that no run has looked at yet: it was typed without knowing the
  marker, and arrived late; and
- none comes from a change that **builds on** the marker.

In doubt the link stays: one with the old name can be seen, one that was changed silently can't.

| Link to the old name | Result |
|---|---|
| typed before the marker reached the client, however late it arrives | rewritten |
| typed or pasted after that, or the copy of an old link | stays |
| a rewritten link the user changes back, also by deleting only the `-2` | stays: all characters left are from before |
| typed by another actor of the same client | the same: the actor's record takes over the marker of the others |
| the actor of a page after an epoch rebase | has its own marker, so the text it carried over is rewritten |
| a second item with the same requested path | has its own record: links typed before its marker go to it |
| the marker is not in the document any more (an older state was restored) | stays, until a client brings the marker back |

A path that a folder move adds belongs to the marker of the path it comes from. A path that is new to
a record (a rename at completion, a new try elsewhere) has no marker yet and gets one in the next run,
which looks at every link to it.

**What a client sends.** A client may have several actors in one page, for example a new one for the
first edit after it loaded a stored copy. In `documents` it names the page once per actor, for every
actor whose unsent changes contain a link to the item, and it registers before the page syncs. An
actor that starts after the copy has the marker needs no entry: its links are never rewritten.

**Several actors.** A record for another actor of the same reservation and page takes over the marker
of the records that are there, if the document still has it, and looks at all the actor typed without
knowing it. The exception is an actor that carried unsent text into a new epoch: that text builds on
the markers of the epoch, whether its author knew them or not, so the record gets a marker of its
own. The server knows such an actor by its connection, whose `hello` named another epoch. It keeps
that in memory: after a restart in between, or if the client had to connect again before it sent the
text, the links stay as they are.

**After an epoch rebase** all edits a client did not send yet become one change of a new actor, so the
server can't tell older links from later ones. The clients decide instead (web, Android): they
register an item that is done again for the page only if the page's newest unsent own edit is not
later than the time the item was done on this device. Without a known time (or with one in the future,
after the clock was set back) they don't, and the links stay as they are.

**Known limits:**

- The first run looks at every link of the actor in the page, also one the same actor wrote earlier,
  online, to the legitimate item at the requested path. That needs the same session (web: the same
  tab; Android: the same page on the same device) to have linked the other item at exactly that path
  before adding its own there. Narrowing it would need the heads of the page at the moment the client
  staged the item, which clients do not send.
- Between the answer to the registration and the arrival of the marker (about a second, longer when
  the client goes offline right after the answer) a link to the old name is still rewritten.
- If the answer is lost and the page is synced anyway (the gate opens after 10 seconds, section 10),
  the marker may arrive first: a link typed then keeps the old name.

An earlier final path (`photo-2.png` before its folder moved) is free for others again. When
another item is there now, a link to it is rewritten only if a server actor wrote in its
destination, as the worker does: a link the actor typed itself may mean the other item, and a
link left alone is better than a correct link made wrong. What remains: after an epoch rebase the
client may insert a link that the worker had rewritten as its own text, and a client that knows
the final path types it itself. If another item takes that path before the server looks at the
link again, the link leads to that item.

**What it writes:** the destination that points from the page's current path to the final path,
built like the late fix (`references.RewriteDestination` + `EscapeReplacement`), keeping the
link's style (angle brackets, titles, attributes like `{ width="300" }`). `ReferenceEdits` is not
used for this: it skips links that are broken, which these are until the item exists.

**When and how:**

- A **rename record** is stored per (page uuid, `reservationId`, `actorId`), in the
  reservations database: the requested path (and where folder moves took it), earlier final
  paths, the final path, and the page's path as the client knew it (its relative links are
  written from there). Records are created at registration and at completion when a path
  changes; a repeated registration with a new actor (after an epoch rebase) adds that actor's
  record. A rename at completion, or a new try of the same `reservationId` at another path,
  moves the old final path to the earlier ones in every record of the reservation, so links the
  worker wrote before are rewritten again. A reservation has at most 200 records; the pages and
  actors beyond that are left out, with a line in the log.
- **Which path a link is read from:** the page's current path, and the path the client knew
  the page by (when they differ) only for a link that does not mean an existing or reserved
  item from the current path. After the page moves (after the registration), the old path only
  holds for links that were in the page before the move: the move stores the heads of the page
  in its records (those of the open session, else those of the stored state), and a link the
  actor types later is read from the new path only.
- A background worker in `collab` applies the records of a page: at registration (it loads the
  page if nobody has it open), after the page receives changes from that actor, at completion,
  after a move changed a record or the page, and for every page with active records at startup
  (a link that arrived before a restart is not lost). A page runs about a second after it was
  scheduled, so a burst of sync messages leads to one run. The worker locks an open session
  without the lock of the sync server. It computes the authorship of the current text (inline
  for up to 100 new changes; otherwise a goroutine waits for the authorship snapshot job and
  schedules the page again, so other pages do not wait), finds the matching links, applies them
  as one server change ("update links to uploads the server renamed"), and stores the rewritten
  ranges and the heads in the record.
- **The marker** is no edit to anybody: the file, the time of the last change, the authorship, the
  feed, git and push stay as they are, no actor is announced, and `wait_for_change` waits on. Only
  the revision of the page is another.
- **How the characters are read:** Automerge knows the operation that inserted a character, by actor
  and counter, and the counters of an actor ascend. So a marker needs two numbers per record: the
  first operation of the actor's first change that builds on the marker, and the first one no run
  has looked at. Once the second has reached the first, the record is finished: later changes of the
  actor cause no run any more.
- **The ancestry** is read from the changes since the marker and kept in memory until the records of
  the page are finished, so a run only reads what is new. Up to 2000 operations are read under the
  lock of the page (for a page nobody has open also under that of the sync server, which loads it), a
  few hundredths of a second. For more, a job (in one of the two slots of the authorship jobs) reads a
  copy without any lock and schedules the page again. Only making the copy takes the locks, as every
  save of the page does.
- **Crashes:** the record first gets the hash of the coming change (`pending`), then the state of the
  page is saved with the change, then the open document and the clients get it, then the record is
  completed. If the state cannot be saved, nobody gets the change. The
  next run asks the document whether it has the pending change. So a change is never made a second
  time after somebody took it back.
- **Records of older servers** have no marker. Their first run looks at the links inserted after the
  heads they stored, as the older server did, and makes the marker. If the document does not have
  these heads, it changes nothing.
- If authorship is not available or the page cannot be read or changed, the worker tries the
  page again after 5 seconds, doubling the wait after each failure in a row up to 30 minutes;
  it never rewrites unscoped. The same holds after more than three jobs in a row whose result did not
  help, like an authorship snapshot that cannot be written.
- A rename record stays active while its file is pending and until 30 days after it is done.
  The records of a cancelled, rejected or expired registration are inactive but stay with it,
  so a new try of the same `reservationId` continues them; the cleanup removes them with the
  registration, or 30 days after the file is done.

The worker does not run inside `flushLocked`: the late fix there stays as it is (section 9).

**The uploader's client** re-keys its staged item to `finalPath`/`finalId` when the answer
arrives, and resolves both the requested and the final path to it until the rewritten link
reaches it. When a file is done, it seeds its image cache with the staged bytes under `finalId`
and the version from the resource JSON (web `services/resourceUrls.ts`, Android
`PreviewFileCache` and the resource store) and drops the staged record, so the preview switches
without a second download and without a flicker.

## 9. Reservations, moves and the late fix

**Enforcement.** Reservations live in `wiki`'s path checks: `newChildPath` (used by
`CreateResource`, `CreateSection`, `CreateDocument`) asks a `ReservedPaths` hook, so every
creation through the tree manager refuses a reserved path with `ErrAlreadyExists`, and files and
pages also a path above one (where a reserved file needs its folder). A folder there may be
created: someone may have deleted the empty folder a pending file needs. The hook is called with
`fsLock` held, and the reservations package answers from memory without taking `fsLock` (Go
mutexes are not reentrant). Move validation follows the same rule (`MoveReasonExists`): no
moved item may land on a reserved path, and no file or page, also none inside a moved folder,
may take the folder a pending file needs; a folder may be moved there.

**The answer** to such a create, rename or move is `409` with `details.reason: exists`,
`details.path` (the taken path) and `details.reserved: true`. `reserved` is absent when an item
is there, so a client tells "a file is on its way here" from "something is here" without asking
`GET /reservations/`. The tree manager returns a `wiki.ExistsError` (it wraps
`ErrAlreadyExists`) with `Path` and `Reserved`, which `ReturnError` turns into these details;
creations answer them now for taken paths too, which had no details before.

**Links to pending files move** like links to files that are there: the move engine's tree lookup
(`references.TreeLookup.Pending`) treats reserved paths as existing targets. A page that moves
alone keeps pointing at the pending file (`bilder/x.jpg` becomes `../garten/bilder/x.jpg`), and
links into a moved folder follow it. Without that the link would point at a path that was never
an old path, which neither the path history nor the late fix could repair. Writes outside the server (disk, `git pull`) cannot be blocked; section 6
"At completion" handles them.

**Moves** of a folder that holds reservations:

- move the reservations with it: a new path, the same id;
- add path history rows for them (stable-ids.md), so the late fix of links finds them after the
  file is done. While the file is pending, clients learn the new path from
  `reservations-changed`;
- map the requested and final paths of the rename records of section 8 the same way (the
  mapped requested path is added, the old one kept: the client's links may point to either);
- send `reservations-changed`. Clients re-key by `reservationId`, never by id.

**The late fix** (`collab/latefix.go`) rewrites links to paths that are not in the tree but are
old paths of moved items. A reserved path is not in the tree yet, so without care, Anna's offline
link to a new `beet.jpg` at a path that Bob's moved file freed would be rewritten to Bob's file.
So the late fix and `GET /references/broken/` treat reserved paths, and the requested paths of
active rename records for that page, as existing. Broken-link reports mark links to reserved
paths with `pending: true` and the state. The rename worker runs before the late fix of the same
page.

## 10. Order on reconnect

1. **Register** the items in state `staged` (never registered, or changed since) with one
   `POST /reservations/`. This is a **gate**: one function behind a mutex per server and
   account, which whoever comes first runs (a document session, the text upload, the file
   upload); the others wait for the same result. It is awaited **before every connect** of a
   document websocket, reconnects included, as long as there are `staged` items. With none, which
   is the normal case, it opens at once without a request. It opens after the answer, after
   10 seconds or after an error. After a failure or timeout it stays open on later reconnects
   until the next successful registration, a network or session change, or new staging, so text
   sync never depends on files. Edits still go into the local copies at once; only the network
   connect waits.
2. **Sync documents** as today, pages created offline under their final id (section 7). Link text
   arrives at the server, which applies rename records (section 8).
3. **Send file bytes** in the background, oldest first, images before other files, one at a
   time, resuming at `received`.

## 11. What other clients show

A client resolves a link in this order:

1. The tree has the path → the item, as today.
2. Its own staging has the path → the local copy.
3. `GET /reservations/` has the path:
   - `registered`/`receiving`: a placeholder box with the alt text and "Waiting for upload from
     Anna (Pixel 8)", with progress when `received > 0`; printing shows the same text;
   - `rejected`: "Upload from Anna failed: file too large".
4. Otherwise → missing, as today.

Clients refetch `GET /reservations/` on connect, on `reservations-changed` and on
`tree-changed`, and check the links of open pages again after each refetch. File panels list
pending files under "Uploading", not under "Broken links". Pages created offline by others do not
exist for other clients until they are registered, and are complete from then on.

## 12. Conflict handling

Markus's principle: automatic wherever that is safe; the user decides only where automation
cannot, with all the information and a default that loses nothing. In this design **no case
blocks the user**. Where automation cannot know the user's intent, it applies the safe choice
(keep both, delete nothing) and leaves a **notice** that can refine it.

| Case | Handling |
|---|---|
| A file name taken by a different file | automatic: `-2`, the uploader's links rewritten (section 8). Rare: offline names carry 4 hex digits |
| The same file (same sha256) already at the path | automatic: `done`, nothing uploaded twice |
| A page name taken (another page created there meanwhile) | automatic: `-2`, the uploader's links to it rewritten. Both pages are kept. The creator gets a page notice (below) with **Keep both** (done, the default) and **Compare** (both pages side by side, to merge by hand) |
| The same folder created offline by two people | automatic: the folders merge (section 6 step 3); only page and file names inside can collide (rows above) |
| Two offline `index.md` in merged folders | automatic: the second becomes `index-2.md`, an ordinary page; the page notice says the folder already has an index page |
| A folder's path taken by a file | automatic: the folder becomes `-2`, and the pages and files in it follow (section 6) |
| The target folder moved meanwhile | automatic: the item goes into the moved folder, links rewritten (section 6) |
| The target folder deleted meanwhile | automatic: recreated (section 6) |
| The linking page moved meanwhile | automatic: the target stays, links rewritten |
| A file appearing at a reserved path outside the server | automatic at completion: next free name, links rewritten |
| Every page linking a staged file was deleted | automatic: kept locally, not uploaded (`page-deleted`); notice "No page uses this file any more" with Save file elsewhere / Discard |
| Replace, but someone changed the file meanwhile | automatic keep-both: the new version is stored as `<stem>-2` (links stay on the other version); notice with the comparison below, choices **Use mine in the pages**, **Keep both** (already done, the default), **Discard mine** |
| Replace, but the file moved meanwhile | automatic: the replacement follows the move, if the moved file still has the base hash; otherwise as the row above |
| Replace, but the file was deleted meanwhile | automatic: recreated at its old path with the new version; notice "Anna had deleted this file. Your version is back" with **Delete it again** |
| Delete, but someone changed the file meanwhile | automatic: not deleted; notice with the comparison and **Delete anyway** |
| Delete, but more pages link to it now than when confirmed | automatic: not deleted; notice listing the new pages and **Delete anyway** |
| Text edits | Automerge merges; no conflict |

**Use mine in the pages** after a keep-both replace: the client keeps the staged bytes until the
notice is resolved or dismissed. The choice registers a new replace of the original path with
`base` = the hash of the version now there (Bob's) and sends the bytes again; when that is done,
the client deletes its `-2` copy with `If-Match` (section 14, with the backlink check). If the
file changed again meanwhile, the replace keeps both once more and a new notice appears.
**Discard mine** is the conditional delete of the `-2` copy alone. No page text is rewritten:
the pages keep linking the original path.

**The page notice** for a page that landed as `-2` shows the same details as the comparison:
the other page (title and the start of its text), who created it, on which device and when,
and the pages that link to each.

**The comparison notice** shows the two versions side by side: preview or thumbnail, size, who
made it and on which device (for the user's own version: "you, Pixel 8"), when, and the pages
that link to each. Under each choice it says what happens to the links ("The 3 pages linking
`beet.jpg` will show your version"; "Your pages keep showing Bob's version, yours stays as
`beet-2.jpg`"). The default is the choice already applied (keep both, or nothing deleted), so
ignoring the notice loses nothing. Notices live in the uploads screen (Android) or the transfers
panel (web) until dismissed, and a badge points to them.

## 13. Rejections

| `reason` | When | Retry? |
|---|---|---|
| `forbidden` | the account is a reader now, or the token only has `read`: the whole request answers `403`, it is no per-item result | no |
| `invalid` | a malformed item (section 5); `field` names the field; nothing stored | no: a client bug, report it |
| `too-large` | above `server.maxUploadBytes` | with a smaller file |
| `quota` | above `maxPendingBytes` or `maxPending`; for pages and folders above `maxPages`, nothing stored | later |
| `invalid-name`, `blocked` | section 6 step 5 | with another name |
| `page-deleted` | every linking page was deleted (section 12); for a page: it was created and deleted since (section 7) | no; a page with a new `reservationId` |
| `parent-is-file` | at completion (section 6) | with another path |
| `invalid-document` | a page state that fails the checks of section 7 step 2, or over 4 MiB; or a `documents[i].id` that is no item id (section 5) | no |
| `page-rejected` | every page a file names was rejected in the same call (section 5) | automatically, with the page |
| `foreign-actor` | an actor bound to another account | no |
| `hash-mismatch` | from `PUT` | automatically, at most 3 times |
| `foreign-reservation` | the `reservationId` belongs to another account (not stored) | with a new `reservationId` |
| `changed` | other bytes for a reservation that has received bytes or is done (not stored) | after cancelling it, or with a new `reservationId` |
| `id-exists` | the `reservationId` is the id of an item the server has or had, or the uuid of a document state, and not the reservation's own (section 5, stable-ids.md section 7) | with a new `reservationId` |
| `internal` | the server could not save the page's state or file (nothing stays, not stored) | automatically |

**The server never removes link text.** The uploader's client marks the item and shows the reason
on the image and in its uploads list, with actions: **Try again**, **Use a smaller version**
(re-shrink, new sha256, register again with the same `reservationId`), **Choose another name**
(the client edits its own link: a user edit, the server did not touch it), **Remove from page**
(in the editor only), **Save file elsewhere**. A rejected page stays local, with **Save as file**
and **Try again**. Others see the failed state until the uploader acts or it expires.

## 14. Replacing and deleting files offline

**Replace** (a new version of an existing file, same path and id): `mode: "replace"` with
`base: {"sha256": "…"}`, the hash of the version the client replaced, and `path` the path at
which the client knew the file. Clients that do not hold the old bytes download them first. A
replace takes no `documents`: the links stay as they are. The path of a replace is not mapped
through the account's renamed folders (section 6): it names a file that exists, not one the
client created. The server finds the file at `path` and where the path history says it moved:
when the file at `path` has neither the base nor the new version but the one it moved to has,
that one is the target. It hashes the files before the tree lock and checks under the lock that
they did not change since (same file, size and modification time; else it hashes again), at
registration and again at the last chunk. A file it cannot read answers `rejected` with
`internal` and stores nothing (register again); at the last chunk the answer is `500` and the
bytes stay (send the last chunk again):

- the new version is there already → `done` at once;
- base matches → `registered` with the file's current `path` and `id` (`renamed: true` if it
  moved). Such a registration holds no path: the file is there, nothing else can be created at
  it, and a move of the file takes the registration along. On completion the file is replaced
  atomically at its path, links and id stay, the commit is "Replace <path>";
- base differs → keep both (section 12): `registered` with `renamed: true`, the next free name
  next to the file (`beet-2.jpg`, also next to where the file moved to) and `keptBoth` with
  the version that is there (`id`, `path`, `sha256`, `size`, `modtime`, and `changedBy`, the
  author of its last commit) for the notice. This registration is a new file at the `-2` path:
  it holds that path, and the links stay on the other version. Its `id` is the `reservationId`;
- the file is gone (deleted, and no move leads to a file) → `registered` with
  `recreated: true` at the old path (the next free name if something else is there now, or
  another registration holds the path), a new file like any other, with the `reservationId` as
  its `id`.

At the last chunk the same check runs once more. A file that changed during the upload is kept
both then, one that was deleted is brought back (at the next free name if another registration
holds the path by now: a replace holds none until then); the answer of the `PUT` is the resource at its
path, and a repeated registration answers `done` with `keptBoth` or `recreated`. The commit
message of these two says why the file is not at the replaced path.

**Delete:** the client queues the delete with the hash the user saw and the backlinks it showed.
On reconnect it fetches the backlinks again (section 12 if they grew), then sends
`DELETE /resource/{id}/` with `If-Match: "sha256:<hex>"`: `200` deleted; `412` changed meanwhile
(section 12; code `precondition-failed`, `details.sha256` is the hash of the version there now);
`404` (moved or already gone; a move keeps the id, so a moved file is still found by it). The server checks the hash under the tree lock, so no write slips in between;
`If-Match` on a page or folder answers `400`. Modification times are not used as conditions: they have nanosecond
precision on the server but second precision in HTTP dates, and a `git checkout` changes them
without changing the file.

Deleting a staged file that was never uploaded is a local cancel (`DELETE /reservations/{id}/`
if registered).

## 15. Not offline: moves, renames, deletes of pages and folders

Out of scope, for a follow-up design:

- **Moving or renaming** files, pages or folders. The move engine rewrites references in every
  page, also those the client does not have or others are editing, and validates against the
  current tree; a queued move can conflict with moves and edits made meanwhile. Late fixes
  already repair what offline edits bring to moved items.
- **Deleting pages or folders** that exist on the server. Destructive, and the client cannot see
  what others added meanwhile.
- Pages and folders created offline can only be discarded before they are registered (section 7).

Clients disable these actions offline with "Needs a connection to the server" and do not queue
them.

## 16. Accounts and sign-out

- **Sign-out deletes nothing** (Markus). Unsynced edits, staged files and pages created offline
  stay on the device or browser, bound to `{server, account}`, and sync at that account's next
  sign-in.
- Before signing out with unsynced data, the client shows an informing dialog: "3 pages and
  2 files will sync at your next sign-in." with **Sign out** and **Cancel**. No wipe, no "Sync
  now".
- **Another account** signed in on the same device or browser sees only a count ("2 files of
  another account are waiting"), never registers or sends them, and can discard them only behind
  a strong warning ("They are not uploaded and will be lost for Anna").
  Discarding them also cancels the files Anna registered already: the signed-in account sends
  `DELETE /reservations/{id}/?sha256=<hex>` for each, which the device can because it has the
  bytes (section 5). Readers cannot; on a device without a signed-in editor, and when the device
  is offline, Anna's registrations stay `registered` until they expire after `pendingDays`
  (section 17), or until Anna (from another device) or an admin cancels them. Until then they
  hold their paths: creates, renames and moves there answer `409` with `details.reserved`
  (section 9), and every client shows the placeholder "Waiting for upload from Anna"
  (section 11). Her pages and folders are not affected: they are created at registration, so
  unregistered ones exist only on the device.
- An expired or revoked session never deletes anything either.
- **Removing a server** on Android still deletes its data, behind the warning dialog that counts
  unsynced pages and staged items (section 19).

## 17. Expiry and cleanup

- A file registration expires after `server.reservations.pendingDays` (default 30) without
  activity (no chunk, no new registration): the partial bytes are deleted, the reservation is
  released, and it shows as `expired` for 24 hours. Then its links count as broken. The
  uploader's client still has the file and registers again with the same `reservationId`.
- `done` and `cancelled` registrations leave the list after 24 hours. `rejected` ones stay in the
  list (files count towards `maxPending`, not the bytes; pages and folders towards `maxPages`) until the uploader cancels or registers them again, or they
  expire after `pendingDays` like pending ones (sections 5 and 13). The table keeps
  `reservationId` → final path, id and sha256 for 90 days (pages and folders 30 days, see section
  5), so late retries are answered `done`.
- On start, the server deletes partial files without a registration and resets registrations
  without their partial file to `received: 0`.
- Rename records stay active until 30 days after the item is done. The records of a cancelled,
  rejected or expired registration stay inactive with it (section 8).
- Clients drop staged items only after `done` (section 4). A rejected item stays until the user
  acts, listed in the uploads screen.

## 18. Offline reading: prefetch

**Backend:** `GET /references/resources/` lists every resource linked from at least one page, with
`id`, `path`, `filesize`, `modtime`, `kind`, `thumbnail`, `model` (all fields of a resource) and the
number of linking pages (`pages`), from the reference index ([references.md](references.md)
section 4). `lastPageModtime` is the newest modification time of those pages; the list is sorted
by it, newest first, then by path, so a client downloads the files of the newest pages first.

**Android:**

- Its own unique work `prefetch-resources` with `NetworkType.UNMETERED` by default (a setting
  allows mobile data), separate from `OfflineSyncWorker`, which keeps caching page texts on any
  connection. It downloads the listed images into the per-server resource store, newest pages
  first.
- Images up to 10 MB as originals, larger ones as `thumbnail/?size=1024` under their own key
  (`<id>@<modtime>/thumb-1024`), the original on demand. `DownloadResourceUseCase` never returns a
  thumbnail for open, download or share. 3D models get their still; the STL loads on demand.
  Other kinds only with the setting "Keep all files offline".
- Budget: 250 MB / 1 GB (default) / 5 GB / unlimited / off. When full, the least recently shown
  files go first, by a timestamp the app stores when the preview loads a file (file atime is
  unreliable on Android). Staged files never count and are never evicted.
- **Fix:** `AppStorageManager` writes `filesDir/resources/<resourceId>/<name>` for all servers
  together. It moves into the server scope (`WikiScope`), keyed by id and modtime; the old
  directory is dropped on upgrade (it is only a cache).

**Web:** no prefetch. Without a service worker the app does not load offline, and image bytes are
kept only in memory. Offline reading on web means a tab that is already open.

## 19. Android

Written with the Android session. Paths: `app/…` = `app/src/main/java/de/markusressel/mkdocseditor/`,
`rest/…` = `rest/src/main/java/de/markusressel/mkdocsrestclient/`.

- **Staging store**, per server scope (`WikiScope`): `StagedUploadEntity`, `StagedDocumentEntity`
  and `StagedSectionEntity` in the per-scope ObjectBox `WikiDatabase`, with the fields of
  section 4 including `origin` and `account`. Their queries feed the uploads screen and the
  badges as flows. File bytes live in `filesDir/pending-<directory>/<sha256>`, next to
  `automerge-<directory>`; the legacy scope `ScopeDirectories.EXISTING` uses `filesDir/pending`.
  EXISTING can hold data of several servers, so the worker and the gate only take records of the
  current origin and account. Blobs are shared by sha256 and deleted only when no record
  references them.
- **Pages created offline:** `DataRepository.createNewDocument`/`createNewSection` split into
  stage + register, online too. The page is a new automerge-java `Document(actorId)` with
  `putObject(ROOT, "content", TEXT)` (`AutomergeTextDocument.CONTENT_KEY`) and the template,
  stored by `FileDocumentStore` under `local:<reservationId>` (stored under its SHA-256, since it
  does not match `SAFE_NAME`). The editor runs local-only for `local:` ids (no websocket).
  `LocalCopyRedirects.followAll` and `UploadUnsyncedChanges` skip `local:` ids. After
  registration (section 7 "After the answer"): a page that is not open (`OpenDocuments`) gets
  epoch and `serverHeads` written into its stored copy and is moved with
  `FileDocumentStore.move`. An open page gets the answer through its session,
  `adoptRegistration(finalId, epoch, serverHeads)`: the session sets epoch and `serverHeads` of
  its local copy, switches its `documentId` as `onDocumentRenamed` does (`CodeEditorViewModel`
  follows), moves its stored copy and persists; only then does the `ConnectGate` let it open the
  websocket. Local pages are indexed in the text cache like any page (a `DocumentEntity` and
  `DocumentContentEntity` under `local:<reservationId>`, since search runs over
  `DataRepository.find`) and re-keyed with it.
- **Tree refresh:** `SectionPersistenceManager.insertOrUpdateRoot` deletes every `DocumentEntity`
  and every section, re-inserts the tree (sections get new entity ids), and only then calls
  `deleteAllExcept(ids)` for `DocumentContentEntity` and `DocumentLayoutEntity`. So after every
  tree refresh it re-adds the `DocumentEntity` rows of local pages from `StagedDocumentEntity`,
  attached to the section at their requested path, or to the nearest existing parent for pages
  in folders created offline. `DocumentContentEntity` and `DocumentLayoutEntity` keep their
  `local:` rows: `deleteAllExcept` gets the local ids too.
- **What names a document id** and follows the local → final map of section 7 "The answer is
  stored first": the Voyager back stack (`CodeEditorScreen(documentId)`, restored after process
  death) resolves through the staging record when opened; `DocumentLayoutEntity` (scroll and
  view position) and `EditorModeMemory` (`app/…/feature/editor/data/EditorModeMemory.kt`, edit
  or view mode per document) are re-keyed; `OpenDocuments` is updated by the session through
  `adoptRegistration`.
- **uuid:** `StoredDocument` gets a nullable `uuid`, filled from `initial-content`; until then
  `documents[]` uses id + epoch.
- **Insert:** `UploadFilesUseCase` splits into *stage* and *send*; the direct upload goes. The
  "append images" button (PR #254), the resource picker and the file browser upload all stage;
  the file browser stages with `documents: []`. `documents[]` takes the actor id of the local
  copy (`StoredDocument.actorId`, one per copy). After an epoch rebase
  (`DocumentSyncSession`, the `current != null` branch of `initial-content`, which creates a new
  actor), the session reports the change and the staging store marks the items of that page
  `staged` again. Non-image files are copied from the content URI into staging as a stream while
  hashing (today `EditorFiles.read` reads everything into memory). Camera photos are deleted
  after the copy into staging. `PickerMarkdown.uniqueName` checks the tree, the staged items and
  `GET /reservations/`, and adds the 4 hex digits of section 4.
- **Merged tree:** `WikiTree.withPending(staged, othersPending)` adds synthetic entries flagged
  as staged (own files, pages and folders, id `local:<reservationId>` until registered, cloud-off
  badge, sorted like real items) or pending (others' files, with uploader and state). The
  pickers, the link checks, `resolve`, `imageGeneration`, search over cached texts and printing
  see them without changes; `EditorResources.load` only branches on the flag.
- **Gate:** an app-scoped `PendingRegistrations` per server and account with
  `suspend fun awaitRegistered()` behind a mutex (section 10). `AutomergeDocumentSyncManager`
  lives in `rest` and reconnects from a `Handler`, so `rest` gets
  `fun interface ConnectGate { suspend fun awaitOpen() }`, injected through
  `SyncedDocumentFactory` and awaited before every websocket open. `UploadUnsyncedChanges` and the
  file worker call the same gate.
- **Worker:** unique work `upload-staged-files` next to `upload-unsynced-changes` (CONNECTED,
  linear backoff 1 min, re-enqueued on network and session changes), streaming 4 MiB chunks with
  a streaming `RequestManager` body. No foreground service (Android 16 limits `dataSync`); a run
  sends for at most about 8 minutes, then returns `retry` and resumes at `received`. On
  `reservations-changed` it reads `GET /reservations/` and updates `finalPath`/`finalId` of its
  own items by `reservationId`.
- **Uploads screen** from the file browser's top bar and the editor's overflow menu, each with a
  badge while something is staged, failed or has a notice (section 12): Try again / Use a smaller
  version / Save file elsewhere / Cancel upload / Open page, plus the comparison notices.
  "Remove from page" exists only in the editor, on the image.
- **Sign-out** (`AccountViewModel.signOut`, revoking the own session,
  `BackendConfigEditViewModel.signOut`) deletes nothing, as today, after the informing dialog of
  section 16. Another account's items live in that account's own scope (its ObjectBox store and
  `pending-<directory>`); the count opens those scopes read-only, as `WikiScope.unsyncedPages()`
  does for server removal, and discarding deletes the records and blobs there (in EXISTING
  filtered by origin and account). **Removing a server** (`WikiScope.forget(backendId, origin)`) deletes its staged
  records and blobs (in EXISTING only that origin's), behind the dialog that counts
  `unsyncedPages()` and staged items; `deleteUnused()` also removes `pending-<directory>` folders
  of unused scopes.
- **Optional:** an `ACTION_SEND` receiver for images ("Add to page…").

## 20. Web

Written with the web session. Paths are relative to `src/`.

**Scope:** an IndexedDB queue that survives reloads and runs whenever the app is open, with no
service worker (web is desktop-first, Android is the offline client; a service worker brings
app-shell versioning problems on a `:latest` deployment; Background Sync is Chromium-only). The
queue has no tab-only state, so a service worker could drive it later.

- **Store:** a database of its own, `mkdocseditor-uploads` (version 1, so no upgrade of the
  existing databases, which `sync/idb.ts` could not do safely while old tabs hold version 1
  connections). Two stores: `blobs`, keyed by sha256, and `queue`, keyed by `reservationId`, with
  the fields of section 4 and the owner `{ server: the API base URL, account: accountKey() }`.
  Sign-out keeps both (section 16); the runner registers and sends only records whose owner
  matches the current server and account. `sync/idb.ts` gets support for two stores per database
  and starts closing on `versionchange` and reporting `blocked`, so later upgrades are safe.
- **Which tab finishes a page registration:** the answer (`finalId`, `epoch`, `heads`) goes into
  the queue record and out over the `BroadcastChannel`. The tab holding the claim of
  `local:<reservationId>` (`sync/storedCopy.ts`) does the steps of section 7 "After the answer",
  since it has the newest edits in memory; `rekeyStoredCopy` answers `kept` in other tabs. When
  no tab holds the claim, the registering tab does them (closed page, see the next point). If
  the claiming tab closes before it handled the broadcast, the answer is still in the queue
  record: every tab that claims a `local:` copy first applies a stored answer (section 7).
- **A local page open in a second tab:** that tab has no claim on the stored copy, and there is
  no server document to sync with, so edits there would be kept nowhere. It shows the page
  read-only from the record, with "This page is open in another tab", refreshed from the record
  when the claiming tab broadcasts a save; it takes the claim and becomes editable when the
  other tab closes.
- **Pages created offline:** "New page…" (`components/tree/CreateDialogs.vue`) creates the page
  locally, online too. An `offlineStore` record under `local:<reservationId>` with the placeholder
  epoch (`automergeSession.ts` persists only with an epoch and must not send it in
  `hello.epoch`). The route `/document/local:<uuid>` opens a normal `DocumentView` with a
  local-only session ("Offline – changes stay here"). After registration, a router guard sends
  `/document/local:<reservationId>` to `/document/<finalId>` through the queue record, so
  bookmarks, the back button and other tabs land on the page. The stored copy remembers the
  `uuid` from `initial-content`. After registration (section 7 "After the answer"):
  - Open page (this tab holds the claim): a session method, e.g. `adoptRegistration({ id, epoch,
    heads })`, sets epoch and `serverHeads` in memory (after the `hasHeads` check) and starts the
    connection. The id stays the `reservationId` (stable-ids.md section 12); before stable ids
    this step re-keyed through the session's `followRename`, which went with `document-renamed`.
  - Closed page (no tab holds the claim): write epoch and `serverHeads` into the record, then
    `rekeyStoredCopy` (`sync/rekey.ts`).
- **Storage:** `navigator.storage.persist()` when the first item is staged. If IndexedDB refuses a
  Blob (quota), the file is registered and sent straight from memory while the tab is open, and
  the user is told that it is lost if the tab closes before the upload is done. Offline, a quota
  error means the file cannot be added, with a clear error. The
  sha256 (`crypto.subtle.digest`) needs the whole file in memory, fine up to
  `server.maxUploadBytes` (64 MiB). Chunks are `Blob.slice` + `PUT`, with progress through the
  XHR path in `api/client.ts`.
- **Tabs:** any tab may stage. Sending runs in one tab under
  `navigator.locks.request('mkdocseditor-upload-runner', …)`. Registration runs in every tab
  before its own document sessions connect. Tabs tell each other about changes over a
  `BroadcastChannel`.
- **Actor ids:** every tab's session has its own actor. A file's `documents[].actorId` is the
  actor of the session that inserted the link, so a link added in a tab without the claim on
  the stored copy is registered with that tab's actor.
- **Gate:** awaited in `sync/connection.ts` before **every** connect, including
  `scheduleReconnect` → `connect()`, while there are `staged` items (section 10).
- **Overlay:** staged items and `GET /reservations/` entries merge into the tree index
  (`services/treeIndex.ts`) with `pending: { reservationId, kind, state, uploader?, received? }`,
  id `staged:<reservationId>` for files and `local:<reservationId>` for pages and folders before
  registration, the final id after. A real tree entry always wins. `loadImages()` takes the
  stored Blob for own files and never fetches them, and shows the placeholder of section 11 for
  others' pending files. The pages store indexes the text of local pages for search and moves the
  entry on re-key; `run()` in `stores/pages.ts`, which deletes ids that are not in the tree,
  skips `local:` ids. Titles come from front matter (`stores/pageMeta.ts`). Backlinks and the
  references views are server-only and leave local pages out.
- **UI:** the folder list (`SectionView`), the nav tree and search show staged and pending items
  with "Not on the server yet" / "Waiting to upload" / "Uploading 40 %" / "Failed" and count them;
  the pickers offer staged files; `ResourceView` of a staged file offers "Save file elsewhere" and
  "Cancel upload"; the Files panel lists pending files under "Uploading" and leaves them out of
  "Broken"; the comparison notices of section 12 live in the transfers panel. Another account's
  items show only as a count, with "Discard" behind the strong warning of section 16.
- **Runner:** on connect and on `online`; passes the gate, then sends one file at a time in 4 MiB
  chunks with progress in `stores/transfers.ts`. `sync/events.ts` learns `reservations-changed`.

## 21. Backend implementation

- **New package `internal/reservations`** (not `uploads`: `rs.uploads` and the MCP upload URL
  exist): the table (SQLite in its own `reservations.db` in the state directory), partial files in
  `<stateDir>/reservations/<reservationId>.part`, the path decision, expiry, hashing on demand,
  rename records.
- **Dependencies:** `api` → `reservations` → `collab`, `references`, `wiki`, `itemids` (it needs the
  path history, the item registry, the state store and link parsing). `collab` reaches `reservations` only through an
  interface defined in `collab` (reserved paths for the late fix, rename records for the worker),
  and `wiki` through the `ReservedPaths` hook.
- **Lock order:** `s.mu` → `fsLock` → `ds.mu` → the reservations mutex. Moves flush documents
  (`ds.mu`) while holding `s.mu` and `fsLock`; the late fix asks the reservations package for
  reserved paths while holding `ds.mu`. Page registration takes `s.mu` before `LockFS` and
  releases it after the pages of the call, keeping `fsLock` for its files. Never
  take a session lock while holding the reservations mutex: completion records renames and
  triggers the worker asynchronously, and the worker reads rename records first, then takes
  `ds.mu`.
- **Page adoption** goes through the state store (`statestore.go`): a new state from the given
  bytes, with the given uuid and a new epoch, saved before the file is written (section 7);
  actor checks and bindings through the actor registry; the file written atomically, tree
  rebuild, commit, the late fix once. The state store gets a uuid lookup over active and deleted
  states, and every `reservationId` is checked as a canonical UUID before it is used in a path
  (section 5).
- **Completion** of a file under the tree lock: check the reservation (section 6), write the file
  atomically (`wiki.WriteFileFrom`), rebuild the tree, then mark it done. After the tree lock:
  commit ("Upload garten/bilder/beet-3fa2.jpg", the uploader as author, "Renamed from …: the name
  was taken." or "Requested as …: its folder was moved." in the body), `tree-changed`. The commit
  runs on every completion, also when the file was there already: after a crash between writing
  and committing, or a failed commit, the retry finds the file with the same sha256 and commits it
  then (a commit without changes is none). No audit entry, as for REST uploads today. Git LFS
  rules apply as for every file.
- **Configuration:** `server.maxUploadBytes` (exists) for all uploads;
  `server.reservations.maxPendingBytes` (1 GiB), `server.reservations.maxPending` (500),
  `server.reservations.maxPages` (1000), `server.reservations.pendingDays` (30).
- **Metrics:** registrations by type and state, bytes received, completions, renames, rejections
  by reason.
- **Docs:** OpenAPI, [sync-protocol.md](sync-protocol.md) (`reservations-changed`, `uuid` in
  `initial-content`, the adoption exception to the `content` rule), [references.md](references.md)
  (reservations in moves and the late fix), [page-meta.md](page-meta.md) (the page template),
  and `internal/reservations` in the package table of `AGENTS.md`.

## 22. Deployment

No backwards compatibility (Markus). The backend ships first, then the clients. During the short
window in which the backend runs the new API and the clients in use are still the old versions,
those keep working: `POST /resource/…` and `POST /document/` stay (section 5), and both clients
ignore unknown event types and the new `uuid` field. The two routes go once both clients use
`/reservations/` (B5); the server's MCP tools keep creating pages through the tree manager.

## 23. Phases, PRs and tests

| Phase | Repo | PR |
|---|---|---|
| B1 | backend | `internal/reservations` for files: register/list/cancel, chunked `PUT`, hashing on demand, limits, expiry, the path decision of section 6, the `ReservedPaths` hook, reservations in moves (redirects, `reservations-changed`) and in the late fix and broken links; the `POST /resource/…` limit |
| B2 | backend | rename records and the scoped rewrite worker (section 8), completion-time renames |
| B3 | backend | pages and folders: adoption with actor checks, `uuid` in `initial-content`, the page template in page-meta.md and in Go with the shared fixture, outgoing link rewrite of a page in a moved folder |
| B4 | backend | replace with a base hash and keep-both (section 12), conditional `DELETE /resource/{id}/`, `GET /references/resources/` |
| B5 | backend | remove `POST /resource/{sectionId}/{name}/` and `POST /document/` |
| A1 | Android | resource store per server scope, prefetch work and settings |
| A2a | Android | staging store, stage/send split (direct upload goes), worker, gate |
| A2b | Android | merged tree, placeholders, uploads screen with notices, `reservations-changed`, sign-out and removal dialogs |
| A3 | Android | pages and folders created offline, the page template in Kotlin, `adoptRegistration` for open pages, `uuid` in `StoredDocument`, the "serverHeads unusable" rebase branch |
| A4 | Android | replace and delete offline |
| W1a | web | `mkdocseditor-uploads`, stage/send split, runner + gate, overlay for own items, Files panel and folder states, sign-out dialog |
| W1b | web | others' pending items: `GET /reservations/`, `reservations-changed`, placeholders, notices |
| W2 | web | pages and folders created offline, the page template in TypeScript, `uuid` in stored copies, the "serverHeads unusable" rebase branch in `automergeSession.ts` |
| W3 | web | replace and delete offline |

**B1 and B2 deploy together** (B1 alone has no answer to a rename), before A2a and W1a. B3 before
A3 and W2, B4 before A1, A4 and W3, B5 last.

**Backend tests (e2e in `internal/api`, like `move_sync_test.go`):**

- an unauthenticated `GET /reservations/` answers `401`; the MCP upload URL still works;
- register → chunks → done; resume; a lost answer (repeated registration and last `PUT` answer
  `done`); a wrong total, bytes beyond the size, concurrent `PUT`s; hash mismatch;
- same sha256 at the path → `done`; a second registration with the same sha256 → `-2`;
- rename: a connected test client of the page receives the rewritten link; a link to the old path
  typed by **the same account with another actor id** stays; the link text arriving after the
  registration; authorship over 100 changes (the worker waits for the snapshot); a server rewrite
  inside the destination does not stop the match;
- late fix vs reservation: a link to a reserved path that is also the old path of a moved item is
  not rewritten to the moved item;
- a folder move after a registration (reservation and rename record move, path history, event); the
  requested folder moved before the registration (the file goes into the moved folder, the link is
  rewritten); a page moved alone (no stray folder); folders created; `page-deleted`;
- a file appearing on disk at a reserved path before completion (rename at completion);
  `parent-is-file`;
- a reservation blocks `CreateResource`/`CreateSection`/`CreateDocument`, MCP uploads and moves;
- pages: adoption keeps the heads of the sent bytes, a test client re-keyed with the answer's epoch
  and heads syncs without a rebase and without duplicated text, `uuid` in `initial-content`,
  idempotent re-registration, a taken page name (`-2` and the links from the client's other pages),
  a page in a moved folder (its own links rewritten), `invalid-document` (missing dependencies,
  conflicting `content` puts, too long a text, too many changes), `foreign-actor`; a
  `reservationId` that is not a canonical UUID (`../../x`) is rejected with `invalid`; a uuid that exists
  among active or deleted states is rejected with `id-exists`; a repeated registration after the page moved
  answers its current path, after it was deleted `page-deleted`; a page whose registration row
  could not be stored is answered `done` again, but `page-deleted` once its file was deleted
  outside the server (its folder gone, or the page changed since); a failing state save stores nothing; the
  operation, change and actor bombs are rejected before loading; a concurrent open of the path during adoption sees the adopted state
  (no new epoch, no `:disk` change); an adopted page's link to the old path of a moved item is
  repaired at adoption;
- folders: two offline `garten/neu/` merge, with Bob's `x.md` in the same folder; two offline
  `index.md` (the second becomes `index-2.md`); a file at the folder's path (the folder becomes
  `-2`, its pages and files follow, in the same call and in a later call); a file naming only a
  rejected page (`page-rejected`);
- replace: matching base; stale base → keep-both with `details.keptBoth`; moved file; deleted
  file recreated; conditional delete (`200`, `412`, `404`);
- rejections; quota by bytes and by count; expiry and startup cleanup.

**Client tests:** overlay resolution (staged, others pending, failed, missing); the gate before
every connect, its timeout and stay-open rule; resume; re-keying after a rename and after a move of
a reservation; a staged file is not dropped on a path match without `done`; a page created offline,
re-keyed with epoch and heads from the answer, syncs later edits without a rebase; a failed
heads check falls back to the epoch rebase and the local text survives, including edits made
after the adopted bytes, and the empty heads never reach the text lookup (a unit test on both
clients); a stored answer is applied by
the next tab or app start that opens the copy; `local:` routes redirect after registration;
discard after a lost answer finds the page on the server; tree refreshes keep the search entries
of local pages; a local page open in a second tab is read-only (web); a lost
registration answer, more edits, a registration with newer bytes, then connect: the edits arrive; `local:` ids
never reach the server (no websocket, no text upload, no move lookup); re-registration after an
epoch rebase; eviction never touching staged files (Android); the queue surviving reload and
sign-out, one runner across tabs, other accounts' items only counted (web); a Playwright offline
test (paste an image and create a page offline, back online, both land in the tree).
