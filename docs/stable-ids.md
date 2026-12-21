# Stable ids

Status: B0, B1 and B2 implemented (section 14 lists where the code differs from this design). Written by the backend design session, with a survey
of the Android and web clients (`origin/master`, December 2026), an independent review, and
Markus's answers to the open questions. Companion designs:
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

## 1. Decisions

By Markus:

1. **Real stable ids.** Random ids, assigned once when an item is created, that survive moves and
   renames.
2. **No backwards compatibility**, as long as updating the backend and all clients together
   works. Nothing of the clients' pending offline work may be lost in the upgrade.
3. **One release train, no transition.** Markus updates all devices and the backend in one go;
   nobody else has to be told or waited for. The old redirect protocol goes in the same train,
   with no aliases for old ids. Before the deploy, every device syncs (section 13).
4. **A file that reappears at a deleted item's path gets the old id back**, with no time limit.
5. **External moves show in the feed** as `External change`.
6. **No ids in front matter.**
7. **Offline pages** (Android A3, web `feat/offline-pages`): each client decides whether to build
   them against stable ids or to adapt them afterwards.

By this design:

8. **Existing items keep the id they have.** The migration writes today's id of every item into
   the registry (section 8). Links by id, bookmarks, join links, the clients' caches and their
   queued offline edits stay valid. New items get a UUID.
9. **The server's registry is the only source of ids.** A SQLite database in the state directory
   maps ids to paths (section 4).
10. **Ids are never reused.** A deleted item's id stays in the registry as a tombstone. The one
    exception is decision 4.
11. **Changes outside the server keep the id where the server can tell for sure** (section 5).
    Otherwise the item gets a new id, which is what happens on every move today. Such changes are
    rare (Markus and the family always use the clients), so this part (B3) has low priority and
    ships after the release train, possibly simplified (section 5, "A simpler B3").
12. **Clients choose ids only through reservations.** The `reservationId` of a page, folder or new
    file becomes its id (section 7).
13. **A move changes no id.** `document-renamed`, close code `4009`, `items-moved`, `GET /moved/`,
    `details.movedTo` on a `404`, the websocket's epoch rule and both clients' re-key code go.
    Open editors stay connected through a move.
14. **The path history of moved items stays.** The late fix, the reservations and the broken
    references need old *paths*, not old ids. `redirects.json` becomes a table of the registry.
15. **The rename records of reservations stay.** They repair link *text* after the server put an
    upload at another path than the client asked for ([offline-resources.md](offline-resources.md)
    section 8). They have nothing to do with ids, so `RenameRetention` stays too.

## 2. Today

**Ids** are `xxhash64` of the absolute server path as a decimal string
(`wiki.TreeManager.GenerateID`), the root section is `root`. About 25 call sites turn a path into
an id and look the item up by it (`IDOfRelPath`); `GetDocument`, `GetSection` and `GetResource`
walk the whole tree.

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
tree (`CreateItemTree`, without `fsLock`, 200 ms after the last event), and a moved file simply
gets the id of its new path. Nothing follows it: the Automerge state stays indexed at the old path
(opening the new path starts a new lineage, and a later file at the old path would take the old
state), pins and seen marks keep the old path, no redirect is recorded.

**The Automerge state** of a document comes back by path: `openSession` calls
`StateStore.RestoreDeleted(path)` unconditionally, so a page deleted through the API and a new page
created at the same path share the old lineage. The state store and `s.sessions` are keyed by
path.

**Storage keyed by path, not id:** `activity.db` (pins, feed, seen marks, feed audiences, QR
codes), the state store, `reservations.db` (ids are computed from paths when answering, also for
files that do not exist yet). Item ids are stored by the clients, in `auth.db` (the
`document_id` of access requests, stored unchecked) and in `reservations.db` (`KeptBoth.ID` of a
replace).

## 3. Ids

| Form | Example | Who makes it |
|---|---|---|
| UUID, canonical lower case (`8-4-4-4-12` hex digits with dashes), version 4 | `0b6e4c1a-…-9f2d` | the server for its own creations, a client as `reservationId` |
| legacy id: decimal, up to 20 digits | `17683270065320168437` | only the migration (section 8); never made again |
| `root` | `root` | the root section, forever |

- The three forms cannot be equal: a UUID has dashes, a legacy id has only digits, `root` is
  neither. Server-made Automerge state uuids (32 hex digits without dashes) are no item ids.
- Clients treat ids as **opaque strings**, with two guarantees both clients rely on: an id is at
  most 64 characters of `[0-9a-z-]` (Android uses ids raw as file names and path segments, web
  joins cache keys with spaces and prefixes store keys with `account:`), and it never starts with
  `local:`, `staged:`, `pending:` or `account:`.
- **Assigned once**: when the server creates the item (REST, MCP, reservations), or when the
  server first sees a file created outside it (section 5).
- **Never changes** while the item exists: moves, renames, edits and a replace of a file keep it,
  also a move into another folder and a move of a folder above it.
- **Never reused**: a deleted id stays a tombstone. Only the same path coming back gets it back
  (decision 4); nothing else ever does.
- **The type is part of the id.** An id names a document, a section or a resource for good. A file
  that changes its kind outside the server (`notes.txt` renamed to `notes.md` on disk) is a new
  item.
- A client never computes an id from a path. Links in pages stay relative paths; clients resolve
  them against the tree and take the id from there, as today.

## 4. The item registry

New package `internal/itemids`, below `internal/wiki` in the package table: `wiki` uses it, it
knows nothing of the tree. It owns `<stateDir>/items.db`, a SQLite database (WAL, like
`activity.db`), and keeps the rows that are not deleted in memory.

```sql
CREATE TABLE items (
	id            TEXT PRIMARY KEY,
	type          TEXT NOT NULL,     -- section, document, resource
	path          TEXT NOT NULL,     -- relative to the docs folder; the last path of a deleted item
	state         TEXT NOT NULL,     -- live, missing, deleted
	origin        TEXT NOT NULL,     -- legacy, server, reservation, external
	account_id    TEXT NOT NULL DEFAULT '',    -- origin reservation: the account that registered it
	dev           INTEGER NOT NULL DEFAULT 0,  -- fingerprint at the last tree build
	inode         INTEGER NOT NULL DEFAULT 0,
	size          INTEGER NOT NULL DEFAULT 0,  -- files
	mtime_ns      INTEGER NOT NULL DEFAULT 0,
	sha256        TEXT NOT NULL DEFAULT '',    -- files, once hashed (below)
	created_at    INTEGER NOT NULL,            -- 0 for legacy items
	missing_since INTEGER NOT NULL DEFAULT 0,
	deleted_at    INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX items_live_path ON items(path) WHERE state = 'live';
CREATE INDEX items_path ON items(path);

-- changes the server makes to the docs folder, written before the disk is touched (below)
CREATE TABLE pending_ops (
	op_id      INTEGER PRIMARY KEY,
	kind       TEXT NOT NULL,     -- create, move, delete
	type       TEXT NOT NULL,
	id         TEXT NOT NULL DEFAULT '',   -- create: the new item's id
	old_path   TEXT NOT NULL DEFAULT '',   -- move, delete
	new_path   TEXT NOT NULL DEFAULT '',   -- create, move
	account_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);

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
```

Only `live` rows hold their path (`items_live_path`). A `missing` row keeps its path as a
candidate for matching, but does not block it: when a server operation, a reservation or a new
item of another type takes the path, the missing row becomes `deleted` at once. Tombstones stay
forever: one small row per deleted item is nothing for a family wiki over decades.
`path_history` only grows, like `redirects.json` today.

### Startup and ids in the tree build

`NewTreeManager` no longer builds the tree in its constructor. `cmd` opens the registry first
(seeding it if needed, section 6, with hints it reads from the state directory: the item ids in
the Automerge sidecars and in `reservations.db`, through small read-only functions of `collab`
and `reservations`), hands it to the tree manager, and only then runs the first build, before the
sync server and the reservations start.

`CreateItemTree` walks the docs folder as today, but builds the tree without ids, collecting
`(path, type, dev, inode, size, mtime)` of every item. Then it calls `Registry.Reconcile`
(section 5), which returns the id of every path, fills them in, and only then sets the section
indexes and swaps the tree in. All under `buildLock`; the registry has its own mutex, the
innermost lock. The lock order is `s.mu` → `fsLock` → session lock → `buildLock` → registry (a
move holds session locks when it rebuilds the tree, `applyMoveLocked`). Nothing takes a session
lock or `s.mu` while holding `buildLock`, and the registry never calls out while holding its
mutex.

Each tree snapshot gets maps by id and by path, so `GetDocument(id)` and friends are lookups
instead of walks, and the `IDOfRelPath` call sites become `DocumentAt(path)`, `SectionAt(path)`,
`ResourceAt(path)`. `GenerateID` and `IDOfRelPath` go in B1 and B2. Until then (B0), the places
that predict the id of a path that does not exist yet keep the hash: the id of a pending file
(`reservations.ID`) and `newId`/`moved[].newId` of the move plan.

The tree change listeners get the external moves and deletes the build found:
`func(oldTree, newTree *Section, changes ExternalChanges)` (section 5).

### Changes through the server

A watcher build can run at any moment while the server changes the docs folder, since it takes
`buildLock` but not `fsLock`. So every change the server makes is announced to the registry
**before** the disk is touched, as a row in `pending_ops`, and `Reconcile` honours it whenever it
runs:

- **Create**: a `create` op with the new id (a new UUID or the `reservationId`) and path,
  written under `fsLock` before the file or folder is created. A build that finds a new entry at
  that path gives it that id and removes the op. If the creation fails, the op is removed. Every
  write of a new item into the docs folder needs one: `CreateDocument`, `CreateSection`,
  `CreateResource`, MCP uploads, folders made for reservations (`mkdir -p`), the completion of a
  file reservation (the part file renamed into place), and `AdoptLocked` and the adoption recovery
  writing a page.
- **Move** (`moveOnDisk`): a `move` op with the old and the new path, before the `rename(2)`. A
  build that finds the old path gone and the new path there moves the rows of the item and of
  everything below it to their new paths, appends one `path_history` row per moved item
  (`cause: move`, the op's account), and removes the op. This is the server's own move: it is
  **not** reported as an external move. Right after the `rename(2)`, before `StateStore.Move`
  and the other steps, the move engine calls `FinishMove(op)`, which does the same if no build did
  yet. This replaces `redirects.Append`. Reserved paths moved along (`reservationRedirects`) get
  `path_history` rows with the reservation's id.
  **Undo:** when a later step fails (`StateStore.Move`, the `mkdocs.yml` write, a reference edit),
  the op may already be applied. So `CancelOp` reverts an applied op (the rows back to their old
  paths, its `path_history` rows deleted) before the undo renames back, and removes an op that was
  not applied. A failure of `FinishMove` itself is undone the same way.
- **Delete**: a `delete` op before the removal. A build that finds the paths gone makes their rows
  `deleted` at once (no grace period, no external delete) and removes the op; `FinishDelete` after
  the removal does the same.
- **Replace** of a file (MCP `upload_resource`, reservations with `mode: replace`): no op; the next
  build updates the fingerprint.

An op lives only as long as its operation: the operation removes it when it returns, whatever the
outcome, so a leftover op can never apply to an unrelated change made outside the server later.
Ops do not expire while the process that wrote them runs: a slow operation (a big upload) stays
the server's until it ends. At startup the first build applies or drops all of them (section 6).

### Fingerprints and hashes

Every build updates `dev`, `inode`, `size` and `mtime_ns` of the rows whose file changed (the walk
already stats every file). A page's inode changes with every write of the server (it writes a
temporary file and renames it), so an edited page costs one row update per flush.

`sha256` is needed to recognise a file that was moved by copying it (section 5). The difficulty is
on the side of the old file: when a move shows up, the old file is gone, so its hash must have been
taken **before**. That is why files are hashed ahead of time, and the only reason the first draft
had a 64 MiB limit: it capped the cost of hashing every resource in advance. That cost is small
(a 1 GB file takes about 2 seconds, once), so the rule is:

- **every file** (pages and resources, no size limit, empty files excepted) is hashed by a
  background worker of `itemids` once per size and modification time, one file at a time, outside
  `buildLock`;
- a stored `sha256` counts only while the row's size and modification time are those it was taken
  for; a changed file has no hash until the worker took it again;
- a **new** file is hashed only when it is a candidate: unmatched, and a missing row of the same
  size has a hash. Candidates are hashed during the build up to 1 GiB per build, so a
  `git checkout` of thousands of files never holds `buildLock` for minutes. The rest are left out
  of that tree: the worker hashes them outside `buildLock` and triggers another build, which
  matches them or gives them new ids (at the latest when their candidates' 10 minutes of section 5
  are over). Such files show up in the tree a few seconds later, but an id once shown never
  changes.

## 5. Changes outside the server

The file watcher only says "something changed"; the registry learns what by comparing the build's
paths with its rows. `Reconcile` runs at every tree build:

1. **Server operations** in `pending_ops` (section 4).
2. **Same path, same type:** the row's id. A `missing` row becomes `live` again. A row whose path
   now holds another type (a folder replaced by a file of the same name) counts as vanished, and
   the entry as new.
3. **Vanished rows** (`live`, but no entry at their path) become `missing` with `missing_since`.
4. **New entries** (no row at their path) are matched with `missing` rows of the same type. A
   match needs exactly one candidate on each side; files first, then folders from the bottom up:
   1. **files: the same `dev`, `inode`, `size` and `mtime_ns`**: a `rename(2)` (`mv`, a file
      manager, Syncthing). A `rename(2)` keeps all four; inode alone is not enough, because ext4
      reuses a freed inode at once, and the server frees one with every page flush. Inode `0` is
      ignored;
   2. **files: the same `size` and `sha256`**, not empty: `cp` plus `rm`, a `git checkout` of a
      pure rename;
   3. **folders: the same `dev` and `inode`, and at least one item inside matched by rule 4.1 or
      4.2 to an item of the missing folder**: a folder `mv`. An empty folder never matches by
      inode;
   4. **folders: every matched item inside the new folder came from the same missing folder**, at
      least one did, and that folder has no other match: a folder moved by copying, or by
      Syncthing, which renames the files into a new folder rather than renaming the folder;
   5. **a `deleted` row of the same type at the same path**: the item came back (`git revert` of a
      delete, an undo, a restore from a backup) and gets its old id, with no time limit (decision
      4). The newest such row wins. The Automerge state comes back with it (section 10).
5. **Remaining new entries** get a new UUID (`origin: external`).
6. **Missing rows** become `deleted` after 10 minutes. Until then they stay candidates: the
   watcher debounces 200 ms, so a large `git checkout` or a slow copy may span several builds. At
   startup, rows that were missing before the server stopped are candidates for the first build,
   so a move done while the server was down is recognised in one go.

Every match of step 4 (except 4.5) that changed a path is an **external move**: the row gets the
new path, `path_history` a row with `cause: external`. A row that turns `deleted` in step 6 is an
**external delete**. Both reach the listeners through `ExternalChanges`, in order, through a queue
that is never coalesced (the tree worker of the sync server coalesces builds, so a flag would lose
changes). The listeners do what an API move or delete does, minus the link rewrite:

- the sync server updates the path of the document's Automerge state and of a loaded session,
  whose connections stay open; an external delete archives the state, also of an unloaded
  document (today only loaded ones are archived). Section 10, "Automerge", says how this avoids
  races with sessions keyed by path;
- the activity store moves pins, seen marks and feed audiences (`MovePins`, `MoveSeen`,
  `RecordItemMove`) and records a `moved` feed entry by `External change` (decision 5; push ignores
  server-only entries already, [push.md](push.md)); pins stay on a delete, as today ("when the file
  comes back, the pin shows again");
- the reservations update rename records whose page moved (as `PageMoved`).

Links in other pages are **not rewritten** after an external move: the server did not make the
move, and the tool that did (git) may have changed the links itself. Broken links show up in
`GET /references/broken/` with `movedTo` (from `path_history`), and the late fix repairs links
that offline clients bring to the old path.

| Case | Result |
|---|---|
| `mv a.md b.md` on disk | rule 4.1: same id |
| `mv` of a folder with files | rules 4.1 and 4.3: same ids |
| Syncthing applies a rename from another machine | files by rule 4.1, a folder by rule 4.4 |
| `git checkout`/`git pull` with a pure rename | rule 4.2: same id |
| rename and edit in one external step (git's "similar" renames) | new id; the old one is deleted after 10 minutes |
| `rm b.md`, then any new file within 10 minutes that got b's inode | no match: size and modification time differ (rule 4.1) |
| `cp a.md b.md` | `a.md` keeps its id, `b.md` gets a new one (only missing rows are candidates) |
| `cp a b; rm a` | rule 4.2: `b` gets the id of `a`, if no other new file has that content |
| `cp a b; cp a c; rm a` | ambiguous: `b` and `c` get new ids, the id of `a` is deleted |
| a file deleted and recreated at the same path | step 2 (missing row) or rule 4.5 (deleted row): same id |
| a page deleted through the API, a new page created through the API at that path | new id, and a new lineage (section 10): a creation through the server always makes a new item |
| `x.txt` renamed to `x.md` on disk | a new document; the resource's id is deleted |
| an empty folder renamed by git | new id |

**A simpler B3.** Changes outside the clients are unlikely in this wiki, so B3 may ship in a
reduced form: rules 4.2 (the same content) and 4.5 (restore by path) only, without inodes and
without folder matching (4.1, 4.3, 4.4). A file moved on disk then keeps its id when its content
is unchanged; a moved folder and the items in it get new ids. Everything else of this section
(missing rows, the grace period, the listeners, sessions keyed by item id) stays the same. Until
B3 ships at all, steps 1 to 3, 5 and 6 and rule 4.5 of B1 apply: a move on disk gives new ids, as
today.

**Loaded documents.** Today `CheckDisk` closes an open document whose file vanished with
`document-deleted` (`4004`). A move recognised in the same build reaches the sync server as a move
before `CheckDisk` looks at the session, so the session takes the new path and its connections
stay. A file whose new path only appears in a later build is closed as deleted; when the later
build matches it, the item keeps its id and its Automerge state comes back from
`documents/deleted/` at the new path. A client that got `document-deleted` keeps its copy, as the
protocol requires, and can open the page under the same id again; with the same epoch its edits
merge. This needs a move that spans two builds while someone has the page open, and loses
nothing.

## 6. Crash consistency, startup and a lost registry

- **Server operations** write their `pending_ops` row before touching the disk (section 4). At
  startup, the first build applies every op whose effect is on disk (the new path exists, the old
  one is gone) and drops the others. So a crash between the `rename(2)` and the registry update
  keeps the ids, without relying on inodes.
- **The rest of a move after a crash.** The state store, the reservations and the rename records
  are keyed by path and move after the registry. So after applying the ops at startup, the sync
  server lines the Automerge sidecars up with the registry: a sidecar whose `itemId` is live at
  another path moves there (`StateStore.Move`). A `move` op also records the reservations to move
  and the pages whose rename records need `PageMoved`; the startup runs `reservations.Move` and
  `PageMoved` again for an op it applies (both are idempotent for the same old and new path).
  `mkdocs.yml` and the reference edits are not repaired: they are text, and broken links show up
  in `GET /references/broken/`, as after any interrupted move today.
- **A failing write** of the registry (disk full) during a build: the build still swaps the tree
  in with the ids it computed, logs the error, counts it in a metric, and writes the rows again at
  the next build. Ids of new items exist only in memory until then.
- **Startup:** the first build reconciles the registry with the disk, as every build does.
- **`items.db` cannot be opened or read:** the server refuses to start. It never rebuilds on its
  own, because a rebuild changes the ids of items without an Automerge state that moved since the
  upgrade. The admin restores the file from a backup or starts once with `--rebuild-item-ids`.
- **`items.db` is missing:** on the first start of the new backend that is the migration
  (section 8), which writes the marker `<stateDir>/items.migrated`. A missing `items.db` next to
  that marker is a lost registry: the server refuses to start, as above.

**Rebuild** (`--rebuild-item-ids`; the migration runs the same code):

1. documents with an Automerge state: the id in the state's sidecar (`DocumentMeta.itemId`,
   section 10);
2. done reservations whose final path still holds the item: their `item_id` (`reservations.db`);
3. everything else: today's hash of the current absolute path. Items that did not move since the
   upgrade get their id back;
4. an id already taken in steps 1 to 3: a new UUID;
5. `path_history` from `redirects.json.migrated`, which the migration keeps.

What is lost: ids of items without an Automerge state that moved or were created since the
upgrade, and the tombstones. Clients then see unknown ids and keep their local copies (the rule of
today for a `404`). Lost tombstones do not open a door: a client can claim an id only through a
reservation (section 7). `items.db` belongs to the state directory and is backed up with it
(`sqlite3 .backup`, like `auth.db`).

## 7. Ids chosen by clients: reservations

**The `reservationId` becomes the id** of the item a registration creates: a page, a folder or a
new file ([offline-resources.md](offline-resources.md) section 5). A page that lands at `-2`, a
file renamed at completion and an item moved later keep it. The id is known from the registration
on, also while a file is still uploading (`GET /resource/{id}/…` answers `404` until it is done).

**Except where the registration joins an item that is there:**

| Registration | `id` of the answer |
|---|---|
| a folder whose path is an existing folder (the folders merge) | the existing folder's id |
| a file whose path holds a file with the same sha256 (`done` at once) | the existing file's id |
| a replace whose base matches, or whose new version is there already | the replaced file's id |
| a replace that kept both, or recreated a deleted file | the `reservationId` (a new file) |

Clients map `reservationId` → `id` only for these joins. Pages and files name folders by path, so
a merged folder needs no re-key of anything inside it.

**Validation.** The `reservationId` is a canonical UUID already. New: a new registration (not a
repeated one of a stored reservation) is decided by the registry row of its id, not by the
reservations table. A **live** row of the same type whose origin is a reservation **of the same
account** (`account_id`) is the item of an earlier try whose answer was lost (a crash between
writing the item and storing the registration, or a pruned reservation): the registration joins
it, `done` at the row's current path with that id, and creates nothing. A file is joined only
when the file there has the registered sha256; other bytes answer `changed` (not stored), so a
new version under an old id is never lost. Any other row (live, missing or deleted) answers
`id-exists`, and a registry that cannot be read answers `internal`. For pages the adoption recovery (`RecoverAdoptionLocked`,
through the adopted state's `adoptedBy`) answers the retry first; a registry row after it is
always `id-exists`. The completion of a file checks the registry the same way before it writes, also the copy of
a replace that keeps both and a recreated file. `id-exists` replaces `uuid-exists` (a state uuid with that value, active or
deleted, counts as well). The other rules stay: `foreign-reservation` for another account's
`reservationId`, the repeated registration of the same account answered from the reservation or
the adopted state.

**Hijacking** a deleted item's id is impossible, since tombstones stay and the account must match.
Claiming an id someone else is about to use is `foreign-reservation`: `GET /reservations/` shows
the `reservationId` of pending files, but the reservations table holds them. A random UUID that
collides with another device's unregistered item is out of reach (122 random bits).

**Retries after a crash.** A row of origin `reservation` may be written again by its own
reservation, whatever its state: a page whose file the adoption recovery writes again
([offline-resources.md](offline-resources.md) section 7), a file whose last chunk comes again
after a crash. The reservations package decides whether the retry may happen (its `page-deleted`
rule for pages deleted since stays); the registry only refuses an id that belongs to something
else.

**Storage.** `reservations.db` gets a column `item_id`. Answers, `GET /reservations/` and the
completion take the id from there instead of hashing the path. A folder move takes pending files
along: their paths change, their ids do not; `reservations-changed` is still sent, because clients
resolve links by path. `KeptBoth.ID` holds an item id, which stays valid.

**Pages created offline** get the id `reservationId` on the client from the start:

- the client stores the copy under that id, with the placeholder epoch `local:<reservationId>` as
  the marker "not registered yet" (no websocket, no text upload, never sent in `hello`), as in
  [offline-resources.md](offline-resources.md) section 7;
- after `done` it writes `epoch` and `serverHeads` from the answer into the copy, or through the
  open session, and connects. The route, the back stack, the stored copy, the text cache, the view
  memory and the editor all keep the id;
- the "serverHeads unusable" rebase branch and the rule "the answer is stored first" stay; the
  `local:` → final id map and the router guard for `local:` routes go;
- **one re-key stays, local only:** a page answered `page-deleted`, `id-exists` or `changed` must
  register again with a new `reservationId`, so its id changes. The page has never been on the
  server under the new id, and the old one was never connected, so the client moves its stored
  copy, text cache, view memory and route from the old to the new id itself, before it registers
  again. Only pages with the placeholder epoch may be re-keyed this way.

**Files** the client staged use the `reservationId` as their id in the client's tree overlay
(web `staged:<reservationId>` and Android's own staged entries can become the plain id with a
flag); the uploader's caches need no re-key at completion, except for the joins above.

**`documents[]`** of a registration names a page by `id`, which is now stable. `uuid` and `epoch`
go from the request; the server ignores them, so old clients that still send them keep working.

## 8. Migration

The first start of the new backend finds no `items.db` and seeds it (the rebuild of section 6):

1. Every item in the tree gets its id of today: the hash of its absolute path, `root` for the
   root. So **`mkdocs.docsPath` must not change in the same deployment**, or every id changes.
2. A hash collision between two existing items (never seen, but possible) gives the second one,
   by path, a new UUID, logged.
3. Fingerprints: inode, size and modification time now, hashes in the background.
4. `redirects.json` becomes `path_history` (`cause: migrated`): each entry's item is resolved with
   today's algorithm (`RedirectStore.Resolve`: newest entry first, through the state's uuid or the
   chain of later moves). An entry whose item no longer exists is dropped: the late fix only
   repairs links to items that exist. The file is renamed to `redirects.json.migrated`, kept for
   a rebuild and never read otherwise.
5. Every Automerge sidecar, active and deleted, gets `itemId`:
   - an active state: the id of the document at its path (a state whose path holds no document
     gets no `itemId` and is archived by the first build);
   - a deleted state whose path holds a live document without an active state: that document's id,
     so the state still comes back when the page is opened, as today;
   - a deleted state whose path holds a live document with its own active state: no `itemId`. It
     can never come back, since it belongs to an earlier item;
   - a deleted state at a free path: a tombstone row with the hash of its path, and that id. If
     two deleted states share a free path, the newest gets the hash, the others fresh UUIDs.
6. Existing reservations get `item_id`: a done one the id of the item at its path (the hash of
   its path, which its client was told), a pending file its `reservationId`, the id it gets at
   completion.

`activity.db` and `auth.db` need no migration: they are keyed by path, or store ids that stay
valid. There are **no aliases**: old ids of items moved before the upgrade answer `404` from then
on (decision 3). Section 13 says what has to be true before the deploy, so that no client holds
such an id with unsynced work.

Old clients and the new backend, in the minutes between the backend and the client updates: a
move answer keeps its fields, with `newId` equal to `oldId`, and both clients skip a re-key to the
same id (Android `MoveItemUseCase.followWithLocalCopies` filters `oldId != newId`,
`FileDocumentStore.move` returns early; web `rekeyStoredCopy` returns early, `App.vue` re-keys
expanded folders only for a changed id). They never get `document-renamed` or `items-moved`. So an
old client keeps working; its move handling just never fires.

## 9. What goes away, what stays

**Backend:**

- `GenerateID`, `IDOfRelPath` and the tree walks of `GetDocument`/`GetSection`/`GetResource`;
- `document-renamed` and close code `4009`, `items-moved`, the session's id switch in
  `finishSessionLocked`: connections stay open through a move;
- `redirects.json` and the `RedirectStore`, `ResolveRedirect`, `documentRedirect` and the epoch
  rule of the websocket;
- `GET /moved/{id}/`, `GET /moved/?id=…` and the feature `moved-lookup`; `details.movedTo` on
  `404`s;
- in the move answer, `oldId`, `newId`, `moved[].oldId`/`newId` and `documents[].newDocumentId`
  are equal to the current ids for now (old clients read them, section 8) and are removed in B5,
  after the client updates. `moved[]` keeps `type`, `id`, `oldPath`, `newPath`, for the counts
  the move dialogs show;
- `uuid` and `epoch` in `documents[]` of registrations, `uuid-exists` (now `id-exists`);
- the previous-epoch checks for redirects in the compaction design (PR #153).

**Clients:** all re-key and redirect code (sections 11 and 12).

**Stays:**

- `path_history` with its uses: the late fix, `movedTo` and `suggestedDestination` in
  `GET /references/broken/` (paths), the reservations' mapping of moved folders and replaced
  files;
- the rename records of reservations and `RenameRetention`, and `PageRetention` tied to it;
- `reservations-changed` on moves (paths change);
- the Automerge state's `uuid` and epochs;
- `document-deleted` and `4004`.

## 10. Backend areas

**REST.** Routes keep their shape. Creations answer the new UUID. `GET /document/{id}/` and every
item endpoint look the id up in the tree's id map; an unknown id is `404 not-found`.

**Document websocket.** The id in the URL names the document for good. A move changes the path of
the session; the server sends the reference edits through sync as before, but no
`document-renamed`, and the connection stays. An unknown id answers `404` before the websocket
upgrade. The `epoch` check is the normal one ([sync-protocol.md](sync-protocol.md), "Epochs and
offline edits"): with stable ids, a client can hold another epoch only when the server lost the
state.

**Events websocket.** No `items-moved`; `tree-changed` carries every move.

**Automerge, epochs, compaction.** The sync does not change: epochs, the disk base and external
edits work as before.

- `DocumentMeta` gets `itemId`, written with every sidecar write and set by `StateStore.Move` and
  `Archive`; the migration backfills it (section 8). State files keep the uuid as their name;
  epochs and the compaction archives of PR #153 stay keyed by the uuid. `itemId` links a state to
  its item.
- **A state only for the same item:** `openSession` restores a deleted state only when its
  `itemId` is the id of the item being opened, and `StateStore.deleted` holds every deleted state
  of a path, not only the newest. It checks the **active** state at the path too: one with another
  `itemId` (left behind by a page moved outside the server while it was not loaded, before B3) is
  archived, and the page starts fresh. When a missing row becomes a tombstone, its state is
  archived as well. So a page deleted and created again through the API starts a new lineage, and
  a file that came back by rule 4.5 gets its old lineage.
- **External moves (B3):** `s.sessions` and the state store's index are keyed by item id, the path
  becomes an attribute. A `hello` for a document whose file moved externally finds the existing
  session by id, so no second session at the new path starts a new lineage; a swap
  (`mv a b; mv c a`) changes two attributes instead of overwriting an index entry. The
  `ExternalChanges` queue is applied by the tree worker before `CheckDisk`, and a session's flush
  looks up the current path of its item in the registry before it writes, so it never writes a
  moved page back to its old path.
- `uuid` in `initial-content` stays, but clients no longer need it: an id never names another
  document.
- The compaction design (open PR #153) keeps the uuid and changes the epoch; it is independent of
  ids. Its "epoch checks accept previous epochs" for redirects go, previous epochs for sync stay.
  Either can land first.

**References, the move engine and the late fix.** `TreeLookup` resolves links by path as before;
item refs take the ids from the tree. `moveOnDisk` writes the `move` op and finishes it instead of
`redirects.Append`. The late fix (`MovedTarget`): for a broken path `P`, the newest `path_history`
row with `old_path = P`, then the item with that row's `id` in the tree, at its current path. There
is no chain of later moves to follow: the id follows the item through every later move, also
external ones. Reserved paths and the requested paths of rename records still win over it, as
today ([references.md](references.md) section 6, "Late fixes").

**Reservations.** Section 7. `mapMovedFolder` and the replace lookup ask `path_history` for the
folder or file; `DocumentByID` looks the id up directly; `ID(relPath)` goes in favour of
`item_id`.

**MCP.** Tools take a path or an id, as today. The page urls in answers (`/document/<id>`) now stay
valid after moves, so an agent's link to a person does not break when someone renames the page.
`recent_changes` gives the address of a page also after it moved (from the feed's `item_id`,
below). No tool changes.

**QR codes.** Codes resolve by the keys in the front matter, not by id ([qr.md](qr.md)); nothing
changes. Answers carry the stable id of the page.

**activity.db.** Stays keyed by path, because feed audiences are inherited by path prefix and the
feed is history. API moves update it as today; external moves now too (section 5). The feed gets a
column `item_id`: an entry's `documentId` is the item's id as long as the item exists, wherever it
is now, instead of "only if a document exists at `path`". So feed entries and push notifications
open the page also after it moved. Entries from before the upgrade get `item_id` from the item at
their path, only if that item's `created_at` is not after the entry (legacy items have 0). Pins,
seen marks, push subscriptions and the search history need no change.

**Access requests** (`auth.db`, `document_id` stored unchecked): resolved through the id map
instead of `ResolveRedirect`.

**Metrics.** Ids created by origin, external moves and deletes by rule, candidates not hashed
because of the per-build limit, registry write errors.

## 11. Android

From the survey of `origin/master` (paths as in [offline-resources.md](offline-resources.md)
section 19). The app never parses ids except the literal `root`; ids are used raw as file names
when they match `[A-Za-z0-9_-]{1,100}` and as path segments in `AppStorageManager`, so the new
UUIDs need no change. It does not handle `items-moved`, and never calls `GET /moved/{id}/` (only
the batch form).

**A-ids, in the release train right after the backend: delete the re-key code** (about 340 lines,
400 lines of tests): `LocalCopyRedirects` and its wiring in `AppModule`;
`followRedirect`/`beforeOpening` in `DocumentSession` and its environment; `followMoves` in
`UploadUnsyncedChanges`; `MoveItemUseCase.followWithLocalCopies`; `FileDocumentStore.move` and
`merge` (keep `keepAside`, which `reconcileWithStore` uses); `document-renamed`,
`CloseCode.RENAMED` and the mutable `documentId` of `DocumentSyncSession` and
`AutomergeDocumentSyncManager`; `StagingListener` and `StagedUploadStore.onDocumentRenamed`;
`FindMovedResourceUseCase` and its use in `ResourceViewModel`; `getMoved`, `MovedModel`,
`MovedListModel`; the split-ratio carry-over in `CodeEditorViewModel.loadSplitRatio`. Keep
`MoveResultModel.moved` (counts in the move dialog) and `movedTo` of broken references. The
comments that say "page ids are path hashes" (seven places) change. `documents[]` of a
registration sends `id` and `actorId`, no `epoch`.

**Offline pages (A3):** the Android session decides whether to write them against stable ids
(section 7: the page's id is its `reservationId`, no `local:` ids, no `adoptRegistration` re-key,
only the local re-key of a page that must register again) or to adapt them later. Staged files:
the own staged file's `finalId` is its `reservationId` unless the answer says otherwise (joins);
the synthetic `pending:<reservationId>` entries of `WikiTree.withPending` may keep their prefix,
since only the overlay uses them.

**What gets better without code:** `insertOrUpdateRoot` no longer drops the cached text and the
saved view of a moved page; `filesDir/resources/<id>/`, the model cache and `EditorModeMemory`
stay valid across moves; back stacks, `PendingJoin`, notification intents and join links keep
working; `editorOf(documentId)` no longer opens a second editor for a renamed page.

## 12. Web

From the survey of `origin/master` (paths relative to `src/`). Ids are opaque everywhere (encoded
with `encodeURIComponent`); store keys use `account:<account>:<id>` and cache keys join parts with
spaces, which the id format of section 3 respects. No IndexedDB upgrade is needed: no key changes.

**W-ids, in the release train right after the backend: delete the re-key code** (about 350 lines,
350 lines of tests): `sync/rekey.ts`, `sync/moves.ts` (`followMoves`, `rescueStoredCopies`),
`composables/useMovedRedirect.ts` and its uses in `SectionView`, `ResourceView`, `App.vue` and the
move dialog; in `automergeSession.ts` `onRenamed`, the `renaming` promise, `CLOSE_RENAMED`, the
`'document-renamed'` case and `followRename`, and the `movedTo` exception of
`checkDocumentExists`; `storedId`, `isStoredAs` and `moveTo` in `sync/storedCopy.ts`; the
`renamedTo` logic of `useDocumentSession.ts` and its handler in `DocumentView.vue`; the visit carry
in `useChangesSinceVisit.ts`; `onItemsMoved` and the rescue in `stores/live.ts`; `items-moved` in
`sync/events.ts`; `moveView` in `sync/viewMemory.ts`; the folder re-key in `App.vue`; `getMoved`
and `ApiError.movedTo`; the rename support of `test/fakeSyncServer.ts`. Keep `MovedItem` for the
move answer and `movedTo` of broken references (`ReferencesView.vue`). `documents[]` sends `id`
and `actorId`, no `epoch`. `pageActorChanged` (`sync/uploads.ts`), which matches records by page id
and breaks after a rename today, is right from then on.

**Offline pages (W2, `feat/offline-pages`, paused in its id-dependent part):** the web session
decides, as on Android. Staged files may drop the `staged:` prefix in favour of the
`reservationId` with the `pending` flag of the tree index; `ResourceView`'s switch from
`staged:<id>` to `finalId` stays only for joins.

## 13. Deployment

One release train (decision 3). The backend ships first, the clients right after it.

**Before the deploy** (Markus):

1. Every device and browser with the app is online on the old version and has synced: no page with
   unsynced changes (Android: the unsynced badge; web: the offline indicator of each browser
   profile), no staged or uploading file (Android uploads screen, web transfers panel), and
   `GET /reservations/` lists nothing pending. A copy stored under an id that changed before the
   upgrade would otherwise get `404` afterwards: the client keeps it, but it no longer syncs and
   must be copied out by hand.
2. No moves or renames between that sync and the deploy, unless every device is online then (an
   online client follows a move live).
3. `mkdocs.docsPath` stays the same in this deployment (section 8).
4. A backup of the state directory.

**Order:**

1. The backend with B0 to B2. It migrates at its first start (section 8). Old clients keep
   working (section 8). B3 (low priority) and B4 follow after the train, in any order.
2. Web (W-ids) and Android (A-ids), right after. Clients without the re-key code expect a backend
   that sends no `document-renamed`, so they must never run against the old backend.
3. B5 (the old fields of the move answer) once both clients are updated.

**No rollback.** After the migration, the old backend cannot run on the state directory again
(it does not know `items.db`, the renamed `redirects.json` or the new ids). Going back means
restoring the backup of step 4 and the old backend together, which loses everything changed since
the deploy. Updated clients must never meet the old backend.

## 14. Phases, PRs and tests

| Phase | Repo | PR |
|---|---|---|
| B0 | backend | refactor without behaviour change: tree snapshots with maps by id and path; `DocumentAt`/`SectionAt`/`ResourceAt` replace the `IDOfRelPath` call sites; the late fix, reservations and broken references ask a `PathHistory` interface (still backed by `redirects.json`) for old paths instead of `ResolveRedirect(IDOfRelPath(…))`; `NewTreeManager` without a build in the constructor |
| B1 | backend | `internal/itemids`: `items.db`, `pending_ops`, the seed (migration and `--rebuild-item-ids`, the startup refusal), ids in the tree build with steps 1 to 3, 5 and 6 and rule 4.5 of section 5 (server operations, same path, missing with the grace period, restore by path), `path_history` from `redirects.json`, `DocumentMeta.itemId` with the backfill, restore of a deleted state only for the same item; the old redirect protocol removed (`document-renamed`, `4009`, `items-moved`, `GET /moved/`, `movedTo`, the epoch rule), sessions stay connected through a move; metrics; docs (this file, references.md section 7, sync-protocol.md, OpenAPI, `internal/itemids` in the package table of AGENTS.md) |
| B2 | backend | reservations: `item_id`, the `reservationId` as id with the joins of section 7, `id-exists` with the account check, retries of the same reservation, `documents[]` by `id`, offline-resources.md. **Deployed together with B1**: B1 alone would give pending uploads, whose clients were told `hash(final path)`, another id at completion |
| B3 | backend | low priority, after the release train, possibly in the simpler form of section 5: external changes: rules 4.1 to 4.4, the hash worker and candidate hashing, sessions and the state index keyed by item id, the `ExternalChanges` queue, the flush's path lookup, listeners (state, sessions, activity, rename records), `External change` feed entries, archiving the state of unloaded deleted documents |
| B4 | backend | feed `item_id` and the backfill |
| B5 | backend | after the client updates: remove `oldId`, `newId`, `moved[].oldId`/`newId`, `documents[].newDocumentId` from the move answer |
| A-ids | Android | delete the re-key code; `documents[]` without `epoch` (section 11) |
| W-ids | web | delete the re-key code; `documents[]` without `epoch` (section 12) |

Offline pages and staged-file ids against stable ids (A3, W2) are up to each client (decision 7).

**Backend tests (e2e in `internal/api` where they cross packages):**

- migration: every item keeps its id of today; `redirects.json` becomes `path_history` (entries
  of deleted items dropped); every sidecar gets `itemId`; a hash collision gets a UUID; a pending
  file keeps its id; an old id of an item moved before the upgrade answers `404`;
- startup: an unreadable `items.db` and a missing one next to `items.migrated` stop the start;
  `--rebuild-item-ids` takes ids from state sidecars, done reservations and the path hash, without
  duplicates; `NewTreeManager` builds only after the registry is open;
- creations answer UUIDs; a move keeps the ids of the item and everything below it; a connected
  test client of a moved page stays connected and receives the reference edits; no `items-moved`
  and no `document-renamed`; the move answer has `newId == oldId`; a deleted id never comes back
  for an API creation at the same path, and that page gets a new lineage;
- `pending_ops`: a watcher build during a move (between the `rename(2)` and `FinishMove`, forced
  in the test) keeps the ids, writes no external move and no feed entry; the same for a delete and
  a create (also a reservation completion and an adoption); a move that fails after a build
  applied its op keeps the ids at the old paths (`CancelOp` reverts it); a crash after the
  `rename(2)` (the op applied at startup, the sidecars, reservations and rename records lined up)
  and before it (the op dropped); a leftover op does not apply to a later external change;
- states: an API create at a path whose active state has another `itemId` starts a new lineage;
  the migration gives no live id to a second row;
- a missing row does not block its path: a type change, an API create or move and a reservation
  into it succeed and tombstone the row;
- `path_history`: the late fix repairs a link to an old path, also after a second move and after
  an external move; a reserved path still wins; `mapMovedFolder` and replace follow a moved folder
  or file;
- reservations: a page, folder and file get the `reservationId` as id, also after `-2`; a merged
  folder, the same sha256 and a replace answer the existing id; `id-exists` for a live, missing or
  deleted id and for another account's reservation row; a retry of the same account joins its
  live item at the current path after a crash, after a prune and after the item moved, and gets
  `id-exists` after it was deleted; a repeated registration after a crash reuses its own row;
  a page id that is no item id is `invalid-document`;
- external changes: `mv` of a file and of a folder; a deleted file whose inode is reused by a new
  file within 10 minutes does not match; an empty folder renamed; copy plus delete (content), a
  copy (new id), two copies and a delete (ambiguous), Syncthing-style file renames into a new
  folder (rule 4.4), delete and restore (rule 4.5), a move spanning two builds, a move while the
  server is down, a type change, a swap `mv a b; mv c a`; candidates above the per-build hash
  limit; the Automerge state follows an external move and an offline client syncs with the same
  epoch; a `hello` between the build and the tree worker finds the existing session; a flush after
  an external move writes the new path; pins and seen marks follow; a feed entry by
  `External change`;
- feed: `documentId` of an entry after the page moved; the backfill skips items created after the
  entry.

**Client tests:** a page moved by another client stays open and keeps its local copy, view memory
and cached text; a move answer with `newId == oldId` changes nothing; registrations send
`documents[]` without `epoch`. With offline pages against stable ids: a page keeps its id through
registration, also at `-2`; a merged folder and a same-sha256 file map `reservationId` to the
answer's id; a page answered `page-deleted` is re-keyed locally and registers again.

### Where the implementation differs

- `pending_ops` has three more columns: `origin` (of a create), `applied` (the effect is in the
  rows, so the start reverts it when it is not on disk) and `made_row` (the create made a new row,
  which a revert turns into a tombstone; a create that took over a known id leaves it to the
  build). `applied` and `made_row` are written in the same transaction as the rows, and the start
  applies an op that is on disk again whatever its flag says. `op_id` is `AUTOINCREMENT`, so an
  id is never reused. `path_history` has `op_id`, so a cancelled move deletes exactly its rows.
- Ops do not expire while their process runs (section 4); only the start drops leftovers.
- The migration archives active states without a page at their path before the seed, so they
  become tombstones (section 8 step 5); `openSession` treats a state without `itemId` as another
  item's.
- A move op stores no reservation and page lists. The first build after the start recomputes them
  from the op's paths and lines up the reservations and rename records the same way a live move
  does.
- The fingerprint columns (`dev`, `inode`, `size`, `mtime_ns`) and `sha256` of `items` stay 0 and
  empty until B3, the only phase that reads them.
- A document whose missing row becomes a tombstone keeps its Automerge state in the active
  directory until the next access; archiving unloaded states comes with B3.
- `MovedFrom` of a path tries older history rows when the item of the newest row is gone.
- The seed writes `items.migrated` only after every sidecar has its `itemId`, so a crash during
  the seed seeds again at the next start.
- In B1, `--rebuild-item-ids` passes no reservation hints: the items of done reservations get the
  ids of their paths. B2 reads them from `reservations.db`.
- `BeginCreate` refuses an id the registry has or had (`ErrIDExists`): an id is created once, so
  a create never takes over or brings back another row, and a cancelled create only tombstones
  the row it made.
- A failed move is undone (registry and rename back) under the build lock, so no build sees the
  items at their new paths without the op.
- `documents[]` entries need `id`, a canonical UUID or a decimal legacy id: an entry without one
  (older clients named a page created offline by `uuid`) or with any other value is
  `invalid-document` with `field: documents[i].id`, and nothing is stored. The fields `uuid` and
  `epoch` are gone; a client that still sends them has them ignored like any unknown field.
- A new registration is decided by the registry row of its id (section 7): a live item of the
  same type and account that a reservation created is joined at its current path, also after the
  reservation was pruned, so a retry after a lost answer never gets `id-exists`.
- Reservations stored before B2 get their `item_id` at the first start: a pending file its
  `reservationId`, a done item the id at its path.
- `--rebuild-item-ids` reads the done reservations of files and folders from `reservations.db`;
  pages take their ids from their state sidecars.
