# 3D models

Pages embed 3D models with the image syntax, like pictures:

```markdown
![Halter](teile/halter.stl)
![Halter](teile/halter.scad)
```

Clients show a PNG still of the model inline and open their interactive STL viewer on a tap.
The backend delivers both: the model as STL, and the still as a thumbnail. `.stl` files are
served as they are, `.scad` files ([OpenSCAD](https://openscad.org/)) are rendered to STL with
the OpenSCAD command line. The stills are drawn by the backend itself from the STL. The REST
details are in the [OpenAPI file](../openapi-description.yaml).

## Resources

| Extension | `mimeType` | `kind` |
|---|---|---|
| `.stl` | `model/stl` | `other` |
| `.scad` | `application/x-openscad` | `text`, so clients keep it editable as text |

Three fields of the resource objects in the tree say what works
([references.md](references.md) section 9):

| Field | `.stl` | `.scad` |
|---|---|---|
| `model` | always true | true while OpenSCAD rendering is on |
| `thumbnail` | true while model rendering is on | true while OpenSCAD rendering is on |
| `modelRevision` | always | while OpenSCAD rendering is on (only with `model: true`) |

Model rendering is on unless `server.models.disabled` is set. OpenSCAD rendering also needs
the `openscad` binary: without it at startup, the backend logs
`OpenSCAD not found (...): .scad files are not rendered, STL thumbnails still work` and
`.scad` files get `model: false` and `thumbnail: false`. Clients go by the fields, not by the
extension.

## Live reload

`modelRevision` is an opaque string that changes whenever `GET /resource/{id}/model/` and the
thumbnails of the resource would change. An open viewer reloads the model, keeping its camera,
when the tree it fetched after `tree-changed` has a new `modelRevision` for its resource;
inline stills reload too. Clients compare it for equality only and do not parse it.

- `.stl`: it changes with the size and modification time of the file.
- `.scad`: it changes with the file itself and with every file of the last render and of the
  `include`/`use` statements the backend finds now: included and used files, files of
  `import()` and `surface()` (known from the last render), and the places where an include
  was looked for in vain, so creating such a file changes it too.

It is the `ETag` of `/model/` without quotes (`"<modelRevision>"`), and the thumbnails have the
`ETag` `"<modelRevision>-<size>"`. A `.scad` file is a version behind when a render finds more
than the tree expected: the files of `import()` and `surface()`, which the `include` check
does not see (before the first render, or after they were added), or a changed file in a
library folder, which the file watcher does not see. When the key of a `/model/` or thumbnail
answer differs from the `modelRevision` in the tree, the backend rebuilds the tree 200 ms
later (several answers share one rebuild), so `tree-changed` carries the new value. It does so
once per version of the `.scad` file and key, so a value that stays different (a file changed
during the render) does not rebuild the tree on every request.

The files of the last successful render of a `.scad` file stay part of its revision across
versions of the file: after an edit that fails to render, an edit of an imported file still
changes it. That list lives in memory; after a restart it comes from the cached render of the
current version, if there is one. After a failed render, the revision also changes with the
files the `include` statements name, so a fix in an included file reloads the viewer, which
then shows the render or the new error.

Every change in the docs folder sends `tree-changed`: the file watcher rebuilds the tree on
every write, creation, removal and rename (also when only the content changed and the size
stayed the same), and changes made through the API rebuild it as well. Files whose name starts
with a dot are not watched, and neither are the folders of `server.models.libraryPaths` and
the libraries that come with OpenSCAD. A change there reaches the tree with the next tree
build, or when a client asks for the model or a thumbnail (the requests check the files every
time, and the answer rebuilds the tree as above). A viewer that is open on such a model does
not reload by itself.

Cost: the tree computes `modelRevision` when it is built, not when it is listed, so listing the
tree costs nothing extra. For each `.scad` version the backend keeps the list of its files in
memory; a tree build checks their sizes and modification times (one `stat` per file) and only
reads files (the `.deps` file and the `include` statements) when one of them changed, or for a
`.scad` file it has not seen yet. A render forgets the list of its `.scad` version, so the next
build takes the files the render found. During tree builds the `include` check reads no
`.scad` file larger than 4 MiB: such a file counts by its size and modification time, the
files it includes do not (the render itself reads it without that limit).

`features` of `GET /server-info/` contains `models` while model rendering is on (STL
thumbnails work, `/resource/{id}/model/` exists), and also `models-scad` while `.scad` files
are rendered by OpenSCAD. With `server.models.disabled`, neither is listed; `/model/` still
returns `.stl` files then.

## Endpoints

Both are `GET` and allowed for every role, like `/resource/{id}/content/`.

`GET /resource/{id}/model/` returns the model with `Content-Type: model/stl`:

- `.stl`: the file itself, binary or ASCII STL, with `Last-Modified`, ranges and the
  `modelRevision` of the file as `ETag`. When the file changed on disk and the tree does not
  know yet, that is the new `modelRevision`; the tree follows.
- `.scad`: the render, as OpenSCAD writes it (ASCII STL in OpenSCAD 2021), with an `ETag` and
  `Cache-Control: private, no-cache`.

`If-None-Match` with the `ETag` answers `304`.

`GET /resource/{id}/thumbnail/?size=256` returns a PNG with a transparent background whose
longer side is `size` pixels (64 to 1024, default 256, rounded up to 64, 128, 256, 512 or
1024, like image thumbnails). The camera looks from the front right and above with Z up, the
default view of OpenSCAD and most slicers; the model is a neutral blue grey with two lights.
Every size is cached on its own. The answer has an `ETag` and `Cache-Control: private,
no-cache`, since a `.scad` thumbnail also changes when a file it includes changes.

Answers:

| Status | `code` | When |
|---|---|---|
| 200 | | the model or the thumbnail |
| 304 | | `If-None-Match` matches the `ETag` |
| 404 | `not-found` | no resource with this id, or `model`/`thumbnail` is false for it |
| 422 | `model-render-failed` | OpenSCAD failed, the model uses files outside the docs folder (see Security), the STL is larger than `server.models.maxModelBytes`, or the file is no readable STL (thumbnails) |
| 422 | `model-render-timeout` | the render took longer than `server.models.timeout` |

Error answers (404 and 422) are the usual error JSON with `Content-Type: application/json`. `message` is OpenSCAD's output without its statistics
and `ECHO` lines, at most 20 lines and 2000 bytes, with paths relative to the docs folder, for
example:

```json
{
  "name": "Unprocessable Entity",
  "code": "model-render-failed",
  "message": "ERROR: Parser error: syntax error in file broken.scad, line 1\nCan't parse file 'teile/broken.scad'!"
}
```

A timeout is a 422 as well, not a 504: the backend is no gateway, and reverse proxies answer
504 for their own timeouts, which clients must not confuse with a model that is too complex.
Clients show the message of both codes to the editor of the model.

## Rendering and cache

Renders are cached in `<stateDir>/models/`:

| File | Content |
|---|---|
| `<source>.deps` | the files the last OpenSCAD run of a `.scad` file read (`openscad -d`) or looked for, as JSON |
| `<source>-<deps>.stl` | the STL render of a `.scad` file |
| `<source>-<deps>-<size>.png` | the thumbnail of a `.scad` file |
| `<source>-<size>.png` | the thumbnail of an `.stl` file |

`<source>` is a hash of the path, size and modification time of the model file. `<deps>` is a
hash of the paths, sizes and modification times of every file the render read, the `.scad`
file itself, its `include` and `use` files and the files of `import()` and `surface()`; a
missing file counts as missing, so adding it renders again. The places where an `include` or
`use` was looked for in vain before it was found count as missing files too, so a new file
next to the including file that shadows a library file renders again. A request reads the `.deps` file,
checks those files and uses the render when nothing changed. A changed file renders again and
removes the renders of older versions of that `.scad` file. The versions of the files are
taken before and after the run; when one changed while OpenSCAD ran (or a file only OpenSCAD
knew about is newer than the start of the run), the render is served once but not cached, and
the next request renders again. The cached STL is streamed from the file, not from memory. When the tree no longer has a
version of a model (deleted, moved, changed, also outside the server), its renders are removed.

A failed render (not a timeout) is remembered until the next change in the docs folder, at
most 10 minutes, so a broken model does not run OpenSCAD on every request, a fix in the wiki,
also in an included file, is tried at once, and a fix in a library folder after 10 minutes. Timeouts depend on the load and are tried again on the next request.

OpenSCAD runs as `openscad -o <tmp>/model.stl -d <tmp>/deps.d <absolute path of the .scad file>`
in the folder of the `.scad` file, so relative `include`, `use` and `import()` paths work.
Renders and thumbnails share `server.models.maxConcurrent` slots (default 2). Requests for the
same render share one run (singleflight); the run stops when every request for it has gone,
and goes on as long as one waits. A run longer than `server.models.timeout` (default 60 s) is
killed with its process group.

The thumbnails are drawn in Go from the STL (z-buffer, flat shading, 4× supersampling up to 256
pixels, 2× above). OpenSCAD's own PNG export needs an X server or an OpenGL context, which the
container does not have (`Unable to open a connection to the X server`), and drawing the stills
in the backend keeps Mesa and Xvfb out of the image. The STL is parsed as a stream into
single precision triangles (36 bytes each). STL files over `maxModelBytes` (256 MiB) or with
more than 3 million triangles (108 MB while drawing) get no thumbnail (422).

## Configuration

```yaml
server:
  models:
    disabled: false          # no .scad renders and no model thumbnails
    openscad: "openscad"     # a name in PATH or a path
    timeout: "60s"
    maxConcurrent: 2         # renders and thumbnails at the same time
    memoryLimit: 2048        # address space of openscad in MiB, -1 for none
    maxModelBytes: 268435456 # largest STL openscad may write and that gets a thumbnail
    libraryPaths: []         # folders outside the docs folder that .scad files may use
```

The Docker image contains OpenSCAD 2021.01 from Alpine (about 400 MB more). Build it with
`--build-arg OPENSCAD=false` to leave OpenSCAD out; `.scad` files are then not rendered and
`.stl` files still get thumbnails.

## Security

`.scad` files come from wiki editors, and OpenSCAD reads any file the backend can read:
`include <…>`, `use <…>`, `import("…")` and `surface("…")`. The backend limits that as follows.

What is protected:

- **Files outside the docs folder are refused.** Before OpenSCAD runs, the backend follows the
  `include` and `use` statements of the `.scad` file and of the `.scad` files they include
  (found with comments stripped and, since stripping does not know string literals, also in
  the raw text, so `x = "//"; include <…>` cannot hide one, and commented-out statements
  count as well), resolves them like OpenSCAD (next to the including file, then in the
  library folders) with symbolic links resolved, and refuses the file with 422 when one is an
  existing file outside the docs folder and the library folders. A name that is not found
  anywhere is no error, as in OpenSCAD, which only warns: its candidates are recorded as
  missing files, so adding one renders again. After the run, every file in the
  dependency file of `openscad -d` (that covers `import()` and `surface()` with computed
  paths, also files that do not exist) is checked the same way; with one outside, the render
  is thrown away, not cached and answered with 422; the message says "the model uses a file
  outside the docs folder" without the path. A `.scad` file that is itself a symbolic link out
  of the docs folder is refused, and so is a symbolic link that points nowhere (it could point
  out of the docs folder once its target exists).
- **Allowed folders** are the docs folder, `server.models.libraryPaths` and the libraries that
  come with OpenSCAD (`<prefix>/share/openscad/libraries` next to the binary, MCAD in the
  image), which are public files. `OPENSCADPATH` is set to exactly these library folders.
- **No server environment.** OpenSCAD gets a fixed `PATH`, a private empty `HOME` (also
  `XDG_*` and `TMPDIR`) in a temporary folder and `OPENSCADPATH`, nothing else, so variables
  such as `MKDOCSREST_AUTH_SECRET_KEY` do not reach it, and no user library folder or config
  of the backend's home applies.
- **No user strings as arguments.** The arguments are `-o`, `-d`, two paths in a temporary
  folder and the absolute path of the `.scad` file; an absolute path never starts with `-`.
  The docs and state folders are made absolute at startup, also when configured relative. No
  shell sees a path: the limit wrapper is
  `sh -c 'ulimit -v "$0" && ulimit -f "$1" && shift && exec "$@"'` with the paths as separate
  arguments.
- **Limits.** The timeout kills the process group, `memoryLimit` caps the address space of
  OpenSCAD (default 2 GiB) so a runaway model does not take the backend down with it,
  `ulimit -f` and a check after the run cap the STL at `maxModelBytes`, at most
  `maxConcurrent` renders run, and the error message is trimmed and has no server paths.

What is not protected:

- **OpenSCAD reads the file before it is refused.** The checks after the run see the
  dependencies only when OpenSCAD has read them. The content never leaves the backend (the
  render is discarded), but reading has side effects: a device or FIFO can block until the
  timeout, a huge file costs memory up to the limit. The `include` check before the run cannot
  see the computed paths of `import()` and `surface()`. The `include` check itself only reads
  regular files and refuses the model (422) when an included `.scad` file is a FIFO or a
  device, since it also runs during tree builds for `modelRevision`.
- **There is no kernel sandbox.** OpenSCAD runs as the backend's user with its permissions; it
  could write files where the backend may write, if a future OpenSCAD version gets a function
  for it. Its network access is not restricted either; OpenSCAD 2021 has no network
  functions, so a model cannot use it. The container is the isolation: run the backend with
  a read-only root file system and only the project and state volumes writable where
  possible. A seccomp or Landlock
  sandbox (or bubblewrap) would close this and is future work.
- **Error messages** contain what OpenSCAD prints about the model, including `assert` messages
  and the names of the files it read. They contain no server paths in the docs folder, and
  `ECHO` output is dropped.
- **Thumbnails run in the backend process**, outside `memoryLimit`: up to 108 MB of triangles
  plus the picture per render slot.
- **Denial of service** by wiki editors is limited by the timeout, the memory limit and the
  render slots, not prevented: an editor can keep the slots busy with slow models.
