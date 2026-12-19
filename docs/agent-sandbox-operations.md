# Sandbox runners: building, releasing and running them (R1 as built)

`docs/agent-sandbox.md` is the design. This is how the R1 code is laid out
and operated. It covers the runner and Kit's side of it; kept files,
library scripts and resume after a reconnect are later phases.

## Where things are

| Piece | Where |
|---|---|
| The runner binary (`install`, `uninstall`, `register`, `run`, `check`, `version`, release tooling) | `cmd/kit-runner/` |
| Runner logic: identity, bubblewrap, sessions, files, image cache, self-update, install | `internal/sandbox/runner/` |
| Wire protocol shared by both sides (paths, methods, limits, path validation) | `internal/sandbox/proto/` |
| Kit side: registration, `/runner/stream`, routing, presence, revocation, downloads, admin tools, console API, the `agents.Sandbox` implementation | `internal/sandbox/` |
| Tables `runners`, `sandbox_sessions`; token kind `runner_registration` | `internal/database/migrations/160_runners.sql` |
| Console page (Admin, Sandbox runners) | `web/console/src/pages/Runners.tsx` |

`cmd/kit-runner` imports only `internal/sandbox/runner`, `internal/sandbox/proto`
and `internal/buildinfo` from this module: no database, no Kit apps.

Agent runs get their sandbox from `sandbox.Default()`, which returns an
`agents.Sandbox`. With no runner online for the tenant, or none with a free
slot, `Open` returns `agents.ErrNoRunner` at once; it never queues.

## The two root modes

What a sandbox sees as `/` is one of two things, and the difference matters.

- **Image mode (the default, and the only mode for production).** `/` is a
  versioned root image: Debian slim with python3, pandas, openpyxl, pypdf and
  common tools, nothing else. The runner fetches `/runner/image?version=<v>`
  from Kit with its own credentials, checks the tarball against the sha256
  Kit gave it in `session.open`, unpacks it once into its cache and mounts
  it read-only. Nothing of the host's filesystem is in view.
- **Host-root mode (`kit-runner run --host-root`: development and tests
  only).** `/usr` and a few entries of `/etc` of the machine itself are
  bound read-only instead of an image. It exists so `make dev` and the test
  suite need no image. The runner logs a warning at start, reports
  `root_mode: host` to Kit, and the console shows the runner as
  "development mode". Never install a real runner this way: agent code would
  see whatever is installed on the machine.

Everything else is identical in both: no network, own PID/IPC/UTS/user
namespaces, all capabilities dropped, `/home` and the runner's key not
mounted, read-only root, `/workspace` the only writable place besides a
tmpfs `/tmp`. A command that fails in the sandbox is reported as failed; the
runner has no code path that runs a command outside bubblewrap.

Per-session memory, process and CPU limits come from a transient systemd
user scope around each command (`--limits auto|off|require`). Where there is
no systemd user manager the runner still runs, reports `limits: none`, and
the console marks it "no memory limits".

## Building the sandbox image

    make runner-image IMAGE_VERSION=2026.12.1     # needs Docker; about 110 MB
    # -> dist/runner-images/2026.12.1.tar.gz, and its sha256

The contents are `scripts/runner-image/Dockerfile`. Docker only assembles
the filesystem; nothing runs as a container afterwards. Images are immutable:
to add a package, build a new version. Tell Kit where they are:

    KIT_RUNNER_IMAGE_DIR=/path/to/runner-images   # holds <version>.tar.gz
    KIT_RUNNER_IMAGE=2026.12.1                    # what sessions use by default

Without these, a session on a production (image-mode) runner fails to open
with a clear error; host-root runners do not need them. Production needs the
tarball on storage the Kit container can read (a Dokku storage mount); that
is an owner step and is not done.

To try the real image through the whole stack:

    KIT_RUNNER_TEST_IMAGE=$PWD/dist/runner-images/2026.12.1.tar.gz \
      go test -run TestRealSandboxImage ./internal/sandbox/

## Building and releasing the runner

    make runner-dist     # -> dist/runner/

writes static (`CGO_ENABLED=0`) `kit-runner-linux-amd64` and
`kit-runner-linux-arm64`, `SHA256SUMS`, `VERSION`, and a `.sig` beside each
binary when a signing key is available. The version is
`cmd/kit-runner/VERSION`. The build is reproducible: the same source, version
and Go toolchain (pinned to go1.25.1 in the script) give the same bytes, with
no commit or date stamped in.

Three things run that same script:

1. **`make runner-dist`**, by hand.
2. **The Docker image build** (`Dockerfile`), so every deploy of Kit carries
   the runner built from the same commit in `/usr/local/share/kit-runner`.
   Kit serves it from disk:

       GET /runner/kit-runner?arch=amd64|arm64    (default amd64; x86_64 and aarch64 accepted)
       GET /runner/kit-runner.sha256              SHA256SUMS
       GET /runner/kit-runner.sig?arch=           detached signature, 404 if unsigned
       GET /runner/kit-runner.json?arch=          {version, arch, sha256, signature}

   `KIT_RUNNER_DIST_DIR` overrides the directory (locally it falls back to
   `dist/runner`).
3. **The `Runner release` GitHub workflow**
   (`.github/workflows/runner-release.yml`), on a pushed tag
   `runner-v<version>` that matches `cmd/kit-runner/VERSION`. It attaches the
   binaries, checksums and signatures to a GitHub release. It never runs on a
   push to `main` and deploys nothing.

### Signing and self-update

A release signature is ed25519 over the version, the architecture and the
binary's sha256. A runner self-updates only when all of these hold: a public
key was compiled into it, it is idle, Kit offers a strictly newer
`vX.Y.Z`, and the signature verifies against the compiled-in key. A runner
built without a public key never self-updates.

    kit-runner release-keygen    # prints KIT_RUNNER_SIGNING_KEY and KIT_RUNNER_UPDATE_PUBKEY

- The **public** key goes into the binaries: commit it as
  `cmd/kit-runner/release.pub`, or set `KIT_RUNNER_UPDATE_PUBKEY` at build.
- The **private** key is the repository secret `KIT_RUNNER_SIGNING_KEY`,
  read only by the release workflow. It should not be on the Kit server: a
  compromised Kit could then sign a runner for every office machine.

Because the private key is not on the server, the binaries a deploy builds
are unsigned unless the build is told where the release is: with the Docker
build argument `RUNNER_RELEASE_URL` (a GitHub release's download URL) the
build fetches that release's `.sig` files and keeps each one only if it
verifies against the binary it just built. Without it the deployed binaries
install and run normally but runners will not self-update to them, and the
console marks the downloads "(unsigned)". Until the owner creates the key
pair, everything is unsigned and self-update is inert.

## Adding and removing a runner

An admin opens **Admin, Sandbox runners** in the console (or uses the
`create_runner_registration_token` tool, in Slack or over MCP) and gets a
command to paste on the machine:

    curl -fsSL -o kit-runner "https://<kit>/runner/kit-runner?arch=$(uname -m)" \
      && chmod +x kit-runner && sudo ./kit-runner install --url https://<kit> --token kitreg_...

The token works once, for one hour, and only for that workspace. `install`
checks that the machine can sandbox at all (`kit-runner check`), creates a
`kit-runner` system user, registers, and installs a systemd service.
`install --user` does the same for the current account with no sudo;
`install --dry-run` prints the plan and changes nothing.

Revoking, from the same page or `revoke_runner`, closes the runner's socket
at once and refuses its key from then on; the service exits with status 77
and systemd does not restart it. `revoke_runner` with `scope: registrations`
cancels unused tokens; `scope: all` revokes every runner in the workspace.

Runners need Redis on Kit (`REDIS_URL`), which is where presence lives. With
no Redis, registration answers 503 and the console says runners are off. In
development (`KIT_ENV=dev`) presence falls back to memory.

## Local development

`make dev` starts a local runner beside Kit (`scripts/dev-runner.sh`; `make
dev-runner` runs just that). It builds `kit-runner`, asks the dev Kit for a
token (`POST /runner/dev-token`, mounted only with `KIT_ENV=dev` and answered
only to loopback), registers into `.dev-runner/` and runs with `--host-root`.
Without bubblewrap it says so and does nothing.

## Tests

    go test ./internal/sandbox/...  ./cmd/kit-runner/

Tests that need bubblewrap skip with a message where it is missing or
blocked (`kit-runner check` says why). Kit-side tests use Redis when one
answers at `REDIS_URL` and in-memory presence otherwise; only
`TestRedisPresenceExpires` needs Redis outright.
