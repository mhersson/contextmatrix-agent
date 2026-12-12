package orchestrator

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
)

// warnUnresolvablePin emits a once-per-run advisory (slog warning, state-change
// event, card log entry) when a non-empty pin does not apply to the run's
// channel (resolvePin). It is safe to call from concurrent goroutines. Repeated
// calls for the same pinType produce exactly one set of outputs; the guard is
// reset only with the run.
//
// using names the model that runs instead; "" names none, for a seat whose
// fallback picks per subtask or per seat rather than one model.
//
// pinType must be "orchestrator", "coder" or "reviewer" and selects the guard
// field and the log prefix. Other values panic to catch misuse.
func (o *run) warnUnresolvablePin(ctx context.Context, pinType, requested, using string) {
	o.selMu.Lock()

	var guard *bool

	switch pinType {
	case "orchestrator":
		guard = &o.orchestratorPinWarned
	case "coder":
		guard = &o.coderPinWarned
	case "reviewer":
		guard = &o.reviewerPinWarned
	default:
		panic(fmt.Sprintf("warnUnresolvablePin: unknown pinType %q", pinType))
	}

	if *guard {
		o.selMu.Unlock()

		return
	}

	*guard = true
	o.selMu.Unlock()

	slog.Warn("model pin does not apply to this run",
		"card_id", o.d.Cfg.CardID, "role", pinType, "requested", requested, "using", using)

	if o.d.Emit != nil {
		data := map[string]any{
			"warning":   fmt.Sprintf("%s model pin does not apply to this run", pinType),
			"requested": requested,
		}
		if using != "" {
			data["using"] = using
		}

		o.d.Emit.Emit(events.StateChange, data)
	}

	note := fmt.Sprintf("%s model pin %q does not apply to this run", pinType, requested)
	if using != "" {
		note += fmt.Sprintf(" - using %q", using)
	}

	o.d.logCard(ctx, "%s", note)
}

// warnOrchestratorPin is the run's once-per-run report for an orchestrator pin
// that does not apply, handed to the orchestrator-model resolvers.
func (o *run) warnOrchestratorPin(ctx context.Context, pinned, using string) {
	o.warnUnresolvablePin(ctx, "orchestrator", pinned, using)
}

// claudeCodePins rewrites the card's model pins to Claude Code ids. A pin that
// passes the Claude Code ID check (an alias, a claude-* id or an
// anthropic/claude-* slug) is replaced by its id, with no membership check; any
// other is cleared with one card note, and the seat falls back as it does
// without a pin.
func (o *run) claudeCodePins(ctx context.Context) {
	for _, p := range []struct {
		field string
		pin   *string
	}{
		{"model_orchestrator", &o.tc.ModelOrchestrator},
		{"model_coder", &o.tc.ModelCoder},
		{"model_reviewer", &o.tc.ModelReviewer},
	} {
		if *p.pin == "" {
			continue
		}

		if id, ok := registry.ClaudeCodeModelID(*p.pin); ok {
			*p.pin = id

			continue
		}

		o.d.logCard(ctx, "%s %q is not a Claude Code model - ignoring the pin", p.field, *p.pin)
		*p.pin = ""
	}
}
