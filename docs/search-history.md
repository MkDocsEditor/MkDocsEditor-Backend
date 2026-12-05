# Search history

The backend keeps the search terms of each account, so every device of the account offers
the same history. Devices keep a local copy and work offline; they send their changes when
they are online again. `features` of `GET /server-info/` contains `search-history` on a
server with these endpoints.

The history lives in `activity.db` (table `search_history`), next to the pins.

## Endpoints

| Endpoint | Who |
|---|---|
| `GET /search-history/` | every account |
| `POST /search-history/sync/` | every account, readers and app tokens with the scope `read` too |

Both answer the history, the last used term first, at most 50:

```json
{"entries": [{"term": "monitor's back", "usedAt": "2026-12-05T14:08:55.123Z"}]}
```

`POST /search-history/sync/` takes the changes a device made since its last sync:

```json
{
  "entries": [{"term": "ugreen", "usedAt": "2026-12-05T13:00:00Z"}],
  "deleted": [{"term": "vesa", "deletedAt": "2026-12-05T13:05:00Z"}],
  "clearedAt": "2026-12-05T13:10:00Z"
}
```

All three are optional. Times are RFC 3339 and come from the device's clock. `usedAt` and
`deletedAt` are required: a missing one is a 400. At most 500 entries and 500 deletions per
sync.

## Merge rules

- A term is in the history if its newest use is later than its newest deletion and later
  than the newest clear. So a deletion on one device is not undone by an older use that
  another device sends later, and a newer use brings a deleted term back.
- Terms are the same if they differ only in case and white space. They are normalized to
  Unicode NFC, so a composed and a decomposed accent are the same term. The newest use
  decides the spelling that is shown.
- Times in the future count as now: a device clock that is ahead must not keep a term on top.
  So a resent change with a future time can move its term again.
- Empty terms and terms longer than 200 characters are skipped, without an error, so a
  device never gets stuck on a change it cannot send.
- Sending the same changes again changes nothing (except future times, see above). A device
  may resend until it gets an answer.
- Only the 50 last used terms are kept. Older terms are forgotten, not deleted: a device that
  still sends one brings it back.
- Deletions are kept for 90 days, so a device that was offline that long can still send old
  uses without bringing deleted terms back. At most the 1000 newest deletions per account are
  kept; an older one is forgotten, and an old use can bring its term back. A clear is kept
  forever (one time per account).

After a sync that changed something, the events websocket sends
`{"type": "search-history-changed"}` to the connections of that account
([sync-protocol.md](sync-protocol.md)). The device that synced gets it too.

## What a client does

1. Keep the history locally and an outbox of changes: each search (`term`, `usedAt`), each
   deletion (`term`, `deletedAt`), a clear (`clearedAt`, only the newest one).
   A deletion must be later than the use it removes, also when the device clock is behind:
   `deletedAt` is the later of the device's now and the shown `usedAt` of that term plus
   1 ms. Likewise `clearedAt` is the later of now and the newest shown `usedAt` plus 1 ms.
   Otherwise the server keeps the use and the term comes back.
2. Show the local history at once: the last server answer with the outbox applied on top.
3. When online, send the outbox with `POST /search-history/sync/`, right after a search or
   batched. A 200 means every change in the request was applied (in one transaction):
   remove exactly what was sent from the outbox, keep what was added while the request ran,
   then replace the local history with the answer. A failed or unanswered sync keeps the
   outbox for the next try.
4. On `search-history-changed`, on reconnect and at start: sync (an empty outbox is fine,
   `{}`) or `GET /search-history/`.
5. The outbox belongs to an account. On logout, and when a kiosk switches to another user,
   do not send it under the other account's session. The history of a kiosk is the history
   of the user it acts for.
