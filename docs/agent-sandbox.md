# Agent sandbox — kit-runner, kept files and library scripts

Status: **R1 to R4 built** on the `agent-sandbox` branch.
What R4 built, and where it differs from section 5, is in
`docs/agent-sandbox-operations.md` under "Library scripts". What R3 built is
under "As built (R3)" at the end of section 2.
Written 2026-12-19, split out of `docs/agent-swarm.md` so it can be built as a
**separate track, in parallel**, by its own agent. Code references checked against
`main` at `4ddb2f3`.

## How to build this track

It touches almost nothing the swarm phases touch. The one seam is the `Sandbox`
interface, which the swarm's P1 defines and fakes.

**Owns** (no one else edits these while the track runs):

- `cmd/kit-runner/` (the runner binary)
- `internal/sandbox/` (Kit side: protocol handler at `/runner/stream`, routing,
  sessions, the runner implementation of `Sandbox`)
- `internal/filestore/` (`Blobstore`, `FileService`) and `internal/scripts/`
- its own migrations (see below), its MCP and agent tools, its console page

**Touches outside, in small, separate commits:** `cmd/kit/` wiring, registering the
workspace tools, `scheduler` resume-on-boot (R3), CLAUDE.md.

**Migrations:** goose numbers collide between parallel branches. Number this track's
migrations last, just before each merge, and rebase onto `main` first.

**Phases** (each ends with `make prepush` passing and a commit):

| Phase | Scope | Done when | Don's steps |
|---|---|---|---|
| R0 | Run `dist/runner-spike.sh` on each office machine | All checks pass | Run it, paste the output |
| R1 | Runner binary, registration, WebSocket protocol, bwrap sandbox, Redis presence; the `Sandbox` implementation; `make dev` starts a local runner | An integration test opens a session on a local runner, runs `python3 -c 'print(1)'`, moves a file in and out, closes it; a revoked runner is cut off | none |
| R2 | File store (tables, `Blobstore`, sync back, file tools on both surfaces); workspace tools in agent runs | An agent run writes `keep/agent/x.csv`; the next run sees it in its index and reads it; sync-back rejects `..`, symlinks and over-cap files | Needs swarm P1 merged |
| R3 | Surviving deploys: grace period, outbox, resume on boot, graceful shutdown, owner lease | A test kills Kit mid-`exec`; after restart the run resumes in the same sandbox and gets the result once | Check Dokku's nginx passes WebSockets (believed default) |
| R4 | Library scripts and scheduled scripts | A scheduled script runs with no LLM call; 3 failures in a row alert | none |
| R5 | Install on office machines | `kit-runner install` on each; runs show up in `list_runners` | Install, give each a registration token |

Later, not in this track: memory as files (the swarm keeps memory as rows for now),
allow-listed egress, gVisor, DigitalOcean Spaces.

## What this is

Claude Code is useful because it writes a throwaway script, runs it, reads the output
and fixes it. Agents granted the workspace tools get the same: a real Linux sandbox,
real Python, real files. Kit runs the loop, so any model that can call tools can use it.

## 1. The sandbox: kit-runner on machines the tenant owns

Untrusted code never runs on Kit's server. That server also hosts other apps (Synapse,
chat bridges, a vault), so a sandbox escape there would reach far more than Kit.
Instead, a tenant installs `kit-runner` on spare Linux machines it owns (for Gravity,
dormant office computers). This is the CI self-hosted runner pattern (Buildkite, GitHub
Actions, GitLab Runner), adapted to interactive use. No extra hosting spend, and each
tenant's code runs on that tenant's hardware.

**Tool side (Kit)**

- **Behind the `Sandbox` interface** (defined in `agent-swarm.md` P1, `internal/apps/agents/sandbox.go`). Implementations: the runner protocol
  for production, an in-process fake for `make test`. `make dev` runs a local
  `kit-runner` against the dev server.
- **Workspace tools** are ordinary function tools in Kit's registry, not a vendor's
  built-in tool types: `bash`, `read_file`, `write_file`, `edit_file`, `glob`. Granted
  per agent like any other tool. They exist only inside an agent run, so they are
  exempt from MCP parity (a harness on MCP has its own bash).
- **One sandbox per run.** Opened on the first workspace-tool call, closed when the run
  ends. Parallel runs never share a disk; agents that never use bash never touch a
  runner.
- **Kit data goes in as files; the sandbox never calls Kit.** The agent fetches data
  with its normal Kit tools (outside the sandbox) and writes it in with `write_file`.
  Library and scheduled scripts declare their inputs; Kit fetches them and writes
  `/workspace/in/` before the script starts. Output comes back as files. No token or
  route to Kit exists inside the sandbox.
- **Approvals**: the sandbox is the agent's own scratch space, so workspace tools have
  effect `internal` and never ask. Anything that leaves Kit still goes through the
  agent's granted external tools and their gate card (`agent-swarm.md`, Decisions).
- **No runner online:** the tool call fails fast with "no sandbox runner online" and
  the task is blocked. It never falls back to running on Kit's server.
- **Halted on a gate card:** sync kept files, close the session. Resume opens a new one
  from the file store, so nothing holds a runner for days.
- **Lanes:** a sandbox run holds an agent-lane slot for minutes. It needs the swarm's
  per-tenant lane cap (P2) first; today the agent lane runs one job at a time.
- **Cost:** sandbox time is recorded on `agent_runs` for visibility; it costs nothing
  extra in money.

**The runner**

- **One Go binary** (`cmd/kit-runner`). Install:
  `curl -fsSLO https://<kit>/runner/kit-runner && printf %s '<token>' | sudo ./kit-runner install --url … --token-file -`
  (the registration token is piped in, never put on the command line, where any local
  user could read it from the process list).
  `install` creates a `kit-runner` system user and a systemd unit (the only step that
  needs `sudo`; `install --user` sets up a `systemctl --user` service with lingering
  instead), checks that sandboxes work, and fails with a clear message if not.
  `uninstall` removes it all. **No root at runtime:** the runner and its bubblewrap
  sandboxes run as one ordinary user.
- **Sandbox, first version: the Anthropic sandbox-runtime (`srt`) pattern**, the one
  Claude Code uses, reimplemented in Go so the runner stays one binary:
  - `bwrap` (bubblewrap) with fresh user, mount, PID and network namespaces; a
    read-only root filesystem from a versioned image tarball the runner fetches from
    Kit and caches; `/workspace` bind-mounted from a per-session host directory
  - no network at all by default. Common packages (pandas, openpyxl, pypdf…) are baked
    into the image; adding one is a new image version
  - optional allow-listed egress later, the `srt` way: a proxy in the runner, reached
    through one Unix socket, with a small relay inside the sandbox turning it back into
    an ordinary proxy address
  - per-session limits on CPU, memory and process count through systemd
    (`user@.service` delegates `cpu memory pids` on Debian 12 and Ubuntu 24.04)
  - the runner's key is never mounted into a sandbox, so code can't read it (checked
    by the spike). A separate user for sandboxes would only help after a namespace
    escape, and would need root; not worth it, since the key is tenant-scoped,
    revocable and only receives that tenant's jobs
  - the session directory is wiped when the session closes
  - a command that fails in the sandbox is never retried outside it
- **Upgrade path: gVisor** (`runsc`) behind the same interface inside the runner, if
  namespace isolation stops being enough (outside users driving agents, more sensitive
  data). Checked from gVisor's docs and source: a release is a tarball (`runsc` plus a
  `gvisor-bin/` folder at the same version), rootless mode is weak (`create` is refused,
  an escape lands as the runner's user), so run it as root with `run --detach`, `exec`
  per call and `delete --force`; `--network=none` gives loopback only. Firecracker is a
  further option on machines with KVM; it needs a guest agent.
- **Why namespace isolation is enough to start**: runners are tied to one tenant and run
  on dedicated machines, so an escape reaches one machine and one tenant's short-lived
  files, not other tenants and not Kit's server. CI systems run self-hosted jobs with
  less. What must hold: the runner key is never mounted into a sandbox, sandboxes
  can't reach the office LAN (no network namespace route; RFC1918 and metadata
  addresses blocked if egress is ever added), and each sandbox is fresh.
- **Ubuntu** restricts unprivileged user namespaces through AppArmor, but its
  `bubblewrap` package works anyway (seen on 26.04 with the restriction on). `install`
  checks that a sandbox starts and explains the fix if not.
- **Spike** (`dist/runner-spike.sh`, run as an ordinary user, changes nothing): checks
  cgroup v2, delegated controllers, AppArmor, start-up, exit codes and separate
  stdout/stderr, files in and out, no network, loopback only, a host file hidden,
  `/home` hidden, own PID namespace, read-only system dirs, and memory and process
  limits. All passed on a dev machine (Ubuntu 26.04, bubblewrap 0.11.1); sandbox
  overhead about 10 ms per command. Run it on each office machine before installing.

**Protocol** (connection patterns from Buildkite, GitHub Actions and Coder; messages are JSON-RPC 2.0)

- **Registration:** an admin creates a single-use registration token, tied to one
  tenant, expiring in an hour (`api_tokens`, new kind; it needs the creating admin's
  `user_id`, as every token row does since `110_actors.sql`). On install the runner generates
  an ed25519 key pair and sends `{reg_token, pubkey, hostname, version}`; Kit returns a
  `runner_id`. Only the private key and `runner_id` are stored (mode 0600). The tenant
  and labels are set by Kit, never by the runner.
- **Connect:** the runner opens a WebSocket to `/runner/stream`, outbound only, with a
  JWT signed by its key and valid for 5 minutes. Both sides ping every 15 s; Kit treats
  the runner as offline after 45 s of silence. Reconnect backs off from 1 s to 60 s with
  jitter.
- **Wire format: JSON-RPC 2.0 over the WebSocket**, not a format of our own. Either
  side can call the other on the one socket. It's the same message format as MCP (and
  LSP), and it already has request ids, errors and one-way notifications. Use an
  existing Go library (`sourcegraph/jsonrpc2` has a WebSocket adapter); not `mcp-go`,
  whose transports assume the client dials the server, the opposite of an outbound
  runner. Rejected: gRPC (protobuf toolchain, HTTP/2 through Dokku's nginx) and
  something hand-rolled.
- **Methods** (Kit calls the runner): `session.open {session_id, image, limits, ttl}`
  (error `busy` if full), `exec {session_id, cmd, timeout}`, `read`, `write`,
  `changed_files`, `session.close`. Each call has a deadline. Output streams back as
  `exec.output {id, stream, data}` notifications, the way LSP sends progress, and the
  call's result carries the exit code with stdout and stderr kept separate.
  Cancellation is a `cancel {id}` notification.
- **Our own on top**: the JSON-RPC `id` is the `req_id` that the outbox and replay use
  (section 2). After a reconnect Kit calls `results.replay {ids}`; JSON-RPC defines
  nothing for resuming, so that one method is ours.
- **Routing:** pick an online runner for the tenant with a free slot. `max_sessions`
  per runner (like Buildkite's `--spawn`).
- **Revocation at two levels:** stop new registrations, or also cut off connected
  runners (closing their sockets). Kit deletes runners not seen for 30 days and can
  require a minimum version.
- **Updates:** the runner downloads a new binary from Kit, checks its signature against
  a public key built into the binary, and restarts through systemd.

## 2. Surviving reconnects and Kit deploys

Every push to `main` redeploys Kit, which drops every runner socket and kills every
agent loop running in Kit's process. The sandbox itself lives on the runner, so it
survives; the rest is made resumable.

- **The runner keeps the session through a short disconnect** (grace period, about 5
  minutes) and reconnects with backoff. It destroys the sandbox only when the session's
  TTL runs out or Kit doesn't come back in time.
- **The runner keeps an outbox:** each finished request's result, keyed by `req_id`,
  until Kit acknowledges it. After reconnecting, Kit asks for request X: finished means
  the runner resends the result, still running means it keeps streaming. Nothing runs
  twice, nothing is lost.
- **Kit resumes the agent run.** The conversation is already in `session_events`, and
  gate cards already resume runs (`ResumeSessionID`). On boot, a run whose process died
  is requeued to resume in the same session and the same sandbox session, instead of
  waiting 15 minutes to be called stuck (`internal/scheduler/scheduler.go:89`). A tool
  call that was in flight gets its result from the outbox; if the outbox has nothing
  (the runner lost it too), the call is recorded as killed and not run again unless
  it's safe to repeat. This helps every agent run, not only sandbox ones.
- **Graceful shutdown:** on SIGTERM Kit stops starting model or tool calls, lets
  in-flight calls finish briefly, and marks its runs to resume.
- **Two copies of Kit during a deploy** (Dokku starts the new container before stopping
  the old): each session has an owner lease. The owner drives the run; the other process
  forwards or tells the runner to reconnect.
- **Where the state lives:**
  - **Redis** (`kit-redis`, already used for caching) for short-lived state: runner
    presence (a key per runner with a 45 s expiry, refreshed by heartbeats), session
    owner leases (`SET NX` with expiry), and pub/sub between the two Kit processes. If
    Redis loses its keys, runners re-send heartbeats and leases are re-taken on
    reconnect; nothing durable is lost.
  - **Postgres** for the durable record: `sandbox_sessions` (run, runner, TTL, last
    acknowledged `req_id`), consistent with `agent_runs` and tasks.
  - Redis is optional in Kit today. Rule: no `REDIS_URL`, no runners (the fake and the
    dev runner still work locally).
- **Build order:** runner reconnect + grace period (covers most deploys) → outbox and
  `req_id` replay → resume runs on boot → graceful shutdown.

**Still to check:** Dokku's nginx passing WebSockets through to Kit (believed to be the
default).

### As built (R3)

Where this differs from the bullets above, this is what the code does.

- **A session belongs to Kit's hub, not to a socket.** When a runner's connection
  drops, its sessions are held and calls on them wait. The runner reconnects with a
  fresh signed hello (the same nonce signature as any connection) and lists the
  sessions it still has; Kit re-binds the ones it was holding. A held session is lost
  (`ErrSandboxLost`, slot freed) when the grace period ends (5 minutes), when the
  runner comes back without it, or at once when the runner is revoked. The runner, for
  its part, destroys every sandbox if Kit stays away longer than its own grace period.
- **Kit reads the runner's list only against its own rows.** A session id is honoured
  only if `sandbox_sessions` has it open for that tenant and that runner id. An id
  Kit does not know is closed on the runner; one Kit has open that the runner did not
  list is marked lost. A runner that re-registers is a new runner id and has no
  sessions. A session the runner has that no run in this process is driving is
  *parked* for up to 20 minutes for a resuming run to take; after that it is destroyed.
- **Outbox.** `exec`, `write_file` and `changed_files` carry a request id that Kit
  makes and a hash of the request. The runner runs each id at most once per session
  and keeps the result until Kit acknowledges it (at most 16 results or 32 MiB per
  session; ids it has let go of are remembered as gone, never run again). After a
  reconnect Kit asks for the id: *done* returns the result, *unknown* means the
  request never arrived and is sent again under the same id, *gone* fails the call.
  The answer must echo the id and hash Kit asked about; one that does not ends the
  session. The outbox is in the runner's memory.
- **Owner lease, in Postgres, not Redis.** `sandbox_sessions.owner_id` and
  `owner_expires_at`: a process claims a session only if the lease is free, its own or
  expired, in one statement scoped by tenant; it renews every 30 seconds and the
  lease lasts 90. A handle that finds it is no longer the owner stops without touching
  the runner or the row. Postgres was chosen over Redis `SET NX` so the lease and the
  session row cannot disagree, and so losing Redis cannot produce two owners. There is
  no forwarding between Kit processes: a runner is connected to one process, and the
  other waits for it.
- **The command in flight.** Before Kit sends an `exec` it writes the request id and
  hash on the session row. A process that takes the session over asks the runner for
  that id once and gets the result, "never ran" or "result lost"; it is never sent
  again.
- **Graceful shutdown** (`cmd/kit/shutdown.go`, `agents.Shutdown`). On SIGTERM Kit
  stops claiming jobs and opening sandboxes, then, while HTTP drains, for each run
  with a sandbox open: lets a workspace tool call already running have 5 seconds,
  stops the run, saves `keep/` through the same sync-back as the end of a run, records
  the hand-off, releases the lease and gives the job back to the scheduler with the
  run still `running`. `main` returns only when that is done (bounded at 25 seconds).
- **Resume** (`run_recover.go`). A run claimed while `running` is carried on when it
  was handed off, or when the scheduler's stuck-job recovery handed it back and it had
  a sandbox, **and** every tool call whose result was never recorded is a workspace
  tool. It re-attaches to its sandbox, or, if that is gone, gets a fresh one from the
  last saved kept files on its next workspace call; either way a message in the
  transcript says what happened (`prompts/user_agent_recovered.tmpl`). If any
  unrecorded call is something else (a comment, a message, a card), Kit cannot know
  whether it happened: the run is not resumed, what its sandbox still holds under
  `keep/` is saved, and it ends as interrupted, as before R3. Runs without a sandbox
  are not resumed either; that part of the proposal ("helps every agent run") was not
  built.
- **A killed Kit is found by the scheduler's existing recovery**, not by a boot hook:
  the claim's heartbeat stops, and the job is handed back when it is stale (in the
  first 15 minutes after a boot that takes 15 minutes; see `scheduler.staleCutoff`).
  Scheduler claiming, heartbeats and fencing are unchanged. The parked session waits
  20 minutes, so a run recovered inside that window gets its sandbox back.

**Exactly once, and where it stops.**

| What happens mid-command | The command | Its result |
|---|---|---|
| Connection drops, runner process lives | runs on, once | delivered once after reconnect |
| Request never reached the runner | sent again under the same id, runs once | delivered |
| Runner process dies or restarts | dies with it; not run again | session lost, the model is told |
| Kit is killed | runs on, once | the resumed run is given it once; or told it was lost |
| Kit shuts down cleanly | 5 seconds to finish, then killed | the resumed run is told which |
| Result larger than the outbox | ran once | "result lost"; not run again |

A command is never run twice. What is not promised is a result for every command: when
the runner dies, or the outbox had to let a result go, the model is told the command's
outcome is unknown and has to look at its files. Kept files are saved by sync-back
only (at the end of a stretch or at shutdown), each save checked against the version
the run started from, so a resumed run that saves again writes a new version of what
changed and nothing twice.

## 3. Temp files vs kept files

A folder convention. The default is thrown away; keeping is deliberate. Kit enforces it
when the run ends, so the agent never manages the sandbox's lifetime.

| Path | What it is | After the run |
|---|---|---|
| `/workspace/tmp/` (working directory) | Scratch: downloads, intermediate CSVs, one-off scripts | Deleted with the sandbox |
| `/workspace/keep/agent/` | The agent's own files and helper scripts | Saved as new versions |
| `/workspace/keep/agent/users/<user>/` | The agent's files for the run's subject user (mounted only in that user's runs) | Saved as new versions |
| `/workspace/keep/role/<role>/` | Shared with the role's members, people and agents | Saved as new versions |
| `/workspace/keep/role/member/` | The everyone role: read by all, written by people | Read-only to agents |
| `/workspace/keep/tenant/` | Shared across the business; written by people | Read-only to agents |
| `/workspace/scripts/` | Approved library scripts (section 5) | Read-only by file mode (advisory); `run_script` runs Kit's pinned copy, never these |

- **Next run sees an index, not contents:** each kept file's path, note, size and the
  run that last changed it goes into the prompt. The agent reads a file only when it
  needs it.
- **Notes:** `finish_task_run` gets `files: [{path, note}]`. A new kept file without a
  note gets "created by run X" and is flagged in the run summary.
  - A note is a label, and it is read by every later run that can see the file. So it
    is one line, 200 characters, control characters stripped, on every path that sets
    one; `files.note_by` and `note_at` record who set it; and a run can only put a
    note on a file it saved a version of.
  - The index reaches the prompt as data: each path and note quoted and clipped, inside
    a `<kept_files>` block the text cannot close, under a sentence saying it is never
    instructions.
- `prompts/system_agent_run.tmpl` explains the layout in one paragraph.
- **Failed or abandoned runs still save** kept files, marked with the failed run. Every
  save is a version, so a bad write rolls back; lost work is worse than a stray file.
  - They are **saved on shutdown** too: on SIGTERM Kit saves `keep/` for every run
    with a sandbox open before it exits, and the run carries on in the next process
    (section 2, "As built (R3)"). If Kit is killed outright, nothing is saved at that
    moment, but the sandbox lives on its runner and the run that resumes, or ends,
    saves what it holds.
- **Two runs editing one file:** the save checks the version the run started from. If
  it moved, the new bytes are saved as `<name>.conflict-<run>` and the task gets a
  comment. No silent overwrite. The same goes for a file someone deleted while the run
  worked: the run's copy is saved beside it, and the delete stands.
- **Secrets:** a file matching a key or token pattern is refused, pointing to the vault.
  Notes are checked too. Binary files are not scanned, and the patterns are the exact
  shapes of real keys, so an image or a hyphenated slug is not refused.
- **Who an agent can write for.** Its own files, its files about the run's subject, and
  the roles it was given. Never the tenant scope, and never the implicit everyone role
  `member`: every person and agent holds it, so a write there would reach everyone's
  prompt. People still write both.
- **Files about a person are the agent's to use.** In a run for Maya, the agent has its
  files about Maya, and nothing stops it quoting one in a comment on a task her whole
  role can read. That is by design: the agent is trusted with what it keeps, like a
  colleague with their notes. The scope controls who can open the files, not what the
  agent says. The prompt tells it to use them for that person.

## 4. The file store (Postgres)

- Tables in section 6. Bytes in `file_blobs.bytes`, addressed by sha256, so versions
  and dedupe come free and Postgres backups cover everything.
- **Caps:** about 25 MB per file, plus a quota per scope and per tenant. Files that
  size load into memory without trouble; anything bigger is a sign to move to S3.
  - History is charged to its scope: old versions and deleted files count, until they
    are pruned or purged. A file keeps at most 20 versions. A save that needs the room
    drops the scope's oldest history first; never a file's current version or the one
    before it.
  - `purge_kept_file` (admins, both surfaces, always behind a decision card) removes a
    file and its versions for good, or only its history. It is how space comes back
    without waiting 90 days.
- **A file is not also a folder.** `x` and `x/y` cannot both be live in one scope: the
  second write is refused. Kept files are laid out on a disk for every run, and one
  bad pair used to fail the sandbox of every agent that could see it. A file that
  still cannot be loaded is skipped and the agent told.
- **A small `Blobstore` interface** (put and get by hash) so object storage is a swap
  later. Candidate: DigitalOcean Spaces (S3-compatible). Postgres first, for simplicity
  and cost.
- **Sync back is the security boundary.** The sandbox isolates the code the agent
  runs, not what Kit does with the file list it gets back. Changed files are found by
  comparing hashes; only those are fetched. Kit:
  - takes files only from under `keep/`
  - rejects `..`, absolute paths and symlinks; copies regular files only
  - caps file size and file count per run
  - looks at no more than 5,000 files under `keep/`. Past that the runner's listing
    is cut short, shallowest folders first; Kit saves what was listed and says on the
    task that the rest was not kept. The model is warned when a command pushes
    `keep/` over the cap
  - quotes and clips every path it repeats in the task comment, and caps the comment:
    the paths are chosen by code in the sandbox
  - checks the agent may write that scope (its own, its subject's, or a role it's in;
    never tenant)
- **Tools on both surfaces** (`services.FileService`), so people and Claude Code reviews
  can see and fix what agents keep: `list_kept_files`, `get_kept_file`,
  `put_kept_file`, `get_file_history`, `delete_kept_file`, and the gated
  `purge_kept_file`. `get_kept_file` reads a range (`offset`); `list_kept_files` pages.
- **Pruning** (section 7 below): a version is dropped 90 days after it was replaced,
  never by its age alone, so the version a bad run overwrote yesterday is there for
  90 days however old it was; blobs with no version are deleted. The review digest (`agent-swarm.md` P6) lists kept files nobody
  has read in 90 days.

## 5. Library scripts

- Python, run in the sandbox. One language, a real one. (Replaces the earlier Starlark
  and `code_execution` plan.)
- **Three kinds of script:**
  - throwaway: in `tmp/`, gone with the sandbox, no ceremony
  - the agent's own: in `keep/agent/`, run directly in later runs without approval,
    since it only ever runs in that agent's sandbox with that agent's permissions
  - library: through `save_script`, for scripts that people, scheduled jobs or other
    agents will run. Approved scripts appear in `/workspace/scripts/` for every run in
    scope.
- **Tables**:
  - `scripts`: name, description, input/output schema, status (draft, approved,
    retired), scope
  - `script_versions`: source, approver, card
  - `script_runs`
  - Scope works like everything else (agent, role or tenant), default deny. Built-in
    shared scripts are embedded in Go. Not skill files: those have no versions,
    approval or run state.
- **Loaded in stages**, like Claude Code's skills: the prompt carries a capped list of
  script names and one-line descriptions; the source and schema load only when the
  agent calls or reads one. Each approved script is allowed at exactly its own path.
- **Four tools only** (both surfaces, `services.ScriptService`):
  - `save_script` (creates a draft)
  - `run_script` (approved versions only; args validated against the schema)
  - `list_scripts`
  - `approve_script` (`PolicyGate`; the card shows the diff, the complete source and
    declaration, and a sample run, and is never cut)
- **Scheduled scripts**: a job with `script_id` + args runs in the `function` lane: it
  starts a sandbox and runs the script with no LLM call. Output goes to a card, Slack, a
  task or a memory. **Alert after N consecutive failures.** Setting one up or changing
  it files a card its owner confirms (as built: `docs/agent-sandbox-operations.md`).

## 6. Tables (all with `tenant_id`, additive)

- Kept files:
  - `file_blobs(tenant_id, sha256, size, bytes BYTEA, created_at)`, PK
    `(tenant_id, sha256)`. No cross-tenant dedupe.
  - `files`: `scope_kind` (agent, agent_user, role, tenant), `scope_id`,
    `subject_user_id` (for agent_user), `path`, `note`, `current_version_id`,
    `deleted_at`, `created_by`, timestamps. Unique live path per scope.
  - `file_versions`: `file_id`, `sha256`, `size`, `run_id` (nullable: people can write
    too), `created_by`, `created_at`, `superseded_at` (when a newer version replaced
    it; retention runs from here).
  - `files` also has `note_by` and `note_at`.
- Runners:
  - `runners`: `name`, `hostname`, `public_key`, `labels`, `max_sessions`, `version`,
    `last_seen_at`, `revoked_at`, `created_by`, timestamps. Presence is in Redis;
    `last_seen_at` is written at most once a minute.
  - Registration tokens: a new `api_tokens` kind, single-use, one-hour expiry.
  - `sandbox_sessions`: `run_id`, `runner_id`, `image_version`, `expires_at`,
    `last_acked_req_id`, `status`, timestamps.
- Scripts: `scripts`, `script_versions`, `script_runs` (section 5).

## 7. Pruning

Add to the swarm's nightly `agents.prune`, or a `sandbox.prune` of its own:

- close sandbox sessions whose run has ended; delete runners unseen for 30 days
- drop kept-file versions replaced more than 90 days ago (never the current one),
  then blobs no version references

## 8. Tests

- Tenant isolation on every table; blobs dedupe within a tenant only.
- Sandbox (with the fake): one per run, opened lazily, closed at the end and on a gate
  halt; resume rehydrates from the file store; no runner online → fast failure.
- Runner protocol: registration token single-use and tenant-scoped; revoked runner's
  socket closed; reconnect within the grace period resumes the session; outbox replay
  by `req_id` never runs a request twice; owner lease handover between two Kit
  processes.
- Resume on boot: a run killed mid-tool-call resumes in the same session and gets the
  call's result from the outbox.
- Sync back: only `keep/`; `..`, absolute paths and symlinks rejected; size and count
  caps; tenant scope refused; version conflict → `.conflict-<run>`; secrets refused.
- `run_script` refuses drafts; scheduled script failure alerts after N in a row.
