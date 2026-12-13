# Model selection

Selection is **deterministic**: the LLM never names a model, and there is no
measured-capability gate. The orchestrator seats and the run kinds run the
operator's orchestrator row, each subtask's coder, its pre-commit verify fix
and the card's fix rounds run the coder row, and the review panels run the
reviewer row (Rows, below). The mob seats and the verify proposer are
**priors-only**: deterministic code maps a fixed complexity tier (complex for
a mob seat, simple for the verify proposer) to a cost-optimal reviewer model.

## Rows

CM also sends each run a model row per role, the order in which the operator
wants that role's models tried. The registry reads the rows and walks them
(`internal/registry/rows.go`). The orchestrator seats and the run kinds read
the orchestrator row (Orchestrator seats, below); the subtask coder, the
pre-commit verify fix (Subtask coder seats, below) and the card's fix rounds
(Card fix seats, below) read the coder row; the review panels read the
reviewer row (Review panels, below). The mob seats and the verify proposer
still pick by tier, as the sections after Rows describe.

### Row inputs

`registry.FromSelection` reads three fields of `SelectionContext`, for the
run's channel only (the endpoint, or Claude Code):

- `rows` - an ordered model list per role: `orchestrator`, `coder`,
  `reviewer`. A role CM omits, or whose list is null or empty, has no row;
  `rows` absent or `{}` means no row for any role. Rows arrive as the operator
  stored them, not filtered: the agent skips unusable entries at run time.
- `models` - the context window and per-token prices of every model the run
  can pick that the channel serves (the rows' entries, the channel default and
  the card's pins). On Claude Code each entry is keyed by its Claude Code ID: an
  alias (`opus`, `sonnet`, `haiku`, `fable`) or the normalised `claude-*` ID.
  An empty list means CM could not load the gateway's list.
- `blacklist` - the instance blacklist, endpoint only.

### Usable entries

An entry is skipped when it is excluded in this run (a model proven
harness-incapable), blacklisted (endpoint only), absent from a non-empty
`models` (endpoint only), or its known context window is smaller than the
work's estimate. A window of 0 is unknown and counts as fitting.

### The walk and the seat fill

A walk takes the first usable entry at or after a start position; a position
past the end of the row starts at its last entry. No usable entry left means
the row gives no model.

An N-seat pick takes the usable entries it is not asked to avoid (for a review,
the models that wrote the code), in row order, and repeats them in order when
there are fewer than N, flagging each repeat as a duplicate. An avoided entry
is seated only when no other entry is usable, and the fill then tells its
caller that the preference broke. So the row `[A (wrote the code), B, C]`
fills three seats as `B, C, B`. The review panels fill their seats this way.

### Channel default and effort

The channel default (the payload `model`, else the serve default, else the
compiled-in default) runs when a role's row gives no model. The registry's
check for it (`DefaultUsable`) skips it when it is excluded in this run or
blacklisted (endpoint only), never as not served and never for its window. The
coder seats and the review panels run the default only when that check
passes, and refuse otherwise (Subtask coder seats, Card fix seats and Review
panels, below). The orchestrator seats and the run kinds have no refusal to
fall back to and run the default even when it is excluded or blacklisted. The
mob seats and the verify proposer reach the default through the tier selector
(see Fallback and pins), which also bars it when its window cannot hold the
work.

On Claude Code a row may carry an `effort` level for its role; empty leaves the
channel's effort (`claude_code.effort`). The orchestrator seats and the run
kinds run at the orchestrator row's effort, every coder-role run (the subtask
coder, the pre-commit verify fix and the card's fix rounds) at the coder
row's, and every review panel seat at the reviewer row's, whichever model
runs: a row entry, the role's pin or the channel default. The mob seats and
the verify proposer apply no row effort yet.

### Orchestrator seats

The orchestrator row drives the plan phase's model (brainstorm, diagnose, the
planner and its test-split revision, the plan gate), the review gate, review
synthesis, the mob moderator, the document phase, the PR body and Copilot
triage. Each resolves, first match wins (`resolveOrchestratorModel` in
`internal/orchestrator/plan.go`):

1. the card's `model_orchestrator` pin, when it applies (Fallback and pins,
   below);
2. the first usable orchestrator-row entry;
3. the channel default.

Every resolution passes the run's exclusion set, so a seat resolved after an
incapable report walks on to the next usable entry: the plan phase re-resolves
after an incapable diagnosis, and synthesis retries once on the re-resolved
model. The run kinds `investigate` and `analyse` walk the same row with no pin
and no exclusion (`internal/runkind/model.go`).

### Subtask coder seats

Each subtask's coder, its pre-commit verify fix and the mob checkpoint's revise
pass resolve, first match wins (`resolveCoderModel` in
`internal/orchestrator/execute.go`, and the subtask branch of
`resolveFixModel`):

1. the card's `model_coder` pin, when it applies (Fallback and pins, below);
2. the first usable coder-row entry at or after the subtask's position, for
   the work's context-window estimate;
3. the channel default, when `DefaultUsable` passes.

Nothing usable parks the run with the stop cause `no_model`: the coder with
`NoModelError`, the verify fix with the no-fix-model review park. Every
resolution passes the run's exclusion set, so a coder re-selected after an
incapable report walks on to the next usable entry. The walk skips no model
for having failed a fix pass.

The position is the subtask's `coder` marker key. A quality failure moves it
one past the entry that ran, never behind the saved position, once, when the
failure is recorded; a pin, a row of fewer than two entries, a volume-only turn
cap and an incapable model move nothing. [orchestrator.md](orchestrator.md#coder-row-position) has the full
rule.

### Card fix seats

The card's fix rounds - the review fix (autonomous and HITL rounds), the
authoritative pass's fix, the CI and Copilot gate fixes and the post-approval
cleanup pass - resolve, first match wins (the card branch of `resolveFixModel`
in `internal/orchestrator/review.go`):

1. the card's `model_coder` pin, when it applies (Fallback and pins, below);
2. the first usable coder-row entry at or after the card's fix position, for
   the fix prompt's context-window estimate;
3. the channel default, when `DefaultUsable` passes.

Nothing usable parks the run in review with the stop cause `no_model` (the
no-fix-model review park). The walk skips no fixer for having failed: a failed
round has already moved the position past it, and on the last entry, a
one-entry row or the channel default the next round runs the same model again,
bounded by the review loop's attempts cap, the board's `review_attempts`
ceiling and each gate's round cap. A pin that applies is the exception: after
one failed fix round in the run, the next round parks instead (the
exhausted-fixers review park, also `no_model`); the cleanup pass is exempt and
runs anyway.

Every card fix seat shares the one fix position, the parent card's `fix`
marker key, which a re-plan resets. A failed fix round moves it one past the
entry that ran; a pin, a row of fewer than two entries, the
channel default, a turn cap with a green or skipped verify behind it, a gate
fix that pushed while CI stayed red, a HITL round and an incapable model move
nothing. The authoritative pass's fix runs the current position (a red verify
at its gate has already charged the fix of the round before), and only its
turn budget is sized one tier up; the cleanup pass reads the position and
never moves it. [orchestrator.md](orchestrator.md#coder-row-position) has the
full rule.

### Review panels

Every review round's panel and the authoritative pass's panel are filled the
same way, one seat per lens: three specialists, or one generic reviewer on a
POC card without mob review. The authoritative pass gets no stronger models.
First match wins (`reviewPanel` and `reviewerSeats` in
`internal/orchestrator`):

1. the card's `model_reviewer` pin, when it applies (Fallback and pins,
   below), in every seat;
2. the reviewer row's seat fill (The walk and the seat fill, above), for the
   diff's context-window estimate, avoiding the models that wrote code in this
   run: every subtask coder and every fix coder (the pre-commit verify fix and
   the card's fix rounds) that ran. A model that wrote code in an earlier run
   is not known to it;
3. the channel default in every seat, when `DefaultUsable` passes.

A seat that repeats an earlier seat's model is flagged `(repeat)` in the card
log's `review panel:` line, and a pinned seat `(pinned)`. A panel of several
seats on one model gets one more card line, once per run on the ordinary
rounds and once on the authoritative pass. When a model that wrote the code is
seated because nothing else may run (row entries, or the channel default), the
card log says so once per run. Nothing usable parks the run in review with the
stop cause `no_model` (the no-reviewer review park).

### Context windows

A model's context window (the window a phase run, a run kind and reasoning
replay use) comes from `models`. The key is the slug on the endpoint and the
Claude Code ID on Claude Code, so `anthropic/claude-opus-5.5` finds
`claude-opus-5-5` and a form the Claude Code check rejects is never found. The
tier selector's window filter below reads the candidates' windows.

## Inputs

The selector's inputs arrive at run start from CM's `SelectionContext` payload
(`registry.FromSelection`): the candidate set, per-role quality priors,
operator favorites, the blacklist, the per-role tier ladders (`tier_bars`),
and the price headroom (`price_headroom`). Nothing is embedded in the binary,
and the only host-side selection setting is `default_model`; the
Artificial-Analysis sourcing, normalization, the ladders and the headroom live
on the ContextMatrix side. The selection rule itself is the `selection`
package of `contextmatrix-protocol`, shared with CM so its admin preview and
the agent's real pick are one implementation; `internal/registry` is the
agent's adapter over it.

## Eligibility and choice

A candidate must not be blacklisted, must fit the context window, and must
carry a per-role quality prior clearing the tier bar of that role's ladder.
Every candidate CM ships is tool-capable, so the selector has no tool gate.
Among eligible candidates, an operator favorite wins outright; otherwise the
selector picks the most capable candidate within a price headroom of the
cheapest. The headroom is the operator's value from the payload
(`price_headroom`, set on the ContextMatrix Model selection admin page);
absent or below 1 it is the built-in 1.5x.

The headroom is not configurable on the agent host. A `serve.yaml` that still
carries the old `selector_price_headroom` key fails startup with a message
naming the admin page; `contextmatrix-agent config validate <file>` reports the
same error, so a live file can be checked before a deploy.

## Tier ladders

There is one ladder per role, coder and reviewer. The operator edits both on
ContextMatrix's admin page (Model selection); CM sends them with each run as
`SelectionContext.TierBars`, role name to tier name to bar. A role CM sends
nothing for uses the built-in bars, which both roles share: simple 0.50,
moderate 0.76, complex 0.82, critical 0.90. A partial ladder merges over the
built-in bars. Every coder seat walks the coder row, so the coder ladder is
validated but picks no model.

The agent validates each role's ladder with the shared rule (known tier
names, every bar in [0,1], non-decreasing from simple to critical). A ladder
that fails falls back to the built-in bars for that role only, the other
role's ladder still applies, the run never fails on it, and the card gets
one log line per failed role:

```text
selector: reviewer tier ladder from the payload did not validate (tier bars: ladder must not decrease: moderate 0.76 is below simple 0.9) - using the built-in bars
```

The ladder is not configurable on the agent host. A `serve.yaml` that still
carries the old `selector_tier_bars` key fails startup with a message naming
the admin page.

## Vendor diversity on mob discussions

Mob discussions add a soft vendor-diversity preference: each seat first
considers only vendors not yet seated, with the price band re-anchored on that
subset - so a diverse seat may cost more than the vendor-blind pick. When no
unseated-vendor candidate qualifies, the seat is picked vendor-blind.
Favorites bypass the preference.

## max_capability

A per-card `max_capability` flag (trigger payload, the `maxCapability` argument of
`registry.FromSelection`) overrides both favorites and the price
band: every tier pick chooses the most capable candidate in the tier
regardless of price. It keeps the tier bar, blacklist, in-run exclude set, window fit, and
vendor-diversity preference intact; equal quality still tie-breaks to the
cheaper model.

## Fallback and pins

When no candidate survives - nothing clears the tier bar, the pool is empty,
or no `SelectionContext` catalog arrives - the selector returns the capable
default, resolved with precedence: payload (the trigger's `default_model`)
first, then the serve-config default (`CMX_DEFAULT_MODEL`), then the
compiled-in `config.DefaultCapableModel`.

Pins are consulted separately in the orchestrator and always override the row
and the catalog path. A pin holds an endpoint model, or a Claude Code alias
(`opus`, `sonnet`, `haiku`, `fable`), `claude-*` ID or `anthropic/claude-*`
slug. Whether it applies depends on the run's channel:

- Claude Code: the pin passes the Claude Code ID check and runs as that ID.
  There is no membership check.
- Endpoint: the pin is in the run's model list (`models`). When the list is
  empty (CM could not load it), the pin applies unless it is a Claude Code form
  with no `/` (a bare alias or `claude-*` ID), which a gateway is not sent.

A pin that applies beats the in-run incapable exclusion and the blacklist. A
pin that does not apply is skipped with one card note per pin per run, and its
seat falls back as it would without a pin: to its row, else the channel
default. On Claude Code the note comes at run start, where the pin is
cleared.

## Reading a pick in the logs

Every rung selection writes two `slog` INFO lines with the same identifying
fields (`card_id`, `phase`, `model`, `requested_tier`), so a pick and its
field correlate in the log. The `selector: pick` line reports the winner;
the `selector: pool` line explains why it won.

```text
selector: pick card_id=... phase="mob review" model=high/one \
  requested_tier=complex met_tier=complex bar=0.82 prior=0.85 has_prior=true source=auto
selector: pool card_id=... phase="mob review" model=high/one \
  requested_tier=complex rung=complex rung_bar=0.82 role=reviewer \
  pool_top/one="prior=0.93 price=1.5e-05 outcome=out-of-band" \
  pool_high/one="prior=0.85 price=3e-06 outcome=selected" \
  pool_high/two="prior=0.83 price=3.3e-06 outcome=in-band" \
  filtered_prior-below-bar="mid/one,mid/two,low/one"
```

The pool line lists every candidate that reached the rung the pick was made
on (not the tier asked for - a clamped pick describes the rung it clamped to)
with its prior, per-token price, and outcome:

- `selected` - the pick.
- `in-band` - inside the price band but lower quality (or a quality tie lost
  to a cheaper model).
- `out-of-band` - priced above the cheapest candidate times the headroom.
  With `max_capability` the band is unbounded and nothing is out of band.

Catalog models that never reached the pool are aggregated by reason
(`filtered_<reason>="slug1,slug2"`), in catalog order: `prior-below-bar`,
`no-prior-for-role`, `excluded`, `blacklisted`,
`vendor-excluded`, `window-too-small`. A growing in-run exclude set shows up
as one growing `filtered_excluded` entry, so a discussion seat's pool reflects
the seats already seated. Exactly one pool line per pick; a pin or an off-ladder
capable-default pick consulted no rung and produces no pool line.

The line is emitted alongside every pick that went through the rung ladder:
mob discussion seats and verify-propose.

## Orchestrator seats on the transcript

`model_selected` events on the run transcript (the JSON-lines file a local run
writes with `--transcript`, and the container stdout the host captures per
card) record, per phase, which model ran. Ladder phases reach the transcript
through `noteShortfall` alongside their `selector: pick` and `selector: pool`
lines. The orchestrator seats consult no rung and record their pick with the
same event shape, under the phases `plan decision`, `review gate`,
`review synthesis`, `mob moderator`, `document`, `integrate` (the PR body) and
`pr_gates` (Copilot triage):

```json
{"seq":48,"kind":"model_selected","time":"2026-02-14T10:00:00Z","data":{"phase":"integrate","subtask":"","model":"anthropic/claude-sonnet","source":"row","tier_requested":"","met_tier":""}}
```

`source` is `row` when an orchestrator-row entry ran, `pinned` when a card pin
that applies chose the model, and `capable-default` for the channel default
(payload default or serve-config fallback - `PickSource` does not separate the
two). `subtask` is empty for these card-level phases, and `tier_requested` and
`met_tier` are empty because nothing scored the model against a bar. These
picks produce no `selector: pick` or `selector: pool` line. Emitting the event
does not change which model is chosen or whether the pin note fires.

The subtask coder (phase `coder`, with its subtask), every fix coder (phase
`fix coder`: the pre-commit verify fix and the card's fix rounds) and every
review panel seat (phase `review panel`, one event per seat) consult no rung
either. Their events carry `source` `row`, `pinned` or `capable-default` and
an empty `met_tier`; `tier_requested` is empty except on a coder pin, which
carries the bar the seat ran at. They write a `selector: pick` line and no
`selector: pool` line.
