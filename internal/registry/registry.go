// Package registry is the agent's model-selection seam. It owns the pick
// vocabulary the orchestrator and worker use (Pick, PickSource, SeatReport)
// and holds the shared selector from contextmatrix-protocol/selection, built
// from CM's SelectionContext (FromSelection) or from harness catalog parts in
// tests (NewRegistryFromParts). The tier rule itself - tier ladders per role,
// descent, price band, favorites, panel seats, reachability - lives in the
// shared package so CM's admin preview and the agent's real pick are one
// implementation; legacy.go converts its picks to the agent's. What stays here
// is agent policy on top of it: the per-role ladder fallback.
package registry

import (
	"github.com/mhersson/contextmatrix-harness/llm"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/mhersson/contextmatrix-protocol/selection"
)

// The selector's request vocabulary, aliased so every call site keeps its name.
type (
	Role            = selection.Role
	Tier            = selection.Tier
	SelectInput     = selection.SelectInput
	SelectionReport = selection.SelectionReport
)

const (
	RoleCoder    = selection.RoleCoder
	RoleReviewer = selection.RoleReviewer

	TierSimple   = selection.TierSimple
	TierModerate = selection.TierModerate
	TierComplex  = selection.TierComplex
	TierCritical = selection.TierCritical
)

// PickSource says how a pick was reached. It is orthogonal to AtBar, which
// says what the pick is worth: a SourceDefault pick may clear the requested
// bar and a SourceAuto pick may not.
type PickSource uint8

const (
	SourceAuto     PickSource = iota // best-value pick from a rung's pool
	SourceFavorite                   // an eligible operator favorite at the rung
	SourcePinned                     // an operator pin
	SourceDefault                    // the operator's capable default; off the ladder
	SourceRow                        // an entry of the role's model row
)

// String is the transcript's source value, which transcript consumers parse.
func (s PickSource) String() string {
	switch s {
	case SourceFavorite:
		return "favorite"
	case SourcePinned:
		return "pinned"
	case SourceDefault:
		return "capable-default"
	case SourceRow:
		return "row"
	default:
		return "auto"
	}
}

// ModelSpec is the model a role runs on, with its context window when known.
type ModelSpec struct {
	Model         string
	ContextWindow int // 0 if unknown
}

// Pick is one selection outcome. The chosen model alone cannot tell an at-bar
// pick from a degraded fallback, so Pick carries that provenance explicitly.
type Pick struct {
	ModelSpec

	Role          Role
	RequestedTier Tier
	// MetTier is the strictest configured tier at or below RequestedTier
	// whose bar this model's prior clears; "" when it has no prior or clears
	// no configured bar.
	MetTier      Tier
	RequestedBar float64
	Prior        float64
	HasPrior     bool // separates "prior is 0" from "no prior"
	Source       PickSource
	Duplicate    bool    // panel seat repeating an earlier seat's model
	OK           bool    // false only when even the capable default is barred
	LowestBar    float64 // the bottom of the configured ladder that was walked
}

// AtBar reports that the pick clears the bar that was asked for; callers
// using a tier as a gate rather than a preference branch on it.
func (p Pick) AtBar() bool { return p.OK && p.MetTier == p.RequestedTier }

// BelowBar is the reportable shortfall: a real selection that did not meet
// the requested bar.
func (p Pick) BelowBar() bool { return p.OK && p.MetTier != p.RequestedTier }

// SeatReport pairs one panel seat with the SelectionReport of the selection
// that chose it. A seat filled by duplication carries no report: the seat it
// repeats already logged that pool.
type SeatReport struct {
	Pick   Pick
	Report SelectionReport
}

// DistinctModels counts the distinct models across picks; a panel whose
// seats collapse onto one model is not a panel.
func DistinctModels(picks []Pick) int {
	seen := make(map[string]bool, len(picks))
	for _, p := range picks {
		seen[p.Model] = true
	}

	return len(seen)
}

// ClaudeCodeModelID maps a catalog slug to its Claude Code model id; ok is
// false for a slug that is not a Claude model.
func ClaudeCodeModelID(slug string) (id string, ok bool) { return selection.ClaudeCodeModelID(slug) }

// SeatPicks strips a seat list to its picks, for callers that consume a
// panel positionally.
func SeatPicks(seats []SeatReport) []Pick {
	if seats == nil {
		return nil
	}

	picks := make([]Pick, 0, len(seats))
	for _, s := range seats {
		picks = append(picks, s.Pick)
	}

	return picks
}

// favKey indexes favorites by complexity tier and optional role, the shape
// NewRegistryFromParts takes. A zero Role applies the favorite
// list to every role at that tier. FromSelection never builds one: the wire
// FavoriteRule goes straight to the shared selector.
type favKey struct {
	Tier Tier
	Role Role // "" = applies to all roles
}

// Registry is the agent's handle on model selection. The shared selector it
// holds is reached only through the wrappers in legacy.go.
type Registry struct {
	sel *selection.Selector
}

// NewRegistryFromParts builds a registry from harness catalog parts. It is
// the test-facing constructor; production goes through FromSelection. The
// conversion to the wire shape drops entries without tool support (the
// shared selector has no tools gate because CM ships only tool-capable
// candidates) and writes a nil role prior as 0, which the shared selector
// reads as "no measured prior" - the same convention CM uses on the wire.
func NewRegistryFromParts(cat llm.Catalog, pr Priors, blacklist map[string]bool, favorites map[favKey][]string, capable string) *Registry {
	in := selection.Input{Capable: capable}

	for _, e := range cat {
		if !e.SupportsTools() {
			continue
		}

		p := pr.Models[e.ID]

		in.Candidates = append(in.Candidates, protocol.CandidateModel{
			Slug:                  e.ID,
			PromptPricePerTok:     e.PromptPricePerTok,
			CompletionPricePerTok: e.CompletionPricePerTok,
			ContextWindow:         e.ContextLength,
			CoderPrior:            priorOrZero(p.Coder),
			ReviewerPrior:         priorOrZero(p.Reviewer),
		})
	}

	for slug, on := range blacklist {
		if on {
			in.Blacklist = append(in.Blacklist, slug)
		}
	}

	for key, models := range favorites {
		in.Favorites = append(in.Favorites, protocol.FavoriteRule{
			Tier: string(key.Tier), Role: string(key.Role), Models: models,
		})
	}

	return &Registry{sel: selection.New(in)}
}

// priorOrZero reads one role's pointer prior as the wire float: nil and 0
// both mean unmeasured to the shared selector.
func priorOrZero(p *float64) float64 {
	if p == nil {
		return 0
	}

	return *p
}
