package orchestrator

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
)

// noteShortfall records one selection: the model_selected event and the
// `selector: pick` line unconditionally, then - below the bar it asked for - a
// warning, a state change and one card line, deduped per (phase, role,
// requested -> met). Takes shortfallMu, never selMu.
func (o *run) noteShortfall(ctx context.Context, phase, subtaskID string, p registry.Pick) {
	// Unconditional, and above every gate below: the transcript records what
	// ran, not only what fell short, and the shortfall dedupe must never
	// swallow a selection.
	emitModelSelection(o.d.Emit, phase, subtaskID, p)

	slog.Info("selector: pick",
		"card_id", o.d.Cfg.CardID, "phase", phase, "model", p.Model,
		"requested_tier", string(p.RequestedTier), "met_tier", string(p.MetTier),
		"bar", p.RequestedBar, "prior", p.Prior, "has_prior", p.HasPrior,
		"source", p.Source.String())

	if p.AtBar() {
		return
	}

	// An operator pin is a choice, not a shortfall of the search: the selector
	// never looked, and a pin carries no measured prior, so there is nothing to
	// say beyond the trace above. Whether a pin resolves is a separate advisory.
	if p.Source == registry.SourcePinned {
		return
	}

	if !o.firstNote(fmt.Sprintf("%s/%s/%s->%s", phase, p.Role, p.RequestedTier, p.MetTier)) {
		return
	}

	met := metTierLabel(p)

	warning := "no model clears the requested tier bar"

	line := fmt.Sprintf("%s: no model clears the %s bar (%.2f) for role %s - selected %s at %s (%s)",
		phase, p.RequestedTier, p.RequestedBar, p.Role, p.Model, met, priorClause(p))

	slog.Warn("tier bar unreachable; selection fell short",
		"card_id", o.d.Cfg.CardID, "phase", phase, "role", string(p.Role),
		"requested", string(p.RequestedTier), "met", met, "model", p.Model,
		"prior", p.Prior, "has_prior", p.HasPrior, "source", p.Source.String())

	if o.d.Emit != nil {
		o.d.Emit.Emit(events.StateChange, map[string]any{
			"warning":   warning,
			"phase":     phase,
			"role":      string(p.Role),
			"requested": string(p.RequestedTier),
			"met":       met,
			"model":     p.Model,
		})
	}

	o.d.logCard(ctx, "%s", line)
}

// priorClause renders a pick's prior, or says there is none. HasPrior exists
// to separate a measured zero from no measurement at all, and this is where
// that distinction reaches a human. The capable default routinely has no
// prior - it is typically an operator-configured slug the live catalog does
// not carry, so the priors built from that catalog cannot score it - and
// printing 0.00 there would tell an operator their own chosen fallback rated
// worst possible.
func priorClause(p registry.Pick) string {
	if !p.HasPrior {
		return "no measured prior"
	}

	return fmt.Sprintf("prior %.2f", p.Prior)
}

// metTierLabel names the strictest bar a pick actually cleared. A pick with no
// prior for the role clears nothing, and saying so is more useful than an
// empty field.
func metTierLabel(p registry.Pick) string {
	if p.MetTier == "" {
		return "no configured bar"
	}

	return string(p.MetTier)
}

// firstNote reports whether key has not been noted yet on this run, marking it
// noted. Safe from concurrent goroutines.
func (o *run) firstNote(key string) bool {
	o.shortfallMu.Lock()
	defer o.shortfallMu.Unlock()

	if o.shortfallWarned == nil {
		o.shortfallWarned = map[string]bool{}
	}

	if o.shortfallWarned[key] {
		return false
	}

	o.shortfallWarned[key] = true

	return true
}
