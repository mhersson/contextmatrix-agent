package registry

import (
	"slices"
	"testing"

	"github.com/mhersson/contextmatrix-harness/llm"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rowsRegistry builds a registry from a payload carrying only the row model.
func rowsRegistry(t *testing.T, claudeCode bool, rows *protocol.ModelRows, models []protocol.ModelInfo, blacklist ...string) *Registry {
	t.Helper()

	r, faults := FromSelection(&protocol.SelectionContext{Rows: rows, Models: models, Blacklist: blacklist}, "channel/default", false, claudeCode)
	require.Empty(t, faults)

	return r
}

func listed(slugs ...string) []protocol.ModelInfo {
	out := make([]protocol.ModelInfo, 0, len(slugs))
	for _, s := range slugs {
		out = append(out, protocol.ModelInfo{Slug: s, ContextWindow: 200000})
	}

	return out
}

func coderRow(models ...string) *protocol.ModelRows {
	return &protocol.ModelRows{Coder: protocol.ModelRow{Models: models}}
}

func set(keys ...string) map[string]bool {
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		out[k] = true
	}

	return out
}

func TestWalk(t *testing.T) {
	tests := []struct {
		name       string
		claudeCode bool
		rows       *protocol.ModelRows
		models     []protocol.ModelInfo
		blacklist  []string
		skip       map[string]bool
		from       int
		estTokens  int
		wantModel  string
		wantIdx    int
		wantOK     bool
	}{
		{
			name: "takes the first usable entry", rows: coderRow("a/one", "b/two"), models: listed("a/one", "b/two"),
			wantModel: "a/one", wantIdx: 0, wantOK: true,
		},
		{
			name: "skips an entry excluded in this run", rows: coderRow("a/one", "b/two"), models: listed("a/one", "b/two"),
			skip: set("a/one"), wantModel: "b/two", wantIdx: 1, wantOK: true,
		},
		{
			name: "skips a blacklisted entry on the endpoint", rows: coderRow("a/one", "b/two"), models: listed("a/one", "b/two"),
			blacklist: []string{"a/one"}, wantModel: "b/two", wantIdx: 1, wantOK: true,
		},
		{
			name: "ignores the blacklist on Claude Code", claudeCode: true, rows: coderRow("opus", "sonnet"), models: listed("opus", "sonnet"),
			blacklist: []string{"opus"}, wantModel: "opus", wantIdx: 0, wantOK: true,
		},
		{
			name: "skips an entry the endpoint does not serve", rows: coderRow("a/one", "b/two"), models: listed("b/two"),
			wantModel: "b/two", wantIdx: 1, wantOK: true,
		},
		{
			name: "ignores not-served on Claude Code", claudeCode: true, rows: coderRow("opus", "sonnet"), models: listed("sonnet"),
			wantModel: "opus", wantIdx: 0, wantOK: true,
		},
		{
			name: "an empty model list skips nothing as not served", rows: coderRow("a/one", "b/two"),
			wantModel: "a/one", wantIdx: 0, wantOK: true,
		},
		{
			name: "skips an entry whose window is too small", rows: coderRow("a/one", "b/two"),
			models:    []protocol.ModelInfo{{Slug: "a/one", ContextWindow: 1000}, {Slug: "b/two", ContextWindow: 200000}},
			estTokens: 50000, wantModel: "b/two", wantIdx: 1, wantOK: true,
		},
		{
			name: "a window of 0 fits", rows: coderRow("a/one", "b/two"),
			models:    []protocol.ModelInfo{{Slug: "a/one"}, {Slug: "b/two", ContextWindow: 200000}},
			estTokens: 50000, wantModel: "a/one", wantIdx: 0, wantOK: true,
		},
		{
			name: "no estimate skips the window check", rows: coderRow("a/one", "b/two"),
			models:    []protocol.ModelInfo{{Slug: "a/one", ContextWindow: 1000}, {Slug: "b/two", ContextWindow: 200000}},
			wantModel: "a/one", wantIdx: 0, wantOK: true,
		},
		{
			name: "reads the window by the Claude Code ID", claudeCode: true, rows: coderRow("anthropic/claude-opus-5.5", "sonnet"),
			models:    []protocol.ModelInfo{{Slug: "claude-opus-5-5", ContextWindow: 1000}, {Slug: "sonnet", ContextWindow: 1000000}},
			estTokens: 50000, wantModel: "sonnet", wantIdx: 1, wantOK: true,
		},
		{
			name: "starts at from", rows: coderRow("a/one", "b/two", "c/three"), models: listed("a/one", "b/two", "c/three"),
			from: 1, wantModel: "b/two", wantIdx: 1, wantOK: true,
		},
		{
			name: "never walks back before from", rows: coderRow("a/one", "b/two"), models: listed("a/one", "b/two"),
			from: 1, skip: set("b/two"),
		},
		{
			name: "from past the end clamps to the last entry", rows: coderRow("a/one", "b/two"), models: listed("a/one", "b/two"),
			from: 9, wantModel: "b/two", wantIdx: 1, wantOK: true,
		},
		{
			name: "a negative from starts at 0", rows: coderRow("a/one", "b/two"), models: listed("a/one", "b/two"),
			from: -3, wantModel: "a/one", wantIdx: 0, wantOK: true,
		},
		{
			name: "no usable entry", rows: coderRow("a/one", "b/two"), models: listed("a/one", "b/two"),
			skip: set("a/one", "b/two"),
		},
		{
			name: "an empty row is no row", rows: coderRow(), models: listed("a/one"),
		},
		{
			name: "a null row is no row", rows: &protocol.ModelRows{Coder: protocol.ModelRow{Models: nil, Effort: "high"}}, models: listed("a/one"),
		},
		{
			name: "nil rows is no row", models: listed("a/one"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := rowsRegistry(t, tt.claudeCode, tt.rows, tt.models, tt.blacklist...)

			model, idx, ok := r.Walk(RoleCoder, tt.from, tt.skip, tt.estTokens)

			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantModel, model)
			assert.Equal(t, tt.wantIdx, idx)
		})
	}
}

func TestNoRowsGivesNoRowForEveryRole(t *testing.T) {
	for _, rows := range []*protocol.ModelRows{nil, {}} {
		r := rowsRegistry(t, true, rows, listed("opus"))

		for _, role := range []Role{RoleOrchestrator, RoleCoder, RoleReviewer} {
			assert.Nil(t, r.Row(role), role)
			assert.Empty(t, r.RowEffort(role), role)

			_, _, ok := r.Walk(role, 0, nil, 0)
			assert.False(t, ok, role)

			seats, broke := r.Seats(role, 3, nil, nil, 0)
			assert.Empty(t, seats, role)
			assert.False(t, broke, role)
		}
	}
}

func TestRowReadsEachRole(t *testing.T) {
	r := rowsRegistry(t, false, &protocol.ModelRows{
		Orchestrator: protocol.ModelRow{Models: []string{"o/one"}},
		Coder:        protocol.ModelRow{Models: []string{"c/one", "c/two"}},
		Reviewer:     protocol.ModelRow{Models: []string{"r/one"}},
	}, nil)

	assert.Equal(t, []string{"o/one"}, r.Row(RoleOrchestrator))
	assert.Equal(t, []string{"c/one", "c/two"}, r.Row(RoleCoder))
	assert.Equal(t, []string{"r/one"}, r.Row(RoleReviewer))
	assert.Nil(t, r.Row(Role("unknown")))
}

func TestSeats(t *testing.T) {
	tests := []struct {
		name      string
		row       []string
		avoid     map[string]bool
		skip      map[string]bool
		n         int
		want      []string
		wantDup   []bool
		wantBroke bool
	}{
		{
			name: "fills from the entries that did not write the code", row: []string{"a/one", "b/two", "c/three"},
			avoid: set("a/one"), n: 3, want: []string{"b/two", "c/three", "b/two"}, wantDup: []bool{false, false, true},
		},
		{
			name: "seats an avoided entry only when nothing else is usable", row: []string{"a/one"},
			avoid: set("a/one"), n: 3, want: []string{"a/one", "a/one", "a/one"}, wantDup: []bool{false, true, true}, wantBroke: true,
		},
		{
			name: "breaks the preference when the others are excluded", row: []string{"a/one", "b/two"},
			avoid: set("a/one"), skip: set("b/two"), n: 2, want: []string{"a/one", "a/one"}, wantDup: []bool{false, true}, wantBroke: true,
		},
		{
			name: "a one-entry row repeats", row: []string{"a/one"},
			n: 3, want: []string{"a/one", "a/one", "a/one"}, wantDup: []bool{false, true, true},
		},
		{
			name: "never seats an excluded entry", row: []string{"a/one", "b/two", "c/three"},
			skip: set("b/two"), n: 3, want: []string{"a/one", "c/three", "a/one"}, wantDup: []bool{false, false, true},
		},
		{
			name: "fewer seats than entries take the first", row: []string{"a/one", "b/two", "c/three"},
			n: 2, want: []string{"a/one", "b/two"}, wantDup: []bool{false, false},
		},
		{
			name: "no usable entry gives no seats", row: []string{"a/one", "b/two"},
			avoid: set("a/one"), skip: set("a/one", "b/two"), n: 3,
		},
		{
			name: "no seats asked gives no seats", row: []string{"a/one"}, n: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := rowsRegistry(t, false, &protocol.ModelRows{Reviewer: protocol.ModelRow{Models: tt.row}}, listed(tt.row...))

			seats, broke := r.Seats(RoleReviewer, tt.n, tt.avoid, tt.skip, 0)

			assert.Equal(t, tt.wantBroke, broke)
			require.Len(t, seats, len(tt.want))

			for i, s := range seats {
				assert.Equal(t, tt.want[i], s.Model, "seat %d", i)
				assert.Equal(t, tt.wantDup[i], s.Duplicate, "seat %d", i)
			}
		})
	}
}

func TestSeatsCarryTheRowPick(t *testing.T) {
	r := rowsRegistry(t, false, &protocol.ModelRows{Reviewer: protocol.ModelRow{Models: []string{"a/one"}}},
		[]protocol.ModelInfo{{Slug: "a/one", ContextWindow: 131072}})

	seats, _ := r.Seats(RoleReviewer, 1, nil, nil, 0)

	require.Len(t, seats, 1)
	assert.Equal(t, Pick{
		ModelSpec: ModelSpec{Model: "a/one", ContextWindow: 131072},
		Role:      RoleReviewer,
		Source:    SourceRow,
		OK:        true,
	}, seats[0])
}

func TestDefaultUsable(t *testing.T) {
	tests := []struct {
		name       string
		claudeCode bool
		models     []protocol.ModelInfo
		blacklist  []string
		skip       map[string]bool
		want       bool
	}{
		{name: "usable", models: listed("channel/default"), want: true},
		{name: "never skipped as not served", models: listed("other/model"), want: true},
		{name: "skipped when excluded in this run", skip: set("channel/default")},
		{name: "skipped when blacklisted on the endpoint", blacklist: []string{"channel/default"}},
		{name: "the blacklist is ignored on Claude Code", claudeCode: true, blacklist: []string{"channel/default"}, want: true},
		{name: "skipped when excluded on Claude Code", claudeCode: true, skip: set("channel/default")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := rowsRegistry(t, tt.claudeCode, nil, tt.models, tt.blacklist...)

			assert.Equal(t, tt.want, r.DefaultUsable(tt.skip))
		})
	}

	t.Run("an empty default is not usable", func(t *testing.T) {
		r, _ := FromSelection(nil, "", false, false)

		assert.False(t, r.DefaultUsable(nil))
	})
}

func TestDefaultIsTheChannelDefaultItWasBuiltWith(t *testing.T) {
	assert.Equal(t, "channel/default", rowsRegistry(t, false, nil, nil).Default())
	assert.Equal(t, "parts/default", NewRegistryFromParts(nil, Priors{}, nil, nil, "parts/default").Default())
	assert.Empty(t, (*Registry)(nil).Default())
}

func TestHasAndContextWindowReadTheModelList(t *testing.T) {
	t.Run("endpoint keys by slug", func(t *testing.T) {
		r, _ := FromSelection(&protocol.SelectionContext{
			Candidates: []protocol.CandidateModel{{Slug: "candidate/only", ContextWindow: 400000, CoderPrior: 0.9}},
			Models:     []protocol.ModelInfo{{Slug: "a/one", ContextWindow: 163840}},
		}, "channel/default", false, false)

		assert.True(t, r.Has("a/one"))
		assert.Equal(t, 163840, r.ContextWindow("a/one"))
		assert.False(t, r.Has("candidate/only"), "a candidate absent from the model list is not listed")
		assert.Zero(t, r.ContextWindow("candidate/only"))
	})

	t.Run("Claude Code keys by the Claude Code ID", func(t *testing.T) {
		r := rowsRegistry(t, true, nil, []protocol.ModelInfo{
			{Slug: "claude-opus-5-5", ContextWindow: 1000000},
			{Slug: "sonnet", ContextWindow: 900000},
			{Slug: "claude-Bad_Form", ContextWindow: 1000000},
		})

		assert.True(t, r.Has("anthropic/claude-opus-5.5"))
		assert.Equal(t, 1000000, r.ContextWindow("anthropic/claude-opus-5.5"))
		assert.True(t, r.Has("claude-opus-5-5"))
		assert.True(t, r.Has("sonnet"), "an alias is found by itself")
		assert.Equal(t, 900000, r.ContextWindow("sonnet"))
		assert.False(t, r.Has("claude-Bad_Form"), "a form that fails the Claude Code check is never found")
		assert.Zero(t, r.ContextWindow("claude-Bad_Form"))
		assert.False(t, r.Has("haiku"))
	})
}

func TestRowEffort(t *testing.T) {
	rows := &protocol.ModelRows{
		Orchestrator: protocol.ModelRow{Models: []string{"opus"}, Effort: "high"},
		Coder:        protocol.ModelRow{Models: []string{"sonnet"}},
	}

	claude := rowsRegistry(t, true, rows, nil)
	assert.Equal(t, "high", claude.RowEffort(RoleOrchestrator))
	assert.Empty(t, claude.RowEffort(RoleCoder), "a row without an effort leaves it to the channel")
	assert.Empty(t, claude.RowEffort(RoleReviewer), "no row, no effort")

	endpoint := rowsRegistry(t, false, rows, nil)
	assert.Empty(t, endpoint.RowEffort(RoleOrchestrator), "effort is Claude Code only")
}

func TestNilRegistryHasNoRowsAndKnowsNoModel(t *testing.T) {
	var r *Registry

	assert.Nil(t, r.Row(RoleCoder))
	assert.Empty(t, r.RowEffort(RoleCoder))

	_, _, ok := r.Walk(RoleCoder, 0, nil, 0)
	assert.False(t, ok)

	seats, broke := r.Seats(RoleReviewer, 3, nil, nil, 0)
	assert.Empty(t, seats)
	assert.False(t, broke)

	assert.False(t, r.Has("a/one"))
	assert.Zero(t, r.ContextWindow("a/one"))
	assert.True(t, r.Usable("a/one", nil, 50000))
	assert.False(t, r.Usable("a/one", set("a/one"), 0), "the in-run exclusion still applies")
	assert.True(t, r.DefaultUsable(nil))
	assert.True(t, r.DefaultUsable(set("a/one")), "a nil registry does not know the default, so skip cannot bar it")
}

func TestClampPos(t *testing.T) {
	tests := []struct {
		pos, n, want int
	}{
		{0, 3, 0},
		{2, 3, 2},
		{3, 3, 2},
		{99, 3, 2},
		{-1, 3, 0},
		{0, 0, 0},
		{5, 0, 0},
		{-2, -1, 0},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, ClampPos(tt.pos, tt.n), "ClampPos(%d, %d)", tt.pos, tt.n)
	}
}

func TestNewRegistryFromPartsListsTheCatalog(t *testing.T) {
	cat := llm.Catalog{
		entry("a/one", 1, 2, 200000),
		entry("black/listed", 1, 2, 128000),
		{ID: "no/tools", ContextLength: 100000},
	}
	r := NewRegistryFromParts(cat, Priors{}, map[string]bool{"black/listed": true}, nil, "a/one")

	assert.True(t, r.Has("a/one"))
	assert.Equal(t, 200000, r.ContextWindow("a/one"))
	assert.True(t, r.Has("black/listed"), "a blacklisted model is still listed")
	assert.Equal(t, 128000, r.ContextWindow("black/listed"))
	assert.False(t, r.Has("no/tools"), "the tools filter applies to the model list as to the candidates")

	assert.True(t, r.Usable("a/one", nil, 0))
	assert.False(t, r.Usable("black/listed", nil, 0), "the blacklist reaches the row rule")
	assert.False(t, r.Usable("off/list", nil, 0), "a model the catalog does not list is not served")
}

func TestWithRowsLeavesItsReceiverUnchanged(t *testing.T) {
	base := NewRegistryFromParts(llm.Catalog{entry("a/one", 1, 1, 200000), entry("b/two", 1, 1, 200000)}, Priors{}, nil, nil, "a/one")

	in := protocol.ModelRows{Coder: protocol.ModelRow{Models: []string{"b/two", "a/one"}}}
	withRows := base.WithRows(in)

	assert.Nil(t, base.Row(RoleCoder), "the receiver keeps no rows")
	assert.Equal(t, []string{"b/two", "a/one"}, withRows.Row(RoleCoder))
	assert.Equal(t, 200000, withRows.ContextWindow("b/two"), "the copy keeps the model list")

	in.Coder.Models[0] = "changed/later"
	withRows.Row(RoleCoder)[1] = "changed/too"

	assert.Equal(t, []string{"b/two", "a/one"}, withRows.Row(RoleCoder), "neither the caller's rows nor a returned row alias the registry's")
}

func TestWithRowReplacesOnlyThatRole(t *testing.T) {
	all := &protocol.ModelRows{
		Orchestrator: protocol.ModelRow{Models: []string{"o/one"}, Effort: "low"},
		Coder:        protocol.ModelRow{Models: []string{"c/one"}, Effort: "low"},
		Reviewer:     protocol.ModelRow{Models: []string{"r/one"}, Effort: "low"},
	}
	kept := map[Role][]string{RoleOrchestrator: {"o/one"}, RoleCoder: {"c/one"}, RoleReviewer: {"r/one"}}

	tests := []struct {
		name       string
		role       Role
		row        protocol.ModelRow
		wantRow    []string
		wantEffort string
	}{
		{"orchestrator", RoleOrchestrator, protocol.ModelRow{Models: []string{"x/one", "x/two"}, Effort: "high"}, []string{"x/one", "x/two"}, "high"},
		{"coder", RoleCoder, protocol.ModelRow{Models: []string{"x/one"}, Effort: "max"}, []string{"x/one"}, "max"},
		{"reviewer", RoleReviewer, protocol.ModelRow{Models: []string{"x/one"}}, []string{"x/one"}, ""},
		{"an empty row clears the role", RoleOrchestrator, protocol.ModelRow{}, nil, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := rowsRegistry(t, true, all, nil)
			in := tt.row
			in.Models = slices.Clone(tt.row.Models)

			got := base.WithRow(tt.role, in)

			assert.Equal(t, tt.wantRow, got.Row(tt.role))
			assert.Equal(t, tt.wantEffort, got.RowEffort(tt.role))

			for role, models := range kept {
				assert.Equal(t, models, base.Row(role), "the receiver keeps its %s row", role)

				if role != tt.role {
					assert.Equal(t, models, got.Row(role), "the copy keeps the %s row", role)
				}
			}

			if len(in.Models) > 0 {
				in.Models[0] = "changed/later"

				assert.Equal(t, tt.wantRow, got.Row(tt.role), "the caller's row does not alias the copy's")
			}
		})
	}

	t.Run("an unknown role changes nothing", func(t *testing.T) {
		got := rowsRegistry(t, true, all, nil).WithRow(Role("judge"), protocol.ModelRow{Models: []string{"x/one"}})

		for role, models := range kept {
			assert.Equal(t, models, got.Row(role))
		}
	})
}
