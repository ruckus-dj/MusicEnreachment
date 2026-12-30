# MeloTrove

Server application for managing a personal music library, intended primarily
for deployment on a NAS or another always-on local server. The application is
operated through a desktop-first web UI; it is not a desktop executable, and a
mobile-first interface is not a product goal.

## MusicBrainz release titles

MeloTrove uses the full edition title for matching, search, display, export,
the `ALBUM` tag and the `ALBUM_NAME` path token. For example, a Release named
`юность в стиле панк` with the comment `baby punk version` appears as
`юность в стиле панк (baby punk version)`. The original MusicBrainz fields
and IDs remain available in the provider cache.

On startup the server fills in missing suffixes on unchanged titles created
by matching when the exact binding, original source and accepted fields are
still available. It leaves local names and explicit edits alone. No rescan is
needed. Refresh the release if the cache lacks the comment. Re-run matching
to recalculate an old decision and republish to update existing files or paths.
Startup does neither automatically.

## Filesystem model

MeloTrove treats configured source directories as external inputs, not as
the managed library. Inventory and analysis only read sources; sources remain
separate from the writable output directory containing managed publications.
The separately enabled publication source-cleanup workflow may remove a source
file after successful publication, subject to its ownership and freshness checks.

Deleting a registered source root removes that root's inventory and cleans up
its managed staged analysis copies. It leaves the original source files and
the managed output library in place. This is separate from the optional
publication source-cleanup workflow.

A source root is registered by its absolute path on the server that runs
MeloTrove, never by a path on the browser workstation. Choose a processing mode
for each root: `in_place` reads the source directly; `staged` analyzes an audio
copy in a separate working directory configured in Settings. Source roots and
runtime paths are stored in the database, not in environment variables. A
successful scan reconciles inventory without changing managed publications.

On Windows, MeloTrove does not support SMB/UNC source roots such as
`\\server\share`. It rejects those paths before accessing the filesystem.

## Supported platforms and external tools

Target platforms are Linux and macOS (`amd64`, `arm64`) and Windows (`amd64`).
Windows `arm64` is not supported yet: the approved Chromaprint releases do not
provide a ready-made `fpcalc` binary for it.

During initial setup, the application downloads tools into a persistent tools
directory from these approved sources:

- `fpcalc`: https://github.com/acoustid/chromaprint/releases
- Numbered GPL releases of `ffmpeg` and `ffprobe`, Windows/Linux:
  https://github.com/BtbN/FFmpeg-Builds/releases
- GPL builds of `ffmpeg` and `ffprobe`, macOS:
  https://ffmpeg.martin-riedl.de/ — release builds only, no snapshots.

FFmpeg is developed by the [FFmpeg project](https://ffmpeg.org/); its source code
is available at https://github.com/FFmpeg/FFmpeg. MeloTrove does not bundle or
redistribute FFmpeg: Setup downloads a numbered release from its approved
third-party source and runs it as a separate executable.

## Development

Install these prerequisites:

- [Go 1.27](https://go.dev/doc/install);
- a C/C++17 toolchain for cgo: Xcode Command Line Tools on macOS, GCC/G++ on
  Linux, or the MSYS2 UCRT64 MinGW-w64 toolchain on Windows;
- [libvips](https://www.libvips.org/install.html) 8.14 or later with `pkg-config`
  development metadata and JPEG, PNG, TIFF, GIF, WebP and BMP loading support;
  install `libvips-dev pkg-config` on Debian/Ubuntu or `vips pkg-config` with
  Homebrew on macOS. BMP loading requires the ImageMagick loader. Windows CI
  builds a pinned, delegate-minimal dependency set using
  `task native:windows-vips` under MSYS2 UCRT64; see
  `tools/prepare-windows-vips.mjs` for its source archives and recipe, rather
  than using the upstream all-codecs SDK;
- [Node.js 24 LTS](https://nodejs.org/) with npm;
- [Task 3](https://taskfile.dev/docs/installation);
- [golangci-lint 2.14](https://golangci-lint.run/docs/welcome/install/);
- [Docker with Compose](https://docs.docker.com/engine/install/) for the local
  PostgreSQL deployment and deployment smoke checks;
- Native PostgreSQL runtime libraries for your platform when running integration
  tests without `TEST_DATABASE_URL`; the test helper downloads PostgreSQL 18
  binaries on first use and caches them. Docker is not needed for these tests.
  See the [embedded PostgreSQL runtime prerequisites](https://github.com/fergusstrange/embedded-postgres/blob/v2.0.0-alpha.3/docs/non-root.md).
- [pre-commit](https://pre-commit.com/#install) for the repository hook.

On macOS, if `pkg-config --cflags vips` reports a missing `libarchive`, install
`libarchive` with Homebrew if needed and expose its metadata in the build shell.

```sh
export PKG_CONFIG_PATH="$(brew --prefix libarchive)/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}"
pkg-config --cflags vips
```

Select the [project Go build cache](#go-build-cache) first.
Install locked frontend dependencies with `task frontend:install`, then run
`task build`, `task test`, `task generate`, or the complete `task verify` from
the repository root. Run `pre-commit install` on a fresh checkout to install
both `pre-commit` and `pre-merge-commit`. If only the standard pre-commit
hook is already installed, add the missing hook with
`pre-commit install --hook-type pre-merge-commit`. Inspect existing hooks
first and preserve custom hooks. Linked worktrees share the hooks directory.
Every commit,
including merges and documentation, must pass the full `task verify` through
the standard hook, including all tests, linters and deadcode. See the
[slot and light check rules](AGENTS.md#verification-and-coordination).
Automatic merge commits use `pre-merge-commit`. Merges finished with
`git commit` use `pre-commit`. The check runs even with no matching files.
A fast-forward creates no commit.

### Test runtime budget

After changing any tests, run the complete [`task test`](Taskfile.yml) on
the exact test set. The completed test stage of the mandatory hook's
`task verify` satisfies this requirement. Avoid a redundant run.

The target is **60 seconds total** across `go:test`, `frontend:test` and
`tools:test`. Measure one wall interval from the start of test setup
through final cleanup. Include compilation and downloads and report their
durations separately when measurable. Count concurrent work once. Record
the revision, elapsed time and results for all three suites. A Go summary
or the duration of the entire hook cannot supply the combined measurement.

There is no test count cap or automatic timeout. Failures still block the
commit. If over budget, keep necessary tests and open a concrete task for
optimization or review of lower-priority cases. Assess any coverage loss
before proposing removal. Never skip or delete tests automatically.
See the [current optimization task](docs/plans/todo/test-runtime-budget.md)
and [verification rules](AGENTS.md#verification-and-coordination).

### Unused code and CI

Run `task check:unused` from the repository root to check for unreachable
Go functions (`deadcode` v0.53.0), Go `unused` findings (`golangci-lint`), and
unused frontend files, exports, and types (Knip 5.88.1 in production mode).
Any finding or scan error fails `task check:unused` and therefore `task verify`.
With the pre-commit hook installed, either an unused-code finding or a failing
test blocks the commit. Both Go checks scan
`./cmd/server ./cmd/matching-replay ./internal/...` and
require the host's normal backend Go/cgo build configuration, including libvips.
`deadcode` analyzes only the host `GOOS`/`GOARCH` and build tags, so its results
are valid only for that configuration; neither Go check reports unused exported
Go types.
Shared Go test fixtures live in `backend/testsupport/`, outside that scope.
Imports from tests and the prototype do not count as production use in the
frontend scan. Keep test-only code in tests and demo-only code outside the
portable UI. The generated Orval exports are excluded from this scan.

GitHub Actions CI runs the full backend integration/native suite and production
frontend/backend builds on Linux (`amd64`, `arm64`), macOS (`amd64`, `arm64`) and
Windows (`amd64`). The full frontend JSDOM suite runs once in Linux amd64
`verify`, not again in every native job. These native jobs do not require Docker; a separate
Docker Compose smoke job checks the deployment.

Backend matching uses the vendored MIT-licensed RapidFuzz C++ library through
cgo. Linux binaries require the system C++ runtime (`libstdc++6` on Debian);
the supplied Docker image includes it. Normalization, transliteration, and
coverage penalties remain in Go.

Artwork preparation links to libvips through its C API. Source artwork is kept
unchanged up to 10000 pixels per side; publication uses an aspect-preserving
thumbnail fitting 2048×2048 without upscaling. Encoded downloads use private
temporary files, and Go does not allocate the original pixel raster. Native
decoders can still buffer pixels (notably BMP); this is not a hard RAM limit.
Linux runtime packages include `libvips42`; macOS needs the corresponding
Homebrew runtime. Windows builds stage the required DLL import closure beside
the executable. See `backend/THIRD_PARTY_NOTICES.md` and the staged native-source
materials for dependency provenance and distribution obligations.

For frontend development, `npm --prefix frontend run dev` starts Vite. Its
`/api` and `/health` requests are proxied to a backend listening on
`127.0.0.1:8080`, preserving the production same-origin request model without
CORS.

### Go build cache

Start a dedicated project shell at the repository root. Before manual Go
commands, Task runs or commits, select the project cache in that shell only.
Passing an empty environment to the helper ignores any inherited `GOCACHE`.

```sh
project_cache=$(node --input-type=module -e 'import { goCacheDir } from "./tools/run-go-tests.mjs"; console.log(goCacheDir({}))') &&
  test -n "$project_cache" && export GOCACHE="$project_cache"
```

Stop if setup fails. Worktrees with the same temporary directory share this
cache. The Go test runner measures it with `du -sk` before and after tests.
Above 12 GiB it clears the entire selected build cache, even an explicit
`GOCACHE`. Failed measurements skip cleanup. Manual Go commands and the final
build can grow the cache beyond that threshold.

Periodically, for example monthly, the owner can inspect the machine's shared
build cache in a separate shell outside the project with no project overrides.
Check `go env GOCACHE`, confirm the path belongs to the owner, and measure it
with `du -sh` on that path. If space is needed and all Go users and jobs are
idle, the owner can run `go clean -cache` there and recheck usage. Leave module
caches and other users' data alone. Never automate this with a background job
or clean the shared cache from the project.

### Application schema baseline

The application starts from a single embedded transactional baseline that
creates the current schema directly, without replaying development migrations
or converting old rows.

Databases created with earlier development migrations or baselines are not
upgraded. Point `DATABASE_URL` at a fresh database; recreate an existing one
only if its data is explicitly disposable. Do not edit Bun's migration-history
rows to bypass this boundary. For a disposable local test stand,
`task stand:reset` clears the stand's generated data but preserves
`test_stand/data/downloads`. Run it only from the checkout that owns the stand;
the Compose project name is shared across checkouts.
Baseline rollback refuses retained application state; regenerable cover
derivatives alone do not block it. Rollback never drops River's schema/history
or unrelated tables. Stop the server before manual rollback.

### Test stand lyrics

The application defaults to `Any`, which prefers synchronized lyrics and
accepts plain text. Every run on the primary test stand uses explicit
`Synced`. For each clean run, restore settings with the application stopped.
River starts before HTTP, so use the settings registry during restoration.
Read the policy with
`GetMediaPolicy`, change only `LyricsMode` to `"synced"`, save the full
policy with `SetMediaPolicy` and read it back. Start the application only
after confirming the mode and unchanged provider lists, order and intervals.

After startup and setup, confirm with `GET /api/settings/media-providers`
(200) before submitting work. To prepare a settings snapshot via HTTP,
read the same endpoint, then `PUT` the full JSON policy there (204) with
`lyrics_mode` set to `"synced"`. Repeat the GET and verify that `lyrics`,
`covers`, `artist_images` and `refresh_hours` are unchanged.

## Local launch

Run `task run` from the repository root to build the application and start it
with PostgreSQL through Docker Compose. `task run` launches Compose detached,
so it returns to the shell; the application is available at
`http://127.0.0.1:8080` by default. Stop it with `task stop`.

Compose uses `postgres:18`, which tracks the latest PostgreSQL 18 minor when the
image is pulled. Its data volume mounts at `/var/lib/postgresql`; PostgreSQL 18
stores its cluster in `18/docker` below that directory. An existing PostgreSQL 17
volume is **not automatically upgraded**: stop the old deployment and preserve its
data with an explicit dump/restore or `pg_upgrade` before using PostgreSQL 18.
Do not delete the old volume or assume a newly initialized empty cluster contains
the previous data. This upgrades PostgreSQL, not the MeloTrove schema described
above. See [deployment notes](docs/design/deployment.md#postgresql).

To use an external PostgreSQL instance, run `task build` and start
`./build/backend/server` with `DATABASE_URL` set to its PostgreSQL connection
URL.

The approved configuration model keeps environment variables limited to startup
bootstrap: `DATABASE_URL` plus optional `HTTP_BIND_ADDRESS` (an IP address,
default `0.0.0.0`) and `HTTP_PORT` (an integer from `1` through `65535`, default
`8080`). Use the runtime UI for other settings, including the log level and
external API keys. MeloTrove stores them in PostgreSQL.

Compose persists downloaded tools at `/var/lib/melotrove/tools` in the
`tools-data` volume. The image contains no bundled audio tools. Setup downloads
and verifies selected tools there from the approved sources. Compose bind-mounts
`${MELOTROVE_OUTPUT_DIR:-./music}` from the host at
`/var/lib/melotrove/output`; runtime settings store and the backend use only
this server/container path, never the host path. During Setup the output
directory must be empty; an existing library is not imported.

## Initial setup and managed tools

On a fresh database MeloTrove opens the one-time Setup Manager. It records the
current supported instance platform, requires an absolute writable tools path,
an absolute **empty** writable output path, an explicit publication format, and FFmpeg and Chromaprint
versions that were downloaded and verified. Completing Setup is
irreversible: a later configuration problem is shown as configuration health in
Settings and does not reopen Setup. Settings also edits runtime, provider and
logging configuration and manages verified tool versions through
explicit download, activation, deletion, and tools-root move operations.

For a self-hosted MusicBrainz server protected by HTTP Basic Auth, enter the
username and password in Setup or under Settings → MusicBrainz. Use the
server's HTTPS website address, without `/ws/2` or credentials in the URL.
In Settings, select **Save and check MusicBrainz** to apply and test the changes.
MeloTrove does not display saved credentials or carry them over to a different
MusicBrainz address.

When diagnosing a MusicBrainz failure, distinguish a temporary transport
failure before any response from an HTTP status. Only the former permits an
automatic retry of the same request. A later page or a separate lookup can
have its own delivery. Check the recorded reason, dispatch count and next
scheduled time before interpreting a queue retry as another HTTP request.
Do not clear delivery records or comparison errors to force a retry.

The tools root may contain unrelated files. MeloTrove writes and removes only
exact paths for managed versions recorded in PostgreSQL (`ffmpeg/<version>/` and
`fpcalc/<version>/`); it does not scan the tools root for unknown files or
delete them. An unknown file at an exact managed executable path requires
explicit overwrite confirmation. When moving a tools root, only recorded tool
files are copied and verified before switching the setting.

Tools recovery uses one OS lock file per staging root at
`.staging/.tools-execution`. An installation uses its recorded tools root; a
move uses its confirmed writable destination, so a copy-only move does not
need write access to the old root. Servers using the same database must see
the same tools filesystem with working file locks. Do not remove or replace
the staging root or its lock file while a tools operation is active or awaiting
recovery. If the lock cannot be acquired, recovery leaves the durable claim
and journal untouched.

Platform is immutable for an instance. Moving a PostgreSQL database to a
different OS/architecture leaves diagnostics and the UI available, but marks
readiness unsuccessful and blocks Setup/product operations. There is no automatic
platform migration: restore the recorded platform or initialize a separate
instance database. macOS Intel (`darwin/amd64`) can use the final compatible
release build offered by the approved source; if that source stops producing
Intel builds, no newer compatible release will be available.

The application API is an internal contract for the bundled web UI. Operational
probes are available at `/health/live` and `/health/ready`; the image healthcheck
uses readiness automatically. Runtime logs are structured JSON and every HTTP
response includes `X-Request-ID` for correlation.

## Source inventory

After Setup, the Sources screen (`#/sources`) registers server directories and
reads their inventory. Every path shown and accepted there belongs to the
machine running MeloTrove, and a root must be the absolute path of an existing
readable directory that overlaps neither the managed tools root nor the output
directory. The browser never reads the filesystem of the workstation it runs on,
and no file is uploaded to the server.

Mount host source directories into the container read-only. The base Compose
file contains no such mount; add one to the `app` service that maps an absolute
host directory to the same absolute container path, so that the operator
registers the path they already know:

```yaml
    volumes:
      - tools-data:/var/lib/melotrove/tools
      - ${MELOTROVE_OUTPUT_DIR:-./music}:/var/lib/melotrove/output
      - /srv/music/sources:/srv/music/sources:ro
```

Registering a root does not scan it. A scan starts only from the scan button and
runs as a background operation that reports the server stages `queued`,
`traversing` and `applying` instead of a percentage. It is refused while Setup is
incomplete, the instance platform is unsupported or mismatched, or another scan
of the same root is already active. The walk reads the
tree directly, does not follow symlinks and cannot leave the root.

The scan enumerates and stats files, then admits per-file analysis work for new or
changed locations; a separate **Analyze** action is not needed for a normal file.
`in_place` analyzes the read-only source directly. `staged` first makes one
managed temporary audio copy and analyzes that copy.

MeloTrove computes **SHA-256 first** for every new or changed file, including
files with no audio stream. A change in size or mtime detaches the location
from its previous variant. If hashing fails, the location stays unlinked and
analysis stops for that file. Copies with the same digest share one variant,
reuse current results and share the work for any missing analysis steps.

After hashing, the following steps can run in parallel.

- **Metadata** — reads source tags, lyrics and embedded artwork for later
  publication.
- **`ffprobe`** — one full probe collects all technical data in a single run on a
  regular file whose extension matches one of the thirteen approved audio
  extensions listed in [Deployment and first setup](docs/design/deployment.md);
  the extension comparison ignores case, while the stored relative path keeps the
  exact case of the file on disk. The result contains the container format and
  duration, every audio stream in stream-index order with its codec, profile,
  sample rate, sample format, bits per sample, channels, channel layout, bit rate
  and duration, the tags observed in the source (names uppercased, every value
  kept as its own entry and never split on `;` or `/`), and the unmodified
  `ffprobe` JSON. Non-audio streams such as an attached picture stay in that raw
  JSON. The result also records the analysis policy version, the `ffprobe`
  version that produced it, and the time of the analysis; an unknown technical
  value is shown as unknown, never as zero. A file without an audio stream stays
  in the inventory with its own status. A failed probe becomes a problem of that
  file with a safe reason and does not stop the other steps. Rescanning an
  unchanged file does not repeat the probe. **Retry** in Operations repeats the
  failed analysis steps without rerunning successful ones.
- **Chromaprint (`fpcalc`)** — the managed `fpcalc` runs without an explicit
  length argument and uses its built-in default of the first 120 seconds. The
  application adds no other limit and does not claim the fingerprint covers the
  whole file.

A successful fingerprint is kept even if the probe later fails.
The latest successful fingerprint is reusable by SHA-256. The `fpcalc`
version records which tool produced the fingerprint.
Fingerprint is not an identity: it participates in matching only
for a file whose selected successful current `ffprobe` confirmed exactly one
audio stream. A file with zero or several audio streams keeps its fingerprint and
provenance for reuse, while matching eligibility is shown neutrally as
unsupported/skipped, not as an error, and no retry is offered for that
eligibility.

Each step keeps its independently saved success, so an error in one step does not
discard the successful results of the others. The safe error is recorded on the
failed step, and the operator can retry exactly that step without repeating the
successful siblings. When the stored successful fingerprint was produced by a
different active `fpcalc` version, the operator can explicitly rerun only the
fingerprint of the current location with the current active `fpcalc`; while it
runs, and if it fails, the previous successful fingerprint and its provenance
remain readable. Activating another `fpcalc` version does not by itself reprocess
existing results.

Analysis applies the same freshness criterion as scan: a location is current when
its observed size and mtime match. In `in_place` mode tools read the source; in
`staged` mode they read a temporary copy in the configured work directory.
Analysis never creates, changes, or deletes files below a source root. The
application removes each staged copy when its readers finish. If cleanup fails,
the owned copy remains available for an explicit cleanup attempt.

Changing the output directory is blocked while execution is running or claimed.
It resets queued work and database references tied to the old output without
deleting physical files. The source inventory, saved analysis results, and staged
copies are independent of that reset.

After a successful scan observes changed size or mtime, the stored results no
longer describe the location and are replaced by new analysis.

MeloTrove uses AcoustID for identification and searches enabled Local and
MusicBrainz catalogs for matches. Main interface
parity was accepted under [Plan 13](docs/plans/done/13-main-interface-design-parity.md);
the [browser report](docs/reports/2026-11-18-plan13-browser-parity.md) records
what was verified and the limits of that verification.
Scheduled scans, automatic retry/backoff and a full re-analysis button remain
outside the current scan slice. Publication source cleanup is a separate,
explicitly enabled workflow, not a scan or analysis action.

Only a complete, successful scan updates the inventory. If a file, subtree or
root is unreadable, MeloTrove keeps the previous inventory for the entire root.
Losing the last path to a variant preserves its analysis, assignments, source
selection and current publications. A verified copy with the same SHA-256
restores access to the audio. Editing a root's path marks the existing inventory
stale: the UI keeps listing files with the path where they were found
(`inventory_path`) until a successful scan of the new path replaces them. Roots
can be added or deleted, but not disabled. Deleting a root, after explicit
confirmation of its path and record count, removes only that root's inventory
rows from the database: source files on disk and the managed output library stay
untouched. Publication source cleanup has separate explicit authorization and
does not run merely because a root was deleted.

## Security and network exposure

MeloTrove intentionally has no built-in authentication or authorization:
there are no users, sessions, API tokens, roles, or permissions. Every client
that can reach the backend has full access to all application operations. The
deployment operator is responsible for TLS, authentication, and network access,
for example with Caddy and Authentik forward-auth or another reverse proxy.

The bundled UI and API are expected to use the same origin; the application does
not enable CORS or trust identity headers supplied by a proxy. The default
Compose deployment publishes port 8080 only on `127.0.0.1`, which is suitable
for a reverse proxy running on the host. The standalone binary listens on
`:8080` on all interfaces, so do not expose it to an untrusted network without
an appropriate external access boundary.

The image currently runs with Docker's default user for straightforward NAS
volume compatibility. A deployment that manages host permissions can override
`user: "UID:GID"` in Compose after ensuring that the tools, work, output, and
database-adjacent mounts required by the app are writable by that identity.

To roll back the last application migration group, stop all application
instances and keep PostgreSQL running. Run `melotrove migrate rollback` with
`DATABASE_URL` pointing to the intended database. From a source checkout,
`task migrate:rollback` runs the same command with the normal server build
requirements. In the released Compose image, run
the commands below from the repository root, using the same Compose project
as the deployment. Use an image that supports `migrate rollback` and contains
the down-migrations for the installed schema.

```sh
docker compose -f deploy/compose/docker-compose.yml stop app
docker compose -f deploy/compose/docker-compose.yml run --rm --no-deps app migrate rollback
```

Rollback uses embedded down-migrations and does not start HTTP or background
workers. River's schema is managed separately. Starting the application again
reapplies pending application migrations.

## Generated files

Build output is always generated locally in `build/` and is never committed.
Task stages the frontend only transiently for Go embedding; those assets are
ignored as well. Commit source code, lockfiles, and generated API contracts
only — never build artifacts.

## Design documentation

- [Requirements](docs/design/requirements.md) describe the product boundary.
- [Decisions](docs/design/decisions.md) contain approved product and technical
  decisions.
- [Repository architecture](docs/design/repository-architecture.md) describes
  component responsibilities and runtime structure.
- [UI prototype](docs/app-design-react/README.md) explains how to transfer its
  UI and backport frontend changes without discarding prototype experiments.
- [Deployment and first setup](docs/design/deployment.md) explains server paths,
  read-only source mounts, managed tools ownership and platform recovery.
- [Plans](docs/plans/README.md) explain completed, executable, and future work.
