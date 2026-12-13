package orchestrator

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/llm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modelAwareLLM is a scripted llm.LLM that branches on the request model: any
// model in incapable returns a single bad-JSON tool call every turn, which the
// harness counts as unproductive and - after IncapableThreshold turns - reports
// as Reason "incapable" (the signal runModel turns into *IncapableError). An
// incapable call does NOT consume the response queue, so the script stays aligned
// to the CAPABLE calls only.
//
// Capable calls return responses in order: from the queued responses slice when
// set (the review path needs distinct specialist/verdict payloads), else a
// single canned finish call carrying a commit message (the execute path only
// needs one clean coder turn). Every call's model is recorded so tests can assert
// the retry switched to a different slug.
type modelAwareLLM struct {
	mu        sync.Mutex
	incapable map[string]bool
	responses []llm.Response // capable-call script; empty -> canned coder finish
	i         int
	models    []string
}

func (m *modelAwareLLM) Send(_ context.Context, req llm.Request) (llm.Response, error) {
	return m.next(req), nil
}

func (m *modelAwareLLM) SendStream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return m.next(req), nil
}

func (m *modelAwareLLM) next(req llm.Request) llm.Response {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.models = append(m.models, req.Model)

	if m.incapable[req.Model] {
		// Unparseable tool-call arguments: the harness never marks the turn
		// capable, so consecutive turns drive it to ReasonIncapable. No queue
		// consumption - the script tracks only capable calls.
		return llm.Response{ToolCalls: []llm.ToolCall{{
			ID:       "bad-1",
			Type:     "function",
			Function: llm.FunctionCall{Name: "read", Arguments: `{ this is not json`},
		}}}
	}

	if len(m.responses) == 0 {
		return finishResp("feat(x): add y", 0.01)
	}

	if m.i >= len(m.responses) {
		return llm.Response{Content: "done", FinishReason: "stop"}
	}

	r := m.responses[m.i]
	m.i++

	return r
}

// recordedModels returns a copy of the per-call model log.
func (m *modelAwareLLM) recordedModels() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]string, len(m.models))
	copy(out, m.models)

	return out
}

// twoCoderRegistry builds a registry whose coder row is [alpha/coder,
// beta/coder], so the coder runs alpha first and beta once alpha is excluded.
// The channel default is a third, distinct model outside the row, so it is
// only reached when every entry is excluded (the cap path) - letting the cap
// test starve the loop.
func twoCoderRegistry() *registry.Registry {
	catalog := llm.Catalog{
		{ID: "alpha/coder", ContextLength: 200000, SupportedParameters: []string{"tools"}, PromptPricePerTok: 1e-6, CompletionPricePerTok: 1e-6},
		{ID: "beta/coder", ContextLength: 200000, SupportedParameters: []string{"tools"}, PromptPricePerTok: 1e-6, CompletionPricePerTok: 1e-6},
		{ID: "capable/default", ContextLength: 200000, SupportedParameters: []string{"tools"}},
	}

	return registry.NewRegistryFromParts(catalog, registry.Priors{}, nil, nil, "capable/default").
		WithRow(registry.RoleCoder, modelRow("alpha/coder", "beta/coder"))
}

// TestExecuteRecoversFromIncapableCoder pins the in-run recovery: the first
// coder-row entry is harness-incapable, so the orchestrator blacklists it,
// excludes it, walks on to the next entry, and re-runs the same subtask, which
// then succeeds. One recovery -> reselects == 1. The recovery moves no saved
// position: nothing is written to the subtask's marker.
func TestExecuteRecoversFromIncapableCoder(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	llmFake := &modelAwareLLM{incapable: map[string]bool{"alpha/coder": true}}

	d := execTestDeps(ops, git, llmFake)
	d.Registry = twoCoderRegistry()

	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "First", Sizing: seedSizing("moderate")}}, 0)
	require.NoError(t, runExecute(context.Background(), o),
		"the run must recover via the second model, not error out")

	// The failed (first-selected) model was blacklisted on CM.
	assert.Contains(t, ops.recorded(), "BlacklistModel:CARD-1/alpha/coder",
		"the incapable model must be reported to CM")

	// Recovery happened exactly once and recorded the exclusion.
	assert.Equal(t, 1, o.reselects, "exactly one re-selection after a single incapable model")
	assert.True(t, o.excluded["alpha/coder"], "the failed model must be in the per-card exclude set")

	// The retry ran on a DIFFERENT model than the failed one, and the subtask
	// completed on that model.
	models := llmFake.recordedModels()
	require.NotEmpty(t, models)
	assert.Equal(t, "alpha/coder", models[0], "the first attempt runs the first row entry")

	last := models[len(models)-1]
	assert.NotEqual(t, "alpha/coder", last, "the retry must switch off the incapable model")
	assert.Equal(t, "beta/coder", last, "the retry runs the next row entry")

	// The subtask completed (via the second model).
	assert.Contains(t, ops.recorded(), "CompleteTask:SUB-1")
	assert.Zero(t, countCalls(ops.recorded(), "UpdateCardBody:SUB-1"), "an incapable model moves no position")
}

// TestExecuteParksWhenIncapableModelsDrainTheCatalog pins how an
// always-incapable row ends: every entry, then the channel default, is
// excluded as it proves incapable, and the next walk has nothing left to hand
// back. The exclusion set is absolute over the channel default too, so the run
// parks on the coder's refusal rather than being handed the same barred model
// again.
//
// Every incapable model is still reported to the board on its way out. That
// guarantee is independent of which park ends the run: the blacklist call
// happens before any cap or refusal is decided.
func TestExecuteParksWhenIncapableModelsDrainTheCatalog(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	llmFake := &modelAwareLLM{incapable: map[string]bool{
		"alpha/coder":     true,
		"beta/coder":      true,
		"capable/default": true,
	}}

	d := execTestDeps(ops, git, llmFake)
	d.Registry = twoCoderRegistry()

	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "First", Sizing: seedSizing("moderate")}}, 0)
	err := runExecute(context.Background(), o)

	require.Error(t, err, "an always-incapable catalog must park")

	var nme *NoModelError
	require.ErrorAs(t, err, &nme, "the park names the coder's refusal, not the re-selection cap")
	assert.Equal(t, registry.RoleCoder, nme.Role)
	assert.Equal(t, 3, nme.Excluded, "all three models were excluded before the refusal")
	assert.False(t, nme.WindowLimited, "the row emptied on exclusions, not on window fit")

	assert.Equal(t, reselectCap, o.reselects, "each incapable model spent one re-selection")

	for _, m := range []string{"alpha/coder", "beta/coder", "capable/default"} {
		assert.Contains(t, ops.recorded(), "BlacklistModel:CARD-1/"+m,
			"every incapable model must be reported to CM")
	}

	// No coder ran successfully, so the subtask never completes.
	assert.NotContains(t, ops.recorded(), "CompleteTask:SUB-1")
}

// TestExecutePinnedIncapableModelExhaustsTheCap pins the path that still
// reaches the re-selection cap end to end. An operator pin is honoured even
// once it is excluded - the run never substitutes an auto-selected model for an
// explicit choice - so a pinned model that cannot drive the tool loop is
// re-selected until the cap stops it. Unpinned coders cannot reach this branch
// any more: exclusions drain the row and the default, and the coder refuses
// first.
func TestExecutePinnedIncapableModelExhaustsTheCap(t *testing.T) {
	const pin = "alpha/coder"

	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	llmFake := &modelAwareLLM{incapable: map[string]bool{pin: true}}

	d := execTestDeps(ops, git, llmFake)
	d.Registry = twoCoderRegistry()

	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "First", Sizing: seedSizing("moderate")}}, 0)
	o.tc.ModelCoder = pin

	err := runExecute(context.Background(), o)

	require.Error(t, err)

	var ie *IncapableError
	require.ErrorAs(t, err, &ie, "the cap park wraps the incapable model that spent the last attempt")
	assert.Equal(t, pin, ie.Model)
	assert.Equal(t, reselectCap, o.reselects, "the counter stops at the cap")
	assert.Contains(t, err.Error(), "re-selection cap", "the park error names the cap")

	// The pin is re-handed on every attempt, so no other model is ever tried.
	used := llmFake.recordedModels()
	require.NotEmpty(t, used)

	for _, m := range used {
		assert.Equal(t, pin, m, "an excluded pin is still the pick; the cap is the only bound")
	}

	assert.False(t, modelsUsed(llmFake, "beta/coder"), "an auto-selected substitute must never replace a pin")

	// The model that spent the last attempt is reported to CM like any other:
	// the blacklist call happens before the cap decision.
	assert.Contains(t, ops.recorded(), "BlacklistModel:CARD-1/"+pin,
		"the cap-exhausting model must still be reported to CM")

	assert.NotContains(t, ops.recorded(), "CompleteTask:SUB-1")
}

// reviewFixRegistry builds a registry whose reviewer row [rev/judge] seats the
// specialists, and whose coder row is [fix/alpha, fix/beta], so a fix round
// re-selected after fix/alpha is excluded, or run after a failed round, runs
// fix/beta. The fix entries are not on the reviewer row, so they never join
// the panel.
func reviewFixRegistry() *registry.Registry {
	catalog := llm.Catalog{
		{ID: "rev/judge", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "fix/alpha", ContextLength: 200000, SupportedParameters: []string{"tools"}, PromptPricePerTok: 1e-6, CompletionPricePerTok: 1e-6},
		{ID: "fix/beta", ContextLength: 200000, SupportedParameters: []string{"tools"}, PromptPricePerTok: 1e-6, CompletionPricePerTok: 1e-6},
		{ID: "capable/default", ContextLength: 200000, SupportedParameters: []string{"tools"}},
	}

	judge := 0.92
	priors := registry.Priors{
		Models: map[string]registry.PriorEntry{
			"rev/judge": {Reviewer: &judge},
		},
	}

	return registry.NewRegistryFromParts(catalog, priors, nil, nil, "capable/default").
		WithRow(registry.RoleReviewer, modelRow("rev/judge")).
		WithRow(registry.RoleCoder, modelRow("fix/alpha", "fix/beta"))
}

// TestReviewRecoversFromIncapableFixCoder pins that the review fix run shares the
// same in-run recovery: round 1's verdict requests a fix, the coder-row entry at
// the fix position is harness-incapable, so the orchestrator blacklists it,
// walks on to the next entry, re-runs the fix, and round 2 approves. The
// incapable model moves no position.
func TestReviewRecoversFromIncapableFixCoder(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

	// rev/judge (specialists) and fix/beta (the recovered fix coder) are
	// capable; fix/alpha (the first coder-row entry) is incapable. The capable-call
	// script (incapable attempts don't consume it): round 1's three specialists +
	// a not-approved verdict, the recovered fix coder's turn, then round 2's three
	// specialists + an approved verdict.
	client := &modelAwareLLM{
		incapable: map[string]bool{"fix/alpha": true},
		responses: []llm.Response{
			stopResp("Correctness: bug", 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
			stopResp("coder: fixed the bug", 0.05),
			stopResp("Correctness: ok now", 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
		},
	}

	d := reviewTestDeps(t, ops, git, client, reviewFixRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o),
		"the review must recover via a second fix coder, not error out")

	// The incapable fix coder was blacklisted and excluded.
	assert.Contains(t, ops.recorded(), "BlacklistModel:CARD-1/fix/alpha",
		"the incapable fix coder must be reported to CM")
	assert.Equal(t, 1, o.reselects, "exactly one re-selection")
	assert.True(t, o.excluded["fix/alpha"])

	// The fixup landed and was pushed: the recovered fix coder actually ran.
	gitCalls := git.recorded()
	assert.GreaterOrEqual(t, indexOfPrefix(gitCalls, "CommitFixup:"), 0,
		"the recovered fix coder must commit a fixup; git=%v", gitCalls)

	// The fix coder was first attempted on the incapable model, then the recovery
	// re-ran it on a different model.
	assert.True(t, modelsUsed(client, "fix/alpha"), "the incapable fix coder must be attempted first")
	assert.True(t, modelsUsed(client, "fix/beta"), "the recovered fix coder fix/beta must run")
	assert.Zero(t, o.fixPos, "an incapable model is excluded, never a reason to move the position")
}

// TestFailedFixAfterAnIncapableEntryMovesPastTheEntryThatRan: the first entry
// is incapable, so round 1's fix runs the second; that round lands nothing, so
// the position moves one past the entry that ran, and round 2's fix runs the
// third entry rather than retrying the second.
func TestFailedFixAfterAnIncapableEntryMovesPastTheEntryThatRan(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false}

	reject := func(issue string) []llm.Response {
		return []llm.Response{
			stopResp("Correctness: "+issue, 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"`+issue+`","suggestion":"patch"}]}`, 0.02),
		}
	}

	client := &modelAwareLLM{
		incapable: map[string]bool{"coder/a": true},
		responses: slices.Concat(
			reject("bug"), []llm.Response{stopResp("coder: tried", 0.05)},
			reject("still bug"), []llm.Response{stopResp("coder: tried again", 0.05)},
			[]llm.Response{
				stopResp("Correctness: ok", 0.01),
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
			}),
	}

	d := reviewTestDeps(t, ops, git, client, fixRowRegistry("coder/a", "coder/b", "coder/c"))
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

	require.NoError(t, runReview(context.Background(), o))

	var fixers []string

	for _, m := range client.recordedModels() {
		if strings.HasPrefix(m, "coder/") && (len(fixers) == 0 || fixers[len(fixers)-1] != m) {
			fixers = append(fixers, m)
		}
	}

	assert.Equal(t, []string{"coder/a", "coder/b", "coder/c"}, fixers,
		"the incapable entry is walked past, and the failed round moves one past the entry that ran")
	assert.Equal(t, 2, o.fixPos)
}

// TestReviewRecoversFromIncapableReviewModels pins the review's in-run recovery
// for the two read-only roles. A specialist seat whose model is harness-incapable
// is blacklisted and excluded, so later panels and the orchestrator seats skip
// it. An incapable synthesis model is blacklisted, excluded and replaced by the
// next orchestrator-row entry for one retry of the same attempt. Each case pins
// the other role away from the incapable model, so only the path under test can
// report it.
func TestReviewRecoversFromIncapableReviewModels(t *testing.T) {
	approve := stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02)

	tests := []struct {
		name      string
		tc        cmclient.TaskContext
		responses []llm.Response
		wantRan   string
	}{
		{
			// The panel seats rev/alpha; synthesis is pinned to rev/beta.
			name: "specialist",
			tc:   cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ModelOrchestrator: "rev/beta"},
			responses: []llm.Response{
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				approve,
			},
		},
		{
			// Every seat is pinned to rev/gamma; synthesis runs the orchestrator
			// row's first entry, rev/alpha, then its next.
			name: "synthesis",
			tc:   cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ModelReviewer: "rev/gamma"},
			responses: []llm.Response{
				stopResp("Correctness: ok", 0.01),
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				approve,
			},
			wantRan: "rev/beta",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			client := &modelAwareLLM{incapable: map[string]bool{"rev/alpha": true}, responses: tt.responses}
			reg := reviewerRegistry().WithRow(registry.RoleOrchestrator, modelRow("rev/alpha", "rev/beta"))
			d := reviewTestDeps(t, ops, &fakeGit{}, client, reg)
			o := newReviewRun(d, tt.tc, 0)

			require.NoError(t, runReview(context.Background(), o))

			assert.True(t, modelsUsed(client, "rev/alpha"), "the incapable model ran first")
			assert.Contains(t, ops.recorded(), "BlacklistModel:CARD-1/rev/alpha",
				"the incapable model must be reported to CM")
			assert.True(t, o.excluded["rev/alpha"], "the incapable model is excluded for the rest of the run")

			if tt.wantRan != "" {
				assert.True(t, modelsUsed(client, tt.wantRan), "the retry runs on the re-selected model")
			}
		})
	}
}

// TestPinnedIncapableReviewerIsRecoveredOnce: a pinned reviewer keeps its seats
// whatever the exclusion set holds, so it runs incapable every round. It is
// blacklisted once; later rounds neither report it again nor spend the shared
// re-selection budget on a model nothing re-selects.
func TestPinnedIncapableReviewerIsRecoveredOnce(t *testing.T) {
	ops := &fakeOps{}
	client := &modelAwareLLM{
		incapable: map[string]bool{"rev/alpha": true},
		responses: []llm.Response{
			stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
			stopResp("coder: fixed", 0.05),
			stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
		},
	}
	d := reviewTestDeps(t, ops, &fakeGit{committed: true}, client, reviewerRegistry())
	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body", State: "in_progress",
		ModelReviewer: "rev/alpha", ModelOrchestrator: "rev/beta",
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, 1, countCall(ops.recorded(), "BlacklistModel:CARD-1/rev/alpha"),
		"blacklisted once across both rounds; calls=%v", ops.recorded())
	assert.Equal(t, 1, o.reselects, "the budget is spent once")
}

// modelsUsed reports whether the model-aware stub ran the given model at least
// once.
func modelsUsed(m *modelAwareLLM, model string) bool {
	return slices.Contains(m.recordedModels(), model)
}

// TestRecoverIncapableCapsAtThree is a focused unit test of the helper: the
// fourth call (reselects already 3) returns an error wrapping the IncapableError
// instead of incrementing further.
func TestRecoverIncapableCapsAtThree(t *testing.T) {
	ops := &fakeOps{}
	d := execTestDeps(ops, &fakeGit{}, &planLLM{})
	o := newRun(t.Context(), d, cmclient.TaskContext{})

	for i := 1; i <= 3; i++ {
		err := o.recoverIncapable(context.Background(), &IncapableError{Model: "m", Reason: "cannot drive the tool loop"})
		require.NoError(t, err, "recovery %d within the cap must succeed", i)
		assert.Equal(t, i, o.reselects)
	}

	// Fourth recovery is over the cap.
	err := o.recoverIncapable(context.Background(), &IncapableError{Model: "m", Reason: "cannot drive the tool loop"})
	require.Error(t, err)

	var ie *IncapableError
	require.ErrorAs(t, err, &ie)
	assert.Equal(t, 3, o.reselects, "the counter must not advance past the cap")

	blacklisted := 0

	for _, c := range ops.recorded() {
		if strings.HasPrefix(c, "BlacklistModel:") {
			blacklisted++
		}
	}

	assert.Equal(t, 4, blacklisted, "the model that exhausts the cap is blacklisted like the others; calls=%v", ops.recorded())
	assert.True(t, o.excluded["m"], "and excluded for the rest of the run")
}

// TestRecoverIncapableLogsReason pins that both card-log lines recoverIncapable
// writes name the IncapableError's Reason (the harness's detail sentence when
// present, or the generic fallback), not just the blacklist entry: one for the
// re-selecting path and one for the cap-exhausted path. Each line is checked
// individually (not merely "the reason appears somewhere in the logs") so the
// cap-exhausted assertion can't pass on the strength of the earlier
// re-selecting line alone.
func TestRecoverIncapableLogsReason(t *testing.T) {
	const reason = "suspected upstream gateway defect: identical tool-call arguments arrived on every turn"

	ops := &fakeOps{}
	d := execTestDeps(ops, &fakeGit{}, &planLLM{})
	o := newRun(t.Context(), d, cmclient.TaskContext{})

	err := o.recoverIncapable(context.Background(), &IncapableError{Model: "m", Reason: reason})
	require.NoError(t, err, "recovery within the cap must succeed")
	require.Len(t, ops.logs, 1)
	assert.Contains(t, ops.logs[0], reason, "the re-selecting log must name the reason")

	for i := 2; i <= reselectCap; i++ {
		require.NoError(t, o.recoverIncapable(context.Background(), &IncapableError{Model: "m", Reason: reason}))
	}

	// Cap-exhausting recovery.
	err = o.recoverIncapable(context.Background(), &IncapableError{Model: "m", Reason: reason})
	require.Error(t, err, "the cap-exhausting recovery must error")
	require.Len(t, ops.logs, reselectCap+1)

	last := ops.logs[len(ops.logs)-1]
	assert.Contains(t, last, reason, "the cap-exhausted log must also name the reason")

	blacklisted := ops.blacklistReasons()
	require.Len(t, blacklisted, reselectCap+1)

	for _, r := range blacklisted {
		assert.Equal(t, reason, r, "BlacklistModel receives the same reason on every call, including the cap-exhausting one")
	}
}
