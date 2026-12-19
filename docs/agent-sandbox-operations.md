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
namespaces, all capabilities dropped, no further user namespaces
(`--disable-userns`, which needs bubblewrap 0.8 or newer), `/home` and the
runner's key not mounted, read-only root, `/workspace` the only writable
place besides a 256 MB tmpfs `/tmp`. A command that fails in the sandbox is
reported as failed; the runner has no code path that runs a command outside
bubblewrap.

Nothing of the runner's own process reaches the sandbox. bubblewrap stays
alive as PID 1 in there, and its environment and command line are readable
through `/proc/1`, so the runner starts it through a small trampoline (the
runner binary re-executing itself, `runner/trampoline.go`) with an empty
environment, and passes bubblewrap's options, which name host paths, on a
file descriptor instead of the command line. `kit-runner check`, and so
every install, fails if `/proc/1/environ` is not empty.

### Limits

Memory, process count and CPU come from a transient systemd user scope
around each command (`--limits auto|off|require`). **Limits fail closed:**
the installed service runs with `--limits require` and refuses to start
without a systemd user manager, and Kit never routes a session to a runner
that reports no limits, unless it is a `--host-root` development runner. The
listing shows such a runner as online and "not used".

Disk is held to a per-session budget for everything under `/workspace`
(2 GB by default) by two mechanisms, and it is worth knowing what each is:

- No single file can pass the budget: an `RLIMIT_FSIZE` set before
  bubblewrap starts, which code in the sandbox cannot raise. This is a
  kernel limit and is exact.
- While a command runs, the runner measures the directory ten times a
  second and kills the command when the total is over budget, or when the
  filesystem holding it has less than 512 MB free. This is a poll, not a
  quota: a command writing many files as fast as an SSD allows can
  overshoot by what it writes in one interval (about 100 MB in testing)
  before it dies. The result says it was killed for disk.

An unprivileged process cannot give a directory a hard quota. On a machine
where that matters, put the runner's state directory
(`/var/lib/kit-runner/state`) on its own filesystem: that is a hard outer
bound, and the free-space floor then protects only that filesystem.

`changed_files` never reads a file over the 25 MB transfer cap (it reports
the size, flagged oversize, with no hash) and stops when the session
closes. A file whose name is not valid UTF-8 is reported as unsyncable
instead of being listed under a mangled name.

### What Kit does not take a runner's word for

A runner is the tenant's machine, so Kit treats what it sends as untrusted:
it clips command output to the protocol's cap, refuses files over the cap,
checks every listed path is a clean relative path under the directory it
asked about, reduces the hostname and version a runner reports to hostname
characters before storing or showing them, reads at most a small message
from a runner except while a file it asked for is in transit, rate limits
pings, and ends a session itself at `expires_at` (status `expired`) so a
slot is never held by a session nobody closed.

Opening the socket takes a short-lived signed token, and that alone attaches
nothing: Kit sends a nonce with the upgrade, and the connection only becomes
the runner's (and replaces an older one) when its `hello` carries the
runner's signature over that nonce. A captured token cannot displace a
runner. The runner refuses a Kit URL that is not `https` unless it is on the
same machine, or `--insecure-dev` is given.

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
`kit-runner-linux-arm64`, `SHA256SUMS`, `VERSION`, and for a release a
`.sig` beside each binary. The build is reproducible: the same source,
version and Go give the same bytes, with no commit or date stamped in.

**Versions.** `cmd/kit-runner/VERSION` is the number of the release being
worked towards. A build is stamped with exactly that (`v0.2.0`) only when it
is a release: `RUNNER_VERSION` says so (the release workflow), or the
signatures published for that version verify against the binaries just
built, which proves the source is that release. Every other build is
`v0.2.0-dev.<commit>` (or `-dev.src.<hash of the runner's sources>` where
there is no git, as in the Docker build). So two different builds never
claim the same version, and only a plain `vX.Y.Z` is ever signed, offered
as an update, or self-updates.

**The Go version** is written in one place, `go.mod`. The script builds with
the `go` on the PATH and never downloads another (`GOTOOLCHAIN=local`); the
Dockerfile's runner stage is `golang:<that version>` (`ARG
RUNNER_GO_VERSION`, which `TestGoVersionHasOneSource` holds equal to
`go.mod`); the release workflow uses `go-version-file: go.mod`. If the stage
cannot build the runner, the image build fails: a deploy never ships
without runner binaries, and never waits on a toolchain download.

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
   `runner-v<version>` that matches `cmd/kit-runner/VERSION` (bump the file
   in the commit you tag). It attaches the binaries, checksums and
   signatures to a GitHub release. It never runs on a push to `main` and
   deploys nothing.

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

Because the private key is not on the server, a deploy cannot sign what it
builds. Once `cmd/kit-runner/release.pub` exists, the build (the script, and
so the Docker image) compiles that key in and fetches the `.sig` files
published for `cmd/kit-runner/VERSION`
(`https://github.com/mrdon/kit/releases/download/runner-<version>` unless
`KIT_RUNNER_RELEASE_URL`, or the Docker build argument `RUNNER_RELEASE_URL`,
says otherwise), keeping them only if they verify against the binaries it
just built. If the deployed source is that release, the deploy serves the
signed release; if not (no release yet, or the runner changed since), it
serves an unsigned `-dev` build that installs and runs but that no runner
updates to. A failed fetch is not a failed deploy.

**Until the owner creates the key pair, self-update is inert**, and says so:
the build prints a banner, Kit logs `SANDBOX RUNNER SELF-UPDATE IS INERT` at
startup, the console marks the downloads "(unsigned)", and each runner logs
`SELF-UPDATE IS OFF` when it starts.

The installed binary is `/var/lib/kit-runner/bin/kit-runner`, owned by the
`kit-runner` service user so the service can replace it
(`/usr/local/bin/kit-runner` is a symlink to it). An update is written
beside it, flushed to disk and renamed over it. A runner that cannot update
(an unsigned release, a binary it cannot replace) finds that out before
downloading anything and waits six hours before looking again, instead of
fetching the binary on every reconnect.

## Adding and removing a runner

An admin opens **Admin, Sandbox runners** in the console and gets a command
to paste on the machine:

    curl -fsSL -o kit-runner "https://<kit>/runner/kit-runner?arch=$(uname -m)" \
      && chmod +x kit-runner \
      && printf %s 'kitreg_...' | sudo ./kit-runner install --url https://<kit> --token-file -

The token works once, for one hour, and only for that workspace. It is a
credential, so it is shown only on that page: the `add_runner` tool (Slack
or MCP) answers with the link to the page and can neither create nor reveal
a token, which would otherwise sit in the conversation transcript. On the
machine it is piped to `install` (`--token-file -`, or a file, or
`$KIT_RUNNER_TOKEN`); there is no `--token` flag, because a command line is
visible to every user of the machine. `install`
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
development (`KIT_ENV=dev`) presence falls back to memory. If Redis is
configured but down, the listing still works (so a runner can still be
revoked): runners connected to that Kit process show as online and the rest
as "unknown".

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
