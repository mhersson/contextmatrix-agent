package orchestrator

import (
	"context"

	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
)

// modelSelectedKind records on the run transcript which model a phase ran on,
// what the selector was asked for, and what the chosen model was worth. The
// operator's capable default and the lowest tier bar routinely resolve to the
// same slug, so the model name alone cannot separate a laddered pick from an
// off-ladder fallback; source is what separates them.
//
// events.Kind is a defined string type, so a repo-local kind needs no harness
// change. The consumer is the durable transcript (the JSON-lines file a local
// run writes, and the container stdout the agent host captures verbatim per
// card), not the live SSE stream: the shared log bridge skips kinds no arm
// claims, and a selection line per panel seat does not belong in an operator's
// live feed.
const modelSelectedKind = "model_selected"

// emitModelSelection writes one selection to the run transcript. subtaskID is
// empty for card-level phases. A nil emitter is a no-op, which is how the
// orchestrator is wired in tests that do not read the transcript.
//
// The field names and values are a wire contract: a transcript consumer parses
// them to answer, per phase, which model ran. Every phase emits where its model
// runs, so a selection line is always a record of use.
func emitModelSelection(emit *events.Emitter, phase, subtaskID string, p registry.Pick) {
	if emit == nil {
		return
	}

	emit.Emit(events.Kind(modelSelectedKind), map[string]any{
		"phase":   phase,
		"subtask": subtaskID,
		"model":   p.Model,
		// Where the model came from: a rung of the ladder, an operator
		// favorite, an operator pin, a row entry, or the channel default.
		"source": p.Source.String(),
		// The bar the phase asked for, which is what makes an unexercised
		// tier visible across runs.
		"tier_requested": string(p.RequestedTier),
		// The strictest bar this model's own prior actually clears, "" when
		// it has no prior. Without it a met request and a silently degraded
		// one are the same line.
		"met_tier": string(p.MetTier),
	})
}

// offLadderPick describes a coder or reviewer pin, a model chosen without
// consulting the tier ladder. It carries the bar the seat is sized at, if any
// (a reviewer pin has none), and no measured prior, because nothing scored
// this slug against a bar - which is what keeps it out of the shortfall
// advisory while still recording the choice on the transcript.
func offLadderPick(reg *registry.Registry, model string, role registry.Role, tier registry.Tier, src registry.PickSource) registry.Pick {
	return registry.Pick{
		Model:         model,
		ContextWindow: reg.ContextWindow(model),
		Role:          role,
		RequestedTier: tier,
		Source:        src,
		OK:            true,
	}
}

// emitOrchestratorModelSelection resolves the orchestrator model
// (resolveOrchestratorModel) and records the pick for phase on the transcript.
// It returns the resolved slug.
func emitOrchestratorModelSelection(
	ctx context.Context,
	reg *registry.Registry,
	emit *events.Emitter,
	warn pinWarnFunc,
	pinned, payload, fallback string,
	exclude map[string]bool,
	phase string,
) string {
	p := resolveOrchestratorModel(ctx, reg, warn, pinned, payload, fallback, exclude)
	emitModelSelection(emit, phase, "", p)

	return p.Model
}

// emitOrchestratorModel resolves and records the model an orchestrator seat
// runs on for phase: the run's pin, its once-per-run pin note and its in-run
// exclusion set. Every orchestrator seat resolves through it.
func (o *run) emitOrchestratorModel(ctx context.Context, phase string) string {
	d := o.d

	return emitOrchestratorModelSelection(ctx, d.Registry, d.Emit, o.warnOrchestratorPin,
		o.tc.ModelOrchestrator, d.Cfg.PayloadModel, d.Cfg.DefaultModel, o.excludedModels(), phase)
}

// orchestratorEffort is the Claude Code effort of an orchestrator seat's run:
// the orchestrator row's, whichever model runs (an entry, the pin or the
// channel default); "" for the executor's own.
func (o *run) orchestratorEffort() string {
	return o.d.Registry.RowEffort(registry.RoleOrchestrator)
}

// reviewerEffort is the Claude Code effort of a review panel's runs: the
// reviewer row's, whichever model runs (an entry, the pin or the channel
// default); "" for the executor's own.
func (o *run) reviewerEffort() string {
	return o.d.Registry.RowEffort(registry.RoleReviewer)
}

// reviewerSeats fills n reviewer seats from the reviewer row, skipping the
// run's exclusions (Registry.Seats: row order, repeats flagged, entries in
// avoid seated only when nothing else is usable). When the row gives no seat,
// the channel default fills every seat if it may run, each after the first a
// repeat. broke reports that a model in avoid was seated. No seats when
// neither may run.
func (o *run) reviewerSeats(n int, avoid map[string]bool, estTokens int) (seats []registry.Pick, broke bool) {
	reg := o.d.Registry
	skip := o.excludedModels()

	if seats, broke = reg.Seats(registry.RoleReviewer, n, avoid, skip, estTokens); len(seats) > 0 {
		return seats, broke
	}

	def := reg.Default()
	if n <= 0 || def == "" || !reg.DefaultUsable(skip) {
		return nil, false
	}

	seats = make([]registry.Pick, n)
	for i := range seats {
		seats[i] = registry.Pick{
			ModelSpec: registry.ModelSpec{Model: def, ContextWindow: reg.ContextWindow(def)},
			Role:      registry.RoleReviewer,
			Source:    registry.SourceDefault,
			Duplicate: i > 0,
			OK:        true,
		}
	}

	return seats, avoid[def]
}
