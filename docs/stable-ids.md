# Stable ids (design draft)

Status: design draft, nothing implemented. Written by the backend design session, with a survey
of the Android and web clients (`origin/master`, December 2026). Companion designs:
[offline-resources.md](offline-resources.md) (reservations), [references.md](references.md)
(moves, redirects, the late fix).

Documents, sections and resources are named by ids in every API, in web routes
(`/document/:id`, `/section/:id`, `/resource/:id`, `/join/:id`), in links agents give to people,
in pins, the feed, push and in the clients' offline stores. Today an id is a hash of the item's
path, so every move or rename gives the item a new id, and a lot of machinery on the server and
in both clients exists only to follow those changes. This design gives every item a random id
that is assigned once and never changes.

## Contents

1. [Decisions](#1-decisions)
2. [Today](#2-today)
3. [Ids](#3-ids)
4. [The item registry](#4-the-item-registry)
5. [Changes outside the server](#5-changes-outside-the-server)
6. [Crash consistency, startup and a lost registry](#6-crash-consistency-startup-and-a-lost-registry)
7. [Ids chosen by clients: reservations](#7-ids-chosen-by-clients-reservations)
8. [Migration](#8-migration)
9. [What goes away, what stays](#9-what-goes-away-what-stays)
10. [Backend areas](#10-backend-areas)
11. [Android](#11-android)
12. [Web](#12-web)
13. [Deployment](#13-deployment)
14. [Phases, PRs and tests](#14-phases-prs-and-tests)
15. [Open questions](#15-open-questions)

## 1. Decisions

By Markus:

1. **Real stable ids.** Random ids, assigned once when an item is created, that survive moves and
   renames.
2. **No backwards compatibility**, as long as updating the backend and all clients together
   works. Nothing of the clients' pending offline work may be lost in the upgrade.

By this design:

3. **Existing items keep the id they have.** The migration writes today's id of every item into
   the registry (section 8). Links by id, bookmarks, join links, the clients' caches and their
   queued offline edits stay valid without any client change. New items get a UUID.
4. **The server's registry is the only source of ids.** A SQLite database in the state directory
   maps ids to paths (section 4). Ids are not written into front matter or into files in the docs
   folder (section 4, "Why not front matter").
5. **Ids are never reused.** A deleted item's id stays in the registry as a tombstone, so no new
   item and no client can take it. The one exception is the same item coming back at its path
   (section 5).
6. **Changes outside the server keep the id where the server can tell for sure**: the same
   inode, the same content, a folder whose contents moved along. Otherwise the item gets a new id,
   which is what happens on every move today (section 5).
7. **Clients choose ids only through reservations.** The `reservationId` of a page, folder or new
   file becomes its id (section 7). Pages created offline carry their final id from the start: no
   `local:` ids and no re-key after the registration.
8. **A move changes no id.** `document-renamed`, close code `4009`, `items-moved`, the id
   redirects (`GET /moved/`, `details.movedTo` on a `404`) and the clients' re-key code go
   (section 9). Open editors stay connected through a move.
9. **The path history of moved items stays.** The late fix, the reservations and the broken
   references need old *paths*, not old ids. `redirects.json` becomes a table of the registry.
10. **The rename records of reservations stay.** They repair link *text* after the server put an
    upload at another path than the client asked for ([offline-resources.md](offline-resources.md)
    section 8). They have nothing to do with ids, so `RenameRetention` stays too.
11. **Old ids of items moved before the upgrade keep working for a transition** (section 8,
    "Aliases"), through the redirect protocol the clients already implement. Once every client
    has its cleanup release, the backend drops them and the clients delete their re-key code.

## 2. Today

**Ids** are `xxhash64` of the absolute server path as a decimal string
(`wiki.TreeManager.GenerateID`), the root section is `root`. Many call sites turn a path into an
id and look the item up by it (`IDOfRelPath`, about 25 places); `GetDocument`, `GetSection` and
`GetResource` walk the whole tree.

**A move** (`collab/move.go`) gives the item and everything below it new ids. The server:

- appends one entry per moved item to `<stateDir>/redirects.json` (`collab/redirects.go`), with
  the Automerge state's `uuid` and `epoch` for documents;
- sends `document-renamed` and closes the websocket of an open moved document with `4009`, and
  `items-moved` on the events websocket;
- answers a `404` for an old id with `details.movedTo`, and `GET /moved/{id}/` and
  `GET /moved/?id=…` with the item's current id;
- on a `hello` with an old id, or with a current id and the epoch of a document that moved away
  from that path, sends `document-renamed` ([references.md](references.md) section 7).

**The clients** follow: web re-keys stored copies (`sync/rekey.ts`, `sync/moves.ts`,
`composables/useMovedRedirect.ts`, `followRename` in `automergeSession.ts`; about 350 lines and
350 lines of tests). Android does the same (`LocalCopyRedirects`, `FileDocumentStore.move`,
`onDocumentRenamed`, `MoveItemUseCase.followWithLocalCopies`, `FindMovedResourceUseCase`; about
340 lines and 400 lines of tests). Android's tree refresh deletes the cached text and the saved
view of every id that is not in the new tree, so every move loses them today.

**The redirect table has a second use** that has nothing to do with ids: old paths. The late fix
(`collab/latefix.go`) rewrites a link to an old path of a moved item; the reservations map a
requested folder that moved meanwhile (`mapMovedFolder`), find a replaced file that moved
(`replace.go`) and repair the links of an adopted page (`FinishAdoption`); the broken references
list `movedTo` and `suggestedDestination`. All of them go through `ResolveRedirect` with
`IDOfRelPath(oldPath)`.

**Changes outside the server** (an edit on disk, `git checkout`): the file watcher rebuilds the
tree, and a moved file simply gets the id of its new path. Nothing follows it: the Automerge state
stays indexed at the old path (opening the new path starts a new lineage, and a later file at the
old path would take the old state), pins and seen marks keep the old path, no redirect is
recorded.

**Storage keyed by path, not id:** `activity.db` (pins, feed, seen marks, feed audiences, QR
codes), the state store (`documents/<uuid>.json` holds the path, sessions are keyed by path),
`reservations.db` (ids are computed from paths when answering). Item ids are stored only by the
clients and in `auth.db` (the `document_id` of access requests, stored unchecked).

**Rename records** (`reservations/renames.go`, `RenameRetention`, 30 days) belong to uploads the
server renamed: they rewrite the client's link text to the final path. They are no id redirect.

## 3. Ids

| Form | Example | Who makes it |
|---|---|---|
| UUID, canonical lower case (`8-4-4-4-12` hex digits with dashes), version 4 | `0b6e4c1a-…-9f2d` | the server for its own creations, a client as `reservationId` |
| legacy id: decimal, up to 20 digits | `17683270065320168437` | only the migration (section 8); never made again |
| `root` | `root` | the root section, forever |

- The three forms cannot be equal: a UUID has dashes, a legacy id has only digits, `root` is
  neither. Server-made Automerge state uuids (32 hex digits without dashes) are no item ids.
- Clients treat ids as **opaque strings**: no parsing, no assumptions on length or characters
  beyond these, which both clients rely on: ids are at most 64 characters of `[0-9a-z-]` (Android
  uses them raw as file names and path segments; web joins cache keys with spaces and prefixes
  store keys with `account:`), and they never start with `local:`, `staged:`, `pending:` or
  `account:`.
- **Assigned once**: when the server creates the item (REST, MCP, reservations), or when the
  server first sees a file created outside it (section 5).
- **Never changes** while the item exists: moves, renames, edits and a replace of a file keep it,
  also a move into another folder and a move of a folder above it.
- **Never reused**: a deleted id stays a tombstone (section 4). The same item coming back at its
  path gets it back (section 5); nothing else ever does.
- **The type is part of the id.** An id names a document, a section or a resource for good. A file
  that changes its kind outside the server (`notes.txt` renamed to `notes.md` on disk) is a new
  item.
- A client never computes an id from a path. Links in pages stay relative paths; clients resolve
  them against the tree and take the id from there, as today.

## 4. The item registry

New package `internal/itemids` (below `internal/wiki` in the package table: `wiki` uses it, it
knows nothing of the tree). It owns `<stateDir>/items.db`, a SQLite database (WAL, like
`activity.db`), and keeps all live rows in memory.

```sql
CREATE TABLE items (
	id            TEXT PRIMARY KEY,
	type          TEXT NOT NULL,     -- section, document, resource
	path          TEXT NOT NULL,     -- relative to the docs folder; the last path of a deleted item
	state         TEXT NOT NULL,     -- live, missing, deleted
	origin        TEXT NOT NULL,     -- legacy, server, reservation, external
	dev           INTEGER NOT NULL DEFAULT 0,  -- fingerprint at the last tree build (files and folders)
	inode         INTEGER NOT NULL DEFAULT 0,
	size          INTEGER NOT NULL DEFAULT 0,  -- files
	mtime_ns      INTEGER NOT NULL DEFAULT 0,
	sha256        TEXT NOT NULL DEFAULT '',    -- files, when known (below)
	created_at    INTEGER NOT NULL,
	missing_since INTEGER NOT NULL DEFAULT 0,
	deleted_at    INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX items_path ON items(path) WHERE state != 'deleted';
CREATE INDEX items_deleted_path ON items(path) WHERE state = 'deleted';

-- what redirects.json was: one row per moved item (for a folder, also every item inside it)
CREATE TABLE path_history (
	id         TEXT NOT NULL,
	type       TEXT NOT NULL,
	old_path   TEXT NOT NULL,
	new_path   TEXT NOT NULL,
	time       INTEGER NOT NULL,
	account_id TEXT NOT NULL DEFAULT '',
	cause      TEXT NOT NULL      -- move, external, migrated
);
CREATE INDEX path_history_old ON path_history(old_path, time);

-- old ids of items moved before the upgrade, for the transition (section 8)
CREATE TABLE aliases (
	old_id TEXT NOT NULL,
	uuid   TEXT NOT NULL DEFAULT '',  -- the Automerge lineage of a document, as in redirects.json
	epoch  TEXT NOT NULL DEFAULT '',
	id     TEXT NOT NULL,
	time   INTEGER NOT NULL
);
CREATE INDEX aliases_old ON aliases(old_id, time);
```

Tombstones stay forever: one small row per deleted item is nothing for a family wiki over
decades. `path_history` only grows, like `redirects.json` today.

### Ids in the tree build

`TreeManager.CreateItemTree` walks the docs folder as today, but builds the tree without ids,
collecting `(path, type, dev, inode, size, mtime)` of every item. Then it calls
`Registry.Reconcile` (section 5), which returns the id of every path, fills them in, and only then
sets the section indexes and swaps the tree in. All under `buildLock`; the registry has its own
mutex, the innermost lock (lock order: `s.mu` → `fsLock` → `buildLock` → registry). It never calls
out while holding it.

Each tree snapshot gets maps by id and by path, so `GetDocument(id)` and friends are lookups
instead of walks, and the `IDOfRelPath` call sites become `DocumentAt(path)`, `SectionAt(path)`,
`ResourceAt(path)`. `GenerateID` and `IDOfRelPath` go.

The tree change listeners get the external moves and deletes the build found:
`func(oldTree, newTree *Section, changes ExternalChanges)`, so the sync server, the activity store
and the reservations follow them (section 5).

### Changes through the server

All under `fsLock`, as today:

- **Create** (`CreateDocument`, `CreateSection`, `CreateResource`, MCP uploads, reservations): the
  registry writes the row (`live`, the new path, a new UUID or the `reservationId`) **before** the
  file or folder is created, and deletes it again if the creation fails. The row then matches the
  new path at the next build. A tree build that runs in between (the watcher does not take
  `fsLock`) sees a row without a file and marks it `missing`; the build after the creation finds
  the path again (a missing row matches by path), so nothing is lost.
- **Move** (`moveOnDisk`): after the `rename(2)`, in one transaction, the rows of the item and of
  everything below it get their new paths, and `path_history` gets one row per moved item. This
  replaces `redirects.Append`, with the same undo when a later step fails. Reserved paths moved
  along (`reservationRedirects`) get `path_history` rows with the reservation's id.
- **Delete**: after the file or folder is removed, its rows (and those below) become `deleted`
  with `deleted_at`.
- **Replace** of a file (MCP `upload_resource`, reservations with `mode: replace`): nothing
  changes; the next build updates the fingerprint.

### Fingerprints

Every build updates `dev`, `inode`, `size` and `mtime_ns` of the rows whose file changed (the walk
already stats every file). A page's inode changes with every write of the server (it writes a
temporary file and renames it), so an edited page costs one row update per flush.

`sha256` is needed only to recognise a file that was moved by copying it (section 5):

- **Documents:** the page metadata cache (`wiki/pagemeta.go`) already reads every page whose size
  or modification time changed; it hashes the bytes at the same time, at no extra I/O.
- **Resources:** a background worker in `itemids` hashes resources whose size or modification
  time changed, one at a time, up to 64 MiB. Larger files are never hashed. Until a resource is
  hashed, it can only be recognised by its inode.

### Why not front matter

QR keys live in the front matter so that they travel with the file ([qr.md](qr.md)). An id there
would also survive any external move and the loss of the database, but:

- resources and folders have no front matter, so a registry is needed anyway, with two sources of
  truth for pages;
- the id would be part of the editable text: the editor shows it, people delete or change it,
  Automerge merges concurrent edits of it, and copying a page (or its front matter as a template)
  copies the id. The server would have to treat it as a hint, re-add it when it is removed, and
  resolve duplicates, all as text edits of the server in people's pages;
- the migration would be a commit that touches every page, and every new page (the template in
  three languages, [page-meta.md](page-meta.md)) would carry a random line.

A sidecar file in the docs folder (`.mkdocseditor-ids.json`) would be committed and published,
and a `git mv` does not update it, so it fails in the same cases as the database. The registry in
the state directory has neither problem; its weak spot, the loss of the state directory, also
loses the Automerge states and `auth.db`, and section 6 rebuilds most of it.

## 5. Changes outside the server

The file watcher only says "something changed"; the registry learns what by comparing the build's
paths with its rows. `Reconcile` runs at every tree build:

1. **Same path, same type:** the row's id. A `missing` row becomes `live` again. A row whose path
   now holds another type (a folder replaced by a file of the same name) counts as vanished, and
   the entry as new.
2. **Vanished rows** (`live`, but no entry at their path) become `missing` with `missing_since`.
3. **New entries** (no row at their path) are matched with `missing` rows of the same type. A
   match needs exactly one candidate on each side; files first, then folders from the bottom up:
   1. the same `dev` and `inode`: a `rename(2)` (`mv`, a file manager, Syncthing, and the server's
      own move after a crash, section 6). A folder `mv` keeps the inodes of the folder and of
      everything inside it, so all of it matches;
   2. files: the same `size` and `sha256` (only rows that have a hash; the new file is hashed
      only when a candidate of the same size exists, up to 64 MiB): `cp` plus `rm`, a
      `git checkout` of a pure rename;
   3. folders: every matched item inside the new folder came from the same missing folder, at
      least one did, and that folder has no other match;
   4. a `deleted` row of the same type at the same path: the item came back (`git revert` of a
      delete, an undo, a restore from a backup) and gets its old id. This mirrors the Automerge
      state, which comes back by path too ([sync-protocol.md](sync-protocol.md) section 9). The
      newest such row wins.
4. **Remaining new entries** get a new UUID (`origin: external`).
5. **Missing rows** become `deleted` after 10 minutes. Until then they stay candidates: the
   watcher debounces 200 ms, so a large `git checkout` or a slow copy may span several builds. At
   startup, rows that were missing before the server stopped are candidates for the first build,
   so a move done while the server was down is recognised in one go.

Every match of step 3 that changed a path is an **external move**: the row gets the new path,
`path_history` a row with `cause: external`. Listeners then do what an API move does, minus the
link rewrite:

- the sync server moves the Automerge state (`StateStore.Move`), so the lineage continues and
  offline clients keep syncing with the same epoch; a loaded session takes the new path and its
  connections stay open;
- the activity store moves pins, seen marks and feed audiences (`MovePins`, `MoveSeen`,
  `RecordItemMove`), and records a `moved` feed entry by the pseudo-author `External change`
  (push ignores server-only entries already, [push.md](push.md));
- the reservations update rename records whose page moved (as `PageMoved`).

A row that turns `deleted` in step 5 is an **external delete**: the sync server archives the
Automerge state of an unloaded document (today only loaded ones are archived); pins stay by path,
as today ("when the file comes back, the pin shows again").

Links in other pages are **not rewritten** after an external move: the server did not make the
move, and the tool that did (git) may have changed the links itself. Broken links show up in
`GET /references/broken/` with `movedTo` (from `path_history`), and the late fix repairs links
that offline clients bring to the old path.

| Case | Result |
|---|---|
| `mv a.md b.md`, or a folder, on disk | inode: same ids |
| Syncthing applies a rename from another machine | inode (it renames locally): same ids |
| `git checkout`/`git pull` with a pure rename | content: same id (resources above 64 MiB: new id) |
| rename and edit in one external step (git's "similar" renames) | new id; the old one is deleted after 10 minutes |
| `cp a.md b.md` | `a.md` keeps its id, `b.md` gets a new one (only missing rows are candidates) |
| `cp a b; rm a` | content: `b` gets the id of `a`, if no other new file has that content |
| `cp a b; cp a c; rm a` | ambiguous: `b` and `c` get new ids, the id of `a` is deleted |
| a file deleted and recreated at the same path | same path: same id (missing row, or the deleted row of step 3.4) |
| a page deleted through the API, a new page created through the API at that path | new id: a creation through the server always makes a new id |
| `x.txt` renamed to `x.md` on disk | a new document; the resource's id is deleted |
| an empty folder renamed by git (new inode, no children) | new id |

**Loaded documents.** Today `CheckDisk` closes an open document whose file vanished with
`document-deleted` (`4004`). The reconcile runs inside the build, before the listeners, so a move
recognised in the same build reaches `CheckDisk` as a move: the session takes the new path and its
connections stay. A file whose new path only appears in a later build is closed as deleted; when
the later build matches it, the item keeps its id and its Automerge state comes back from
`documents/deleted/` (by uuid) at the new path. A client that got `document-deleted` keeps its
copy, as the protocol requires, and can open the page under the same id again; with the same
epoch its edits merge. This race needs a move that spans two builds while someone has the page
open, and loses nothing.

## 6. Crash consistency, startup and a lost registry

- **Create:** the row is written before the file (section 4). A crash in between leaves a row
  without a file: it turns `missing` and, 10 minutes later, `deleted`. Nobody had seen that id,
  except the client of a reservation, which section 7 covers.
- **Move:** the rows change right after the `rename(2)`. After a crash in between, the rows point
  to the old paths and the disk has the new ones; the first build matches them by inode (a
  `rename(2)` keeps inodes), so the ids survive and the move is recorded as external.
- **Delete:** the rows change after the removal. After a crash in between, the rows are `live`
  without files, turn `missing`, then `deleted`: the same result.
- **Startup:** the first tree build reconciles the registry with the disk, as every build does.
  The server refuses to start when `items.db` exists but cannot be opened (a permission problem
  must not turn into thousands of new ids). A database that opens but cannot be read is moved
  aside (`items.db.corrupt-<time>`, as `redirects.json` is today) and rebuilt.
- **A failing write** of the registry (disk full) during a build: the build still swaps the tree
  in with the ids it computed, logs the error, counts it in a metric, and writes the rows again at
  the next build. Ids of new items exist only in memory until then.

**Rebuild** (`items.db` missing on a server whose state directory has documents, or moved aside):
the registry is seeded like the migration of section 8, which is the same code:

1. documents with an Automerge state: the id in the state's sidecar. `DocumentMeta` gets an
   `itemId` field, written with every sidecar write from the first backend phase on;
2. done reservations whose final path still holds the item: their `item_id` (`reservations.db`);
3. everything else: today's hash of the current absolute path. Items that did not move since the
   upgrade get their id back;
4. an id already taken in steps 1 to 3: a new UUID;
5. `path_history` and `aliases` from `redirects.json.migrated`, which the migration keeps.

What is lost: ids of items without an Automerge state that moved or were created since the
upgrade, and the tombstones. Clients then see unknown ids and keep their local copies (the rule
of today for a `404`). Lost tombstones do not open a door: a client can claim an id only through a
reservation, and the reservations table still knows every `reservationId`. `items.db` belongs to
the state directory and is backed up with it (`sqlite3 .backup`, like `auth.db`).

## 7. Ids chosen by clients: reservations

**The `reservationId` becomes the id** of the item a registration creates: a page, a folder or a
new file ([offline-resources.md](offline-resources.md) section 5). A page that lands at `-2`, a
file renamed at completion and an item moved later keep it.

**Except where the registration joins an item that is there:**

| Registration | `id` of the answer |
|---|---|
| a folder whose path is an existing folder (the folders merge) | the existing folder's id |
| a file whose path holds a file with the same sha256 (`done` at once) | the existing file's id |
| a replace whose base matches, or whose new version is there already | the replaced file's id |
| a replace that kept both, or recreated a deleted file | the `reservationId` (a new file) |

Clients map `reservationId` → `id` only for these joins. Pages and files name folders by path, so
a merged folder needs no re-key of anything inside it.

**Validation.** The `reservationId` is a canonical UUID already. New: an item registration is
`rejected` with `id-exists` when the id is in the registry (live, missing or deleted) or is an
alias, unless the registry row's origin is this same reservation. `id-exists` replaces
`uuid-exists` (a state uuid with that value, active or deleted, counts as well); the client
retries with a new `reservationId`, as for `uuid-exists` today. The other rules stay:
`foreign-reservation` for another account's `reservationId`, the repeated registration of the
same account answered from the reservation or the adopted state.

**Hijacking** a deleted item's id is impossible, since tombstones stay. Claiming an id someone
else is about to use is `foreign-reservation`: `GET /reservations/` shows the `reservationId` of
pending files, but the reservations table holds them. A random UUID that collides with another
device's unregistered item is out of reach (122 random bits).

**Retries after a crash.** A row of origin `reservation` may be written again by its own
reservation, whatever its state: a page whose file the adoption recovery writes again
([offline-resources.md](offline-resources.md) section 7), a file whose last chunk comes again
after a crash. The reservations package decides whether the retry may happen (its `page-deleted`
rule for pages deleted since stays); the registry only refuses an id that belongs to something
else.

**Storage.** `reservations.db` gets a column `item_id`. Answers, `GET /reservations/` and the
completion take the id from there instead of hashing the path. A folder move takes pending files
along: their paths change, their ids do not; `reservations-changed` is still sent, because clients
resolve links by path.

**Pages created offline** get the id `reservationId` on the client from the start:

- the client stores the copy under that id, with the placeholder epoch
  `local:<reservationId>` as the marker "not registered yet" (no websocket, no text upload, never
  sent in `hello`), as in [offline-resources.md](offline-resources.md) section 7;
- after `done` it writes `epoch` and `serverHeads` from the answer into the copy, or through the
  open session, and connects. There is no re-key: the route, the back stack, the stored copy, the
  text cache, the view memory and the editor all keep the id;
- the "serverHeads unusable" rebase branch and the rule "the answer is stored first" stay;
- the `local:` → final id map and the router guard for `local:` routes go.

**Files** the client staged use the `reservationId` as their id in the client's tree overlay too
(web `staged:<reservationId>`, Android `pending:<reservationId>` can become the plain id with a
flag); the uploader's caches need no re-key at completion, except for the joins above.

**`documents[]`** of a registration names a page by `id`, which is now stable. `uuid` and
`id` + `epoch` stay accepted for the transition (section 8); afterwards `id` alone.

## 8. Migration

The first start of the new backend finds no `items.db` and seeds it (the rebuild of section 6):

1. Every item in the tree gets its id of today: the hash of its absolute path, `root` for the
   root. So **`mkdocs.docsPath` must not change in the same deployment**, or every id changes.
2. A hash collision between two existing items (never seen, but possible) gives the second one,
   by path, a new UUID, logged.
3. Fingerprints: inode, size and modification time now; hashes of pages with the next metadata
   read, of resources in the background.
4. `redirects.json` becomes `path_history` (`cause: migrated`) and `aliases`, and is renamed to
   `redirects.json.migrated` (kept for a rebuild, never read otherwise).
5. Existing reservations get `item_id` = the hash of their current path, which is the id their
   clients were told. Pending files registered before the upgrade keep that id; only new
   registrations use the `reservationId`.

`activity.db`, the state store and `auth.db` need no migration: they are keyed by path, or store
ids that stay valid.

### Aliases

For every entry of `redirects.json`, the migration resolves the old id with today's algorithm
(`RedirectStore.Resolve`: newest entry first, through the state's uuid or the chain of later
moves) to the item that is there now, and stores `old_id → id` with the entry's uuid and epoch.
An alias whose old id is the id of a live item is kept too: the websocket needs it for a client
that holds the moved document under that id (rule 3 of [references.md](references.md) section 7).

During the transition the backend answers aliases **with the protocol of today**, and only for
them:

- a `hello` with an alias that names no live item, or with a live id and the epoch of an alias's
  lineage: `document-renamed` and `4009`;
- a `404` for an alias: `details.movedTo`; `GET /moved/{id}/` and `GET /moved/?id=…` from the
  aliases.

Both clients follow these today, so the clients' pending work under ids of items moved before the
upgrade is re-keyed as before. New moves never create aliases.

### Pending offline work in the upgrade

| What a client holds | After the backend upgrade |
|---|---|
| a stored copy with unsynced edits under a current id | the id is unchanged: it syncs as before |
| a stored copy under an id of an item moved before the upgrade | alias: `document-renamed` or `GET /moved/`, the client re-keys as today |
| a staged file whose `documents[]` names pages by `id` + `epoch` (both clients) or `uuid` | resolved as today: by id, through an alias, or by the state's uuid |
| a registered file still uploading | its id (hash of the final path) is stored as `item_id`: unchanged |
| a page created offline, not registered yet (clients with `local:` ids, if released by then) | registers normally; the answer's `id` is the `reservationId`, and the old client re-keys `local:` to it as it re-keys to any final id |
| caches by id (Android ObjectBox, web `mkdocseditor-wiki`, image caches, view memory, join links, notification intents) | valid: no id changed |

Old clients and the new backend during the deployment window: a move answer keeps its fields,
with `newId` equal to `oldId`. Both clients skip a re-key to the same id
(`MoveItemUseCase.followWithLocalCopies` filters `oldId != newId`, `FileDocumentStore.move` and
`rekeyStoredCopy` return early), and they never get `document-renamed` or `items-moved` for a new
move. So an old client keeps working, without its move handling ever firing.

## 9. What goes away, what stays

**Backend, in the first phase (B1):**

- `GenerateID`, `IDOfRelPath` and the tree walks of `GetDocument`/`GetSection`/`GetResource`;
- `document-renamed` and `4009` on moves; `items-moved`; the session's id switch in
  `finishSessionLocked`: connections stay open through a move;
- `redirects.json` and the `RedirectStore`: `path_history` and `aliases` replace them;
- `ResolveRedirect` for old paths: the late fix, the reservations and the broken references ask
  `path_history` (section 10, "References");
- the epoch rule of the websocket (rule 3) for anything but aliases.

**Backend, after the transition (B5):** aliases, `GET /moved/` (and the feature `moved-lookup`),
`details.movedTo` on `404`s, the message type `document-renamed` and close code `4009`, the fields
`oldId`, `newId`, `moved[].oldId`/`newId` and `documents[].newDocumentId` of the move answer
(`moved[]` keeps `type`, `id`, `oldPath`, `newPath` for the counts the move dialogs show),
`uuid` and `epoch` in `documents[]` of registrations, the previous-epoch checks of redirects in the
compaction design (PR #153).

**Clients, after B5** (sections 11 and 12): all re-key and redirect code.

**Stays:**

- `path_history` with its uses: the late fix, `movedTo` and `suggestedDestination` in
  `GET /references/broken/` (paths), the reservations' mapping of moved folders and replaced
  files;
- the rename records of reservations and `RenameRetention`, and `PageRetention` tied to it;
- `reservations-changed` on moves (paths change);
- the Automerge state's `uuid` as an internal name of the lineage, and epochs;
- `document-deleted` and `4004`.

## 10. Backend areas

**REST.** Routes keep their shape. Creations answer the new UUID. `GET /document/{id}/` and every
item endpoint look the id up in the tree's id map; an unknown id is `404 not-found` (with
`movedTo` only for aliases, until B5). The move answer: section 8 and 9.

**Document websocket.** The id in the URL names the document for good. A move changes the path of
the session; the server sends the reference edits through sync as before, but no
`document-renamed`, and the connection stays. `hello` handling: a live id connects; an alias gets
`document-renamed` (until B5); an unknown id answers `404` before the websocket upgrade. The `epoch` check is
the normal one ([sync-protocol.md](sync-protocol.md), "Epochs and offline edits"): with stable ids,
a client can hold another epoch only when the server lost the state.

**Events websocket.** No `items-moved`; `tree-changed` carries every move.

**Automerge, epochs, compaction.** Nothing changes in the sync: epochs, the disk base and external
edits work as before. The state store stays indexed by path, with the uuid as file name; it moves
states on API moves (as today) and on external moves (new). `DocumentMeta.itemId` is written for a
rebuild. `uuid` in `initial-content` stays, but clients no longer need it: an id never names
another document. The compaction design (open PR #153) keeps the uuid and changes the epoch; it is
independent of ids. Its "epoch checks accept previous epochs" for redirects shrink to the aliases
and go with B5; previous epochs for sync stay. Either can land first.

**References, the move engine and the late fix.** `TreeLookup` resolves links by path as before;
item refs take the ids from the tree. `moveOnDisk` updates the registry and `path_history` instead
of `redirects.Append`. The late fix (`MovedTarget`): for a broken path `P`, the newest
`path_history` row with `old_path = P`, then the item with that row's `id` in the tree, at its
current path. There is no chain of later moves to follow: the id follows the item through every
later move, also external ones. Reserved paths and the requested paths of rename records still
win over it, as today ([references.md](references.md) section 6, "Late fixes").

**Reservations.** Section 7. `mapMovedFolder` and the replace lookup ask `path_history` for the
folder or file; `DocumentByID` looks the id up directly (an alias with its epoch until B5);
`ID(relPath)` goes in favour of `item_id`.

**MCP.** Tools take a path or an id, as today. The page urls in answers (`/document/<id>`) now
stay valid after moves, so an agent's link to a person does not break when someone renames the
page. `recent_changes` gives the address of a page also after it moved (from the feed's
`item_id`, below). No tool changes.

**QR codes.** Codes resolve by the keys in the front matter, not by id ([qr.md](qr.md)); nothing
changes. Answers carry the stable id of the page.

**activity.db.** Stays keyed by path, because feed audiences are inherited by path prefix and the
feed is history. API moves update it as today; external moves now too (section 5). The feed gets a
column `item_id`: an entry's `documentId` is the item's id as long as the item exists, wherever it
is now, instead of "only if a document exists at `path`". So feed entries and push notifications
open the page also after it moved. Entries from before the upgrade get `item_id` from the item at
their path, if there is one. Pins, seen marks, push subscriptions and the search history need no
change.

**Access requests** (`auth.db`, `document_id` stored unchecked): resolved through the id map (and
an alias until B5) instead of `ResolveRedirect`.

**Metrics.** Ids created by origin, external moves and deletes recognised by rule (inode, content,
folder, restore), registry write errors, aliases served.

## 11. Android

From the survey of `origin/master` (paths as in [offline-resources.md](offline-resources.md)
section 19). The app never parses ids except the literal `root`; ids are used raw as file names
when they match `[A-Za-z0-9_-]{1,100}` and as path segments in `AppStorageManager`, so the new
UUIDs need no change. It does not handle `items-moved`, and never calls `GET /moved/{id}/` (only
the batch form).

**A-ids-1, with or after B2: offline pages and files use the `reservationId` as id.** The app
does not create pages offline on `master` yet (A3 is in progress). A3 is written directly against
stable ids: the page's id is its `reservationId` from the start, no `local:` ids, no
`adoptRegistration` re-key, no back-stack fix (section 7). Staged files: the synthetic
`pending:<reservationId>` entries of `WikiTree.withPending` may keep their prefix, since only the
overlay uses them, or switch to the plain `reservationId` with a flag; the own staged file's
`finalId` is the `reservationId` unless the answer says otherwise (joins). Also: `documents[]` may
keep sending `id` + `epoch`; `epoch` becomes optional.

**A-ids-2, after B5: delete the re-key code** (about 340 lines, 400 lines of tests):
`LocalCopyRedirects` and its wiring in `AppModule`; `followRedirect`/`beforeOpening` in
`DocumentSession` and its environment; `followMoves` in `UploadUnsyncedChanges`;
`MoveItemUseCase.followWithLocalCopies`; `FileDocumentStore.move` and `merge` (keep `keepAside`,
which `reconcileWithStore` uses); `document-renamed`, `CloseCode.RENAMED` and the mutable
`documentId` of `DocumentSyncSession` and `AutomergeDocumentSyncManager`; `StagingListener` and
`StagedUploadStore.onDocumentRenamed`; `FindMovedResourceUseCase` and its use in
`ResourceViewModel`; `getMoved`, `MovedModel`, `MovedListModel`; the split-ratio carry-over in
`CodeEditorViewModel.loadSplitRatio`. Keep `MoveResultModel.moved` (counts in the move dialog) and
`movedTo` of broken references. The comments that say "page ids are path hashes" (seven places)
change.

**What gets better without code:** `insertOrUpdateRoot` no longer drops the cached text and the
saved view of a moved page (`deleteAllExcept` keeps its id); `filesDir/resources/<id>/`, the model
cache and `EditorModeMemory` stay valid across moves; back stacks, `PendingJoin`, notification
intents and join links keep working; `editorOf(documentId)` no longer opens a second editor for a
renamed page.

## 12. Web

From the survey of `origin/master` (paths relative to `src/`). Ids are opaque everywhere (encoded
with `encodeURIComponent`); store keys use `account:<account>:<id>` and cache keys join parts with
spaces, which the id format of section 3 respects.

**W-ids-1, with or after B2: offline pages and files use the `reservationId` as id.** Offline
pages exist only on the work-in-progress branch `feat/offline-pages`; W2 is written against stable
ids as on Android (no `local:` route, no router guard, no `adoptRegistration` re-key through
`followRename`). Staged files may drop the `staged:` prefix in favour of the `reservationId` with
the `pending` flag of the tree index; `ResourceView`'s switch from `staged:<id>` to `finalId`
stays only for joins. Fix on the way: `pageActorChanged` (`sync/uploads.ts`) matches records by
the page id, which today breaks after a rename; with stable ids it is right.

**W-ids-2, after B5: delete the re-key code** (about 350 lines, 350 lines of tests):
`sync/rekey.ts`, `sync/moves.ts` (`followMoves`, `rescueStoredCopies`),
`composables/useMovedRedirect.ts` and its uses in `SectionView`, `ResourceView`, `App.vue` and the
move dialog; in `automergeSession.ts` `onRenamed`, the `renaming` promise, `CLOSE_RENAMED`, the
`'document-renamed'` case and `followRename`, and the `movedTo` exception of
`checkDocumentExists`; `storedId`, `isStoredAs` and `moveTo` in `sync/storedCopy.ts`; the
`renamedTo` logic of `useDocumentSession.ts` and its handler in `DocumentView.vue`; the visit carry
in `useChangesSinceVisit.ts`; `onItemsMoved` and the rescue in `stores/live.ts`; `items-moved` in
`sync/events.ts`; `moveView` in `sync/viewMemory.ts`; the folder re-key in `App.vue`; `getMoved`
and `ApiError.movedTo`; the rename support of `test/fakeSyncServer.ts`. Keep `MovedItem` for the
move answer and `movedTo` of broken references (`ReferencesView.vue`).

No IndexedDB upgrade is needed: no key changes.

## 13. Deployment

1. **B0, B1, B2** ship (B3 and B4 may follow later). From B1 on, ids are stable for every move
   through the server; old clients keep working (section 8).
2. **A-ids-1, W-ids-1** (in practice: A3 and W2, the offline pages, written against stable ids).
3. **Transition:** aliases answer old ids of items moved before the upgrade. It ends when every
   device has synced once with the new backend and both clients run their current release
   (section 15, question 1).
4. **B5** removes aliases and the old protocol. Clients without the re-key code would loop on a
   `document-renamed`, so B5 comes **before** the clients delete it, never after.
5. **A-ids-2, W-ids-2** delete the re-key code.

Do not change `mkdocs.docsPath` in the deployment of B1 (section 8).

## 14. Phases, PRs and tests

| Phase | Repo | PR |
|---|---|---|
| B0 | backend | refactor without behaviour change: tree snapshots with maps by id and path; `DocumentAt`/`SectionAt`/`ResourceAt` replace the `IDOfRelPath` call sites; the late fix, reservations and broken references ask a `PathHistory` interface (still backed by `redirects.json`) for old paths instead of `ResolveRedirect(IDOfRelPath(…))` |
| B1 | backend | `internal/itemids`: `items.db`, the seed (migration and rebuild), ids in the tree build with rule 1 of section 5 only (same path), creations, moves and deletes through the server, `path_history` and `aliases` from `redirects.json`, the old protocol for aliases only, no `document-renamed`/`items-moved` on moves, sessions stay connected, `DocumentMeta.itemId`, metrics, docs (this file, references.md section 7, sync-protocol.md, OpenAPI, AGENTS.md package table) |
| B2 | backend | reservations: `item_id`, the `reservationId` as id with the joins of section 7, `id-exists`, retries of the same reservation, offline-resources.md |
| B3 | backend | external changes: missing rows with the 10-minute grace, rules 3.1 to 3.4, hashes (page metadata cache, background worker), listeners (state store move, loaded sessions, activity, rename records), `External change` feed entries, archiving the state of unloaded deleted documents |
| B4 | backend | feed `item_id` and the backfill |
| B5 | backend | after the transition: remove aliases, `GET /moved/`, `movedTo` on `404`s, `document-renamed`/`4009`, the old fields of the move answer, `uuid`/`epoch` in `documents[]` |
| A-ids-1 | Android | A3 against stable ids; staged files' ids (section 11) |
| A-ids-2 | Android | after B5: delete the re-key code |
| W-ids-1 | web | W2 against stable ids; staged files' ids (section 12) |
| W-ids-2 | web | after B5: delete the re-key code |

B0 to B2 before A-ids-1 and W-ids-1; B5 before A-ids-2 and W-ids-2. B3 and B4 are independent of
the clients.

**Backend tests (e2e in `internal/api` where they cross packages):**

- migration: every item keeps its id of today; `redirects.json` becomes `path_history` and aliases;
  a `hello` with an old id of an item moved before the upgrade gets `document-renamed` to the
  current id; a `hello` with a live id and the epoch of a moved document's lineage is sent to that
  document; `GET /moved/` answers aliases; a hash collision gets a UUID; a pending file keeps its
  id;
- creations answer UUIDs; a move keeps the ids of the item and everything below it; a connected
  test client of a moved page stays connected and receives the reference edits; no
  `items-moved`; the move answer has `newId == oldId`; a deleted id never comes back for an API
  creation at the same path;
- `path_history`: the late fix repairs a link to an old path, also after a second move and after
  an external move; a reserved path still wins; `mapMovedFolder` and replace follow a moved folder
  or file;
- crashes: a row without a file (create), rows at old paths with files at new paths (move,
  matched by inode), rows of removed files (delete); an unreadable database is moved aside and
  rebuilt; an unopenable one stops the start; the rebuild takes ids from state sidecars, done
  reservations and the path hash, without duplicates;
- reservations: a page, folder and file get the `reservationId` as id, also after `-2`; a merged
  folder, the same sha256 and a replace answer the existing id; `id-exists` for a live, missing or
  deleted id and an alias; a repeated registration after a crash reuses its own row;
- external changes: `mv` of a file and of a folder (inode), copy plus delete (content), a copy
  (new id), two copies and a delete (ambiguous), a folder moved by copying (rule 3.3), delete and
  restore (rule 3.4), a move spanning two builds, a move while the server is down, a type change;
  the Automerge state follows an external move and an offline client syncs with the same epoch; a
  loaded session follows; pins and seen marks follow; a feed entry by `External change`;
- feed: `documentId` of an entry after the page moved.

**Client tests:** a page created offline keeps its id through registration (no re-key; route,
stored copy, text cache unchanged), also when it lands at `-2`; a merged folder and a same-sha256
file map `reservationId` to the answer's id; after A-ids-2 and W-ids-2, a page moved by another
client stays open and keeps its local copy, view memory and cached text.

## 15. Open questions

1. **How long is the transition?** Proposal: until both clients have released A-ids-1/W-ids-1 and
   every device was online once with the new backend, at least 30 days. Alternative: Markus makes
   sure every device has synced before the upgrade; then B5 can follow right away and the aliases
   only help bookmarks.
2. **Restore by path (rule 3.4) without a time limit?** A file that appears at the path of an item
   deleted long ago gets the old id back, like the Automerge state today. Proposal: yes, no limit,
   so both stay consistent.
3. **Feed entries for external moves** by `External change`? Proposal: yes; push ignores them.
4. **Offline pages in progress** (Android A3, web `feat/offline-pages`): pause them until B1 and
   B2 are deployed and write them against stable ids (less code, no re-key), or finish them with
   `local:` ids and simplify later? Proposal: pause and rebase.
5. **The 64 MiB limit** for hashing resources (content matching of section 5): larger files moved
   by copying get a new id. Fine for a family wiki?
6. **Front matter ids** are rejected (section 4, "Why not front matter"). Agreed?
