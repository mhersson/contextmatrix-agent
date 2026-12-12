package registry

import (
	"testing"

	"github.com/mhersson/contextmatrix-protocol/selection"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fullSelectionPick sets every field of a shared-selector pick to a distinct
// non-zero value, so a field the conversion drops shows up as a mismatch.
func fullSelectionPick(model string) selection.Pick {
	return selection.Pick{
		ModelSpec:     selection.ModelSpec{Model: model, ContextWindow: 128000},
		Role:          selection.RoleReviewer,
		RequestedTier: selection.TierCritical,
		MetTier:       selection.TierModerate,
		RequestedBar:  0.91,
		Prior:         0.77,
		HasPrior:      true,
		Source:        selection.SourceFavorite,
		Duplicate:     true,
		OK:            true,
		LowestBar:     0.5,
	}
}

func TestPickFromSelectionKeepsEveryField(t *testing.T) {
	// Two complementary bool mixes, so a cross-wired bool fails one of them.
	for _, b := range []struct{ hasPrior, duplicate, ok bool }{
		{true, false, true},
		{false, true, false},
	} {
		in := fullSelectionPick("vendor/model")
		in.HasPrior, in.Duplicate, in.OK = b.hasPrior, b.duplicate, b.ok

		assert.Equal(t, Pick{
			ModelSpec:     ModelSpec{Model: "vendor/model", ContextWindow: 128000},
			Role:          RoleReviewer,
			RequestedTier: TierCritical,
			MetTier:       TierModerate,
			RequestedBar:  0.91,
			Prior:         0.77,
			HasPrior:      b.hasPrior,
			Source:        SourceFavorite,
			Duplicate:     b.duplicate,
			OK:            b.ok,
			LowestBar:     0.5,
		}, pickFromSelection(in))
	}
}

func TestPickFromSelectionMapsEverySource(t *testing.T) {
	tests := []struct {
		in   selection.PickSource
		want PickSource
	}{
		{selection.SourceAuto, SourceAuto},
		{selection.SourceFavorite, SourceFavorite},
		{selection.SourcePinned, SourcePinned},
		{selection.SourceDefault, SourceDefault},
	}

	for _, tt := range tests {
		t.Run(tt.in.String(), func(t *testing.T) {
			got := pickFromSelection(selection.Pick{Source: tt.in}).Source

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.in.String(), got.String(), "the transcript source value is unchanged")
		})
	}
}

func TestSeatsFromSelectionConvertsPicksAndKeepsReports(t *testing.T) {
	report := SelectionReport{
		Rung: TierComplex,
		Bar:  0.8,
		Pool: []selection.PoolEntry{{Model: "a/one", Prior: 0.85, Price: 1e-6, Outcome: selection.PoolSelected}},
	}

	got := seatsFromSelection([]selection.SeatReport{
		{Pick: fullSelectionPick("a/one"), Report: report},
		{Pick: fullSelectionPick("b/two")},
	})

	require.Len(t, got, 2)
	assert.Equal(t, pickFromSelection(fullSelectionPick("a/one")), got[0].Pick)
	assert.Equal(t, report, got[0].Report)
	assert.Equal(t, pickFromSelection(fullSelectionPick("b/two")), got[1].Pick)
	assert.Equal(t, SelectionReport{}, got[1].Report, "a duplicated seat carries no report")

	assert.Nil(t, seatsFromSelection(nil), "no panel stays no panel")
}
