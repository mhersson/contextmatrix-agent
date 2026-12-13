package orchestrator

import (
	"context"
	"log/slog"

	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
)

// modelSelectedKind records on the run transcript which model a phase ran on
// and where it came from. A pin, a row entry and the channel default can name
// the same slug, so the model alone cannot tell them apart; source does.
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
		"source":  p.Source.String(),
	})
}

// notePick records one seat's pick: the model_selected transcript event and the
// `selector: pick` log line.
func (o *run) notePick(phase, subtaskID string, p registry.Pick) {
	emitModelSelection(o.d.Emit, phase, subtaskID, p)

	slog.Info("selector: pick",
		"card_id", o.d.Cfg.CardID, "phase", phase, "model", p.Model,
		"source", p.Source.String())
}

// firstNote reports whether key has not been noted yet on this run, marking it
// noted. Safe from concurrent goroutines.
func (o *run) firstNote(key string) bool {
	o.noteMu.Lock()
	defer o.noteMu.Unlock()

	if o.noted == nil {
		o.noted = map[string]bool{}
	}

	if o.noted[key] {
		return false
	}

	o.noted[key] = true

	return true
}

// pinnedPick is the pick for a coder or reviewer pin that applies to the run.
func pinnedPick(reg *registry.Registry, model string) registry.Pick {
	return registry.Pick{
		ModelSpec: registry.ModelSpec{Model: model, ContextWindow: reg.ContextWindow(model)},
		Source:    registry.SourcePinned,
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
			Source:    registry.SourceDefault,
			Duplicate: i > 0,
		}
	}

	return seats, avoid[def]
}
