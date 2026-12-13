package orchestrator

import (
	"fmt"

	"github.com/mhersson/contextmatrix-agent/internal/registry"
)

// NoModelError marks the model-selection park: no entry of the role's row is
// usable from the position the seat walks from, AND the channel default is
// itself barred this run, so there is no model to do the work with. The worker
// maps it like the toolchain park - push WIP, transition the card to blocked,
// release, fail - so a human sees an environmental park rather than a run that
// silently coded on a model nobody chose.
type NoModelError struct {
	Role          registry.Role
	Excluded      int
	WindowLimited bool // the row emptied on window fit, not on exclusions or the blacklist
}

func (e *NoModelError) Error() string {
	if e.WindowLimited {
		return fmt.Sprintf("no model with a large enough context window is available for role %s (%d excluded this run)",
			e.Role, e.Excluded)
	}

	return fmt.Sprintf("no usable model in the %s row and the channel default is barred (%d excluded this run)",
		e.Role, e.Excluded)
}

// noModelError classifies a refusal of the coder's walk from pos. Re-walking
// without the window estimate separates "nothing in the row may run" from
// "nothing in the row is big enough": a card log naming exclusions when the
// cause is an oversized prompt sends the operator the wrong way. The channel
// default is never barred for its window, so it plays no part here.
func (o *run) noModelError(pos int, skip map[string]bool, estTokens int) *NoModelError {
	_, _, wide := o.d.Registry.Walk(registry.RoleCoder, pos, skip, 0)

	return &NoModelError{
		Role:          registry.RoleCoder,
		Excluded:      len(skip),
		WindowLimited: estTokens > 0 && wide,
	}
}

// noModelLogMessage is the canonical card-log line for a model-selection park.
// The window-limited wording names a different remedy because no position in
// the row reaches a bigger context window.
func noModelLogMessage(nme *NoModelError) string {
	if nme.WindowLimited {
		return fmt.Sprintf("no model has a context window large enough for the %s work (%d model(s) excluded this run); parking card - narrow the card or add a larger-window model to the %s row",
			nme.Role, nme.Excluded, nme.Role)
	}

	return fmt.Sprintf("no model in the %s row is usable and the channel default is barred (%d model(s) excluded this run); parking card - add a usable model to the %s row",
		nme.Role, nme.Excluded, nme.Role)
}
