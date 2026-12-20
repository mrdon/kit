# Kit

Role-aware knowledge base agent for small businesses, delivered as SaaS via Slack.

## Product Shape

Kit is the **ambient surface** for quick interactions — tasks, decisions, briefings, and workflows consumed via Slack, voice, and the swipe web UI. For **deep/long-running work**, users point a harness (Claude Code, Cowork) at Kit's MCP to pull tasks, skills, memories, and decisions as context; Kit is not trying to be the workbench. Workflows (jobs + skills) can surface one or more decisions over time, resolved asynchronously in the swipe feed.

Tasks are role-owned and optionally assignable. Every task lives inside exactly one role — the team or project that owns it (Engineering, Marketing, Operations, etc.); only role members can see it. Assignee is orthogonal and optional — anyone in the role can see and edit regardless. There's no "private" or "public" task; if you want cross-team visibility, join the other role.

## Quick Commands

```bash
make up          # Start Postgres via Docker Compose
make dev-setup   # Once: .env with free ports, Postgres, build, dev workspace + sample data
make serve       # Build and run Kit locally; sign in via the dev-login link dev-setup prints
make dev         # Start Postgres + hot reload (requires air)
make build       # Build binary to ./dist/kit
make test        # Run tests with race detection
make lint        # Run golangci-lint
make format      # Format code + tidy modules
make prepush     # format + lint + test + build
make renderer-test  # poster renderer's own tests (offline, Node)
make runner-dist    # cross-compile kit-runner (linux amd64+arm64) into dist/runner
make db          # Connect to local Postgres
make db-reset    # Wipe and restart Postgres
```

## Deploying

- **Only Don commits to `main`.** Anyone else changing Kit uses the
  `/kit-change` skill: a branch and a pull request that Don reviews and merges.
- For Don, this project does **not** use pull requests — commits land directly on `main`.
- **Every push to `main` on GitHub deploys.** `git push origin main` runs the
  Test workflow; when it passes, its Deploy job pushes that commit to Dokku
  (apps.twdata.org). Merging a PR deploys it the same way. Don't
  `git push dokku main` by hand: it skips the tests.
- Watch a deploy: `gh run watch` (or `gh run list --workflow Test`).
- Roll back by reverting the commit on `main` and pushing; it redeploys
  through the tests. Emergency only: push a known-good commit straight to
  the `dokku` remote.
- Migrations must be additive (new tables, columns, indexes). They run at
  boot, before the `/health` check, so a rename or drop can't be undone by
  Dokku keeping the old container. Anything else needs Don.
- Logs: `ssh dokku@apps.twdata.org 'dokku logs kit --num 100'`

## Tech Stack

- Go 1.25, Postgres 16 (pgvector image)
- Slack Events API + OAuth
- Claude API (Haiku for Q&A, Sonnet for file ingestion). Read model IDs through `anthropic.ModelSonnet()` and friends, never a literal: Kit boots on the compiled-in defaults in `internal/anthropic/models.go` and a background goroutine (`ResolveLatestInBackground`) moves each tier to the newest release the Models API lists, retrying while Anthropic is down and re-checking daily. Keep the defaults current anyway
- Deployed on Dokku (apps.twdata.org)

## Code Rules

- **Run `make prepush` before every commit.** This formats, lints, tests, and builds. Do not commit code that fails prepush.
- No file over 500 lines. Split into focused files when approaching the limit.
- No function over 60 lines. Extract helpers when complexity grows.
- Every tenant-scoped table MUST have a `tenant_id UUID NOT NULL REFERENCES tenants(id) ON DELETE CASCADE` column — including child tables (one-to-one extensions, option lists, join tables). The only exceptions are the `tenants` table itself and globally-shared tables like `oauth_clients`. This lets every query filter by tenant_id directly without joining through a parent.
- All DB queries against tenant-scoped tables MUST include `WHERE tenant_id = ?` — no exceptions. This is the tenant isolation boundary. INSERTs must set tenant_id; UPDATEs and DELETEs must filter on it even when the primary key alone would suffice.
- All agent output goes through tool calls (`send_slack_message`), never direct text responses.
- Bot tokens are encrypted at rest (AES-256-GCM). Never log or expose decrypted tokens.
- Use `fmt.Errorf("doing thing: %w", err)` for error wrapping — always add context.
- Use `slog` for logging, never `fmt.Println` or `log.Println`.
- Parameterized queries only — never interpolate user input into SQL strings.
- Default deny for scoping: skills, rules, and memories with no scope rows are invisible.
- **Agent and MCP tool parity.** LLM agent tools (`internal/tools/`) and MCP tools (`internal/mcp/`) share metadata (`services.ToolMeta`) and the same underlying service methods, but each has its own thin handler for surface-specific input parsing and output wrapping. **When you add or change a tool, update both surfaces in the same commit.** That includes: accepting the same inputs (a new field in the shared schema must be parsed on both sides), producing the same user-visible text (put any non-trivial formatting helper in `internal/services/` so both sides import it — see `FormatTaskPolicySummary` as the pattern), and honouring the same validation rules. Before committing a tool change, grep for the tool name in both `internal/tools/` and `internal/mcp/` and confirm the diff touches both when behaviour changes.
- **Gated tools** (`DefaultPolicy: tools.PolicyGate`) must have the tool handler as the **only** entry point to the underlying dangerous operation. Either make the operation package-private, or guard it on a ctx marker set only by the registry path. No callers from other packages that reach around the tool, no MCP handlers that bypass `tools.Registry.Execute`. See `.claude/skills/gated-tools-guide.md`.
- **Substantial system-prompt prose lives in `prompts/*.tmpl` files.** If you're writing more than a sentence or two of prose that ships to the LLM as system prompt or system suffix (e.g. an app's `SystemPrompt()`, a card-chat suffix, a job prompt), put it in a `.tmpl` file under a `prompts/` directory adjacent to its caller. Name files by role: `system_*.tmpl` for content that ends up in a system block, `user_*.tmpl` for user-message bodies — the prefix lets a reader tell at a glance what the prompt is for. Embed with `//go:embed prompts/*.tmpl`, parse via `internal/prompts.MustParse` at package scope, render with `prompts.Render(set, "name.tmpl", data)`. Use `text/template` (`{{ .Field }}`); never `html/template` (it HTML-escapes). One-line `fmt.Sprintf` helpers next to their data, tool descriptions in `ToolMetas()`, and short user-message bodies are fine to keep inline — the goal is to get the big prose blocks out of `*.go` source, not to template every string.
- **Never write a future date into a test fixture.** A literal like `StartsAt: "2026-09-19 00:00"` is a time bomb: it passes until that day, then the event falls behind a feed/window filter and the test fails with an empty document — so the message reads "DTSTART is not a DATE value" over a calendar that has no DTSTART in it, and points away from its cause. Build dates relative to now (`time.Now().AddDate(0, 0, 7)`, or the package's `dayOut`/`defaultFixtureStart` helper) and **derive the assertion from the same value the fixture wrote**, never from a second literal you have to keep in step by hand. Past-dated literals are fine — the past stays past — and so is a literal under a frozen clock (`timeNow = func() ...`), which is the right tool when the test is *about* a specific calendar date, like a DST boundary. When comparing against a date the database computes (`CURRENT_DATE`), take today from the database, not the runner's clock: they disagree for six hours a day. See `15f47d9`.
- Format: `gofmt -s`. Lint: `golangci-lint` (see .golangci.yml). Tests: `go test -race -cover ./...`
- When adding user-facing features, update the relevant docs: user guide (`internal/skills/builtins/user-guide/SKILL.md`), landing page (`internal/web/templates/landing.html`). Keep additions proportional to the feature's importance.

## Architecture

- `cmd/kit/` — Entrypoint: config, DB, migrations, HTTP server, route wiring
- `cmd/kit-runner/` — The sandbox runner: one static binary a tenant installs on a Linux machine of theirs (`install`, `register`, `run`, `check`). Imports only `internal/sandbox/runner` and `internal/sandbox/proto`. `make runner-dist` cross-compiles it; Kit serves it at `/runner/kit-runner`. See `docs/agent-sandbox-operations.md`
- `internal/agent/` — Agent loop, context assembly, tool registry + implementations
- `internal/anthropic/` — Claude Messages API client (thin HTTP wrapper)
- `internal/app.go` — Core application: Slack event dispatch, file ingestion orchestration
- `internal/config/` — Env-based configuration
- `internal/crypto/` — AES-256-GCM for sensitive data
- `internal/database/` — pgxpool connection, goose migrations (embedded in `database/migrations/`)
- `internal/ingest/` — File upload processing (PDF via pdftotext, DOCX, markdown, ZIP)
- `internal/models/` — Data access layer. One file per table group (tenant, user, role, skill, rule, memory, job, session, session_event, scope)
- `internal/apps/` — Modular feature apps (self-registering via init). Each app contributes tools, system prompt, and routes. Recurring work is declared with `scheduler.RegisterScheduledTask` from the app's `Init` (conventionally in the app's `schedule.go`) — never a goroutine ticker.
- `internal/sandbox/` — Kit's side of sandbox runners: single-use registration tokens, the `/runner/stream` WebSocket (JSON-RPC 2.0), routing a session to a free runner of the same tenant, presence in Redis, revocation, runner downloads, the admin tools and console page, and `sandbox.Default()`, the `agents.Sandbox` agent runs use. `runner/` is the runner's own logic (bubblewrap, sessions, files, self-update) and `proto/` the wire contract both sides share. A runner started with `--host-root` is development only; production runners mount a versioned root image. A runner is the tenant's hardware: Kit validates everything one sends (`stream_handler.go`, `session_files.go`) and never routes to one without resource limits. Registration tokens are minted only by the console page, never by a tool: a tool result lands in the transcript
- `internal/apps/agents/` — Named agents (see `docs/agent-swarm.md`). An agent is a `users` row with `is_agent = true` plus an `agent_profiles` row; it holds roles like a person (never `admin`, and `Caller.IsAdmin` is always false for one) and gets work by being assigned a task. `AgentService` is the only writer, behind admin-only tools on both surfaces. A run is an `agent_runs` row and a run-once `agent_task` job in the agent lane; its tools are the agent's grants compiled to a `models.Policy` (`catalog.go`): only tools whose `ToolMeta.Effect` is declared can be granted, and every `external` one is forced through a gate card scoped to the task's role. A run ends only with `finish_task_run`. The app plugs into the task service through `task.OnAgentWork`, so `task` never imports it. An agent can never resolve or edit a decision card; one it drafts with `create_decision` is forced to the task's role, never resumes the run, and its answer comes back as a comment on the task. One live run per task: a wake that arrives meanwhile is recorded on the live run (`wake_requested_at`) and becomes a follow-up run when it ends. `sandbox.go` is the interface for agent workspaces; the fake in `sandboxfake/` takes a `testing.TB`, so only tests can build one. The workspace tools (`bash`, `read_file`, `write_file`, `edit_file`, `glob`; `workspace_tools.go`) exist only inside an agent's run, so they are the one deliberate exception to agent/MCP parity. A run gets one sandbox, opened on its first workspace-tool call with its visible kept files copied in (`workspace.go`, layout in `workspace_layout.go`) and closed whenever the stretch ends, a gate halt included; a resumed run opens a new one from the file store. Code runs only through the `Sandbox` set with `agents.SetSandbox`: with no runner online the call fails, the run fails and the task is blocked, and nothing ever falls back to Kit's own machine. **Sync-back (`syncback.go`, report in `syncback_report.go`) is the security boundary**: the listing comes from the tenant's machine, so every path, size and hash is re-checked, only `keep/` is saved, and whatever is refused is said in a task comment (paths quoted and clipped, the comment capped), never dropped silently. Agents never write the tenant scope or the everyone role `member`. Kept-file paths and notes are other people's words on their way into a prompt: render them through `promptQuote` inside the template's `<kept_files>` block, never raw. Every workspace tool call goes through `workspace_handler.go`, which recovers a panic in a `Sandbox` implementation, waits briefly on `ErrRunnersBusy` (a retryable tool error, never a blocked task) and replaces a sandbox stopped for disk
- `internal/scripts/` — Library scripts (see `docs/agent-sandbox-operations.md`, "Library scripts"): `scripts`, immutable `script_versions`, `script_runs`, `script_jobs`; the schema subset arguments are checked against (`schema.go`); the executor (`exec.go`), which runs a fixed command with arguments in a file, never on a command line; built-ins compiled in from `builtins/`. No authorization here. `services.ScriptService` (`internal/services/scripts*.go`) is the only door and its doc comment holds the permission table. **A run executes the pinned approved version or nothing**: `ScriptService.approved` re-checks the version id, `approved_at` and the content hash on every run, so never add a path that runs a `script_versions` row some other way. `approve_script` is gated: `ScriptService.Approve` refuses a context without an approval token, and a token whose card is not the one Kit built for that draft (`PrepareApproval` writes the card and binds it; `tools.Def.GatePrepare` is how the registry asks for it). Never register it for an agent. An approval card shows the whole source and declaration or is not made (`scripts.Exact`, never `Clip`), and is written again and compared when it is answered (`checkCard`); text a reviewer could not see (`\r`, control and Unicode format characters) is refused at save by `scripts.CheckText`. Scheduling or changing a script job is gated too (`tools.GateHooks.GateWhen` on `create_job`/`update_job`; `ScriptService.Schedule`/`Reschedule` refuse a context without the token), and `ScriptService.CheckOutput` decides where a job's output may go, at set-up and at every delivery. The workspace scope and the `member` role are the same thing to every permission check (`ScriptService.everyone`). Scripts run only through the sandbox set with `services.SetScriptSandbox`; inside an agent run they use that run's sandbox (`internal/apps/agents/scripts.go`). Script output, names and descriptions are untrusted text: `scripts.Fence`, `scripts.OneLine` and `promptQuote` before a prompt, card, Slack or task. `scriptjobs/` runs scheduled scripts as `jobs` of type `script` through `scheduler.RegisterJobRunner` (function lane, no model call) alerts the owner once after 3 consecutive failures, and defers (never fails) a job when its tenant already has 2 scheduled scripts running
- `internal/filestore/` — Kept files (see `docs/agent-sandbox.md`): `file_blobs` (content-addressed, deduplicated within a tenant only), `files` and `file_versions`, behind a `Blobstore` interface with a Postgres implementation. No authorization here. `services.FileService` (`internal/services/files*.go`) is the only door: it holds the access matrix (documented on the type), the caps and quotas, and the secret-pattern refusal, and `FileToolCall` is the one function behind the five kept-file tools on both surfaces. `purge_kept_file` is the sixth and is gated: `FileService.Purge` refuses any context without an approval token, the agent registry registers it with `PolicyGate`, and the MCP handler (`alwaysGatedMCP`) only ever creates the card. A note is one cleaned line (`filestore.CleanNote`); `x` and `x/y` cannot both be live in a scope (`ErrPathClash`); history is charged to its scope and capped per file; retention runs from `file_versions.superseded_at`, not `created_at`. Scopes are `agent`, `agent_user` (an agent's files about one person: loaded only into runs whose subject is that person, and readable outside runs by that person alone, not admins), `role` and `tenant` (read-only to agents). Pruning rides on the `sandbox.prune` scheduled task
- `internal/scheduler/` — The one place scheduled work runs. Every scheduled thing is a `jobs` row, so it has run history, `last_error`, and audit. Code-defined tasks are declared via `RegisterScheduledTask` (`registry.go`) with a stable `builtin_key`; a reconciler converges them into per-tenant rows, creating where `AppliesTo` holds and retiring (never deleting) where it stops. Rows are claimed in **lanes** (`lane.go`): `agent` is serialized because everything in it shares one Anthropic rate limit — mark a task `LLMBound` to land there — while `function` runs native work several wide.
- `internal/slack/` — Slack integration: event handler, OAuth flow, API client
- `internal/sse/` — Server-Sent Events writer (used by card chat today; reusable for future ambient-feed pushes)
- `internal/transcribe/` — Voice transcription via local whisper.cpp (optional; gated on `WHISPER_BIN`/`WHISPER_MODEL`)
- `internal/chat/` — Chat orchestration for the web UI: card-scoped (long-press a card) or scoped to any app object via `chat.Scope` (poster chat, template chat); session keyed by `(app, kind, id, user)` so follow-ups attach
- `internal/posterrender/` — Client and child-process supervisor for the poster renderer: the Node service under `renderer/` (TSX in a V8 isolate → validated element tree → Satori → PNG). Kit starts it from `POSTER_RENDERER_DIR` and talks HTTP on localhost; `POSTER_RENDERER_URL` points at one running elsewhere. `make renderer-test` runs its offline tests; the Go end-to-end test in `internal/apps/posters` exercises the wire contract

## Data Model

14 core tables: tenants, users, roles, user_roles, skills, skill_references, skill_scopes, rules, rule_scopes, memories, jobs, job_scopes, sessions, session_events. Apps add their own tables prefixed with `app_`. Named agents add `agent_profiles` (one-to-one with an `is_agent` user), `agent_tools` (grants) and `agent_runs` (one row per run, the cost ledger; a unique partial index allows one live run per task), plus `users.is_agent` and `app_tasks.origin_slack_channel` / `origin_slack_thread_ts` / `on_behalf_of`. An agent's `slack_user_id` is synthetic (`models.AgentSlackID`): anything that DMs, syncs or attributes to "a user" must skip `is_agent` rows. FTS indexes on skills.content, skills.description, skill_references.content, memories.content.

## Production Debugging

> **Do NOT prefix remote commands with `dokku`.** The key now goes through
> Dokku's `sshcommand` force-command wrapper, which injects the binary for
> you:
>
> ```bash
> ssh dokku@apps.twdata.org 'logs kit --num 200'            # works
> ssh dokku@apps.twdata.org 'dokku logs kit --num 200'      # "is not a dokku command"
> ```
>
> Same for `postgres:connect`, `config:get`, and the rest.
>
> This flipped at some point: the key used to get a plain shell, so everything
> needed the binary named explicitly, and this file said to prefix. It has
> since been re-added properly (via `dokku ssh-keys:add` / `sshcommand acl-add
> dokku <name>`, which writes a `command="..."` entry in
> `/home/dokku/.ssh/authorized_keys`). Verify with `ssh dokku@host 'version'`:
> a bare subcommand that answers means the wrapper is in place.
>
> **The failure is quiet in a pipeline**, in BOTH directions. The refusal goes
> to stderr, so `ssh ... 'dokku logs kit' 2>&1 | grep -i error` prints nothing
> and reads as "no errors" rather than as a broken command. If a log check
> comes back suspiciously clean after a deploy, check the command form before
> believing it.

### Logs
```bash
# Recent logs (adjust --num as needed)
ssh dokku@apps.twdata.org 'dokku logs kit --num 200'

# Filter for specific topics
ssh dokku@apps.twdata.org 'dokku logs kit --num 500' 2>&1 | grep -i "error\|task\|sync"
```

### Database queries
```bash
# One-shot query (heredoc piped to postgres:connect)
ssh dokku@apps.twdata.org 'dokku postgres:connect kit-db' <<'SQL'
SELECT id, slack_team_id, name FROM tenants ORDER BY created_at;
SQL

# List postgres services
ssh dokku@apps.twdata.org 'dokku postgres:list'
```
The container has no shell (`dokku enter` fails with no /bin/bash); always
go through `postgres:connect`.

Reading a single value back into a shell variable needs the psql formatting
flags, or you capture the column header and the row-count banner along with it
— and a value padded with those is wrong in a way that shows up much later as
an unexplained 401:
```bash
ssh dokku@apps.twdata.org 'dokku postgres:connect kit-db' <<'SQL' | tail -1
\pset tuples_only on
\pset format unaligned
SELECT feed_token FROM app_event_settings LIMIT 1;
SQL
```

### MCP tools for debugging
- `list_sessions` / `get_session_events` — inspect your own agent session history. For debugging another user's sessions, query the DB directly (`postgres:connect kit-db` via SSH) — the MCP surface is scoped to the caller so admins can't read other users' email/memory traces.
- `run_job` — run a scheduled job you created; `dry_run: true` captures messages without posting. Admins cannot run another user's job via MCP (the scheduled agent would act as that user's identity); for SRE-style one-off triggers on someone else's job, go through the DB or operator CLI.
- `find_user` — verify user display names and IDs

### Common checks
- **User has no display name?** Ask them to send a Slack message, or trigger the "Sync user profiles from Slack" builtin job yourself (you'll need to own that job — builtins belong to whoever installed them).
- **Job misbehaving?** After the job posts its first message, its session's `slack_thread_ts` is the real Slack message ts (not a synthetic `task-*` value — note the legacy prefix in the code). If the job is yours, use `list_sessions` → `get_session_events`. If it belongs to another user, query `sessions` + `session_events` in the DB.
- **Tenant confusion?** Query `tenants` table to see all workspaces and their `slack_team_id`.

### Voice transcription (optional)
Card chat's mic button requires a local whisper.cpp install plus ffmpeg on the PATH. Typed chat works without either.
```bash
# One-time setup on the host (Dokku example)
git clone https://github.com/ggerganov/whisper.cpp /opt/whisper.cpp
make -C /opt/whisper.cpp
curl -L -o /opt/whisper.cpp/models/ggml-base.en.bin \
  https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-base.en.bin
apt-get install -y ffmpeg
```
Then set these env vars on the deploy:
- `WHISPER_BIN=/opt/whisper.cpp/main` (or `whisper-cli` build)
- `WHISPER_MODEL=/opt/whisper.cpp/models/ggml-base.en.bin`
- `FFMPEG_BIN=ffmpeg` (defaults to PATH lookup)
Unset any of these and the mic button is hidden in the PWA.

## Agent Loop

Observe (Slack message) -> Reason (Claude Haiku) -> Act (tool call) -> Feed Back -> Repeat or Stop. Max 10 iterations. Terminal tool: `send_slack_message`. Session history reconstructed from session_events. System prompt assembled from: platform rules + tenant info + user roles + DB rules + skill catalog + recent memories.
