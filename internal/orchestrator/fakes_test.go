package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/llm"
	"github.com/mhersson/contextmatrix-harness/tools"
	"github.com/stretchr/testify/require"
)

// fakeOps is a scripted implementation of the Ops interface. It records every
// call in order so tests can assert sequencing, and exposes programmable
// returns for the methods the tests exercise. Add per-method error fields as
// needed; nil means success.
type fakeOps struct {
	mu    sync.Mutex
	calls []string

	taskContext cmclient.TaskContext
	taskCtxErr  error

	// taskContexts scripts GetTaskContext per card ID (resume-restore tests):
	// when the requested cardID has an entry, it wins over taskContext/
	// taskCtxErr and always returns a nil error. Absent entries fall back to
	// the single-value taskContext/taskCtxErr behaviour above.
	taskContexts map[string]cmclient.TaskContext

	// cardState, when set, is the parent card's board state under CM's default
	// transitions: TransitionCard and StartReview move it and refuse a move the
	// default board does not allow, as CM does. A same-state move is a no-op.
	cardState string

	setPhaseErr           error
	addLogErr             error
	claimErr              error
	updateBodyErr         error
	releaseCardErr        error
	completeTaskErr       error
	completeTaskSummaries []string

	// rejectLogAfterRelease mirrors CM's add_log claim gate: the server rejects
	// a log write against an unclaimed card, so a note written after
	// ReleaseCard never reaches the board. Opt in and AddLog fails - and does
	// NOT append to logs - once ReleaseCard has run, so a test can prove a line
	// actually landed rather than merely that AddLog was called.
	rejectLogAfterRelease bool
	released              bool

	// logs captures every AddLog message (verbatim) so model-selection tests can
	// assert the activity feed received the expected entry.
	logs []string

	// bodyUpdates captures every UpdateCardBody body (verbatim) so history tests
	// can assert the parent card accumulated the expected sections.
	bodyUpdates []string

	// bodyByCard holds the most recent UpdateCardBody body per card ID, so
	// tests can assert subtask vs parent bodies independently.
	bodyByCard map[string]string

	// IncrementReviewAttempts scripting: reviewAttempts seeds the counter; each
	// call increments it and returns the new running total, mirroring the server
	// semantics (the card's persisted review_attempts plus this increment).
	reviewAttempts int

	// incrementErr, when non-nil, fails IncrementReviewAttempts calls - used to
	// drive the server-ceiling rejection path. incrementErrAfter is how many
	// calls succeed before it starts firing: the zero value fails every call,
	// 1 lets the first through and rejects the rest. incrementCalls counts every
	// call, successful or not, and is independent of the seeded reviewAttempts
	// running total.
	incrementErr      error
	incrementErrAfter int
	incrementCalls    int

	// CreateCard scripting: createdIDs supplies the returned card ID per call
	// (index-aligned to call order); when exhausted, IDs fall back to NEW-<n>.
	// createCardArgs captures every CreateCard invocation for dependency-edge
	// assertions. createCardErr fails every call; nil = success.
	createdIDs     []string
	createCardArgs []createCardCall
	createCardErr  error

	// CreateTopLevelCard scripting: mirrors CreateCard's pattern minus parent.
	// createdTopLevelIDs supplies the returned card ID per call (index-aligned
	// to call order); when exhausted, IDs fall back to FOLLOWUP-<n>.
	// createTopLevelCardErr fails calls once createTopLevelCardErrAfter calls
	// have already succeeded (0 = fail every call), mirroring incrementErrAfter.
	createdTopLevelIDs         []string
	createTopLevelCardArgs     []createTopLevelCardCall
	createTopLevelCardErr      error
	createTopLevelCardErrAfter int

	// SetAutonomous scripting: setAutonomousCalls captures every call
	// (index-aligned to call order); setAutonomousErr fails every call.
	setAutonomousCalls []setAutonomousCall
	setAutonomousErr   error

	// SubtaskStates scripting.
	subtaskStates    []cmclient.SubtaskState
	subtaskStatesErr error

	// ReportPush scripting: reportPushURLs captures the pr_url passed on each
	// call so integrate tests can assert the PR URL flowing through.
	reportPushURLs []string

	// ReportModelOutcomes scripting: reportOutcomes captures each call's outcome
	// rows (index-aligned to call order); reportOutcomesErr fails every call.
	reportOutcomes    [][]cmclient.ModelOutcome
	reportOutcomesErr error

	// ReportUsage scripting: usageReports captures the full report on each call
	// so tests can assert the used-model fallback and the phase/step/duration
	// telemetry; reportUsageErr fails every call; reportUsageTotal is returned
	// on success.
	usageReports     []cmclient.UsageReport
	reportUsageErr   error
	reportUsageTotal float64

	// blacklistedReasons captures the reason passed on each BlacklistModel call
	// (index-aligned to call order) so tests can assert the reason reaching CM,
	// not just that a call happened.
	blacklistedReasons []string
}

// createCardCall is a recorded CreateCard invocation.
type createCardCall struct {
	project   string
	parent    string
	title     string
	body      string
	dependsOn []string
}

// createTopLevelCardCall is a recorded CreateTopLevelCard invocation.
type createTopLevelCardCall struct {
	project   string
	title     string
	body      string
	dependsOn []string
}

// setAutonomousCall is a recorded SetAutonomous invocation.
type setAutonomousCall struct {
	cardID     string
	autonomous bool
}

func (f *fakeOps) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, call)
}

// recorded returns a copy of the call log.
func (f *fakeOps) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.calls))
	copy(out, f.calls)

	return out
}

func (f *fakeOps) ClaimCard(_ context.Context, cardID string) error {
	f.record("ClaimCard:" + cardID)

	return f.claimErr
}

func (f *fakeOps) Heartbeat(_ context.Context, cardID string) error {
	f.record("Heartbeat:" + cardID)

	return nil
}

func (f *fakeOps) GetTaskContext(_ context.Context, cardID string, _ bool) (cmclient.TaskContext, error) {
	f.record("GetTaskContext:" + cardID)

	f.mu.Lock()
	tc, ok := f.taskContexts[cardID]
	f.mu.Unlock()

	if ok {
		return tc, nil
	}

	return f.taskContext, f.taskCtxErr
}

func (f *fakeOps) CreateCard(_ context.Context, project, parent, title, body string, dependsOn []string) (string, error) {
	f.mu.Lock()
	idx := len(f.createCardArgs)
	f.createCardArgs = append(f.createCardArgs, createCardCall{
		project:   project,
		parent:    parent,
		title:     title,
		body:      body,
		dependsOn: append([]string(nil), dependsOn...),
	})
	f.mu.Unlock()

	f.record(fmt.Sprintf("CreateCard:%s/%s/%s", project, parent, title))

	if f.createCardErr != nil {
		return "", f.createCardErr
	}

	if idx < len(f.createdIDs) {
		return f.createdIDs[idx], nil
	}

	return fmt.Sprintf("NEW-%d", idx+1), nil
}

func (f *fakeOps) CreateTopLevelCard(_ context.Context, project, title, body string, dependsOn []string) (string, error) {
	f.mu.Lock()
	idx := len(f.createTopLevelCardArgs)
	f.createTopLevelCardArgs = append(f.createTopLevelCardArgs, createTopLevelCardCall{
		project:   project,
		title:     title,
		body:      body,
		dependsOn: append([]string(nil), dependsOn...),
	})
	f.mu.Unlock()

	f.record(fmt.Sprintf("CreateTopLevelCard:%s/%s", project, title))

	if f.createTopLevelCardErr != nil && idx >= f.createTopLevelCardErrAfter {
		return "", f.createTopLevelCardErr
	}

	if idx < len(f.createdTopLevelIDs) {
		return f.createdTopLevelIDs[idx], nil
	}

	return fmt.Sprintf("FOLLOWUP-%d", idx+1), nil
}

func (f *fakeOps) SetAutonomous(_ context.Context, cardID string, autonomous bool) error {
	f.mu.Lock()
	f.setAutonomousCalls = append(f.setAutonomousCalls, setAutonomousCall{cardID: cardID, autonomous: autonomous})
	f.mu.Unlock()

	f.record("SetAutonomous:" + cardID)

	return f.setAutonomousErr
}

func (f *fakeOps) SetPhase(_ context.Context, cardID, phase string) error {
	f.record("SetPhase:" + phase)

	return f.setPhaseErr
}

func (f *fakeOps) UpdateCardBody(_ context.Context, cardID, body string) error {
	f.mu.Lock()

	f.bodyUpdates = append(f.bodyUpdates, body)
	if f.bodyByCard == nil {
		f.bodyByCard = map[string]string{}
	}

	f.bodyByCard[cardID] = body
	f.mu.Unlock()

	f.record("UpdateCardBody:" + cardID)

	return f.updateBodyErr
}

// lastBody returns the most recent UpdateCardBody body, or "" if none.
func (f *fakeOps) lastBody() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.bodyUpdates) == 0 {
		return ""
	}

	return f.bodyUpdates[len(f.bodyUpdates)-1]
}

// bodyFor returns the most recent UpdateCardBody body written for cardID, or ""
// if none.
func (f *fakeOps) bodyFor(cardID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.bodyByCard[cardID]
}

func (f *fakeOps) TransitionCard(_ context.Context, cardID, state string) error {
	f.record("TransitionCard:" + state)

	return f.moveCard(state)
}

func (f *fakeOps) StartReview(_ context.Context, cardID string) error {
	f.record("StartReview:" + cardID)

	return f.moveCard("review")
}

// defaultTransitions is CM's default .board.yaml transition table.
var defaultTransitions = map[string][]string{
	"todo":        {"in_progress", "not_planned"},
	"in_progress": {"blocked", "review", "todo"},
	"blocked":     {"in_progress", "todo"},
	"review":      {"done", "in_progress"},
	"done":        {"todo"},
	"stalled":     {"todo", "in_progress"},
	"not_planned": {"todo"},
}

// moveCard applies a transition to cardState when the fake models it.
func (f *fakeOps) moveCard(to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.cardState == "" || f.cardState == to {
		return nil
	}

	if !slices.Contains(defaultTransitions[f.cardState], to) {
		return fmt.Errorf("cannot transition from %q to %q; valid targets: %v", f.cardState, to, defaultTransitions[f.cardState])
	}

	f.cardState = to

	return nil
}

func (f *fakeOps) IncrementReviewAttempts(_ context.Context, cardID string) (int, error) {
	f.record("IncrementReviewAttempts:" + cardID)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.incrementCalls++

	if f.incrementErr != nil && f.incrementCalls > f.incrementErrAfter {
		return 0, f.incrementErr
	}

	f.reviewAttempts++

	return f.reviewAttempts, nil
}

func (f *fakeOps) SubtaskStates(_ context.Context, project, parentID string) ([]cmclient.SubtaskState, error) {
	f.record(fmt.Sprintf("SubtaskStates:%s/%s", project, parentID))

	return f.subtaskStates, f.subtaskStatesErr
}

func (f *fakeOps) AddLog(_ context.Context, cardID, message string) error {
	f.record("AddLog:" + message)

	f.mu.Lock()
	rejected := f.rejectLogAfterRelease && f.released

	if !rejected {
		f.logs = append(f.logs, message)
	}
	f.mu.Unlock()

	if rejected {
		return fmt.Errorf("add_log: card %s is not claimed; add_log requires an active claim", cardID)
	}

	return f.addLogErr
}

// loggedContains reports whether any AddLog message contains sub.
func (f *fakeOps) loggedContains(sub string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, m := range f.logs {
		if strings.Contains(m, sub) {
			return true
		}
	}

	return false
}

func (f *fakeOps) ReportUsage(_ context.Context, cardID string, u cmclient.UsageReport) (float64, error) {
	f.mu.Lock()
	f.usageReports = append(f.usageReports, u)
	f.mu.Unlock()

	f.record("ReportUsage:" + cardID)

	return f.reportUsageTotal, f.reportUsageErr
}

// lastUsageReport returns the most recent ReportUsage payload (zero value when
// none), so tests can assert the reported model and phase/step/duration
// telemetry.
func (f *fakeOps) lastUsageReport() cmclient.UsageReport {
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.usageReports) == 0 {
		return cmclient.UsageReport{}
	}

	return f.usageReports[len(f.usageReports)-1]
}

func (f *fakeOps) ReportPush(_ context.Context, cardID, branch, prURL string) error {
	f.mu.Lock()
	f.reportPushURLs = append(f.reportPushURLs, prURL)
	f.mu.Unlock()

	f.record("ReportPush:" + cardID)

	return nil
}

func (f *fakeOps) BlacklistModel(_ context.Context, cardID, model, reason string) error {
	f.record(fmt.Sprintf("BlacklistModel:%s/%s", cardID, model))

	f.mu.Lock()
	f.blacklistedReasons = append(f.blacklistedReasons, reason)
	f.mu.Unlock()

	return nil
}

// blacklistReasons returns a copy of the reasons passed to every BlacklistModel
// call, in call order.
func (f *fakeOps) blacklistReasons() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.blacklistedReasons))
	copy(out, f.blacklistedReasons)

	return out
}

func (f *fakeOps) CompleteTask(_ context.Context, cardID, summary string) error {
	f.record("CompleteTask:" + cardID)

	f.mu.Lock()
	f.completeTaskSummaries = append(f.completeTaskSummaries, summary)
	f.mu.Unlock()

	return f.completeTaskErr
}

func (f *fakeOps) ReleaseCard(_ context.Context, cardID string) error {
	f.record("ReleaseCard:" + cardID)

	f.mu.Lock()
	f.released = true
	f.mu.Unlock()

	return f.releaseCardErr
}

// ReportModelOutcomes enforces CM's row contract (mirroring
// internal/opstore/sqlite/outcomes.go's RecordModelOutcomes validation, post
// the solo-outcome relaxation to n_candidates >= 1) so a caller that ever
// assembles a malformed row fails the test right here instead of the fake
// silently accepting it: model must be non-empty, result one of
// win/loss/failed, n_candidates >= 1. A violation is returned as an error
// WITHOUT recording the batch, matching the real store's all-or-nothing
// transaction - so even a best-effort caller that only warns on the error
// leaves no row behind for reportOutcomes assertions to see, and the test
// fails on the missing row.
func (f *fakeOps) ReportModelOutcomes(_ context.Context, cardID string, outcomes []cmclient.ModelOutcome) error {
	for i, o := range outcomes {
		if o.Model == "" {
			return fmt.Errorf("fakeOps.ReportModelOutcomes: row %d: model required", i)
		}

		if o.Result != "win" && o.Result != "loss" && o.Result != "failed" {
			return fmt.Errorf("fakeOps.ReportModelOutcomes: row %d: invalid result %q", i, o.Result)
		}

		if o.NCandidates < 1 {
			return fmt.Errorf("fakeOps.ReportModelOutcomes: row %d: n_candidates must be >= 1, got %d", i, o.NCandidates)
		}
	}

	f.mu.Lock()
	f.reportOutcomes = append(f.reportOutcomes, outcomes)
	f.mu.Unlock()

	f.record("ReportModelOutcomes:" + cardID)

	return f.reportOutcomesErr
}

// compile-time assertion that the fake satisfies the consumer interface.
var _ Ops = (*fakeOps)(nil)

// fakeGit is a scripted implementation of the GitOps interface. It records every
// call in order so tests can assert sequencing, and exposes programmable returns
// for the methods the execute phase exercises. Only the methods the execute
// phase calls carry interesting behaviour; the rest record and return zero.
type fakeGit struct {
	mu    sync.Mutex
	calls []string

	// WorktreeState scripting: successive fingerprints, the last one repeating;
	// worktreeStateErr fails the read.
	worktreeStates   []string
	worktreeStateErr error

	// CommitWithMessage scripting: committed is the returned "something was
	// committed" flag; commitErr fails the call. commitMsgs captures each
	// message passed so tests can assert the extracted commit line.
	committed  bool
	commitErr  error
	commitMsgs []string

	// headAfterFixup, when set, is the SHA a successful CommitFixup advances
	// headSHA to, so a test can tell a head read before the fixup from one read
	// after it.
	headAfterFixup string

	// Push scripting: pushErr fails the call; pushBranches captures each branch.
	pushErr      error
	pushBranches []string

	// LastCommitTouching scripting: lastCommitTarget is the returned target SHA
	// (empty -> the caller falls back to HEAD); lastCommitPaths captures the path
	// set passed on each call so tests can assert the fixup targeting input.
	lastCommitTarget string
	lastCommitPaths  [][]string

	// Integrate-phase scripting.
	remoteTip      string // RemoteTip return ("" -> plain push path / absent branch)
	remoteTipErr   error  // RemoteTip error (resume probe failure -> fatal)
	rebaseErr      error  // RebaseAutosquash return (ErrRebaseConflict -> fallback)
	mergeBaseValue string // MergeBase return

	// Resume-phase scripting: fetchErr/checkoutErr drive the transient-failure
	// fatal paths (the branch exists per remoteTip, but fetch/checkout fail).
	// leaseBranches/leaseTips capture each ForcePushWithLease branch and expected
	// tip (index-aligned) so first-push-lease tests can assert the exact values
	// reaching the git layer. leasePushErr fails the push, for callers that must
	// restore the local tree rather than leave it split from the remote.
	fetchErr      error
	checkoutErr   error
	leaseBranches []string
	leaseTips     []string
	leasePushErr  error

	// Diff/Head scripting: diffBases captures the base of each Diff call in order
	// so delta-review tests can assert round 1 diffs the base branch and later
	// rounds diff the captured reviewed head. headSHA is what Head returns; the
	// default "" preserves the no-snapshot behaviour the other review tests rely on.
	diffBases []string
	headSHA   string
	// diffByBase scripts the text Diff returns, keyed by the base it was called
	// with; diffValue is the fallback for a base not in the map. The zero value
	// of both (nil map, "" fallback) preserves the "" every existing test relies
	// on, so this is additive.
	diffByBase map[string]string
	diffValue  string
	// headSHAs scripts successive Head returns (the last one repeating), for
	// tests that must tell one point in the run from another - a head captured
	// before a commit from the same head read after it. Empty falls back to
	// headSHA, the single-value form every other test uses.
	headSHAs []string
	// headErr fails the read, for callers that must degrade rather than treat an
	// unknown head as a known one.
	headErr error
	// headErrs fails ONE read: it is indexed by the Head call ordinal (nil, or
	// past the end, means that call succeeds), for callers whose behaviour turns
	// on a single unreadable head mid-run rather than on a repo that can never
	// report one. headCalls is that ordinal.
	headErrs  []error
	headCalls int

	// Worktree/branch lifecycle scripting (Best-of-N candidate fan-out):
	// worktreeErr fails AddWorktree and RemoveWorktree; deleteBranchErr fails
	// DeleteBranch; hardResetErr fails HardReset; mixedResetErr fails
	// MixedReset. removedWorktrees, deletedBranches, and hardResetRefs capture
	// each call's argument, in order.
	worktreeErr      error
	deleteBranchErr  error
	hardResetErr     error
	mixedResetErr    error
	removedWorktrees []string
	deletedBranches  []string
	hardResetRefs    []string

	// AddInfoExclude scripting: infoExcludes captures each pattern passed so
	// fan-out tests can assert the candidate-worktree exclude was written;
	// infoExcludeErr fails every call.
	infoExcludes   []string
	infoExcludeErr error

	// UntrackedFiles scripting: untrackedFiles holds successive listings by
	// call ordinal, the last one repeating; untrackedErrs fails ONE listing by
	// the same ordinal (nil, or past the end, means that call succeeds).
	// removedFiles captures each RemoveFiles call's paths; removeFilesErr fails
	// every call.
	untrackedFiles [][]string
	untrackedErrs  []error
	untrackedCalls int
	removedFiles   [][]string
	removeFilesErr error
}

// assertErr builds a sentinel error for fake scripting in tests.
func assertErr(msg string) error { return errors.New(msg) }

func (g *fakeGit) record(call string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.calls = append(g.calls, call)
}

// recorded returns a copy of the call log.
func (g *fakeGit) recorded() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	out := make([]string, len(g.calls))
	copy(out, g.calls)

	return out
}

func (g *fakeGit) CommitWithMessage(_ context.Context, message string) (bool, error) {
	g.mu.Lock()
	g.commitMsgs = append(g.commitMsgs, message)
	g.mu.Unlock()

	g.record("CommitWithMessage")

	return g.committed, g.commitErr
}

func (g *fakeGit) Push(_ context.Context, branch string) error {
	g.mu.Lock()
	g.pushBranches = append(g.pushBranches, branch)
	g.mu.Unlock()

	g.record("Push:" + branch)

	return g.pushErr
}

func (g *fakeGit) ForcePushWithLease(_ context.Context, branch, expectedTip string) error {
	g.mu.Lock()
	g.leaseBranches = append(g.leaseBranches, branch)
	g.leaseTips = append(g.leaseTips, expectedTip)
	g.mu.Unlock()

	g.record("ForcePushWithLease:" + branch)

	return g.leasePushErr
}

func (g *fakeGit) Fetch(_ context.Context, ref string) error {
	g.record("Fetch:" + ref)

	return g.fetchErr
}

func (g *fakeGit) RemoteTip(_ context.Context, branch string) (string, error) {
	g.record("RemoteTip:" + branch)

	return g.remoteTip, g.remoteTipErr
}

func (g *fakeGit) MergeBase(_ context.Context, a, b string) (string, error) {
	g.record("MergeBase")

	return g.mergeBaseValue, nil
}

func (g *fakeGit) CommitFixup(_ context.Context, target string) (bool, error) {
	g.record("CommitFixup:" + target)

	if g.headAfterFixup != "" && g.committed {
		g.mu.Lock()
		g.headSHA = g.headAfterFixup
		g.mu.Unlock()
	}

	return g.committed, g.commitErr
}

func (g *fakeGit) LastCommitTouching(_ context.Context, paths []string) (string, error) {
	g.mu.Lock()
	g.lastCommitPaths = append(g.lastCommitPaths, append([]string(nil), paths...))
	g.mu.Unlock()

	g.record("LastCommitTouching")

	return g.lastCommitTarget, nil
}

func (g *fakeGit) RebaseAutosquash(_ context.Context, onto string) error {
	g.record("RebaseAutosquash:" + onto)

	return g.rebaseErr
}

func (g *fakeGit) SoftReset(_ context.Context, to string) error {
	g.record("SoftReset:" + to)

	return nil
}

func (g *fakeGit) Head(_ context.Context) (string, error) {
	g.record("Head")

	g.mu.Lock()
	defer g.mu.Unlock()

	n := g.headCalls
	g.headCalls++

	if g.headErr != nil {
		return "", g.headErr
	}

	sha := g.headSHA

	if len(g.headSHAs) > 0 {
		sha = g.headSHAs[0]
		if len(g.headSHAs) > 1 {
			g.headSHAs = g.headSHAs[1:]
		}
	}

	if n < len(g.headErrs) && g.headErrs[n] != nil {
		return "", g.headErrs[n]
	}

	return sha, nil
}

// assertOrder fails the test unless the named calls appear in g's recorded log
// in the given relative order (gaps allowed). Missing calls fail too.
func (g *fakeGit) assertOrder(t *testing.T, names ...string) {
	t.Helper()

	calls := g.recorded()
	prev := -1

	for _, n := range names {
		idx := indexOfCall(calls, n)
		if idx < 0 {
			t.Fatalf("expected call %q not recorded; git=%v", n, calls)
		}

		if idx <= prev {
			t.Fatalf("call %q out of order; git=%v", n, calls)
		}

		prev = idx
	}
}

func (g *fakeGit) Checkout(_ context.Context, ref string) error {
	g.record("Checkout:" + ref)

	return g.checkoutErr
}

func (g *fakeGit) Diff(_ context.Context, base string) (string, error) {
	g.mu.Lock()
	g.diffBases = append(g.diffBases, base)
	v, ok := g.diffByBase[base]
	g.mu.Unlock()

	g.record("Diff")

	if ok {
		return v, nil
	}

	return g.diffValue, nil
}

func (g *fakeGit) AddWorktree(_ context.Context, path, branch, startRef string) error {
	g.record("AddWorktree:" + branch)

	return g.worktreeErr
}

func (g *fakeGit) RemoveWorktree(_ context.Context, path string) error {
	g.mu.Lock()
	g.removedWorktrees = append(g.removedWorktrees, path)
	g.mu.Unlock()

	g.record("RemoveWorktree:" + path)

	return g.worktreeErr
}

func (g *fakeGit) DeleteBranch(_ context.Context, name string) error {
	g.mu.Lock()
	g.deletedBranches = append(g.deletedBranches, name)
	g.mu.Unlock()

	g.record("DeleteBranch:" + name)

	return g.deleteBranchErr
}

func (g *fakeGit) HardReset(_ context.Context, ref string) error {
	g.mu.Lock()
	g.hardResetRefs = append(g.hardResetRefs, ref)
	g.mu.Unlock()

	g.record("HardReset:" + ref)

	return g.hardResetErr
}

func (g *fakeGit) MixedReset(_ context.Context, ref string) error {
	g.record("MixedReset:" + ref)

	return g.mixedResetErr
}

func (g *fakeGit) DiffStat(_ context.Context, base string) (string, error) {
	g.record("DiffStat")

	return "", nil
}

func (g *fakeGit) DisableAutoGC(_ context.Context) error {
	g.record("DisableAutoGC")

	return nil
}

// WorktreeState returns the scripted fingerprints in order, repeating the last
// one once the script is exhausted, so a test can say "nothing was written" by
// leaving it alone. It deliberately does not record a call: tests assert on the
// recorded call sequence, and a fingerprint read is not a git operation the run
// performs.
func (g *fakeGit) WorktreeState(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.worktreeStateErr != nil {
		return "", g.worktreeStateErr
	}

	if len(g.worktreeStates) == 0 {
		return "unchanged", nil
	}

	state := g.worktreeStates[0]
	if len(g.worktreeStates) > 1 {
		g.worktreeStates = g.worktreeStates[1:]
	}

	return state, nil
}

func (g *fakeGit) AddInfoExclude(_ context.Context, pattern string) error {
	g.mu.Lock()
	g.infoExcludes = append(g.infoExcludes, pattern)
	g.mu.Unlock()

	g.record("AddInfoExclude:" + pattern)

	return g.infoExcludeErr
}

func (g *fakeGit) UntrackedFiles(context.Context) ([]string, error) {
	g.record("UntrackedFiles")

	g.mu.Lock()
	defer g.mu.Unlock()

	call := g.untrackedCalls
	g.untrackedCalls++

	if call < len(g.untrackedErrs) && g.untrackedErrs[call] != nil {
		return nil, g.untrackedErrs[call]
	}

	if len(g.untrackedFiles) == 0 {
		return nil, nil
	}

	return slices.Clone(g.untrackedFiles[min(call, len(g.untrackedFiles)-1)]), nil
}

func (g *fakeGit) RemoveFiles(_ context.Context, paths []string) error {
	g.mu.Lock()
	g.removedFiles = append(g.removedFiles, slices.Clone(paths))
	g.mu.Unlock()

	g.record("RemoveFiles:" + strings.Join(paths, ","))

	return g.removeFilesErr
}

// compile-time assertion that the fake satisfies the consumer interface.
var _ GitOps = (*fakeGit)(nil)

// diffGit is a fakeGit whose Diff returns a preset string, so a test controls
// the diff a phase reads. DiffStat is left to the embedded fake (returns "").
type diffGit struct {
	*fakeGit
	diff string
}

func (g *diffGit) Diff(ctx context.Context, base string) (string, error) {
	_, _ = g.fakeGit.Diff(ctx, base) // record the call + base on the embedded fake

	return g.diff, nil
}

// planLLM is a scripted llm.LLM for the orchestrator phase tests. It returns
// the queued responses in order (each as a single no-tool-call assistant turn
// so harness.Run treats it as done) and captures the task string and request
// model of every call so tests can assert on prompt contents and the model the
// harness was configured with. All mutable state is mutex-guarded (mirroring
// fakeGit) so future goroutine fan-out can't trip the race detector.
type planLLM struct {
	mu        sync.Mutex
	responses []llm.Response
	tasks     []string
	models    []string
	i         int

	// reasonings captures each request's raw reasoning object (index-aligned
	// with models) so propagation tests can assert children inherit it.
	reasonings []json.RawMessage

	// toolCounts captures len(req.Tools) for every call, index-aligned with
	// models, so tests can assert a caller offered no tools.
	toolCounts []int

	// toolNames captures the offered tool names for every call, index-aligned
	// with models, so tests can assert which tools a call was offered.
	toolNames [][]string

	// msgsPerCall captures each request's full message slice, index-aligned
	// with models, so tests can assert on carried seat context.
	msgsPerCall [][]llm.Message

	// errAfter, if > 0, makes the call at this 1-indexed position (and any
	// later call) return errPlanLLM instead of a scripted/default response.
	// 0 (default) disables - every call succeeds.
	errAfter int

	// errWith, when set, replaces errPlanLLM as the error returned from errAfter.
	errWith error
}

// errPlanLLM is the scripted failure returned once errAfter is reached.
var errPlanLLM = errors.New("planLLM: scripted failure")

func (p *planLLM) Send(_ context.Context, req llm.Request) (llm.Response, error) {
	return p.next(req)
}

func (p *planLLM) SendStream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return p.next(req)
}

func (p *planLLM) next(req llm.Request) (llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	call := len(p.models) + 1

	p.models = append(p.models, req.Model)
	p.reasonings = append(p.reasonings, req.Reasoning)
	p.toolCounts = append(p.toolCounts, len(req.Tools))

	names := make([]string, 0, len(req.Tools))
	for _, tl := range req.Tools {
		names = append(names, tl.Function.Name)
	}

	p.toolNames = append(p.toolNames, names)
	p.msgsPerCall = append(p.msgsPerCall, append([]llm.Message(nil), req.Messages...))

	// Capture the last user message - the phase task prompt.
	for _, v := range slices.Backward(req.Messages) {
		if v.Role == "user" {
			p.tasks = append(p.tasks, v.Content)

			break
		}
	}

	if p.errAfter > 0 && call >= p.errAfter {
		if p.errWith != nil {
			return llm.Response{}, p.errWith
		}

		return llm.Response{}, errPlanLLM
	}

	if p.i >= len(p.responses) {
		return llm.Response{Content: "done", FinishReason: "stop"}, nil
	}

	r := p.responses[p.i]
	p.i++

	return r, nil
}

func (p *planLLM) toolCountsSeen() []int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]int(nil), p.toolCounts...)
}

func (p *planLLM) toolNamesSeen() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([][]string(nil), p.toolNames...)
}

func (p *planLLM) messagesOf(call int) []llm.Message {
	p.mu.Lock()
	defer p.mu.Unlock()

	if call >= len(p.msgsPerCall) {
		return nil
	}

	return p.msgsPerCall[call]
}

// stopResp wraps final assistant text as a no-tool-call (done) turn.
func stopResp(content string, cost float64) llm.Response {
	return llm.Response{Content: content, FinishReason: "stop", Usage: llm.Usage{Cost: cost}}
}

// finishResp is a coder/document turn that ends the run by calling the finish
// tool with the given commit message.
func finishResp(commitMessage string, cost float64) llm.Response {
	args, _ := json.Marshal(map[string]string{"commit_message": commitMessage})

	return llm.Response{
		ToolCalls: []llm.ToolCall{{
			ID:       "finish-1",
			Type:     "function",
			Function: llm.FunctionCall{Name: "finish", Arguments: string(args)},
		}},
		FinishReason: "tool_calls",
		Usage:        llm.Usage{Cost: cost},
	}
}

// testWriteTools is the write registry for orchestrator tests that drive a coder
// or document run: it includes the finish tool so the real harness recognizes
// the finishResp call as terminal.
func testWriteTools() *tools.Registry {
	return tools.NewRegistry(tools.NewReadTool("."), NewFinishTool())
}

func planTestCatalog() llm.Catalog {
	return llm.Catalog{
		{ID: "payload/model", ContextLength: 131072, SupportedParameters: []string{"tools"}},
		{ID: "default/model", ContextLength: 131072, SupportedParameters: []string{"tools"}},
		{ID: "pinned/model", ContextLength: 131072, SupportedParameters: []string{"tools"}},
	}
}

func planTestRegistry() *registry.Registry {
	return registry.NewRegistryFromParts(planTestCatalog(), registry.Priors{}, nil, nil, "default/model")
}

// coderPrior builds a PriorEntry with only the coder role scored.
func coderPrior(v float64) registry.PriorEntry {
	return registry.PriorEntry{Coder: &v}
}

// priorTestRegistry builds a registry whose only laddered candidate is
// "default/model", carrying coderPrior for the coder role. It is what lets a
// test decide whether a subtask's selection lands AT the tier it asked for or
// gets walked down below it: a prior above the complex bar (0.82) is picked at
// complex, one between the simple bar (0.50) and the moderate bar (0.76) is
// picked at simple whatever was requested.
//
// The slug matches planTestRegistry's capable default deliberately, so the
// fixtures differ only in what the model is WORTH, never in which model runs.
func priorTestRegistry(coderPrior float64) *registry.Registry {
	return registry.NewRegistryFromParts(
		planTestCatalog(),
		registry.Priors{Models: map[string]registry.PriorEntry{
			"default/model": {Coder: &coderPrior, Reviewer: &coderPrior},
		}},
		nil, nil, "default/model")
}

// atBarPick is a selection that got exactly the tier it asked for - the normal
// case, and what every fixture that is not ABOUT the bar wants, since a zero
// Pick would be neither at bar nor below it.
func atBarPick(model string) registry.Pick {
	return registry.Pick{
		Model:         model,
		Role:          registry.RoleCoder,
		RequestedTier: registry.TierComplex,
		MetTier:       registry.TierComplex,
		Prior:         0.9,
		HasPrior:      true,
		Source:        registry.SourceAuto,
		OK:            true,
	}
}

// belowBarPick is a selection the ladder walked DOWN because the requested
// rung had nothing: the model runs work it is not rated for.
func belowBarPick(model string) registry.Pick {
	p := atBarPick(model)
	p.MetTier = registry.TierSimple
	p.Prior = 0.7

	return p
}

// isolateVerify pins a run's verify plan to a resolved skip and marks the
// model-proposal tier spent, so ensureVerify is a cheap no-op in tests that do
// not exercise the gate: a re-resolve finds nothing and never fires a proposal
// model call. Tests that DO exercise the gate set o.verify to a real plan.
func isolateVerify(o *run) {
	o.verify = &verifyPlan{Source: verifySourceNone}
	o.proposeAttempted = true
}

// seedResolvedVerifyPlan pins a run's verify plan to a non-empty detected
// command, so ensureVerify returns it from cache (Argv non-empty) and the
// authoritative gate in salvageSoloCapped is not vacuous. The caller still stubs
// the o.runVerify seam to decide pass/fail without a subprocess.
func seedResolvedVerifyPlan(o *run) {
	o.verify = &verifyPlan{
		Argv:    []string{"verify"},
		Display: "verify",
		Source:  verifySourceDetected,
		Timeout: time.Minute,
	}
}

// writeFile writes name under dir with the given content, failing the test on
// any I/O error. Used by detectVerifyCommand tests to seed marker files.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func planTestDeps(ops *fakeOps, client llm.LLM) Deps {
	return Deps{
		Ops:       ops,
		Client:    client,
		Executor:  harnessExec{},
		Emit:      events.NewEmitter(nil, nil),
		Registry:  planTestRegistry(),
		ReadTools: tools.NewRegistry(tools.NewReadTool(".")),
		Cfg: Config{
			Project:      "proj",
			CardID:       "CARD-1",
			PayloadModel: "payload/model",
			DefaultModel: "default/model",
			MaxTurns:     20, // > wrapUpTurns so the nudge never fires on 1-turn plan-content fakes
		},
	}
}

// fakeInbox is a scripted harness.Inbox for the HITL orchestrator tests. It
// returns queued messages in order; once they are exhausted it either blocks
// until ctx is done (block=true, simulating end_session) or returns
// ErrInboxClosed (block=false, simulating a promote / pre-closed inbox).
type fakeInbox struct {
	mu    sync.Mutex
	msgs  []harness.UserMessage
	block bool
	i     int
}

func (f *fakeInbox) Drain() []harness.UserMessage {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := f.msgs[f.i:]
	f.i = len(f.msgs)

	return out
}

func (f *fakeInbox) Wait(ctx context.Context) (harness.UserMessage, error) {
	f.mu.Lock()
	if f.i < len(f.msgs) {
		m := f.msgs[f.i]
		f.i++
		f.mu.Unlock()

		return m, nil
	}

	block := f.block
	f.mu.Unlock()

	if block {
		<-ctx.Done()

		return harness.UserMessage{}, ctx.Err()
	}

	return harness.UserMessage{}, harness.ErrInboxClosed
}

var _ harness.Inbox = (*fakeInbox)(nil)

// eventsOfKind decodes every transcript event of the given kind, in emission
// order. Mirrors batchNudgeCounts' line-oriented decode; numbers arrive as
// float64, so assert them with EqualValues.
func eventsOfKind(t *testing.T, transcript *bytes.Buffer, kind string) []map[string]any {
	t.Helper()

	var found []map[string]any

	for line := range strings.SplitSeq(strings.TrimSpace(transcript.String()), "\n") {
		if line == "" {
			continue
		}

		var ev struct {
			Kind string         `json:"kind"`
			Data map[string]any `json:"data"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &ev))

		if ev.Kind == kind {
			found = append(found, ev.Data)
		}
	}

	return found
}

// onlyEvent decodes the single transcript event of the given kind, failing the
// test when there is not exactly one.
func onlyEvent(t *testing.T, transcript *bytes.Buffer, kind string) map[string]any {
	t.Helper()

	found := eventsOfKind(t, transcript, kind)
	require.Len(t, found, 1, "want exactly one %s event", kind)

	return found[0]
}

// batchNudgeCounts decodes every batch_nudge event the emitter wrote, returning
// each one's single_call_turns in emission order. Tests use it to assert both
// that a phase earns the harness batching nudge and that a phase deliberately
// left unnudged never does.
func batchNudgeCounts(t *testing.T, transcript *bytes.Buffer) []int {
	t.Helper()

	var counts []int

	for line := range strings.SplitSeq(strings.TrimSpace(transcript.String()), "\n") {
		if line == "" {
			continue
		}

		var ev struct {
			Kind string `json:"kind"`
			Data struct {
				Event           string `json:"event"`
				SingleCallTurns int    `json:"single_call_turns"`
			} `json:"data"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &ev))

		if ev.Kind == string(events.StateChange) && ev.Data.Event == "batch_nudge" {
			counts = append(counts, ev.Data.SingleCallTurns)
		}
	}

	return counts
}

// legacyTierMarker builds the pre-split single-axis marker exactly as it is
// written on every subtask card created before the two-axis split. Live cards
// carry this form forever, so the fixtures that stand in for them must keep
// producing it after the writer that made it is gone.
func legacyTierMarker(body, tier string) string {
	return strings.TrimRight(body, "\n") + "\n\n<!-- cm:tier=" + tier + " -->"
}

// emptyReplies is the shortest empty-reply streak that makes the harness fail
// with ErrEmptyResponse: the initial reply plus its two retries.
func emptyReplies() []llm.Response {
	return []llm.Response{{FinishReason: "stop"}, {FinishReason: "stop"}, {FinishReason: "stop"}}
}

// harnessExec forwards to the harness like modelexec.Harness, which this package
// cannot import.
type harnessExec struct{}

func (harnessExec) Run(ctx context.Context, req RunRequest) (harness.Result, error) {
	return harness.Run(ctx, req.Client, req.Registry, req.Emit, req.Task, req.Config)
}

func (harnessExec) SubscriptionUsage() []cmclient.SubscriptionUsage { return nil }

func (harnessExec) SpawnSubagents(ctx context.Context, req FanoutRequest) ([]harness.SubagentResult, error) {
	return harness.SpawnSubagents(ctx, req.Client, req.Root, req.Emit, req.Specs, req.Opts)
}

type execResult struct {
	res harness.Result
	err error
}

// recordingExec records every request and answers results in order; once they
// are exhausted a run completes with "done". Safe for concurrent use.
type recordingExec struct {
	mu      sync.Mutex
	runs    []RunRequest
	fanouts []FanoutRequest
	results []execResult
	windows []cmclient.SubscriptionUsage
}

func (r *recordingExec) SubscriptionUsage() []cmclient.SubscriptionUsage { return r.windows }

func (r *recordingExec) Run(_ context.Context, req RunRequest) (harness.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.runs = append(r.runs, req)

	if len(r.results) == 0 {
		return harness.Result{Completed: true, Reason: "done"}, nil
	}

	next := r.results[0]
	r.results = r.results[1:]

	return next.res, next.err
}

func (r *recordingExec) SpawnSubagents(_ context.Context, req FanoutRequest) ([]harness.SubagentResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.fanouts = append(r.fanouts, req)

	out := make([]harness.SubagentResult, len(req.Specs))
	for i, s := range req.Specs {
		out[i] = harness.SubagentResult{Role: s.Role, Output: s.Role}
	}

	return out, nil
}

// runPlanIsolated runs the plan phase with verify pinned to a resolved skip, so
// tests scripting only the planner's model calls never see a verify proposal.
func runPlanIsolated(ctx context.Context, o *run) error {
	isolateVerify(o)

	return runPlan(ctx, o)
}
