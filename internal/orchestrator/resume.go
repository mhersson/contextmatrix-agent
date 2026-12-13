package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
)

// reconcile is crash-resume reconciliation: a single pass, run once by execute()
// BEFORE the phase loop, that aligns the run with whatever a prior, interrupted
// run left behind. It is driven entirely by the card's persisted phase
// (o.tc.Phase) and has exactly one direct code path per spec §5.7 row.
//
// Branch handling (spec §5.1):
//   - Fresh (phase == ""): the run owns its card branch. Probe the remote tip
//     best-effort and record it on o.staleRemoteTip; a non-empty tip means a
//     stale branch from an abandoned run exists, so log the planned overwrite -
//     the execute phase's FIRST push carries the force-with-lease against this
//     tip. We do NOT fetch/checkout: we start from base on the freshly-created
//     local branch.
//   - Resume (phase != ""): the fetched branch IS the state. Probe the remote
//     FIRST to decide: an absent branch (crash-before-first-push) continues on
//     the fresh local branch; an existing branch is fetched, checked out, and
//     hard-reset onto its remote tip, and any failure there is FATAL. See the
//     inline rationale below.
//
// Subtask loading (resume only): SubtaskStates -> o.subtasks, sorted by card ID.
// Dependency edges are NOT persisted (list_cards returns only id/title/state/
// cost), so reconcile sorts by the server-assigned, zero-padded, creation-ordered
// card ID; because the planner only makes a subtask depend on an earlier one,
// that ID order is a valid topological order. The execute phase skips "done"
// refs and runs the rest in that order; the plan phase reuses the titles. Each
// subtask's reported cost floors the budget ledger alongside the parent's.
//
// reconcile has NO side effects beyond git (fetch/checkout) and reads
// (RemoteTip/SubtaskStates) plus the one advisory AddLog and forgetFinishedRun's
// body write: it never creates or claims cards.
func (o *run) reconcile(ctx context.Context) error {
	cfg := o.d.Cfg

	if o.tc.Phase == "" {
		o.forgetFinishedRun(ctx)

		// FRESH run (§5.7 row ""): no SubtaskStates needed. Record the stale remote
		// tip for the first-push overwrite lease; the value lives on o.staleRemoteTip
		// and is consumed by the execute phase's first Push.
		tip, err := o.d.Git.RemoteTip(ctx, cfg.Branch)
		if err != nil {
			// Best-effort: a missing/unreachable remote branch is the common fresh
			// case. Treat it as "no stale branch" - a plain push will run later.
			slog.Warn("reconcile: remote tip probe failed; assuming no stale branch",
				"card_id", cfg.CardID, "branch", cfg.Branch, "error", err)

			return nil
		}

		o.staleRemoteTip = tip

		if tip != "" {
			// Spec §5.1: the planned overwrite of the stale branch is activity-logged.
			o.d.logCard(ctx, "resume: stale remote branch %s detected (tip %s); first push will overwrite it with --force-with-lease",
				cfg.Branch, tip)
		}

		return nil
	}

	// RESUME run (phase != ""): the fetched card branch IS the state.
	//
	// Probe the remote FIRST: the probe is the only signal that distinguishes
	// "crashed before the first push" (branch genuinely absent - continuing on
	// the freshly-created local branch is safe) from "branch exists but
	// fetch/checkout hit a transient failure" (NOT safe - silently rebuilding
	// from base would drop the pushed work, and once every subtask reads "done"
	// the run would sail into integrate and lease-overwrite the genuine remote
	// branch with the incomplete tree).
	tip, err := o.d.Git.RemoteTip(ctx, cfg.Branch)
	if err != nil {
		// Probe failure is fatal on resume: we cannot decide between the two
		// cases above, and guessing wrong risks silent data loss. (Contrast the
		// fresh path, where a failed probe only costs a rejected plain push.)
		return fmt.Errorf("probe remote tip of resume branch %q: %w", cfg.Branch, err)
	}

	if tip == "" {
		// Crash-before-first-push edge: a run persists its phase BEFORE working,
		// so a crash before the first push leaves a phase set but NO remote
		// branch. Skip fetch/checkout and continue on the freshly-created local
		// branch; the subtask states loaded below still drive correct
		// re-scheduling, and the next push creates the branch.
		slog.Info("reconcile: resume branch absent on remote (crashed before first push); continuing on local branch",
			"card_id", cfg.CardID, "branch", cfg.Branch)
	} else {
		// The branch exists, so it IS the state: any failure to fetch or check it
		// out is a transient blip and must fail fast, never rebuild from base.
		if err := o.d.Git.Fetch(ctx, cfg.Branch); err != nil {
			return fmt.Errorf("fetch resume branch %q: %w", cfg.Branch, err)
		}

		if err := o.d.Git.Checkout(ctx, cfg.Branch); err != nil {
			return fmt.Errorf("checkout resume branch %q: %w", cfg.Branch, err)
		}

		// The worker bootstrap already created a LOCAL branch of this name at base
		// HEAD (git checkout -b), so the Checkout above merely switches to that
		// base-pointing branch - git checkout does NOT fast-forward a pre-existing
		// local branch to the fetched tip. Reset hard onto the probed remote tip so
		// the local branch, index, and working tree all carry the pushed WIP.
		// Without this the resume silently restarts from base: it redoes finished
		// work AND its next WIP push is a non-fast-forward reject against the very
		// branch it was meant to resume. The tip commit is in the object store
		// after Fetch, so the reset is deterministic and independent of the fetch
		// refspec.
		if err := o.d.Git.HardReset(ctx, tip); err != nil {
			return fmt.Errorf("adopt resume branch %q at %s: %w", cfg.Branch, tip, err)
		}
	}

	// Load subtask state for every resume row (plan/execute use it for
	// scheduling; review/integrate/done carry it only for context). On the plan
	// row these reconciled refs ARE the planner's reuse list - runPlan consumes
	// o.subtasks, it does not re-call SubtaskStates.
	states, err := o.d.Ops.SubtaskStates(ctx, cfg.Project, cfg.CardID)
	if err != nil {
		return fmt.Errorf("load subtask states for resume: %w", err)
	}

	// Subtask runs report usage against the subtask cards and CM never rolls it
	// into the parent's total. Floor the ledger on the parent's and every
	// subtask's reported total - finished subtasks included - so a resume does
	// not get the prior coder spend back as fresh headroom.
	o.ledger.SyncServerTotal(cfg.CardID, o.tc.ReportedCostUSD)

	o.subtasks = make([]subtaskRef, 0, len(states))
	for _, st := range states {
		o.ledger.SyncServerTotal(st.CardID, st.ReportedCostUSD)

		ref := subtaskRef{ID: st.CardID, Title: st.Title, State: st.State, Sizing: defaultSizing()}

		// Pending refs get their persisted sizing and planner body back from the
		// card itself (done refs are never re-run - skip the fetch). A fetch
		// failure degrades to the conservative default; resume must not become
		// fragile over an advisory enrichment.
		if !isTerminal(st.State) {
			tc, err := o.d.Ops.GetTaskContext(ctx, st.CardID, false)
			if err != nil {
				slog.Warn("reconcile: subtask context fetch failed; using defaults",
					"card_id", st.CardID, "error", err)
			} else {
				kv, s := readMeta(tc.Description)
				ref.Sizing = s
				ref.PlannerBar = kv["seed"]
				ref.StartHead = kv[startHeadKey]
				ref.Coder = readPos(kv, coderPosKey)

				if body := stripMeta(tc.Description); body != "" {
					ref.Body = body
				}
			}
		}

		o.subtasks = append(o.subtasks, ref)
	}

	// list_cards carries no dependency edges, so topoOrder would otherwise schedule
	// these in whatever (nondeterministic) order CM returned them. Sort by the
	// zero-padded, creation-ordered card ID to recover a stable, dependency-valid
	// order (the planner only depends on earlier-created subtasks).
	sort.Slice(o.subtasks, func(i, j int) bool {
		return o.subtasks[i].ID < o.subtasks[j].ID
	})

	return nil
}

// forgetFinishedRun clears what a finished run left for pr_gates from a fresh
// run (phase ""), as on a reopened card: its PR URL, its "## PR Gates" progress
// and its "## Copilot Review" triage records. Read back, they would gate the old
// PR, skip the new PR's merge and Copilot triage, and spend its round caps. The
// cleaned body is pushed at once so a crash-resume of this run, which keeps
// reading those sections, never sees the old ones. Best-effort, like
// recordSection.
func (o *run) forgetFinishedRun(ctx context.Context) {
	o.tc.PRUrl = ""

	body := removeSectionsWithPrefix(removeSection(o.body, gatesSectionHeading), copilotSectionHeading)
	if body == o.body {
		return
	}

	o.body = body

	if err := o.d.Ops.UpdateCardBody(ctx, o.d.Cfg.CardID, o.body); err != nil {
		slog.Warn("reconcile: clear finished run's PR gate records failed",
			"card_id", o.d.Cfg.CardID, "error", err)
	}
}
