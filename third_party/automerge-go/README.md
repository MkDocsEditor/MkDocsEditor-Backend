# automerge-go, patched

A copy of [automerge-go](https://github.com/automerge/automerge-go) at
`v0.0.0-20241030180337-6fb4f2d08244` (Automerge core automerge-rs 0.5.0), used through a
`replace` in the backend's `go.mod`. Tests and tools are left out. The C sources are unchanged;
the Go sources have additions (below).

## The patch

The prebuilt static libraries in `deps/` have the LLVM bitcode removed (`.llvmbc` and
`.llvmcmd` in the ELF libraries, `__LLVM,__bitcode` and `__LLVM,__cmdline` in the Mach-O
ones), with `strip-bitcode.sh`. Nothing else changed.

Why: since Go 1.27.4 (and 1.26.10), `go build` refuses cgo linker inputs that contain LTO
sections (golang/go#82572, "disallowed LTO section" in #cgo LDFLAGS). The bitcode is a second
copy of the code in LLVM's intermediate format that only link-time optimization reads. The
backend does not link with LTO, so the linker never used it: the backend binary is
byte-identical with the original and the stripped libraries (checked for linux/amd64, both
the dynamic build and the static build of the Docker image).

## Additions to the Go sources

Wrappers of functions the C library has and automerge-go does not expose. For the checks of
pages that clients create offline (docs/offline-resources.md section 7):

- `Doc.MissingDeps` (`AMgetMissingDeps`): the changes a document lacks. `Load` accepts a state
  whose changes depend on changes it does not have and silently holds those changes back.
- `Map.GetAll` (`AMmapGetAll`): all values of a key, so conflicting puts can be seen.

For the upload of changes against an archived epoch (docs/sync-protocol.md "Changes against an
archived epoch"):

- `LoadChange` (`AMchangeFromBytes`): one change from its bytes. `LoadChanges` applies the
  changes to an empty document, so it fails for every change that has dependencies.

For the rename worker, which tells links typed before the author saw a correction from later ones
(docs/offline-resources.md section 8):

- `Change.StartOp`, `Change.MaxOp` (`AMchangeStartOp`, `AMchangeMaxOp`): the counters of the
  operations of a change.
- `Doc.LastLocalChange` (`AMgetLastLocalChange`): the last change of the actor of the document.
- `Text.InsertedBy` (`AMlistGet`, `AMitemObjId`, `AMobjIdActorId`, `AMobjIdCounter`): the
  operations that inserted characters.

What these functions return: every `AMresult` goes through `wrap`, which frees it once, when the
last Go object that points into it is gone. Items, changes, object ids and the actor of an object id
are borrowed from their result, so the Go objects keep it and strings are copied before it can go.
`internal/collab/automergewrappers_test.go` runs them in a loop with garbage collections in between.

Keep them when updating.

## Why not upstream

automerge-go has had no change since October 2024 and has no fix for this. The backend stays
on Automerge core 0.5.0 (Automerge 2) on purpose: Automerge 3 was a lot slower in the
backend. See docs/sync-protocol.md section 1.

## Updating

Replace the files with those of the new automerge-go version, run `./strip-bitcode.sh`, and
check that `go vet ./...` and the tests pass with the current Go release.
