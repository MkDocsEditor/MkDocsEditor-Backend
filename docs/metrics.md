# Metrics and the sync event log

The backend reports what it is doing in two ways:

- **Prometheus metrics** at `/metrics`: rates, durations and current values.
- **The sync event log**: one JSON line per Automerge event, for a log system such as Loki.

Metrics have no per-document labels, because that would create a time series for every document
that ever existed. The event log has the document path, so per-document questions ("which pages
were edited most") go there.

## Configuration

```yaml
server:
  metrics:
    enabled: true    # serve /metrics
    host: "0.0.0.0"  # default: server.host
    port: 9413       # default
    eventLog: true   # write the sync events to stdout
```

Both are off by default. The backend refuses to start if the metrics port cannot be opened.

`/metrics` has its own port and no authentication, and it contains usernames. Keep the port
inside your network: do not route it through the reverse proxy that publishes the API. The API
port does not serve `/metrics`.

The event log contains usernames and document paths, as the normal log does. It never contains
document text.

## Metrics

All metrics start with `mkdocseditor_`. The Go runtime (`go_*`) and process (`process_*`) metrics
are exposed too.

| Metric | Labels | Meaning |
|---|---|---|
| `build_info` | `version`, `commit` | Always 1 |
| `users_online` | | Distinct users with a document open |
| `document_connections` | `access` (`write`, `read`) | Open document websockets |
| `event_connections` | | Open events websockets |
| `documents_loaded` | | Documents in memory |
| `documents_dirty` | | Loaded documents with changes not on disk yet |
| `tree_items` | `type` (`section`, `document`, `resource`) | Items in the wiki |
| `git_pending_documents` | | Documents with uncommitted changes (only with git enabled) |
| `git_pending_changes` | | Uncommitted Automerge changes (only with git enabled) |
| `sync_messages_total` | `direction` (`received`, `sent`) | Automerge sync messages |
| `sync_bytes_total` | `direction` | Bytes of sync messages, before base64 |
| `sync_changes_total` | `user` | Automerge changes in messages that changed a document |
| `sync_apply_duration_seconds` | | Time to apply a sync message of a client |
| `sync_rejected_total` | `reason` | Messages not applied: `invalid-message`, `apply-failed`, `foreign-actor`, `read-only`, `too-large`, `rate-limited` |
| `presence_messages_total` | | Cursor and selection messages from clients |
| `external_changes_total` | `result` | File changes on disk merged into a document |
| `document_loads_total` | `result` | Documents loaded into memory |
| `document_load_duration_seconds` | | Time to load a document and merge its file |
| `document_state_corrupt_total` | | Saved states that could not be loaded (a new epoch started) |
| `document_flushes_total` | `result` | Writes to the file and the state directory, retried on error |
| `document_flush_duration_seconds` | | Duration of those writes |
| `document_state_size_bytes` | | Size of the saved Automerge state at each flush |
| `document_operations` | | Operations of the saved Automerge state at each save |
| `document_operations_max` | | Operations of the largest active document |
| `document_compactions_total` | `result` (`ok`, `aborted`, `error`) | Compactions of a history into a new epoch; `aborted` when the page changed meanwhile |
| `document_archives` | | Archived epochs on disk |
| `document_archive_bytes` | | Bytes of the archived states on disk |
| `document_archive_transfers_total` | `result` | Transfers of changes from an archived epoch into the epoch that replaced it |
| `document_archives_untransferred` | | Archives whose changes could not be transferred yet |
| `document_archives_expired_total` | | Archives deleted after their retention |
| `authorship_replays_total` | `mode` (`full`, `resume`) | Authorship replays in the background: the whole history, or from the snapshot |
| `authorship_replay_duration_seconds` | `mode` | Duration of those replays |
| `authorship_snapshots_rejected_total` | | Authorship snapshots that could not be used, so the whole history was replayed |
| `tree_rebuilds_total` | | Rebuilds of the item tree |
| `item_ids_created_total` | `origin` | New item ids: `server` (REST, MCP), `reservation` (offline creations), `external` (files that appeared outside the server), see [stable-ids.md](stable-ids.md) |
| `item_registry_write_errors_total` | | Failed writes of the item registry `items.db`; the rows are written again with the next change |
| `native_heap_bytes` | `state` (`in-use`, `free`) | Memory of malloc, mostly Automerge documents. `free` is kept by malloc and not yet returned to the system. Updated every minute, only in builds with glibc |
| `websocket_connections_total` | `type` (`document`, `events`) | Accepted websocket upgrades |
| `websocket_send_queue_full_total` | | Clients disconnected for not keeping up |
| `websocket_heartbeat_timeouts_total` | | Clients disconnected for missing heartbeats |
| `git_commits_total` | `result` (`ok`, `empty`, `error`) | Commit attempts |
| `git_commit_duration_seconds` | | Time to create a commit |
| `git_pushes_total` | `result` | Pushes |
| `git_remote_connected` | | 1 while the push credential of `git.oauth` is connected and not expired |
| `git_remote_refresh_expiry_timestamp_seconds` | | When the stored refresh token expires (Unix time) |
| `git_remote_refreshes_total` | `result` (`ok`, `error`, `expired`) | Token refreshes; `expired`: the git host refused the refresh token |
| `auth_events_total` | `type` | Audit log events, see [`auth.md`](auth.md) |
| `reservation_registrations_total` | `type` (`resource`, `document`, `section`), `state` (`registered`, `done`, `rejected`) | Items of `POST /reservations/`, see [`offline-resources.md`](offline-resources.md) |
| `reservation_bytes_received_total` | | Bytes of registered files received |
| `reservation_completions_total` | | Registered files completely received and written into the wiki |
| `reservation_renames_total` | `when` (`registration`, `completion`) | Registered items that got another path than requested |
| `reservation_link_rewrites_total` | | Links of uploaders that the rename worker pointed to the final path of a renamed file |
| `reservation_rejections_total` | `reason` | Rejected registrations and uploads (`too-large`, `quota`, `hash-mismatch`, ...) |
| `http_requests_total` | `method`, `route`, `status` | Finished requests |
| `http_request_duration_seconds` | `method`, `route` | Duration of requests, without websockets |

`result` is `ok` or `error` unless noted otherwise.

`route` is the route pattern, for example `/document/:id/`. A request that matches no route has
the route `unmatched`, and an unknown HTTP method is `other`, so clients cannot create new time
series. A websocket counts in `http_requests_total` when it closes, with status 101 if the upgrade
succeeded.

`GET /alive/` is not in the HTTP metrics and not in the request log, because a readiness probe calls
it every few seconds.

`process_resident_memory_bytes` minus `go_memstats_sys_bytes` is roughly the memory of
Automerge, which `native_heap_bytes` breaks down. The backend limits malloc to two arenas and
returns the free memory to the system every minute: Automerge documents are freed in Go
finalizers, and glibc kept that memory in per-thread arenas, so every load of a document made
the process bigger.

## Sync event log

With `eventLog: true`, each event is one JSON line on stdout. The normal log goes to stderr.

```json
{"time":"2026-11-05T10:12:01.52Z","type":"sync-event","kind":"changes-applied","path":"guide/setup.md","user":"alice","clientId":"c-7","actor":"8f3a...","changes":3,"bytes":412,"heads":1,"durationMs":0.84}
```

| `kind` | When |
|---|---|
| `client-joined`, `client-left` | A client opened or closed a document. Has `client`, `access`, `connections` |
| `changes-applied` | A sync message changed a document. Has `changes`, `bytes`, `actor`, `heads` |
| `sync-rejected` | A sync message was not applied. Has `reason`, the same values as `sync_rejected_total` |
| `external-change` | A file change on disk was merged. Has `reason` on failure |
| `flushed`, `flush-failed` | The document was written to its file and the state directory |
| `document-loaded`, `document-load-failed`, `document-unloaded`, `document-deleted` | The document entered or left memory |
| `state-corrupt` | The saved state could not be loaded, the document starts a new epoch |
| `compacted` | The history was compacted into a new epoch |
| `archive-transfer` | Changes of an archived epoch were carried over. Has `changes` (text changes) |
| `archive-expired` | An archived epoch was deleted after its retention |

`heads` above 1 means there are concurrent edits that no later change has merged yet. Sync messages
that change nothing and presence messages are only counted, not logged.

A LogQL query for Grafana:

```
{container="mkdocseditor-backend"} |= `"type":"sync-event"` | json | kind="changes-applied"
```
