package orchestrator

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-agent/internal/verifyexec"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/llm"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWarnUnresolvablePinOncePerPinType proves each pin type notes once per run
// and that no type's guard suppresses another's: every other type warns first,
// then the type under test must still note exactly once, however often it warns.
func TestWarnUnresolvablePinOncePerPinType(t *testing.T) {
	pins := map[string]string{
		"orchestrator": "pinned/orchestrator",
		"coder":        "pinned/coder",
		"reviewer":     "pinned/reviewer",
	}

	for pinType, pin := range pins {
		t.Run(pinType, func(t *testing.T) {
			ops := &fakeOps{}
			o := newExecRun(execTestDeps(ops, &fakeGit{}, &planLLM{}), nil, 5)
			ctx := t.Context()

			for other, otherPin := range pins {
				if other != pinType {
					o.warnUnresolvablePin(ctx, other, otherPin, "")
				}
			}

			for range 3 {
				o.warnUnresolvablePin(ctx, pinType, pin, "")
			}

			assert.Equal(t, 1, ops.loggedCount(pin), "logs=%v", ops.logs)
			assert.Len(t, ops.logs, len(pins), "one note per pin type; logs=%v", ops.logs)
		})
	}
}

// claudePinRegistry is a Claude Code registry with nothing listed: pins on
// Claude Code apply by form, not membership.
func claudePinRegistry(t *testing.T) *registry.Registry {
	t.Helper()

	reg, faults := registry.FromSelection(nil, "claude-opus-5-5", false, true)
	require.Empty(t, faults)

	return reg
}

func TestClaudeCodePins(t *testing.T) {
	reg := claudePinRegistry(t)

	coder := func(tc *cmclient.TaskContext) *string { return &tc.ModelCoder }
	reviewer := func(tc *cmclient.TaskContext) *string { return &tc.ModelReviewer }
	orchestrator := func(tc *cmclient.TaskContext) *string { return &tc.ModelOrchestrator }

	tests := []struct {
		name   string
		pin    func(tc *cmclient.TaskContext) *string
		in     string
		want   string
		logged string
	}{
		{"mapped coder", coder, "anthropic/claude-opus-5.5", "claude-opus-5-5", ""},
		{"typed reviewer kept without membership", reviewer, "claude-sonnet-5-5", "claude-sonnet-5-5", ""},
		{"unlisted coder kept without membership", coder, "anthropic/claude-haiku-5.5", "claude-haiku-5-5", ""},
		{"alias orchestrator", orchestrator, "opus", "opus", ""},
		{"alias coder", coder, "fable", "fable", ""},
		{"foreign orchestrator", orchestrator, "openai/gpt-6", "", "openai/gpt-6"},
		{"invalid form reviewer", reviewer, "claude-Opus-5", "", "claude-Opus-5"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			o := mobTestRun(ops, MobConfig{}, 0)
			o.d.Registry = reg
			o.d.Cfg.ClaudeCode = true
			*tt.pin(&o.tc) = tt.in

			o.claudeCodePins(t.Context())

			assert.Equal(t, tt.want, *tt.pin(&o.tc))

			if tt.logged == "" {
				assert.Empty(t, ops.logs)

				return
			}

			require.Len(t, ops.logs, 1)
			assert.Contains(t, ops.logs[0], tt.logged)
		})
	}
}

func TestNewRunMapsPinsOnlyInClaudeCodeMode(t *testing.T) {
	tc := cmclient.TaskContext{ModelCoder: "anthropic/claude-opus-5.5", ModelReviewer: "openai/gpt-6"}

	t.Run("claude code", func(t *testing.T) {
		ops := &fakeOps{}
		d := execTestDeps(ops, &fakeGit{}, &planLLM{})
		d.Registry = claudePinRegistry(t)
		d.Cfg.ClaudeCode = true

		o := newRun(t.Context(), d, tc)
		assert.Equal(t, "claude-opus-5-5", o.tc.ModelCoder)
		assert.Empty(t, o.tc.ModelReviewer)
		assert.True(t, ops.loggedContains("openai/gpt-6"), "the cleared pin gets a card note; logs=%v", ops.logs)
	})

	t.Run("endpoint", func(t *testing.T) {
		ops := &fakeOps{}
		d := execTestDeps(ops, &fakeGit{}, &planLLM{})
		d.Registry = claudePinRegistry(t)

		o := newRun(t.Context(), d, tc)
		assert.Equal(t, tc.ModelCoder, o.tc.ModelCoder)
		assert.Equal(t, tc.ModelReviewer, o.tc.ModelReviewer)
		assert.False(t, ops.loggedContains("openai/gpt-6"), "logs=%v", ops.logs)
	})
}

// TestEndpointOrchestratorPinAcrossSeats drives three orchestrator seats of one
// endpoint run: a pin that applies runs on all of them, and one that does not
// gets a single card note for the run while every seat falls back.
func TestEndpointOrchestratorPinAcrossSeats(t *testing.T) {
	listed := []protocol.ModelInfo{{Slug: "vendor/pinned"}, {Slug: "payload/model"}}

	tests := []struct {
		name      string
		models    []protocol.ModelInfo
		pin       string
		wantModel string
		wantNotes int
	}{
		{"a listed pin runs", listed, "vendor/pinned", "vendor/pinned", 0},
		{"a pin absent from a non-empty list is skipped", []protocol.ModelInfo{{Slug: "payload/model"}}, "vendor/pinned", "payload/model", 1},
		{"an empty list lets a gateway slug through", nil, "deepseek/x", "deepseek/x", 0},
		{"an empty list lets an anthropic slug through", nil, "anthropic/claude-opus-5.5", "anthropic/claude-opus-5.5", 0},
		{"an empty list skips a bare alias", nil, "opus", "payload/model", 1},
		{"an empty list skips a bare Claude Code id", nil, "claude-opus-5-5", "payload/model", 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg, faults := registry.FromSelection(&protocol.SelectionContext{Models: tt.models}, "payload/model", false, false)
			require.Empty(t, faults)

			ops := &fakeOps{}
			o := newReviewRun(reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reg),
				cmclient.TaskContext{ModelOrchestrator: tt.pin}, 0)
			ctx := t.Context()

			got := []string{
				o.emitOrchestratorModel(ctx, "document"),
				o.synthesisModel(ctx),
				o.emitOrchestratorModel(ctx, "integrate"),
			}

			assert.Equal(t, []string{tt.wantModel, tt.wantModel, tt.wantModel}, got)
			assert.Equal(t, tt.wantNotes, ops.loggedCount(tt.pin), "logs=%v", ops.logs)
		})
	}
}

// TestOrchestratorPinNotePerSeat drives each orchestrator seat as the first
// resolution of a fresh endpoint run, so a seat that dropped the run's warn
// would leave a pin that does not apply with no card note at all.
func TestOrchestratorPinNotePerSeat(t *testing.T) {
	const pin = "vendor/ghost" // absent from every fixture's model list

	tc := cmclient.TaskContext{Title: "T", Description: "b", ModelOrchestrator: pin}

	seats := []struct {
		name  string
		drive func(t *testing.T, ops *fakeOps)
	}{
		{"document", func(t *testing.T, ops *fakeOps) {
			d := documentTestDeps(ops, &fakeGit{}, &planLLM{responses: []llm.Response{stopResp("No docs needed.", 0.01)}})
			require.NoError(t, runDocument(t.Context(), newDocumentRun(d, tc, 0)))
		}},
		{"PR body", func(t *testing.T, ops *fakeOps) {
			d := integrateTestDeps(ops, &fakeGit{}, &fakePR{}, &planLLM{responses: []llm.Response{stopResp("## What\nDid the work.\n", 0.01)}})
			o := newIntegrateRun(d, tc, 0)
			o.lastVerify = verifyResult{Status: verifyPassed}
			o.verify = &verifyPlan{Argv: []string{"x"}, Display: "x", Source: verifySourceDetected}

			_, err := o.writePRBody(t.Context())
			require.NoError(t, err)
		}},
		{"Copilot triage", func(t *testing.T, ops *fakeOps) {
			gateTC := copilotGateContext("T", "b")
			gateTC.ModelOrchestrator = pin
			o := prGateRun(ops, &fakeGates{}, &fakeGit{committed: true}, &planLLM{responses: emptyReplies()}, gateTC, 0)

			_, _ = o.triageCopilot(t.Context(), &gatesState{}, reviewOnHead("LGTM", swallowedErrorComment), []ReviewComment{swallowedErrorComment})
		}},
		{"plan decision", func(t *testing.T, ops *fakeOps) {
			ops.createdIDs = []string{"SUB-1", "SUB-2"}
			d := planTestDeps(ops, &planLLM{responses: []llm.Response{stopResp(goodPlanJSON, 0.01)}})
			require.NoError(t, runPlanIsolated(t.Context(), newRun(t.Context(), d, tc)))
		}},
		{"review gate", func(t *testing.T, ops *fakeOps) {
			// A failed verify goes straight to the gate with no synthesis, so the
			// gate is the run's first orchestrator seat.
			inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}
			client := &planLLM{responses: []llm.Response{stopResp(`{"verdict":"approve","feedback":""}`, 0.001)}}
			reviewTC := tc
			reviewTC.State = "review"
			o := newRun(t.Context(), hitlReviewDeps(ops, &fakeGit{}, inbox, client), reviewTC)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				return verifyexec.Outcome{ExitCode: 1, Output: "FAIL"}
			}

			require.NoError(t, runReview(t.Context(), o))
			require.Len(t, client.tasks, 1, "only the gate classification ran")
		}},
		{"review synthesis", func(t *testing.T, ops *fakeOps) {
			o := newReviewRun(reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry()), tc, 0)
			o.synthesisModel(t.Context())
		}},
		{"mob moderator", func(t *testing.T, ops *fakeOps) {
			o := mobTestRun(ops, MobConfig{}, 0)
			o.tc.ModelOrchestrator = pin

			_, _, _, _ = o.mobModeratorRunner(&seatDebugSink{w: io.Discard}, "mob_moderator")(t.Context(), "decide")
		}},
	}

	for _, seat := range seats {
		t.Run(seat.name, func(t *testing.T) {
			ops := &fakeOps{}
			seat.drive(t, ops)

			assert.Equal(t, 1, ops.loggedCount(pin), "logs=%v", ops.logs)
		})
	}
}
