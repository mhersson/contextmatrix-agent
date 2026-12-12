package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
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

// fakePR is a scripted PRCreator. It records the args of each Create call and
// returns the configured URL/error.
type fakePR struct {
	mu sync.Mutex

	url string
	err error

	calls []prCall
}

type prCall struct {
	title string
	body  string
	base  string
	head  string
}

func (p *fakePR) Create(_ context.Context, title, body, base, head string) (string, error) {
	p.mu.Lock()
	p.calls = append(p.calls, prCall{title: title, body: body, base: base, head: head})
	p.mu.Unlock()

	return p.url, p.err
}

// integrateTestDeps builds Deps wired for the integrate phase: scripted ops +
// git + PR creator, a stop-response orchestrator LLM, read tools, and the plan
// test registry.
func integrateTestDeps(ops *fakeOps, git *fakeGit, pr PRCreator, client llm.LLM) Deps {
	return Deps{
		Ops:        ops,
		Git:        git,
		PR:         pr,
		Client:     client,
		Executor:   harnessExec{},
		Emit:       events.NewEmitter(nil, nil),
		Registry:   planTestRegistry(),
		WriteTools: tools.NewRegistry(tools.NewReadTool(".")),
		ReadTools:  tools.NewRegistry(tools.NewReadTool(".")),
		Cfg: Config{
			Project:      "proj",
			CardID:       "CARD-1",
			Branch:       "cm/card-1",
			BaseBranch:   "main",
			PayloadModel: "payload/model",
			DefaultModel: "default/model",
			MaxTurns:     5,
		},
	}
}

// newIntegrateRun builds a run with the parent task context and ledger cap set.
func newIntegrateRun(d Deps, tc cmclient.TaskContext, maxCost float64) *run {
	d.Cfg.MaxCardCost = maxCost

	return newRun(context.Background(), d, tc)
}

func TestIntegrateHappyPath(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{remoteTip: "deadbeef"}
	pr := &fakePR{}
	d := integrateTestDeps(ops, git, pr, &planLLM{})

	tc := cmclient.TaskContext{Title: "Parent card", Description: "body", CreatePR: false}
	o := newIntegrateRun(d, tc, 0)

	require.NoError(t, runIntegrate(context.Background(), o))

	// Pins the full git sequence, including RemoteTip recorded BEFORE the rebase.
	git.assertOrder(t, "Fetch:main", "RemoteTip:cm/card-1", "RebaseAutosquash:origin/main", "ForcePushWithLease:cm/card-1")

	// Lease push (tip known) and report push. The done transition belongs to the
	// pr_gates phase (see TestPRGates_PassThroughWhenNoFlags).
	calls := ops.recorded()
	require.GreaterOrEqual(t, indexOfCall(calls, "ReportPush:CARD-1"), 0, "ReportPush recorded; calls=%v", calls)

	// Parent done via transition in pr_gates, NOT CompleteTask.
	assert.Equal(t, -1, indexOfCall(calls, "CompleteTask:CARD-1"), "parent must reach done via transition, not CompleteTask")

	// No PR when CreatePR is false.
	assert.Empty(t, pr.calls, "no PR when CreatePR is false")
}

func TestIntegrateConflictFallback(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		remoteTip:      "deadbeef",
		rebaseErr:      ErrRebaseConflict,
		mergeBaseValue: "ba5eba5e",
		committed:      true,
	}
	pr := &fakePR{}
	d := integrateTestDeps(ops, git, pr, &planLLM{})

	tc := cmclient.TaskContext{Title: "Add the thing", Description: "body"}
	o := newIntegrateRun(d, tc, 0)

	require.NoError(t, runIntegrate(context.Background(), o))

	gc := git.recorded()
	// Conflict fallback: merge-base -> soft reset to it -> single squashed commit.
	require.GreaterOrEqual(t, indexOfCall(gc, "MergeBase"), 0, "merge-base looked up; git=%v", gc)
	require.GreaterOrEqual(t, indexOfCall(gc, "SoftReset:ba5eba5e"), 0, "soft reset to merge-base; git=%v", gc)
	require.GreaterOrEqual(t, indexOfCall(gc, "CommitWithMessage"), 0, "squashed commit; git=%v", gc)
	assert.Less(t, indexOfCall(gc, "SoftReset:ba5eba5e"), indexOfCall(gc, "CommitWithMessage"),
		"soft reset must precede the squashed commit")

	// Never auto-resolves: exactly one rebase attempt, no second rebase.
	assert.Equal(t, 1, countCalls(gc, "RebaseAutosquash:origin/main"), "exactly one rebase attempt; git=%v", gc)

	// The squashed commit message is the conventional message derived from the title.
	require.NotEmpty(t, git.commitMsgs)
	assert.Equal(t, "feat: add the thing", git.commitMsgs[0])

	// Still lease-pushes (tip known) after the squash.
	assert.GreaterOrEqual(t, indexOfCall(gc, "ForcePushWithLease:cm/card-1"), 0, "lease push after squash; git=%v", gc)

	// Conflict deferral logged.
	calls := ops.recorded()

	var logged bool

	for _, c := range calls {
		if strings.HasPrefix(c, "AddLog:") && strings.Contains(c, "conflict") {
			logged = true
		}
	}

	assert.True(t, logged, "conflict deferral must be logged; calls=%v", calls)
}

func TestIntegratePRCreation(t *testing.T) {
	t.Run("CreatePR true: orchestrator-written body, pr_url reported", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{remoteTip: "deadbeef"}
		pr := &fakePR{url: "https://example.test/pr/7"}
		llmFake := &planLLM{responses: []llm.Response{
			stopResp("## What\nDid the thing\n## Why\nBecause", 0.03),
		}}
		d := integrateTestDeps(ops, git, pr, llmFake)

		tc := cmclient.TaskContext{Title: "Add the thing", Description: "body", CreatePR: true}
		o := newIntegrateRun(d, tc, 0)
		o.subtasks = []subtaskRef{{ID: "SUB-1", Title: "First step"}, {ID: "SUB-2", Title: "Second step"}}

		require.NoError(t, runIntegrate(context.Background(), o))

		// The PR-body model was invoked once.
		require.Len(t, llmFake.tasks, 1, "exactly one PR-body LLM call")

		// PR created with the orchestrator-written body.
		require.Len(t, pr.calls, 1)
		assert.Equal(t, "Add the thing", pr.calls[0].title)
		assert.Equal(t, "main", pr.calls[0].base)
		assert.Equal(t, "cm/card-1", pr.calls[0].head)
		assert.Contains(t, pr.calls[0].body, "Did the thing", "PR body is the orchestrator-written text")

		// pr_url flows into ReportPush.
		require.NotEmpty(t, ops.reportPushURLs)
		assert.Equal(t, "https://example.test/pr/7", ops.reportPushURLs[0])

		// The PR-body spend was reported.
		assert.GreaterOrEqual(t, indexOfCall(ops.recorded(), "ReportUsage:CARD-1"), 0)
	})

	t.Run("CreatePR false: no PR, no PR-body LLM call", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{remoteTip: "deadbeef"}
		pr := &fakePR{}
		llmFake := &planLLM{}
		d := integrateTestDeps(ops, git, pr, llmFake)

		tc := cmclient.TaskContext{Title: "No PR card", CreatePR: false}
		o := newIntegrateRun(d, tc, 0)

		require.NoError(t, runIntegrate(context.Background(), o))

		assert.Empty(t, pr.calls, "no PR when CreatePR is false")
		assert.Empty(t, llmFake.tasks, "no PR-body LLM call when CreatePR is false")

		// ReportPush still happens, with an empty pr_url.
		require.NotEmpty(t, ops.reportPushURLs)
		assert.Empty(t, ops.reportPushURLs[0])
	})

	t.Run("PR creation failure: push succeeded, log and continue without PR", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{remoteTip: "deadbeef"}
		pr := &fakePR{err: errFakePR}
		llmFake := &planLLM{responses: []llm.Response{stopResp("body", 0.01)}}
		d := integrateTestDeps(ops, git, pr, llmFake)

		tc := cmclient.TaskContext{Title: "PR fails", CreatePR: true}
		o := newIntegrateRun(d, tc, 0)

		// PR failure does NOT fail the run - the push already landed.
		require.NoError(t, runIntegrate(context.Background(), o))

		calls := ops.recorded()
		require.GreaterOrEqual(t, indexOfCall(calls, "ReportPush:CARD-1"), 0, "integrate finishes despite PR failure")

		// Reported push carries no URL (PR failed).
		require.NotEmpty(t, ops.reportPushURLs)
		assert.Empty(t, ops.reportPushURLs[0])
	})
}

func TestIntegrateBudgetGate(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{remoteTip: "deadbeef"}
	pr := &fakePR{url: "https://example.test/pr/1"}
	llmFake := &planLLM{responses: []llm.Response{stopResp("body", 0.01)}}
	d := integrateTestDeps(ops, git, pr, llmFake)

	// Already over budget: the PR-body model call must be gated.
	tc := cmclient.TaskContext{Title: "Over budget", CreatePR: true, ReportedCostUSD: 2.0}
	o := newIntegrateRun(d, tc, 1.0)

	err := runIntegrate(context.Background(), o)
	require.Error(t, err)

	var be *BudgetExceededError
	require.ErrorAs(t, err, &be)

	// No PR-body call, no PR, after a budget park.
	assert.Empty(t, llmFake.tasks, "no PR-body call once parked")
	assert.Empty(t, pr.calls)

	// The park happens before the push is reported or the parent transitions.
	calls := ops.recorded()
	assert.Equal(t, -1, indexOfCall(calls, "ReportPush:CARD-1"), "no ReportPush after a budget park; calls=%v", calls)
	assert.Equal(t, -1, indexOfCall(calls, "TransitionCard:done"), "no transition to done after a budget park; calls=%v", calls)
}

// TestIntegrateSurfacesAUsageLimit: a PR-body run refused by a recorded usage
// limit parks the run on the limit instead of reading as a PR failure.
func TestIntegrateSurfacesAUsageLimit(t *testing.T) {
	ops := &fakeOps{}
	pr := &fakePR{url: "https://example.test/pr/1"}
	llmFake := &planLLM{responses: []llm.Response{stopResp("body", 0.01)}}
	d := integrateTestDeps(ops, &fakeGit{remoteTip: "deadbeef"}, pr, llmFake)

	o := newIntegrateRun(d, cmclient.TaskContext{Title: "Limited", CreatePR: true}, 0)
	o.usageLimit.Store(&UsageLimitError{Window: "seven_day"})

	err := runIntegrate(context.Background(), o)

	_, ok := errors.AsType[*UsageLimitError](err)
	require.True(t, ok, "err=%v", err)
	assert.Empty(t, llmFake.tasks)
	assert.Empty(t, pr.calls)
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "ReportPush:CARD-1"), "calls=%v", ops.recorded())
}

func TestIntegrateIdempotentResume(t *testing.T) {
	ops := &fakeOps{}
	// Resume after a prior successful push: the remote tip is non-empty, so the
	// lease path is taken - the lease push is still issued (a no-op server-side
	// when the remote already matches) and the flow completes.
	git := &fakeGit{remoteTip: "samehash"}
	pr := &fakePR{}
	d := integrateTestDeps(ops, git, pr, &planLLM{})

	tc := cmclient.TaskContext{Title: "Resume", CreatePR: false}
	o := newIntegrateRun(d, tc, 0)

	require.NoError(t, runIntegrate(context.Background(), o))

	gc := git.recorded()
	assert.GreaterOrEqual(t, indexOfCall(gc, "ForcePushWithLease:cm/card-1"), 0,
		"lease push still issued even when the remote already matches; git=%v", gc)
	assert.GreaterOrEqual(t, indexOfCall(ops.recorded(), "ReportPush:CARD-1"), 0)
}

func TestIntegrateNoRemoteBranch(t *testing.T) {
	ops := &fakeOps{}
	// No remote branch yet: RemoteTip returns "" -> plain guarded Push.
	git := &fakeGit{remoteTip: ""}
	pr := &fakePR{}
	d := integrateTestDeps(ops, git, pr, &planLLM{})

	tc := cmclient.TaskContext{Title: "First push", CreatePR: false}
	o := newIntegrateRun(d, tc, 0)

	require.NoError(t, runIntegrate(context.Background(), o))

	gc := git.recorded()
	assert.GreaterOrEqual(t, indexOfCall(gc, "Push:cm/card-1"), 0, "plain push when no remote tip; git=%v", gc)
	assert.Equal(t, -1, indexOfCall(gc, "ForcePushWithLease:cm/card-1"), "no lease push when no remote tip; git=%v", gc)
	assert.GreaterOrEqual(t, indexOfCall(ops.recorded(), "ReportPush:CARD-1"), 0)
}

// TestIntegrate_NoLongerTransitionsToDone: the done transition moved to the
// pr_gates phase, which holds a gated card in review until its gates pass.
// Integrate must stop after reporting the push.
func TestIntegrate_NoLongerTransitionsToDone(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{remoteTip: "deadbeef"}
	pr := &fakePR{url: "https://example.test/pr/3"}
	llmFake := &planLLM{responses: []llm.Response{stopResp("## What\nDid it", 0.01)}}
	d := integrateTestDeps(ops, git, pr, llmFake)

	tc := cmclient.TaskContext{Title: "Gated card", CreatePR: true}
	o := newIntegrateRun(d, tc, 0)

	require.NoError(t, runIntegrate(context.Background(), o))

	calls := ops.recorded()
	require.GreaterOrEqual(t, indexOfCall(calls, "ReportPush:CARD-1"), 0, "integrate still reports the push; calls=%v", calls)
	assert.Equal(t, -1, indexOfCall(calls, "TransitionCard:done"),
		"the done transition belongs to pr_gates, not integrate; calls=%v", calls)

	assert.Equal(t, "https://example.test/pr/3", o.prURL,
		"integrate records the PR URL for the pr_gates phase")
}

// TestWritePRBodyAppendsVerificationTrailer proves the verify trailer is added
// BY CODE: a model body that never mentions verification still ends with the
// honest verification line for each verify status.
func TestWritePRBodyAppendsVerificationTrailer(t *testing.T) {
	cases := []struct {
		name string
		vres verifyResult
		plan verifyPlan
		want string
	}{
		{"passed", verifyResult{Status: verifyPassed}, verifyPlan{Argv: []string{"x"}, Display: "go test ./...", Source: verifySourceDetected}, "PASSED - `go test ./...` (detected)"},
		{"failed", verifyResult{Status: verifyFailed}, verifyPlan{Argv: []string{"x"}, Display: "cargo test", Source: verifySourceDeclared}, "FAILED - `cargo test` (declared)"},
		{"skipped", verifyResult{Status: verifySkipped, Note: "tool missing"}, verifyPlan{}, "NOT VERIFIED - tool missing"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := &fakeOps{}
			client := &planLLM{responses: []llm.Response{stopResp("## What\nDid the work.\n", 0.01)}}
			d := integrateTestDeps(ops, &fakeGit{}, &fakePR{}, client)
			o := newIntegrateRun(d, cmclient.TaskContext{Title: "T", Description: "b"}, 0)
			o.lastVerify = tc.vres
			o.verify = &tc.plan

			body, err := o.writePRBody(context.Background())
			require.NoError(t, err)
			assert.Contains(t, body, "## What", "the model-written body is preserved")
			assert.NotContains(t, client.tasks[0], "**Verification:**", "the model was not asked to write the trailer")
			assert.Contains(t, body, "**Verification:** "+tc.want, "the trailer is appended by code")
		})
	}
}

// TestOpenPRKeepsBodyWhenModelRepliesEmpty: an empty PR-body reply (which the
// harness fails with ErrEmptyResponse after its retries) must not fail a
// finished run; the PR is still opened with the code-appended verification line.
func TestOpenPRKeepsBodyWhenModelRepliesEmpty(t *testing.T) {
	pr := &fakePR{url: "https://example.test/pr/9"}
	empty := llm.Response{FinishReason: "stop"}
	client := &planLLM{responses: []llm.Response{empty, empty, empty, empty}}
	d := integrateTestDeps(&fakeOps{}, &fakeGit{}, pr, client)
	o := newIntegrateRun(d, cmclient.TaskContext{Title: "T", Description: "b", CreatePR: true}, 0)
	o.lastVerify = verifyResult{Status: verifyPassed}
	o.verify = &verifyPlan{Argv: []string{"x"}, Display: "go test ./...", Source: verifySourceDetected}

	url, err := o.openPR(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "https://example.test/pr/9", url)

	require.Len(t, pr.calls, 1)
	assert.Contains(t, pr.calls[0].body, "**Verification:** PASSED - `go test ./...` (detected)")
}

// TestWritePRBodyModelSelectionEmitted tests that writePRBody emits a
// model_selected event for the "integrate" phase, covering the row, pin,
// payload-default and serve-default provenance cases as thin smoke coverage.
// The full provenance matrix is covered by
// TestEmitOrchestratorModelSelectionProvenance in modelselect_test.go.
func TestWritePRBodyModelSelectionEmitted(t *testing.T) {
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
			client := &planLLM{responses: []llm.Response{stopResp("## What\nDid the work.\n", 0.01)}}
			d := integrateTestDeps(ops, &fakeGit{}, &fakePR{}, client)
			d.Emit = events.NewEmitter(nil, &transcript)
			d.Cfg.PayloadModel = tt.payload
			d.Cfg.DefaultModel = tt.fallback
			d.Registry = reviewerRegistry().WithRow(registry.RoleOrchestrator, tt.row)

			o := newIntegrateRun(d, cmclient.TaskContext{
				Title: "T", Description: "b", ModelOrchestrator: tt.pin,
			}, 0)
			o.lastVerify = verifyResult{Status: verifyPassed}
			o.verify = &verifyPlan{Argv: []string{"x"}, Display: "go test ./...", Source: verifySourceDetected}

			_, err := o.writePRBody(context.Background())
			require.NoError(t, err)

			sels := selectionsForPhase(modelSelections(t, &transcript), "integrate")
			require.Len(t, sels, 1, "exactly one model_selected event for the integrate phase")

			assert.Equal(t, tt.wantModel, sels[0].Model, "resolved model")
			assert.Equal(t, []string{tt.wantModel}, client.models, "the phase ran on the recorded model")
			assert.Equal(t, tt.wantSource, sels[0].Source, "source")
			assert.Empty(t, sels[0].Subtask, "card-level phase has no subtask")
		})
	}
}

func TestReviewOutcomeVerifyCaveat(t *testing.T) {
	o := &run{}

	o.lastVerify = verifyResult{Status: verifySkipped}
	assert.Contains(t, o.reviewOutcome(), "was not verified", "an unverified, summary-less run must not read as verified")

	o.lastVerify = verifyResult{Status: verifyPassed}
	assert.Equal(t, "(review approved; no summary recorded)", o.reviewOutcome())

	o.reviewSummary = "clean"
	assert.Equal(t, "clean", o.reviewOutcome())
}

func TestDonePhase(t *testing.T) {
	// rejectLogAfterRelease mirrors CM's add_log claim gate: the completion note
	// must be written while the claim is still held or the board never gets it.
	ops := &fakeOps{rejectLogAfterRelease: true}
	d := Deps{Ops: ops, Cfg: Config{CardID: "CARD-1"}}
	tc := cmclient.TaskContext{Title: "All done"}
	o := newRun(t.Context(), d, tc)

	require.NoError(t, runDone(context.Background(), o))

	calls := ops.recorded()

	relIdx := indexOfCall(calls, "ReleaseCard:CARD-1")
	require.GreaterOrEqual(t, relIdx, 0, "claim released; calls=%v", calls)

	logIdx := indexOfCallPrefix(calls, "AddLog:run complete:")
	require.GreaterOrEqual(t, logIdx, 0, "a completion summary is logged; calls=%v", calls)

	assert.Less(t, logIdx, relIdx,
		"the completion note must be logged BEFORE the claim is released; calls=%v", calls)
	assert.True(t, ops.loggedContains("verify: NOT VERIFIED"),
		"the completion note must reach the board, not be rejected as unclaimed; logs=%v", ops.logs)
}

// TestRunDoneToleratesReleaseError: runDone must not fail the run when
// ReleaseCard returns ErrCardNotClaimed (already released by another path) or a
// transient error - in both cases it should warn and continue, leaving the
// completion log entry still written.
func TestRunDoneToleratesReleaseError(t *testing.T) {
	t.Run("ErrCardNotClaimed is swallowed silently", func(t *testing.T) {
		ops := &fakeOps{releaseCardErr: cmclient.ErrCardNotClaimed}
		d := Deps{Ops: ops, Cfg: Config{CardID: "CARD-1"}}
		tc := cmclient.TaskContext{Title: "All done"}
		o := newRun(t.Context(), d, tc)

		err := runDone(context.Background(), o)
		require.NoError(t, err, "ErrCardNotClaimed must not fail runDone")

		calls := ops.recorded()
		require.GreaterOrEqual(t, indexOfCall(calls, "ReleaseCard:CARD-1"), 0)

		var logged bool

		for _, c := range calls {
			if strings.HasPrefix(c, "AddLog:") {
				logged = true
			}
		}

		assert.True(t, logged, "completion log written even when release returns ErrCardNotClaimed")
	})

	t.Run("transient error is warned and swallowed", func(t *testing.T) {
		ops := &fakeOps{releaseCardErr: errors.New("network timeout")}
		d := Deps{Ops: ops, Cfg: Config{CardID: "CARD-1"}}
		tc := cmclient.TaskContext{Title: "All done"}
		o := newRun(t.Context(), d, tc)

		err := runDone(context.Background(), o)
		require.NoError(t, err, "transient release error must not fail runDone")

		calls := ops.recorded()
		require.GreaterOrEqual(t, indexOfCall(calls, "ReleaseCard:CARD-1"), 0)

		var logged bool

		for _, c := range calls {
			if strings.HasPrefix(c, "AddLog:") {
				logged = true
			}
		}

		assert.True(t, logged, "completion log written even when release returns a transient error")
	})
}

// ctxHonoringOps wraps fakeOps so ReleaseCard and AddLog fail on a canceled
// context, the way the real cmclient does (each issues an HTTP call that
// respects ctx). It proves runDone's cleanup survives a canceled run context -
// the exact race where end_session/EOF cancels runCtx as the FSM reaches done.
type ctxHonoringOps struct{ *fakeOps }

func (o ctxHonoringOps) ReleaseCard(ctx context.Context, cardID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	return o.fakeOps.ReleaseCard(ctx, cardID)
}

func (o ctxHonoringOps) AddLog(ctx context.Context, cardID, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	return o.fakeOps.AddLog(ctx, cardID, message)
}

// TestRunDoneReleasesUnderCanceledContext: the done phase runs as the FSM winds
// up, exactly when end_session/EOF may have canceled the run context. runDone
// must still release the parent claim and write the completion log - it shields
// both with context.WithoutCancel, so a dead run context does not drop them.
func TestRunDoneReleasesUnderCanceledContext(t *testing.T) {
	ops := &fakeOps{}
	d := Deps{Ops: ctxHonoringOps{ops}, Cfg: Config{CardID: "CARD-1"}}
	tc := cmclient.TaskContext{Title: "All done"}
	o := newRun(t.Context(), d, tc)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the run context is already dead when done runs

	require.NoError(t, runDone(ctx, o), "runDone stays best-effort")

	calls := ops.recorded()
	assert.GreaterOrEqual(t, indexOfCall(calls, "ReleaseCard:CARD-1"), 0,
		"claim released despite the canceled run context; calls=%v", calls)

	var logged bool

	for _, c := range calls {
		if strings.HasPrefix(c, "AddLog:") {
			logged = true
		}
	}

	assert.True(t, logged, "completion log written despite the canceled run context; calls=%v", calls)
}

func TestSquashMessage(t *testing.T) {
	assert.Equal(t, "feat: add the thing", squashMessage("Add the Thing"))
	assert.Equal(t, "feat: untitled", squashMessage("  "))
}

// errFakePR scripts a PRCreator failure.
var errFakePR = errors.New("pr creation failed")

func TestPRBodyPromptOmitsRecordedHistory(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{remoteTip: "deadbeef"}
	pr := &fakePR{url: "https://example.test/pr/8"}
	llmFake := &planLLM{responses: []llm.Response{stopResp("## What\nAdded the flag", 0.03)}}
	d := integrateTestDeps(ops, git, pr, llmFake)

	tc := cmclient.TaskContext{Title: "Add a config flag", Description: grownDescription, CreatePR: true}
	o := newIntegrateRun(d, tc, 0)
	o.subtasks = []subtaskRef{{ID: "SUB-1", Title: "First step"}}

	require.NoError(t, runIntegrate(context.Background(), o))

	require.NotEmpty(t, llmFake.tasks)
	assert.Contains(t, llmFake.tasks[0], "Add a config flag to toggle the feature.")
	assert.NotContains(t, llmFake.tasks[0], "naming could improve")
	assert.NotContains(t, llmFake.tasks[0], "1. SUBTASK: Add the flag")
}

func TestIntegratePRBodyDesignChoice(t *testing.T) {
	const choice = "Chose the cache over the queue: the queue adds a worker."

	build := func(t *testing.T, mutate func(o *run)) string {
		t.Helper()

		pr := &fakePR{url: "https://example.test/pr/9"}
		llmFake := &planLLM{responses: []llm.Response{stopResp("Model body", 0.01)}}
		d := integrateTestDeps(&fakeOps{}, &fakeGit{remoteTip: "deadbeef"}, pr, llmFake)
		o := newIntegrateRun(d, cmclient.TaskContext{Title: "T", Description: "body", CreatePR: true}, 0)
		mutate(o)

		require.NoError(t, runIntegrate(context.Background(), o))
		require.Len(t, pr.calls, 1)

		return pr.calls[0].body
	}

	subs := []subtaskRef{{ID: "S-1", Title: "Step", Sizing: seedSizing("simple")}}

	t.Run("planned choice reaches the PR body before the trailer", func(t *testing.T) {
		body := build(t, func(o *run) {
			o.subtasks = subs
			o.body = "## Plan\n\n" + formatPlan(choice, subs)
		})

		assert.Contains(t, body, choice)
		assert.Less(t, strings.Index(body, "Model body"), strings.Index(body, choice))
		assert.Less(t, strings.Index(body, choice), strings.Index(body, "**Verification:**"))
	})

	t.Run("resume entering at integrate keeps the choice", func(t *testing.T) {
		body := build(t, func(o *run) {
			o.body = "## Plan\n\n### Design choice\n\n" + choice + "\n\n### 1. S-1 - Step\n_Bar: simple_"
		})

		assert.Contains(t, body, choice)
	})

	t.Run("no choice leaves the body as today", func(t *testing.T) {
		body := build(t, func(o *run) {
			o.subtasks = subs
			o.body = "## Plan\n\n" + formatPlan("", subs)
		})

		assert.True(t, strings.HasPrefix(body, "Model body\n\n---\n**Verification:** "), body)
	})
}
