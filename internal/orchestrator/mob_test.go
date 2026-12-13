package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/mob"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/llm"
	"github.com/mhersson/contextmatrix-harness/tools"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedEngine stubs run.mobEngine: it records every EngineConfig+Topic it
// received and pops queued (Outcome, error) results in order. Shared by the
// plan and review mob session tests.
type scriptedEngine struct {
	mu       sync.Mutex
	cfgs     []mob.EngineConfig
	topics   []mob.Topic
	outcomes []mob.Outcome
	errs     []error
	i        int
}

func (s *scriptedEngine) run(_ context.Context, cfg mob.EngineConfig, t mob.Topic) (mob.Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cfgs = append(s.cfgs, cfg)
	s.topics = append(s.topics, t)

	if s.i >= len(s.outcomes) {
		return mob.Outcome{}, errors.New("scriptedEngine: no outcome queued")
	}

	out := s.outcomes[s.i]

	var err error
	if s.i < len(s.errs) {
		err = s.errs[s.i]
	}

	s.i++

	return out, err
}

// mobTestRun builds a run on reviewerRegistry, whose reviewer row seats the
// discussions, and the given mob session config.
func mobTestRun(ops *fakeOps, mobCfg MobConfig, maxCost float64) *run {
	d := Deps{
		Ops:       ops,
		Git:       &fakeGit{},
		Client:    &planLLM{},
		Executor:  harnessExec{},
		Emit:      events.NewEmitter(nil, nil),
		Registry:  reviewerRegistry(),
		ReadTools: tools.NewRegistry(tools.NewReadTool(".")),
		Cfg: Config{
			Project: "proj", CardID: "CARD-1",
			PayloadModel: "payload/model", DefaultModel: "default/model",
			MaxTurns: 20, MaxCardCost: maxCost, Mob: mobCfg,
		},
	}

	return newRun(context.Background(), d, cmclient.TaskContext{Title: "Parent", Description: "body"})
}

func TestMobConfigEnabled(t *testing.T) {
	tests := []struct {
		participants int
		want         bool
	}{
		{0, false},
		{1, false},
		{2, true},
		{5, true},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, MobConfig{Participants: tt.participants}.enabled(),
			"participants=%d", tt.participants)
	}
}

func TestBuildEngineConfigPlanTopic(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{
		Participants: 3, Plan: true, Rounds: 2, BudgetFactor: 0.75,
		Guests: []MobGuest{{Name: "laptop", URL: "http://10.0.0.5:8484", Token: "tok"}},
	}, 2.0)

	topic := mob.Topic{Kind: "plan", Lenses: planLenses[:3], Rounds: 2, Blind: true}

	cfg, ok := buildEngineConfig(context.Background(), o, topic, "test-bearer")
	require.True(t, ok)

	require.Len(t, cfg.Seats, 3)

	for i, s := range cfg.Seats {
		assert.Equal(t, "seat-"+string(rune('1'+i)), s.Name)
		assert.Equal(t, planLenses[i], s.Lens)
	}

	assert.Equal(t, []string{"rev/alpha", "rev/beta", "rev/gamma"}, seatModels(cfg), "the reviewer row fills the seats in order")

	require.Len(t, cfg.Guests, 1)
	assert.Equal(t, mob.GuestSeat{Name: "laptop", URL: "http://10.0.0.5:8484", Token: "tok"}, cfg.Guests[0])

	assert.InDelta(t, 1.5, cfg.BudgetUSD, 1e-9, "budget = factor x MaxCardCost")
	assert.Equal(t, "test-bearer", cfg.Bearer)
	assert.Nil(t, cfg.SeatEndpoint, "no server yet")
	assert.NotNil(t, cfg.Runner)
	assert.NotNil(t, cfg.Moderate)
	assert.NotNil(t, cfg.Emit)
}

// seatModels lists an engine config's seat models in seat order.
func seatModels(cfg mob.EngineConfig) []string {
	models := make([]string, len(cfg.Seats))
	for i, s := range cfg.Seats {
		models[i] = s.Model
	}

	return models
}

// TestBuildEngineConfigSeatsPreferModelsThatDidNotWriteTheCode: review and
// checkpoint seats fill from the reviewer row's entries that did not write this
// run's code, and seat the writers only when nothing else may run, saying so
// once per topic kind. A plan topic has no code to judge, so it seats the
// writers in row order without a line.
func TestBuildEngineConfigSeatsPreferModelsThatDidNotWriteTheCode(t *testing.T) {
	const (
		alpha, beta, gamma, delta = "rev/alpha", "rev/beta", "rev/gamma", "rev/delta"
		def                       = "default/model"
	)

	tests := []struct {
		name          string
		kind          string
		row           []string
		coders        map[string]bool
		want          []string
		wantCoderOnly int
	}{
		{name: "review: a writer is not seated", kind: "review", row: revRow, coders: map[string]bool{alpha: true}, want: []string{beta, gamma, delta}},
		{name: "checkpoint: a writer is not seated", kind: "checkpoint", row: revRow, coders: map[string]bool{alpha: true}, want: []string{beta, gamma, delta}},
		{
			name: "review: the others repeat before a writer is seated", kind: "review", row: []string{alpha, beta, gamma},
			coders: map[string]bool{alpha: true}, want: []string{beta, gamma, beta},
		},
		{
			name: "review: the row's only entry wrote the code", kind: "review", row: []string{alpha},
			coders: map[string]bool{alpha: true}, want: []string{alpha, alpha, alpha}, wantCoderOnly: 1,
		},
		{
			name: "checkpoint: every entry wrote the code", kind: "checkpoint", row: []string{alpha, beta},
			coders: map[string]bool{alpha: true, beta: true}, want: []string{alpha, beta, alpha}, wantCoderOnly: 1,
		},
		{
			name: "review: the channel default wrote the code", kind: "review",
			coders: map[string]bool{def: true}, want: []string{def, def, def}, wantCoderOnly: 1,
		},
		{name: "plan: a writer is seated in row order", kind: "plan", row: revRow, coders: map[string]bool{alpha: true}, want: []string{alpha, beta, gamma}},
		{name: "plan: a writer-only row is seated without a line", kind: "plan", row: []string{alpha}, coders: map[string]bool{alpha: true}, want: []string{alpha, alpha, alpha}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			o := mobTestRun(ops, MobConfig{Participants: 3, Plan: true, Review: true, Rounds: 1, BudgetFactor: 0.75}, 2.0)
			o.d.Registry = reviewerRowRegistry(nil, tt.row...)
			o.coderModels = maps.Clone(tt.coders)

			lenses := reviewLenses[:3]
			if tt.kind == "plan" {
				lenses = planLenses[:3]
			}

			// Two discussions of the same kind, as two review rounds would
			// convene: the line is written once.
			for range 2 {
				cfg, ok := buildEngineConfig(context.Background(), o, mob.Topic{Kind: tt.kind, Lenses: lenses, Rounds: 1}, "b")
				require.True(t, ok)
				assert.Equal(t, tt.want, seatModels(cfg))
			}

			assert.Equal(t, tt.wantCoderOnly, countCall(ops.logs, fmt.Sprintf(mobCoderOnlyFallbackLog, tt.kind, tt.want[0])))
		})
	}
}

// TestBuildEngineConfigCoderOnlyLineIsPerTopicKind: the coder-only line is
// written once per topic kind, so a checkpoint after a review discussion says
// so again, and neither swallows the review panel's own line.
func TestBuildEngineConfigCoderOnlyLineIsPerTopicKind(t *testing.T) {
	const alpha = "rev/alpha"

	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Review: true, Rounds: 1, BudgetFactor: 0.75}, 2.0)
	o.d.Registry = reviewerRowRegistry(nil, alpha)
	o.coderModels = map[string]bool{alpha: true}

	for _, kind := range []string{"review", "checkpoint", "review"} {
		_, ok := buildEngineConfig(context.Background(), o, mob.Topic{Kind: kind, Lenses: reviewLenses[:2], Rounds: 1}, "b")
		require.True(t, ok)
	}

	o.reviewPanel(context.Background(), 0)

	assert.Equal(t, 1, countCall(ops.logs, fmt.Sprintf(mobCoderOnlyFallbackLog, "review", alpha)))
	assert.Equal(t, 1, countCall(ops.logs, fmt.Sprintf(mobCoderOnlyFallbackLog, "checkpoint", alpha)))
	assert.Equal(t, 1, countCall(ops.logs, fmt.Sprintf(reviewCoderOnlyFallbackLog, alpha)))
}

// windowRowRegistry is an endpoint registry whose reviewer row is
// [small/window (40000 tokens), large/window (200000 tokens)], with no channel
// default.
func windowRowRegistry() *registry.Registry {
	return registry.NewRegistryFromParts(
		llm.Catalog{
			{ID: "small/window", ContextLength: 40000, SupportedParameters: []string{"tools"}},
			{ID: "large/window", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		},
		registry.Priors{}, nil, nil, "").
		WithRow(registry.RoleReviewer, modelRow("small/window", "large/window"))
}

// TestBuildEngineConfigExcludesASeatTheBriefingCannotFit pins the fix for the
// failed-mob-pays-twice case: a row entry whose known window cannot hold the
// briefing is not seated, exactly like the solo review panel's
// estimateTokens(diff) sizing (reviewPanel in review.go). Without this, a
// large branch briefing blows a seated model's window, the discussion fails,
// and the round pays for both the failed mob attempt and the solo fallback
// fan-out.
func TestBuildEngineConfigExcludesASeatTheBriefingCannotFit(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Review: true, Rounds: 1, BudgetFactor: 0.75}, 2.0)
	o.d.Registry = windowRowRegistry()

	// estimateTokens(briefing) = len/4 + 24000 = 124000: over small/window's
	// 40000 but within large/window's 200000.
	briefing := strings.Repeat("x", 400000)

	topic := mob.Topic{Kind: "review", Briefing: briefing, Lenses: reviewLenses[:2], Rounds: 1, Blind: true}

	cfg, ok := buildEngineConfig(context.Background(), o, topic, "b")
	require.True(t, ok)
	assert.Equal(t, []string{"large/window", "large/window"}, seatModels(cfg))
}

// TestBuildEngineConfigSeatsUnchangedWhenBriefingFits guards against the
// window fit over-filtering: a briefing that fits every entry's window seats
// the row in order.
func TestBuildEngineConfigSeatsUnchangedWhenBriefingFits(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Review: true, Rounds: 1, BudgetFactor: 0.75}, 2.0)
	o.d.Registry = windowRowRegistry()

	topic := mob.Topic{Kind: "review", Briefing: "small review briefing", Lenses: reviewLenses[:2], Rounds: 1, Blind: true}

	cfg, ok := buildEngineConfig(context.Background(), o, topic, "b")
	require.True(t, ok)
	assert.Equal(t, []string{"small/window", "large/window"}, seatModels(cfg))
}

func TestBuildEngineConfigPlanExcludesIncapableModels(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 3, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)
	// recoverIncapable records the model that could not drive the tool loop; no
	// phase of the run may seat it again, plan discussions included.
	o.excluded = map[string]bool{"rev/alpha": true}

	topic := mob.Topic{Kind: "plan", Lenses: planLenses[:3], Rounds: 2, Blind: true}

	cfg, ok := buildEngineConfig(context.Background(), o, topic, "b")
	require.True(t, ok)

	require.Len(t, cfg.Seats, 3)

	for _, s := range cfg.Seats {
		assert.NotEqual(t, "rev/alpha", s.Model, "plan seats must exclude the run's incapable models")
	}
}

func TestBuildEngineConfigZeroCostDisablesBudget(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 0)

	cfg, ok := buildEngineConfig(context.Background(), o, mob.Topic{Kind: "plan", Lenses: planLenses[:2], Rounds: 2}, "b")
	require.True(t, ok)

	assert.Zero(t, cfg.BudgetUSD, "MaxCardCost 0 disables the mob session budget term")
}

func TestMobDiscussQuorumFallback(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)

	eng := &scriptedEngine{
		outcomes: []mob.Outcome{{}},
		errs:     []error{mob.ErrNoQuorum},
	}
	o.mobEngine = eng.run

	out, ok := o.mobDiscuss(context.Background(), mob.Topic{
		Kind: "plan", Lenses: planLenses[:2], Rounds: 2, Blind: true, Briefing: "b",
	})

	assert.False(t, ok, "quorum failure must degrade, never error")
	assert.Empty(t, out.Synthesis)
	require.Len(t, eng.cfgs, 1)
	assert.NotNil(t, eng.cfgs[0].SeatEndpoint, "the real server endpoint is wired before Discuss")

	joined := strings.Join(ops.logs, "\n")
	assert.Contains(t, joined, "continuing solo", "the fallback is recorded on the card")
}

// TestMobDiscussNoPanelSelectableRunsSolo pins that a discussion panel with
// nothing selectable at all - no reviewer row and no channel default -
// degrades to solo like any other engine failure, instead of indexing into a
// short seat slice.
func TestMobDiscussNoPanelSelectableRunsSolo(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)
	o.d.Registry = registry.NewRegistryFromParts(llm.Catalog{}, registry.Priors{}, nil, nil, "")

	out, ok := o.mobDiscuss(context.Background(), mob.Topic{
		Kind: "plan", Lenses: planLenses[:2], Rounds: 2, Blind: true, Briefing: "b",
	})

	assert.False(t, ok, "an unselectable discussion panel must degrade to solo, never panic")
	assert.Empty(t, out.Synthesis)

	joined := strings.Join(ops.logs, "\n")
	assert.Contains(t, joined, "continuing solo", "the fallback is recorded on the card")
}

func TestMobDiscussBudgetExhaustedRunsSolo(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)

	// Pre-spend the run ledger up to the whole mob session envelope: no headroom left.
	o.ledger.Spend(effectiveCeiling(o.d.Cfg))

	eng := &scriptedEngine{outcomes: []mob.Outcome{{Synthesis: "SHOULD-NOT-RUN"}}}
	o.mobEngine = eng.run

	out, ok := o.mobDiscuss(context.Background(), mob.Topic{
		Kind: "plan", Lenses: planLenses[:2], Rounds: 2, Blind: true, Briefing: "b",
	})

	assert.False(t, ok, "an exhausted mob session budget must degrade to solo")
	assert.Empty(t, out.Synthesis)
	assert.Empty(t, eng.cfgs, "the engine must not be invoked once the budget is exhausted")

	joined := strings.Join(ops.logs, "\n")
	assert.Contains(t, joined, "continuing solo")
	assert.Contains(t, joined, "exhausted")
}

func TestMobDiscussClampsBudgetToHeadroom(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)

	// effectiveCeiling = MaxCardCost + BudgetFactor*MaxCardCost = 2.0 + 1.5 = 3.5.
	// Pre-spend 2.5 → headroom 1.0, below the full mob session term (1.5): the
	// engine gets the clamped 1.0.
	o.ledger.Spend(2.5)

	eng := &scriptedEngine{outcomes: []mob.Outcome{{Synthesis: "SYNTH"}}}
	o.mobEngine = eng.run

	out, ok := o.mobDiscuss(context.Background(), mob.Topic{
		Kind: "plan", Lenses: planLenses[:2], Rounds: 2, Blind: true, Briefing: "b",
	})

	require.True(t, ok)
	assert.Equal(t, "SYNTH", out.Synthesis)
	require.Len(t, eng.cfgs, 1)
	assert.InDelta(t, 1.0, eng.cfgs[0].BudgetUSD, 1e-9,
		"budget clamped to remaining mob session headroom, not the full term")
}

func TestMobDiscussUnlimitedCeilingKeepsUnbounded(t *testing.T) {
	ops := &fakeOps{}
	o := mobTestRun(ops, MobConfig{Participants: 2, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 0)

	// Even with prior spend, MaxCardCost 0 means an unlimited ceiling: the mob
	// session term stays unbounded (0) and the discussion is never treated as
	// exhausted.
	o.ledger.Spend(10.0)

	eng := &scriptedEngine{outcomes: []mob.Outcome{{Synthesis: "SYNTH"}}}
	o.mobEngine = eng.run

	out, ok := o.mobDiscuss(context.Background(), mob.Topic{
		Kind: "plan", Lenses: planLenses[:2], Rounds: 2, Blind: true, Briefing: "b",
	})

	require.True(t, ok)
	assert.Equal(t, "SYNTH", out.Synthesis)
	require.Len(t, eng.cfgs, 1)
	assert.Zero(t, eng.cfgs[0].BudgetUSD, "unlimited ceiling keeps the mob session budget unbounded")
}

// TestReviewLensesCorrectnessChallengesPlan pins the enriched correctness
// lens: seat 0 is briefed with a full lens description while the remaining
// lenses stay bare names.
func TestReviewLensesCorrectnessChallengesPlan(t *testing.T) {
	require.NotEmpty(t, reviewLenses)

	lens := reviewLenses[0]
	assert.Contains(t, lens, "correctness", "seat 0 is still the correctness seat")

	assert.Equal(t, []string{"security", "design", "performance", "developer-experience"},
		reviewLenses[1:], "only the correctness lens is enriched")
}

func TestSeatConfigCapsToolOutput(t *testing.T) {
	base := harness.Config{ToolOutputMaxBytes: 131072, MaxTurns: 45}
	cfg := seatConfig(base, mob.SeatConfig{Name: "seat-1", Lens: "risk"}, 0.10, nil)

	assert.Equal(t, mobSeatToolOutputMaxBytes, cfg.ToolOutputMaxBytes)
	assert.Equal(t, mobSeatMaxTurns, cfg.MaxTurns)
	assert.InDelta(t, 0.10, cfg.MaxCostUSD, 1e-9)
}

func TestSeatConfigSetsWrapUpNudge(t *testing.T) {
	cfg := seatConfig(harness.Config{}, mob.SeatConfig{Name: "seat-1", Lens: "risk"}, 0.25, nil)

	assert.Equal(t, mobSeatWrapUpTurns, cfg.WrapUpTurns)
	assert.Equal(t, seatWrapUpMessage, cfg.WrapUpMessage)
}

func TestSeatDebugWriterRewritesKinds(t *testing.T) {
	var buf bytes.Buffer

	sink := &seatDebugSink{w: &buf}
	w := sink.named("seat-2")

	_, err := w.Write([]byte(`{"kind":"tool_call","data":{"name":"read"}}` + "\n"))
	require.NoError(t, err)

	var m map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &m))
	assert.Equal(t, "seat_debug", m["kind"])
	assert.Equal(t, "tool_call", m["seat_kind"])
	assert.Equal(t, "seat-2", m["seat"])
}

func TestSeatDebugWriterPassesNonJSONThrough(t *testing.T) {
	var buf bytes.Buffer

	w := (&seatDebugSink{w: &buf}).named("moderator")

	_, err := w.Write([]byte("plain log line\n"))
	require.NoError(t, err)
	assert.Equal(t, "plain log line\n", buf.String())
}

func TestMobModeratorRunnerIsToolless(t *testing.T) {
	client := &planLLM{responses: []llm.Response{stopResp("VERDICT", 0.01)}}
	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
	o.d.Client = client
	o.d.Executor = harnessExec{}

	runner := o.mobModeratorRunner(&seatDebugSink{w: io.Discard}, "mob_moderator")

	out, model, cost, err := runner(t.Context(), "synthesize this")
	require.NoError(t, err)
	assert.Equal(t, "VERDICT", out)
	assert.NotEmpty(t, model, "runner reports the resolved orchestrator model it ran on")
	assert.InDelta(t, 0.01, cost, 1e-9)

	for _, n := range client.toolCountsSeen() {
		assert.Zero(t, n, "moderator calls must offer no tools")
	}
}

func TestMobSeatRunnerPersistsContextAcrossRounds(t *testing.T) {
	client := &planLLM{responses: []llm.Response{
		stopResp("position A", 0.01),
		stopResp("critique B", 0.01),
	}}
	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
	o.d.Client = client
	o.d.Executor = harnessExec{}

	runner := o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0, "mob_seat")
	seat := mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "m/1"}

	out1, _, err := runner(t.Context(), seat, nil, "round 0 briefing")
	require.NoError(t, err)
	assert.Equal(t, "position A", out1)

	out2, _, err := runner(t.Context(), seat, nil, "round 1 delta")
	require.NoError(t, err)
	assert.Equal(t, "critique B", out2)

	// The second call must carry the first round's full exchange and
	// exactly one system message (seatConfig re-adds it each run).
	msgs := client.messagesOf(1)
	require.NotNil(t, msgs)

	var sys int

	var sawBriefing, sawPosition bool

	for _, m := range msgs {
		if m.Role == "system" {
			sys++
		}

		if strings.Contains(m.Content, "round 0 briefing") {
			sawBriefing = true
		}

		if m.Role == "assistant" && strings.Contains(m.Content, "position A") {
			sawPosition = true
		}
	}

	assert.Equal(t, 1, sys)
	assert.True(t, sawBriefing)
	assert.True(t, sawPosition)
}

func TestMobSeatRunnerForcesFinalAnswerOnEmptyOutput(t *testing.T) {
	// The first turn tool-calls at a cost above the per-turn cap, so the
	// run stops max_cost with empty output (deterministic - the cap is
	// checked at the top of the next turn). The backstop call must then
	// produce the position, toolless, despite the exhausted cap.
	burn := llm.Response{
		FinishReason: "tool_calls",
		Usage:        llm.Usage{Cost: 0.30},
		ToolCalls: []llm.ToolCall{{
			ID: "c1", Type: "function",
			Function: llm.FunctionCall{Name: "nope", Arguments: "{}"},
		}},
	}
	client := &planLLM{responses: []llm.Response{burn, stopResp("forced position", 0.01)}}
	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
	o.d.Client = client
	o.d.Executor = harnessExec{}

	runner := o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0.25, "mob_seat")

	out, _, err := runner(t.Context(), mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "m/1"}, nil, "briefing")
	require.NoError(t, err)
	assert.Equal(t, "forced position", out)

	counts := client.toolCountsSeen()
	require.NotEmpty(t, counts)
	assert.Zero(t, counts[len(counts)-1], "backstop call must offer no tools")
}

// TestMobSeatRunnerBackstopFailureFallsBackToAbsence drives the ferr != nil
// branch of the empty-output backstop: same primary shape as
// TestMobSeatRunnerForcesFinalAnswerOnEmptyOutput (stops max_cost with
// empty output), but this time the backstop call itself errors (e.g. a
// transport failure). The runner must still degrade to an absent position
// rather than failing the whole discussion.
func TestMobSeatRunnerBackstopFailureFallsBackToAbsence(t *testing.T) {
	burn := llm.Response{
		FinishReason: "tool_calls",
		Usage:        llm.Usage{Cost: 0.30},
		ToolCalls: []llm.ToolCall{{
			ID: "c1", Type: "function",
			Function: llm.FunctionCall{Name: "nope", Arguments: "{}"},
		}},
	}
	// Only the primary turn is scripted; errAfter: 2 makes the second call
	// (the backstop) return errPlanLLM instead of a response.
	client := &planLLM{responses: []llm.Response{burn}, errAfter: 2}
	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
	o.d.Client = client
	o.d.Executor = harnessExec{}

	runner := o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0.25, "mob_seat")

	out, cost, err := runner(t.Context(), mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "m/1"}, nil, "briefing")
	require.NoError(t, err, "a failed backstop must degrade to absence, not fail the discussion")
	assert.Empty(t, out)

	// The harness only adds Usage.Cost on a successful response (see
	// harness.Run), so an erroring call can never carry cost through
	// fres.TotalCostUSD - the returned discussion cost is exactly the
	// primary run's billed spend either way. Fix 1's unconditional
	// `res.TotalCostUSD += fres.TotalCostUSD` is validated by inspection
	// and the other cost-carrying paths; this test's essential assertions
	// are the graceful degrade above (out=="", err==nil).
	assert.InDelta(t, 0.30, cost, 1e-9)

	require.Len(t, client.toolCountsSeen(), 2, "primary turn plus one backstop attempt")
}

func TestTrimSeatContext(t *testing.T) {
	big := strings.Repeat("x", seatContextMaxBytes)
	msgs := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "briefing"},
		{Role: "tool", Content: big},
		{Role: "tool", Content: "small"},
		{Role: "assistant", Content: "position"},
	}

	got := trimSeatContext(msgs)

	require.Len(t, got, 4, "system message dropped")
	assert.Equal(t, "briefing", got[0].Content)
	assert.Equal(t, trimmedToolMarker, got[1].Content, "oldest oversized tool output blanked")
	assert.Equal(t, "small", got[2].Content, "later tool output kept once under the cap")
	assert.Equal(t, "position", got[3].Content)
}

func TestTrimSeatContextUnderCapUntouched(t *testing.T) {
	msgs := []llm.Message{
		{Role: "user", Content: "briefing"},
		{Role: "tool", Content: "output"},
		{Role: "assistant", Content: "position"},
	}

	got := trimSeatContext(msgs)

	require.Len(t, got, 3)
	assert.Equal(t, "output", got[1].Content)
}

func TestTrimSeatContextDropsReasoningBeforeToolOutputs(t *testing.T) {
	// The content alone fits the 384 KiB cap; with the old reasoning it does not.
	output := strings.Repeat("x", 200_000)
	old := json.RawMessage(`[{"type":"reasoning.text","text":"` + strings.Repeat("r", 200_000) + `"}]`)
	recent := json.RawMessage(`[{"type":"reasoning.text","text":"recent"}]`)

	got := trimSeatContext([]llm.Message{
		{Role: "user", Content: "briefing"},
		{Role: "assistant", Content: "reading", ReasoningDetails: old},
		{Role: "tool", Content: output},
		{Role: "assistant", Content: "position", ReasoningDetails: recent},
	})

	require.Len(t, got, 4)
	assert.Nil(t, got[1].ReasoningDetails, "the oldest reasoning goes first, whole")
	assert.Equal(t, output, got[2].Content, "no tool output is blanked while dropping reasoning suffices")
	assert.Equal(t, recent, got[3].ReasoningDetails, "newer reasoning stays once under the cap")
}

func TestTrimSeatContextBlanksToolOutputsOnlyWithoutReasoning(t *testing.T) {
	recent := json.RawMessage(`[{"type":"reasoning.text","text":"recent"}]`)

	got := trimSeatContext([]llm.Message{
		{Role: "user", Content: "briefing"},
		{Role: "tool", Content: strings.Repeat("x", seatContextMaxBytes)},
		{Role: "assistant", Content: "position", ReasoningDetails: recent},
	})

	require.Len(t, got, 3)
	assert.Equal(t, trimmedToolMarker, got[1].Content)
	assert.Nil(t, got[2].ReasoningDetails, "a blanked output never precedes kept reasoning")
}

func TestMobSeatRunnerReplaysReasoningOnlyToTheSeatsModel(t *testing.T) {
	tests := []struct {
		name   string
		second string
		want   bool
	}{
		{"the same model", "wide/model", true},
		{"another model", "other/model", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &planLLM{responses: []llm.Response{
				{Content: "position A", FinishReason: "stop", ReasoningDetails: replayedThinking, Provider: "Provider A"},
				stopResp("critique B", 0),
			}}
			o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
			o.d.Client = client
			o.d.Executor = harnessExec{}
			o.d.Registry = replayTestRegistry()
			o.d.Cfg.ReplayReasoning = true

			runner := o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0, "mob_seat")

			_, _, err := runner(t.Context(), mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "wide/model"}, nil, "round 0 briefing")
			require.NoError(t, err)

			_, _, err = runner(t.Context(), mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: tt.second}, nil, "round 1 delta")
			require.NoError(t, err)

			got := assistantDetails(client.messagesOf(1))
			if tt.want {
				assert.Equal(t, replayedThinking, got, "a seat's next round gets its own reasoning back")
			} else {
				assert.Empty(t, got, "reasoning never goes to a model that did not write it")
			}
		})
	}
}

// TestBuildEngineConfigContinuesSoloWhenNoSeatIsSelectable pins mob's refusal
// arm: a discussion is an enhancement over the normal path, so a topic that
// cannot be seated at all falls back to it instead of failing the run. It goes
// solo only when neither the reviewer row nor the channel default may run;
// when the row gives nothing, the channel default fills every seat.
func TestBuildEngineConfigContinuesSoloWhenNoSeatIsSelectable(t *testing.T) {
	const (
		alpha = "rev/alpha"
		def   = "default/model"
	)

	tests := []struct {
		name      string
		reg       *registry.Registry
		excluded  map[string]bool
		wantOK    bool
		wantSeats []string
	}{
		{name: "no reviewer row and no channel default", reg: registry.NewRegistryFromParts(llm.Catalog{}, registry.Priors{}, nil, nil, "")},
		{name: "the entry and the channel default are excluded", reg: reviewerRowRegistry(nil, alpha), excluded: map[string]bool{alpha: true, def: true}},
		{name: "the entry and the channel default are blacklisted", reg: reviewerRowRegistry([]string{alpha, def}, alpha)},
		{name: "no reviewer row: the channel default seats", reg: reviewerRowRegistry(nil), wantOK: true, wantSeats: []string{def, def, def}},
		{
			name: "no usable entry: the channel default seats", reg: reviewerRowRegistry(nil, alpha), excluded: map[string]bool{alpha: true},
			wantOK: true, wantSeats: []string{def, def, def},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			o := mobTestRun(ops, MobConfig{Participants: 3, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)
			o.d.Registry = tt.reg
			o.excluded = maps.Clone(tt.excluded)

			cfg, ok := buildEngineConfig(context.Background(), o, mob.Topic{Kind: "plan", Lenses: planLenses[:3], Rounds: 2}, "b")
			require.Equal(t, tt.wantOK, ok)

			if ok {
				assert.Equal(t, tt.wantSeats, seatModels(cfg))
			}
		})
	}
}

// TestBuildEngineConfigRecordsADependentDiscussion pins the degenerate case
// the old short-panel guard could never catch: the panel is always n seats, so
// a short reviewer row repeats its entries in order, and seats that share a
// model look like a full discussion while not being one. The card says so
// once per topic kind and distinct count.
func TestBuildEngineConfigRecordsADependentDiscussion(t *testing.T) {
	const alpha, beta, gamma = "rev/alpha", "rev/beta", "rev/gamma"

	tests := []struct {
		name         string
		row          []string
		want         []string
		wantDistinct int
		wantLines    int
	}{
		{name: "a two-entry row repeats in order", row: []string{alpha, beta}, want: []string{alpha, beta, alpha}, wantDistinct: 2, wantLines: 1},
		{name: "a one-entry row repeats its entry", row: []string{gamma}, want: []string{gamma, gamma, gamma}, wantDistinct: 1, wantLines: 1},
		{name: "a full row seats distinct models", row: revRow, want: []string{alpha, beta, gamma}, wantDistinct: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			o := mobTestRun(ops, MobConfig{Participants: 3, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)
			o.d.Registry = reviewerRowRegistry(nil, tt.row...)

			for range 2 {
				cfg, ok := buildEngineConfig(context.Background(), o, mob.Topic{Kind: "plan", Lenses: planLenses[:3], Rounds: 2}, "b")
				require.True(t, ok)
				assert.Equal(t, tt.want, seatModels(cfg))
			}

			assert.Equal(t, tt.wantLines, countCall(ops.logs, fmt.Sprintf(mobDependentLog, "plan", 3, tt.wantDistinct)))
			assert.Len(t, ops.logs, tt.wantLines, "no other card line")
		})
	}
}

func TestMobRunsRouteThroughTheExecutor(t *testing.T) {
	t.Run("seat", func(t *testing.T) {
		rec := &recordingExec{results: []execResult{{res: harness.Result{Completed: true, Reason: "done", Output: "position"}}}}
		o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
		o.d.Executor = rec
		o.d.Cfg.Workspace = "/ws/main"

		runner := o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0, "mob_seat")
		out, _, err := runner(t.Context(), mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "m/1"}, nil, "brief")
		require.NoError(t, err)
		assert.Equal(t, "position", out)
		require.Len(t, rec.runs, 1)

		r := rec.runs[0]
		assert.Same(t, o.d.ReadTools, r.Registry)
		assert.NotEmpty(t, r.Config.SystemPrompt)
		assert.Equal(t, mobSeatMaxTurns, r.Config.MaxTurns)
		assert.Equal(t, "/ws/main", r.Dir)
	})

	t.Run("backstop", func(t *testing.T) {
		rec := &recordingExec{results: []execResult{
			{res: harness.Result{Completed: true, Reason: "done", Output: ""}},
			{res: harness.Result{Completed: true, Reason: "done", Output: "late"}},
		}}
		o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
		o.d.Executor = rec

		runner := o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0, "mob_seat")
		out, _, err := runner(t.Context(), mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "m/1"}, nil, "brief")
		require.NoError(t, err)
		assert.Equal(t, "late", out)
		require.Len(t, rec.runs, 2)
		assert.Equal(t, seatForcedFinalPrompt, rec.runs[1].Task)
		assert.Empty(t, rec.runs[1].Registry.All())
		assert.Equal(t, 1, rec.runs[1].Config.MaxTurns)
	})

	t.Run("moderator", func(t *testing.T) {
		rec := &recordingExec{results: []execResult{{res: harness.Result{Completed: true, Reason: "done", Output: "VERDICT"}}}}
		o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 10)
		o.d.Executor = rec

		runner := o.mobModeratorRunner(&seatDebugSink{w: io.Discard}, "mob_moderator")
		out, _, _, err := runner(t.Context(), "synthesize")
		require.NoError(t, err)
		assert.Equal(t, "VERDICT", out)
		require.Len(t, rec.runs, 1)
		assert.Empty(t, rec.runs[0].Registry.All())
		assert.Equal(t, mobModeratorMaxTurns, rec.runs[0].Config.MaxTurns)
	})
}

// TestMobSeatsRunAtTheReviewerRowsEffort: on Claude Code a seat's run and its
// backstop call carry the reviewer row's effort, and the moderator keeps the
// orchestrator row's.
func TestMobSeatsRunAtTheReviewerRowsEffort(t *testing.T) {
	reg, faults := registry.FromSelection(&protocol.SelectionContext{
		Rows: &protocol.ModelRows{
			Orchestrator: protocol.ModelRow{Models: []string{"opus"}, Effort: "high"},
			Reviewer:     protocol.ModelRow{Models: []string{"sonnet", "fable"}, Effort: "max"},
		},
	}, "haiku", false, true)
	require.Empty(t, faults)

	rec := &recordingExec{results: []execResult{done(""), done("late"), done("VERDICT")}}
	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2, Plan: true}, 0)
	o.d.Registry = reg
	o.d.Cfg.ClaudeCode = true
	o.d.Executor = rec

	cfg, ok := buildEngineConfig(t.Context(), o, mob.Topic{Kind: "plan", Lenses: planLenses[:2], Rounds: 1}, "b")
	require.True(t, ok)
	require.Equal(t, []string{"sonnet", "fable"}, seatModels(cfg))

	out, _, err := cfg.Runner(t.Context(), cfg.Seats[0], nil, "brief")
	require.NoError(t, err)
	require.Equal(t, "late", out, "the empty seat run went to the backstop")

	_, _, _, err = cfg.Moderate(t.Context(), "synthesize")
	require.NoError(t, err)

	require.Len(t, rec.runs, 3)

	for i, want := range []struct{ model, effort string }{{"sonnet", "max"}, {"sonnet", "max"}, {"opus", "high"}} {
		assert.Equal(t, want.model, rec.runs[i].Config.Model, "run %d", i)
		assert.Equal(t, want.effort, rec.runs[i].Effort, "run %d", i)
	}
}

func claudeSeatRun(t *testing.T, rec *recordingExec, claude bool) mob.SeatRunner {
	t.Helper()

	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 0)
	o.d.Cfg.ClaudeCode = claude
	o.d.Executor = rec

	return o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0, "mob_seat")
}

func TestNewSessionIDIsAUUID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	a, b := newSessionID(), newSessionID()
	assert.Regexp(t, re, a)
	assert.Regexp(t, re, b)
	assert.NotEqual(t, a, b)
}

func TestMobSeatRunnerResumesEachSeatsSessionInClaudeCodeMode(t *testing.T) {
	rec := &recordingExec{results: []execResult{
		{res: harness.Result{Output: "position"}}, {res: harness.Result{Output: "position"}}, {res: harness.Result{Output: "position"}},
	}}
	runner := claudeSeatRun(t, rec, true)
	s1 := mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "claude-opus-5-5"}
	s2 := mob.SeatConfig{Name: "seat-2", Lens: "risk", Model: "claude-opus-5-5"}

	for _, s := range []mob.SeatConfig{s1, s1, s2} {
		_, _, err := runner(t.Context(), s, nil, "go")
		require.NoError(t, err)
	}

	require.Len(t, rec.runs, 3)
	assert.NotEmpty(t, rec.runs[0].SessionID)
	assert.Empty(t, rec.runs[0].Resume)
	assert.Empty(t, rec.runs[1].SessionID)
	assert.Equal(t, rec.runs[0].SessionID, rec.runs[1].Resume)
	assert.NotEmpty(t, rec.runs[2].SessionID)
	assert.NotEqual(t, rec.runs[0].SessionID, rec.runs[2].SessionID)
	assert.Empty(t, rec.runs[2].Resume)
}

func TestMobSeatFailedFirstRunStartsAFreshSession(t *testing.T) {
	rec := &recordingExec{results: []execResult{
		{err: errors.New("boom")}, {res: harness.Result{Output: "position"}},
	}}
	runner := claudeSeatRun(t, rec, true)
	s := mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "claude-opus-5-5"}

	_, _, err := runner(t.Context(), s, nil, "go")
	require.Error(t, err)

	_, _, err = runner(t.Context(), s, nil, "go")
	require.NoError(t, err)

	require.Len(t, rec.runs, 2)
	assert.NotEmpty(t, rec.runs[1].SessionID)
	assert.NotEqual(t, rec.runs[0].SessionID, rec.runs[1].SessionID)
	assert.Empty(t, rec.runs[1].Resume)
}

// historyText joins every message's content, for fixture-marker checks.
func historyText(msgs []llm.Message) string {
	parts := make([]string, len(msgs))
	for i, m := range msgs {
		parts[i] = m.Content
	}

	return strings.Join(parts, "\n")
}

// TestMobBackstopSeesEverySeatRoundInClaudeCodeMode: vendorkit's Messages hold
// only the current process, so the seat stores its transcript across rounds and
// the backstop, a fresh run, gets all of it as History. Resuming instead would
// replay tool blocks into a toolless request.
func TestMobBackstopSeesEverySeatRoundInClaudeCodeMode(t *testing.T) {
	m1 := []llm.Message{{Role: "user", Content: "brief"}, {Role: "assistant", Content: "ROUND-ONE-MARKER"}}
	m2 := []llm.Message{{Role: "user", Content: "again"}, {Role: "assistant", Content: "ROUND-TWO-MARKER"}}
	rec := &recordingExec{results: []execResult{
		{res: harness.Result{Output: "position", Messages: m1}},
		{res: harness.Result{Output: "", Messages: m2}},
		{res: harness.Result{Output: "late", Messages: []llm.Message{{Role: "user", Content: "PRIMER"}}}},
		{res: harness.Result{Output: "round three"}},
		{res: harness.Result{Output: `{}`}},
	}}
	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 2}, 0)
	o.d.Cfg.ClaudeCode = true
	o.d.Executor = rec

	runner := o.mobSeatRunner(&seatDebugSink{w: io.Discard}, 0, "mob_seat")
	seat := mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "claude-opus-5-5"}

	for i, want := range []string{"position", "late", "round three"} {
		out, _, err := runner(t.Context(), seat, nil, "go")
		require.NoError(t, err, "round %d", i+1)
		assert.Equal(t, want, out, "round %d", i+1)
	}

	require.Len(t, rec.runs, 4)
	session := rec.runs[0].SessionID
	require.NotEmpty(t, session)
	assert.Equal(t, session, rec.runs[1].Resume)

	backstop := rec.runs[2]
	assert.Equal(t, seatForcedFinalPrompt, backstop.Task)
	assert.Empty(t, backstop.SessionID)
	assert.Empty(t, backstop.Resume)
	assert.Empty(t, backstop.Registry.All())
	assert.Equal(t, 1, backstop.Config.MaxTurns)
	assert.Zero(t, backstop.Config.WrapUpTurns)

	primer := historyText(backstop.Config.History)
	assert.Contains(t, primer, "ROUND-ONE-MARKER")
	assert.Contains(t, primer, "ROUND-TWO-MARKER")

	// The answered backstop retires the seat's session; the next round starts
	// fresh and the stored transcript gains the backstop exchange, never the
	// backstop's own primer.
	assert.Empty(t, rec.runs[3].Resume)
	assert.NotEmpty(t, rec.runs[3].SessionID)

	stored := rec.runs[3].Config.History
	text := historyText(stored)
	assert.Equal(t, 1, strings.Count(text, "ROUND-ONE-MARKER"), "stored=%q", text)
	assert.NotContains(t, text, "PRIMER")
	require.GreaterOrEqual(t, len(stored), 2)
	assert.Equal(t, []llm.Message{
		{Role: "user", Content: seatForcedFinalPrompt},
		{Role: "assistant", Content: "late"},
	}, stored[len(stored)-2:])

	_, _, _, _ = o.mobModeratorRunner(&seatDebugSink{w: io.Discard}, "mob_moderator")(t.Context(), "decide")

	require.Len(t, rec.runs, 5)
	assert.Empty(t, rec.runs[4].SessionID)
	assert.Empty(t, rec.runs[4].Resume)
}

func TestMobBackstopEndpointModeSeedsTheRunsMessages(t *testing.T) {
	msgs := []llm.Message{{Role: "user", Content: "brief"}, {Role: "assistant", Content: "EXPLORED-MARKER"}}
	rec := &recordingExec{results: []execResult{
		{res: harness.Result{Completed: true, Reason: "done", Output: "", Messages: msgs}},
		{res: harness.Result{Completed: true, Reason: "done", Output: "late"}},
	}}
	runner := claudeSeatRun(t, rec, false)

	out, _, err := runner(t.Context(), mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "m/1"}, nil, "go")
	require.NoError(t, err)
	assert.Equal(t, "late", out)

	require.Len(t, rec.runs, 2)
	assert.Equal(t, seatForcedFinalPrompt, rec.runs[1].Task)
	assert.Equal(t, trimSeatContext(slices.Clone(msgs)), rec.runs[1].Config.History)
	assert.Empty(t, rec.runs[1].SessionID)
	assert.Empty(t, rec.runs[1].Resume)
}

func TestMobSeatRunnerEndpointModeHasNoSession(t *testing.T) {
	rec := &recordingExec{}
	runner := claudeSeatRun(t, rec, false)
	s := mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "m/1"}

	for range 2 {
		_, _, err := runner(t.Context(), s, nil, "go")
		require.NoError(t, err)
	}

	for _, r := range rec.runs {
		assert.Empty(t, r.SessionID)
		assert.Empty(t, r.Resume)
	}
}

// TestMobSeatSessionAfterClaudeCodeBackstop: a session resumed after an
// answered backstop never saw that answer, so the next round starts fresh from
// the stored transcript, which holds it. A failed backstop keeps the session.
func TestMobSeatSessionAfterClaudeCodeBackstop(t *testing.T) {
	seat := mob.SeatConfig{Name: "seat-1", Lens: "risk", Model: "claude-opus-5-5"}

	t.Run("answered backstop starts a fresh session", func(t *testing.T) {
		rec := &recordingExec{results: []execResult{
			{res: harness.Result{Output: "position"}},
			{res: harness.Result{Output: ""}},
			{res: harness.Result{Output: "late-answer"}},
			{res: harness.Result{Output: "round three"}},
		}}
		runner := claudeSeatRun(t, rec, true)

		for i := range 3 {
			_, _, err := runner(t.Context(), seat, nil, "go")
			require.NoError(t, err, "round %d", i+1)
		}

		require.Len(t, rec.runs, 4)
		r3 := rec.runs[3]
		assert.Empty(t, r3.Resume)
		assert.NotEmpty(t, r3.SessionID)
		assert.NotEqual(t, rec.runs[0].SessionID, r3.SessionID)
		assert.Contains(t, historyText(r3.Config.History), "late-answer")
	})

	t.Run("failed backstop keeps the session", func(t *testing.T) {
		rec := &recordingExec{results: []execResult{
			{res: harness.Result{Output: "position"}},
			{res: harness.Result{Output: ""}},
			{err: errors.New("boom")},
			{res: harness.Result{Output: "round three"}},
		}}
		runner := claudeSeatRun(t, rec, true)

		for i := range 3 {
			_, _, err := runner(t.Context(), seat, nil, "go")
			require.NoError(t, err, "round %d", i+1)
		}

		require.Len(t, rec.runs, 4)
		assert.Equal(t, rec.runs[0].SessionID, rec.runs[3].Resume)
		assert.Empty(t, rec.runs[3].SessionID)
	})
}
