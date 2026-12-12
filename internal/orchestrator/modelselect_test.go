package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/mob"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-agent/internal/verifyexec"
	"github.com/mhersson/contextmatrix-harness/events"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/llm"
	"github.com/mhersson/contextmatrix-harness/tools"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modelSelection mirrors one model_selected event's data. The field names are
// the wire contract a transcript consumer parses, so the tags are the thing
// under test, not incidental.
type modelSelection struct {
	Phase         string `json:"phase"`
	Subtask       string `json:"subtask"`
	Model         string `json:"model"`
	Source        string `json:"source"`
	TierRequested string `json:"tier_requested"`
	MetTier       string `json:"met_tier"`
}

// modelSelections decodes every model_selected event from a JSON-lines
// transcript, in emission order.
func modelSelections(t *testing.T, transcript *bytes.Buffer) []modelSelection {
	t.Helper()

	var out []modelSelection

	for line := range strings.SplitSeq(strings.TrimSpace(transcript.String()), "\n") {
		if line == "" {
			continue
		}

		var ev struct {
			Kind string         `json:"kind"`
			Data modelSelection `json:"data"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &ev))

		if ev.Kind == modelSelectedKind {
			out = append(out, ev.Data)
		}
	}

	return out
}

// selectionsForPhase filters decoded selections down to one phase label.
func selectionsForPhase(sels []modelSelection, phase string) []modelSelection {
	var out []modelSelection

	for _, s := range sels {
		if s.Phase == phase {
			out = append(out, s)
		}
	}

	return out
}

// coderPriorRegistry has one catalogued coder model whose prior clears every
// bar up to complex, so a coder selection is a real ladder pick rather than
// the capable default.
func coderPriorRegistry() *registry.Registry {
	strong := 0.90
	priors := registry.Priors{
		Models: map[string]registry.PriorEntry{"coder/strong": {Coder: &strong, Reviewer: &strong}},
	}
	catalog := llm.Catalog{
		{ID: "coder/strong", ContextLength: 200000, SupportedParameters: []string{"tools"}, PromptPricePerTok: 1e-6, CompletionPricePerTok: 1e-6},
		{ID: "pinned/model", ContextLength: 200000, SupportedParameters: []string{"tools"}},
	}

	return registry.NewRegistryFromParts(catalog, priors, nil, nil, "default/model")
}

// offCatalogDefaultRegistry gives the operator a capable default the live
// catalog does not carry, and a catalogue with no priors, so every selection
// walks the whole ladder dry and lands on that default.
func offCatalogDefaultRegistry(capable string) *registry.Registry {
	return registry.NewRegistryFromParts(llm.Catalog{
		{ID: "cat/model", ContextLength: 131072, SupportedParameters: []string{"tools"}},
	}, registry.Priors{}, nil, nil, capable)
}

// TestCoderSelectionReachesTheTranscript is the core of this event: a subtask
// coder run must record, on the transcript alone, which model ran, for which
// subtask, at which tier, what that model was worth, and where it came from.
func TestCoderSelectionReachesTheTranscript(t *testing.T) {
	var transcript bytes.Buffer

	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	d := execTestDeps(ops, git, &planLLM{})
	d.Registry = coderPriorRegistry()
	d.Emit = events.NewEmitter(nil, &transcript)

	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "Only", Sizing: seedSizing("simple")}}, 0)

	require.NoError(t, runExecute(context.Background(), o))

	sels := selectionsForPhase(modelSelections(t, &transcript), "coder")
	require.Len(t, sels, 1, "one coder attempt records exactly one selection")

	assert.Equal(t, modelSelection{
		Phase:         "coder",
		Subtask:       "SUB-1",
		Model:         "coder/strong",
		Source:        "auto",
		TierRequested: "simple",
		MetTier:       "simple",
	}, sels[0])
}

// TestCoderSelectionKeepsTheCardLogEntry proves the transcript event is an
// addition: the activity-log line the operator reads on the board is still
// written, unchanged.
func TestCoderSelectionKeepsTheCardLogEntry(t *testing.T) {
	var transcript bytes.Buffer

	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	d := execTestDeps(ops, git, &planLLM{})
	d.Registry = coderPriorRegistry()
	d.Emit = events.NewEmitter(nil, &transcript)

	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "Only", Sizing: seedSizing("simple")}}, 0)

	require.NoError(t, runExecute(context.Background(), o))

	// The line is operator prose that nothing parses, so this pins the two
	// facts it must carry rather than its wording: rewording it is not a
	// behaviour change, deleting it is.
	var logged bool

	for _, l := range ops.logs {
		if strings.Contains(l, "coder/strong") && strings.Contains(l, "bar=simple") {
			logged = true
		}
	}

	assert.True(t, logged,
		"one card-log entry still names the selected model and its bar; logs=%v", ops.logs)
	assert.NotEmpty(t, modelSelections(t, &transcript), "and the transcript event is there too")
}

// TestPinnedCoderReportsPinSource pins the provenance of an operator override:
// the selector never ran, and the transcript must say so.
func TestPinnedCoderReportsPinSource(t *testing.T) {
	var transcript bytes.Buffer

	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	d := execTestDeps(ops, git, &planLLM{})
	d.Registry = coderPriorRegistry()
	d.Emit = events.NewEmitter(nil, &transcript)

	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "Only", Sizing: seedSizing("simple")}}, 0)
	o.tc.ModelCoder = "pinned/model"

	require.NoError(t, runExecute(context.Background(), o))

	sels := selectionsForPhase(modelSelections(t, &transcript), "coder")
	require.Len(t, sels, 1)
	assert.Equal(t, "pinned/model", sels[0].Model)
	assert.Equal(t, "pinned", sels[0].Source)
	assert.Equal(t, "simple", sels[0].TierRequested)
	assert.Empty(t, sels[0].MetTier, "a synthesized pin carries no measured prior, so it clears no bar")
}

// TestFallbackEqualToThePinIsNotReportedAsAPin is the guard against deriving
// the source by comparing the chosen model to the pin string. The operator's
// capable default and an unresolvable pin are the same slug here - exactly the
// collision that made the recorded runs unreadable - and the truth is that the
// pin was rejected and the off-ladder default ran.
//
// The ladder variant of this collision is unconstructible here: in these
// fixtures every candidate the ladder can select is also in the model list, so
// a pin naming it applies and never reaches the selector at all.
func TestFallbackEqualToThePinIsNotReportedAsAPin(t *testing.T) {
	var transcript bytes.Buffer

	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	d := execTestDeps(ops, git, &planLLM{})
	d.Registry = offCatalogDefaultRegistry("fallback/model")
	d.Emit = events.NewEmitter(nil, &transcript)

	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "Only", Sizing: seedSizing("simple")}}, 0)
	o.tc.ModelCoder = "fallback/model"

	require.NoError(t, runExecute(context.Background(), o))

	sels := selectionsForPhase(modelSelections(t, &transcript), "coder")
	require.Len(t, sels, 1)
	assert.Equal(t, "fallback/model", sels[0].Model, "the model that ran is the same slug as the pin")
	assert.Equal(t, "capable-default", sels[0].Source,
		"the source is read off the pick, not inferred from the model name")
}

// TestReviewPanelSelectionsReachTheTranscript records one event per seat, so a
// panel that collapsed onto one model is visible from the transcript.
func TestReviewPanelSelectionsReachTheTranscript(t *testing.T) {
	var transcript bytes.Buffer

	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
	d.Emit = events.NewEmitter(nil, &transcript)
	o := newReviewRun(d, cmclient.TaskContext{}, 0)

	require.Len(t, o.reviewPanel(context.Background(), 1000, false), reviewPanelSize)

	sels := selectionsForPhase(modelSelections(t, &transcript), "review panel")
	require.Len(t, sels, reviewPanelSize, "every seat records its own selection")

	for _, s := range sels {
		assert.Equal(t, "moderate", s.TierRequested, "the panel sizes on the card tier")
		assert.NotEmpty(t, s.Model)
		assert.Empty(t, s.Subtask, "a card-level phase has no subtask")
	}
}

// TestAuthoritativeReviewPanelRecordsItsEscalatedTier proves the requested tier
// on the event is the one actually asked of the selector: one tier above the
// card's and never below complex, critical capped at critical, on the selected
// and the pinned path.
func TestAuthoritativeReviewPanelRecordsItsEscalatedTier(t *testing.T) {
	tests := []struct {
		card string
		want string
	}{
		{"simple", "complex"},
		{"moderate", "complex"},
		{"complex", "critical"},
		{"critical", "critical"},
	}

	for _, tt := range tests {
		for _, pinned := range []bool{false, true} {
			name := tt.card
			if pinned {
				name += "/pinned"
			}

			t.Run(name, func(t *testing.T) {
				var transcript bytes.Buffer

				d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
				d.Emit = events.NewEmitter(nil, &transcript)
				o := newReviewRun(d, cmclient.TaskContext{}, 0)
				o.cardSizing = seedSizing(tt.card)

				if pinned {
					o.tc.ModelReviewer = "pinned/model"
				}

				o.reviewPanel(context.Background(), 1000, true)

				sels := selectionsForPhase(modelSelections(t, &transcript), "review panel")
				require.NotEmpty(t, sels)

				for _, s := range sels {
					assert.Equal(t, tt.want, s.TierRequested)
				}
			})
		}
	}
}

// TestPinnedReviewPanelReachesTheTranscript covers the panel's pin path, which
// returns three synthesized seats without consulting the selector.
func TestPinnedReviewPanelReachesTheTranscript(t *testing.T) {
	var transcript bytes.Buffer

	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
	d.Emit = events.NewEmitter(nil, &transcript)
	o := newReviewRun(d, cmclient.TaskContext{}, 0)
	o.tc.ModelReviewer = "pinned/model"

	o.reviewPanel(context.Background(), 1000, false)

	sels := selectionsForPhase(modelSelections(t, &transcript), "review panel")
	require.Len(t, sels, reviewPanelSize)

	for _, s := range sels {
		assert.Equal(t, "pinned/model", s.Model)
		assert.Equal(t, "pinned", s.Source)
	}
}

// TestFixCoderSelectionReachesTheTranscript covers the fix round, whose tier is
// the synthesizer's rather than the card's.
func TestFixCoderSelectionReachesTheTranscript(t *testing.T) {
	var transcript bytes.Buffer

	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{committed: true}, &planLLM{}, reviewerRegistry())
	d.Emit = events.NewEmitter(nil, &transcript)
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", State: "review"}, 0)

	_, _, err := o.runFixModel(context.Background(), "fix prompt", fixRequest{Round: 1, FixTier: "complex"})
	require.NoError(t, err)

	sels := selectionsForPhase(modelSelections(t, &transcript), "fix coder")
	require.Len(t, sels, 1)
	assert.Equal(t, "complex", sels[0].TierRequested)
	assert.NotEmpty(t, sels[0].Model)
}

// TestSynthesisRowSelectionReachesTheTranscript covers an orchestrator seat's
// record: review synthesis names the orchestrator-row entry that ran, with
// source row.
func TestSynthesisRowSelectionReachesTheTranscript(t *testing.T) {
	var transcript bytes.Buffer

	reg := reviewerRegistry().WithRow(registry.RoleOrchestrator, modelRow("rev/gamma"))
	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reg)
	d.Emit = events.NewEmitter(nil, &transcript)
	o := newReviewRun(d, cmclient.TaskContext{}, 0)

	require.Equal(t, "rev/gamma", o.synthesisModel(context.Background()))

	sels := selectionsForPhase(modelSelections(t, &transcript), "review synthesis")
	require.Len(t, sels, 1)
	assert.Equal(t, "rev/gamma", sels[0].Model, "the transcript names the model that actually ran")
	assert.Equal(t, "row", sels[0].Source)
}

// TestDiscussionPanelSelectionsReachTheTranscript covers the mob session seats.
func TestDiscussionPanelSelectionsReachTheTranscript(t *testing.T) {
	var transcript bytes.Buffer

	o := mobTestRun(&fakeOps{}, MobConfig{Participants: 3, Plan: true, Rounds: 2, BudgetFactor: 0.75}, 2.0)
	o.d.Emit = events.NewEmitter(nil, &transcript)

	_, ok := buildEngineConfig(context.Background(), o,
		mob.Topic{Kind: "plan", Lenses: planLenses[:3], Rounds: 2, Blind: true}, "b")
	require.True(t, ok)

	sels := selectionsForPhase(modelSelections(t, &transcript), "mob plan")
	require.Len(t, sels, 3, "every discussion seat records its own selection")

	for _, s := range sels {
		assert.Equal(t, "complex", s.TierRequested)
	}
}

// TestReviewGateSelectionIsRecordedWhenTheGateModelRuns pairs with the promoted
// case below: a human turn reaches the classification model, so the phase
// records the one selection that ran.
func TestReviewGateSelectionIsRecordedWhenTheGateModelRuns(t *testing.T) {
	var transcript bytes.Buffer

	ops := &fakeOps{}
	inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}
	client := &planLLM{responses: []llm.Response{
		stopResp("No concerns.", 0.001),
		stopResp("No concerns.", 0.001),
		stopResp("No concerns.", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.001),
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001),
	}}

	d := hitlReviewDeps(ops, &fakeGit{}, inbox, client)
	d.Emit = events.NewEmitter(nil, &transcript)
	o := newRun(t.Context(), d, cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))

	sels := selectionsForPhase(modelSelections(t, &transcript), "review gate")
	require.Len(t, sels, 1, "the gate model ran, so its selection is on the transcript")
	assert.NotEmpty(t, sels[0].Model)
}

// TestPromotedReviewGateRecordsNoSelection keeps the phase's event count
// meaningful. A card promoted mid-run closes the inbox, so the gate returns
// without ever classifying a reply and no model runs. An event here would
// count a model into the review-gate distribution that never saw a prompt.
func TestPromotedReviewGateRecordsNoSelection(t *testing.T) {
	var transcript bytes.Buffer

	ops := &fakeOps{}
	// Empty, non-blocking inbox: the first gate Wait reports ErrInboxClosed,
	// exactly what a promote frame produces.
	inbox := &fakeInbox{}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.001),
		stopResp("Fixed.", 0.001),
		stopResp("Correctness: ok now", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.001),
	}}

	d := hitlReviewDeps(ops, &fakeGit{committed: true, lastCommitTarget: "abc123"}, inbox, client)
	d.Emit = events.NewEmitter(nil, &transcript)
	o := newRun(t.Context(), d, cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))

	assert.Empty(t, selectionsForPhase(modelSelections(t, &transcript), "review gate"),
		"no gate classification ran, so no gate model was selected")
}

// TestVerifyProposeSelectionReachesTheTranscript covers one of the three
// selecting sites the brief did not name.
func TestVerifyProposeSelectionReachesTheTranscript(t *testing.T) {
	var transcript bytes.Buffer

	client := &planLLM{responses: []llm.Response{stopResp(`{"command":"cargo test"}`, 0.01)}}
	o := newProposeRun(t, &fakeOps{}, client, t.TempDir())
	o.d.Emit = events.NewEmitter(nil, &transcript)

	_, err := o.proposeVerify(context.Background())
	require.NoError(t, err)

	sels := selectionsForPhase(modelSelections(t, &transcript), "verify propose")
	require.Len(t, sels, 1)
	assert.Equal(t, "simple", sels[0].TierRequested, "the proposal is a cheap read-only step")
	assert.NotEmpty(t, sels[0].Model)
	assert.Empty(t, sels[0].Subtask)
}

// TestEmitOrchestratorModelSelectionProvenance covers the provenance matrix of
// emitOrchestratorModelSelection: a pin that applies, a row entry, the
// exclusion, and the channel default when no row entry is usable. Every case
// asserts the resolved model and the transcript's source.
func TestEmitOrchestratorModelSelectionProvenance(t *testing.T) {
	withRow := reviewerRegistry().WithRow(registry.RoleOrchestrator, modelRow("rev/alpha", "rev/beta"))
	noRow := planTestRegistry()

	tests := []struct {
		name       string
		reg        *registry.Registry
		pinned     string
		payload    string
		exclude    map[string]bool
		wantModel  string
		wantSource string
	}{
		{name: "a pin that applies", reg: withRow, pinned: "pinned/model", payload: "payload/model", wantModel: "pinned/model", wantSource: "pinned"},
		{name: "a pin that does not apply falls to the row", reg: withRow, pinned: "ghost/model", payload: "payload/model", wantModel: "rev/alpha", wantSource: "row"},
		{name: "the first row entry", reg: withRow, payload: "payload/model", wantModel: "rev/alpha", wantSource: "row"},
		{
			name: "an excluded row entry is skipped", reg: withRow, payload: "payload/model",
			exclude: map[string]bool{"rev/alpha": true}, wantModel: "rev/beta", wantSource: "row",
		},
		{name: "no row uses the payload default", reg: noRow, payload: "payload/model", wantModel: "payload/model", wantSource: "capable-default"},
		{name: "no row and no payload uses the serve default", reg: noRow, wantModel: "default/model", wantSource: "capable-default"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var transcript bytes.Buffer

			emit := events.NewEmitter(nil, &transcript)

			model := emitOrchestratorModelSelection(context.Background(), tt.reg, emit, nil,
				tt.pinned, tt.payload, "default/model", tt.exclude, "document")

			assert.Equal(t, tt.wantModel, model, "resolved model")

			sels := selectionsForPhase(modelSelections(t, &transcript), "document")
			require.Len(t, sels, 1, "exactly one model_selected event")

			assert.Equal(t, tt.wantModel, sels[0].Model, "event model")
			assert.Equal(t, tt.wantSource, sels[0].Source, "source")
			assert.Empty(t, sels[0].Subtask, "card-level phase has no subtask")
		})
	}
}

// claudeOrchestratorRegistry is a Claude Code registry whose orchestrator row
// is [opus, sonnet] at effort high.
func claudeOrchestratorRegistry(t *testing.T) *registry.Registry {
	t.Helper()

	reg, faults := registry.FromSelection(&protocol.SelectionContext{
		Rows: &protocol.ModelRows{Orchestrator: protocol.ModelRow{Models: []string{"opus", "sonnet"}, Effort: "high"}},
	}, "haiku", false, true)
	require.Empty(t, faults)

	return reg
}

// done is a finished run whose final reply is out.
func done(out string) execResult {
	return execResult{res: harness.Result{Completed: true, Reason: "done", Output: out}}
}

// TestOrchestratorSeatsRunTheRowWithItsEffort drives every orchestrator seat on
// a Claude Code run whose row is [opus, sonnet] at effort high: each seat runs
// opus, or sonnet once opus is excluded in the run, always at high. A seat that
// resolved without the run's exclusion set or ran without the row's effort
// fails here. A pin takes the row's effort too.
func TestOrchestratorSeatsRunTheRowWithItsEffort(t *testing.T) {
	const (
		approve   = `{"verdict":"approve","feedback":""}`
		splitPlan = `{"card_tier":"simple","subtasks":[` +
			`{"title":"Add the flag","description":"Files: a.go","depends_on":[],"tier":"simple"},` +
			`{"title":"Add tests for the flag","description":"Files: a_test.go","depends_on":[0],"tier":"simple"}]}`
		design      = "## Design\n\nA palette config.\n\nDESIGN_COMPLETE"
		synthesized = `{"approved":true,"summary":"clean","fixes":[]}`
	)

	planDeps := func(ops *fakeOps, inbox *fakeInbox, interactive bool) Deps {
		return Deps{
			Ops: ops, Client: &planLLM{}, Emit: events.NewEmitter(nil, nil),
			ReadTools: tools.NewRegistry(tools.NewReadTool(".")), Human: inbox,
			Cfg: Config{
				Project: "proj", CardID: "CARD-1", PayloadModel: "payload/model", DefaultModel: "default/model",
				MaxTurns: 20, Interactive: interactive,
			},
		}
	}

	seats := []struct {
		name    string
		pin     string
		results []execResult
		// run builds the seat's run from the pinned task context; the test
		// then puts it on the Claude Code row before drive.
		run   func(t *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run
		drive func(t *testing.T, o *run)
		runs  int
	}{
		{
			name:    "brainstorm, planner and plan gate",
			results: []execResult{done(design), done(onePlanJSON), done(approve)},
			run: func(t *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				ops.createdIDs = []string{"SUB-1"}
				tc.Title, tc.Description = "Add a palette", "Add a palette config."

				return newRun(t.Context(), planDeps(ops, &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}, true), tc)
			},
			drive: func(t *testing.T, o *run) { require.NoError(t, runPlanIsolated(t.Context(), o)) },
			runs:  3,
		},
		{
			name:    "diagnose, planner and test-split revision",
			results: []execResult{done("root cause: the flag is unset"), done(splitPlan), done(onePlanJSON)},
			run: func(t *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				ops.createdIDs = []string{"SUB-1"}
				tc.Title, tc.Type, tc.Description = "Fix the crash on startup", "bug", "The worker crashes on start."

				return newRun(t.Context(), planDeps(ops, nil, false), tc)
			},
			drive: func(t *testing.T, o *run) { require.NoError(t, runPlanIsolated(t.Context(), o)) },
			runs:  3,
		},
		{
			name:    "review gate",
			results: []execResult{done(approve)},
			run: func(t *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				tc.State = "review"
				inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}
				o := newRun(t.Context(), hitlReviewDeps(ops, &fakeGit{}, inbox, &planLLM{}), tc)
				// A failed verify goes straight to the gate with no synthesis.
				o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
				o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
					return verifyexec.Outcome{ExitCode: 1, Output: "FAIL"}
				}

				return o
			},
			drive: func(t *testing.T, o *run) { require.NoError(t, runReview(t.Context(), o)) },
			runs:  1,
		},
		{
			name:    "review synthesis",
			results: []execResult{done(synthesized)},
			run: func(t *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				return newReviewRun(reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, nil), tc, 0)
			},
			drive: func(t *testing.T, o *run) {
				_, err := o.synthesize(t.Context(), "Correctness: fine", 1, false)
				require.NoError(t, err)
			},
			runs: 1,
		},
		{
			name: "mob moderator",
			run: func(_ *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				o := mobTestRun(ops, MobConfig{}, 0)
				o.tc.ModelOrchestrator = tc.ModelOrchestrator

				return o
			},
			drive: func(t *testing.T, o *run) {
				_, _, _, err := o.mobModeratorRunner(&seatDebugSink{w: io.Discard}, "mob_moderator")(t.Context(), "decide")
				require.NoError(t, err)
			},
			runs: 1,
		},
		{
			name:    "document",
			results: []execResult{done("No docs needed.")},
			run: func(_ *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				return newDocumentRun(documentTestDeps(ops, &fakeGit{}, &planLLM{}), tc, 0)
			},
			drive: func(t *testing.T, o *run) { require.NoError(t, runDocument(t.Context(), o)) },
			runs:  1,
		},
		{
			name:    "PR body",
			results: []execResult{done("## What\nDid the work.\n")},
			run: func(_ *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				o := newIntegrateRun(integrateTestDeps(ops, &fakeGit{}, &fakePR{}, &planLLM{}), tc, 0)
				o.lastVerify = verifyResult{Status: verifyPassed}
				o.verify = &verifyPlan{Argv: []string{"x"}, Display: "x", Source: verifySourceDetected}

				return o
			},
			drive: func(t *testing.T, o *run) {
				_, err := o.writePRBody(t.Context())
				require.NoError(t, err)
			},
			runs: 1,
		},
		{
			name:    "Copilot triage",
			results: []execResult{done(`{"findings":[]}`)},
			run: func(_ *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				gateTC := copilotGateContext("T", "b")
				gateTC.ModelOrchestrator = tc.ModelOrchestrator

				return prGateRun(ops, &fakeGates{}, &fakeGit{committed: true}, &planLLM{}, gateTC, 0)
			},
			drive: func(t *testing.T, o *run) {
				_, _ = o.triageCopilot(t.Context(), &gatesState{}, reviewOnHead("LGTM", swallowedErrorComment), []ReviewComment{swallowedErrorComment})
			},
			runs: 1,
		},
		{
			name:    "a pinned document model",
			pin:     "fable",
			results: []execResult{done("No docs needed.")},
			run: func(_ *testing.T, ops *fakeOps, tc cmclient.TaskContext) *run {
				return newDocumentRun(documentTestDeps(ops, &fakeGit{}, &planLLM{}), tc, 0)
			},
			drive: func(t *testing.T, o *run) { require.NoError(t, runDocument(t.Context(), o)) },
			runs:  1,
		},
	}

	exclusions := []struct {
		name, pinName string
		excluded      map[string]bool
		want          string
	}{
		{"runs the first entry", "runs the pin", map[string]bool{}, "opus"},
		{"skips an excluded entry", "runs the pin over an excluded entry", map[string]bool{"opus": true}, "sonnet"},
	}

	for _, seat := range seats {
		for _, ex := range exclusions {
			name, want := ex.name, ex.want
			if seat.pin != "" {
				name, want = ex.pinName, seat.pin
			}

			t.Run(seat.name+" "+name, func(t *testing.T) {
				rec := &recordingExec{results: slices.Clone(seat.results)}
				o := seat.run(t, &fakeOps{}, cmclient.TaskContext{Title: "T", Description: "b", ModelOrchestrator: seat.pin})
				o.d.Registry = claudeOrchestratorRegistry(t)
				o.d.Executor = rec
				o.d.Cfg.ClaudeCode = true
				o.excluded = maps.Clone(ex.excluded)

				seat.drive(t, o)

				require.Len(t, rec.runs, seat.runs)

				for i, r := range rec.runs {
					assert.Equal(t, want, r.Config.Model, "run %d", i)
					assert.Equal(t, "high", r.Effort, "run %d", i)
				}
			})
		}
	}
}
