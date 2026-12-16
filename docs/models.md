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

Two fields of the resource objects in the tree say what works
([references.md](references.md) section 9):

| Field | `.stl` | `.scad` |
|---|---|---|
| `model` | always true | true while OpenSCAD rendering is on |
| `thumbnail` | true while model rendering is on | true while OpenSCAD rendering is on |

Model rendering is on unless `server.models.disabled` is set. OpenSCAD rendering also needs
the `openscad` binary: without it at startup, the backend logs
`OpenSCAD not found (...): .scad files are not rendered, STL thumbnails still work` and
`.scad` files get `model: false` and `thumbnail: false`. Clients go by the fields, not by the
extension.

`features` of `GET /server-info/` contains `models` while model rendering is on (STL
thumbnails work, `/resource/{id}/model/` exists), and also `models-scad` while `.scad` files
are rendered by OpenSCAD. With `server.models.disabled`, neither is listed; `/model/` still
returns `.stl` files then.

## Endpoints

Both are `GET` and allowed for every role, like `/resource/{id}/content/`.

`GET /resource/{id}/model/` returns the model with `Content-Type: model/stl`:

- `.stl`: the file itself, binary or ASCII STL, with `Last-Modified` and ranges.
- `.scad`: the render, as OpenSCAD writes it (ASCII STL in OpenSCAD 2021), with an `ETag` and
  `Cache-Control: private, no-cache`. `If-None-Match` with the `ETag` answers `304`.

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
| 422 | `model-render-failed` | OpenSCAD failed, the model uses files outside the docs folder (see Security), or the file is no readable STL (thumbnails) |
| 422 | `model-render-timeout` | the render took longer than `server.models.timeout` |

The 422 answers are the usual error JSON. `message` is OpenSCAD's output without its statistics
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
| `<source>.deps` | the files the last OpenSCAD run of a `.scad` file read (`openscad -d`), as JSON |
| `<source>-<deps>.stl` | the STL render of a `.scad` file |
| `<source>-<deps>-<size>.png` | the thumbnail of a `.scad` file |
| `<source>-<size>.png` | the thumbnail of an `.stl` file |

`<source>` is a hash of the path, size and modification time of the model file. `<deps>` is a
hash of the paths, sizes and modification times of every file the render read, the `.scad`
file itself, its `include` and `use` files and the files of `import()` and `surface()`; a
missing file counts as missing, so adding it renders again. A request reads the `.deps` file,
checks those files and uses the render when nothing changed. A changed file renders again and
removes the renders of older versions of that `.scad` file. When the tree no longer has a
version of a model (deleted, moved, changed, also outside the server), its renders are removed.

A failed render (not a timeout) is remembered until the next change in the docs folder, so a
broken model does not run OpenSCAD on every request, and a fix, also in an included file, is
tried at once. Timeouts depend on the load and are tried again on the next request.

OpenSCAD runs as `openscad -o <tmp>/model.stl -d <tmp>/deps.d <absolute path of the .scad file>`
in the folder of the `.scad` file, so relative `include`, `use` and `import()` paths work.
Renders and thumbnails share `server.models.maxConcurrent` slots (default 2). Requests for the
same render share one run (singleflight); the run stops when every request for it has gone,
and goes on as long as one waits. A run longer than `server.models.timeout` (default 60 s) is
killed with its process group.

The thumbnails are drawn in Go from the STL (z-buffer, flat shading, 4× supersampling up to 256
pixels, 2× above). OpenSCAD's own PNG export needs an X server or an OpenGL context, which the
container does not have (`Unable to open a connection to the X server`), and drawing the stills
in the backend keeps Mesa and Xvfb out of the image. STL files over 256 MiB or with more than
5 million triangles get no thumbnail (422).

## Configuration

```yaml
server:
  models:
    disabled: false          # no .scad renders and no model thumbnails
    openscad: "openscad"     # a name in PATH or a path
    timeout: "60s"
    maxConcurrent: 2         # renders and thumbnails at the same time
    memoryLimit: 2048        # address space of openscad in MiB, -1 for none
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
  `include` and `use` statements of the `.scad` file and of the `.scad` files they include,
  resolves them like OpenSCAD (next to the including file, then in the library folders) with
  symbolic links resolved, and refuses the file with 422 when one is outside the docs folder
  and the library folders, or is not found in them. After the run, every file in the
  dependency file of `openscad -d` (that covers `import()` and `surface()` with computed
  paths, also files that do not exist) is checked the same way; with one outside, the render
  is thrown away, not cached and answered with 422. A `.scad` file that is itself a symbolic
  link out of the docs folder is refused.
- **Allowed folders** are the docs folder, `server.models.libraryPaths` and the libraries that
  come with OpenSCAD (`<prefix>/share/openscad/libraries` next to the binary, MCAD in the
  image), which are public files. `OPENSCADPATH` is set to exactly these library folders.
- **No server environment.** OpenSCAD gets a fixed `PATH`, a private empty `HOME` (also
  `XDG_*` and `TMPDIR`) in a temporary folder and `OPENSCADPATH`, nothing else, so variables
  such as `MKDOCSREST_AUTH_SECRET_KEY` do not reach it, and no user library folder or config
  of the backend's home applies.
- **No user strings as arguments.** The arguments are `-o`, `-d`, two paths in a temporary
  folder and the absolute path of the `.scad` file; an absolute path never starts with `-`.
  No shell sees a path: the memory limit wrapper is `sh -c 'ulimit -v "$0" && exec "$@"'` with
  the paths as separate arguments.
- **Limits.** The timeout kills the process group, `memoryLimit` caps the address space of
  OpenSCAD (default 2 GiB) so a runaway model does not take the backend down with it, at most
  `maxConcurrent` renders run, and the error message is trimmed and has no server paths.

What is not protected:

- **OpenSCAD reads the file before it is refused.** The checks after the run see the
  dependencies only when OpenSCAD has read them. The content never leaves the backend (the
  render is discarded), but reading has side effects: a device or FIFO can block until the
  timeout, a huge file costs memory up to the limit. The `include` check before the run cannot
  see the computed paths of `import()` and `surface()`.
- **There is no kernel sandbox.** OpenSCAD runs as the backend's user with its permissions; it
  could write files where the backend may write, if a future OpenSCAD version gets a function
  for it. Its network access is not restricted either; OpenSCAD 2021 has no network
  functions, so a model cannot use it. The container is the isolation: run the backend with a read-only root file system
  and only the project and state volumes writable where possible. A seccomp or Landlock
  sandbox (or bubblewrap) would close this and is future work.
- **Error messages** contain what OpenSCAD prints about the model, including `assert` messages
  and the names of the files it read. They contain no server paths in the docs folder, and
  `ECHO` output is dropped.
- **Denial of service** by wiki editors is limited by the timeout, the memory limit and the
  render slots, not prevented: an editor can keep the slots busy with slow models.
