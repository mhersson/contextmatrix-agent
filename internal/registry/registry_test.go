package registry

import (
	"testing"

	"github.com/mhersson/contextmatrix-harness/llm"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/mhersson/contextmatrix-protocol/selection"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// entry builds a tool-capable CatalogEntry from prices given in dollars per
// million tokens, converting to the per-token units the catalog stores.
func entry(id string, promptPerM, completionPerM float64, window int) llm.CatalogEntry {
	return llm.CatalogEntry{
		ID:                    id,
		PromptPricePerTok:     promptPerM / 1e6,
		CompletionPricePerTok: completionPerM / 1e6,
		ContextLength:         window,
		SupportedParameters:   []string{"tools"},
	}
}

// filteredByReason indexes a report's filtered-out entries by reason.
func filteredByReason(rep SelectionReport) map[selection.FilterReason][]string {
	out := make(map[selection.FilterReason][]string, len(rep.FilteredOut))
	for _, e := range rep.FilteredOut {
		out[e.Reason] = e.Models
	}

	return out
}

func TestNewRegistryFromPartsDropsEntriesWithoutToolSupport(t *testing.T) {
	// The shared selector has no tools gate because CM ships only
	// tool-capable candidates. A harness catalog can still describe a model
	// without tool support, and such a model must stay out of the selector
	// entirely: never picked, and not resolvable as a pin.
	cat := llm.Catalog{
		entry("tools/yes", 1, 1, 200000),
		{ID: "tools/no", ContextLength: 200000, SupportedParameters: []string{}},
	}
	pr := Priors{Models: map[string]PriorEntry{
		"tools/yes": {Coder: new(0.9), Reviewer: new(0.9)},
		"tools/no":  {Coder: new(0.9), Reviewer: new(0.9)},
	}}
	r := NewRegistryFromParts(cat, pr, nil, nil, "capable/default")

	assert.True(t, r.Has("tools/yes"))
	assert.Equal(t, 200000, r.ContextWindow("tools/yes"))
	assert.False(t, r.Has("tools/no"), "a tools-less entry is not a candidate")
	assert.Equal(t, 0, r.ContextWindow("tools/no"))

	got := r.SelectByComplexity(SelectInput{Role: RoleCoder, Tier: TierSimple})
	assert.Equal(t, "tools/yes", got.Model)

	got = r.SelectByComplexity(SelectInput{Role: RoleCoder, Tier: TierSimple, Exclude: map[string]bool{"tools/yes": true}})
	assert.Equal(t, "capable/default", got.Model, "tools/no is free but must never be selected")
	assert.Equal(t, SourceDefault, got.Source)
}

func TestNewRegistryFromPartsNilRolePriorIsUnmeasured(t *testing.T) {
	// The wire shape has a float per role and reads 0 as "no measured prior",
	// so the adapter writes a nil PriorEntry role as 0 and nothing more. The
	// model is never selected for that role, is bucketed no-prior-for-role,
	// and a pick of it reports HasPrior false - the shortfall advisory prints
	// "no measured prior" on the strength of that flag.
	cat := llm.Catalog{
		entry("only/coder", 1, 1, 200000),
		entry("both/roles", 2, 2, 200000),
	}
	pr := Priors{Models: map[string]PriorEntry{
		"only/coder": {Coder: new(0.9)},
		"both/roles": {Coder: new(0.9), Reviewer: new(0.9)},
	}}
	r := NewRegistryFromParts(cat, pr, nil, nil, "capable/default")

	in := SelectInput{Role: RoleReviewer, Tier: TierSimple}

	got, rep := r.SelectByComplexityReport(in)
	assert.Equal(t, "both/roles", got.Model, "only/coder is cheaper but carries no reviewer prior")
	assert.True(t, got.HasPrior)
	assert.InDelta(t, 0.9, got.Prior, 1e-9)
	assert.Equal(t, []string{"only/coder"}, filteredByReason(rep)[selection.FilterNoPrior])

	in.Exclude = map[string]bool{"both/roles": true}
	got = r.SelectByComplexity(in)
	assert.Equal(t, "capable/default", got.Model, "with the only scored reviewer excluded the walk falls to the default")
	assert.False(t, got.HasPrior)

	// The coder reading of the same model is untouched.
	got = r.SelectByComplexity(SelectInput{Role: RoleCoder, Tier: TierSimple})
	assert.Equal(t, "only/coder", got.Model)
	assert.True(t, got.HasPrior)
	assert.InDelta(t, 0.9, got.Prior, 1e-9)
}

func TestNewRegistryFromPartsThreadsBlacklistFavoritesAndExclusions(t *testing.T) {
	// The three inputs the orchestrator relies on all reach the shared
	// selector through the conversion: a true blacklist entry is applied and
	// a false one is not, a favorite wins at its own tier, and the per-call
	// Exclude set is honoured and reported.
	cat := llm.Catalog{
		entry("cheap/blacklisted", 1, 1, 200000),
		entry("fav/model", 3, 3, 200000),
		entry("value/model", 2, 2, 200000),
	}
	pr := Priors{Models: map[string]PriorEntry{
		"cheap/blacklisted": {Coder: new(0.95)},
		"fav/model":         {Coder: new(0.80)},
		"value/model":       {Coder: new(0.90)},
	}}
	blacklist := map[string]bool{"cheap/blacklisted": true, "value/model": false}
	favorites := map[favKey][]string{{Tier: TierModerate, Role: RoleCoder}: {"fav/model"}}
	r := NewRegistryFromParts(cat, pr, blacklist, favorites, "capable/default")

	pick, rep := r.SelectByComplexityReport(SelectInput{Role: RoleCoder, Tier: TierModerate})
	assert.Equal(t, "fav/model", pick.Model, "the favorite wins at its tier")
	assert.Equal(t, SourceFavorite, pick.Source)
	assert.Equal(t, []string{"cheap/blacklisted"}, filteredByReason(rep)[selection.FilterBlacklisted])

	// At complex the favorite is below the bar and value/model is excluded,
	// so the walk lands on moderate, where the favorite applies again.
	pick, rep = r.SelectByComplexityReport(SelectInput{Role: RoleCoder, Tier: TierComplex, Exclude: map[string]bool{"value/model": true}})
	assert.Equal(t, "fav/model", pick.Model)
	assert.Equal(t, TierModerate, pick.MetTier)
	assert.Equal(t, TierModerate, rep.Rung)
	assert.Equal(t, []string{"value/model"}, filteredByReason(rep)[selection.FilterExcluded], "the per-call exclude set reaches the shared selector")
}

func TestNewRegistryFromPartsVendorFallsBackToTheSlugPrefix(t *testing.T) {
	// The test constructor carries no creators (only the payload does), so
	// the vendor-diversity preference reads the namespace prefix.
	r := NewRegistryFromParts(llm.Catalog{entry("z-ai/glm", 1, 1, 200000), entry("bare-slug", 1, 1, 200000)}, Priors{}, nil, nil, "x")

	assert.Equal(t, "z-ai", r.Vendor("z-ai/glm"))
	assert.Empty(t, r.Vendor("bare-slug"))
}

func TestClaudeCodeModelID(t *testing.T) {
	id, ok := ClaudeCodeModelID("anthropic/claude-opus-5.5")
	assert.True(t, ok)
	assert.Equal(t, "claude-opus-5-5", id)

	id, ok = ClaudeCodeModelID("openai/gpt-6")
	assert.False(t, ok)
	assert.Empty(t, id)
}

func TestPickSourceString(t *testing.T) {
	tests := []struct {
		src  PickSource
		want string
	}{
		{SourceAuto, "auto"},
		{SourceFavorite, "favorite"},
		{SourcePinned, "pinned"},
		{SourceDefault, "capable-default"},
		{SourceRow, "row"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.src.String())
		})
	}
}

func TestPickAtBarAndBelowBar(t *testing.T) {
	tests := []struct {
		name     string
		pick     Pick
		atBar    bool
		belowBar bool
	}{
		{"met the requested tier", Pick{RequestedTier: TierComplex, MetTier: TierComplex, OK: true}, true, false},
		{"met a lower tier", Pick{RequestedTier: TierComplex, MetTier: TierModerate, OK: true}, false, true},
		{"no prior", Pick{RequestedTier: TierComplex, OK: true}, false, true},
		{"no selection", Pick{RequestedTier: TierComplex, MetTier: TierComplex}, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.atBar, tt.pick.AtBar())
			assert.Equal(t, tt.belowBar, tt.pick.BelowBar())
		})
	}
}

func TestSeatPicksAndDistinctModels(t *testing.T) {
	seats := []SeatReport{
		{Pick: Pick{ModelSpec: ModelSpec{Model: "a/one"}}},
		{Pick: Pick{ModelSpec: ModelSpec{Model: "b/two"}}},
		{Pick: Pick{ModelSpec: ModelSpec{Model: "a/one"}, Duplicate: true}},
	}

	picks := SeatPicks(seats)

	require.Len(t, picks, len(seats))

	for i, s := range seats {
		assert.Equal(t, s.Pick, picks[i])
	}

	assert.Equal(t, 2, DistinctModels(picks))
	assert.Nil(t, SeatPicks(nil))
	assert.Zero(t, DistinctModels(nil))
}

func TestPinApplies(t *testing.T) {
	tests := []struct {
		name       string
		claudeCode bool
		models     []protocol.ModelInfo
		blacklist  []string
		pin        string
		want       bool
	}{
		{name: "endpoint: a listed pin applies", models: listed("deepseek/x"), pin: "deepseek/x", want: true},
		{name: "endpoint: a pin absent from a non-empty list does not", models: listed("deepseek/x"), pin: "z-ai/glm-5"},
		{name: "endpoint: a listed alias applies", models: listed("opus"), pin: "opus", want: true},
		{name: "endpoint: the blacklist never bars a pin", models: listed("deepseek/x"), blacklist: []string{"deepseek/x"}, pin: "deepseek/x", want: true},
		{name: "endpoint, empty list: a gateway slug applies", pin: "deepseek/x", want: true},
		{name: "endpoint, empty list: an anthropic slug applies", pin: "anthropic/claude-opus-5.5", want: true},
		{name: "endpoint, empty list: a bare alias does not", pin: "opus"},
		{name: "endpoint, empty list: a bare Claude Code id does not", pin: "claude-opus-5-5"},
		{name: "endpoint, empty list: a bare non-Claude name applies", pin: "gpt-6", want: true},
		{name: "Claude Code: an alias applies unlisted", claudeCode: true, pin: "fable", want: true},
		{name: "Claude Code: a typed id applies unlisted", claudeCode: true, models: listed("opus"), pin: "claude-haiku-5-5", want: true},
		{name: "Claude Code: an anthropic slug applies", claudeCode: true, pin: "anthropic/claude-opus-5.5", want: true},
		{name: "Claude Code: a foreign model does not", claudeCode: true, pin: "openai/gpt-6"},
		{name: "Claude Code: an invalid form does not", claudeCode: true, pin: "claude-Opus-5"},
		{name: "an empty pin never applies", models: listed(""), pin: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := rowsRegistry(t, tt.claudeCode, nil, tt.models, tt.blacklist...)

			assert.Equal(t, tt.want, r.PinApplies(tt.pin))
		})
	}

	var nilReg *Registry
	assert.False(t, nilReg.PinApplies("deepseek/x"), "a nil registry applies no pin")
}
