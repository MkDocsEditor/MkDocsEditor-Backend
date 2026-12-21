# MkDocsEditor sync protocol and architecture

This document is the contract between the backend and the clients (web, Android) for
realtime collaborative editing. It covers authentication, the document websocket
(Automerge sync, presence, authorship), revision history, and how the backend stores
documents and commits them to git.

Status: **version 1**. Implemented: authentication, roles, the document websocket,
presence, authorship, persistence, external changes, readers, rename and delete, git
integration, revision history and the events websocket. The REST API reference is
[`openapi-description.yaml`](../openapi-description.yaml). Where the two disagree on a
REST endpoint, the OpenAPI file wins. For the websocket protocol, this document wins.

**Paths.** The backend serves every route under the fixed prefix `/api`: `/api/server-info/`,
`/api/auth/…`, `/api/document/{id}/ws/`, `/api/events/ws/`. Other paths answer 404, so the
web client and the API can share one host. The paths in these documents and
in the OpenAPI file are written without the prefix. `backendUrl` (connect links, `GET
/server-info/`) includes it, for example `https://wiki.markusressel.de/api`, and clients
append the paths to it.

Target feature set (modelled on CodiMD):

- realtime co-editing of one markdown file by several users
- cursors and selections of the other users, with their names and colours
- a list of the users currently in a document
- per-user authorship ("who wrote what")
- revision history with diff and restore
- roles: admin, editor, reader

## Guarantee: edits are never lost

Edits must never be lost. That includes edits made offline, edits made while the server
restarts, and edits that race with external changes on disk. This is the reason for
using Automerge. Every part of this design follows from it:

- The server never truncates or resets the Automerge history of a document in place. It
  starts a new epoch when its saved state is gone, and when the history has grown so large
  that loading it gets slow ([History size and compaction](#history-size-and-compaction)).
  After a compaction it keeps the old epoch for six months and merges changes made
  against it precisely. After a lost state, or once the old epoch is gone, the client
  re-applies its unsynced edits as a text diff (see [Epochs](#epochs-and-offline-edits)).
- The server never writes a file, and never commits one, without first merging the
  file's current disk content into the document (see [Disk writes](#disk-writes)).
- Clients persist their document and the heads the server is known to have, so they
  can merge offline edits after any reconnect, even into a new epoch.

An integration test in CI checks this. Client A loads a document and goes offline, then
edits. Meanwhile client B edits, the server restarts, and the file changes on disk. When
A reconnects, all three edits must be present on A, on B, in the server document and on
disk.

## 1. Versions

| Component | Library | Automerge core |
|---|---|---|
| Backend | `github.com/automerge/automerge-go` v0.0.0-20241030180337-6fb4f2d08244 (latest, no tagged release), patched in `third_party/automerge-go` | automerge-rs 0.5.0 |
| Web | `@automerge/automerge` 3.5.0 (npm) | current |
| Android | `org.automerge:automerge` (automerge-java) 0.0.9 | current |

All of them speak the same binary document format and sync protocol (Automerge 2
columnar format, sync message type `0x42`). Interop between the backend and
`@automerge/automerge` 3.5.0 is covered by a test in CI: loading the server document,
syncing in both directions, and non-ASCII text.

The backend stays on Automerge core 0.5.0 (Automerge 2) on purpose: Automerge 3 was a lot
slower in the backend. automerge-go has had no change since October 2024. The backend uses a
copy in `third_party/automerge-go` (a `replace` in `go.mod`) whose prebuilt libraries have
their LLVM bitcode removed, because Go 1.27.4 and later refuse to link them otherwise. The
backend binary is the same with and without the bitcode. See
[third_party/automerge-go/README.md](../third_party/automerge-go/README.md).

Text indices differ between libraries: automerge-go counts Unicode code points, JS counts
UTF-16 code units. automerge-java counts code points too. Positions that people share
(cursors) are Automerge cursors, see [Presence](#6-presence). The only indices on the wire are
the focus of an agent, in code points and tied to a revision, see [Agents](#agents).

## 2. Users, roles and actors

### Users and roles

Users are configured in the backend configuration (`server.auth.users`). Each one has a
username, a bcrypt password hash, an optional display name and email, and a role:

| Role | REST | Document websocket |
|---|---|---|
| `reader` | read-only endpoints (`GET`) | receives the document and presence, sends presence. The server never applies its changes (see [Readers](#readers)). |
| `editor` | everything except user administration | full editing |
| `admin` | everything | full editing |

The server assigns every user a stable colour (derived from the username, overridable in
the configuration). Clients use it for cursors, selections and authorship.

Accounts can have a profile picture. Everywhere the protocol has `color` for an account, it
also has `avatar`: the version of the picture, or `null` without one (also for `:disk` and
`:server`). Clients load it from `GET /avatars/{accountId}/{avatar}/`, see
[auth.md](auth.md#avatars). Servers with avatars list `avatars` in `features` of
`GET /server-info/`.

**Profile changes.** When an account changes its display name, colour or avatar, the server
sends, in every open document, an `actor` message for each actor of the account and a
`presence` of each connection of the account (to the other connections), and a new `online`
list on the events websocket. Clients replace what they show for that account.

Future work: per-document or per-section permissions like CodiMD (owner, "editable by
signed-in users", "locked", "private"). The role check is one function in the backend,
so permissions can be added there without changing the protocol.

### Actor ids

Every Automerge change carries the actor id of the document that made it. The protocol
uses actor ids to attribute changes to users, so they follow these rules:

- **One actor id per document copy.** Automerge requires that two copies of a
  document which can change concurrently never share an actor id, because their
  sequence numbers would collide and break sync. Two browser tabs, or two devices,
  must use different actor ids. So:
  - When a client loads a fresh copy from `documentState`, it generates a new actor id
    (16 random bytes, lower-case hex, like `Automerge.getActorId`) and sets it on the
    copy (`Automerge.load(bytes, { actor })` in JS, `Document.load(bytes).fork(actor)`
    in automerge-java).
  - When a client persists its copy for offline use, it persists the actor id with
    it and keeps using that pair. One copy, one actor.
- The client sends the actor id of its copy in the `hello` message. On first use the
  server **binds** the actor id to the authenticated user's account id and stores the
  binding durably (in the account database `auth.db` in the state directory, see
  [Storage](#9-storage); older versions used `actors.json`, which is imported once). The
  binding survives restarts and epochs and is never removed. A user can have any number
  of actor ids; authorship maps all of them to the user.
- An actor id bound to another user is refused (close code `4003`).
- Every change in an incoming sync message is checked before it is applied. Its actor
  must be bound to the authenticated user, or be unbound (it is then bound to this
  user). If any change in the message belongs to another user's actor, the whole message
  is rejected (an `error` message with code `foreign-actor`, then the socket is closed
  with `4003`).
- The server makes its own changes with a fresh random actor id for each change. It
  binds these ids to two pseudo users, which never clash with real usernames because
  real usernames cannot contain `:`:
  - `:disk` (display name "External change"): external changes of the file (git pull,
    manual edits), see [External changes](#8-external-changes)
  - `:server` (display name "Server"): the initial import of a file and restores of
    old revisions
- Changes over the content API (`POST /document/{id}/edits/`, `PUT /document/{id}/content/`)
  are made with actors of the requesting account. With an app token, the binding also
  keeps the token's id and name, and the actor map shows it as `agent`. See
  [content-api.md](content-api.md) section 5.

The actor map is available over REST (`GET /actors/`) and in the websocket. The
`actors` field of `initial-content` has the whole map. An `actor` message follows when a
connection joins (its actor) and when a new actor id appears in a document (a new client
actor, or a `:disk` change). Entry:

```json
{ "actorId": "5f3c…", "accountId": "k3x8m2q9w4e7r1t6y5u0i3o8pa", "username": "markus", "displayName": "Markus", "color": "#e8590c", "avatar": "3f9a1c0b7d2e4a68" }
```

`accountId` is the stable id of the account (empty for `:disk` and `:server`). An actor
of changes made with an app token also has `"agent": {"tokenId": "…", "name": "…"}`, see
[content-api.md](content-api.md) section 5.
`username` is the account's current username, which can change; clients that keep
authorship or actor data should key it on `accountId`. Presence messages, `you`, the
`online` list, authorship runs and history authors carry `accountId` as well.

## 3. Authentication

> Accounts, registration, sessions, passkeys and TOTP are specified in
> [`auth.md`](auth.md) (sections 4 to 6 for request authentication, CSRF and websockets).
> This section is the summary a sync client needs.

All REST endpoints except `GET /alive/`, `GET /auth/status/` and the login and link
endpoints require authentication.

- **REST:** a session, either the HttpOnly session cookie (web client) or
  `Authorization: Bearer mds_…` (native clients), or an app token.
- `GET /auth/whoami/` returns the authenticated user:
  `{"id","username","displayName","role","color","authMethod",…}`. `id` is the stable
  account id; the username can change.
- **Websocket:** browsers cannot set headers on a websocket, and tokens in URLs end up in
  proxy logs. So the websocket accepts any of these:
  1. the session cookie on the upgrade request, only when the `Origin` is the backend
     itself or listed in `server.cors.allowedOrigins`,
  2. an `Authorization: Bearer …` (or, during the transition, `Basic …`) header on the
     upgrade request (Android/OkHttp), or
  3. a **ticket** in the `hello` message. A ticket comes from `POST /auth/ws-ticket/` as
     `{"ticket":"…","expiresAt":"<RFC 3339>"}`. It is valid for 60 seconds, can be used
     only once, is not tied to a document, and is bound to the session that requested
     it: once that session ends, the ticket is invalid. Tickets live in memory only, so a
     backend restart invalidates them.

  Tickets are never accepted in the URL. A connection that is not authenticated within
  10 seconds of the upgrade is closed with `4001`. When the session of a connection ends
  (logout, revocation, password reset) or its account is disabled, the backend closes the
  connection with `4001`; the client must log in again instead of reconnecting.
- **CORS:** `server.cors.allowedOrigins` lists the origins of web clients. The backend
  allows credentials from them and the `Authorization`, `Content-Type` and
  `X-Requested-With` headers, and exposes `Retry-After`. Preflight requests need no
  authentication. When origins are configured, the websocket upgrade also checks the
  `Origin` header against them. A request without an `Origin` header, like Android's, is
  allowed, but then only with a bearer header or a ticket.

## 4. Document model

- One Automerge document per markdown file.
- The root map has exactly one key, `content`: a Text object (`ObjType.Text`) holding
  the full file content (UTF-8). The text always has LF (`\n`) line endings, never `\r`:
  CodeMirror counts `\r\n` as one character and Automerge as two, so every position after
  a CRLF would be off by one. The server turns CRLF and a lone CR into LF wherever text
  enters the document (the file on disk, the content API, MCP, restores). A `\r` that a
  client syncs in, or that is in state saved by an older backend, is replaced by a server
  change when the document loads and before every disk write, so clients converge on it.
  That change touches only the `\r` (the `\r` of a CRLF is deleted, a lone `\r` becomes
  `\n`), so concurrent edits and the authorship of the other characters stay. Texts from
  git, the disk or the seen marks that are compared with the live text (history diffs,
  blame, changes since) are compared as LF too. Clients need no line ending handling.
- The server creates the document when the file is first opened (actor **server**). The
  object is created once and never replaced. Clients must never create or reassign
  `content`; they only splice into it (`Automerge.splice` / `updateText`). The one exception
  is a page a client creates offline: it creates the document and `content` itself, and the
  server adopts that whole history as a new lineage at the page's registration, with the
  page's `reservationId` as its uuid ([offline-resources.md](offline-resources.md) section 7).
- Each server document lineage has an **epoch**, a random id created together with the
  document. It changes only when the server starts a new lineage: because its saved state
  is gone, or because it compacts a large history
  ([History size and compaction](#history-size-and-compaction)). A compaction keeps the
  uuid; the document remembers its previous epochs. A client must not sync a document of
  one epoch with a document of another epoch, because the two have unrelated histories and
  merging them would duplicate the text.

## 5. Document websocket

`GET /document/{documentId}/ws/` upgrades to a websocket. All frames are **text frames
holding one JSON object**. Binary Automerge data is standard base64 (with padding)
inside the JSON. Every message has a `type`. Unknown types must be ignored, so new
message types can be added without breaking old clients.

### Connection flow

```
client                                        server
  | -- upgrade (optional Basic header) --------> |
  | -- hello {actorId, ticket?, epoch?} -------> |  authenticate, bind actor
  | <------------- initial-content {...} ------- |  document, epoch, actors, you
  | <------------- presence-snapshot {...} ----- |  other connections
  | <=========== sync-request (both ways) =====> |  standard Automerge sync loop
  | -- presence {selections} ------------------> |  broadcast to the others
  | <-> heartbeat every 5 s (both ways)          |
```

A client whose `epoch` is a compacted epoch the server still keeps first uploads its offline
changes, then gets the current epoch
([Changes against an archived epoch](#changes-against-an-archived-epoch)):

```
client                                        server
  | -- hello {actorId, ticket?, epoch: old} ---> |  old epoch is archived
  | <------------- archived-epoch {...} -------- |  archive heads
  | -- archived-changes {heads, changes} ------> |  merged into the archive, carried over
  | <------------- initial-content {baseHeads} - |  current epoch
  | <------------- presence-snapshot {...} ----- |
  | <=========== sync-request (both ways) =====> |
```

### Client to server

**`hello`**: must be the first message.

```json
{
  "type": "hello",
  "documentId": "5772684240079201105",
  "actorId": "5f3c9a…(32 hex chars)",
  "ticket": "…",
  "epoch": "…",
  "client": "MkDocsEditor-Web/2.0.0",
  "features": ["archived-epoch"]
}
```

`ticket` is required unless the upgrade had a valid Basic header. `epoch` is the epoch of
a document the client already holds for this `documentId` (reconnect), otherwise it is
left out. `client` is free text for logs. `features` lists what the client understands:
`archived-epoch` means it answers `archived-epoch` (see "Server to client"). A client without
it never gets that message: for an archived epoch it gets the current epoch and takes the
different-epoch path, as after an expired archive. (Neither client checks `protocolVersion`
of `GET /server-info/`, so a version bump would make old clients wait for an answer that
never comes.)

**`sync-request`**: one Automerge sync message.

```json
{ "type": "sync-request", "documentId": "…", "syncMessage": "<base64>" }
```

**`presence`**: the client's selections, see [Presence](#6-presence).

**`archived-changes`**: the answer to `archived-epoch`, see
[Changes against an archived epoch](#changes-against-an-archived-epoch).

```json
{ "type": "archived-changes", "documentId": "…", "epoch": "<old epoch>", "heads": ["…"], "changes": "<base64>" }
```

`heads` are the heads of the client's old document. `changes` are its changes since the
base, as concatenated change chunks (some of them compressed), exactly as
`Automerge.saveSince(old, base)` (web) or `encodeChangesSince(base)` (automerge-java) writes
them; empty `changes` are fine. The base is the union of the `archiveHeads` the client has
and its server heads. Stale server heads only make it send changes the archive has already.

**`heartbeat`**: `{"type":"heartbeat"}`.

### Server to client

**`initial-content`**: the reply to `hello`, or to `archived-changes`.

```json
{
  "type": "initial-content",
  "documentId": "…",
  "epoch": "b1c2…",
  "uuid": "4f0e…",
  "documentState": "<base64 of Automerge save()>",
  "content": "# Plain text of the document\n",
  "readOnly": false,
  "you": { "clientId": "c-17", "accountId": "k3x8…", "username": "markus", "displayName": "Markus", "role": "admin", "color": "#e8590c", "avatar": null },
  "actors": [ { "actorId": "…", "username": "…", "displayName": "…", "color": "…", "avatar": null } ]
}
```

- If the client sent no `epoch`, or a different one: it loads `documentState`
  (`Automerge.load(bytes, { actor: myActorId })`), then starts syncing with a fresh
  sync state. If it held unsynced local edits from another epoch, it applies them as a
  text diff (see [Epochs](#epochs-and-offline-edits)).
- If the client sent the same `epoch`: it keeps its own document and only syncs.
  `documentState` is still sent and may be ignored.
- `baseHeads` (only after `archived-changes`): the heads of the client's old document whose
  text is in `documentState`. The client **must** take the text diff of its unsynced edits
  from `view(old, baseHeads)` instead of from its server heads. It has all of these heads:
  they are the `heads` it sent.
- `content` is a convenience for showing text before Automerge has loaded. It is equal
  to the text of `documentState`.
- `uuid` is the internal id of the document state. Clients store it with their copy and name
  the page by it when they register files ([offline-resources.md](offline-resources.md)
  section 5). A different `uuid` under the same document id means another document (a path
  used again after a delete).
- `readOnly` is true for readers. The client should make its editor read-only.

**`archived-epoch`**: instead of `initial-content`, when `hello.epoch` is a compacted epoch
whose archive the server still keeps and the client may write.

```json
{ "type": "archived-epoch", "documentId": "…", "epoch": "<old epoch>", "archiveHeads": ["…"], "missing": ["…"] }
```

Only to a client that listed `archived-epoch` in `hello.features`. The client answers with
`archived-changes`. `missing` is only set when the server asks again: the archive lacks changes
that the sent ones depend on. The client then sends those changes and all their ancestors
that are not ancestors of the `archiveHeads` it has: in practice its changes since those
heads (`saveSince` / `encodeChangesSince`; automerge-java has no `getChangeByHash`). See
[Changes against an archived epoch](#changes-against-an-archived-epoch). No `sync-request` or
`presence` is sent in either direction before `initial-content`; the server ignores them
while it waits for `archived-changes`.

**`sync-request`**: same format as above.

**`presence`**: another connection's presence, stamped by the server.

```json
{
  "type": "presence",
  "documentId": "…",
  "clientId": "c-18",
  "accountId": "k3x8m2q9w4e7r1t6y5u0i3o8pa",
  "username": "anna",
  "displayName": "Anna",
  "color": "#1971c2",
  "avatar": "3f9a1c0b7d2e4a68",
  "actorId": "…",
  "instanceId": "0f8a…",
  "deviceName": "Pixel",
  "instanceColor": "#2b8a3e",
  "lastActiveAt": "2026-11-05T09:30:12.123Z",
  "selections": [ { "anchor": "<cursor>", "head": "<cursor>" } ]
}
```

**`presence-snapshot`**: sent once after `initial-content`. It holds the current presence
of every other connection on this document:
`{"type":"presence-snapshot","documentId":"…","peers":[<presence>, …],"lastPositions":[…],"ghosts":[…]}`.
A peer that connected but has not sent presence yet appears with `"selections": []`.
`lastPositions` says where accounts last were, see [Presence](#6-presence), and `ghosts` lists
instances that left recently, see [Ghosts](#ghosts).

**`presence-leave`**: `{"type":"presence-leave","documentId":"…","clientId":"c-18","instanceId":"…"}`.
Sent when a connection closes or times out. If this was the last connection of its client
instance, it can also have `accountId`, `selections`, `viewport`, `deviceName`,
`instanceColor`, `avatar` and `ghostMs`, see [Ghosts](#ghosts).

**`actor`**: a new actor binding (the same fields as the entries in `actors`). It is
broadcast to all connections of the document when a new actor id is bound, and again when
the profile of its account changes.

**`heartbeat`**: `{"type":"heartbeat"}`.

**`document-renamed`**: `{"type":"document-renamed","documentId":"<old>","newDocumentId":"<new>"}`.
The document (or a section above it) was renamed or moved, so its id changed. The server
moves the Automerge state to the new id, sends this message and closes the socket with
`4009`. The client reconnects to the new id with the same `epoch` and keeps its
document. A client that connects later with the old id (it was offline during the move)
gets this message right after `hello`; the backend keeps a durable table of old ids for
that, see [references.md](references.md#7-ids-after-a-move-redirects).

**`document-deleted`**: `{"type":"document-deleted","documentId":"…"}`. The file was
deleted on disk or over REST. The socket is closed with `4004`. The client must keep its
local document and any unsynced edits, and offer to save them, for example as a new
document or by copying the text. A REST `DELETE` of a document that has connected
clients returns `409 Conflict` unless the request has `?force=true`. The same applies to
a section that contains such a document.

**`error`**: `{"type":"error","code":"…","message":"…"}`. Codes: `bad-request`,
`unauthorized`, `foreign-actor`, `read-only`, `too-large` and `rate-limited` (see "Limits" below), `internal`. A fatal error is followed by a
close frame.

### Sync

Both sides run the standard Automerge sync loop, with **one sync state per connection on
each side**. Sync states are never persisted.

- After receiving a message, call `receiveSyncMessage`. Then call `generateSyncMessage`
  in a loop and send every message it returns until it returns `null`.
- After a local change, call `generateSyncMessage` and send the result in the same way.
- The server applies the changes from a client to the authoritative document. Then it
  generates and sends sync messages for **every** connection of the document (this is
  how edits reach the other users) and schedules the disk write.
- Clients should batch keystrokes, for example by generating at most one sync message
  every 50 to 100 ms while the user types.

**Limits.** The server checks every incoming sync message before Automerge decodes and
applies it: a change of a few kilobytes can hold millions of operations (insert a million
characters and delete them again), and applying it takes as long as loading a document of that
many. Per message, summed over its changes: at most 1 000 000 operations, 100 000 changes, 64
actors (the authors of the changes and the other actors they name) and 16 MiB of deflated
columns; at most one `have`, whose bloom filter has at most 10 bits per entry and 10 probes and
exactly the bits its entries need (Automerge writes 10 and 7).

Changes whose dependencies the server does not have yet wait in the document until they arrive
(normally only for a moment). They count for the connection that sent them: one connection may
have at most 1 000 waiting changes (100 000 operations, 4 MiB, summed over the messages that
brought them); a message that goes above that is applied, then the connection is closed with
`too-large` and `1009`, and only that one. When the waiting changes of all connections of a
document reach 10 000 (1 000 000 operations, 16 MiB), the server drops them and starts the sync
of every editor again; the clients send the changes they still have. A document that is loaded
drops the changes that were saved while waiting, too.

Per user, messages above 10 000 operations share a rate of 200 000 operations per second after
a burst of 4 000 000. A message that would wait more than 10 seconds for its share is not
applied: the server sends `error` with code `rate-limited` and closes with `1013`. That limit is
temporary: the client reconnects with backoff (at least 10 seconds) and sends the message again.

A message above a per-message limit is not applied: the server sends `error` with code `too-large` and
closes with `1009` (a malformed bloom filter is `bad-request`, `4400`). Its changes stay in the
client's copy. The client must not reconnect in a loop: it would send them again. It tells the
user that the page has changes the server does not take, and keeps them locally (the text can
be copied out). Normal editing stays far below the limits; a client hits them with one paste
or offline edit of more than about a million characters (inserted plus deleted, each character
is an operation), or with an offline history of more than 100 000 changes or from more than 64
actors in one message. Those changes stay refused
with `1009`; a client can still save the text by applying it as a text diff to the server's
`documentState`, as after a new epoch ("Epochs and offline edits"): the diff holds only what
changed in the end, not every character typed and deleted. A message above 10 000 operations also waits for one of two
server-wide slots before it is decoded and applied, so a few large messages at once cannot use
all the memory.

### Readers

A reader's connection syncs against a private fork of the document (a *shadow*). The
server merges every change of the main document into the shadow. Changes from the reader
are applied to the shadow only, never to the main document, and the reader gets an
`error` with code `read-only`. Readers stay in sync this way, and a misbehaving reader
cannot change the document. The shadow is thrown away on disconnect.

### Heartbeat and timeouts

Each side sends `heartbeat` every 5 seconds if it has sent nothing else in that time.
The server closes a connection it has heard nothing from for 15 seconds (`4008`) and
broadcasts `presence-leave`. Clients should do the same in the other direction:
reconnect after 15 seconds without a message from the server.

### Close codes

| Code | Meaning | Client action |
|---|---|---|
| 1000 | normal | none |
| 1001 | server shutting down | reconnect with backoff |
| 4001 | not authenticated (missing or invalid credentials or ticket, `hello` timeout) | log in again, get a new ticket |
| 4003 | forbidden (actor id of another user, foreign changes) | generate a new actor id only if the server refused the binding; report the bug |
| 1009 | sync message too large (`too-large`, see "Sync") | do not reconnect automatically: keep the local changes, tell the user |
| 1013 | too many large sync messages, or another upload of the account for the same page against an archived epoch, or the pause after a costly one, try again later (`rate-limited`, see "Sync" and "Changes against an archived epoch") | reconnect with backoff, at least 10 seconds |
| 4004 | document not found or deleted | close the editor |
| 4008 | heartbeat timeout | reconnect |
| 4009 | document renamed | reconnect to `newDocumentId` |
| 4400 | protocol error (invalid JSON, first message not `hello`, ...) | fix the client |

### Epochs and offline edits

A client may keep editing while disconnected. It persists its document, the `epoch`, and
the **server heads**: the heads the server is known to have. They are the shared heads of
the sync state, advanced as soon as the server acknowledges changes, not only when a sync
round has nothing left to send (Android reads them from `SyncState.encode()`). On reconnect
it sends its `epoch` in `hello`:

- **Same epoch:** keep the document and sync. Automerge merges the offline changes.
- **A compacted epoch the server still keeps** (a previous epoch of the document whose
  archive has not expired, [History size and compaction](#history-size-and-compaction)):
  the server answers `archived-epoch`, and the client sends its offline changes with
  `archived-changes`. The server merges them into the old document by Automerge, precisely,
  and carries the result over to the current document (see
  [Changes against an archived epoch](#changes-against-an-archived-epoch)). Then it sends
  `initial-content` of the current epoch with `baseHeads` (the heads the client sent). The
  client takes the different-epoch path below with `view(old, baseHeads)` as the base: the
  diff is empty unless it typed something while it waited, so nothing is applied twice.
  Readers never take this path: they have no edits, and get the current epoch at once.
- **Different epoch:** the server lost its saved state and started a new lineage from
  the file, or the archive of a compacted epoch has expired. The client must not sync
  its old document. Instead it:
  1. loads `documentState` as its new document,
  2. computes the text diff from its old document at the server heads
     (`Automerge.view(old, serverHeads)`, or `baseHeads` when the message has them,
     always) to the current text of its old document. This diff is exactly its unsynced edits.
  3. applies that diff as splices to the new document and syncs.

  The client's edits survive: from step 3 on they are changes of the new document, which
  replaces the old one, and sync like any other edit. The diff lands on a text that others
  may have changed since the server heads, so it is coarser than an Automerge merge: that
  is why a compaction keeps the old epoch for six months.

  **Empty or unknown server heads.** Without server heads, or with heads its old document
  does not have, the client has no base for the diff and does not rebase: the server's text
  wins, the client keeps its local copy aside, and it alerts the user, who can copy their
  edits back from it. Both clients do this.

## 6. Presence

Presence is ephemeral. The server relays it and never stores it.

- A client sends `presence` whenever its cursor or selection changes, throttled to at
  most one message every 100 ms:

  ```json
  { "type": "presence", "documentId": "…", "selections": [ { "anchor": "<cursor>", "head": "<cursor>" } ] }
  ```

  `selections` is a list, so multiple selections are possible. The first entry is the
  primary one. A plain cursor is a selection with `anchor == head`. An empty list means
  "no cursor in this document" (editor not focused).
- `anchor` and `head` are **Automerge cursors** on the `content` text, as strings:
  `Automerge.getCursor(doc, ["content"], index)` in JS, `Document.makeCursor` in
  automerge-java (`Cursor.toString()` / `Cursor.fromString`). The receiver resolves them
  with `getCursorPosition` (JS) or `lookupCursorIndex` (Java). The string is the
  Automerge core cursor encoding. The server does not parse it. JS and Java must agree
  on it, and the clients' interop tests check this. Cursors stay
  correct across concurrent edits, unlike indices, and do not depend on UTF-16 versus
  code point indexing. A receiver that cannot resolve a cursor yet, because it has not
  received the change it points into, keeps the last position and retries after the
  next sync.
- Two literal strings are reserved for positions where no character exists to point at:
  `"end"` is the caret after the last character, and `"start"` is position 0 of an
  empty text. automerge-java cannot make a cursor at index `length`
  (`makeCursor(length)` throws), so clients send `"end"` there and `"start"` when the
  text is empty. Every client checks for these two strings before calling the Automerge
  cursor lookup: `"start"` resolves to 0, `"end"` to the current text length. A client
  may send them in other cases too (for example `"start"` for index 0 of a non-empty
  text), so receivers always handle both.
- The server overwrites `clientId`, `instanceId`, `deviceName`, `accountId`, `username`, `displayName`, `color`, `avatar` and `actorId`
  with the values of the authenticated connection, so presence cannot be forged.
- `lastActiveAt` (RFC 3339, in presence and in the peers of `presence-snapshot`) is stamped
  by the server: the time of the last presence message of this connection, also one that only
  changes the viewport, or the time it connected if it has not sent one. Servers that have it list `join-presence` in `features`
  of `GET /server-info/`. A join link picks the sender's connection with the newest value,
  see [auth.md](auth.md#access-request-and-join-link).
- `lastPositions` in `presence-snapshot` holds, per account, the last non-empty selections
  and the last viewport in this document, newest first, also for accounts that are offline or
  online without a cursor: `{"accountId", "username", "displayName", "color", "avatar", "selections",
  "viewport"?, "lastActiveAt"}`. `selections` is empty if the account only sent
  a viewport. `lastActiveAt` is the time of the newest selections or viewport in this entry.
  Entries are kept for 30 days, survive restarts and moves, and end with the epoch, because
  cursors are only valid in their epoch. Selections or a viewport over 4 KiB are not kept, and
  deleted accounts are left out. The list can be empty, and servers from before this field do
  not send it. A cursor can point into text that was deleted since, so the client falls back
  to the start if it cannot resolve it.
- The server sends a `presence-snapshot` on join and `presence-leave` on disconnect or
  timeout.
- One user can have several connections (two devices, two tabs). The list of online
  users is the set of distinct account ids in the presence list.

### Agents

An agent that changes the document over the content API or the MCP server with an app token
appears as a peer: a `presence` message with `"agent": {"tokenId", "name"}`, the token name as
`deviceName` and no selections, also in the `peers` of `presence-snapshot`. See
[mcp.md](mcp.md) section 4 and [agent-presence.md](agent-presence.md).

**Focus.** The `agent` object can have `focus`, where the agent is: set by every change of the
agent and by the MCP tool `point_at`. Servers that send it list `agent-focus` in `features` of
`GET /server-info/`. A client offers following only for an agent with a focus, or checks the
feature.

```json
{ "type": "presence", "documentId": "…", "clientId": "agent-3f9a1c0b7d2e",
  "agent": { "tokenId": "…", "name": "claude",
             "focus": { "revision": "<heads>", "from": 120, "to": 168,
                        "viewport": { "top": 100, "bottom": 899 } } },
  "selections": [] }
```

- `revision` is the revision (the heads, as in [content-api.md](content-api.md)) the indexes
  refer to. Indexes count **Unicode code points** of `content`, starting at 0.
- `from` and `to` are the selection, `from == to` a cursor; `to` is exclusive and can be the
  length of the text. `viewport` is optional: `top` and `bottom` are the indexes of the first and
  the last visible character, both inclusive, 0 and 0 for an empty text. A follower centers
  their middle, and without a viewport it scrolls to the cursor.
- `selections` stays `[]`, so clients that do not know `focus` see an agent without a cursor.
- A client makes a cursor of its own for each index at `revision` and resolves it in the current
  document, so the position stays right when people edit afterwards:
  - It first checks that it has every head of `revision` (JS: `Automerge.hasHeads`;
    Java: no such call; per head on its own,
    `document.get(ObjectId.ROOT, "content", new ChangeHash[]{head}).isPresent()`, which works
    because every change of a page comes after the one that created `content`. Never
    `fork(heads)` for this: automerge-java 0.0.9 (core 0.8.0) can panic natively in it
    (`collector.rs` `MissingOps`) and crashed the app. A list with known and unknown heads
    reads at the known ones, so check one head at a time.) Otherwise neither
    library fails at heads it does not have: JS `Automerge.view` has an undefined `content` and
    `getCursor` on it silently returns the end of the text; Java `text` at them is silently
    empty and `makeCursor` reports "index 0 is out of bounds". Without the heads it waits for the
    sync, at most 30 seconds, then applies `from` and `to` to the current text, clamped to its
    length.
  - An index at the end of the text at `revision`: the client makes the cursor for `index - 1`
    and adds 1 after resolving, in both clients. automerge-java throws for `makeCursor(length)`,
    also with heads, and JS `getCursor(view, length)` returns `"e"`, which resolves to the end of
    the *current* text. An empty text at `revision` is `"start"`.
  - A cursor whose character was deleted since resolves to the next surviving character (JS
    with the default `move: "after"`, Java 0.0.9 `lookupCursorIndex`). Should a cursor not
    resolve, the client applies the indexes to the current text, clamped, and never moves to the
    start of the text.
- The focus is part of the presence, so `presence-snapshot` has it for clients that join later.
  It never goes into `lastPositions` or ghosts, which are per account and would overwrite the
  last position of the person whose account the agent uses.
- A new epoch only starts when a session loads, so the server has no focus to clear then. A
  client that sees a new epoch drops every agent focus it has.
- Join links never pick an agent presence, although it carries the account's `accountId`, see
  [auth.md](auth.md#access-request-and-join-link).

**Lifetime.** An agent presence without a focus ends 60 seconds after its last change, one with
a focus 5 minutes after its last change or `point_at`: a turn of the model often takes longer
than a minute, and followers must not be dropped in the middle of a tour. `point_at` with
`clear` ends the presence at once. It always ends with `presence-leave` without a ghost, and
with the document when it unloads.

**Focus of a change.** A change of an agent (MCP, or the content API with an app token) sets
its focus to the end of the last inserted range, in the order of the edits, or to the place of
the change if it only deleted. The revision is the hash `H` of the change itself, not the heads
of the merged document: an edit with an old `baseRevision` is made on a fork of that revision,
so its indexes are only right at `[H]`.

**Live edits.** A change made with `live` (MCP `edit_document` and `write_document`) is
announced with `agent-change`, after the presence with its focus and before the `sync` message
that can carry it, through the same queue of the connection:

```json
{ "type": "agent-change", "documentId": "…", "clientId": "agent-3f9a1c0b7d2e",
  "instanceId": "…", "agent": { "tokenId": "…", "name": "claude" },
  "base": "<heads before the change>", "change": "<hash H>" }
```

- `base` is the revision of the fork before the change (the dependencies of `H`), `change` is
  `H`. A client that has `H` always has `base`.
- It is an event, never replayed in `presence-snapshot`. The client keeps it in a queue by
  `change` until its document has `H` (the sync can hold a change back for a round trip) and
  drops it after 30 seconds, on a new epoch, or with the connection; `document-renamed` keeps it.
- With `H`, the client computes the diff from `base` to `[H]` (JS `Automerge.diff`, Java
  `Document.diff`): the inserting splices are what the agent typed, everything else shows at
  once. The patches are sequential (each index refers to the text after the ones before) and
  unsorted, so the client maps them to positions at `[H]`, makes cursors there and resolves
  them in the current document. It never takes the ranges from its own editor transaction,
  which can hold changes of people too.
- How the clients animate it (typing reveal, fade-in, settings, reduce motion) is client
  behaviour, the same in both clients: [agent-presence.md](agent-presence.md) section 3,
  "Client animation". Without `agent-change` a client shows the change at once.

### Client instances

Every client instance behaves the same, whatever its account, device or client type. An
instance is one tab or one app installation, and it can reconnect and reload.

- `hello` can have `instanceId`, 32 lowercase hex characters that the client generates and
  keeps across reconnects and reloads. Anything else closes the connection with 4400. Without
  it, the server uses `clientId` as the instance id. The server also uses `clientId` if another
  account has this id in the document, so nobody can pose as an instance of someone else.
  `you.instanceId` in `initial-content` is the id in use.
- `presence`, and `peers` in `presence-snapshot`, have `instanceId` and `deviceName`, stamped by
  the server. `deviceName` is the device name of the login session, else `client` of `hello`,
  and is missing if there is neither.
- `presence` from a client can have `instanceColor`: `"#rrggbb"` sets it, `null` clears it, and
  a missing one leaves it unchanged. `hello` also accepts it, so a reload has the color in its
  first presence. It belongs to the connection and never changes the account color or
  authorship. `color` stays the account color. Clients draw `instanceColor`, or else `color`.
- Servers with client instances list `instance-presence` in `features` of `GET /server-info/`.

### Viewport

Presence can have an optional `viewport`, the text the user is looking at:

```json
{ "type": "presence", "documentId": "…", "selections": [], "viewport": { "top": "<cursor>", "bottom": "<cursor>" } }
```

- `top` and `bottom` are cursors of the first and last visible character, in the format of
  selections, including `"start"` and `"end"`. They stay correct across edits and do not
  depend on the screen size or on line wrapping.
- Clients always send their current `selections`. Empty selections with a viewport mean "no
  cursor", and the server keeps the last selections in `lastPositions`.
- From a client, a missing `viewport` keeps the last one, and `"viewport": null` clears it.
  Clients send null only when they show nothing of the document, so followers do not track a
  stale spot. From the server, presence is always complete: a missing `viewport` means there
  is none.
- A client that shows the rendered preview, alone or next to the editor, sends the source
  range of the visible blocks:
  - A block covers its source lines up to the line before the first line of the next block.
    The last block covers the rest of the text.
  - The visible blocks are those on screen. A block taller than the view counts when it
    covers the top of the view.
  - `top` is the start of the first line of the first visible block, and `bottom` the end of
    the last line of the last visible block.
- Clients send it at most about twice per second while scrolling, and once more when
  scrolling stops.
- A follower centers the middle of `top` and `bottom`, on any screen size. Without a viewport
  it scrolls to the cursor.

### Indexes

Presence can also carry the position as **indexes**, for the server: it cannot resolve
Automerge cursors (automerge-go has no cursor API), and the MCP server tells agents where
people are ([mcp.md](mcp.md) section 4). Servers that use them list `presence-indexes` in
`features` of `GET /server-info/`.

```json
{ "type": "presence", "documentId": "…", "selections": [ … ], "viewport": { … },
  "at": { "revision": "<heads>", "selections": [ { "anchor": 120, "head": 168 } ],
          "viewport": { "top": 100, "bottom": 899 } } }
```

- The indexes follow the rule of `agent.focus` ([Agents](#agents)): Unicode code points of
  `content` at `revision`, the heads of the client's document when it made them. JS counts
  UTF-16 units and converts.
- `at.selections` are the same selections as `selections`, in the same order: `anchor` and
  `head` as indexes, `anchor == head` a cursor, an index at the end of the text is the length.
  An empty list means no cursor.
- `at.viewport` is the current viewport, if there is one: `top` and `bottom` inclusive, 0 and 0
  for an empty text. Unlike `viewport`, it is never missing to mean "unchanged": `at` always
  describes the whole position at that moment.
- A client with the feature sends `at` in every `presence`. A presence without `at`, or with
  `"at": null`, clears the indexes of the connection, so a stale position is never reported;
  neither is an error. The heads of `revision` can come in any order. An `at` over 4 KiB, or one
  that does not have this format, is dropped as if it were missing.
- The server keeps the last `at` per connection and does not relay it: presence to other
  clients, `presence-snapshot`, `lastPositions` and ghosts never contain `at`. Clients resolve
  the cursors as before.
- To use the indexes, the server takes the text at `revision` and maps the indexes through the
  diff to the current text. An index inside deleted text maps to the place of the deletion. If
  the server does not have every head of `revision` yet, which can happen for a moment because
  a client's sync and presence travel separately, it applies the indexes to the current text,
  clamped, and marks the position as approximate.

### Ghosts

When a client instance leaves, its cursor stays as a ghost for 60 seconds, so following survives
a network problem or a quick switch to another app. This also holds for other instances of the
same account and the same login session.

```json
{ "type": "presence-leave", "documentId": "…", "clientId": "c-18", "instanceId": "…", "accountId": "…", "selections": [ … ], "viewport": { … }, "deviceName": "Pixel", "instanceColor": "#2b8a3e", "avatar": "3f9a1c0b7d2e4a68", "ghostMs": 60000 }
```

- `accountId`, `selections` and `ghostMs` are only present when the last connection of the
  instance left, and that connection sent a cursor or a viewport. Otherwise there is no ghost,
  for example if another connection of the instance is still there because of a half-open socket.
  `viewport`, `deviceName`, `instanceColor` and `avatar` are present if there are any.
- The position is the last non-empty cursor and viewport of that connection. A client that clears
  its position when it goes to the background keeps its ghost where it was.
- `ghostMs` is a duration and counts from receipt, so differing clocks do not matter. A
  client that joins during that time finds the ghost in `ghosts` of `presence-snapshot`:
  `{"instanceId", "accountId", "username", "displayName", "color", "avatar", "instanceColor"?,
  "deviceName"?, "selections", "viewport"?, "ghostMs"}`, the most recent first. `ghostMs` is the
  remaining time. The list can be empty, ghosts survive unloading the document, and
  deleted accounts are left out. The ghost of the joining instance is not in it.
- A `presence` of the same `instanceId` ends the ghost. A join of that instance ends it on the
  server and sends such a presence, so a reload shows nothing once it is back.
- **Following:** clients follow an instance. Following continues while its ghost lasts, resumes
  when it returns, and ends when the ghost expires.
- **Join links:** an instance that is a ghost still counts as present, so the link turns on
  following. See [auth.md](auth.md#access-request-and-join-link).

### Events websocket

`GET /events/ws/` pushes changes for the file browser. It authenticates like the
document websocket: an `Authorization` header on the upgrade request, or a ticket in the
first message. The first message is always `hello`:

```json
{ "type": "hello", "ticket": "<optional ticket>", "client": "web 1.0" }
```

Every role may connect. The server then sends:

- `{"type": "online", "documents": [{"documentId": "…", "users": [{"accountId", "username", "displayName", "color", "avatar"}]}]}`:
  the users connected to each document. Each user is listed once per document, even
  with several connections, and documents without users are left out. The server
  sends this list right after `hello` and again whenever someone opens or leaves a
  document or changes their profile (collected for 100 ms). Each message is the complete list, so the client
  replaces its copy.
- `{"type": "tree-changed"}`: the tree changed (create, rename, delete, upload, or a
  change on disk, also of the content of a file). The client fetches the tree
  (`GET /section/`) again; open 3D model viewers reload when the `modelRevision` of their
  resource changed ([models.md](models.md)). Events can be lost
  while a client is disconnected, so the client also fetches the tree after every
  (re)connect.
- `{"type": "items-moved", "moves": [{"type", "oldId", "newId", "oldPath", "newPath"}]}`:
  items were moved or renamed, sent before `tree-changed`. Clients re-key open editors,
  tabs and caches; see [references.md](references.md#7-ids-after-a-move-redirects).
- `{"type": "access-requests", "pending": 2}`: only for admins who connected with a
  session, never for other roles or app tokens. It holds the number of pending access
  requests, and comes right after the first `online` and whenever the number changes, also when a
  request expires (checked once per minute). See
  [auth.md](auth.md#access-request-and-join-link).
- `{"type": "pins-changed"}`: pins changed, see [dashboard.md](dashboard.md#pins).
  Changes of the family pins go to everyone, changes of personal pins only to the
  connections of that account. The client fetches `GET /pins/` again.
- `{"type": "feed-audiences-changed"}`: the feed audience of a section or document changed, to everyone.
  The client fetches `GET /feed/audiences/` again; a `feed-changed` follows, see
  [dashboard.md](dashboard.md#feed-audience).
- `{"type": "search-history-changed"}`: the search history of the account changed, only to
  the connections of that account. The client syncs again, see
  [search-history.md](search-history.md).
- `{"type": "feed-changed"}`: the feed has new or changed entries, at most once per
  10 seconds. The client fetches the first page of `GET /feed/` again, see
  [dashboard.md](dashboard.md#feed).
- `{"type": "reservations-changed"}`: the list of `GET /reservations/` changed (a file was
  registered, received bytes, was done, rejected, cancelled or expired, or a move changed the
  path and id of a registration), to everyone, at most once per second. The client fetches
  the list again, see [offline-resources.md](offline-resources.md) section 5.
- `{"type": "heartbeat"}`, as on the document websocket.

The client sends `{"type": "heartbeat"}` at least every 5 seconds. Without any
message for 15 seconds the server closes with 4008. Other client messages are
ignored. Close codes are those of the document websocket (4001 without valid
authentication, 4400 for a bad first message, 1001 on shutdown).

## 7. Authorship

The server computes per-character authorship, so clients do not need a history API
(automerge-java has none, see below):

```
GET /document/{id}/authorship/
{
  "heads": ["<hex change hash>", …],
  "runs": [ { "start": 0, "end": 12, "actorId": "…", "username": "markus" }, … ]
}
```

- `runs` covers the text at `heads` without gaps. `start` is inclusive and `end`
  exclusive. Both are positions in **Unicode code points**; JS clients convert them to
  UTF-16 indices.
- The server replays the document history in causal order and attributes every
  inserted text range to the change's actor (a text diff per change). `username` comes
  from the actor map. `:disk` and `:server` runs are external or imported text.
- Authorship survives a compaction: the new epoch is built from the author runs, one
  change per run by that run's actor, so a replay of the new epoch gives the same runs
  ([History size and compaction](#history-size-and-compaction)).
- A replay takes about 0.5 ms per change for a page of 20 KB, and history is compacted
  only when it is very large, so the server avoids repeating it. It stores the replay state as a snapshot
  next to the document and only applies the changes made since then. The snapshot is
  updated in the background every 200 changes and when a changed document is unloaded,
  also if nobody asked for its authorship.
- Up to 100 new changes are applied within the request. More wait for a background job,
  which concurrent requests share. The first request of a document without a snapshot
  replays the whole history once.
- A snapshot that cannot be used is ignored and the history is replayed: a different
  format version or epoch, heads the document does not have, runs that do not add up to
  the text at those heads, or an unreadable file. Increase `authorshipSnapshotVersion`
  whenever a change of the replay or the diff gives other runs for the same history.
- Readers may call it. Adjacent runs of the same actor are merged.
- Clients fetch it when they open a document and then update it themselves: text a
  local or remote change inserts belongs to that change's actor (from the sync
  messages, or from `Automerge.diff` in JS). Fetch it again after a reconnect, or when
  the local bookkeeping gets out of step.

For a coarser view of the committed history, the
[revision history](#11-revision-history) endpoints return the git authors per commit.

## 8. External changes

The file on disk can change outside the backend (git pull, manual edits, other tools).
For every loaded document the server stores the **disk base**: the text it last read
from or wrote to disk, and the Automerge heads that text corresponds to.

When the file watcher reports a change, or a document is loaded from saved state, the
server compares the file, with its line endings turned into LF, with the disk base. A
file that differs only in its line endings has not changed. If they differ:

1. Fork the document at the disk-base heads.
2. Compute the diff from the disk-base text to the new file text (diff-match-patch,
   code point positions) and apply it to the fork as splices, with the **disk** actor.
3. Merge the fork into the document and sync all connections.
4. The new disk base is the file text with the heads of the disk change.

Edits that users made since the disk base are concurrent with the disk change, and
Automerge merges them like edits from two users. Nothing is lost. If the file was
deleted, connected clients get `document-deleted`. A file whose content is not valid
UTF-8 is not opened for editing.

The debounced disk write (below) writes the merged text back, so the file ends up with
both the external and the concurrent edits.

## 9. Storage

### State directory

The Automerge state lives outside the docs folder, in `mkdocs.stateDir` (default
`<projectPath>/.mkdocseditor/`):

```
.mkdocseditor/
  auth.db                     accounts and actor id -> account bindings (SQLite, see auth.md)
  activity.db                 pins, the change feed, push subscriptions, QR codes (SQLite, see dashboard.md)
  push-vapid.key              VAPID key of the push messages (see push.md)
  documents/
    <uuid>.automerge          Automerge save() of the document
    <uuid>.json               {"path": "guide/setup.md", "epoch": "…", "previousEpochs": [...], "compactedAt": "…", "operations": 81234, "transferMarkers": {...}, "lastPositions": {...}, "diskBaseHeads": [...], "diskBaseHash": "…"}
    <uuid>.authorship         optional authorship snapshot, moves with the document's other state files
    <uuid>.automerge.next     only during a compaction (and after a crash in it), see below
    <uuid>.json.next
    deleted/                  states of deleted documents, same layout
    archive/                  old epochs of compacted documents, kept for six months
      <uuid>.<epoch>.automerge
      <uuid>.<epoch>.json     {"uuid", "path", "epoch", "replacedBy", "archivedAt", "compactedHeads", "heads", "transferred", "operations", "transferMarkers", "failures"}
```

- Documents have a stable internal uuid. The REST `documentId` is derived from the path
  (it always was), so the sidecar `path` maps one to the other. A rename only rewrites
  the sidecar. The server builds the path index from the sidecars at startup.
- On startup the backend adds the state directory to `.git/info/exclude` of the wiki
  repository, if there is one, so it is never committed. MkDocs only reads `docs_dir`,
  so the state is never published. The backend refuses to start if the state directory
  is inside the docs folder.
- Loaded documents are saved with a full `save()` at most every 2 seconds while they
  change, and when the last client leaves. Documents without connections are unloaded
  from memory.
- The server never deletes a state file, with one exception: an archived epoch is deleted
  six months after its compaction ([History size and compaction](#history-size-and-compaction)).
  If a state cannot be loaded, it is renamed to
  `<uuid>.automerge.corrupt-<timestamp>` and kept. The server then creates a new
  document from the file (new epoch). Clients holding the old epoch re-apply their
  edits as described in [Epochs](#epochs-and-offline-edits).
- A deleted document's state is moved to `documents/deleted/`. If a file with the
  same path appears again (a restore from git, an undo), the server restores that
  document, epoch included, and merges the file content as an external change. Offline
  clients of the document can then still sync.

### Disk writes

The server writes the document text to the markdown file at most every 2 seconds while
it changes, and immediately when the last client leaves. The write is atomic (temporary
file plus rename), so MkDocs and the wiki stay current. The server remembers the text it
wrote, so the file watcher does not treat its own write as an external change. The text
has LF line endings ([Document model](#4-document-model)), so a CRLF file becomes LF with
its first write after an edit: that one commit changes every line of it.

A write never overwrites text that is not in the document yet. Under the document's
lock, the server first reads the file and compares it with the disk base. If the file
changed (an external edit the watcher has not reported yet), the server merges it first
([External changes](#8-external-changes)) and writes the merged text. A git commit only
stages files after such a write, so it never contains less than the merged document.

### History size and compaction

The Automerge history only grows. Wiki pages are small: a page with years of edits is a few
hundred kilobytes and about 100 000 operations. Automerge stores the full history
compactly, and `save()` compresses it. But loading costs about 1.8 µs and 0.9 KiB of memory
per operation, so a page that collected millions of operations would cost seconds and
gigabytes every time it is opened. Automerge 0.5 cannot truncate a history in place, so the
server compacts such a page by starting a new epoch from its current text, and keeps the old
epoch for six months, so offline edits made against it still merge precisely.

Heavy Automerge work is bounded in how much of it runs at the same time: documents load under
the lock of the sync server, one at a time (opening a page, the server's own edits of a page
nobody has open, moves, the recovery of a page created offline); page states that clients
create offline, sync messages above 10 000 operations and loads of archived epochs take one
of two slots that are shared between them, without holding the lock of the sync server, and
at most one archive is loaded at a time; authorship replays have two slots of their own. No
work holds an authorship slot and a load slot at once. Session loads do not take a slot:
waiting for one while holding the lock would stop all editing behind work that holds no
lock.

Epochs and archives belong to the document's uuid. With the stable ids
([stable-ids.md](stable-ids.md)) they stay keyed by it; the redirect checks that accept previous
epochs go away there, the epoch checks of the sync stay.

#### Counting operations

The sidecar has `operations`: the operations of the saved state, as the pre-load scan
(`collab/docscan.go`) counts them, the rows of the operation columns. This is the unit the
load costs above are measured in. The server scans the state before every load (before
`automerge.Load`, so it knows the size before paying for it) and the bytes of every save. The
scan reads only chunk headers and run lengths, a fraction of the cost of the `save()` it
follows. Counting saves is exact: it includes the server's own changes, and does not count
changes a client sends again. Sidecars written before this have no count until the page is
loaded the next time; a page that is never loaded costs nothing.

#### Thresholds

| | Operations | One load |
|---|---|---|
| Warning | 500 000 | about 0.9 s, 0.45 GiB |
| Compaction | 1 000 000 | about 1.8 s, 0.9 GiB |

- **Warning:** a log line when a page with at least 500 000 operations is loaded, and at the
  save that crosses it; `document_operations_max` shows it. Nothing else happens.
- **Compaction at 1 000 000.** That is the most a client may send at once (a sync message, a
  page created offline), the cost of one load the server accepts. Above it, every open of
  the page stalls the sync server (loads hold its lock) for seconds.
- **At most one compaction per page in 30 days.** A page that `git pull` replaces as a whole
  grows by twice its length each time, and every compaction makes an archive; so a page has
  at most about six archives.
- **The archive is kept for 183 days** (six months) after the compaction.
- **Off until the clients follow:** `compactOperations` is `0` (never compact) until both
  clients ship the client changes below; then its default becomes 1 000 000.

Compaction is triggered by size only, never by age.

#### When the server compacts

A page whose saved count reaches the threshold is queued when it unloads (its last
connection left, or a server edit of a page nobody has open finished), at startup (from the
sidecars), and by the daily maintenance (below). One worker compacts one page at a time,
at the earliest 5 minutes after the page was queued, and only if all of these hold:

- nobody has the page loaded, and the archive lock of its uuid is free (no upload, transfer
  or expiry of one of its archives runs);
- its last compaction was at least 30 days ago;
- it has no active rename records ([offline-resources.md](offline-resources.md) section 8):
  they hold heads of the current epoch. They end 30 days after their file is done, so this
  only delays the compaction;
- everything is written: the file equals the text at the heads of the state (no external
  change waits to be merged, no write failed). The disk-base heads may be older: changes
  that leave the text as it is write no file;
- the new epoch would have at most half the threshold (a page whose text alone is that large
  gains nothing from a compaction, and is logged instead).

A page that does not qualify stays queued for its next unload or the next daily run.

#### Building the new epoch

1. Take the archive lock of the uuid (if it is taken, try later). Under the lock of the sync
   server, briefly: check that the page is not loaded, read its sidecar and the store's
   generation of its uuid (below).
2. In an authorship slot, load the state and get the text and the author runs at its heads:
   from the authorship snapshot if it is at these heads (the snapshot job runs when a changed
   page unloads), else by a replay. That is the only time the large state is loaded.
3. Build the new document, which is small: a change by a new server actor creates the empty
   `content` text, then one change per author run, by that run's actor, appends the run's
   text. Every one of them has the newest timestamp of the changes at the old heads (read from
   the state loaded in step 2), so the text at a time (`ReadContentAt`) does not show the
   compaction as an edit. Last comes an
   empty change by a new server actor (`AllowEmpty`): the transfer marker, whose message is
   `epoch-transfer <old epoch> <old heads>` (see below). Replaying this history gives the same
   author runs, so the author colours in the editor survive, and so do the rename worker's
   checks of who wrote a link.
4. The new sidecar: the same uuid and path, a new `epoch`, the old epoch appended to
   `previousEpochs`, `compactedAt`, the disk base at the new heads (the text is unchanged, so
   the file is not touched), `operations` of the new state, `lastChange`, `adoptedBy` and
   `adoptedHeads` kept and `adoptedEpoch` set to the old epoch if it is empty (see
   "Interactions"). `lastPositions` and `ghosts` are dropped: their cursors belong to the old
   lineage.
5. Write the archive (below): the saved bytes as read in step 1, unchanged, and its sidecar.
   Both files and the archive folder are synced to disk (`fsync`).

#### Committing a compaction

Under the lock of the sync server (still holding the archive lock):

1. If the page was loaded since step 1, abort.
2. The state store compares the generation of the uuid with the one of step 1 and commits in
   one step under its own lock. The generation is an in-memory counter per uuid that every
   write of a sidecar or state increases: `Save`, `SaveMeta`, `Move`, `Archive`,
   `RestoreDeleted`, `MarkCorrupt`, `Discard`. If it changed (someone opened and edited the
   page, moved it, deleted it), abort. Otherwise:
   1. write `<uuid>.automerge.next` (the new state), then `<uuid>.json.next` (the new sidecar);
   2. rename `<uuid>.automerge.next` to `<uuid>.automerge`, then `<uuid>.json.next` to
      `<uuid>.json`, write the authorship snapshot of the new epoch (its heads and the runs),
      and update the index.
3. An abort deletes the archive just written; the page stays queued.

The lock is held for a few small file writes. The file in the docs folder is not written,
nothing is committed to git, the feed and the change notifications see nothing: the text did
not change.

**Crash safety.** Every file is written atomically (temporary file and rename). On startup,
before the index is built, the state store first finishes or drops a compaction that was cut
off, then cleans up archives:

1. `<uuid>.json.next` exists: the new state was complete before the first rename. Finish the
   renames (`<uuid>.automerge.next` if it is still there, then the sidecar).
2. Only `<uuid>.automerge.next` exists: the commit had not started. Delete it.
3. An archive whose epoch is still the epoch of its uuid's state, in `documents/` or in
   `deleted/` (the commit did not happen), is deleted.

A crash therefore leaves either the old epoch (without an archive) or the new epoch (with its
archive), never neither, and never the state of one epoch with the sidecar of the other.

#### The archive

`documents/archive/<uuid>.<epoch>.automerge` is the old state as it was saved, and
`<uuid>.<epoch>.json` its sidecar: `uuid`, `path` at the compaction, `epoch`, `replacedBy`
(the next epoch), `archivedAt`, `compactedHeads` (the heads at the compaction), `heads` (at
its last save), `transferred` (whether its changes up to `heads` are in the epoch that
replaced it) and `operations`.

- It is found by the uuid and an epoch from the document's `previousEpochs`. Archives belong
  to the uuid, so moves do not touch them; a deleted document keeps its archives, and a
  restored one finds them again.
- **The archive lock** of a uuid (one mutex per uuid) serializes everything done with its
  archives: compactions, uploads, transfers, expiry.
- The **daily maintenance** (also run at startup) deletes archives 183 days after
  `archivedAt`. It keeps an archive whose changes are not transferred yet (it transfers them
  first), and one into which an older archive of the same uuid still has to transfer. It
  also queues the pages above the threshold again. `previousEpochs` keeps the epoch after the
  archive is gone, a few bytes per compaction, so redirects and old ids keep working.
- A page compacted twice has two archives; the older one's changes go into the newer
  archive (which is then `transferred: false` again), and from there into the current epoch,
  in one operation under the archive lock.

#### Changes against an archived epoch

A client that sends `hello` with an epoch from the document's `previousEpochs` (directly,
or after a redirect, [references.md](references.md) section 7), whose archive exists, gets
`archived-epoch` instead of `initial-content`, if it may write. Readers get the current epoch.

1. **Upload.** The client answers with `archived-changes`: its heads, and its changes since
   the base (the `archiveHeads` it has, together with its server heads). Before decoding, the
   server checks only their format and size with the pre-load scan, with the limits of a sync
   message (1 000 000 operations, 100 000 changes, 64 actors, 16 MiB). Stale server heads make
   an honest client send changes of other users that the archive has: actor bindings are
   therefore checked only after loading, for the changes the archive lacks (step 3).
2. **Nothing new.** If the sent heads are the archive's `heads` and it is `transferred`, the
   server answers `initial-content` with `baseHeads` at once, without loading the archive.
3. **Merge.** Otherwise, under the archive lock and in a load slot, the server loads the
   archive and drops the sent changes it has (by hash). If the archive lacks changes the others
   depend on (only when the server lost changes it had acknowledged, in a crash within the
   2-second save window, and the client stayed offline through the compaction), it answers
   `archived-epoch` with those hashes in `missing`. The client sends them with all their
   ancestors that are not ancestors of the `archiveHeads` it has, so one round is enough; the
   server keeps what it got so far. When nothing is missing, it checks that the actor of every
   change it lacks is bound to the account or unbound, binds the unbound ones, and applies
   the changes.
4. **Giving up.** Above the limits (also summed over the rounds), after 64 rounds, after
   60 seconds, when the client's heads are not all there after the merge, or when a change
   it lacks is by another account's actor, the server drops the archive without saving
   anything of this upload (and binds no actor of it, except when a binding fails halfway),
   logs why, and sends the current epoch's `initial-content` without `baseHeads`: the
   client takes the coarse path, as after an expiry. Such an upload pauses the page for the
   account (see "Locks"). Saving part of the upload would make that path apply it twice. A change of
   another account is not refused with `foreign-actor` as in a sync message: an honest
   client has one when the server lost it in a crash, and would be refused on every
   reconnect.
5. **The text diff, on the archive side.** With `transferred: true`, the archive's text when it
   is loaded is the text at the last marker's archive heads. The server applies the new changes
   in groups: consecutive changes (in causal order) of one actor are applied together, and the
   text is read once per group, so the diff of each group gets its actor and the time of its
   newest change. Reading the text once per change would take minutes on a large archive.
   It saves the archive (`heads`, `transferred: false`) before it touches the current document.
   Only after a crash between the two (`transferred: false` at load) does it replay the archive
   from the marker's heads instead (a fork at old heads re-applies the whole history, so this
   is for recovery only).
6. **Transfer, under the lock of the sync server.** The server takes the current document's
   session (loaded for that like for any server edit), forks it at the last transfer marker of
   the old epoch, applies the groups as changes by their actors with their times, adds a new
   marker, and merges the fork, concurrent with everything edited in the current epoch since,
   as an external change is. Only this fork, the splices and the merge run under the lock.
   The marker's hash is cached in the current sidecar; a recovery transfer finds it by scanning
   the history for the last `epoch-transfer <old epoch>` change instead.
7. **Actors.** A merge fails if the document has a change by the same actor that the fork does
   not have (two changes with one sequence number). Clients take a new actor id when they
   switch epochs, so this should not happen; the server still checks the changes since the
   marker, as the agent fork does, and uses a new actor bound to the same account if it finds
   one. The rename records of the page for the old actor are then copied to the new actor,
   so the rename worker still finds the links.
8. After the merge everything goes on as for the changes of a sync message: they count for
   their authors in git and the feed, clients of the current epoch receive them, the late fix
   runs, and the document is flushed (file and state) before the answer. Then the archive is
   marked `transferred: true`, and the client gets `initial-content` of the current epoch with
   `baseHeads` (the heads it sent) and `presence-snapshot`.

- **Precise.** The client's changes merge with the rest of the old epoch by Automerge. The
  transfer is a text diff, but applied to exactly the text it was computed from, so no
  position is guessed, and Automerge merges it with what changed in the current epoch since.
  The actors are kept, so authorship, the rename worker and git authors see the real authors.
- **Idempotent.** The marker is part of the document, saved with it in one file, and it is
  written even when the transfer changes no text. A repeated transfer carries over only what
  came after the last marker, so a crash between saving the archive and saving the current
  document neither applies a change twice nor loses one. A client whose connection broke
  before `initial-content` uploads again; the archive has its changes and drops them by hash.
- **A transfer that keeps failing** leaves the client's changes in the archive. The client gets
  `error` with code `internal` and reconnects with backoff; the startup and the daily
  maintenance try untransferred archives again, at most once a day after three failures in a
  row. Every failure is logged and counted, `document_archives_untransferred` shows them, and
  such an archive does not expire.
- **A chain** (the epoch that replaced the archive is archived too) transfers into the newer
  archive first, then from there onward, under the same archive lock and load slot. Both
  archives are in memory for the first step; the older one is dropped before the newer one
  transfers onward. Forking the newer archive at its marker re-applies its whole history;
  chains need two compactions within six months, so this is accepted.
- **A deleted document** cannot be opened, so only a recovery transfer can meet one: it waits
  until the page is restored (the maintenance tries again, without counting a failure), and
  the archive does not expire meanwhile.

When the archive has expired, the epoch is still in `previousEpochs`, so redirects find the
document, but there is nothing to merge into: the client gets the current epoch and re-applies
its edits as a text diff (the different-epoch path of [Epochs](#epochs-and-offline-edits)).
That is coarser, but no text is lost.

#### Interactions

- **Epoch checks.** Wherever the server compares a client's epoch with a document's, an epoch
  from `previousEpochs` counts as the document's: the websocket redirect check
  ([references.md](references.md) section 7), the redirect table's entries (they hold the
  epoch at the move), and `documents[]` of a registration by id and epoch
  ([offline-resources.md](offline-resources.md) section 5). Otherwise a client of a compacted
  page that moved while it was offline would be sent to the page now at the old path, and
  its uploads would be rejected as linked from a deleted page.
- **Pages created offline.** A repeated registration whose first answer was lost is answered
  from the sidecar (`adoptedBy`, `adoptedHeads`). It must name the epoch the adopted heads
  belong to, never the current one, or the client would sync its old lineage into the new
  epoch; so the answer uses `adoptedEpoch` (set at the adoption, and by a compaction if it is
  empty), else `epoch`. A missing file then counts as deleted, as for every page that changed
  after its adoption.
- **Rename records and the move engine.** No compaction while a page has active rename
  records. A move during a compaction changes the generation of the uuid, so the compaction
  aborts. Transfers keep the actors, so a record of an old-epoch client's actor still finds
  its links.
- **The late fix** runs on the current document at its flush, transferred text included,
  never in an archive.
- **The state store**: `UUIDExists` still finds the uuid (the active or deleted state, also
  `.next` files), so the reservation recovery is unchanged otherwise; `RestoreDeleted`
  brings back the current epoch with its `previousEpochs`.
- **Revisions and seen tokens** of the old epoch are unknown in the new one: the content API
  answers `409 unknown-revision`, and "Changed since you were here" takes its authors from the
  feed and the commits, as after a lost state.

#### Locks

The lock order is the archive lock of a uuid → `s.mu` → `fsLock` → `ds.mu` → the reservations
mutex. The archive lock is never taken while holding `s.mu`.

- A compaction holds the archive lock throughout, no other lock while it builds, and `s.mu`
  (with the state store's lock inside) to commit. A page opened during a compaction loads the
  old epoch as usual, and the commit sees that and aborts; an open after the commit loads the
  new epoch. A compaction never makes an open wait.
- An upload holds the archive lock throughout, a load slot while it loads and applies, and
  `s.mu` and the current document's `ds.mu` only for the fork, the splices and the merge.
  During `missing` rounds the archive stays loaded and keeps its slot: a slow client can make
  other returning clients wait, for at most the 60 seconds of step 4. These rounds only
  follow a crash that lost acknowledged changes, but any writer can force them with an
  unknown dependency. So an account has one upload per page at a time, and after a costly
  upload for a page (one that needed `missing` rounds, loaded the archive and gave up, or
  lost its client in the middle) that page pauses for a minute. Meanwhile an upload of the
  account for that page gets `error` with code `rate-limited` and close code 1013 (try
  again later); the client reconnects with backoff, and the precise merge stays possible.
  Other pages of the account are not affected, so a client that returns to many pages
  compacted together merges all of them; their archive loads wait for the single archive
  slot one after the other, they do not give up. Actor ids are checked before the archive
  is loaded, so an invalid upload costs no load.
- The daily maintenance only try-locks the archive lock of each uuid and skips a busy one
  until the next run.

#### Metrics and configuration

| Metric | Labels | Meaning |
|---|---|---|
| `document_operations` | | Histogram of the operations of the saved state, at each save |
| `document_operations_max` | | Operations of the largest active document |
| `document_compactions_total` | `result` | Compactions: `ok`, `aborted` (the page changed meanwhile), `error` |
| `document_archives` | | Archived epochs on disk |
| `document_archive_bytes` | | Bytes of the archived states on disk |
| `document_archive_transfers_total` | `result` | Transfers from an archive into the epoch that replaced it |
| `document_archives_untransferred` | | Archives whose changes could not be transferred yet |
| `document_archives_expired_total` | | Archives deleted after 183 days |

The sync event log gets `compacted`, `archive-transfer` and `archive-expired` events.

```yaml
mkdocs:
  history:
    warnOperations: 500000       # default
    compactOperations: 0         # 0 never compacts; 1000000 once the clients follow
    compactIntervalDays: 30      # default
    archiveDays: 183             # default
```

#### Clients

The clients must change before compaction is turned on (no compatibility path):

- **C1** (both): the archived-epoch protocol:
  - list `archived-epoch` in `hello.features`;
  - after a `hello` with an old epoch, send no `sync-request` or `presence` until
    `initial-content`; the old document stays editable and is persisted under the old epoch
    meanwhile;
  - answer `archived-epoch` with `archived-changes`: the changes since the union of the
    `archiveHeads` it has and its server heads (Android `encodeChangesSince`, web
    `Automerge.saveSince`);
  - answer `missing` with the changes since the `archiveHeads` it has (automerge-java 0.0.9
    has no `getChangeByHash`; web may use it, with the ancestors);
  - after a reconnect, upload again (the server drops what it has); after `error` with code
    `internal`, or `rate-limited` with close code 1013, reconnect with backoff;
  - take the diff base from `baseHeads` whenever `initial-content` has them; without
    `baseHeads`, take the coarse different-epoch path from the server heads;
  - take a new actor id at the switch to the new epoch (both clients do already).
- **C2** (Android): when handling `initial-content` fails, clear the sync state, close the
  connection and show the error, instead of keeping a connection that syncs nothing.
- **C3** (Android, done in its PR #264): keep the server heads current, not only when
  automerge-java reports the round as complete.
- **C4** (web, done in its PR #191): persist server heads that only an acknowledgement
  advanced.
- **C5** (both, done in the web client's PR #191 and the Android app's PR #264): with empty
  server heads, never rebase: keep a recoverable copy of the local document and warn.
- **C6** (Android): replace the single-hunk fallback above an edit distance of 1 000 with a
  line diff, and never delete server text that is not in the base.

C2 to C6 fix the different-epoch path, which still runs after a lost state and after an
archive expired. Both clients already take a new actor id when they switch epochs; the
transfer relies on that and the server checks it.

#### Open questions

- The thresholds: warning at 500 000, compaction at 1 000 000 operations, at most one
  compaction per page in 30 days, archives kept 183 days.
- A returning client with nothing new whose heads are not exactly the archive's `heads` still
  costs one load of the archive. An index of the archive's change hashes would avoid it.
- Content API edits against a revision of an archived epoch could be applied to the archive
  and transferred, instead of `409 unknown-revision`. Not planned: agents read and edit
  within seconds, and a compaction needs a page nobody has open.

## 10. Git integration

Optional, `git.enabled: false` by default. The backend commits only files it wrote
itself (document edits, created, renamed, deleted and uploaded files inside the docs
folder). It never stages anything else, so unrelated uncommitted changes in the
repository stay untouched.

### When it commits

Commits are batched per document:

| Trigger | Default | Setting |
|---|---|---|
| all users have left the document for N minutes | 5 | `git.commitAfterLeave` |
| no change for M minutes, even while clients are connected | 10 | `git.commitAfterIdle` |
| at most every K minutes during continuous editing | 60 | `git.commitMaxInterval` |
| server shutdown (SIGTERM) | always | |

Tree operations over REST (create, rename, delete, upload) are committed right away,
together with pending edits of the affected files.

The triggers are checked every 15 seconds. Before committing a document the backend
writes its current text to disk. The uncommitted change counts per document and user
are kept in `<stateDir>/git-pending.json`, so a crash or a restart does not lose the
attribution: the edits are committed by the triggers after the restart. The commit
includes only the paths of that document or tree operation (`git commit --only`), so
other staged or unstaged work in the repository is left as it is. The backend runs git
with `safe.directory=*`, because the repository may belong to another uid (an NFS
volume), and without commit signing or hooks.

### Authors

- The author of an edit commit is the user with the most Automerge changes in that file
  since the last commit, from the actor map. Name and email come from the user
  configuration (`displayName`, `email`). Without an email the backend uses
  `<username>@mkdocseditor.invalid`.
- The other contributors are added as `Co-authored-by: Name <email>` trailers.
- Changes by the **disk** actor do not count. A commit that holds only disk changes is
  not made, because those changes came from git or from someone outside the backend.
- A REST tree operation is authored by the user who made the request.
- Changes made with an app token add a `Via-App-Token: <token name> (Name <email>)`
  trailer per account and token, see [content-api.md](content-api.md) section 5.
- Changes made with an app token get commits of their own, so a commit never mixes the
  edits of people and agents. When an agent edits a document with uncommitted human
  changes, those are committed first, with the text right before the agent's edit. The
  agent's edits follow in a commit of their own: consecutive edits of the same token are
  one commit, made when the token has not edited the document for a minute
  (`AfterIdle` if that is shorter), or before the next commit of the document. Edits of
  people after the agent's edit are committed as usual. These commits are written from
  the exact texts without touching the work tree; the queue survives a restart
  (`git-snapshots.json` in the state folder). Servers with this list `history` in
  `features` of `GET /server-info/`.
- The committer is the backend (`git.committerName`, `git.committerEmail`).

Commit message: `Update guide/setup.md` (or `Create`, `Rename … to …`, `Move … to …`,
`Delete`, `Upload`), followed by the trailers. A move or rename lists the documents whose
references it updated in the body, see [references.md](references.md#10-git-audit-log-and-permissions).

### Push

`git.push: false` by default. When enabled, the backend runs `git push` after each
commit, to `git.remote` and `HEAD:git.branch` when they are set, otherwise to git's
default upstream. Credentials come from `git.oauth` (below), or from the environment and
mounted files (an SSH key with `GIT_SSH_COMMAND`, or a credential helper), never from
the repository. A failed push is logged once and retried after the next commit.

### Push with an OAuth2 application of the git host

With `git.oauth`, an admin connects the backend to the git host in the web app
(*Settings*): the backend gets an OAuth2 token, refreshes it on its own and pushes with it.
No password or personal token ends up in the deployment. Supported is `provider: forgejo`,
which also covers Gitea; the rest is the same for every git host (`internal/gitremote`,
interface `Provider`).

Setup:

1. Create a user on the git host for the backend (`git.oauth.user`), with write access to
   the wiki repository only, and not an admin.
2. Create an OAuth2 application, as that user or as an admin, a confidential client with the
   redirect URI `https://<wiki host>/api/git-remote/callback/`. Put its client id into
   `git.oauth.clientId` and its secret into `$MKDOCSREST_GIT_OAUTH_CLIENT_SECRET` or the file
   `git.oauth.clientSecretFile`.
3. The push remote must be an https URL on the git host (`git remote get-url --push`); the
   repository is taken from it, or from `git.oauth.repo`.
4. In the web app, an admin clicks *Connect* and approves at the git host as
   `git.oauth.user`. The git host asks for approval as whoever is signed in there. If that
   isn't `git.oauth.user`, sign out there first, or do this whole step in a private window.

The flow is the authorization code grant with PKCE (S256). `POST /admin/git-remote/connect/`
(step-up) returns the authorize URL; its `state` is kept in memory for 10 minutes and bound
to the admin's session. The git host redirects the browser to `GET /api/git-remote/callback/`,
which answers with a redirect to `/admin/settings?git-remote=connected`, or
`?git-remote=error&reason=…`. The callback refuses, and audits as `git.connect-refused`:

- another session than the one that started (`session`), or an unknown state (`state`);
- a user other than `git.oauth.user` (`wrong-user`, case-insensitive);
- an admin of the git host (`admin-user`), unless `git.oauth.allowAdmin`: a Forgejo grant has
  all rights of its user, Forgejo has no scopes;
- a user who may not push to the repository (`not-pushable`).

The tokens are stored in `auth.db`, sealed with a key derived from `auth.key`, and never
returned by the API. The backend refreshes the access token when it expires within 5 minutes
of a push, and at least once a day, so the refresh token (Forgejo: 730 hours,
`git.oauth.refreshTokenLifetime`) never runs out while the backend runs. Forgejo refresh tokens
are single use: the new pair is stored before it is used. When the git host refuses the refresh
token (the grant was removed), the state is `expired`, the event `git.refresh-failed` is
audited once, and pushes stop until an admin connects again. Other errors are retried.

git gets the token through a credential helper given with `-c` for the URL of the git host
only, after resetting the helpers configured for that URL. `git lfs push` uses the same helper.
Other hosts never see the token.

`DELETE /admin/git-remote/` (step-up) deletes the tokens. Forgejo has no revocation endpoint:
the grant stays at `grantsUrl` until the user removes it there. `GET /admin/git-remote/` shows
the state, the user, whether it may push (checked live), the last refresh and push and the
number of commits not pushed yet. After connecting, the backend pushes the waiting commits
right away.

### Git LFS

Images and other large files can be stored with [Git LFS](https://git-lfs.com): the
`.gitattributes` of the repository decides which (for example
`*.jpg filter=lfs diff=lfs merge=lfs -text`). The backend needs nothing else; the Docker image
contains `git-lfs`.

- Every git command of the backend gets the `filter.lfs.*` settings of `git lfs install`, so the
  repository works without a global git configuration. `filter.lfs.required` is set: without
  `git-lfs`, a commit of a file LFS should store fails instead of committing the file itself.
  The backend logs at the start whether the repository uses LFS and `git-lfs` is missing.
- With `git.push`, `git lfs push <remote> HEAD` runs before `git push`, to `git.remote` or the
  push remote of the branch (`origin` if none is set). If it fails, the commits are not pushed
  either: the remote never has commits whose files it cannot serve.
- The work tree holds the files themselves, so resources, thumbnails and the MCP tools read
  them as before. A clone made without `git-lfs` holds pointer files instead: the backend
  must run on a clone with the files (`git lfs pull`).
- Switching to LFS does not rewrite the history: files committed before stay ordinary git
  objects, and the commit hashes the backend stores stay valid.

## 11. Revision history

Based on the git history of each file. Requires `git.enabled`.

| Method | Path | Description |
|---|---|---|
| `GET` | `/document/{id}/history/?limit=100` | Commits that touched the file, newest first: `[{"revision","time","author","coAuthors":[…],"message","path","appTokens","agents","summary"}]`, details below. |
| `GET` | `/document/{id}/history/{revision}/content/` | The file content at that revision (`text/plain`), with LF line endings like the live text: a commit with CRLF comes back as LF, not byte for byte |
| `GET` | `/document/{id}/history/diff/?from={rev}&to={rev}` | Unified diff between two revisions (`text/plain`, empty if equal). `to` defaults to `current`, the live text; `from` may be `current` too. With `&format=json`: the structured diff below. |
| `POST` | `/document/{id}/history/{revision}/restore/` | Editors and admins only. The server sets the live document to the content of that revision. With a body `{"heading", "headingOccurrence"}` only that section, details below. |
| `GET` | `/document/{id}/blame/` | Who last changed each line, details below. |
| `POST` | `/document/{id}/history/{revision}/revert/` | Editors and admins only (write tokens too). Undoes only the change of that commit, later edits stay, details below. |
| `GET` | `/document/{id}/history/{revision}/revert/` | Every role. Checks the revert without changing anything, details below. |
| `GET` | `/document/{id}/changes/?since=seen` | What changed since the account last saw the page, details below. Needs no git. |
| `PUT` | `/document/{id}/seen/` | `{"seenToken"}`: marks what the account saw. Every role and read tokens. |

History entries:
- `path` is the file's path in that commit. The history follows renames back to the commit
  that created the file. A page deleted earlier at the same path was another document: its
  commits, and the commit that deleted it, are not in the history of the page created there
  later. Its revisions answer `404` like any revision outside the history.
- Authors (`author`, `coAuthors`) have `name`, `email`, `username`, `accountId`,
  `displayName`, `color` and `avatar`:
  - For accounts, the last four are the account's, as in the feed.
  - For other authors, `username` and `accountId` are empty, `displayName` is the git name,
    and `color` is derived from it.
- `appTokens` are the names of the app tokens (agents) from the `Via-App-Token` trailers.
  `agents` are the same as `[{"name", "accountId"}]`.
- `summary` (`{"linesAdded", "linesRemoved", "headings"}`) compares the commit with the text
  before it, like the summaries of the feed. It is computed once per commit and then cached.

The structured diff is `{"from", "to", "hunks": [...]}`. A hunk has:
- `heading`, `headingOccurrence` and `offset`: the anchor of the feed's ranges, on the text
  after the change. The heading is the one at or above the first changed line; for
  removals, the line above them. `offset` is `newStart` minus the line of the heading (it
  is negative when the context starts above the heading), or `newStart - 1` without a
  heading.
- `oldStart`, `oldLines`, `newStart`, `newLines`: as in a unified diff, 1-based. With 0 lines
  on a side, the start is the line before the hunk.
- `lines`: `[{"op": " "|"-"|"+", "text"}]`, without line breaks.

Hunks have 3 lines of context; changes closer than 6 lines share a hunk. Clients compute
word-level highlights themselves.

### Revert

`POST /document/{id}/history/{revision}/revert/` (no body) undoes the change one commit made
to the file and keeps everything edited since, like `git revert` for one file:

1. The uncommitted edits of the document are committed first, so the revert commit holds
   only the revert.
2. The server compares the file before and after the commit line by line and undoes each
   changed block in the live text. Edits next to a block do not matter; a block conflicts
   when its lines were changed or removed since, or the place to put removed lines back
   is gone.
3. Without conflicts the live text changes as an edit of the requesting account (connected
   clients get it as a normal change) and is committed right away as
   `Revert <12 hex> on <path>` with the body `This reverts commit <hash>.`, authored by
   the account; with an app token it has the `Via-App-Token` trailer.

Answers:
- `200` with the history entry of the revert commit.
- `409 revert-conflict`: nothing changed. `details.conflicts` are
  `[{"heading", "headingOccurrence", "line"}]`, 1-based lines of the live text with the
  heading anchor above them (`heading` null above the first heading); `details.headings`
  are the distinct headings, for a message like "conflicts in Setup".
- `409 nothing-to-revert`: the change is no longer in the document (reverted already, or
  undone by hand).
- `400` for the commit that created the file (delete the document instead); `404` for a
  revision not in the history of the document.

`GET` on the same path checks the revert without changing anything (servers with
`revert-check` in `features`): it runs the check of step 2 on the live text, uncommitted
edits included, and answers `200` with `{"possible": true}` or `{"possible": false, "code":
"nothing-to-revert" | "revert-conflict", "details": {...}}`, `details` as in the `409`.
`400` and `404` as for `POST`; readers may ask too. Clients ask when a history entry opens
and show the reason in place of the undo button. The answer goes stale when others edit,
so `POST` keeps its `409`s.

Clients should confirm a revert with every author of the commit (`author`, `coAuthors`
and `agents`). Since agent edits get commits of their own (section 10), the commit of an
agent's edit has only that agent's account. Servers with revert list `revert` in
`features` of `GET /server-info/`.

### Section restore

`POST /document/{id}/history/{revision}/restore/` with `{"heading": "Setup",
"headingOccurrence": 1}` (occurrence as in the hunk anchors, default 1) restores one
section: the heading and the lines below it up to the next heading of the same or a higher
level, subsections included. The rest of the live text stays, and so do the blank lines
between the section and the next one now. Uncommitted edits are
committed first, then the restore is committed as `Restore section "<heading>" of <path>
to <12 hex>`. `204` on success (also when the section is already as at the revision),
`409 section-not-found` with `details.in` = `revision` or `current` when that text has no
such section, `400` for an empty heading.

### Blame

`GET /document/{id}/blame/`:

```json
{"revision": "<seenToken>", "lines": 6, "blocks": [
  {"start": 1, "end": 3, "pending": false, "revision": "<40 hex>", "time": "…",
   "message": "Update guide/setup.md", "author": {…}, "agents": []},
  {"start": 5, "end": 5, "pending": true, "revision": null, "time": null, "message": null,
   "author": {…}, "agents": ["claude"]}]}
```

- git blame of the live text (following renames). Consecutive lines of the same commit are
  one block; `start` and `end` are 1-based and inclusive. The server keeps the blame of the
  committed file per HEAD and maps the live lines onto it with a line diff, so only the
  first request after a commit runs git blame (0.7 s for a page of 3000 lines with 3000
  commits on a local disk, 2 ms afterwards).
- `author` is the commit's author, in the form of the feed's authors. `agents` are the app
  tokens of the commit.
- `pending` lines differ from the last commit. Their `author` is the account that wrote
  most of the line's characters (from the authorship, the line end included), `agents`
  the app token it used; consecutive pending lines of the same account and token are one
  block. `author` is null when nobody known wrote it.
- `revision` is the text's revision: the blame belongs to that text, which may be a little
  behind the live text while it changes fast.
- Servers with blame and section restore list `blame` in `features` of `GET /server-info/`.

### Changed since you were here

The server keeps what each account last saw of each page: the text itself and its revision
(the `seenToken`, the same value as the content API's ETag: Automerge heads). Because the text
is stored, the starting point survives epochs, restarts and commits.

1. When a page opens, the client asks `GET /document/{id}/changes/`:
   `{"since", "seenToken", "authors", "hunks", "summary"}`.
   - `since` is `{"time", "seenToken"}`, or `null` if the account never saw the page. Then
     there are no hunks.
   - `hunks` (structured diff, as above) and `summary` lead from the seen text to the live
     text, including edits not yet written or committed.
   - `authors` are the accounts with Automerge changes after the starting point, in the
     order of their first change (feed author fields), each with `agents`: the names of the
     app tokens it made them with. Changes of the server (`:disk`, `:server`) do not count.
     Only when the document no longer has the starting point (a new epoch) they come from
     the feed and the commits after its time; then an edit session that started before it
     may add an earlier author.
2. The client shows the changes, then sends `PUT /document/{id}/seen/` with
   `{"seenToken": <seenToken of the answer>}`. The server stores the text of that revision,
   so an edit that landed while the user read is still new next time.

`?since=<seenToken>` compares with any revision instead; `since.time` is then the time of
its newest change.

Errors:
- An invalid token is `400`.
- A revision the document no longer has (after a new epoch) is `409 unknown-revision`.

What was seen follows pages through moves and is deleted with them.

A restore is applied as splices (the diff from the current text to the old one) by the
**server** actor, so connected clients simply see an edit, and it can be undone like any
other edit. The restore is committed right away with the requesting user as author:
`Restore guide/setup.md to <short revision>`. Pending edits of the document go into
the same commit, their authors as `Co-authored-by:` trailers.

A revision is a full or abbreviated commit hash (7 to 64 lowercase hex characters) that
appears in the history of the document. Anything else is 404. Without `git.enabled`
all history endpoints return 404.

History follows renames, but not copies: a new page starts empty and would otherwise
look like a copy of any other empty file. The backend follows a file back to the
commit that added it and continues with the old path only if that commit renamed it.

## 12. Changes from the previous protocol

The Automerge protocol before this version was never usable. It created a new document
for every message and read every frame twice. Version 1 keeps the message names
`initial-content` and `sync-request` and adds everything else. Clients must:

- send `hello` with a persisted actor id as the first message,
- load `documentState` instead of building their own document, and never write `content`
  as a whole,
- run a real sync loop (`generateSyncMessage`/`receiveSyncMessage`) instead of applying
  sync messages as changes,
- handle the presence, heartbeat, rename and delete messages and the close codes.
