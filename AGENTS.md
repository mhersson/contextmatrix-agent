# AGENTS.md - ContextMatrix Agent

Orientation for working **on** this codebase: package layout, conventions,
invariants, and commit discipline. For what the project is and how to run it,
see [`README.md`](README.md).

ContextMatrix Agent is a Go agent harness that runs as ContextMatrix's **task
backend**. One binary, two roles: **`serve`** hosts CM lifecycle webhooks and
launches one Docker worker container per card and per run kind; **`work`** is
the container entrypoint that clones the target repo, claims the card, drives
the harness (HITL or autonomous), then commits, pushes, and reports back. It edits target
repositories but treats ContextMatrix - reached over MCP - as the source of
truth for card state. Backend selection lives in ContextMatrix, not here.

## Reference documents

Read the relevant one before working in its area:

| Document                  | Read before working on                                                                                          |
| ------------------------- | --------------------------------------------------------------------------------------------------------------- |
| `docs/orchestrator.md`    | The FSM: phases, git workflow, review loop, verify resolution, plan split, HITL gates, budget/context bounds, repo grounding, task skills, POC projects. |
| `docs/pr-gates.md`        | The `pr_gates` phase: CI gate, Copilot gate, triage verdicts, thread replies.                                    |
| `docs/model-selection.md` | Selection policy: tier bars, favorites, vendor diversity, `max_capability`, fallback precedence.                 |
| `docs/secrets.md`         | Credential staging, the LLM proxy, env scrubbing, redaction, `verify.env` pass-throughs.                         |
| `docs/observability.md`   | Prometheus metrics and the admin listener.                                                                       |
| `docs/custom-images.md`   | Custom worker images and `CMX_READ_ONLY_ROOTS`.                                                                  |
| `docs/run-kinds.md`       | Run kinds: `POST /run-kind`, keying, kill and listing, credentials, inputs, the terminal status.                 |

## Channels to ContextMatrix

| Channel            | Direction    | Transport                          | Carries                                                                                |
| ------------------ | ------------ | ---------------------------------- | -------------------------------------------------------------------------------------- |
| Lifecycle webhooks | CM → `serve` | HMAC over `contextmatrix-protocol` | trigger / run-kind / kill / stop-all / message / promote / end-session                 |
| Status callbacks   | `serve` → CM | HMAC, `POST /api/agent/status`     | running / completed / failed, each with the run id; a terminal one with the stop cause |
| Card operations    | `work` → CM  | **MCP tools** (`CM_MCP_API_KEY`)   | claim, heartbeat, report_usage, set phase, transition, complete, …                     |

Card progress runs over **MCP, never raw HTTP** - the rule ContextMatrix
enforces for agents. Before promoting an autonomous card, `serve` also makes one
fail-closed signed GET, `verify-autonomous`, to
`/api/v1/cards/{project}/{cardID}/autonomous`.

## Architecture

```
cmd/contextmatrix-agent/main.go → entrypoint; builds the cobra root command

internal/cli/        → cobra commands: run, serve, work
internal/config/     → koanf config; Config (harness) and ServiceConfig (serve); CMX_* env tags
internal/registry/   → the agent's model selection: FromSelection reads the run payload for the run's channel - the per-role model rows with their walk and seat fill (rows.go), the model list (context windows, and on the endpoint whether a card pin applies), the blacklist - and builds the shared contextmatrix-protocol/selection tier selector (candidates, priors, favorites, per-role tier ladders, price headroom) for the seats that still pick by tier; reachability and pool logging stay agent-side

# Autonomous executor - the FSM and its container lifecycle
internal/orchestrator/ → hand-written FSM plan → execute → document → review → integrate → pr_gates → done; phase persistence; git finalize
internal/modelexec/   → the model executors behind orchestrator.Executor: Harness forwards to harness.Run / SpawnSubagents over the run's LLM client; Claude runs contextmatrix-vendorkit's `claudecode.Run` (the `claude` binary on the operator's subscription; worker images install 2.1.322, the release vendorkit tested), selected for `claude_code` runs
internal/mob/          → A2A mob-session engine: seats, moderator, loopback JSON-RPC server, transcripts - discussions for plan/review/execute checkpoints
internal/verifyexec/   → verify-command probing + bounded exec; used by cli run and the orchestrator verify gate
internal/worker/       → the `work` lifecycle: clone, claim, run the FSM (HITL-gated or autonomous), commit/push, PR; wires the orchestrator deps
internal/executor/     → Executor interface + DockerExecutor; Tracker (concurrency + awaiting-human gate); watchdogs
internal/attempt/      → stamps the per-card container-run ordinal onto the transcript envelope, so a restarted card's overlapping event sequences stay distinguishable
internal/runoutcome/   → the worker's last stdout line (run_outcome): why the run ended; written by work, read by serve
internal/cardid/       → the card ID pattern shared by work and /run-kind
internal/runinput/     → a run kind's input dir on disk (<log_dir>/.run-inputs/<run id>/), mounted read-only at /run/cm-input
internal/runkind/      → sandboxed run kinds: one file per kind, no MCP; entered from work when CM_RUN_KIND is set
internal/secrets/      → Source (static env file) + RunCredentials (stages per-run CM-provisioned credentials)

# serve plumbing
internal/webhook/    → HTTP server for lifecycle webhooks; embeds backendkit's webhookcore.Core (HMAC auth, drain gate, request metrics, SSE /logs, health/readyz/images) and adds the agent-only lifecycle handlers plus /message dedup over webhookcore's DedupCache; mounts backendkit's llmproxy at /llm
internal/callback/   → status callbacks to /api/agent/status; VerifyAutonomous (fail-closed)
internal/cmclient/   → MCP client for CM card operations (one agent identity per card)
internal/filelog/    → raw container-output file logs, one per card, one per run kind of a card, and one per card-less run kind (<log_dir>/<project>/<card_id>.log, <card_id>-<kind>.log, <kind>.log; always on, default ~/.contextmatrix/agent/logs; pruned after log_retention_days); section.go copies one run's section of a card's log for investigate and analyse
internal/metrics/    → thin wrapper over backendkit's shared metrics bundle (cm_agent_* collectors, NormalizeEndpoint label allowlist); keeps the agent-only callback-retries counter
internal/buildinfo/  → the build /health reports: ldflags-stamped version, commit and build time plus the embedded merge history (history/merges.log, parsed by protocol's changelog)

internal/kata/       → embedded throwaway kata fixture used by tests

docker/Dockerfile.worker → multi-target worker image family (agent binary + git/rg/fd/gh/shellcheck/shfmt/kubectl/kustomize/yq/task/zip/unzip baseline; default `full` = Go/Node/Python/Rust toolchains; slim `go-node`/`python`/`rust`/`jvm-node` variants; Debian packages come from Debian's signed repos; downloaded Go/Node/rustup/Maven/gh/yq/task/claude are pinned + SHA-verified; npm/yarn/pip/ty/ruff are version-pinned from their registries)

# Inner loop - the external github.com/mhersson/contextmatrix-harness module
# (events, llm, tools, harness, redact): the FSM-free loop, the LLM client, the
# jailed tool registry (including the `skill` tool), the event stream, and secret
# redaction. This repo depends on it; it takes no dependency on this repo.

# Claude Code runs - the external github.com/mhersson/contextmatrix-vendorkit
# module (claudecode): drives `claude -p` over a loopback tool bridge for the
# Claude Code executor in internal/modelexec.

# Shared serve plumbing - the external github.com/mhersson/contextmatrix-backendkit
# module (frames, webhookcore, logbridge, metrics, taskskills, llmproxy): the
# transport core (HMAC auth, drain gate, SSE /logs), the shared metrics bundle,
# the log bridge, the task-skills resolver, and the LLM proxy, shared with
# contextmatrix-chat.
```

## Boundary discipline (the load-bearing invariant)

The harness core lives in the standalone `contextmatrix-harness` module; its own
`make deps-gate` keeps the `harness` package importing only `events`/`llm`/
`tools` and the module free of any `contextmatrix-*` dependency. In this repo:

- `internal/orchestrator` imports the harness module (`harness`, `llm`, `tools`,
  `events`) plus `registry`, `cmclient`, `config`, `mob`, and `verifyexec`. It
  **never** imports `worker` or `modelexec`; the git and card-ops surfaces
  (`Ops`, `GitOps`, `PRCreator`) and model runs (`Executor`) are injected as
  interfaces declared in the orchestrator package.
- `internal/worker` is the only place that wires the full stack together.

If a change tempts you to push orchestration, protocol, or policy down into the
harness module, push the dependency the other way instead - inject it behind an
interface the consumer satisfies.

## Target-language agnosticism (an invariant)

The agent is **language-agnostic with respect to the target project**: prompts,
file detection, commit/staging guards, and repo grounding must carry no
assumption about the target's language or ecosystem, and no hard-coded tool or
directory names (`go build`, `node_modules`, `vendor`, `npm`, …). The
repository's own metadata - its `.gitignore`, its tracked files, its declared
config - is the single source of truth for what to ignore, stage, or read; when
you must exclude or classify a path, ask the repo (git, `.gitignore`, content
inspection), never a built-in ecosystem list.

The only sanctioned ecosystem knowledge is the verify-resolution convention
tables (`detectRows` in `internal/orchestrator/verify.go`), the nested verify
scan's skip list (`nestedSkipDirs` in `verify_nested.go`), the verify-failure
excerpt markers (`verifyFailureMarkers` in `verify.go`), the JVM toolchain
probe (`probeJava` in `internal/verifyexec/verifyexec.go`), the checkpoint
environment probes (`envProbes` in `envfacts.go`), and the CI gate's
workflow-file probe (`.github/workflows` in `internal/worker/cisignals.go`).

## Tech stack

Go 1.27+, **cobra** + **koanf** (not viper), the **Docker SDK**
(`github.com/moby/moby/client` + `github.com/moby/moby/api`), the **Go MCP SDK**
(`github.com/modelcontextprotocol/go-sdk`) for card ops, and **testify**
(`assert`/`require`). Three rules that are easy to get wrong:

- HMAC is `contextmatrix-protocol`'s job - do not re-implement it locally.
- Git tokens and the LLM endpoint are CM-provisioned per run - the agent
  carries no local credential config and mints no git tokens or upstream
  LLM keys itself.
- The LLM endpoint (OpenAI-compatible `/chat/completions`) is spoken over **raw
  HTTP** behind a narrow `Send`/`SendStream` interface - no SDK in the hot path.
  In `claude_code` mode the `claude` binary (contextmatrix-vendorkit) replaces
  it. Worker images install 2.1.322, the release vendorkit tested
  (`claudecode.Version`), not a hard pin: another version on the host or in a
  custom image only warns at worker start.

## Coding conventions

### Go

- Everything lives under `internal/` - nothing exported outside the module.
- Interfaces belong in the package that **uses** them; the worker provides the
  orchestrator's `Ops`/`GitOps` implementations, for example.
- Wrap errors with `fmt.Errorf("operation: %w", err)`. Never swallow errors.
- `context.Context` is the first parameter of any function that does I/O.
- No global state, no `init()` functions. Dependencies injected via struct
  fields, wired in `cli`/`worker`/`serve`.
- Constructors return concrete types; consumers take interfaces.
- Logging: `log/slog` with structured fields. No `fmt.Println` in production
  paths; in-container events go through the event stream, not stdout.
- Tests sit next to code (`harness.go` → `harness_test.go`), table-driven, with
  `t.Helper()` in helpers and `t.TempDir()` for scratch dirs.
- Tests must exercise behavior. A test that only fails when someone rewords a string, renames a heading, or edits prose is not a test - do not write it, and delete it when found. Asserting exact text is legitimate only where the text is a wire contract a consumer parses; if no code reads it, no test should pin it.
- **Format with `gofumpt -w .` (`make fmt`), not `gofmt`.** CI flags the
  difference.
- **Spell names out.** Use "agent", never "cmr". No abbreviations in config
  keys, code, comments, or commit messages.

### Git credentials

All git tokens are CM-provisioned per run; never read raw tokens from config or
env. Staging, refresh, and redaction mechanics: `docs/secrets.md`.

### Config

`internal/config` has two structs. The harness `Config` uses precedence
**defaults < file < env < flags**, with pointer-optionals so "unset" is distinct
from a zero value, separate `Defaults()`/`Validate()`, and a `PrintRedacted`
that keeps secrets out of `--print-config`. The serve `ServiceConfig` layers
**defaults < file < env** only (no flags), with value-typed fields. Env keys are
tag-driven under the `CMX_*` prefix; nested keys use `__`
(`CMX_PROVIDER__SORT` → `provider.sort`). Secrets arrive via env or a mounted
file only - never via flags or committed YAML.

- Card-lifecycle knobs are a `ServiceConfig` key, relayed by `buildLaunchSpec`
  (`internal/webhook/handler.go`) as `CMX_*` container env and parsed in
  `internal/cli/work.go` `specFromEnv` into `RunSpec`; never a `Config` field
  or a `run` flag.

### Documentation

- Documentation must always be true: every statement matches the code at
  HEAD, and a change that makes a doc line false updates it in the same
  commit.
- Document the current state - what exists now and why, not how it got here.
- Comments explain only non-obvious decisions, constraints, safety invariants,
  or workarounds. Do not narrate what code does or record change history; git
  holds history. Keep comments to one or two tight lines unless a longer
  explanation is genuinely necessary. Rewrite or delete if you find comments
  that don't follow this rule.
- Never use em-dashes; use hyphens (-).
- Never reference plan phases, task numbers, or private card IDs in doc comments.

## Key domain rules

Summaries only - full detail lives in the reference documents above.

1. **Orchestrator phases.**
   `plan → execute → document → review → integrate → pr_gates → done`.
   The current phase is persisted to the card via MCP before each phase;
   persisted phase + an incrementally pushed branch give crash-resume.
2. **Git workflow.** One commit per subtask; push after every subtask and every
   review round. Review fixes are `--fixup` commits; integrate autosquashes and
   force-pushes with lease. Work branch `cm/<card-id>`, or `cm/<card-id>-<KEY>`
   for a card imported from Jira (key kept uppercase so GitHub for Jira links
   it); the ID and key are validated before they reach any refspec. A playbook
   run may create its missing `playbook/` base branch from a source branch with
   a create-only push before cutting the card branch; that is the only push
   allowed outside the card-branch guard.
3. **One container per top-level card.** On the harness all subagents run in-process
   on one shared workspace (in `claude_code` mode each run is a `claude` process
   in the same container); the main solver writes sequentially, and review
   panels and mob seats are read-only fan-outs.
4. **Review = 3 specialists** (one generic reviewer on a POC card without
   mob review) behind a spec/test gate, looping to the
   `review_attempts` cap (default 3, range 1-6). The synthesis verdict is
   severity-gated: approval cannot carry a critical or important finding.
5. **Model selection is deterministic.** The orchestrator seats and run kinds
   run the orchestrator row, each subtask's coder and verify fix the coder row
   from the subtask's saved position, the card's fix rounds the coder row from
   the card's fix position, and the review panels the reviewer row; for the
   mob seats and the verify proposer code maps a fixed complexity tier to a
   model by quality priors. The LLM never names a model; there is no
   measured-capability gate. Pins always override.
6. **Context bounds.** On the harness, no compactor by default (in `claude_code`
   mode Claude Code compacts itself): a reply that nears the window
   mid-run, or a phase's final reply that nears it and is cut at the token
   limit, returns incomplete - a failed subtask, never a silent truncation.
7. **Per-card budget.** One cumulative USD ceiling (`CMX_MAX_CARD_COST`) spans
   the orchestrator and every subagent; a breach parks the card, never kills
   mid-turn. Claude Code mode enforces none.
8. **Verify resolution can park as blocked.** The ladder (declared → detected →
   proposed → skip) returns `ToolchainMissingError` when a toolchain is
   implicated but unrunnable; the card transitions to the board's `blocked`
   state when the move succeeds, and the card log says where the park left
   it. An environmental park, not a model failure.
9. **Secrets.** Per-run CM-provisioned credentials, bind-mounted read-only;
   the real LLM key stays on `serve` and workers get a per-run proxy token;
   tool subprocesses get a scrubbed env; every secret a run receives must be
   registered with the host-side log-bridge redactor. In `claude_code` mode the
   subscription token itself is staged for the worker.
10. **HITL gates + promote.** Same FSM, mode-gated on `Config.Interactive`; a
    `promote` frame closes the inbox so later gates auto-pass. Awaiting-human
    is live, not stalled.
11. **Task-skills.** Model-driven `skill` tool, filtered to the per-card
    `task_skills` subset; delivery is config-free (CM pointer, cloned once,
    mounted read-only). Distinct from `workflow-skills`.
12. **PR gates.** `pr_gates` gates on `await_ci` / `await_copilot_review`, up
    to 3 fix rounds per gate, then parks in review. Copilot verdicts land on
    the card and (best-effort) on the PR threads. `merge_pr` merges once the CI
    gate passes, else parks.
13. **Plan-time deliverable split.** The planner can emit `followup_cards`
    (independent deliverables only; cap 4, overflow parks), an optional
    `design_choice` (the chosen option and the rejected ones, carried to the PR
    body), and `unreachable_criteria` (review verifies each claim and exempts
    VERIFIED ones from the verdict).
14. **Repo grounding.** The workspace root's `AGENTS.md`/`CLAUDE.md` is
    injected verbatim into the model-driven phases (all but the integrate
    PR-body call); nested instruction files are enumerated as paths only,
    never embedded.
15. **POC projects.** `TriggerPayload.POC` → `CM_POC` → `Config.POC`, read
    once per run. Every POC card asks for main-behaviour tests only; without
    mob review it also gets one generic reviewer, blockers-only fix requests
    and no cleanup pass. The verdict code has no POC branch.
16. **Run kinds.** `POST /run-kind` launches sandboxed `check`, `investigate`,
    `analyse` and `guidance_pr` runs: keyed apart from a card run, no MCP key,
    one status at the end with the result and usage. `guidance_pr` is
    project-level (no card) and runs no model. See `docs/run-kinds.md`.

## Running and testing

```bash
make build          # write the merge history, go build ./... + the stamped contextmatrix-agent binary
make test           # go test ./...
make test-race      # CGO_ENABLED=1 go test -race ./...
make test-docker    # Docker integration suite; see the warning below
make lint           # golangci-lint run
make fmt            # gofumpt -w .
make docker-worker           # build the default (full) worker image
make docker-worker-variants  # build the go-node / python / rust / jvm-node variants
```

To drive the harness standalone against a local workspace (no ContextMatrix
needed), use `contextmatrix-agent run` - see the README's quick start.

Tests that shell out to `git`/`rg`/`fd` skip when those binaries are absent;
install them locally to exercise the full suite. `go test -race` runs in CI -
keep it clean.

`make test-docker` runs the executor's Docker integration suite against the
local daemon. It force-removes every agent-labelled container on that daemon,
so never run it against a daemon a live `serve` uses.

### Uncommitted artifacts

These are gitignored point-in-time records - never commit them: `*-RESULTS.md`,
`capabilities-*.json`, `capabilities-*.md`, `transcripts/`, `eval-out/`,
`.envrc`, and `internal/buildinfo/history/merges.log`, which `make build` and
`make install` rewrite from `git log` for the binary to embed.

## Mandatory verification before proceeding

Every change is fully tested and verified before the next, and before every
commit:

1. `make fmt` - gofumpt, not gofmt; CI flags the difference.
2. `make build` - zero errors.
3. `make test` - no regressions.
4. `make test-race` - clean.
5. `make lint` - clean.
6. `gofumpt -l .` - empty.

Fix any failure before moving on.

## Commit discipline

- **Never commit to `main`.** Work on a feature branch; tasks of a plan or
  scope the user approved commit there without asking again. Pushing a
  feature branch and opening a PR need no approval; merging a PR, pushing
  to `main` and pushing a tag each need explicit user approval.
- No session links in commits or PRs.

**NEVER** reference a plan phase, slice ID, task number, or a private
ContextMatrix card ID in commit messages, comments, or code - they are
meaningless to outside readers.

**ALWAYS** keep commit messages short, clear, and focused. Use bullet points in
the body to explain the "what" and "why"; avoid long paragraphs.

**ALWAYS** write conventional commit messages with a type, **scope**, and
concise description. For example:

```
feat(orchestrator): persist phase to card for crash-resume
fix(executor): kill idle containers on the watchdog interval
feat(registry): select cost-optimal model by complexity tier
```
