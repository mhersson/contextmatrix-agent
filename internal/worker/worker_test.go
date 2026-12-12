package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/config"
	"github.com/mhersson/contextmatrix-agent/internal/modelexec"
	"github.com/mhersson/contextmatrix-agent/internal/orchestrator"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-backendkit/frames"
	"github.com/mhersson/contextmatrix-harness/events"
	"github.com/mhersson/contextmatrix-harness/llm"
	"github.com/mhersson/contextmatrix-harness/tools"
	protocol "github.com/mhersson/contextmatrix-protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- scripted LLM (in-package; mirrors the harness fakeLLM) ----------------

// scriptedLLM returns canned responses in order; after they run out it returns
// an empty no-tool-call response (the loop treats that as a natural stop).
type scriptedLLM struct {
	mu        sync.Mutex
	responses []llm.Response
	err       error // when set, every call returns this error
	preDelay  time.Duration
	i         int
}

func (s *scriptedLLM) Send(ctx context.Context, _ llm.Request) (llm.Response, error) {
	return s.next(ctx)
}

func (s *scriptedLLM) SendStream(ctx context.Context, _ llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return s.next(ctx)
}

func (s *scriptedLLM) next(ctx context.Context) (llm.Response, error) {
	if s.preDelay > 0 {
		select {
		case <-time.After(s.preDelay):
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}

	if s.err != nil {
		return llm.Response{}, s.err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.i >= len(s.responses) {
		return llm.Response{FinishReason: "stop"}, nil
	}

	r := s.responses[s.i]
	s.i++

	return r, nil
}

// calls reports how many responses have been served, under the same lock that
// guards the write in next() so -race stays clean if the read is ever reordered
// relative to Run's return.
func (s *scriptedLLM) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.i
}

// --- fake CardOps recorder -------------------------------------------------

type opCall struct {
	op   string
	args []any
}

// fakeOps records every CardOps call in order under a mutex (the heartbeat
// goroutine calls concurrently). GetTaskContext returns a canned context.
type fakeOps struct {
	mu                       sync.Mutex
	calls                    []opCall
	tcx                      cmclient.TaskContext
	lastGetTaskContextImages bool             // captured from GetTaskContext's includeImages arg
	transitionCardErr        map[string]error // keyed by target state; returned by TransitionCard when set
	// refusedFrom refuses a move to the keyed target state while the card
	// sits in one of the mapped states, as a board without that edge does.
	refusedFrom map[string][]string
	tcxErr      error // returned by GetTaskContext when set
}

func newFakeOps() *fakeOps {
	return &fakeOps{tcx: cmclient.TaskContext{
		Title:       "Add the widget",
		Description: "Implement the widget as described.",
		State:       "in_progress",
	}}
}

func (f *fakeOps) record(op string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, opCall{op: op, args: args})
}

func (f *fakeOps) ops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.op
	}

	return out
}

func (f *fakeOps) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0

	for _, c := range f.calls {
		if c.op == op {
			n++
		}
	}

	return n
}

// argsOf returns the args of the first recorded call matching op, or nil if
// op was never called.
func (f *fakeOps) argsOf(op string) []any {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range f.calls {
		if c.op == op {
			return c.args
		}
	}

	return nil
}

// allArgsOf returns the args of every recorded call matching op, in order.
func (f *fakeOps) allArgsOf(op string) [][]any {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out [][]any

	for _, c := range f.calls {
		if c.op == op {
			out = append(out, c.args)
		}
	}

	return out
}

// logMessages returns every AddLog message in order.
func (f *fakeOps) logMessages() []string {
	var out []string
	for _, args := range f.allArgsOf("AddLog") {
		out = append(out, args[1].(string))
	}

	return out
}

// state returns the fake's current card state.
func (f *fakeOps) state() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.tcx.State
}

func (f *fakeOps) ClaimCard(_ context.Context, cardID string) error {
	f.record("ClaimCard", cardID)

	// CM auto-transitions todo to in_progress on claim.
	f.mu.Lock()
	if f.tcx.State == "todo" {
		f.tcx.State = "in_progress"
	}
	f.mu.Unlock()

	return nil
}

func (f *fakeOps) GetTaskContext(_ context.Context, cardID string, includeImages bool) (cmclient.TaskContext, error) {
	f.record("GetTaskContext", cardID)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.lastGetTaskContextImages = includeImages

	return f.tcx, f.tcxErr
}

func (f *fakeOps) Heartbeat(_ context.Context, cardID string) error {
	f.record("Heartbeat", cardID)

	return nil
}

func (f *fakeOps) ReportUsage(_ context.Context, cardID string, u cmclient.UsageReport) (float64, error) {
	f.record("ReportUsage", cardID, u.Model, u.PromptTokens, u.CompletionTokens, u.ActualCostUSD)

	return 0, nil
}

func (f *fakeOps) ReportPush(_ context.Context, cardID, branch, prURL string) error {
	f.record("ReportPush", cardID, branch, prURL)

	return nil
}

func (f *fakeOps) ReportParked(_ context.Context, cardID, reason, window string, resetsAt time.Time) error {
	f.record("ReportParked", cardID, reason, window, resetsAt)

	return nil
}

func (f *fakeOps) CompleteTask(_ context.Context, cardID, summary string) error {
	f.record("CompleteTask", cardID, summary)

	return nil
}

func (f *fakeOps) ReleaseCard(_ context.Context, cardID string) error {
	f.record("ReleaseCard", cardID)

	return nil
}

func (f *fakeOps) TransitionCard(_ context.Context, cardID, state string) error {
	f.record("TransitionCard", cardID, state)

	if f.transitionCardErr != nil {
		if err, ok := f.transitionCardErr[state]; ok {
			return err
		}
	}

	// A successful transition updates the canned state.
	f.mu.Lock()
	defer f.mu.Unlock()

	if slices.Contains(f.refusedFrom[state], f.tcx.State) {
		return fmt.Errorf("call transition_card: cannot transition from %s to %s", f.tcx.State, state)
	}

	f.tcx.State = state

	return nil
}

func (f *fakeOps) RecordSkillEngaged(_ context.Context, cardID, skillName string) error {
	f.record("RecordSkillEngaged", cardID, skillName)

	return nil
}

func (f *fakeOps) CreateCard(_ context.Context, project, parent, title, _ string, dependsOn []string) (string, error) {
	f.record("CreateCard", project, parent, title, dependsOn)

	return "", nil
}

func (f *fakeOps) CreateTopLevelCard(_ context.Context, project, title, _ string, dependsOn []string) (string, error) {
	f.record("CreateTopLevelCard", project, title, dependsOn)

	return "", nil
}

func (f *fakeOps) SetPhase(_ context.Context, cardID, phase string) error {
	f.record("SetPhase", cardID, phase)

	return nil
}

func (f *fakeOps) UpdateCardBody(_ context.Context, cardID, _ string) error {
	f.record("UpdateCardBody", cardID)

	return nil
}

func (f *fakeOps) SetAutonomous(_ context.Context, cardID string, autonomous bool) error {
	f.record("SetAutonomous", cardID, autonomous)

	return nil
}

func (f *fakeOps) StartReview(_ context.Context, cardID string) error {
	f.record("StartReview", cardID)

	f.mu.Lock()
	f.tcx.State = "review"
	f.mu.Unlock()

	return nil
}

func (f *fakeOps) IncrementReviewAttempts(_ context.Context, cardID string) (int, error) {
	f.record("IncrementReviewAttempts", cardID)

	return f.count("IncrementReviewAttempts"), nil
}

func (f *fakeOps) SubtaskStates(_ context.Context, project, parentID string) ([]cmclient.SubtaskState, error) {
	f.record("SubtaskStates", project, parentID)

	return nil, nil
}

func (f *fakeOps) AddLog(_ context.Context, cardID, message string) error {
	f.record("AddLog", cardID, message)

	return nil
}

func (f *fakeOps) BlacklistModel(_ context.Context, cardID, model, reason string) error {
	f.record("BlacklistModel", cardID, model, reason)

	return nil
}

var _ CardOps = (*fakeOps)(nil)

// --- helpers ---------------------------------------------------------------

// baseSpec returns a RunSpec wired for a local file:// remote with no tokens.
func baseSpec(t *testing.T, remote, workspaceParent string) RunSpec {
	t.Helper()

	return RunSpec{
		CardID:       "CMX-001",
		Project:      "demo",
		RepoURL:      remote,
		BaseBranch:   "main",
		DefaultModel: "default/model",
		Workspace:    workspaceParent,
		MaxTurns:     10,
		// A trivial always-pass declared command makes the verify gate deterministic
		// in the full-FSM tests: resolution stops at the declared tier, so no model
		// proposal fires and the scripted response sequences stay exact.
		Verify: &protocol.VerifyConfig{Command: "true"},
	}
}

// remoteHasBranch reports whether the bare remote has the given branch.
func remoteHasBranch(t *testing.T, remote, branch string) bool {
	t.Helper()

	cmd := exec.Command("git", "branch", "--list", branch)
	cmd.Dir = remote
	cmd.Env = gitEnv()

	out, err := cmd.CombinedOutput()
	require.NoError(t, err)

	return strings.Contains(string(out), branch)
}

// remoteCardBranches lists the card branches on the bare remote by exact name.
func remoteCardBranches(t *testing.T, remote string) []string {
	t.Helper()

	cmd := exec.Command("git", "for-each-ref", "--format=%(refname:short)", "refs/heads/cm/")
	cmd.Dir = remote
	cmd.Env = gitEnv()

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "for-each-ref: %s", out)

	return strings.Fields(string(out))
}

// TestRunStalledCardRecoversDirectInProgress: a run whose GetTaskContext returns
// State=="stalled" recovers via TransitionCard(cardID,"in_progress"), then
// re-fetches context and proceeds into the FSM with state=="in_progress".
func TestRunStalledCardRecoversDirectInProgress(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()
	ops.tcx.State = "stalled"

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		_ = d

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	// Call order: ClaimCard, GetTaskContext (sees stalled), TransitionCard("in_progress"),
	// GetTaskContext (re-fetch), then the usual FSM path (no extra calls).
	calls := ops.ops()
	require.GreaterOrEqual(t, len(calls), 4)
	assert.Equal(t, "ClaimCard", calls[0])
	assert.Equal(t, "GetTaskContext", calls[1])
	assert.Equal(t, "TransitionCard", calls[2])
	assert.Equal(t, "GetTaskContext", calls[3])

	// Confirm that only one TransitionCard was called, targeting "in_progress".
	assert.Equal(t, [][]any{{"CMX-001", "in_progress"}}, ops.allArgsOf("TransitionCard"))
	// Verify the second GetTaskContext was called (the re-fetch).
	assert.Equal(t, 2, ops.count("GetTaskContext"))
	// Behavior anchor: the card ended in_progress.
	assert.Equal(t, "in_progress", ops.state())
}

// TestRunStalledCardFallbackOnRejectedInProgress: direct TransitionCard to
// "in_progress" is rejected (error contains "cannot transition from"), so
// the fallback transitions to "todo" and re-claims, then re-fetches context.
func TestRunStalledCardFallbackOnRejectedInProgress(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()
	ops.tcx.State = "stalled"
	// Exact wire text for a board with transitions stalled: [todo] - pins
	// isTransitionRejected against the real %q-quoted server format.
	ops.transitionCardErr = map[string]error{
		"in_progress": fmt.Errorf(`call transition_card: transition card CMX-001 to in_progress: validate transition: cannot transition from "stalled" to "in_progress"; valid targets: [todo]`),
	}

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	// Call order: ClaimCard, GetTaskContext, TransitionCard("in_progress") [fails],
	// TransitionCard("todo"), ClaimCard, GetTaskContext.
	calls := ops.ops()
	require.GreaterOrEqual(t, len(calls), 6)
	assert.Equal(t, "ClaimCard", calls[0])
	assert.Equal(t, "GetTaskContext", calls[1])
	assert.Equal(t, "TransitionCard", calls[2])
	assert.Equal(t, "TransitionCard", calls[3])
	assert.Equal(t, "ClaimCard", calls[4])
	assert.Equal(t, "GetTaskContext", calls[5])
	// No trailing transition needed: claim_card auto-transitions todo to in_progress.
	assert.Equal(t, [][]any{{"CMX-001", "in_progress"}, {"CMX-001", "todo"}}, ops.allArgsOf("TransitionCard"))
	assert.Equal(t, 2, ops.count("ClaimCard"))
	assert.Equal(t, 2, ops.count("GetTaskContext"))
	// Behavior anchor: the fallback ended with the card in_progress.
	assert.Equal(t, "in_progress", ops.state())
}

// TestRunStalledCardBothTransitionsFailDegrades: both the direct in_progress
// transition AND the todo+reclaim fallback fail. The run logs a warning and
// continues - it does NOT return an error for the recovery step itself. The
// FSM runs with whatever tcx.State was last fetched (still "stalled").
func TestRunStalledCardBothTransitionsFailDegrades(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()
	ops.tcx.State = "stalled"
	// Both transitions rejected, exact wire text for a board with
	// transitions stalled: [] (legal config - the key only has to exist).
	ops.transitionCardErr = map[string]error{
		"in_progress": fmt.Errorf(`call transition_card: transition card CMX-001 to in_progress: validate transition: cannot transition from "stalled" to "in_progress"; valid targets: []`),
		"todo":        fmt.Errorf(`call transition_card: transition card CMX-001 to todo: validate transition: cannot transition from "stalled" to "todo"; valid targets: []`),
	}

	var fsmRan bool

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		fsmRan = true

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err, "both transitions failing must not cause Run to return an error")
	assert.Equal(t, "completed", res.Reason)
	assert.True(t, fsmRan, "FSM must still run even when both recovery transitions fail")

	// Both transitions were attempted, plus a re-fetch.
	calls := ops.ops()
	require.GreaterOrEqual(t, len(calls), 5)
	assert.Equal(t, "ClaimCard", calls[0])
	assert.Equal(t, "GetTaskContext", calls[1])
	assert.Equal(t, "TransitionCard", calls[2]) // in_progress
	assert.Equal(t, "TransitionCard", calls[3]) // todo
	assert.Equal(t, "GetTaskContext", calls[4]) // re-fetch (fails or returns stalled)
	assert.Equal(t, [][]any{{"CMX-001", "in_progress"}, {"CMX-001", "todo"}}, ops.allArgsOf("TransitionCard"))
	assert.Equal(t, 2, ops.count("GetTaskContext"))
	// Behavior anchor: the card is still stalled - the degrade path changed nothing.
	assert.Equal(t, "stalled", ops.state())
}

// TestRunStalledCardTransientErrorSkipsFallback: the direct in_progress
// transition fails with a non-rejection (transport-shaped) error. Recovery
// must NOT run the todo+reclaim fallback - blindly retrying through todo on a
// transient failure could double-transition the card - and the run still
// proceeds into the FSM after the verify re-fetch reports the card is still
// stalled.
func TestRunStalledCardTransientErrorSkipsFallback(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()
	ops.tcx.State = "stalled"
	// No "cannot transition from" needle: classified as non-rejection.
	ops.transitionCardErr = map[string]error{
		"in_progress": fmt.Errorf("call transition_card: connection refused"),
	}

	var fsmRan bool

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		fsmRan = true

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err, "a transient recovery failure must not cause Run to return an error")
	assert.Equal(t, "completed", res.Reason)
	assert.True(t, fsmRan, "FSM must still run after a transient recovery failure")

	// Call order: ClaimCard, GetTaskContext, TransitionCard("in_progress")
	// [transient failure], GetTaskContext (verify re-fetch). No fallback: no
	// todo transition, no re-claim.
	calls := ops.ops()
	require.GreaterOrEqual(t, len(calls), 4)
	assert.Equal(t, "ClaimCard", calls[0])
	assert.Equal(t, "GetTaskContext", calls[1])
	assert.Equal(t, "TransitionCard", calls[2])
	assert.Equal(t, "GetTaskContext", calls[3])
	assert.Equal(t, [][]any{{"CMX-001", "in_progress"}}, ops.allArgsOf("TransitionCard"),
		"transient error must not trigger the todo fallback")
	assert.Equal(t, 1, ops.count("ClaimCard"), "transient error must not trigger a re-claim")
	assert.Equal(t, 2, ops.count("GetTaskContext"))
	// Behavior anchor: the card is still stalled.
	assert.Equal(t, "stalled", ops.state())
}

// TestRunAutonomousPlumbing verifies the shared setup runs before the FSM for an
// autonomous card: clone + branch + claim + context, in order, then hand-off to
// the orchestrator. The FSM owns completion (done phase), so on a nil return the
// worker reports a graceful "completed" without calling CompleteTask itself.
func TestRunAutonomousPlumbing(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	var seenWorkspace string

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		seenWorkspace = d.Cfg.Workspace

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	// Claim before context, both before the FSM ran.
	order := ops.ops()
	require.GreaterOrEqual(t, len(order), 2)
	assert.Equal(t, "ClaimCard", order[0])
	assert.Equal(t, "GetTaskContext", order[1])

	// The branch was cut and the workspace clone exists, wired into the Deps.
	assert.Equal(t, filepath.Join(wsParent, "cmx-001"), seenWorkspace)

	// The worker does not complete the card on the FSM happy path - the done
	// phase does - and does not release a successful run.
	assert.Equal(t, 0, ops.count("CompleteTask"))
	assert.Equal(t, 0, ops.count("ReleaseCard"))
}

// TestRunWorkerGetTaskContextNoImages verifies the worker bootstrap always
// requests GetTaskContext with includeImages=false. The worker reads only scalar
// fields (Autonomous, Title) and never uses images; requesting them here would
// waste bytes on a run-gating call.
func TestRunWorkerGetTaskContextNoImages(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	_, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)

	// GetTaskContext must have been called with includeImages=false.
	ops.mu.Lock()
	got := ops.lastGetTaskContextImages
	ops.mu.Unlock()

	assert.False(t, got, "worker bootstrap must call GetTaskContext with includeImages=false")
}

// TestRunFSMGenericError: a non-sentinel FSM error releases the claim and
// surfaces as a non-zero exit, without completing the card.
func TestRunFSMGenericError(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		return fmt.Errorf("model exploded")
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.Error(t, err)
	require.ErrorContains(t, err, "model exploded")
	assert.Equal(t, "error", res.Reason)

	assert.Equal(t, 1, ops.count("ReleaseCard"))
	assert.Equal(t, 0, ops.count("CompleteTask"))
}

// TestRunFSMGenericErrorLogsTheReasonOnTheCard: serve's failed callback carries
// only the exit code, so the default arm writes why the run failed onto the
// card - naming the phase, while the claim is still held, with every run
// secret redacted, and bounded under the board's activity-log field limit.
func TestRunFSMGenericErrorLogsTheReasonOnTheCard(t *testing.T) {
	const (
		secret = "llm-key-0123456789"
		// CM's activity-log field limit, in bytes.
		activityLogLimit = 2000
	)

	remote := setupBareRemote(t)
	ops := newStubOps()

	cause := "push rejected for https://user:" + secret + "@example.com: " +
		strings.Repeat("remote output ", 500) + "final cause"

	swapRunOrchestrator(t, func(context.Context, orchestrator.Deps) error {
		return &orchestrator.PhaseError{Phase: "integrate", Err: errors.New(cause)}
	})

	spec := baseSpec(t, remote, t.TempDir())
	spec.LLMKey = secret

	res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, events.NewEmitter(io.Discard, io.Discard), openStdin(t))
	require.Error(t, err)
	assert.Equal(t, "error", res.Reason)

	ops.mu.Lock()
	logAt, releaseAt := -1, -1

	var line string

	for i, c := range ops.log {
		switch {
		case c.op == "AddLog" && len(c.args) == 2 && strings.Contains(fmt.Sprint(c.args[1]), "integrate"):
			logAt, line = i, fmt.Sprint(c.args[1])
		case c.op == "ReleaseCard" && releaseAt < 0:
			releaseAt = i
		}
	}
	ops.mu.Unlock()

	require.NotEqual(t, -1, logAt, "the failure reason, naming its phase, lands on the card")
	require.NotEqual(t, -1, releaseAt, "the claim is still released")
	assert.Less(t, logAt, releaseAt, "the reason is logged while the claim is still held")

	assert.NotContains(t, line, secret, "a run secret in the error is redacted")
	assert.LessOrEqual(t, len(line), activityLogLimit, "a long error is bounded")
	assert.Contains(t, line, "push rejected", "the head of the error survives the bound")
	assert.Contains(t, line, "final cause", "the tail of the error survives the bound")
}

// TestRunFailureLineRedactsBeforeTheCut: a secret straddling either cut of the
// head-and-tail bound is redacted whole first. Bounding first would leave a
// fragment on each side that the redactor no longer recognizes.
func TestRunFailureLineRedactsBeforeTheCut(t *testing.T) {
	t.Parallel()

	const (
		secret  = "Zq9vSecretTokenXy7Wm"
		overlap = 6
		prefix  = len("run failed: ")
	)

	head := runFailureLogMax * 2 / 3
	tail := runFailureLogMax - head

	redact := func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }

	rows := []struct {
		name  string
		cause string
	}{
		{
			name:  "across the head cut",
			cause: strings.Repeat("a", head-prefix-overlap) + secret + strings.Repeat("b", 2*runFailureLogMax),
		},
		{
			name:  "across the tail cut",
			cause: strings.Repeat("a", 2*runFailureLogMax) + secret + strings.Repeat("b", tail+overlap-len(secret)),
		},
	}

	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			line := runFailureLine(redact, errors.New(tt.cause))

			for i := 0; i+overlap <= len(secret); i++ {
				assert.NotContains(t, line, secret[i:i+overlap])
			}
		})
	}
}

// TestRunFailureLineStaysValidUTF8: the bound cuts on byte offsets, so a cut
// inside a multi-byte character must not leave invalid UTF-8 on the card. The
// three pad widths land the head cut inside a character at least once; the
// tail cut, 500 bytes back from a run of 3-byte characters, always does.
func TestRunFailureLineStaysValidUTF8(t *testing.T) {
	t.Parallel()

	for pad := range 3 {
		err := &orchestrator.PhaseError{
			Phase: "review",
			Err:   errors.New(strings.Repeat("a", pad) + strings.Repeat("\u20ac", 2000)),
		}

		line := runFailureLine(func(s string) string { return s }, err)

		assert.True(t, utf8.ValidString(line), "pad %d", pad)
		assert.LessOrEqual(t, len(line), 2000, "pad %d", pad)
	}
}

func TestRunHeartbeats(t *testing.T) {
	// Mutates package-level heartbeatInterval; cannot run in parallel.
	prev := heartbeatInterval
	heartbeatInterval = 10 * time.Millisecond

	defer func() { heartbeatInterval = prev }()

	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	// A slow FSM run: the seam blocks long enough for several heartbeat ticks to
	// fire, proving the heartbeat goroutine covers the whole FSM run.
	swapRunOrchestrator(t, func(context.Context, orchestrator.Deps) error {
		time.Sleep(60 * time.Millisecond)

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	_, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)

	assert.GreaterOrEqual(t, ops.count("Heartbeat"), 2, "expected at least two heartbeats during a slow run")
}

// TestRunCleanTree: the FSM completes with no working-tree changes (nil return,
// clean tree). The worker reports completed and does not push or complete -
// pushes and completion are the FSM's responsibility.
func TestRunCleanTree(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(context.Context, orchestrator.Deps) error { return nil })

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	assert.Equal(t, 0, ops.count("ReportPush"), "worker does not push on the FSM happy path")
	assert.False(t, remoteHasBranch(t, remote, "cm/cmx-001"), "no branch pushed by the worker")
}

// TestRunCutsBranchFromCardSource drives the real bootstrap against a bare
// remote: the branch is named from the card's source, the workspace sits on it,
// and the park path pushes and reports exactly that branch.
func TestRunCutsBranchFromCardSource(t *testing.T) {
	tests := []struct {
		name   string
		source cmclient.CardSource
		want   string
	}{
		{"jira card carries its key", cmclient.CardSource{System: "jira", ExternalID: "PROJ-123"}, "cm/cmx-001-PROJ-123"},
		{"card without a source", cmclient.CardSource{}, "cm/cmx-001"},
		{"invalid jira key falls back", cmclient.CardSource{System: "jira", ExternalID: "proj-123"}, "cm/cmx-001"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := setupBareRemote(t)
			ops := newFakeOps()
			ops.tcx.Source = tt.source

			var seenBranch, checkedOut string

			swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
				seenBranch = d.Cfg.Branch
				checkedOut = currentBranch(t, d.Cfg.Workspace)

				require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

				return &orchestrator.BudgetExceededError{Spent: 1.50, Max: 1.00}
			})

			emit := events.NewEmitter(io.Discard, io.Discard)

			_, err := Run(context.Background(), baseSpec(t, remote, t.TempDir()), ops, &scriptedLLM{}, emit, openStdin(t))
			require.Error(t, err)

			assert.Equal(t, tt.want, seenBranch, "the FSM runs on the derived branch")
			assert.Equal(t, tt.want, checkedOut, "the workspace is checked out on it")
			assert.Equal(t, []string{tt.want}, remoteCardBranches(t, remote), "only the derived branch reaches the remote")

			push := ops.argsOf("ReportPush")
			require.NotNil(t, push, "the WIP push is reported")
			assert.Equal(t, tt.want, push[1], "report_push names the derived branch")
		})
	}
}

// TestRunResumeFindsTheSameBranch: a second container for the same Jira card
// derives the same branch and finds the first run's pushed tip on it - the
// probe the orchestrator's resume starts from.
func TestRunResumeFindsTheSameBranch(t *testing.T) {
	remote := setupBareRemote(t)
	source := cmclient.CardSource{System: "jira", ExternalID: "PROJ-123"}
	emit := events.NewEmitter(io.Discard, io.Discard)

	first := newFakeOps()
	first.tcx.Source = source

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

		return &orchestrator.BudgetExceededError{Spent: 1.50, Max: 1.00}
	})

	_, err := Run(context.Background(), baseSpec(t, remote, t.TempDir()), first, &scriptedLLM{}, emit, openStdin(t))
	require.Error(t, err)

	pushedTip := remoteTipOf(t, remote, "cm/cmx-001-PROJ-123")

	second := newFakeOps()
	second.tcx.Source = source

	var resumeBranch, resumeTip string

	swapRunOrchestrator(t, func(ctx context.Context, d orchestrator.Deps) error {
		resumeBranch = d.Cfg.Branch

		tip, err := d.Git.RemoteTip(ctx, d.Cfg.Branch)
		require.NoError(t, err)

		resumeTip = tip

		return nil
	})

	res, err := Run(context.Background(), baseSpec(t, remote, t.TempDir()), second, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	assert.Equal(t, "cm/cmx-001-PROJ-123", resumeBranch)
	assert.Equal(t, pushedTip, resumeTip, "the resumed run finds the first run's pushed work")
}

// --- shared test plumbing --------------------------------------------------

// openStdin yields a stdin held open for the test's duration, mirroring the
// production attach: the host service keeps the container's stdin open for
// its whole life, so EOF legitimately means "session over" in every mode.
// The write end closes in cleanup - after Run has returned - which also lets
// the pump goroutine exit.
func openStdin(t *testing.T) io.Reader {
	t.Helper()

	pr, pw := io.Pipe()

	t.Cleanup(func() { _ = pw.Close() })

	return pr
}

// --- FSM entry / promote bridge --------------------------------------------

// swapRunOrchestrator replaces the package-level runOrchestrator seam for the
// duration of the test and restores it on cleanup. fn observes the Deps the
// worker built and decides the FSM's outcome.
func swapRunOrchestrator(t *testing.T, fn func(context.Context, orchestrator.Deps) error) {
	t.Helper()

	prev := runOrchestrator
	runOrchestrator = fn

	t.Cleanup(func() { runOrchestrator = prev })
}

// TestAutonomousEntersOrchestrator: a non-interactive spec routes to the FSM
// seam and never drives the linear harness loop. Swaps the package-level
// runOrchestrator var, so it must not run in parallel.
func TestAutonomousEntersOrchestrator(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	var fsmRan atomic.Bool

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		fsmRan.Store(true)

		return nil
	})

	// If the linear harness ran, this scripted call would be consumed.
	llmClient := &scriptedLLM{responses: []llm.Response{
		{Content: "linear path ran", FinishReason: "stop"},
	}}

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	assert.True(t, fsmRan.Load(), "autonomous spec must enter the orchestrator")
	assert.Equal(t, 0, llmClient.calls(), "linear harness loop must not run for an autonomous card")
}

// A card the server marks autonomous must enter the FSM even if a stale/forced
// interactive flag arrives - the agent self-corrects on tcx.Autonomous.
func TestAutonomousFlagOverridesInteractive(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()
	ops.tcx.Autonomous = true

	entered := false

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		entered = true

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)
	spec.Interactive = true // forced/stale; the autonomous flag must win

	_, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.True(t, entered, "autonomous card must enter the orchestrator FSM despite Interactive=true")
}

// An empty spec base branch must be resolved (to the clone's default) before
// the FSM runs, or the review diff / integrate rebase get `git merge-base ""
// HEAD` and fail.
func TestRunResolvesEmptyBaseBranchForFSM(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	var seenBase string

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		seenBase = d.Cfg.BaseBranch

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)
	spec.BaseBranch = "" // card has no base branch set

	_, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "main", seenBase, "FSM must receive the resolved base branch, not empty")
}

// toolNames extracts the registered tool names from a registry's schemas, for
// comparing two registries' composition (Registry has no public Names()).
func toolNames(t *testing.T, r *tools.Registry) []string {
	t.Helper()

	schemas := r.Schemas()
	names := make([]string, len(schemas))

	for i, s := range schemas {
		names[i] = s.Function.Name
	}

	return names
}

// TestRunFSMWiresPerDirFactories: Deps.WriteToolsForDir must build the same
// tool composition as the main Deps.WriteTools registry when pointed at the
// same directory - proving writeToolsFor is the one source of truth behind
// both the main call site and the factory the execute phase rebinds through.
func TestRunFSMWiresPerDirFactories(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	var writeToolsForDir func(string, tools.Tool) *tools.Registry

	var mainWriteTools *tools.Registry

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		writeToolsForDir = d.WriteToolsForDir
		mainWriteTools = d.WriteTools

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)

	res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	require.NotNil(t, writeToolsForDir, "Deps.WriteToolsForDir must be wired")
	require.NotNil(t, mainWriteTools)

	ws := filepath.Join(wsParent, "cmx-001")

	// WriteToolsForDir(ws) must build the identical toolset as the main
	// WriteTools registry built for the same ws.
	forDirRegistry := writeToolsForDir(ws, nil)
	require.NotNil(t, forDirRegistry)
	assert.ElementsMatch(t, toolNames(t, mainWriteTools), toolNames(t, forDirRegistry))
}

// TestRunFSMWiresSkillToolIntoPerDirRegistries: when a skills dir is mounted,
// WriteToolsForDir must include the same skill tool the main WriteTools
// registry gets, so the registry the execute phase rebinds keeps full tool
// parity instead of a skill-less write set. Swaps runOrchestrator, so it must
// not run in parallel.
func TestRunFSMWiresSkillToolIntoPerDirRegistries(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	skillsDir := filepath.Join(t.TempDir(), "skills")
	require.NoError(t, os.MkdirAll(filepath.Join(skillsDir, "go-development"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillsDir, "go-development", "SKILL.md"),
		[]byte("---\nname: go-development\ndescription: Use for Go.\n---\nbody"), 0o644))

	var writeToolsForDir func(string, tools.Tool) *tools.Registry

	var mainWriteTools *tools.Registry

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		writeToolsForDir = d.WriteToolsForDir
		mainWriteTools = d.WriteTools

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)
	spec.TaskSkillsDir = skillsDir

	res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	require.NotNil(t, writeToolsForDir, "Deps.WriteToolsForDir must be wired")
	require.NotNil(t, mainWriteTools)

	ws := filepath.Join(wsParent, "cmx-001")
	forDirRegistry := writeToolsForDir(ws, nil)
	require.NotNil(t, forDirRegistry)

	require.Contains(t, toolNames(t, mainWriteTools), "skill",
		"main registry must carry the skill tool when a skills dir is mounted")
	assert.Contains(t, toolNames(t, forDirRegistry), "skill",
		"the per-dir registry must carry the same skill tool as the main solver")
	assert.ElementsMatch(t, toolNames(t, mainWriteTools), toolNames(t, forDirRegistry))
}

// TestHITLEntersOrchestrator: an interactive, non-autonomous card routes to the
// FSM with HITL mode set and the live inbox injected. Swaps runOrchestrator to
// capture the Deps the worker built, so it must not run in parallel.
func TestHITLEntersOrchestrator(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	var (
		gotInteractive bool
		gotHuman       bool
	)

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		gotInteractive = d.Cfg.Interactive
		gotHuman = d.Human != nil

		return nil
	})

	spec := baseSpec(t, remote, wsParent)
	spec.Interactive = true // HITL: interactive and (default) non-autonomous

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	assert.True(t, gotInteractive, "HITL card must set Cfg.Interactive")
	assert.True(t, gotHuman, "HITL card must inject the live inbox as Deps.Human")
}

// TestReplaySettingsReachTheFSM swaps runOrchestrator, so it must not run in parallel.
func TestReplaySettingsReachTheFSM(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()

	var got orchestrator.Config

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		got = d.Cfg

		return nil
	})

	spec := baseSpec(t, remote, wsParent)
	spec.ReplayReasoning = true

	_, err := Run(context.Background(), spec, newFakeOps(), &scriptedLLM{}, events.NewEmitter(io.Discard, io.Discard), openStdin(t))
	require.NoError(t, err)
	assert.True(t, got.ReplayReasoning)
}

// TestReviewParkedMapsToCompleted: a ReviewParkedError from the FSM is a
// graceful completion - exit-0 path, completed reason, no CompleteTask call.
func TestReviewParkedMapsToCompleted(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		return &orchestrator.ReviewParkedError{}
	})

	llmClient := &scriptedLLM{}

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	assert.Equal(t, 0, ops.count("CompleteTask"), "review park must NOT complete the card")
	assert.Equal(t, 0, ops.count("ReleaseCard"), "review park leaves the card in review")

	require.Equal(t, 1, ops.count("ReportParked"), "the park must be reported to CM so the board can show it")
	args := ops.argsOf("ReportParked")
	assert.Equal(t, "review parked: attempts cap exhausted without approval", args[1])
	assert.Empty(t, args[2], "a review park carries no usage-limit window")
}

// TestMapFSMResult_GatesParked: a GatesParkedError is the same graceful shape as
// a review park - exit-0, completed reason, card left in review for a human, and
// no release (the pr_gates park note is already on the card).
func TestMapFSMResult_GatesParked(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, _ orchestrator.Deps) error {
		return &orchestrator.GatesParkedError{Reason: "PR creation failed - nothing to gate on"}
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	assert.Equal(t, 0, ops.count("CompleteTask"), "a gates park must NOT complete the card")
	assert.Equal(t, 0, ops.count("ReleaseCard"), "a gates park leaves the card in review")

	require.Equal(t, 1, ops.count("ReportParked"), "the park must be reported to CM so the board can show it")
	args := ops.argsOf("ReportParked")
	assert.Equal(t, "pr gates parked: PR creation failed - nothing to gate on", args[1])
	assert.Empty(t, args[2], "a gates park carries no usage-limit window")
}

// TestFSMDepsCarryGateWiring: the worker hands the FSM the gh gates seam and the
// container deadline the pr_gates phase waits against. The deadline is the
// container's own kill ceiling minus a finalize margin, and it stays zero
// (unbounded) when serve did not tell the worker its timeout.
func TestFSMDepsCarryGateWiring(t *testing.T) {
	t.Run("container timeout set: deadline is the kill ceiling minus the finalize margin", func(t *testing.T) {
		remote := setupBareRemote(t)
		wsParent := t.TempDir()
		ops := newFakeOps()

		var got orchestrator.Deps

		swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
			got = d

			return nil
		})

		spec := baseSpec(t, remote, wsParent)
		spec.ContainerTimeout = 90 * time.Minute
		spec.GatesPollInterval = 15 * time.Second
		spec.GatesCIWaitTimeout = 20 * time.Minute
		spec.GatesCopilotWaitTimeout = 5 * time.Minute

		start := time.Now()

		emit := events.NewEmitter(io.Discard, io.Discard)

		_, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
		require.NoError(t, err)

		require.NotNil(t, got.PRGates, "the pr_gates phase needs the gh seam")
		assert.WithinDuration(t, start.Add(80*time.Minute), got.Cfg.Deadline, time.Minute,
			"the gates deadline leaves a 10m finalize margin before the container is killed")
		assert.Equal(t, 15*time.Second, got.Cfg.GatesPollInterval)
		assert.Equal(t, 20*time.Minute, got.Cfg.GatesCIWaitTimeout)
		assert.Equal(t, 5*time.Minute, got.Cfg.GatesCopilotWaitTimeout)
	})

	t.Run("container timeout unknown: no deadline", func(t *testing.T) {
		remote := setupBareRemote(t)
		wsParent := t.TempDir()
		ops := newFakeOps()

		var got orchestrator.Deps

		swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
			got = d

			return nil
		})

		spec := baseSpec(t, remote, wsParent) // ContainerTimeout stays 0

		emit := events.NewEmitter(io.Discard, io.Discard)

		_, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
		require.NoError(t, err)

		assert.True(t, got.Cfg.Deadline.IsZero(), "an unknown container timeout leaves the gates unbounded")
	})
}

// TestBudgetMapsToFailed: a BudgetExceededError pushes WIP, releases the claim,
// and surfaces a non-nil error (serve maps the error to the failed callback).
func TestBudgetMapsToFailed(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		// Dirty the tree so the WIP commit/push path has something to push.
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

		return &orchestrator.BudgetExceededError{Spent: 1.50, Max: 1.00}
	})

	llmClient := &scriptedLLM{}

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, openStdin(t))
	require.Error(t, err)
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "budget breach pushes WIP")
	assert.GreaterOrEqual(t, ops.count("ReportPush"), 1, "WIP push reported")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on budget breach")
	assert.Equal(t, 0, ops.count("CompleteTask"))
	// Usage is reported per-phase by the orchestrator as it spends, and the
	// budget numbers are logged by its execute loop (see TestRunBudgetBreachParks);
	// the worker re-reports neither on the park path.
}

// TestContextLimitMapsToFailed: a ContextLimitError (raw or wrapped) pushes WIP,
// releases the claim, and surfaces a non-nil error - the budget-park shape - so
// in-flight work survives a context-window stop. The wrapped case proves
// errors.As traverses the wrap so a phase that wraps the sentinel still maps.
func TestContextLimitMapsToFailed(t *testing.T) {
	tests := []struct {
		name string
		err  func() error
	}{
		{
			name: "raw sentinel",
			err: func() error {
				return &orchestrator.ContextLimitError{Model: "m", ContextWindow: 1000}
			},
		},
		{
			name: "wrapped sentinel",
			err: func() error {
				return fmt.Errorf("coder run for SUB-1: %w",
					&orchestrator.ContextLimitError{Model: "m", ContextWindow: 1000})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := setupBareRemote(t)
			wsParent := t.TempDir()
			ops := newFakeOps()

			retErr := tt.err()

			swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
				// Dirty the tree so the WIP commit/push path has something to push.
				require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

				return retErr
			})

			llmClient := &scriptedLLM{}

			emit := events.NewEmitter(io.Discard, io.Discard)

			res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, openStdin(t))
			require.Error(t, err)
			assert.Equal(t, "error", res.Reason)

			assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "context-window park pushes WIP")
			assert.GreaterOrEqual(t, ops.count("ReportPush"), 1, "WIP push reported")
			assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on context-window park")
			assert.Equal(t, 0, ops.count("CompleteTask"))
		})
	}
}

// TestMaxTurnsMapsToFailed: a MaxTurnsError (wrapped, as the coder path wraps
// it) pushes WIP, releases the claim, and surfaces a non-nil error - the
// context-limit park shape - so truncated work survives for resume but is
// never completed.
func TestMaxTurnsMapsToFailed(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		// Dirty the tree so the WIP commit/push path has something to push.
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

		return fmt.Errorf("coder run for SUB-1: %w", &orchestrator.MaxTurnsError{Model: "m", Turns: 30})
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.Error(t, err)
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "turn-cap park pushes WIP")
	assert.GreaterOrEqual(t, ops.count("ReportPush"), 1, "WIP push reported")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on turn-cap park")
	assert.Equal(t, 0, ops.count("CompleteTask"))
}

// TestToolchainMissingMapsToBlocked: a ToolchainMissingError transitions the
// card to blocked BEFORE releasing the claim, pushes WIP, and surfaces a
// non-nil error - so a human sees the environmental park on the board, not
// just a released claim. No blacklist call is made: the arm touches only
// TransitionCard, the WIP push, and the release, exactly like the
// Budget/Context/MaxTurns arms it mirrors.
func TestToolchainMissingMapsToBlocked(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		// Dirty the tree so the WIP commit/push path has something to push.
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

		return &orchestrator.ToolchainMissingError{Tier: "detected", Subject: "pom.xml", Reason: "java not on PATH"}
	})

	llmClient := &scriptedLLM{}

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, openStdin(t))
	require.Error(t, err)
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "toolchain-missing park pushes WIP")
	assert.GreaterOrEqual(t, ops.count("ReportPush"), 1, "WIP push reported")
	assert.Equal(t, 1, ops.count("TransitionCard"), "card transitioned to blocked")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on toolchain-missing park")
	assert.Equal(t, 0, ops.count("CompleteTask"))

	calls := ops.ops()
	transitionIdx := slices.Index(calls, "TransitionCard")
	releaseIdx := slices.Index(calls, "ReleaseCard")

	require.GreaterOrEqual(t, transitionIdx, 0)
	require.GreaterOrEqual(t, releaseIdx, 0)
	assert.Less(t, transitionIdx, releaseIdx, "TransitionCard must happen before ReleaseCard: ownership may be required")

	// No blacklist call is recorded for this arm, so the full
	// call list mirrors the other park arms exactly. The first AddLog is the
	// reachability preflight (baseSpec carries no catalog, so no tier is
	// reachable); the second says where the park left the card.
	assert.ElementsMatch(t, []string{"ClaimCard", "GetTaskContext", "AddLog", "TransitionCard", "AddLog", "ReportPush", "ReleaseCard"}, calls)
	assert.Contains(t, ops.logMessages(), parkLine(parkOutcome{blocked: true}))

	args := ops.argsOf("TransitionCard")
	require.Len(t, args, 2)
	assert.Equal(t, "blocked", args[1])
}

// TestNoModelMapsToBlocked: a NoModelError is an environmental park like the
// toolchain one - the role has no employable model at all - so it takes the
// identical path: transition the card to blocked BEFORE releasing the claim,
// push the WIP, surface a non-nil error. Without this arm the run would land
// in the default arm, which releases the claim and leaves the card in
// in_progress with no visible cause.
func TestNoModelMapsToBlocked(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

		return &orchestrator.NoModelError{Role: "coder", Tier: "moderate", RequestedBar: 0.76, LowestBar: 0.50, Excluded: 3}
	})

	llmClient := &scriptedLLM{}

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, openStdin(t))
	require.Error(t, err)
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "the model-selection park pushes WIP")
	assert.Equal(t, 1, ops.count("TransitionCard"), "card transitioned to blocked")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on the model-selection park")
	assert.Equal(t, 0, ops.count("CompleteTask"))

	calls := ops.ops()
	transitionIdx := slices.Index(calls, "TransitionCard")
	releaseIdx := slices.Index(calls, "ReleaseCard")

	require.GreaterOrEqual(t, transitionIdx, 0)
	require.GreaterOrEqual(t, releaseIdx, 0)
	assert.Less(t, transitionIdx, releaseIdx, "TransitionCard must happen before ReleaseCard: ownership may be required")

	args := ops.argsOf("TransitionCard")
	require.Len(t, args, 2)
	assert.Equal(t, "blocked", args[1])
}

// TestVerifyParkedMapsToBlocked: a VerifyParkedError takes the toolchain park's
// path - transition the card to blocked BEFORE releasing the claim, push the
// WIP, surface a non-nil error. Before this arm the still-red pre-commit gate
// fell through to the default arm, which releases the claim and returns: the
// container was then destroyed with the coder's uncommitted tree in it and the
// card left in in_progress with no visible cause. The push is the whole point -
// it is the only thing that carries the refused work out of the container.
func TestVerifyParkedMapsToBlocked(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		// The tree the gate refused to commit: what the park must preserve.
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("red work\n"), 0o644))

		return &orchestrator.VerifyParkedError{
			Subtask: "SUB-1",
			Command: "make test",
			Output:  "--- FAIL: TestThing",
		}
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.Error(t, err)
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "the refused work is pushed, not discarded")
	assert.GreaterOrEqual(t, ops.count("ReportPush"), 1, "WIP push reported")
	assert.Equal(t, 1, ops.count("TransitionCard"), "card transitioned to blocked")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on the verify park")
	assert.Equal(t, 0, ops.count("CompleteTask"), "a red tree is never completed")

	calls := ops.ops()
	transitionIdx := slices.Index(calls, "TransitionCard")
	releaseIdx := slices.Index(calls, "ReleaseCard")

	require.GreaterOrEqual(t, transitionIdx, 0)
	require.GreaterOrEqual(t, releaseIdx, 0)
	assert.Less(t, transitionIdx, releaseIdx, "TransitionCard must happen before ReleaseCard: ownership may be required")

	args := ops.argsOf("TransitionCard")
	require.Len(t, args, 2)
	assert.Equal(t, "blocked", args[1])
}

// TestVerifyParkedTransitionFailureDegradesGracefully: blocked is
// project-configurable, so a board without in_progress -> blocked must still
// get the park's real payload - the WIP push and the release - rather than
// losing the work to a failed transition.
func TestVerifyParkedTransitionFailureDegradesGracefully(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()
	ops.transitionCardErr = map[string]error{"blocked": fmt.Errorf("call transition_card: invalid state transition")}

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("red work\n"), 0o644))

		return &orchestrator.VerifyParkedError{Subtask: "SUB-1", Command: "make test", Output: "--- FAIL: TestThing"}
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.Error(t, err, "the park must still surface the underlying error despite the failed transition")
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "the refused work is pushed even when the transition fails")
	assert.Equal(t, 1, ops.count("TransitionCard"), "transition was attempted")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim still released despite the transition failure")
	assert.Equal(t, 0, ops.count("CompleteTask"))

	logs := ops.logMessages()
	assert.Contains(t, logs, parkLine(parkOutcome{state: "in_progress"}), "the card says it stayed where it was")
	assert.NotContains(t, logs, parkLine(parkOutcome{blocked: true}), "no line claims a blocked park that never happened")
}

// TestSplitOverflowMapsToBlocked: a SplitOverflowError takes the verify park's
// path - transition the card to blocked BEFORE releasing the claim, push the
// WIP, surface a non-nil error. The plan phase refused to auto-create a
// follow-up split larger than the cap, so a human must re-cut the card.
func TestSplitOverflowMapsToBlocked(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

		return &orchestrator.SplitOverflowError{Count: 5, Titles: []string{"A", "B", "C", "D", "E"}}
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
	require.Error(t, err)
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "the split proposal is pushed, not discarded")
	assert.GreaterOrEqual(t, ops.count("ReportPush"), 1, "WIP push reported")
	assert.Equal(t, 1, ops.count("TransitionCard"), "card transitioned to blocked")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on the split-overflow park")
	assert.Equal(t, 0, ops.count("CompleteTask"), "an overflowed split is never completed")

	calls := ops.ops()
	transitionIdx := slices.Index(calls, "TransitionCard")
	releaseIdx := slices.Index(calls, "ReleaseCard")

	require.GreaterOrEqual(t, transitionIdx, 0)
	require.GreaterOrEqual(t, releaseIdx, 0)
	assert.Less(t, transitionIdx, releaseIdx, "TransitionCard must happen before ReleaseCard: ownership may be required")

	args := ops.argsOf("TransitionCard")
	require.Len(t, args, 2)
	assert.Equal(t, "blocked", args[1])
}

// TestToolchainMissingTransitionFailureDegradesGracefully: when TransitionCard
// fails (e.g. the project's board has no in_progress -> blocked transition),
// the park must still complete exactly like the other park arms - push WIP,
// release the claim, surface the error - never fatal.
func TestToolchainMissingTransitionFailureDegradesGracefully(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()
	ops.transitionCardErr = map[string]error{"blocked": fmt.Errorf("call transition_card: invalid state transition")}

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

		return &orchestrator.ToolchainMissingError{Tier: "declared", Subject: "./mvnw test", Reason: "exec: \"java\": not found"}
	})

	llmClient := &scriptedLLM{}

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, openStdin(t))
	require.Error(t, err, "the park must still surface the underlying error despite the failed transition")
	assert.Equal(t, "error", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "toolchain-missing park still pushes WIP on a transition failure")
	assert.Equal(t, 1, ops.count("TransitionCard"), "transition was attempted")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim still released despite the transition failure")
	assert.Equal(t, 0, ops.count("CompleteTask"))

	logs := ops.logMessages()
	assert.Contains(t, logs, parkLine(parkOutcome{state: "in_progress"}), "the card says it stayed where it was")
	assert.NotContains(t, logs, parkLine(parkOutcome{blocked: true}), "no line claims a blocked park that never happened")
}

// TestBlockedParkFromReviewRoutesThroughInProgress: a review round's verify can
// park on a missing toolchain after the card entered review, and the default
// board refuses review -> blocked. The park lands the card in blocked by way of
// in_progress, before the claim is released. A board that refuses blocked from
// in_progress too gets the card back in review rather than in a lane that says
// work is still going on.
func TestBlockedParkFromReviewRoutesThroughInProgress(t *testing.T) {
	tests := []struct {
		name        string
		refusedFrom []string
		wantMoves   []string
		wantState   string
		wantOutcome parkOutcome
	}{
		{
			name:        "default board",
			refusedFrom: []string{"review"},
			wantMoves:   []string{"blocked", "in_progress", "blocked"},
			wantState:   "blocked",
			wantOutcome: parkOutcome{blocked: true},
		},
		{
			name:        "board without a way into blocked",
			refusedFrom: []string{"review", "in_progress"},
			wantMoves:   []string{"blocked", "in_progress", "blocked", "review"},
			wantState:   "review",
			wantOutcome: parkOutcome{state: "review"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := setupBareRemote(t)
			wsParent := t.TempDir()
			ops := newFakeOps()
			ops.refusedFrom = map[string][]string{"blocked": tt.refusedFrom}

			swapRunOrchestrator(t, func(ctx context.Context, d orchestrator.Deps) error {
				require.NoError(t, d.Ops.StartReview(ctx, d.Cfg.CardID))

				return &orchestrator.ToolchainMissingError{Tier: "runtime", Subject: "container runtime (unavailable)", Reason: "no Docker"}
			})

			emit := events.NewEmitter(io.Discard, io.Discard)

			res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{}, emit, openStdin(t))
			require.Error(t, err)
			assert.Equal(t, "error", res.Reason)

			var moves []string
			for _, args := range ops.allArgsOf("TransitionCard") {
				moves = append(moves, args[1].(string))
			}

			assert.Equal(t, tt.wantMoves, moves)
			assert.Equal(t, tt.wantState, ops.state())
			assert.Contains(t, ops.logMessages(), parkLine(tt.wantOutcome))

			calls := ops.ops()
			releaseIdx := slices.Index(calls, "ReleaseCard")
			require.GreaterOrEqual(t, releaseIdx, 0)
			assert.NotContains(t, calls[releaseIdx:], "TransitionCard",
				"the transitions need the claim, so they precede the release")
			assert.Equal(t, 1, ops.count("ReleaseCard"))
		})
	}
}

// TestTransitionToBlockedReportsWhereTheCardStays pins the outcome each board
// gives the blocked park, so the card line never claims a move that failed.
func TestTransitionToBlockedReportsWhereTheCardStays(t *testing.T) {
	tests := []struct {
		name        string
		state       string
		refusedFrom []string
		failReview  bool
		tcxErr      error
		want        parkOutcome
	}{
		{name: "blocked allowed", state: "in_progress", want: parkOutcome{blocked: true}},
		{name: "no way into blocked", state: "in_progress", refusedFrom: []string{"in_progress"}, want: parkOutcome{state: "in_progress"}},
		{name: "state unreadable", state: "in_progress", refusedFrom: []string{"in_progress"}, tcxErr: errors.New("unreachable"), want: parkOutcome{}},
		{name: "from review by way of in_progress", state: "review", refusedFrom: []string{"review"}, want: parkOutcome{blocked: true}},
		{name: "back to review", state: "review", refusedFrom: []string{"review", "in_progress"}, want: parkOutcome{state: "review"}},
		{name: "stuck in in_progress", state: "review", refusedFrom: []string{"review", "in_progress"}, failReview: true, want: parkOutcome{state: "in_progress"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := newFakeOps()
			ops.tcx.State = tt.state
			ops.tcxErr = tt.tcxErr
			ops.refusedFrom = map[string][]string{"blocked": tt.refusedFrom}

			if tt.failReview {
				ops.transitionCardErr = map[string]error{"review": errors.New("refused")}
			}

			assert.Equal(t, tt.want, transitionToBlocked(context.Background(), ops, "CMX-001"))
		})
	}
}

// TestParkLineTellsTheOutcomesApart: a refused move reads differently from a
// blocked park and names the state the card stayed in.
func TestParkLineTellsTheOutcomesApart(t *testing.T) {
	blocked := parkLine(parkOutcome{blocked: true})
	stayed := parkLine(parkOutcome{state: "in_progress"})
	unknown := parkLine(parkOutcome{})

	assert.NotEqual(t, blocked, stayed)
	assert.NotEqual(t, blocked, unknown)
	assert.Contains(t, stayed, "in_progress")
}

// TestToolchainMissingDuringEndSessionMapsToEndSession: an end_session frame
// arrives while the orchestrator is mid-toolchain-check, but a context-canceled
// Tier-3 call can still surface a ToolchainMissingError instead of the ctx
// error (the race the finding describes; the Tier-4 trigger side is an
// orchestrator-side concern, not covered here). mapFSMResult must let the
// end-session/cancel arm win over the toolchain arm: no TransitionCard("blocked"),
// no failure return - the graceful pause wins.
func TestToolchainMissingDuringEndSessionMapsToEndSession(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(ctx context.Context, d orchestrator.Deps) error {
		// Block until the end_session cancels the run context, then return the
		// toolchain sentinel - exactly what a canceled Tier-3 call can still
		// surface per the finding, even though end_session has already fired.
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))
		<-ctx.Done()

		return &orchestrator.ToolchainMissingError{Tier: "detected", Subject: "pom.xml", Reason: "java not on PATH"}
	})

	llmClient := &scriptedLLM{}

	pr, pw := io.Pipe()

	go func() {
		time.Sleep(50 * time.Millisecond)

		_ = frames.Write(pw, frames.Frame{Type: frames.TypeEndSession})
	}()

	t.Cleanup(func() { _ = pw.Close() })

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, pr)
	require.NoError(t, err, "end-session/cancel must win the race: no failure return")
	assert.Equal(t, "end_session", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "WIP still pushed on the graceful pause")
	assert.Equal(t, 0, ops.count("TransitionCard"), "end-session/cancel must win: no blocked transition")
	assert.Equal(t, 1, ops.count("ReleaseCard"))
	assert.Equal(t, 0, ops.count("CompleteTask"))
}

// TestEndSessionMidFSM: an end_session frame cancels the run context while the
// FSM is in a phase; the orchestrator returns ctx.Err() and the worker takes
// the graceful path (push WIP, report usage, release, exit 0).
func TestEndSessionMidFSM(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	swapRunOrchestrator(t, func(ctx context.Context, d orchestrator.Deps) error {
		// Block until the end_session cancels the run context, then return its
		// error - exactly what the real FSM does when its ctx is canceled.
		require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))
		<-ctx.Done()

		return ctx.Err()
	})

	llmClient := &scriptedLLM{}

	pr, pw := io.Pipe()

	go func() {
		time.Sleep(50 * time.Millisecond)

		_ = frames.Write(pw, frames.Frame{Type: frames.TypeEndSession})
	}()

	t.Cleanup(func() { _ = pw.Close() })

	emit := events.NewEmitter(io.Discard, io.Discard)

	res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, llmClient, emit, pr)
	require.NoError(t, err)
	assert.Equal(t, "end_session", res.Reason)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "WIP pushed on end_session mid-FSM")
	assert.Equal(t, 1, ops.count("ReleaseCard"), "claim released on end_session")
	assert.Equal(t, 0, ops.count("CompleteTask"), "no completion on a parked session")
}

// TestReviewAttemptsCapNormalization covers withDefaults' resolution policy:
// an unset (zero or negative) cap resolves to the shared default rather than a
// worker-local third answer, an in-range value passes through, and a value
// above the safe maximum is lowered to it.
func TestReviewAttemptsCapNormalization(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   int
		want int
	}{
		{"unset resolves to the shared default", 0, config.DefaultReviewAttemptsCap},
		{"negative resolves to the shared default", -5, config.DefaultReviewAttemptsCap},
		{"in-range value passes through", 5, 5},
		{"the maximum passes through", config.MaxReviewAttemptsCap, config.MaxReviewAttemptsCap},
		{"above the maximum is lowered", 10, config.MaxReviewAttemptsCap},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spec := baseSpec(t, setupBareRemote(t), t.TempDir())
			spec.ReviewAttemptsCap = tc.in

			assert.Equal(t, tc.want, withDefaults(spec).ReviewAttemptsCap)
		})
	}
}

// TestReviewAttemptsCapReachesOrchestrator proves the RunSpec field is what the
// review loop actually reads: the const it replaced is gone, so a wiring
// regression would otherwise be invisible until a live run.
func TestReviewAttemptsCapReachesOrchestrator(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()

	spec := baseSpec(t, remote, wsParent)
	spec.ReviewAttemptsCap = 5

	var got int

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		got = d.Cfg.ReviewAttemptsCap

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	_, err := Run(context.Background(), spec, newFakeOps(), &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, 5, got, "the configured cap must reach orchestrator.Config")
}

// TestPOCReachesOrchestrator proves RunSpec.POC is what the orchestrator reads.
// Swaps runOrchestrator, so it must not run in parallel.
func TestPOCReachesOrchestrator(t *testing.T) {
	for _, tt := range []struct {
		name string
		poc  bool
	}{{"poc", true}, {"production", false}} {
		t.Run(tt.name, func(t *testing.T) {
			remote := setupBareRemote(t)
			spec := baseSpec(t, remote, t.TempDir())
			spec.POC = tt.poc

			got := !tt.poc

			swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
				got = d.Cfg.POC

				return nil
			})

			emit := events.NewEmitter(io.Discard, io.Discard)

			_, err := Run(context.Background(), spec, newFakeOps(), &scriptedLLM{}, emit, openStdin(t))
			require.NoError(t, err)
			assert.Equal(t, tt.poc, got, "RunSpec.POC must reach orchestrator.Config")
		})
	}
}

// --- pushWIP direct tests ---------------------------------------------------

// TestPushWIPPushesStrandedCleanTreeCommit is the direct regression for the
// turn-cap salvage exposure: the salvage path commits the coder's work before
// its verify gate, so a declined salvage leaves a real commit sitting on an
// otherwise CLEAN tree. pushWIP's old `if !dirty { return }` short-circuit
// skipped the push entirely in that case, stranding the commit with the
// container. This simulates the salvage path directly - CommitWithMessage
// leaves the tree clean - then calls pushWIP and asserts the commit still
// reaches the remote.
func TestPushWIPPushesStrandedCleanTreeCommit(t *testing.T) {
	t.Parallel()

	remote := setupBareRemote(t)
	ws := filepath.Join(t.TempDir(), "ws")

	g := NewGit(ws, "", "", "")
	ctx := context.Background()

	require.NoError(t, g.Clone(ctx, remote, "main"))
	require.NoError(t, g.CreateBranch(ctx, "cm/cmx-001"))
	g.SetBranchPolicy("cm/cmx-001", "main", "main")

	require.NoError(t, os.WriteFile(filepath.Join(ws, "salvage.txt"), []byte("committed by salvage\n"), 0o644))

	committed, err := g.CommitWithMessage(ctx, "salvage: partial work")
	require.NoError(t, err)
	require.True(t, committed)

	ops := newFakeOps()

	a := fsmArgs{
		ops:    ops,
		git:    g,
		spec:   RunSpec{CardID: "CMX-001"},
		tcx:    cmclient.TaskContext{Title: "Add the widget"},
		branch: "cm/cmx-001",
	}

	pushWIP(ctx, a)

	assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "the stranded commit must reach the remote")
	assert.Equal(t, 1, ops.count("ReportPush"), "the push must be reported")
}

// TestPushWIPCleanTreeNoUnpushedCommitsIsNoOp is the regression guard: a clean
// tree with zero commits beyond what origin already has must not push at all.
func TestPushWIPCleanTreeNoUnpushedCommitsIsNoOp(t *testing.T) {
	t.Parallel()

	remote := setupBareRemote(t)
	ws := filepath.Join(t.TempDir(), "ws")

	g := NewGit(ws, "", "", "")
	ctx := context.Background()

	require.NoError(t, g.Clone(ctx, remote, "main"))
	require.NoError(t, g.CreateBranch(ctx, "cm/cmx-001"))
	g.SetBranchPolicy("cm/cmx-001", "main", "main")

	ops := newFakeOps()

	a := fsmArgs{
		ops:    ops,
		git:    g,
		spec:   RunSpec{CardID: "CMX-001"},
		tcx:    cmclient.TaskContext{Title: "Add the widget"},
		branch: "cm/cmx-001",
	}

	pushWIP(ctx, a)

	assert.False(t, remoteHasBranch(t, remote, "cm/cmx-001"), "no commits to push means no branch created")
	assert.Equal(t, 0, ops.count("ReportPush"), "no push means no report")
}

func TestBuildSkillToolPresentAndAbsent(t *testing.T) {
	root := t.TempDir()
	skillsDir := filepath.Join(root, "skills")
	require.NoError(t, os.MkdirAll(filepath.Join(skillsDir, "go-development"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillsDir, "go-development", "SKILL.md"),
		[]byte("---\nname: go-development\ndescription: Use for Go.\n---\nbody"), 0o644))

	// Present: a populated dir yields a tool.
	tool := buildSkillTool(RunSpec{CardID: "C1", TaskSkillsDir: skillsDir}, nil)
	require.NotNil(t, tool)
	assert.Equal(t, "skill", tool.Name())

	// Absent: no dir -> no tool (no-skills runs stay byte-identical).
	assert.Nil(t, buildSkillTool(RunSpec{CardID: "C1"}, nil))

	// Absent: explicit empty subset -> no tool.
	assert.Nil(t, buildSkillTool(RunSpec{CardID: "C1", TaskSkillsDir: skillsDir, TaskSkillsSet: true, TaskSkills: nil}, nil))
}

func TestWriteToolsForThreadsExtraEnv(t *testing.T) {
	t.Parallel()

	wt := writeToolsFor(nil, "", t.TempDir(), 60, []string{"TEST_EXTRA_VAR=hello-from-extra"}, nil, nil)

	var bash tools.Tool

	for _, tl := range wt {
		if tl.Name() == "bash" {
			bash = tl
		}
	}

	require.NotNil(t, bash, "writeToolsFor must include the bash tool")

	res, err := bash.Execute(context.Background(), map[string]any{"command": `printf '%s' "$TEST_EXTRA_VAR"`})
	require.NoError(t, err)
	assert.Equal(t, "hello-from-extra", res.Text, "extra env entries must reach the bash subprocess")
}

func TestRunFSMPassesVerifyEnvToWriteTools(t *testing.T) {
	t.Setenv("TEST_PASSTHROUGH_VAR", "resolved-value")
	t.Setenv("GITHUB_TOKEN", "denied-secret")

	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	var mainWriteTools *tools.Registry

	var writeToolsForDir func(string, tools.Tool) *tools.Registry

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		mainWriteTools = d.WriteTools
		writeToolsForDir = d.WriteToolsForDir

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)
	spec.Verify.Env = []string{"TEST_PASSTHROUGH_VAR", "GITHUB_TOKEN"}

	res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	require.NotNil(t, mainWriteTools)
	require.NotNil(t, writeToolsForDir)

	probe := `printf '%s|%s' "$TEST_PASSTHROUGH_VAR" "${GITHUB_TOKEN:-unset}"`

	for name, reg := range map[string]*tools.Registry{
		"main workspace": mainWriteTools,
		"per-dir":        writeToolsForDir(t.TempDir(), nil),
	} {
		bash, ok := reg.Get("bash")
		require.True(t, ok, name)

		out, err := bash.Execute(context.Background(), map[string]any{"command": probe})
		require.NoError(t, err, name)
		assert.Equal(t, "resolved-value|unset", out.Text,
			"%s: declared allowed name must resolve, denied name must stay absent", name)
	}
}

// captureStdout redirects os.Stdout for fn's duration and returns what was
// written to it. Safe alongside this file's other swapRunOrchestrator tests:
// none of them call t.Parallel, and Go never runs a serial test concurrently
// with another test in the same package, so the global os.Stdout swap cannot
// race a concurrent write from elsewhere in this suite.
func captureStdout(t *testing.T, fn func()) []byte {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	defer func() { _ = r.Close() }()

	orig := os.Stdout
	os.Stdout = w

	defer func() { os.Stdout = orig }()

	fn()

	require.NoError(t, w.Close())

	out, err := io.ReadAll(r)
	require.NoError(t, err)

	return out
}

// TestRunFSMWiresAttemptOrdinalIntoSeatDebugWriter pins the worker.go wiring
// site that builds Deps.SeatDebugWriter: it must be the real attempt.NewWriter
// wrapper carrying spec.Attempt, not a hardcoded 1. A hardcoded 1 would pass
// every other test in this suite (1 is the writer's untouched pass-through
// case, indistinguishable from "no attempt field at all") while silently
// losing the ordinal that separates a restarted container's transcript from
// its predecessor's.
func TestRunFSMWiresAttemptOrdinalIntoSeatDebugWriter(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	var seatDebug io.Writer

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		seatDebug = d.SeatDebugWriter

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)
	spec.Attempt = 2

	stdout := captureStdout(t, func() {
		res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
		require.NoError(t, err)
		assert.Equal(t, "completed", res.Reason)

		require.NotNil(t, seatDebug, "Deps.SeatDebugWriter must be wired")

		ev := events.Event{Seq: 1, Kind: events.ToolCallKind, Data: map[string]any{"tool": "bash"}}

		line, err := json.Marshal(ev)
		require.NoError(t, err)

		_, err = seatDebug.Write(append(line, '\n'))
		require.NoError(t, err)
	})

	var got map[string]any

	require.NoError(t, json.Unmarshal(bytes.TrimRight(stdout, "\n"), &got))
	assert.EqualValues(t, 2, got["attempt"],
		"the seat-debug writer must stamp this container's attempt ordinal, not a hardcoded 1")
}

// TestBuildRegistryFallbackPrecedence verifies that buildRegistry resolves the
// capable default with the correct precedence: spec.Model (trigger default_model)
// first, then spec.DefaultModel (serve-config), then config.DefaultCapableModel
// (compiled-in guard). With a nil Selection, the registry has an empty candidate
// pool so SelectByComplexity returns the capable default directly.
func TestBuildRegistryFallbackPrecedence(t *testing.T) {
	tests := []struct {
		name string
		spec RunSpec
		want string
	}{
		{
			name: "trigger default_model only",
			spec: RunSpec{Model: "payload/model"},
			want: "payload/model",
		},
		{
			name: "serve-config default only",
			spec: RunSpec{DefaultModel: "serve/default"},
			want: "serve/default",
		},
		{
			name: "trigger wins over serve-config",
			spec: RunSpec{Model: "payload/model", DefaultModel: "serve/default"},
			want: "payload/model",
		},
		{
			name: "empty spec falls back to compiled-in default",
			spec: RunSpec{},
			want: config.DefaultCapableModel,
		},
	}

	in := registry.SelectInput{Role: registry.RoleCoder, Tier: registry.TierSimple}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, faults := buildRegistry(tt.spec)
			require.Empty(t, faults)

			got := r.SelectByComplexity(in)
			assert.Equal(t, tt.want, got.Model,
				"buildRegistry capable default: want %q, got %q", tt.want, got.Model)
		})
	}
}

// TestBuildRegistryReadsTheRunsChannel: the card run's registry is built for
// the spec's channel, so on Claude Code it carries the orchestrator row's effort
// and keys the model list by Claude Code ID; the endpoint gets neither.
func TestBuildRegistryReadsTheRunsChannel(t *testing.T) {
	const window = 400000

	selection := &protocol.SelectionContext{
		Rows:   &protocol.ModelRows{Orchestrator: protocol.ModelRow{Models: []string{"claude-opus-5-5"}, Effort: "high"}},
		Models: []protocol.ModelInfo{{Slug: "claude-opus-5-5", ContextWindow: window}},
	}

	tests := []struct {
		name       string
		llmType    string
		wantEffort string
		wantWindow int
	}{
		{"claude code", protocol.LLMEndpointTypeClaudeCode, "high", window},
		{"endpoint", "", "", 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, faults := buildRegistry(RunSpec{LLMType: tt.llmType, Model: "opus", Selection: selection})
			require.Empty(t, faults)

			assert.Equal(t, tt.wantEffort, r.RowEffort(registry.RoleOrchestrator))
			assert.Equal(t, tt.wantWindow, r.ContextWindow("anthropic/claude-opus-5.5"))
		})
	}
}

// ladderSpec is a one-candidate payload with the given per-role ladders.
// mid/model carries 0.85 for both roles, so a complex request (built-in bar
// 0.82) is met directly, and a coder ladder raised to 0.99 (critical raised
// with it to keep the ladder monotone) forces a clamp to moderate.
func ladderSpec(bars map[string]map[string]float64) RunSpec {
	return RunSpec{Selection: &protocol.SelectionContext{
		Candidates: []protocol.CandidateModel{{
			Slug:                  "mid/model",
			PromptPricePerTok:     0.000001,
			CompletionPricePerTok: 0.000002,
			ContextWindow:         200000,
			CoderPrior:            0.85,
			ReviewerPrior:         0.85,
		}},
		TierBars: bars,
	}}
}

// TestBuildRegistryAppliesPayloadLaddersPerRole proves the ladders on the
// payload reach the registry buildRegistry returns, role by role: the
// registry-level tests never exercise buildRegistry, so a build that dropped
// the wire field would pass every test in that package while the admin page
// changed nothing.
func TestBuildRegistryAppliesPayloadLaddersPerRole(t *testing.T) {
	r, faults := buildRegistry(ladderSpec(map[string]map[string]float64{
		"coder": {"complex": 0.99, "critical": 0.99},
	}))
	require.Empty(t, faults)

	coder := r.SelectByComplexity(registry.SelectInput{Role: registry.RoleCoder, Tier: registry.TierComplex})
	require.True(t, coder.OK)
	assert.False(t, coder.AtBar(), "the raised coder bar must not be silently satisfied by the built-in ladder")
	assert.Equal(t, registry.TierModerate, coder.MetTier)

	reviewer := r.SelectByComplexity(registry.SelectInput{Role: registry.RoleReviewer, Tier: registry.TierComplex})
	require.True(t, reviewer.OK)
	assert.True(t, reviewer.AtBar(), "the reviewer ladder is not on the wire and stays built-in")
}

// TestBuildRegistryFallsBackPerRoleOnAnInvalidPayloadLadder proves an
// invalid ladder can no longer stop the worker: the role it belongs to runs
// on the built-in bars, the other role's ladder still applies, and the
// fault comes back for the card log.
func TestBuildRegistryFallsBackPerRoleOnAnInvalidPayloadLadder(t *testing.T) {
	r, faults := buildRegistry(ladderSpec(map[string]map[string]float64{
		"coder":    {"complex": 0.99, "critical": 0.99},
		"reviewer": {"simple": 0.90, "critical": 0.10}, // inverted: fails the monotone check
	}))
	require.Len(t, faults, 1)
	assert.Equal(t, "reviewer", faults[0].Role)
	assert.Contains(t, faults[0].Error(), "ladder must not decrease")

	coder := r.SelectByComplexity(registry.SelectInput{Role: registry.RoleCoder, Tier: registry.TierComplex})
	assert.Equal(t, registry.TierModerate, coder.MetTier, "the valid coder ladder still applies")

	reviewer := r.SelectByComplexity(registry.SelectInput{Role: registry.RoleReviewer, Tier: registry.TierComplex})
	assert.True(t, reviewer.AtBar(), "the failed reviewer ladder is the built-in bars")
}

// addLogs returns the message of every recorded AddLog call, in order.
func (s *stubOps) addLogs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []string

	for _, c := range s.log {
		if c.op != "AddLog" || len(c.args) != 2 {
			continue
		}

		if msg, ok := c.args[1].(string); ok {
			out = append(out, msg)
		}
	}

	return out
}

// TestLogLadderFaultsWritesOneCardLinePerRole pins the wording the operator
// reads on the card, one line per failed role, in fault order.
func TestLogLadderFaultsWritesOneCardLinePerRole(t *testing.T) {
	ops := newStubOps()
	faults := []registry.LadderFault{
		{Role: "coder", Reason: errors.New(`tier bars: unknown tier "epic"`)},
		{Role: "reviewer", Reason: errors.New("tier bars: ladder must not decrease: critical 0.1 is below complex 0.82")},
	}

	logLadderFaults(context.Background(), faults, ops, "CMX-001")

	lines := ops.addLogs()
	require.Len(t, lines, 2)
	assert.Equal(t, `selector: coder tier ladder from the payload did not validate (tier bars: unknown tier "epic") - using the built-in bars`, lines[0])
	assert.Equal(t, "selector: reviewer tier ladder from the payload did not validate (tier bars: ladder must not decrease: critical 0.1 is below complex 0.82) - using the built-in bars", lines[1])
}

// TestLogLadderFaultsWritesNothingWithoutFaults: no faults means no card line.
func TestLogLadderFaultsWritesNothingWithoutFaults(t *testing.T) {
	ops := newStubOps()
	logLadderFaults(context.Background(), nil, ops, "CMX-001")
	assert.Equal(t, 0, ops.count("AddLog"))
}

// TestRunLogsAnInvalidPayloadLadderOnTheCard proves the wiring in Run: the
// fault buildRegistry returns reaches the card before any phase runs, and
// the run itself proceeds (the orchestrator is swapped out and returns nil).
// The reachability preflight writes its own line beside it.
func TestRunLogsAnInvalidPayloadLadderOnTheCard(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newStubOps()

	swapRunOrchestrator(t, func(context.Context, orchestrator.Deps) error { return nil })

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)
	spec.Selection = &protocol.SelectionContext{
		TierBars: map[string]map[string]float64{"reviewer": {"simple": 0.90, "critical": 0.10}},
	}

	res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	lines := ops.addLogs()
	idx := slices.IndexFunc(lines, func(l string) bool {
		return strings.HasPrefix(l, "selector: reviewer tier ladder from the payload did not validate (")
	})
	require.NotEqual(t, -1, idx, "the ladder fault must land on the card; logs=%v", lines)
	assert.Contains(t, lines[idx], "ladder must not decrease")
	assert.True(t, strings.HasSuffix(lines[idx], ") - using the built-in bars"), "line=%q", lines[idx])
}

// TestLogReachabilityLogsCardOnlyWhenSomeTierIsUnreachable pins the worker-side
// gate on top of registry.Reachability: a catalog that clears every configured
// tier logs no card line at all, and a catalog that cannot reach any tier
// (nothing injected, so every request falls to the capable default) logs
// exactly one.
func TestLogReachabilityLogsCardOnlyWhenSomeTierIsUnreachable(t *testing.T) {
	catalog := llm.Catalog{
		{ID: "top/one", ContextLength: 200000, SupportedParameters: []string{"tools"}},
	}
	prior := new(0.95)
	priors := registry.Priors{Models: map[string]registry.PriorEntry{
		"top/one": {Coder: prior, Reviewer: prior},
	}}

	reachable := registry.NewRegistryFromParts(catalog, priors, nil, nil, "top/one")

	ops := newStubOps()
	logReachability(context.Background(), reachable, ops, "CMX-001")
	assert.Equal(t, 0, ops.count("AddLog"), "every tier reachable means no card log")

	unreachable := registry.NewRegistryFromParts(nil, registry.Priors{}, nil, nil, "top/one")

	ops2 := newStubOps()
	logReachability(context.Background(), unreachable, ops2, "CMX-001")
	assert.Equal(t, 1, ops2.count("AddLog"), "an unreachable tier logs exactly one card line")
}

// stubVerifyTool stands in for the orchestrator's verify tool. writeToolsFor
// must place whatever it is handed into the registry without knowing anything
// about it.
type stubVerifyTool struct{}

func (stubVerifyTool) Name() string { return "verify" }

func (stubVerifyTool) Schema() llm.Tool {
	return llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "verify"}}
}

func (stubVerifyTool) Execute(context.Context, map[string]any) (tools.Result, error) {
	return tools.Result{}, nil
}

// The coder's registry offers the verify tool when a command resolved, and does
// not when none did.
func TestWriteToolsRegisterVerifyToolWhenResolved(t *testing.T) {
	t.Parallel()

	var names []string
	for _, tl := range writeToolsFor(nil, "", t.TempDir(), 60, nil, nil, stubVerifyTool{}) {
		names = append(names, tl.Name())
	}

	assert.Contains(t, names, "verify", "a resolved verify command must reach the coder as a tool")
}

func TestWriteToolsOmitVerifyToolWhenUnresolved(t *testing.T) {
	t.Parallel()

	var names []string
	for _, tl := range writeToolsFor(nil, "", t.TempDir(), 60, nil, nil, nil) {
		names = append(names, tl.Name())
	}

	assert.NotContains(t, names, "verify", "a run with no resolvable verify command must offer no verify tool")
}

// --- image-declared read-only roots ---------------------------------------

// readRootsFixture mirrors the container layout: the clone lives in the
// workspace, the toolchain's dependency source lives in a sibling tree the
// workspace does not contain.
func readRootsFixture(t *testing.T) (ws, dep, depFile string) {
	t.Helper()

	base := t.TempDir()
	ws = filepath.Join(base, "workspace")
	dep = filepath.Join(base, "dep")

	require.NoError(t, os.MkdirAll(ws, 0o755))
	require.NoError(t, os.MkdirAll(dep, 0o755))

	depFile = filepath.Join(dep, "api.go")
	require.NoError(t, os.WriteFile(depFile, []byte("package dep // WIDGET\n"), 0o600))

	return ws, dep, depFile
}

func requireRipgrep(t *testing.T) {
	t.Helper()

	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep (rg) not installed")
	}
}

// TestReadRootsReachReadGrepAndGlob is the friction this wiring exists to
// remove: a phase with no shell must be able to read the dependency source it
// is planning against.
func TestReadRootsReachReadGrepAndGlob(t *testing.T) {
	t.Parallel()
	requireRipgrep(t)

	ws, dep, depFile := readRootsFixture(t)
	reg := tools.NewRegistry(readOnlyToolsWithRoots(nil, "", ws, []string{dep})...)

	read, ok := reg.Get("read")
	require.True(t, ok)

	res, err := read.Execute(context.Background(), map[string]any{"path": depFile})
	require.NoError(t, err, "read must resolve a declared read-only root")
	assert.Contains(t, res.Text, "WIDGET")

	grep, ok := reg.Get("grep")
	require.True(t, ok)

	res, err = grep.Execute(context.Background(), map[string]any{"pattern": "WIDGET", "path": dep})
	require.NoError(t, err, "grep must resolve a declared read-only root")
	assert.Contains(t, res.Text, "WIDGET")

	glob, ok := reg.Get("glob")
	require.True(t, ok)

	res, err = glob.Execute(context.Background(), map[string]any{"pattern": "*.go", "path": dep})
	require.NoError(t, err, "glob must resolve a declared read-only root")
	assert.Contains(t, res.Text, "api.go")
}

// TestAbsentDeclarationLeavesBehaviourUnchanged: an image that declares no
// roots behaves exactly as the harness default, refusal for refusal.
func TestAbsentDeclarationLeavesBehaviourUnchanged(t *testing.T) {
	t.Parallel()
	requireRipgrep(t)

	ws, dep, depFile := readRootsFixture(t)

	widened := tools.NewRegistry(readOnlyToolsWithRoots(nil, "", ws, nil)...)
	baseline := tools.NewRegistry(tools.ReadOnlyTools(ws)...)

	assert.ElementsMatch(t, toolNames(t, baseline), toolNames(t, widened),
		"an absent declaration must not change the read-only tool set")

	calls := map[string]map[string]any{
		"read": {"path": depFile},
		"grep": {"pattern": "WIDGET", "path": dep},
		"glob": {"pattern": "*.go", "path": dep},
	}

	for name, args := range calls {
		w, ok := widened.Get(name)
		require.True(t, ok, name)

		b, ok := baseline.Get(name)
		require.True(t, ok, name)

		_, wErr := w.Execute(context.Background(), args)
		_, bErr := b.Execute(context.Background(), args)

		require.Error(t, wErr, "%s must refuse the sibling tree when no roots are declared", name)
		require.Error(t, bErr, name)
		assert.Equal(t, bErr.Error(), wErr.Error(), "%s must refuse identically to the harness default", name)
	}
}

// TestWriteToolsAreNotWidened pins the security boundary: read where the
// operator permits, write only in the workspace. The bash tool has no path
// jail of its own - it is a shell, and the container is the boundary - so what
// is pinned for it is that its root is still the workspace.
func TestWriteToolsAreNotWidened(t *testing.T) {
	t.Parallel()

	ws, dep, depFile := readRootsFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(ws, "in-workspace.txt"), []byte("x"), 0o600))

	reg := tools.NewRegistry(writeToolsFor(nil, "", ws, 60, nil, []string{dep}, nil)...)

	read, ok := reg.Get("read")
	require.True(t, ok)

	_, err := read.Execute(context.Background(), map[string]any{"path": depFile})
	require.NoError(t, err, "the write phases read dependency source through the same roots")

	edit, ok := reg.Get("edit")
	require.True(t, ok)

	_, err = edit.Execute(context.Background(), map[string]any{
		"path": depFile, "old_string": "package dep", "new_string": "package hacked",
	})
	require.Error(t, err, "edit must stay confined to the workspace")

	write, ok := reg.Get("write")
	require.True(t, ok)

	newFile := filepath.Join(dep, "planted.go")

	_, err = write.Execute(context.Background(), map[string]any{"path": newFile, "content": "planted"})
	require.Error(t, err, "write must stay confined to the workspace")

	body, err := os.ReadFile(depFile)
	require.NoError(t, err)
	assert.Contains(t, string(body), "package dep", "the dependency tree must be untouched")
	assert.NoFileExists(t, newFile)

	bash, ok := reg.Get("bash")
	require.True(t, ok)

	out, err := bash.Execute(context.Background(), map[string]any{"command": "ls"})
	require.NoError(t, err)
	assert.Contains(t, out.Text, "in-workspace.txt", "bash must still run in the workspace root")
	assert.NotContains(t, out.Text, "api.go")
}

// TestReadRootsComeOnlyFromResolvedConfig: the roots the built tools carry are
// the resolved spec's and nothing else. Provenance is enforced by construction
// rather than asserted here - the value is read exactly once, in specFromEnv,
// so no card body, plan or model output has a path into it.
func TestReadRootsComeOnlyFromResolvedConfig(t *testing.T) {
	remote := setupBareRemote(t)
	wsParent := t.TempDir()
	ops := newFakeOps()

	declared := t.TempDir()
	depFile := filepath.Join(declared, "api.go")
	require.NoError(t, os.WriteFile(depFile, []byte("package dep // WIDGET\n"), 0o600))

	undeclared := t.TempDir()
	otherFile := filepath.Join(undeclared, "secret.go")
	require.NoError(t, os.WriteFile(otherFile, []byte("package other\n"), 0o600))

	var captured orchestrator.Deps

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		captured = d

		return nil
	})

	emit := events.NewEmitter(io.Discard, io.Discard)

	spec := baseSpec(t, remote, wsParent)
	spec.ReadOnlyRoots = []string{declared}

	res, err := Run(context.Background(), spec, ops, &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.Equal(t, "completed", res.Reason)

	assert.Equal(t, spec.ReadOnlyRoots, captured.ReadRoots,
		"the orchestrator's roots must be the resolved spec's list verbatim")

	require.NotNil(t, captured.PlanTools)

	_, ok := captured.PlanTools().Get("record_finding")
	assert.True(t, ok, "the planner's registry must carry the findings tool")

	_, ok = captured.ReadTools.Get("record_finding")
	assert.False(t, ok, "the shared read-only registry must not carry it: gate, review, verify-propose and mob planning seats all use it, and mob round 0 is blind")

	registries := map[string]*tools.Registry{
		"diagnosis": captured.ReadTools,
		"plan":      captured.PlanTools(),
		"write":     captured.WriteTools,
		"per-dir":   captured.WriteToolsForDir(filepath.Join(wsParent, "cmx-001"), nil),
	}

	for name, reg := range registries {
		require.NotNil(t, reg, name)

		read, ok := reg.Get("read")
		require.True(t, ok, name)

		_, err := read.Execute(context.Background(), map[string]any{"path": depFile})
		require.NoError(t, err, "%s: the declared root must resolve", name)

		_, err = read.Execute(context.Background(), map[string]any{"path": otherFile})
		require.Error(t, err, "%s: a tree that is not on the resolved list must stay refused", name)
	}
}

// captureReadRootsLog swaps slog.Default for a text handler writing to a
// buffer, restoring it on cleanup, and returns the buffer.
func captureReadRootsLog(t *testing.T) *strings.Builder {
	t.Helper()

	var buf strings.Builder

	prev := slog.Default()

	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	return &buf
}

// TestWriteToolsForLogsReadRootsOutcome: the harness drops a declared root it
// cannot resolve silently when it builds the tools, so this construction must
// say which roots survived and, for each one dropped, why - a mistyped prefix
// otherwise leaves an operator believing the phases can see a tree they can't.
func TestWriteToolsForLogsReadRootsOutcome(t *testing.T) {
	buf := captureReadRootsLog(t)

	present := t.TempDir()
	absent := filepath.Join(t.TempDir(), "never-created")

	writeToolsFor(orchestrator.NewReadRootsLog(), "CMX-001", t.TempDir(), 60, nil, []string{present, absent}, nil)

	logged := buf.String()
	assert.Contains(t, logged, present, "the surviving root must be logged as effective")
	assert.Contains(t, logged, absent, "the dropped root must be named")
	assert.Contains(t, logged, string(tools.DropReasonNonexistent), "the drop reason must be named")
}

// TestWriteToolsForLogsNothingWithNoDeclaration matches the pre-v0.19.0
// behavior of the logReadOnlyRoots function this replaces: an image that
// declares no roots gets no roots log line at all.
func TestWriteToolsForLogsNothingWithNoDeclaration(t *testing.T) {
	buf := captureReadRootsLog(t)

	writeToolsFor(orchestrator.NewReadRootsLog(), "CMX-001", t.TempDir(), 60, nil, nil, nil)

	assert.Empty(t, buf.String())
}

// TestReadOnlyToolsWithRootsLogsReadRootsOutcome mirrors the writeToolsFor
// coverage above for the plan/diagnosis read-only registry construction.
func TestReadOnlyToolsWithRootsLogsReadRootsOutcome(t *testing.T) {
	buf := captureReadRootsLog(t)

	present := t.TempDir()
	absent := filepath.Join(t.TempDir(), "never-created")

	readOnlyToolsWithRoots(orchestrator.NewReadRootsLog(), "CMX-001", t.TempDir(), []string{present, absent})

	logged := buf.String()
	assert.Contains(t, logged, present, "the surviving root must be logged as effective")
	assert.Contains(t, logged, absent, "the dropped root must be named")
	assert.Contains(t, logged, string(tools.DropReasonNonexistent), "the drop reason must be named")
}

// TestReadOnlyToolsWithRootsLogsNothingWithNoDeclaration mirrors
// TestWriteToolsForLogsNothingWithNoDeclaration for the read-only registry.
func TestReadOnlyToolsWithRootsLogsNothingWithNoDeclaration(t *testing.T) {
	buf := captureReadRootsLog(t)

	readOnlyToolsWithRoots(orchestrator.NewReadRootsLog(), "CMX-001", t.TempDir(), nil)

	assert.Empty(t, buf.String())
}

// TestSharedTrackerDedupesAcrossConstructionSites: runFSM builds exactly one
// ReadRootsLog per run and threads it into both writeToolsFor and
// readOnlyToolsWithRoots. In production both are called with the SAME
// (cardID, a.ws, a.spec.ReadOnlyRoots), so this proves the second call, not
// just repeat calls to the same function, is what the shared tracker
// suppresses.
func TestSharedTrackerDedupesAcrossConstructionSites(t *testing.T) {
	buf := captureReadRootsLog(t)

	rrLog := orchestrator.NewReadRootsLog()
	ws := t.TempDir()
	present := t.TempDir()

	writeToolsFor(rrLog, "CMX-001", ws, 60, nil, []string{present}, nil)
	require.NotEmpty(t, buf.String(), "the first construction must log")

	buf.Reset()
	readOnlyToolsWithRoots(rrLog, "CMX-001", ws, []string{present})
	assert.Empty(t, buf.String(),
		"the shared tracker must dedupe an identical outcome reached through a different construction site")
}

func TestRunFSMRedactorMasksTheOAuthToken(t *testing.T) {
	remote := setupBareRemote(t)

	var redact func(string) string

	swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
		redact = d.Redact

		return nil
	})

	spec := baseSpec(t, remote, t.TempDir())
	spec.LLMOAuthToken = "oat-secret-123"

	_, err := Run(context.Background(), spec, newFakeOps(), &scriptedLLM{}, events.NewEmitter(io.Discard, io.Discard), openStdin(t))
	require.NoError(t, err)
	require.NotNil(t, redact)
	assert.NotContains(t, redact("x oat-secret-123 y"), "oat-secret-123")
}

// TestMapFSMResultParksOnUsageLimit: a usage limit pushes WIP and reports the
// park with the reset time; the claim stays so CM's completed callback keeps it.
func TestMapFSMResultParksOnUsageLimit(t *testing.T) {
	reset := time.Date(2026, 11, 18, 7, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		reset time.Time
	}{
		{"with reset time", reset},
		{"without reset time", time.Time{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := setupBareRemote(t)
			wsParent := t.TempDir()
			ops := newFakeOps()

			swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
				require.NoError(t, os.WriteFile(filepath.Join(d.Cfg.Workspace, "wip.txt"), []byte("partial\n"), 0o644))

				return fmt.Errorf("orchestrator: %w", &orchestrator.PhaseError{
					Phase: "execute",
					Err:   &orchestrator.UsageLimitError{Window: "seven_day", ResetsAt: tt.reset},
				})
			})

			res, err := Run(context.Background(), baseSpec(t, remote, wsParent), ops, &scriptedLLM{},
				events.NewEmitter(io.Discard, io.Discard), openStdin(t))
			require.NoError(t, err)
			assert.Equal(t, "completed", res.Reason)

			assert.True(t, remoteHasBranch(t, remote, "cm/cmx-001"), "usage limit pushes WIP")
			assert.Equal(t, 0, ops.count("ReleaseCard"), "the claim stays for the completed callback")
			assert.Equal(t, 0, ops.count("CompleteTask"))

			require.Equal(t, 1, ops.count("ReportParked"))
			args := ops.argsOf("ReportParked")
			assert.Contains(t, args[1], "seven_day")

			assert.Equal(t, "seven_day", args[2])

			got, ok := args[3].(time.Time)
			require.True(t, ok)
			assert.True(t, tt.reset.Equal(got))
		})
	}
}

func swapCheckClaudeCode(t *testing.T, fn func(context.Context, *slog.Logger) error) {
	t.Helper()

	prev := checkClaudeCode
	checkClaudeCode = fn

	t.Cleanup(func() { checkClaudeCode = prev })
}

func claudeSpec(t *testing.T, remote, wsParent, token string) RunSpec {
	t.Helper()

	spec := baseSpec(t, remote, wsParent)
	spec.LLMType = protocol.LLMEndpointTypeClaudeCode
	spec.LLMOAuthToken = token
	spec.Model = "anthropic/claude-opus-5.5"

	return spec
}

func TestRunClaudeCodeNeedsAClaudeDefaultModel(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		defaultModel string
		wantErrModel string // "" = the run starts
	}{
		{"serve default is not a Claude model", "", "default/model", "default/model"},
		{"compiled-in fallback is not a Claude model", "", "", config.DefaultCapableModel},
		{"trigger default is not a Claude model", "openai/gpt-6", "claude-sonnet-5-5", "openai/gpt-6"},
		{"trigger default maps", "anthropic/claude-opus-5.5", "default/model", ""},
		{"serve default maps", "", "claude-sonnet-5-5", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checked := false

			swapCheckClaudeCode(t, func(context.Context, *slog.Logger) error {
				checked = true

				return nil
			})
			swapRunOrchestrator(t, func(context.Context, orchestrator.Deps) error { return nil })

			spec := claudeSpec(t, setupBareRemote(t), t.TempDir(), "t")
			spec.Model = tt.model
			spec.DefaultModel = tt.defaultModel

			ops := newFakeOps()
			_, err := Run(context.Background(), spec, ops, &scriptedLLM{}, events.NewEmitter(io.Discard, io.Discard), openStdin(t))

			if tt.wantErrModel == "" {
				require.NoError(t, err)
				assert.Contains(t, ops.ops(), "ClaimCard")

				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErrModel)
			assert.NotContains(t, ops.ops(), "ClaimCard")
			assert.False(t, checked, "the model check needs no claude binary")
		})
	}
}

func TestRunClaudeCodeStopsBeforeClaimWithoutTheBinary(t *testing.T) {
	errSentinel := errors.New("no claude")

	swapCheckClaudeCode(t, func(context.Context, *slog.Logger) error { return errSentinel })

	ops := newFakeOps()
	emit := events.NewEmitter(io.Discard, io.Discard)

	_, err := Run(context.Background(), claudeSpec(t, setupBareRemote(t), t.TempDir(), "t"), ops, &scriptedLLM{}, emit, openStdin(t))
	require.ErrorIs(t, err, errSentinel)
	assert.NotContains(t, ops.ops(), "ClaimCard")
}

func TestRunClaudeCodeNeedsAToken(t *testing.T) {
	called := false

	swapCheckClaudeCode(t, func(context.Context, *slog.Logger) error {
		called = true

		return nil
	})

	ops := newFakeOps()
	emit := events.NewEmitter(io.Discard, io.Discard)

	_, err := Run(context.Background(), claudeSpec(t, setupBareRemote(t), t.TempDir(), ""), ops, &scriptedLLM{}, emit, openStdin(t))
	require.Error(t, err)
	assert.NotContains(t, ops.ops(), "ClaimCard")
	assert.False(t, called)
}

func TestRunEndpointModeSkipsTheClaudeCheck(t *testing.T) {
	called := false

	swapCheckClaudeCode(t, func(context.Context, *slog.Logger) error {
		called = true

		return errors.New("must not run")
	})
	swapRunOrchestrator(t, func(context.Context, orchestrator.Deps) error { return nil })

	spec := baseSpec(t, setupBareRemote(t), t.TempDir())
	spec.LLMType = "openrouter"

	emit := events.NewEmitter(io.Discard, io.Discard)

	_, err := Run(context.Background(), spec, newFakeOps(), &scriptedLLM{}, emit, openStdin(t))
	require.NoError(t, err)
	assert.False(t, called)
}

func TestNewExecutorPicksByEndpointType(t *testing.T) {
	tests := []struct {
		name string
		spec RunSpec
		want any
	}{
		{"openrouter", RunSpec{LLMType: "openrouter"}, modelexec.Harness{}},
		{"claude_code", RunSpec{LLMType: protocol.LLMEndpointTypeClaudeCode, LLMOAuthToken: "t"}, &modelexec.Claude{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ex, err := newExecutor(tt.spec, []string{"PATH=/usr/bin"})
			require.NoError(t, err)
			assert.IsType(t, tt.want, ex)
		})
	}
}

func TestRunFSMWiresClaudeCodeMode(t *testing.T) {
	swapCheckClaudeCode(t, func(context.Context, *slog.Logger) error { return nil })

	tests := []struct {
		name     string
		llmType  string
		token    string
		wantCC   bool
		wantExec any
	}{
		{"claude_code", protocol.LLMEndpointTypeClaudeCode, "t", true, &modelexec.Claude{}},
		{"openrouter", "openrouter", "", false, modelexec.Harness{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got orchestrator.Deps

			swapRunOrchestrator(t, func(_ context.Context, d orchestrator.Deps) error {
				got = d

				return nil
			})

			spec := baseSpec(t, setupBareRemote(t), t.TempDir())
			spec.LLMType = tt.llmType
			spec.LLMOAuthToken = tt.token
			spec.Model = "anthropic/claude-opus-5.5"

			emit := events.NewEmitter(io.Discard, io.Discard)

			_, err := Run(context.Background(), spec, newFakeOps(), &scriptedLLM{}, emit, openStdin(t))
			require.NoError(t, err)
			assert.Equal(t, tt.wantCC, got.Cfg.ClaudeCode)
			assert.IsType(t, tt.wantExec, got.Executor)
		})
	}
}

func TestNewExecutorTakesClaudeEffortFromTheEndpoint(t *testing.T) {
	var (
		got    modelexec.ClaudeConfig
		called int
	)

	orig := newClaude
	newClaude = func(cfg modelexec.ClaudeConfig) (*modelexec.Claude, error) {
		called++
		got = cfg

		return orig(cfg)
	}

	t.Cleanup(func() { newClaude = orig })

	tests := []struct {
		name      string
		llmEffort string
		want      string
	}{
		{"endpoint effort wins over serve's reasoning effort", "high", "high"},
		{"no endpoint effort sends none", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, called = modelexec.ClaudeConfig{Effort: "unset"}, 0
			spec := RunSpec{
				LLMType: protocol.LLMEndpointTypeClaudeCode, LLMOAuthToken: "t",
				LLMEffort: tt.llmEffort, ReasoningEffort: "low",
			}

			_, err := newExecutor(spec, []string{"PATH=/usr/bin"})
			require.NoError(t, err)
			require.Equal(t, 1, called)
			assert.Equal(t, tt.want, got.Effort)
		})
	}
}

func TestNewExecutorPassesCAAndScrubbedEnvToClaude(t *testing.T) {
	var got modelexec.ClaudeConfig

	called := 0
	orig := newClaude
	newClaude = func(cfg modelexec.ClaudeConfig) (*modelexec.Claude, error) {
		called++
		got = cfg

		return orig(cfg)
	}

	t.Cleanup(func() { newClaude = orig })

	spec := RunSpec{LLMType: protocol.LLMEndpointTypeClaudeCode, LLMOAuthToken: "t", CACertFile: "/run/cm-ca/ca.crt", BashTimeoutMax: 300}

	_, err := newExecutor(spec, []string{"PATH=/usr/bin"})
	require.NoError(t, err)
	require.Equal(t, 1, called)
	assert.Contains(t, got.Env, "NODE_EXTRA_CA_CERTS=/run/cm-ca/ca.crt")
	assert.Contains(t, got.Env, "PATH=/usr/bin")
	assert.Contains(t, got.Env, "BASH_MAX_TIMEOUT_MS=300000")

	called = 0

	_, err = newExecutor(RunSpec{LLMType: "openrouter", CACertFile: "/run/cm-ca/ca.crt"}, []string{"PATH=/usr/bin"})
	require.NoError(t, err)
	assert.Zero(t, called)
}

func TestMapFSMResultStopCause(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		endSession bool
		want       string
	}{
		{"done", nil, false, protocol.StopCauseDone},
		{"review cap", &orchestrator.ReviewParkedError{}, false, protocol.StopCauseReviewParked},
		{"review park without a model", &orchestrator.ReviewParkedError{NoModel: true}, false, protocol.StopCauseNoModel},
		{"gates", &orchestrator.GatesParkedError{}, false, protocol.StopCauseGatesParked},
		{"budget", &orchestrator.BudgetExceededError{Spent: 5, Max: 5}, false, protocol.StopCauseBudgetExceeded},
		{"context", &orchestrator.ContextLimitError{}, false, protocol.StopCauseContextLimit},
		{"turns", &orchestrator.MaxTurnsError{}, false, protocol.StopCauseMaxTurns},
		{"usage limit", &orchestrator.UsageLimitError{}, false, protocol.StopCauseUsageLimit},
		{"toolchain", &orchestrator.ToolchainMissingError{}, false, protocol.StopCauseToolchainMissing},
		{"no model", &orchestrator.NoModelError{}, false, protocol.StopCauseNoModel},
		{"verify", &orchestrator.VerifyParkedError{}, false, protocol.StopCauseVerifyParked},
		{"empty subtask", &orchestrator.EmptySubtaskError{}, false, protocol.StopCauseEmptySubtask},
		{"split", &orchestrator.SplitOverflowError{}, false, protocol.StopCauseSplitOverflow},
		{"end session", errors.New("canceled mid-turn"), true, protocol.StopCauseEnded},
		{"generic", errors.New("boom"), false, protocol.StopCauseError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			remote := setupBareRemote(t)
			ws := filepath.Join(t.TempDir(), "ws")

			g := NewGit(ws, "", "", "")
			ctx := context.Background()

			require.NoError(t, g.Clone(ctx, remote, "main"))
			require.NoError(t, g.CreateBranch(ctx, "cm/cmx-001"))
			g.SetBranchPolicy("cm/cmx-001", "main", "main")

			var end atomic.Bool

			end.Store(tc.endSession)

			a := fsmArgs{
				ops:        newFakeOps(),
				git:        g,
				spec:       RunSpec{CardID: "CMX-001"},
				branch:     "cm/cmx-001",
				endSession: &end,
			}

			res, _ := mapFSMResult(ctx, a, func(s string) string { return s }, tc.err)
			assert.Equal(t, tc.want, res.Cause)
		})
	}
}

func TestReleaseWithErrorReportsErrorCause(t *testing.T) {
	res, err := releaseWithError(context.Background(), newFakeOps(), "CMX-001", errors.New("clone failed"))
	require.Error(t, err)
	assert.Equal(t, protocol.StopCauseError, res.Cause)
}
