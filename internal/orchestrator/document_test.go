package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
	"github.com/mhersson/contextmatrix-harness/llm"
	"github.com/mhersson/contextmatrix-harness/tools"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errLLM is an llm.LLM whose every call fails, simulating a transport error.
// harness.Run surfaces this as (res, err) with Reason "error"; runModel returns
// it unchanged, so runDocument sees a non-nil model error.
type errLLM struct{ err error }

func (e *errLLM) Send(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, e.err
}

func (e *errLLM) SendStream(context.Context, llm.Request, func(llm.Delta)) (llm.Response, error) {
	return llm.Response{}, e.err
}

// documentTestDeps builds Deps wired for the document phase: scripted ops + git,
// a stop-response orchestrator LLM, and BOTH tool registries non-nil (runModel
// passes WriteTools to harness.Run, which calls reg.Schemas()).
func documentTestDeps(ops *fakeOps, git *fakeGit, client llm.LLM) Deps {
	return Deps{
		Ops:        ops,
		Git:        git,
		Client:     client,
		Executor:   harnessExec{},
		Emit:       events.NewEmitter(nil, nil),
		Registry:   planTestRegistry(),
		WriteTools: testWriteTools(),
		ReadTools:  tools.NewRegistry(tools.NewReadTool(".")),
		Cfg: Config{
			Project:      "proj",
			CardID:       "CARD-1",
			Branch:       "cm/card-1",
			BaseBranch:   "main",
			PayloadModel: "payload/model",
			DefaultModel: "default/model",
			// Comfortably above wrapUpTurns (5): this single-turn fixture must
			// finish before the one-shot nudge fires, or it becomes the captured
			// "last user message" instead of the real prompt.
			MaxTurns: 20,
		},
	}
}

// newDocumentRun builds a run with the ledger ceiling set (maxCost == 0 disables it).
func newDocumentRun(d Deps, tc cmclient.TaskContext, maxCost float64) *run {
	d.Cfg.MaxCardCost = maxCost

	return newRun(context.Background(), d, tc)
}

func TestDocumentNoOpWhenNoDocsNeeded(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false} // agent wrote nothing -> clean tree
	llmFake := &planLLM{responses: []llm.Response{stopResp("No external documentation is needed for this internal refactor.", 0.01)}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "Refactor internals", Description: "body"}
	o := newDocumentRun(d, tc, 0)

	require.NoError(t, runDocument(context.Background(), o))

	// CommitWithMessage may be probed, but a clean tree (committed=false) -> NO push.
	assert.Empty(t, git.pushBranches, "no push when nothing was committed; git=%v", git.recorded())
	assert.True(t, ops.loggedContains("no external docs needed"), "no-op outcome logged; logs=%v", ops.logs)
}

func TestDocumentWritesAndPushesDocs(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true} // agent wrote docs -> dirty tree
	llmFake := &planLLM{responses: []llm.Response{
		finishResp("docs(api): document health endpoint", 0.03),
	}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "Add health endpoint", Description: "body"}
	o := newDocumentRun(d, tc, 0)

	require.NoError(t, runDocument(context.Background(), o))

	require.NotEmpty(t, git.commitMsgs)
	assert.Equal(t, "docs(api): document health endpoint", git.commitMsgs[len(git.commitMsgs)-1],
		"commit message resolved from the finish call")
	require.NotEmpty(t, git.pushBranches, "doc commit must be pushed")
	assert.Equal(t, "cm/card-1", git.pushBranches[len(git.pushBranches)-1])
}

func TestDocumentCommitMessageFallback(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	llmFake := &planLLM{responses: []llm.Response{stopResp("Wrote docs but omitted the commit line.", 0.02)}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "Docs", Description: "body"}
	o := newDocumentRun(d, tc, 0)

	require.NoError(t, runDocument(context.Background(), o))

	require.NotEmpty(t, git.commitMsgs)
	assert.Equal(t, "docs: update documentation", git.commitMsgs[len(git.commitMsgs)-1],
		"missing commit message falls back to the canonical docs message")
	require.NotEmpty(t, git.pushBranches)
}

func TestDocumentBudgetGate(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	llmFake := &planLLM{}
	d := documentTestDeps(ops, git, llmFake)

	// Already over budget: the gate must park before any model call.
	tc := cmclient.TaskContext{Title: "Over budget", Description: "body", ReportedCostUSD: 2.0}
	o := newDocumentRun(d, tc, 1.0)

	err := runDocument(context.Background(), o)
	require.Error(t, err)

	var be *BudgetExceededError
	require.ErrorAs(t, err, &be, "budget park is the one error document propagates")

	assert.Empty(t, llmFake.tasks, "model never called once parked")
	assert.Empty(t, git.commitMsgs, "no commit after a budget park")
	assert.Empty(t, git.pushBranches, "no push after a budget park")
}

func TestDocumentBestEffortOnModelError(t *testing.T) {
	t.Run("transport error returns nil, no commit, no push", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{committed: true} // would commit if reached; the model-error path must not reach it
		d := documentTestDeps(ops, git, &errLLM{err: errors.New("connection reset")})

		tc := cmclient.TaskContext{Title: "T", Description: "body"}
		o := newDocumentRun(d, tc, 0)

		require.NoError(t, runDocument(context.Background(), o), "a model error never fails the run")

		assert.Empty(t, git.commitMsgs, "no commit attempted after a model error")
		assert.Empty(t, git.pushBranches, "no push after a model error")
		assert.True(t, ops.loggedContains("model run failed"), "model failure logged; logs=%v", ops.logs)
	})

	t.Run("context limit is caught, not parked", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{committed: true}
		// A tool-call reply at PromptTokens >= int(0.85*131072) trips context_limit
		// on payload/model, which runModel surfaces as *ContextLimitError. document
		// MUST catch it (return nil) - propagating would make execute() park an
		// otherwise-good run.
		const tripAt = 111411 // int(0.85 * 131072)

		resp := llm.Response{
			ToolCalls: []llm.ToolCall{{
				ID:       "read-1",
				Type:     "function",
				Function: llm.FunctionCall{Name: "read", Arguments: `{"path":"no-such-file.txt"}`},
			}},
			FinishReason: "tool_calls",
			Usage:        llm.Usage{PromptTokens: tripAt, Cost: 0.01},
		}
		d := documentTestDeps(ops, git, &planLLM{responses: []llm.Response{resp}})

		tc := cmclient.TaskContext{Title: "T", Description: "body"}
		o := newDocumentRun(d, tc, 0)

		// NoError proves the *ContextLimitError did not propagate.
		require.NoError(t, runDocument(context.Background(), o), "a doc-phase context limit is best-effort, never a park")
		assert.Empty(t, git.commitMsgs, "no commit after a context-limit model error")
		assert.Empty(t, git.pushBranches, "no push after a context-limit model error")
	})

	t.Run("final reply cut at the hard stop commits no docs", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{committed: true}

		const tripAt = 111411 // int(0.85 * 131072)

		resp := llm.Response{Content: "Wrote half the docs", FinishReason: "length", Usage: llm.Usage{PromptTokens: tripAt, Cost: 0.01}}
		d := documentTestDeps(ops, git, &planLLM{responses: []llm.Response{resp}})

		o := newDocumentRun(d, cmclient.TaskContext{Title: "T", Description: "body"}, 0)

		require.NoError(t, runDocument(context.Background(), o), "a truncated doc reply is best-effort, never a park")
		assert.Empty(t, git.commitMsgs, "no docs committed from a truncated reply")
		assert.Empty(t, git.pushBranches, "no push after a truncated reply")
		assert.Equal(t, []string{"HEAD"}, git.hardResetRefs, "the run's edits are discarded")
	})
}

func TestDocumentBestEffortOnCommitFailure(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{commitErr: errors.New("index locked")}
	llmFake := &planLLM{responses: []llm.Response{finishResp("docs: x", 0.02)}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "T", Description: "body"}
	o := newDocumentRun(d, tc, 0)

	require.NoError(t, runDocument(context.Background(), o), "a commit failure never fails the run")
	assert.Empty(t, git.pushBranches, "no push when the commit failed")
	assert.True(t, ops.loggedContains("committing docs failed"), "commit failure logged; logs=%v", ops.logs)
}

// TestDocumentFailureDiscardsTheRunsEdits: a document run that fails after the
// agent wrote files must not leave them behind for a later review fixup to
// sweep in, or for integrate's rebase to refuse as a dirty tree. Tracked edits
// are reset; of the untracked files, only those absent before the run are
// removed - a file the run did not create is never deleted.
func TestDocumentFailureDiscardsTheRunsEdits(t *testing.T) {
	before := []string{"stray.bin"}
	after := []string{"docs/guide/setup.md", "docs/new.md", "stray.bin"}

	tests := []struct {
		name   string
		client llm.LLM
		git    *fakeGit
	}{
		{
			name:   "model error",
			client: &errLLM{err: errors.New("connection reset")},
			git:    &fakeGit{committed: true, untrackedFiles: [][]string{before, after}},
		},
		{
			name:   "commit error",
			client: &planLLM{responses: []llm.Response{finishResp("docs: x", 0.02)}},
			git:    &fakeGit{commitErr: errors.New("index locked"), untrackedFiles: [][]string{before, after}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			d := documentTestDeps(ops, tt.git, tt.client)
			o := newDocumentRun(d, cmclient.TaskContext{Title: "T", Description: "body"}, 0)

			require.NoError(t, runDocument(context.Background(), o), "a failed document run never fails the run")

			assert.Equal(t, []string{"HEAD"}, tt.git.hardResetRefs, "tracked edits are reset to HEAD")
			// A failed commit leaves stray.bin staged; only an index reset
			// ahead of the hard reset keeps the hard reset from deleting it.
			tt.git.assertOrder(t, "MixedReset:HEAD", "HardReset:HEAD")
			assert.Equal(t, [][]string{{"docs/guide/setup.md", "docs/new.md"}}, tt.git.removedFiles,
				"only the files the run created are removed")
			assert.Empty(t, tt.git.pushBranches)
		})
	}
}

// TestDocumentFailureKeepsTrackedEditsWhenTheIndexCannotBeReset: a hard reset
// over an index that still holds staged files deletes any of them HEAD does
// not hold, whoever created them, so when the index reset fails the tracked
// edits are kept. What is removed follows the listing: after a model error the
// file the run created is still untracked and goes; after a failed commit it
// is staged like every other untracked file, so it and the index are kept.
func TestDocumentFailureKeepsTrackedEditsWhenTheIndexCannotBeReset(t *testing.T) {
	before := []string{"stray.bin"}

	tests := []struct {
		name    string
		client  llm.LLM
		git     *fakeGit
		removed [][]string
	}{
		{
			name:   "model error",
			client: &errLLM{err: errors.New("connection reset")},
			git: &fakeGit{
				mixedResetErr:  errors.New("index locked"),
				untrackedFiles: [][]string{before, {"docs/new.md", "stray.bin"}},
			},
			removed: [][]string{{"docs/new.md"}},
		},
		{
			name:   "commit error",
			client: &planLLM{responses: []llm.Response{finishResp("docs: x", 0.02)}},
			git: &fakeGit{
				commitErr:      errors.New("pre-commit hook failed"),
				mixedResetErr:  errors.New("index locked"),
				untrackedFiles: [][]string{before, {}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := documentTestDeps(&fakeOps{}, tt.git, tt.client)
			o := newDocumentRun(d, cmclient.TaskContext{Title: "T", Description: "body"}, 0)

			require.NoError(t, runDocument(context.Background(), o))

			assert.Empty(t, tt.git.hardResetRefs, "no hard reset over a staged index")
			assert.Equal(t, tt.removed, tt.git.removedFiles)
		})
	}
}

// TestDocumentFailureKeepsUntrackedFilesWhenThePreRunListingFailed: without
// the pre-run listing nothing proves which untracked files the run created,
// so none is deleted; the tracked edits are still reset.
func TestDocumentFailureKeepsUntrackedFilesWhenThePreRunListingFailed(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		untrackedErrs:  []error{errors.New("status failed")},
		untrackedFiles: [][]string{nil, {"docs/new.md"}},
	}
	d := documentTestDeps(ops, git, &errLLM{err: errors.New("connection reset")})
	o := newDocumentRun(d, cmclient.TaskContext{Title: "T", Description: "body"}, 0)

	require.NoError(t, runDocument(context.Background(), o))

	assert.Equal(t, []string{"HEAD"}, git.hardResetRefs, "tracked edits are still reset")
	assert.Empty(t, git.removedFiles, "no untracked file is deleted without proof the run created it")
}

func TestDocumentBestEffortOnPushFailure(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, pushErr: errors.New("remote rejected")}
	llmFake := &planLLM{responses: []llm.Response{finishResp("docs: update", 0.02)}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "T", Description: "body"}
	o := newDocumentRun(d, tc, 0)

	require.NoError(t, runDocument(context.Background(), o), "phase invariant: a push failure never fails the run")

	require.NotEmpty(t, git.pushBranches, "push was attempted")
	assert.True(t, ops.loggedContains("pushing docs failed"), "push failure logged; logs=%v", ops.logs)
}

func TestDocumentReportsUsage(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	llmFake := &planLLM{responses: []llm.Response{finishResp("docs: x", 0.05)}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "T", Description: "body"}
	o := newDocumentRun(d, tc, 0)

	require.NoError(t, runDocument(context.Background(), o))
	assert.GreaterOrEqual(t, indexOfCall(ops.recorded(), "ReportUsage:CARD-1"), 0,
		"doc-phase usage reported; calls=%v", ops.recorded())
}

func TestDocumentPromptContent(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false}
	llmFake := &planLLM{responses: []llm.Response{stopResp("No docs needed.", 0.01)}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "Add the health endpoint", Description: "body"}
	o := newDocumentRun(d, tc, 0)
	o.subtasks = []subtaskRef{{ID: "SUB-1", Title: "Wire the route"}}

	require.NoError(t, runDocument(context.Background(), o))

	require.Len(t, llmFake.tasks, 1, "exactly one document model call")
	task := llmFake.tasks[0]
	assert.Contains(t, task, "Add the health endpoint", "prompt carries the card title")
	assert.Contains(t, task, "Wire the route", "prompt carries the plan overview")
	assert.Contains(t, strings.ToLower(task), "no external documentation is needed", "prompt carries the conservative gate")

	require.Len(t, llmFake.models, 1)
	assert.Equal(t, "payload/model", llmFake.models[0], "document runs on the resolved orchestrator model")

	assert.Contains(t, git.diffBases, "main", "branch diff requested against the base; bases=%v", git.diffBases)
}

func TestDocumentPromptOmitsRecordedHistory(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false}
	llmFake := &planLLM{responses: []llm.Response{stopResp("No external documentation is needed.", 0.01)}}
	d := documentTestDeps(ops, git, llmFake)

	tc := cmclient.TaskContext{Title: "Add a config flag", Description: grownDescription}
	o := newDocumentRun(d, tc, 0)

	require.NoError(t, runDocument(context.Background(), o))

	require.NotEmpty(t, llmFake.tasks)
	assert.Contains(t, llmFake.tasks[0], "Add a config flag to toggle the feature.")
	assert.NotContains(t, llmFake.tasks[0], "naming could improve")
	assert.NotContains(t, llmFake.tasks[0], "1. SUBTASK: Add the flag")
}

// TestDocumentModelSelectionEmitted tests that runDocument emits a
// model_selected event for the "document" phase, covering the row, pin,
// payload-default and serve-default provenance cases as thin smoke coverage.
// The full provenance matrix is covered by
// TestEmitOrchestratorModelSelectionProvenance in modelselect_test.go.
func TestDocumentModelSelectionEmitted(t *testing.T) {
	tests := []struct {
		name       string
		row        protocol.ModelRow
		pin        string
		payload    string
		fallback   string
		wantModel  string
		wantSource string
	}{
		{
			name:       "an orchestrator row entry",
			row:        modelRow("rev/beta"),
			payload:    "payload/model",
			fallback:   "default/model",
			wantModel:  "rev/beta",
			wantSource: "row",
		},
		{
			name:       "payload default (no pin)",
			pin:        "",
			payload:    "payload/model",
			fallback:   "default/model",
			wantModel:  "payload/model",
			wantSource: "capable-default",
		},
		{
			name:       "serve default (no pin, no payload)",
			pin:        "",
			payload:    "",
			fallback:   "default/model",
			wantModel:  "default/model",
			wantSource: "capable-default",
		},
		{
			name:       "a pin that applies",
			pin:        "pinned/model",
			payload:    "payload/model",
			fallback:   "default/model",
			wantModel:  "pinned/model",
			wantSource: "pinned",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var transcript bytes.Buffer

			ops := &fakeOps{}
			git := &fakeGit{committed: false}
			llmFake := &planLLM{responses: []llm.Response{stopResp("No docs needed.", 0.01)}}

			d := documentTestDeps(ops, git, llmFake)
			d.Emit = events.NewEmitter(nil, &transcript)
			d.Cfg.PayloadModel = tt.payload
			d.Cfg.DefaultModel = tt.fallback
			d.Registry = reviewerRegistry().WithRow(registry.RoleOrchestrator, tt.row)

			tc := cmclient.TaskContext{Title: "T", Description: "body", ModelOrchestrator: tt.pin}
			o := newDocumentRun(d, tc, 0)

			require.NoError(t, runDocument(context.Background(), o))

			sels := selectionsForPhase(modelSelections(t, &transcript), "document")
			require.Len(t, sels, 1, "exactly one model_selected event for the document phase")

			assert.Equal(t, tt.wantModel, sels[0].Model, "resolved model")
			assert.Equal(t, []string{tt.wantModel}, llmFake.models, "the phase ran on the recorded model")
			assert.Equal(t, tt.wantSource, sels[0].Source, "source")
			assert.Empty(t, sels[0].Subtask, "card-level phase has no subtask")
		})
	}
}
