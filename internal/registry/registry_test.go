package registry

import (
	"testing"

	"github.com/mhersson/contextmatrix-harness/llm"
	protocol "github.com/mhersson/contextmatrix-protocol"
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

func TestNewRegistryFromPartsDropsEntriesWithoutToolSupport(t *testing.T) {
	// CM ships only tool-capable models. A harness catalog can still describe a
	// model without tool support, and such a model must stay out of the model
	// list: not listed, never walked to, and not resolvable as a pin.
	cat := llm.Catalog{
		entry("tools/yes", 1, 1, 200000),
		{ID: "tools/no", ContextLength: 200000, SupportedParameters: []string{}},
	}
	r := NewRegistryFromParts(cat, nil, "capable/default").
		WithRow(RoleCoder, protocol.ModelRow{Models: []string{"tools/no", "tools/yes"}})

	assert.True(t, r.Has("tools/yes"))
	assert.Equal(t, 200000, r.ContextWindow("tools/yes"))
	assert.False(t, r.Has("tools/no"))
	assert.Zero(t, r.ContextWindow("tools/no"))

	model, idx, ok := r.Walk(RoleCoder, 0, nil, 0)
	require.True(t, ok)
	assert.Equal(t, "tools/yes", model)
	assert.Equal(t, 1, idx)

	assert.False(t, r.PinApplies("tools/no"))
}

func TestNewRegistryFromPartsBlacklistsOnlyTrueEntries(t *testing.T) {
	cat := llm.Catalog{
		entry("barred/model", 1, 1, 200000),
		entry("cleared/model", 1, 1, 200000),
	}
	blacklist := map[string]bool{"barred/model": true, "cleared/model": false, "capable/default": true}
	r := NewRegistryFromParts(cat, blacklist, "capable/default")

	assert.False(t, r.Usable("barred/model", nil, 0))
	assert.True(t, r.Usable("cleared/model", nil, 0))
	assert.False(t, r.DefaultUsable(nil))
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

func TestDistinctModels(t *testing.T) {
	picks := []Pick{
		{ModelSpec: ModelSpec{Model: "a/one"}},
		{ModelSpec: ModelSpec{Model: "b/two"}},
		{ModelSpec: ModelSpec{Model: "a/one"}, Duplicate: true},
	}

	assert.Equal(t, 2, DistinctModels(picks))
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
			r := rowsRegistry(tt.claudeCode, nil, tt.models, tt.blacklist...)

			assert.Equal(t, tt.want, r.PinApplies(tt.pin))
		})
	}

	var nilReg *Registry
	assert.False(t, nilReg.PinApplies("deepseek/x"), "a nil registry applies no pin")
}
