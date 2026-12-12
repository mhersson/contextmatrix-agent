// The bridge to the shared selector: each wrapper forwards to it and converts
// its picks to the agent's at this boundary.

package registry

import "github.com/mhersson/contextmatrix-protocol/selection"

// Has reports whether model is a shipped candidate.
func (r *Registry) Has(id string) bool { return r.sel.Has(id) }

// ContextWindow is the candidate's window, or 0 when absent.
func (r *Registry) ContextWindow(id string) int { return r.sel.ContextWindow(id) }

// BarFor is the bar a request at (role, tier) must clear.
func (r *Registry) BarFor(role Role, tier Tier) float64 { return r.sel.BarFor(role, tier) }

// Vendor is the model's vendor as the diversity preference sees it; "" when
// it does not resolve.
func (r *Registry) Vendor(id string) string { return r.sel.Vendor(id) }

// Reachability reports, per role and tier, how many shipped candidates clear
// the tier's bar.
func (r *Registry) Reachability() []selection.TierReach { return r.sel.Reachability() }

// OrphanFavoriteTiers lists favorite tiers outside the closed tier set.
func (r *Registry) OrphanFavoriteTiers() []Tier { return r.sel.OrphanFavoriteTiers() }

// SelectByComplexity is the tier ladder's pick for in.
func (r *Registry) SelectByComplexity(in SelectInput) Pick {
	return pickFromSelection(r.sel.SelectByComplexity(in))
}

// SelectByComplexityReport is SelectByComplexity with the competing pool.
func (r *Registry) SelectByComplexityReport(in SelectInput) (Pick, SelectionReport) {
	p, rep := r.sel.SelectByComplexityReport(in)

	return pickFromSelection(p), rep
}

// SelectReviewPanelReport returns n review seats, nil when n <= 0 or nothing
// is selectable for the role.
func (r *Registry) SelectReviewPanelReport(in SelectInput, n int) []SeatReport {
	return seatsFromSelection(r.sel.SelectReviewPanelReport(in, n))
}

// SelectDiscussionPanelReport returns n mob discussion seats, nil when n <= 0
// or nothing is selectable for the role.
func (r *Registry) SelectDiscussionPanelReport(in SelectInput, n int) []SeatReport {
	return seatsFromSelection(r.sel.SelectDiscussionPanelReport(in, n))
}

func pickFromSelection(p selection.Pick) Pick {
	return Pick{
		ModelSpec:     ModelSpec{Model: p.Model, ContextWindow: p.ContextWindow},
		Role:          p.Role,
		RequestedTier: p.RequestedTier,
		MetTier:       p.MetTier,
		RequestedBar:  p.RequestedBar,
		Prior:         p.Prior,
		HasPrior:      p.HasPrior,
		Source:        sourceFromSelection(p.Source),
		Duplicate:     p.Duplicate,
		OK:            p.OK,
		LowestBar:     p.LowestBar,
	}
}

func sourceFromSelection(s selection.PickSource) PickSource {
	switch s {
	case selection.SourceFavorite:
		return SourceFavorite
	case selection.SourcePinned:
		return SourcePinned
	case selection.SourceDefault:
		return SourceDefault
	default:
		return SourceAuto
	}
}

func seatsFromSelection(seats []selection.SeatReport) []SeatReport {
	if seats == nil {
		return nil
	}

	out := make([]SeatReport, 0, len(seats))
	for _, s := range seats {
		out = append(out, SeatReport{Pick: pickFromSelection(s.Pick), Report: s.Report})
	}

	return out
}
