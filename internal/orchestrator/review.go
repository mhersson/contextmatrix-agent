package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/config"
	"github.com/mhersson/contextmatrix-agent/internal/mob"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/tools"
)

// reviewLens is one solo review seat: its role and the lens block its prompt carries.
type reviewLens struct{ role, prompt string }

// pocReview reports whether this run reviews the POC way. A card with mob
// review keeps the full review in a POC project: its explicit setting wins.
func (o *run) pocReview() bool {
	return o.d.Cfg.POC && !o.d.Cfg.Mob.reviews()
}

// panelLenses is the solo panel this run fans out, and the seat count
// reviewPanel selects: the specialists, or one generic reviewer on a POC review.
func (o *run) panelLenses() []reviewLens {
	if o.pocReview() {
		return []reviewLens{{"generic", genericReviewPrompt}}
	}

	return []reviewLens{
		{"correctness", correctnessPrompt},
		{"design", designPrompt},
		{"security", securityPrompt},
	}
}

// hardReviewIterationCap is a defensive ceiling on the review loop independent
// of the configured attempts cap, so a misbehaving IncrementReviewAttempts (or
// a zero cap) can never loop forever.
const hardReviewIterationCap = 50

// maxVerifyRedCredit bounds how many verify-red rounds may push the
// authoritative cliff out by one round each: such rounds run no panel, so a
// panel attempt should not pay for a build failure. reviewLoop clamps the
// per-run credit further so the cliff never passes config.MaxReviewAttemptsCap.
const maxVerifyRedCredit = 3

// verifyOutputTail caps the verify-command output carried into findings, so a
// noisy failing suite does not swamp the fix prompt. It is a TAIL: a build
// tool's diagnostics are concentrated in its last bytes, and res.Output is
// already bounded at 64 KiB by verifyexec, so nothing upstream is lost.
const verifyOutputTail = 4000

// verifyFailedPrefix marks findings that came from a failed verify gate rather
// than the specialist panel, so runFix can route them to verifyFixPrompt.
const verifyFailedPrefix = "verify command failed: "

// verifyFailedFindings is the finding text a failed verify gate hands its fix
// run: the command that failed, then the redacted excerpt of what it printed.
// The "(tail)" label tells the coder the block starts mid-output rather than at
// the command's start. Shared by both gates that can fail - the review round
// and the pre-commit gate - so the coder sees one framing whichever one caught
// the failure.
func verifyFailedFindings(plan verifyPlan, output string) string {
	return verifyFailedPrefix + plan.Display + "\n\nVerify output (tail):\n\n" + verifyFailureExcerpt(output)
}

// reviewParkNote bounds a park's card-log line to what CM's activity log
// accepts (the MCP client head-clamps anything longer, which silently discards
// the end). Verify-gate findings end in build output whose diagnostics
// concentrate in the last bytes, so those keep their tail; panel findings are
// an ordered list whose head carries the strongest items, so those keep their
// head.
func reviewParkNote(head, findings string) string {
	if len(head)+len(findings) <= verifyParkNoteMax {
		return head + findings
	}

	if strings.HasPrefix(findings, verifyFailedPrefix) {
		room := verifyParkNoteMax - len(head) - len(verifyParkOutputElision)
		if room > 0 {
			return head + verifyParkOutputTail(findings, room)
		}
	}

	return truncateBytes(head+findings, verifyParkNoteMax)
}

// cleanupDiscardPrefix opens the card-log line the post-approval cleanup pass
// writes when its fixup is reset away. A constant because the discard is the
// one event on that path with no other trace: the fixup is gone from the
// branch, the summary reverts to open findings, and nothing else on the card
// says a cleanup pass ran at all.
const cleanupDiscardPrefix = "cleanup fix discarded: "

// reviewRoundReserve is the least container time a verify run, a specialist
// panel, and a fix round need to complete without being killed mid-work. A var
// so tests can shrink it.
var reviewRoundReserve = 20 * time.Minute

// verdict is the synthesis model's structured decision: approve outright or
// return a concrete fix list for the coder.
type verdict struct {
	Approved bool   `json:"approved"`
	Summary  string `json:"summary"`
	FixTier  string `json:"fix_tier"`
	// PriorFindingsResolved is the synthesizer's own report of whether every
	// finding in the PRIOR FINDINGS block is resolved or withdrawn. False on
	// round 1 (no priors) and whenever any prior remains open. It never
	// changes the verdict - it makes a non-converging review legible: a
	// revise with this true rests entirely on new findings.
	PriorFindingsResolved bool  `json:"prior_findings_resolved"`
	Fixes                 []fix `json:"fixes"`
}

// fix is one actionable finding the coder must address on the next round.
type fix struct {
	File       string `json:"file"`
	Issue      string `json:"issue"`
	Suggestion string `json:"suggestion"`
	Severity   string `json:"severity"`
	// Basis is what the finding blocks on - see validBases. Empty on older
	// persisted records and on model output outside the vocabulary; both are
	// left uncapped by capAdvisorySeverity.
	Basis string `json:"basis"`
}

// ReviewParkedError marks the review phase stopping and leaving the card for a
// human. The worker maps it to the park path: exit 0, completed callback, card
// left in review. Parked is not failed - a human picks the card up from review.
//
// Reason is the true cause. Several paths reach this sentinel and most write
// an accurate line of their own before returning it, but the cleanup fix pass
// renders Error() straight onto the card, so a fixed string would state a
// cause that is false there. The zero value keeps the attempts-cap wording,
// which is what a bare construction means.
type ReviewParkedError struct {
	Reason string
	// NoModel is true when the park is a model-selection failure rather than
	// findings left or a cap reached.
	NoModel bool
}

func (e *ReviewParkedError) Error() string {
	reason := e.Reason
	if reason == "" {
		reason = reviewParkedAttemptsCap
	}

	return "review parked: " + reason
}

// The causes a review park can have. Each is the phrase that follows
// "review parked: " on the card.
const (
	reviewParkedAttemptsCap  = "attempts cap exhausted without approval"
	reviewParkedServerCap    = "the board's review attempts cap was reached"
	reviewParkedNoTime       = "less than one round of container time left"
	reviewParkedNoReviewer   = "no reviewer model is selectable"
	reviewParkedNoFixModel   = "no fix model is selectable"
	reviewParkedFixExhausted = "no fix model other than the ones that already failed"
	reviewParkedSynthesisCap = "the synthesis verdict could not be produced within its turn cap"
)

// reviewCapParkHeading is the card-body record that the review loop ended at
// its attempts cap or the board's server cap. CM launches every run from todo,
// so the card's state cannot tell a finished loop from an interrupted one;
// this record does.
const reviewCapParkHeading = "Review Parked"

// reviewCoderOnlyFallbackLog is the card line written when the panel reviews
// with a coder's own model because no other model is selectable.
const reviewCoderOnlyFallbackLog = "review panel: no model other than this run's coders is selectable - reviewing with %s, a model that coded this card"

// reviewTimeLeft parks the review when less than reviewRoundReserve remains on
// the container deadline, before a verify run, panel, or fix round can be
// started that has no chance of finishing. round names the round a re-trigger
// resumes at in the card log.
func (o *run) reviewTimeLeft(ctx context.Context, round int) error {
	d := o.d
	dl := d.Cfg.Deadline

	if dl.IsZero() {
		return nil
	}

	remaining := time.Until(dl)
	if remaining >= reviewRoundReserve {
		return nil
	}

	// A deadline already behind us reads as "0s left", not a negative span.
	remaining = max(remaining, 0)

	d.logCard(ctx, "review parked: %s of container time left, less than the %s a review round needs - a re-trigger resumes at round %d",
		remaining, reviewRoundReserve, round)

	return &ReviewParkedError{Reason: reviewParkedNoTime}
}

// runReview is the review phase: the parent enters review (idempotent on
// resume), then the run delegates to the HITL path, to an adoptable recorded
// approval, or to the review loop.
func runReview(ctx context.Context, o *run) error {
	d := o.d
	cfg := d.Cfg

	// Idempotent on resume: only transition into review when not already there.
	if o.tc.State != "review" {
		if err := d.Ops.StartReview(ctx, cfg.CardID); err != nil {
			return fmt.Errorf("start review: %w", err)
		}
	}

	// A counter at the cap restarts round numbering at 1 only when the previous
	// loop finished: it parked at a cap and recorded so, or this is a fresh run
	// of a reopened card. Any other resume is an interrupted loop and keeps its
	// counter, so it resumes at the same round. The reset is local; the
	// server's review_attempts counter is monotonic.
	attemptsCap := cfg.ReviewAttemptsCap
	if attemptsCap <= 0 {
		attemptsCap = config.DefaultReviewAttemptsCap
	}

	capParked := extractSection(o.body, reviewCapParkHeading) != ""
	if capParked {
		o.clearSection(ctx, reviewCapParkHeading)
	}

	if o.tc.ReviewAttempts >= attemptsCap && (capParked || o.tc.Phase == "") {
		o.tc.ReviewAttempts = 0
	}

	plan, err := o.ensureVerify(ctx)
	if err != nil {
		return err
	}

	if cfg.Interactive {
		return o.runReviewHITL(ctx, plan)
	}

	adopted, aerr := o.tryAdoptApproval(ctx, plan)
	if aerr != nil {
		return aerr
	}

	if adopted {
		return nil
	}

	return o.reviewLoop(ctx, plan, 0)
}

// tryAdoptApproval adopts a recorded approval on resume when HEAD still equals
// the recorded SHA and the verify gate (if any) is green: it runs the recorded
// fixes as a non-escalating cleanup pass, clears the record and reports
// (true, nil). Any mismatch reports (false, nil); a park from the cleanup pass
// propagates.
func (o *run) tryAdoptApproval(ctx context.Context, plan verifyPlan) (bool, error) {
	d := o.d

	rec, ok := extractApproval(o.body)
	if !ok {
		return false, nil
	}

	// The recorded HEAD SHA must match the current branch HEAD.
	head, err := d.Git.Head(ctx)
	if err != nil || head == "" || head != rec.HeadSHA {
		slog.Debug("review: recorded approval HEAD does not match current branch - ignoring",
			"card_id", d.Cfg.CardID, "recorded", rec.HeadSHA, "current", head, "error", err)

		return false, nil
	}

	if rec.POC && !o.pocReview() {
		d.logCard(ctx, "review: the recorded approval came from a POC review - reviewing again at the full bar")

		return false, nil
	}

	// When a verify command is configured, re-run it. An approval never bypasses
	// a red verify.
	if len(plan.Argv) > 0 {
		vres, verr := o.runVerifyPlan(ctx, d.Cfg.Workspace, plan)
		if verr != nil {
			// Transport error during verify: do not adopt - falling through to
			// a fresh review is safer than proceeding unverified.
			slog.Warn("review: could not verify before adopting recorded approval",
				"card_id", d.Cfg.CardID, "error", verr)

			return false, nil
		}

		o.lastVerify = vres

		if vres.Status != verifyPassed {
			// Red or skipped verify: do not adopt.
			return false, nil
		}
	}

	// Adoption: the approval is valid and the gate is green.
	d.logCard(ctx, "review: adopted recorded approval from %s - skipping panel review", shortSHA(rec.HeadSHA))

	// Frame the review summary from the recorded summary, using the same helpers
	// the live path uses so the PR body and completion note are honest. An
	// approval with surviving fixes frames the summary as open findings; a clean
	// one carries the summary verbatim, matching the live approval path's framing
	// condition.
	o.reviewSummary = rec.Summary

	if len(rec.Fixes) > 0 {
		o.reviewSummary = approvedWithOpenFindings(rec.Summary)

		// rec.Summary is already the rendered findings text; it is the prompt.
		// A round of 0 means no round was recorded by this run, so the cleanup
		// pass's verify correction has no in-run round to attribute itself to.
		if err := o.cleanupPass(ctx, plan, fixRequest{Findings: rec.Summary, Round: 0, NoEscalate: true}, rec.Summary, rec.Fixes); err != nil {
			return false, err
		}
	}

	// Clear the approval record from the card body so a later, different review
	// is not confused by a stale approval.
	o.clearApproval(ctx)

	return true, nil
}

// reviewLoop is the autonomous review loop. Approval exits nil; each
// non-approval increments the card's review attempts and runs a fix. At the
// cliff (the round that would otherwise park) the gated authoritative pass
// takes over instead of parking on a cheap verdict - it is the sole park gate,
// except when the server's own ceiling refuses a cheap round's increment.
// The budget ledger is checked before every model-bearing step.
//
// consumed is the number of review rounds already run in-process this run: 0
// when this loop owns the whole phase, >0 when runReviewHITL hands over after
// a mid-run promotion. o.tc is a run-start snapshot; every in-process round
// that did not approve also incremented the server counter, so
// o.tc.ReviewAttempts + consumed mirrors the persisted count and round
// numbering stays resume-stable.
func (o *run) reviewLoop(ctx context.Context, plan verifyPlan, consumed int) error {
	d := o.d
	cfg := d.Cfg

	// Guard a mis-wired worker: a zero or negative cap would make the cliff trip
	// on the FIRST round and park (via the authoritative pass) every card
	// immediately. Fall back to CM's convention instead.
	attemptsCap := cfg.ReviewAttemptsCap
	if attemptsCap <= 0 {
		attemptsCap = config.DefaultReviewAttemptsCap
	}

	// creditCap clamps the per-run verify-red credit to what CM's server-side
	// ceiling leaves under this cap: config.MaxReviewAttemptsCap already
	// documents that the authoritative pass's final increments land the
	// counter at attemptsCap+1, so credit can widen the cliff only as far as
	// that headroom allows. A no-op at the default cap (min(3, 6-3) == 3);
	// zero at the maximum cap, so a cap of 6 gets no credit.
	creditCap := min(maxVerifyRedCredit, config.MaxReviewAttemptsCap-attemptsCap)

	// fixRan is whether the IMMEDIATELY PRECEDING fix round both ran to
	// completion and committed: a capped round clears it and a round that
	// landed nothing never sets it, because a red verify is charged to the
	// round behind it only when that round has not already been judged. A
	// capped round records itself in fixCappedPending instead, so the next
	// iteration can still charge a red verify to the bar axis - as a round
	// that hit its turn cap WITH a failing verify - without the cap alone
	// ever counting as a quality failure.
	fixRan := false

	// verifyRedCredit extends the cliff one round per verify-red round, so a
	// build failure costs fix-loop budget instead of a panel attempt.
	verifyRedCredit := 0

	for iter := range hardReviewIterationCap {
		// Round number continues across resumes: review_attempts persists the
		// count of prior rounds, so round N is stable for the body record.
		round := o.tc.ReviewAttempts + consumed + iter + 1

		if err := o.reviewTimeLeft(ctx, round); err != nil {
			return err
		}

		// At the cliff (the round that would otherwise park), run the gated
		// authoritative pass instead of another cheap round - never park on a cheap
		// verdict here, except when the server's own ceiling refuses this round's
		// increment. It is terminal: returns nil (finished) or parks.
		if round >= attemptsCap+verifyRedCredit {
			return o.authoritativeReview(ctx, plan, round, fixRan)
		}

		findings, fixTier, approved, vres, fixes, err := o.reviewRound(ctx, plan, round, false)
		if err != nil {
			return err
		}

		// Record this round on the parent card body for the complete review
		// history (CM's review-task workflow skill writes ## Review Findings the same way).
		o.recordReview(ctx, round, findings, approved, vres)

		if strings.HasPrefix(findings, verifyFailedPrefix) && verifyRedCredit < creditCap {
			verifyRedCredit++

			d.logCard(ctx, "review: round %d was a verify-gate failure, not a panel round - it does not consume a panel attempt (%d/%d)",
				round, verifyRedCredit, creditCap)
		}

		if approved {
			o.reviewSummary = findings // synthesis verdict summary (plus any surviving fixes), for the PR body

			// Record the approval on the card body BEFORE any post-approval
			// cleanup pass, so a park mid-cleanup does not lose the fact that
			// this round's verdict approved the change. The HEAD SHA captured
			// here is the commit the approval judged; the cleanup pass runs
			// after it, and if that pass later lands a fixup the recorded SHA
			// will no longer match HEAD - which is correct, because a resumed
			// run must not adopt an approval whose tree has moved on.
			o.recordApproval(ctx, findings, fixes)

			// Findings survived the critique round despite approval: run exactly
			// one non-escalating cleanup pass and finish either way. This is not
			// another review round - it never increments review attempts, never
			// loops back into the panel, and a transport error or a no-op commit
			// can never un-approve a verdict that already cleared review. A park
			// is the exception: budget, context limit and missing toolchain are
			// the points at which the worker learns the run must stop and push its
			// WIP, so they propagate. A turn cap on this optional pass does not -
			// cleanupPass keeps or drops whatever the capped coder committed.
			if len(fixes) > 0 {
				// Findings reach the PR body framed as open until a pass lands
				// them: an approval carrying raw findings text lets the PR model
				// narrate them as fixed (see approvedDespiteFindings).
				o.reviewSummary = approvedWithOpenFindings(findings)

				return o.cleanupPass(ctx, plan,
					fixRequest{Findings: findings, Round: round, FixTier: fixTier, NoEscalate: true}, findings, fixes)
			}

			return nil
		}

		// A committed fix behind a red gate failed. If the gate it followed was
		// green it regressed a working tree: discard its fixup (branch back to
		// preFixHead) and re-issue the panel mandate. A round truncated at its
		// cap cleared fixRan but left fixCappedPending, so a red gate behind it
		// still charges the bar.
		discarded := false

		// A capped round consumed the pending flag when its gate came back
		// red (the markFixFailed below); here its gate was green or skipped,
		// so the cap stays widen-only and the flag dies with the iteration.
		// Cleared unconditionally rather than left alone, so a pending flag
		// can never leak into a later round.
		cappedPending := o.fixCappedPending
		o.fixCappedPending = false

		if fixRan && vres.Status == verifyFailed {
			reason := "left the verify red"

			// round-1: the fix under judgement ran at the END of the previous
			// iteration, which is what fixRan carries forward.
			if o.prevRoundGreen && o.discardRegressingFix(ctx, round-1, o.lastPanelFindings) {
				reason = "regressed the verify"
				discarded = true

				// The verify tail describes a tree the branch no longer holds,
				// and the command it names passes on the restored one. The fix
				// round below gets the mandate the discarded fixup was chasing
				// instead - anything else sends the coder after a failure that
				// is already gone.
				findings = o.lastPanelFindings
			}

			o.markFixFailed(ctx, reason)
		} else if cappedPending && vres.Status == verifyFailed {
			// The round behind was truncated at its turn cap and still
			// committed a red tree: a full budget spent and nothing to show
			// for it is quality evidence on top of the volume evidence the
			// cap already charged, so the bar rises too. No regression
			// discard on this path - the capped round's partial work stays,
			// whatever the gate says about it.
			o.markFixFailed(ctx, "hit its turn cap with a failing verify")
		}

		// Recorded before the fix below runs, so every exit from this iteration -
		// the turn-cap retry's continue included - leaves the next round's
		// green->red comparison holding this round's real gate outcome rather
		// than a stale one from the round before.
		o.prevRoundGreen = discarded || vres.Status == verifyPassed

		// Carry this round's findings into the next round so the panel verifies
		// their resolution without importing new scope (cross-round memory).
		o.recordRoundFindings(findings)

		if _, err := o.incrementReviewAttempt(ctx, findings); err != nil {
			return err
		}

		req := fixRequest{Findings: findings, Round: round, FixTier: fixTier, CriticalFinding: hasCriticalFinding(fixes)}

		// The commit the branch sits on before this round's fix, read BEFORE it
		// runs: a fix that takes the gate from green to red is reset back to
		// here. CLEARED when the head cannot be read, never left alone - a value
		// left over from an earlier round would discard more than the fixup that
		// regressed the gate.
		o.preFixHead = ""

		if sha, herr := d.Git.Head(ctx); herr != nil {
			slog.Warn("review: could not record the pre-fix head",
				"card_id", cfg.CardID, "error", herr)
		} else {
			o.preFixHead = sha
		}

		committed, response, err := o.runFix(ctx, req)

		var mte *MaxTurnsError

		capped := errors.As(err, &mte)

		if err != nil && !capped {
			return err
		}

		// Nothing pushed: HEAD is exactly where the round before left it, so a
		// retry would spend a full panel re-critiquing a diff already judged.
		if capped && !committed {
			return err
		}

		o.recordFixResponse(ctx, req, response)
		o.recordLastFixBase(committed)

		// A round that spent its whole window - a hard MaxTurnsError or a
		// grace-turn landing that returns no error - is volume evidence: widen
		// while there is wider to run, and defer the quality verdict to the
		// next gate via fixCappedPending. A round that COMMITTED never parks
		// here at any rung: it is already counted against attemptsCap, so the
		// loop stays bounded, and the diff it pushed earns the next panel.
		//
		// The widening is keyed on the WIDTH this round actually ran at, not on
		// the step counter: the budget is clamped at the top rung, so a card
		// whose bar already seeds it there would keep buying rounds of identical
		// width while the log claimed each was wider.
		if committed && (capped || o.lastFixExhausted) {
			if o.fixSizing(req).Budget < maxBudgetStep {
				o.markFixCapped()

				d.logCard(ctx, "review: fix round %d spent its whole turn window - the next fix round runs wider", round)
			} else {
				d.logCard(ctx, "review: fix round %d spent its whole turn window at the widest setting", round)
			}

			// The pending flag defers the quality verdict: if this round's
			// committed tree leaves the next verify red, that red charges the
			// bar too; if the gate comes back green the flag dies unused.
			o.fixCappedPending = true

			// Cleared, not merely left alone: an earlier COMPLETED round would
			// otherwise leave this true and hand the next round's red verify to
			// the bar axis, blaming the model this cap just excused.
			fixRan = false

			continue
		}

		// Only a round that COMMITTED is handed forward. A round that landed
		// nothing is judged on the spot, and its HEAD is unchanged, so the next
		// round's verify is the same subprocess against the same tree and
		// carries no new information - charging it again would jump the bar two
		// rungs on the evidence of one round.
		fixRan = committed

		if !committed {
			o.markFixFailed(ctx, "produced no change")
		}
	}

	return fmt.Errorf("review exceeded the hard iteration cap of %d", hardReviewIterationCap)
}

// runReviewHITL is the HITL review loop: each round produces specialist findings
// (verify gate + review panel + synthesis), records them, and presents them to
// the human, who decides. Approve -> proceed to integrate; adjust -> apply the
// findings plus the human's feedback as a fix, then re-review. The human is the
// decision-maker, so there is no authoritative pass or auto-park; the hard
// iteration cap is only a runaway guard. On a mid-run promotion the loop falls
// back to autonomous decision semantics instead: the promoted round's verdict
// decides, and a rejection lands one fix and hands the remainder to reviewLoop,
// so the attempts cap, authoritative cliff, and park-not-approve semantics all
// apply.
func (o *run) runReviewHITL(ctx context.Context, plan verifyPlan) error {
	d := o.d

	// The gate model resolves on the first classification, not up front: a card
	// promoted mid-run closes the inbox, so every gate returns without a model
	// call, and the phase would otherwise record a selection for a model that
	// never runs. Resolved once and reused across rounds; the gates run
	// sequentially from this loop, so the captured slug needs no lock.
	resolved := ""
	resolveGateModel := func(ctx context.Context) string {
		if resolved == "" {
			resolved = o.emitOrchestratorModel(ctx, "review gate")
		}

		return resolved
	}

	for iter := range hardReviewIterationCap {
		round := o.tc.ReviewAttempts + iter + 1

		findings, fixTier, autoApproved, vres, fixes, err := o.reviewRound(ctx, plan, round, false)
		if err != nil {
			return err
		}

		o.recordReview(ctx, round, findings, autoApproved, vres)

		outcome, fb, gerr := o.gate(ctx, gateReviewDecision, resolveGateModel, presentFindings(findings, autoApproved))
		if gerr != nil {
			return gerr
		}

		switch outcome {
		case gateApprove:
			o.reviewSummary = findings
			// An approving verdict can now carry surviving findings, and nothing
			// on this path fixes them: the human saw them and approved anyway,
			// which is what the helper says.
			if !autoApproved || len(fixes) > 0 {
				o.reviewSummary = approvedDespiteFindings(findings)
			}

			return nil

		case gatePromoted:
			// No human decided anything - fall back to the autonomous decision
			// for the verdict already in hand (never re-run the round).
			if autoApproved {
				o.reviewSummary = findings
				if len(fixes) > 0 {
					o.reviewSummary = approvedWithOpenFindings(findings)
				}

				return nil
			}

			o.recordRoundFindings(findings)

			if _, err := o.incrementReviewAttempt(ctx, findings); err != nil {
				return err
			}

			req := fixRequest{
				Findings: findings, Round: round, FixTier: fixTier, CriticalFinding: hasCriticalFinding(fixes),
			}

			committed, response, ferr := o.runFix(ctx, req)
			if err := o.continueCappedFix(ctx, round, committed, ferr); err != nil {
				return err
			}

			o.recordFixResponse(ctx, req, response)

			d.logCard(ctx, "review: promoted mid-run with outstanding findings - continuing autonomously from round %d", round+1)

			// The inbox stays closed, so every later gate would return
			// gatePromoted instantly: hand the remainder to the autonomous loop
			// (attempts cap, authoritative cliff, park) and never re-enter this
			// one. iter+1 rounds ran in-process, each counted server-side.
			return o.reviewLoop(ctx, plan, iter+1)
		}

		o.recordRoundFindings(findings)

		mandate := mergeFeedback(findings, fb)

		if _, err := o.incrementReviewAttempt(ctx, mandate); err != nil {
			return err
		}

		req := fixRequest{
			Findings: mandate, Round: round, FixTier: fixTier, CriticalFinding: hasCriticalFinding(fixes),
		}

		committed, response, ferr := o.runFix(ctx, req)
		if err := o.continueCappedFix(ctx, round, committed, ferr); err != nil {
			return err
		}

		o.recordFixResponse(ctx, req, response)
	}

	return fmt.Errorf("HITL review exceeded the hard iteration cap of %d", hardReviewIterationCap)
}

// continueCappedFix drops a turn cap from a fix round that committed: the
// pushed diff earns the next review, as reviewLoop's capped arm decides. A cap
// on a round that committed nothing, and every other error, pass through.
func (o *run) continueCappedFix(ctx context.Context, round int, committed bool, err error) error {
	if _, capped := errors.AsType[*MaxTurnsError](err); !capped || !committed {
		return err
	}

	o.d.logCard(ctx, "review: fix round %d hit its turn cap after committing - reviewing what it pushed", round)

	return nil
}

// presentFindings is the chat message for the review-decision gate: the
// synthesized findings plus the automated recommendation (advisory; the human
// decides).
func presentFindings(findings string, autoApproved bool) string {
	rec := "revise"
	if autoApproved {
		rec = "approve"
	}

	return "Review findings (automated recommendation: " + rec + "):\n\n" + findings +
		"\n\nApprove to integrate, or tell me what you'd like changed."
}

// approvedDespiteFindings frames the review summary for the PR body when the
// human approved integration while the automated verdict still had open
// findings, so the PR model cannot narrate them as fixed. Any path that lets an
// approval coexist with open findings must frame the summary through this
// helper or one of its two autonomous siblings below - never assign the raw
// findings text.
func approvedDespiteFindings(findings string) string {
	return "The human reviewer approved integration despite these outstanding review findings (they were presented to the reviewer but not fixed):\n\n" + findings
}

// approvedWithOpenFindings is the autonomous sibling of approvedDespiteFindings:
// the verdict approved the change while findings survived the critique round
// and nothing fixed them.
func approvedWithOpenFindings(findings string) string {
	return "The review approved the change, but these findings survived the critique round and were not fixed:\n\n" + findings
}

// approvedWithFixesApplied frames the summary when the cleanup pass landed the
// surviving findings as a fixup, so the PR model reads them as addressed rather
// than open.
func approvedWithFixesApplied(findings string) string {
	return "The review approved the change. These findings survived the critique round and were applied in a follow-up cleanup pass:\n\n" + findings
}

// cleanupPass runs an approving verdict's surviving findings as one
// non-escalating fix pass and proves or drops the fixup. summary is the same
// findings text as req.Findings, framed by the approvedWith* helpers for the
// PR body. Only a park propagates; a turn cap and every other failure leave
// the run approved. A POC review never runs it: the surviving findings are
// reported only.
func (o *run) cleanupPass(ctx context.Context, plan verifyPlan, req fixRequest, summary string, fixes []fix) error {
	d := o.d

	if o.pocReview() {
		d.logCard(ctx, "review: approved with %d surviving finding(s) - a POC card reports them and runs no cleanup pass", len(fixes))

		return nil
	}

	if !worthCleanupPass(fixes) {
		d.logCard(ctx, "review: approved with %d surviving nit-only finding(s) - reported, no cleanup pass", len(fixes))

		return nil
	}

	// The commit the pass starts from, read BEFORE it runs: a fixup its own
	// verify cannot prove is reset back to here, and once the fixup exists this
	// commit is no longer what HEAD reads. An unreadable HEAD is not fatal - the
	// pass still runs, and the gate below reports the result it can no longer
	// discard.
	pre, herr := d.Git.Head(ctx)
	if herr != nil {
		slog.Warn("review: could not record the pre-cleanup head", "card_id", d.Cfg.CardID, "error", herr)

		pre = ""
	}

	// No review round follows this pass, so its response has no reader.
	committed, _, ferr := o.runFix(ctx, req)

	var mte *MaxTurnsError

	switch {
	case errors.As(ferr, &mte):
		// Ordered ahead of the park arm, which would otherwise match this too:
		// the pass is optional and the card is already approved, so a cap costs
		// the run nothing beyond whatever the coder did not get to. What it
		// committed is proven or dropped by the gate below like any other fixup.
		d.logCard(ctx, "review: the cleanup fix pass hit its turn cap - keeping what it committed, if anything")
	case isParkError(ferr) || isBudgetOrUsageLimit(ferr):
		d.logCard(ctx, "review: approved with %d surviving finding(s), but the cleanup fix pass parked - stopping: %s", len(fixes), ferr)

		return ferr
	case ferr != nil:
		d.logCard(ctx, "review: approved with %d surviving finding(s), but the cleanup fix pass failed - proceeding approved: %s", len(fixes), ferr)

		// The failed pass may have left partial edits uncommitted (a transport
		// error mid-run, before runFix ever reaches its own commit). Best-effort,
		// matching the sibling coder-run-failure discards elsewhere: untracked
		// files survive a hard reset, but a dirty tracked file left behind here
		// would otherwise carry into integrate's autosquash rebase and kill an
		// approved run.
		if herr := d.Git.HardReset(ctx, "HEAD"); herr != nil {
			slog.Warn("review: failed to discard the swallowed cleanup pass's partial edits", "card_id", d.Cfg.CardID, "error", herr)
		}

		return nil
	}

	if !committed {
		d.logCard(ctx, "review: approved with %d surviving finding(s), but the cleanup fix pass produced no change", len(fixes))

		return nil
	}

	o.reviewSummary = approvedWithFixesApplied(summary)

	d.logCard(ctx, "review: approved with %d surviving finding(s) - applied a non-escalating cleanup fix pass", len(fixes))

	// The fixup landed AFTER the gate that judged this tree ran, so nothing has
	// checked it: prove it or drop it.
	o.verifyCleanupFixup(ctx, plan, req.Round, pre, summary)

	return nil
}

// cleanupVerifyContext names the gate for logVerifyGate: the run's third gate
// position, after the review round's and the pre-commit one's.
const cleanupVerifyContext = "cleanup fix pass, after the fixup"

// cleanupVerifyCorrection is the clause appended to a recorded round's verify
// line when the cleanup fixup outlives its own gate: the line the round wrote
// describes a tree the branch no longer holds.
const cleanupVerifyCorrection = "the cleanup fix pass that followed this round is still on the branch, and its own verify did not pass"

// verifyCleanupFixup re-runs the verify plan over a committed cleanup fixup.
// Red, or unable to run at all: reset to pre (the tree the approving round
// verified) and revert the summary to open findings. Passed, inconclusive, or
// undiscardable: keep it, make its result the run's, and correct the round's
// recorded verify line when the kept fixup did not pass.
func (o *run) verifyCleanupFixup(ctx context.Context, plan verifyPlan, round int, pre, findings string) {
	if len(plan.Argv) == 0 {
		return
	}

	vres, err := o.runVerifyPlan(ctx, o.d.Cfg.Workspace, plan)
	if err != nil {
		if o.discardCleanupFixup(ctx, pre, findings, "verify could not run - "+err.Error()) {
			return
		}

		// Kept but unproven: the note is the only evidence left of why, and it
		// reaches the PR body through the NOT VERIFIED trailer.
		vres = verifyResult{Status: verifySkipped, Note: "the cleanup fix pass could not be verified: " + err.Error()}
	} else {
		o.logVerifyGate(ctx, vres, cleanupVerifyContext)

		if vres.Status == verifyFailed && o.discardCleanupFixup(ctx, pre, findings, "verify failed") {
			return
		}
	}

	o.lastVerify = vres

	if vres.Status != verifyPassed && round > 0 {
		o.recordReviewVerifyCorrection(ctx, round, findings, vres)
	}
}

// discardCleanupFixup resets the branch to pre - the commit the cleanup pass
// started from - and reverts the review summary to open findings, so no
// surface narrates fixes the branch no longer carries. It reports whether the
// fixup is actually gone: an unrecorded pre-cleanup commit or a failed reset
// leaves it in place, and the caller then has to report the gate result it
// would otherwise have discarded.
func (o *run) discardCleanupFixup(ctx context.Context, pre, findings, reason string) bool {
	if pre == "" {
		o.d.logCard(ctx, "review: the cleanup fix pass could not be discarded (%s) - the pre-cleanup commit was never recorded", reason)

		return false
	}

	if err := o.d.Git.HardReset(ctx, pre); err != nil {
		o.d.logCard(ctx, "review: the cleanup fix pass could not be discarded (%s): %s", reason, err)

		return false
	}

	o.reviewSummary = approvedWithOpenFindings(findings)

	o.d.logCard(ctx, "review: %s%s - the branch is back at %s", cleanupDiscardPrefix, reason, pre)

	return true
}

// discardRegressingFix resets the branch to the pre-fix head after a fix pass
// took the verify gate from green to red, so a later park hands the operator the
// mergeable tree instead of the regression. The fixup was pushed by the round
// that made it, so the remote is taken back with a lease against it.
//
// It reports whether the fixup is actually gone. Every failure path leaves the
// branch exactly as it found it and the caller falls back to charging the round
// "left the verify red", with the verify tail still the next fix's mandate,
// which is correct precisely because the failure is still there.
//
// fixRound is the round whose fix pass is being discarded - the round BEHIND
// the red gate that detected it, not the one detecting it. mandate is what that
// fix was sent to address, recorded on the card as un-actioned because the work
// aimed at it is being thrown away; it comes from the caller rather than from
// run state, since the cheap loop and the authoritative pass keep the findings
// they are acting on in different places.
func (o *run) discardRegressingFix(ctx context.Context, fixRound int, mandate string) bool {
	d := o.d

	if o.preFixHead == "" {
		return false
	}

	// tip is both what the reset drops and the lease the force-push expects: the
	// fixup this run pushed itself, so the remote sits on it too. A tip equal to
	// the pre-fix head means no fixup landed and there is nothing to discard - a
	// reset that changes nothing locally would still overwrite the remote.
	tip, err := d.Git.Head(ctx)
	if err != nil || tip == "" || tip == o.preFixHead {
		return false
	}

	if err := d.Git.HardReset(ctx, o.preFixHead); err != nil {
		d.logCard(ctx, "review: a fix pass regressed the verify (green -> red) but could not be discarded: %s", err)

		return false
	}

	if err := d.Git.ForcePushWithLease(ctx, d.Cfg.Branch, tip); err != nil {
		// The remote still holds the regression; put the local tree back on it
		// rather than leaving the two split.
		if rerr := d.Git.HardReset(ctx, tip); rerr != nil {
			d.logCard(ctx, "review: the fix discard left the branch at %s while the remote holds %s: %s",
				o.preFixHead, tip, rerr)
		}

		d.logCard(ctx, "review: a fix pass regressed the verify (green -> red) but the discard could not be pushed: %s", err)

		return false
	}

	d.logCard(ctx, "%s", reviewParkNote(
		fmt.Sprintf("review: fix round %d regressed the verify (green -> red); its fixup was discarded and the branch is back at %s - the findings it was addressing are recorded as unactioned:\n",
			fixRound, o.preFixHead),
		mandate))

	return true
}

// mergeFeedback folds the human's adjust feedback into the synthesized findings
// fed to the fix coder, so the fix run addresses both.
func mergeFeedback(findings, feedback string) string {
	if strings.TrimSpace(feedback) == "" {
		return findings
	}

	return findings + "\n\nADDITIONAL HUMAN FEEDBACK:\n" + feedback
}

// authoritativeReview is the gated strong pass run at the review cliff instead of
// parking on a cheap verdict: a strong, full-scope review; if it approves the
// card finishes; if it confirms real issues, ONE full-scope fix (on the card's
// current fix position, at a wider budget) and one strong re-review; still
// failing → park with the strong findings. It never loops. fixRan is the
// loop's flag for a fix that completed and committed on the round before the
// cliff: this pass's gate judges it, as the loop's own gate would have.
func (o *run) authoritativeReview(ctx context.Context, plan verifyPlan, round int, fixRan bool) error {
	d := o.d

	// reviewLoop delegates to this pass at the cliff, before its own
	// flag-consumption block can run, so a fix round capped on the round
	// immediately before the cliff may still carry an unsettled quality
	// verdict. This pass's verify gate is that settling gate: capture the flag
	// and clear it on entry - before any early return this pass can take, so
	// it can never ride into a park or error path - then settle from the
	// captured value once the gate result is known. A red gate charges a failed
	// fix round (moving the fix position past the capped fixer) before the fix
	// below is selected; a green or skipped gate consumes the flag with no
	// charge.
	cappedPending := o.fixCappedPending
	o.fixCappedPending = false

	// reviewLoop checked this at the top of the iteration that reached the
	// cliff; checked again here so authoritativeReview keeps its own entry
	// contract for any caller other than that cliff.
	if err := o.reviewTimeLeft(ctx, round); err != nil {
		return err
	}

	findings, fixTier, approved, vres, fixes, err := o.reviewRound(ctx, plan, round, true)
	if err != nil {
		return err
	}

	o.recordReview(ctx, round, findings, approved, vres)

	if approved {
		// Record the approval on the card body before proceeding, so a park
		// between here and the next phase does not lose the verdict. The HEAD
		// SHA is captured at verdict time - the commit the authoritative pass
		// approved - so a resumed run can verify the tree has not changed.
		o.recordApproval(ctx, findings, fixes)

		// Deliberately no cleanup pass here, unlike reviewLoop's approval branch:
		// this IS the cliff, so any surviving findings are simply surfaced
		// through reviewSummary (and the PR body) rather than spending another
		// full-scope fix run right before a park. They still reach the PR body
		// framed as open, never as raw findings text.
		o.reviewSummary = findings
		if len(fixes) > 0 {
			o.reviewSummary = approvedWithOpenFindings(findings)
		}

		return nil
	}

	o.lastFindings = findings

	switch {
	// A coder pin is not charged here: its position never moves, and the
	// charge would park the pin before the authoritative fix it always got.
	case fixRan && vres.Status == verifyFailed && !resolvePin(o.d.Registry, o.tc.ModelCoder):
		// The round behind committed a fix that left this gate red: a failed
		// fix round, charged before the fix below is selected so it runs the
		// position past that fixer. Unlike the loop's gate, nothing is
		// discarded here.
		o.markFixFailed(ctx, "left the verify red")
	case cappedPending && vres.Status == verifyFailed:
		// The round behind was truncated at its turn cap and still committed a
		// red tree: a full budget spent and nothing to show for it is quality
		// evidence on top of the volume evidence the cap already charged, so
		// it is charged as a failed round before the fix below is selected.
		o.markFixFailed(ctx, "hit its turn cap with a failing verify")
	}

	if _, err := o.incrementReviewAttempt(ctx, findings); err != nil {
		return err
	}

	// The commit the full-scope fix starts from, read BEFORE it runs, so a fix
	// that regresses the gate below can be discarded. Cleared on an unreadable
	// head for the same reason the loop clears it: a value left over from a
	// cheap round would discard more than the full-scope fixup.
	o.preFixHead = ""

	if sha, herr := d.Git.Head(ctx); herr != nil {
		slog.Warn("review: could not record the pre-fix head",
			"card_id", d.Cfg.CardID, "error", herr)
	} else {
		o.preFixHead = sha
	}

	// Gated full-scope fix - runs only because the authoritative review
	// confirmed real issues.
	req := fixRequest{
		Findings: findings, Round: round, FixTier: fixTier, Authoritative: true, CriticalFinding: hasCriticalFinding(fixes),
	}

	committed, response, err := o.runFix(ctx, req)
	if err := o.continueCappedFix(ctx, round, committed, err); err != nil {
		return err
	}

	o.recordFixResponse(ctx, req, response)
	o.recordLastFixBase(committed)

	// One strong re-review of the full change.
	round2 := round + 1

	findings2, _, approved2, vres2, fixes2, err := o.reviewRound(ctx, plan, round2, true)
	if err != nil {
		return err
	}

	o.recordReview(ctx, round2, findings2, approved2, vres2)

	if approved2 {
		// Record the approval on the card body before proceeding, so a park
		// between here and the next phase does not lose the re-review verdict.
		// The HEAD SHA is captured at verdict time so a resumed run can verify
		// the tree has not changed.
		o.recordApproval(ctx, findings2, fixes2)

		o.reviewSummary = findings2
		if len(fixes2) > 0 {
			o.reviewSummary = approvedWithOpenFindings(findings2)
		}

		return nil
	}

	// The full-scope fix ran between this pass's two gates, so a green-then-red
	// pair is that fix regressing a tree that worked - the same event the cheap
	// loop's arm discards, on the route that actually parks. Discarding it here
	// is what puts the mergeable commit under the operator's park instead of one
	// revision behind it, with nothing saying the green commit exists. Every git
	// failure inside leaves the branch alone and parks on the red tree.
	parkFindings := findings2
	discarded := false

	if vres.Status == verifyPassed && vres2.Status == verifyFailed &&
		o.discardRegressingFix(ctx, round, findings) {
		discarded = true

		// The verify tail describes a tree the branch no longer holds; what is
		// still outstanding is the mandate the discarded fix was sent to address.
		parkFindings = findings

		// Recorded exactly as the loop records it, so the run's account of which
		// fixers failed does not depend on which gate caught them.
		o.markFixFailed(ctx, "regressed the verify")
	}

	o.lastFindings = parkFindings

	n, err := o.incrementReviewAttempt(ctx, parkFindings)
	if err != nil {
		return err
	}

	// Park with the strong findings. n is the persisted counter after both
	// increments, and is the card's only visible record of how many rounds the
	// configured cap actually bought. A discard changes what the park is handing
	// over: the branch is mergeable, which is the first thing the operator needs
	// to know.
	head := fmt.Sprintf("review parked after %d attempts (authoritative pass) - outstanding findings:\n", n)

	switch {
	case discarded:
		head = fmt.Sprintf("review parked after %d attempts (authoritative pass); the authoritative fix regressed the verify and was discarded, so the branch is back on the tree its gate passed - outstanding findings:\n", n)
	case o.lastPriorResolved:
		head = fmt.Sprintf("review parked after %d attempts (authoritative pass); the final round resolved every earlier finding - the outstanding items are new observations:\n", n)
	}

	d.logCard(ctx, "%s", reviewParkNote(head, parkFindings))

	return o.capPark(ctx, reviewParkedAttemptsCap)
}

// recordRoundFindings sets lastFindings (this round's raw output, always) and
// lastPanelFindings (the most recent SYNTHESIZED panel verdict). A verify-red
// round's findings are the gate's output tail, not a panel verdict, so they
// never overwrite lastPanelFindings - otherwise a run of verify-red rounds
// would erase the panel's mandate from cross-round memory. Shared by every
// non-authoritative write site (the autonomous loop and both HITL branches);
// the authoritative pass writes lastFindings directly since nothing ever
// reads either field back on that path.
func (o *run) recordRoundFindings(findings string) {
	o.lastFindings = findings

	if !strings.HasPrefix(findings, verifyFailedPrefix) {
		o.lastPanelFindings = findings
	}
}

// priorContext is the cross-round context a review round's panel and
// synthesis receive: the prior findings, then the response of the fix round
// that answered exactly those findings. The authoritative pass reads the
// recorded history instead, where each round's response already sits inside
// its own section, so it gets no separate slot to repeat it.
func (o *run) priorContext(authoritative bool) string {
	if authoritative {
		return priorFindingsBlock(o.authoritativeHistory())
	}

	findings, response := o.lastPanelFindings, o.lastPanelFixResponse
	if findings == "" {
		findings, response = o.lastFindings, o.lastFixResponse
	}

	return priorFindingsBlock(findings) + fixResponseBlock(response)
}

// authoritativeHistory is the recorded review history the authoritative pass
// reads. A fresh run's body may still hold a finished run's rounds, kept as
// history, so it reads only the rounds this run recorded.
func (o *run) authoritativeHistory() string {
	if o.tc.Phase != "" {
		return recentReviewFindingsHistory(o.body)
	}

	rounds := slices.Sorted(maps.Keys(o.reviewRounds))
	rounds = rounds[max(0, len(rounds)-reviewHistoryWindow):]

	sections := make([]string, 0, len(rounds))

	for _, r := range rounds {
		if sec := extractSection(o.body, reviewRoundHeading(r)); sec != "" {
			sections = append(sections, sec)
		}
	}

	return strings.Join(sections, "\n\n")
}

// incrementReviewAttempt calls IncrementReviewAttempts and treats
// ContextMatrix's ceiling rejection as an implicit park (ReviewParkedError)
// instead of a hard failure, so a card whose persisted counter already sits at
// the ceiling parks gracefully rather than erroring out mid-review. CM's counter
// is monotonic for the card's lifetime, so every increment site can hit it, not
// just the authoritative pass. Returns the new running total on success.
func (o *run) incrementReviewAttempt(ctx context.Context, findings string) (int, error) {
	n, err := o.d.Ops.IncrementReviewAttempts(ctx, o.d.Cfg.CardID)
	if err == nil {
		return n, nil
	}

	if errors.Is(err, cmclient.ErrReviewAttemptsCapped) {
		o.d.logCard(ctx, "%s", reviewParkNote("review parked at server cap - outstanding findings:\n", findings))

		return 0, o.capPark(ctx, reviewParkedServerCap)
	}

	return 0, fmt.Errorf("increment review attempts: %w", err)
}

// capPark records on the card that the review loop ended at a cap, so the next
// run restarts round numbering instead of resuming, and returns the park.
func (o *run) capPark(ctx context.Context, reason string) error {
	park := &ReviewParkedError{Reason: reason}

	o.recordSection(ctx, reviewCapParkHeading, "## "+reviewCapParkHeading+"\n\n"+park.Error())

	return park
}

// reviewRound runs one review pass and returns the outstanding findings text,
// whether the work is approved, the round's verify result, the verdict's raw
// fix list, and any fatal error (budget park, transport). fixes is nil when
// no verdict ran (the verify-failed short-circuit) and carries v.Fixes -
// possibly non-empty even when approved - from whichever verdict path
// produced it otherwise; it lets the caller act on findings that survived
// approval without re-parsing the rendered findings text. The tri-state
// verify gate runs first: FAILED short-circuits to the fix loop (redacted
// output tail as the finding) WITHOUT spending reviewer tokens; SKIPPED logs
// loudly and proceeds to the specialists WITHOUT the fix loop (a
// missing/timed-out gate is not a defect to fix); PASSED (or no command)
// proceeds. On any gate outcome that reaches them, the review panel fans
// out and the synthesis verdict decides.
func (o *run) reviewRound(ctx context.Context, plan verifyPlan, round int, authoritative bool) (findings string, fixTier string, approved bool, vres verifyResult, fixes []fix, err error) {
	// lastPriorResolved reflects ONLY the most recent round that actually
	// produced a verdict: reset before the verify gate so a round that
	// short-circuits on verify-red (no verdict, settleVerdict never runs)
	// cannot leave a stale true from an earlier round in place - the
	// authoritative pass's park head reads this field, and it must never
	// claim a resolution the final round did not evaluate. settleVerdict
	// sets it truthfully once a verdict exists; under-claiming (false) is
	// the safe direction for everything short of that.
	o.lastPriorResolved = false

	// Budget gate before the verify subprocess too - the gate may be cheap, but
	// the fix run it can trigger is not, and we park before doing any work.
	if err := o.ledger.Check(); err != nil {
		return "", "", false, verifyResult{}, nil, err
	}

	if len(plan.Argv) > 0 {
		res, verr := o.runVerifyPlan(ctx, o.d.Cfg.Workspace, plan)
		if verr != nil {
			return "", "", false, verifyResult{}, nil, verr
		}

		vres = res

		o.logVerifyRound(ctx, res, round)

		switch res.Status {
		case verifyFailed:
			// Gate failure goes STRAIGHT to the fix loop without burning reviewer
			// tokens. The redacted output tail is the finding the coder fixes.
			// No verdict ran, so the fix run falls back to the card tier (empty fixTier).
			return verifyFailedFindings(plan, res.Output), "", false, vres, nil, nil
		case verifySkipped:
			// A missing or timed-out gate is inconclusive, not a defect: proceed to
			// the specialists without a fix loop. logVerifyRound already said so.
		case verifyPassed:
			// Proceed to the specialist panel.
		}
	}

	// Gate passed, skipped, or absent - the gate is a cheap pre-filter, not a
	// substitute for review, so specialists always run. With mob session
	// review on, a panel discussion replaces the specialist pass for
	// non-authoritative rounds (the authoritative pass keeps the proven solo
	// machinery); a failed discussion degrades to the fan-out below.
	if o.d.Cfg.Mob.reviews() && !authoritative {
		if v, ok := o.mobReviewVerdict(ctx); ok {
			o.settleVerdict(ctx, &v, round)

			if v.Approved {
				return strings.TrimSpace(formatFixes(v)), v.FixTier, true, vres, v.Fixes, nil
			}

			return strings.TrimSpace(formatFixes(v)), v.FixTier, false, vres, v.Fixes, nil
		}
	}

	specialistFindings, err := o.runSpecialists(ctx, authoritative)
	if err != nil {
		return "", "", false, vres, nil, err
	}

	if err := o.ledger.Check(); err != nil {
		return "", "", false, vres, nil, err
	}

	v, err := o.synthesize(ctx, specialistFindings, round, authoritative)
	if err != nil {
		return "", "", false, vres, nil, err
	}

	o.settleVerdict(ctx, &v, round)
	o.withholdNonBlockingFixes(ctx, &v)

	if v.Approved {
		return strings.TrimSpace(formatFixes(v)), v.FixTier, true, vres, v.Fixes, nil
	}

	return strings.TrimSpace(formatFixes(v)), v.FixTier, false, vres, v.Fixes, nil
}

// reviewWrapUpMessage lands the specialist the way coders land: findings
// emitted in the required format beat a silent max_turns death.
const reviewWrapUpMessage = "You are nearly out of turns. Stop investigating and output your findings NOW in the required format. An incomplete findings list is useful; no findings is not."

const reviewWrapUpTurns = 3

// fixDeltaMaxBytes bounds the fix-delta context block. The delta is context,
// not the review scope; a fix large enough to blow this bound is visible in
// the full diff regardless.
const fixDeltaMaxBytes = 32768

// recordLastFixBase sets lastFixBase from preFixHead when a fix round
// committed and preFixHead was actually read - never on a no-op round, and
// never when the Head read that should have populated preFixHead failed.
// lastFixBase is documented to never clear once set (see its field comment),
// so assigning an empty preFixHead here would erase a previously valid base
// instead of just skipping this update.
func (o *run) recordLastFixBase(committed bool) {
	if committed && o.preFixHead != "" {
		o.lastFixBase = o.preFixHead
	}
}

// fixDeltaBlock renders what the previous round's fix changed, as labeled
// context for the next round's panel. The full-scope diff is deliberately
// untouched: a fix can land code outside the delta it targeted, so scope
// stays the whole branch - this block only lets a reviewer tell fix-introduced
// code from delivered work, which the severity rules key on. Empty when no
// fix has committed yet, when the delta cannot be read, or when it is empty.
func (o *run) fixDeltaBlock(ctx context.Context) string {
	if o.lastFixBase == "" {
		return ""
	}

	delta, err := o.d.Git.Diff(ctx, o.lastFixBase)
	if err != nil {
		slog.Warn("review: could not read the fix delta", "card_id", o.d.Cfg.CardID, "error", err)

		return ""
	}

	if strings.TrimSpace(delta) == "" {
		return ""
	}

	return "\nPREVIOUS ROUND'S FIX (this delta was landed in response to the PRIOR FINDINGS.\nIt is context, not the review scope. When a finding of yours concerns code this\ndelta introduced, say so explicitly in the finding):\n" +
		fencedDiff(truncateBytes(delta, fixDeltaMaxBytes)) + "\n"
}

// runSpecialists fans the panel's lenses (panelLenses) out as parallel
// read-only child agents over the branch diff and returns their concatenated
// findings. Each child's spend is recorded on the ledger and reported per result.
func (o *run) runSpecialists(ctx context.Context, authoritative bool) (string, error) {
	d := o.d
	cfg := d.Cfg

	// The authoritative pass is FULL scope even when a delta snapshot exists: it
	// re-widens to the base branch so the strong panel reviews the whole change,
	// not just the latest increment.
	base := o.lastReviewBase
	if base == "" || authoritative {
		base = cfg.BaseBranch
	}

	diff, err := d.Git.Diff(ctx, base)
	if err != nil {
		return "", fmt.Errorf("review diff: %w", err)
	}

	panel := o.reviewPanel(ctx, estimateTokens(diff), authoritative)
	if len(panel) == 0 {
		d.logCard(ctx, "review: no model is selectable for the reviewer role - parking the card in review for a human")

		return "", &ReviewParkedError{Reason: reviewParkedNoReviewer, NoModel: true}
	}

	d.logCard(ctx, "review panel: %s", panelSummary(panel))

	if distinct := registry.DistinctModels(panel); len(panel) > 1 && distinct < 2 &&
		o.firstNote(fmt.Sprintf("panel-collapsed/%s/%d", panel[0].RequestedTier, distinct)) {
		d.logCard(ctx, "review panel collapsed to %d distinct model(s) - an approval from it is single-model evidence", distinct)
	}

	// The authoritative pass is the last thing before parking the card for a
	// human. When no seat met the bar it asked for, the pass still RUNS -
	// refusing would spend a whole run to say nothing - but the card records
	// that the verdict came from an under-powered panel.
	if authoritative && panelBelowBar(panel) && o.firstNote("authoritative-below-bar") {
		d.logCard(ctx, "authoritative review ran below its bar: no seat cleared %s, and the panel held %d distinct model(s) - the verdict stands, weigh it accordingly",
			panel[0].RequestedTier, registry.DistinctModels(panel))
	}

	lenses := o.panelLenses()

	// Prior findings are constant across the lenses: the same previous-round
	// context goes to every seat (cross-round memory).
	prior := o.priorContext(authoritative)

	// Constant across the lenses, same as prior: the fix delta is per-round
	// context, not per-seat.
	fixDelta := o.fixDeltaBlock(ctx)

	specs := make([]harness.SubagentSpec, len(lenses))
	for i, l := range lenses {
		specs[i] = harness.SubagentSpec{
			Role: l.role,
			Prompt: fmt.Sprintf(specialistPrompt, o.skillEngage(), o.grounding, readRootsBlock(d.ReadRoots),
				l.prompt, o.tc.Title, o.taskDescription, diff, prior, fixDelta),
			Model:         panel[i].Model,
			MaxTurns:      cfg.MaxTurns,
			ContextWindow: panel[i].ContextWindow,
			WrapUpTurns:   reviewWrapUpTurns,
			WrapUpMessage: reviewWrapUpMessage,
		}
	}

	client := d.Client
	if o.progress != nil {
		client = progressClient{LLM: d.Client, onDelta: o.progress.onDelta}
	}

	results, err := o.spawnSubagents(ctx, client, cfg.Workspace, specs,
		harness.SubagentOpts{
			DefaultModel:       cfg.DefaultModel,
			ToolOutputMaxBytes: cfg.ToolOutputMax,
			RedactToolOutput:   d.Redact,
			ExtraReadOnlyTools: reviewSubagentTools(cfg.CardID, cfg.Workspace, d.ReadRoots, d.SkillTool, d.ReadRootsLog),
			// Same helper every phase run uses, so children never drift. Not
			// harnessConfig: it would decide replay for a default model the
			// panel may never run.
			Reasoning: o.reasoning(),
		})
	if err != nil {
		return "", fmt.Errorf("spawn review specialists: %w", err)
	}

	var b strings.Builder

	for i, res := range results {
		// The read-only specialist panel runs via execFanout, which
		// exposes no per-subagent wall time, so duration is 0 (omitted on the
		// wire); phase and step still ride the report.
		o.spendAndReport(ctx, o.ledger, cfg.CardID, "review: report specialist usage failed",
			res.Result, specs[i].Model, "main", 0, "role", res.Role)

		// The seat keeps its truncated section this round; the blacklist and
		// exclusion keep its model off later panels and the orchestrator seats. A
		// pin seats its model whatever the exclusion set holds, so a model
		// already excluded is not recovered again. The cap is advisory here: no
		// seat re-runs, and the exclusion holds either way.
		if res.Err == nil && res.Result.Reason == harness.ReasonIncapable && !o.excludedModels()[specs[i].Model] {
			if rerr := o.recoverIncapable(ctx, incapableError(specs[i].Model, res.Result)); rerr != nil {
				slog.Warn("review: specialist model incapable and re-selection cap exhausted",
					"card_id", cfg.CardID, "error", rerr)
			}
		}

		b.WriteString(o.specialistSection(ctx, res))
	}

	// Capture the reviewed head as the next round's delta base (mirrors CM's
	// review-task workflow skill, which records review_completed head=<sha>), so
	// rounds 2+ review only the change
	// since this review. Best-effort: the activity-log line is for the audit trail;
	// on crash-resume lastReviewBase starts empty and the next round re-runs full.
	if sha, herr := d.Git.Head(ctx); herr == nil && sha != "" {
		o.lastReviewBase = sha
		d.logCard(ctx, "review snapshot %s", sha)
	}

	return b.String(), nil
}

// specialistSection renders one specialist's findings section - heading plus
// body - for the review synthesis input.
func (o *run) specialistSection(ctx context.Context, res harness.SubagentResult) string {
	var b strings.Builder

	b.WriteString("## ")
	b.WriteString(res.Role)
	b.WriteString(" findings\n")

	switch {
	case res.Err != nil:
		slog.Warn("review: specialist run failed", "card_id", o.d.Cfg.CardID, "role", res.Role, "error", res.Err)
		b.WriteString("(specialist run failed: " + res.Err.Error() + ")\n")
	case res.Result.Reason != "done":
		// The findings were never emitted in final form - the child hit a
		// turn cap, its context window, a cost cap, or was judged
		// incapable. Whatever the reason, telling the synthesizer the lens
		// is truncated stops an empty section from reading as a clean
		// bill. Keyed on != done so a reason this code has never heard of
		// fails FLAGGED, not clean.
		slog.Warn("review: specialist stopped early", "card_id", o.d.Cfg.CardID, "role", res.Role, "reason", res.Result.Reason, "turns", res.Result.Turns)
		o.d.logCard(ctx, "review: the %s specialist stopped early (%s) - its findings are truncated or missing", res.Role, res.Result.Reason)
		b.WriteString("(this specialist stopped early: " + res.Result.Reason + "; anything below is truncated, and silence is NOT a clean bill)\n")
		b.WriteString(res.Output)
		b.WriteString("\n")
	default:
		b.WriteString(res.Output)
		b.WriteString("\n")
	}

	return b.String()
}

// reviewPanel returns one seat per panel lens. A reviewer pin that applies to
// the run's channel overrides the entire panel: every seat runs on the pinned model,
// and every seat after the first is flagged as a repeat so one model's opinion
// cannot read as several agreeing ones. Otherwise the registry selects a
// diverse panel for the requested tier (the card's, or the authoritative
// mapping on that pass), excluding every model that coded on this run unless no
// other model is selectable, and any seat that could not be served at that tier
// reports its shortfall.
func (o *run) reviewPanel(ctx context.Context, estTokens int, authoritative bool) []registry.Pick {
	size := len(o.panelLenses())

	// The authoritative pass sits one tier above the card, at least complex, so
	// it never judges below the card's own bar before parking.
	tier := o.cardSizing.Bar
	if authoritative {
		tier = authoritativeTier(o.cardSizing.Bar)
	}

	if resolvePin(o.d.Registry, o.tc.ModelReviewer) {
		seat := offLadderPick(o.d.Registry, o.tc.ModelReviewer, registry.RoleReviewer, tier, registry.SourcePinned)

		panel := make([]registry.Pick, size)
		for i := range panel {
			panel[i] = seat
			// Every seat after the first repeats seat 1. Flagged, so the card
			// log cannot read one model's opinion as three agreeing ones.
			panel[i].Duplicate = i > 0

			// A pinned panel is still a per-seat selection, so the transcript
			// carries a line per seat exactly as the selected panel does.
			o.noteShortfall(ctx, "review panel", "", panel[i], registry.SelectionReport{})
		}

		return panel
	}

	if o.tc.ModelReviewer != "" {
		o.warnUnresolvablePin(ctx, "reviewer", o.tc.ModelReviewer, "")
	}

	in := registry.SelectInput{
		Role:      registry.RoleReviewer,
		Tier:      tier,
		EstTokens: estTokens,
		// Exclude both the models that coded this run (a model should not review its
		// own work) and any model proven harness-incapable this run (recoverIncapable
		// records it). Merged so neither set masks the other.
		Exclude: o.reviewExclusions(),
	}

	seats := o.d.Registry.SelectReviewPanelReport(in, size)

	// The coder exclusion yields only when nothing else is selectable, so a
	// one-model catalog reviews instead of parking every card. Incapable and
	// blacklisted models stay barred.
	if len(seats) == 0 && len(o.coderModels) > 0 {
		in.Exclude = o.excluded
		seats = o.d.Registry.SelectReviewPanelReport(in, size)

		if len(seats) > 0 && o.firstNote("review-coder-only") {
			o.d.logCard(ctx, reviewCoderOnlyFallbackLog, seats[0].Pick.Model)
		}
	}

	// One label for the whole panel: seats that fell the same distance are one
	// fact, and the panel summary below carries the per-seat detail.
	for _, seat := range seats {
		o.noteShortfall(ctx, "review panel", "", seat.Pick, seat.Report)
	}

	return registry.SeatPicks(seats)
}

// reviewExclusions is the union of the coder models (a model must not review its
// own code) and the per-card incapable set (models that could not drive the tool
// loop). Both feed the review panel's diversity Exclude so neither is re-picked.
func (o *run) reviewExclusions() map[string]bool {
	excl := make(map[string]bool, len(o.coderModels)+len(o.excluded))
	for m := range o.coderModels {
		excl[m] = true
	}

	for m := range o.excluded {
		excl[m] = true
	}

	return excl
}

// mobFallback records a mob-review degradation and returns the no-verdict
// result that sends the round to the solo fan-out. It logs to the card, not
// just the transcript: a review that quietly changed shape otherwise looks
// identical to one that did not.
func (o *run) mobFallback(ctx context.Context, reason string, err error) (verdict, bool) {
	if err != nil {
		slog.Warn("mob review: "+reason+"; solo fallback", "card_id", o.d.Cfg.CardID, "error", err)
	} else {
		slog.Warn("mob review: "+reason+"; solo fallback", "card_id", o.d.Cfg.CardID)
	}

	o.d.logCard(ctx, "review: mob discussion unavailable (%s) - falling back to the solo specialist panel", reason)

	return verdict{}, false
}

// mobReviewVerdict convenes the review discussion and parses its synthesis
// into the existing verdict shape, with ONE moderator repair on a parse
// failure (mirroring synthesize's repair turn). ok=false on any failure -
// the caller falls back to the specialist fan-out (see mobFallback). On
// success it records the review snapshot head, exactly like runSpecialists -
// the mob briefing itself never uses it, but a later round that falls back
// to the solo fan-out does.
func (o *run) mobReviewVerdict(ctx context.Context) (verdict, bool) {
	briefing, err := o.mobReviewBriefing(ctx)
	if err != nil {
		return o.mobFallback(ctx, "briefing failed", err)
	}

	seats := min(o.d.Cfg.Mob.Participants, len(reviewLenses))

	t := mob.Topic{
		Kind:     "review",
		Briefing: briefing,
		Lenses:   reviewLenses[:seats],
		Rounds:   1,
		Blind:    true,
		SynthesisPrompt: fmt.Sprintf(reviewSynthesisPrompt,
			o.grounding, o.tc.Title, o.taskDescription),
	}

	out, ok := o.mobDiscuss(ctx, t)
	if !ok {
		return o.mobFallback(ctx, "discussion failed", nil)
	}

	v, perr := parseVerdict(out.Synthesis)
	if perr != nil {
		repaired, rerr := o.mobResynthesize(ctx, t, out, perr.Error())
		if rerr != nil {
			return o.mobFallback(ctx, "repair synthesis failed", rerr)
		}

		v, perr = parseVerdict(repaired)
		if perr != nil {
			return o.mobFallback(ctx, "verdict parse failed after repair", perr)
		}
	}

	if sha, herr := o.d.Git.Head(ctx); herr == nil && sha != "" {
		o.lastReviewBase = sha
		o.d.logCard(ctx, "review snapshot %s", sha)
	}

	return v, true
}

// mobReviewBriefing assembles the discussion briefing: the branch diff against
// the base branch plus the prior round's findings and the response of the fix
// that answered them. The moderator reads the briefing as the transcript's
// first entry, so its verdict sees the same context. The diff is never scoped to
// a review snapshot, because a fix can land code outside the delta it targeted
// and every mob round after the first follows a fix. The solo fan-out does
// scope to the snapshot on those rounds, so it carries that gap.
func (o *run) mobReviewBriefing(ctx context.Context) (string, error) {
	diff, err := o.d.Git.Diff(ctx, o.d.Cfg.BaseBranch)
	if err != nil {
		return "", fmt.Errorf("review diff: %w", err)
	}

	return fmt.Sprintf(reviewBriefing, o.grounding, readRootsBlock(o.d.ReadRoots),
		o.tc.Title, o.taskDescription, fencedDiff(diff), o.priorContext(false), o.fixDeltaBlock(ctx)), nil
}

// synthesize runs ONE orchestrator-model call that reads the panel's findings
// and emits the structured verdict. The verdict JSON is parsed with the
// same extractJSON + one repair turn the planner uses. A turn-capped attempt is
// retried once with an emit-now instruction; a second cap, or a retry that lands
// but produces unparseable output, both park the card with the specialist
// findings recorded on the body under this round's heading - synthesis is
// read-only, so there is no half-done tree to protect, and a park that
// preserves the paid-for findings lets a resume continue instead of re-buying
// the panel. Only a parse failure with no cap anywhere in the call is fatal.
func (o *run) synthesize(ctx context.Context, findings string, round int, authoritative bool) (verdict, error) {
	d := o.d
	cfg := d.Cfg

	model := o.synthesisModel(ctx)

	var (
		v       verdict
		lastErr error
		capped  bool
		// wasCapped records that the turn cap fired at some point in this call,
		// independent of capped: capped resets to false once a later attempt
		// returns without hitting the cap, but a retry that lands unparseable
		// output is still cap-caused work, not a plain parse failure - it must
		// park with the specialist findings preserved, the same as a second cap,
		// not fail the run.
		wasCapped bool
		// reselected is whether an incapable model has already been replaced:
		// the synthesis retries on a re-selected model once.
		reselected bool
	)

	for attempt := range 2 {
		if err := o.ledger.Check(); err != nil {
			return verdict{}, err
		}

		repair := ""

		switch {
		case attempt > 0 && capped:
			repair = capRetryBlock()
		case attempt > 0:
			repair = repairBlock(lastErr.Error())
		}

		task := o.synthesisTask(authoritative, findings, repair)

		res, err := o.synthesisRun(ctx, task, model)

		// The incapable model ran no tools, so the same attempt reruns on the
		// re-selected model, once.
		if ie, ok := errors.AsType[*IncapableError](err); ok && !reselected {
			reselected = true

			if rerr := o.recoverIncapable(ctx, ie); rerr != nil {
				return verdict{}, fmt.Errorf("synthesis run: %w", rerr)
			}

			if next := o.synthesisModel(ctx); next != model {
				if lerr := o.ledger.Check(); lerr != nil {
					return verdict{}, lerr
				}

				model = next
				res, err = o.synthesisRun(ctx, task, model)
			}
		}

		var mte *MaxTurnsError

		switch {
		case errors.As(err, &mte) && attempt == 0:
			capped = true
			wasCapped = true
			lastErr = err

			d.logCard(ctx, "review: synthesis hit its turn cap - retrying once with an emit-now instruction")

			continue
		case errors.As(err, &mte):
			return verdict{}, o.parkSynthesisCap(ctx, round, findings)
		case err != nil && !errors.Is(err, harness.ErrEmptyResponse):
			// An empty-reply streak is not returned: it fails the parse below like
			// any unparseable verdict, so it repairs, or parks after a cap.
			return verdict{}, fmt.Errorf("synthesis run: %w", err)
		}

		capped = false

		v, lastErr = parseVerdict(res.Output)
		if lastErr == nil {
			return v, nil
		}

		slog.Warn("review: verdict parse failed", "card_id", cfg.CardID, "attempt", attempt, "error", lastErr)
	}

	// The cap already fired once this call: a garbage retry is still cap-caused
	// - the specialist findings are paid for and the tree is untouched by
	// synthesis, so park and preserve them exactly as the second-cap path does,
	// rather than falling out to the fatal parse error and losing the round.
	if wasCapped {
		return verdict{}, o.parkSynthesisCap(ctx, round, findings)
	}

	return verdict{}, fmt.Errorf("verdict parse failed after repair: %w", lastErr)
}

// synthesisModel resolves the orchestrator model synthesis runs on, skipping
// the models excluded this run.
func (o *run) synthesisModel(ctx context.Context) string {
	return o.emitOrchestratorModel(ctx, "review synthesis")
}

// synthesisRun runs one synthesis call on model and accounts for its spend.
func (o *run) synthesisRun(ctx context.Context, task, model string) (harness.Result, error) {
	res, dur, err := o.runModelSynthesis(ctx, o.d.ReadTools, task, model, o.orchestratorEffort())

	o.spendAndReport(ctx, o.ledger, o.d.Cfg.CardID, "review: report synthesis usage failed", res, model, "main", dur)

	return res, err
}

// synthesisTask renders this round's synthesis prompt: the specialist variant,
// or the single-reviewer one on a POC review. Two literal calls keep vet's
// printf check on both templates.
func (o *run) synthesisTask(authoritative bool, findings, repair string) string {
	prior := o.priorContext(authoritative)

	if o.pocReview() {
		return fmt.Sprintf(genericSynthesisPrompt, o.grounding, o.tc.Title, o.taskDescription, prior, findings, repair)
	}

	return fmt.Sprintf(synthesisPrompt, o.grounding, o.tc.Title, o.taskDescription, prior, findings, repair)
}

// parkSynthesisCap preserves the round's specialist findings on the card body -
// under the round's own heading, so a re-run of the round on resume replaces
// rather than duplicates - and parks. The findings are the round's paid-for
// output; losing them would make the park no cheaper than the failure it
// replaces.
func (o *run) parkSynthesisCap(ctx context.Context, round int, findings string) error {
	heading := reviewRoundHeading(round)

	o.recordSection(ctx, heading, "## "+heading+
		"\n\nSynthesis parked at its turn cap before a verdict was produced. The specialist findings below are preserved for the next run.\n\n"+
		findings+"\n\n**Verdict: revise** (no synthesis verdict - parked)\n")

	o.d.logCard(ctx, "%s", reviewParkNote("review parked - synthesis could not produce a verdict within its turn cap; specialist findings:\n", findings))

	return &ReviewParkedError{Reason: reviewParkedSynthesisCap}
}

// fixResponseMaxBytes bounds a fixer's response as stored: it is persisted in
// the round's card section and re-sent to the next round's panel and synthesis.
const fixResponseMaxBytes = 4096

// fixResponseTruncated ends a response cut at fixResponseMaxBytes.
const fixResponseTruncated = "\n[response truncated]"

// fixResponseText renders a fix run's finish message for the card and the next
// round's prompts: redacted before anything else sees it (a truncation could
// split a secret past the redactor), escaped so no line opens a heading or a
// code fence, then bounded with a marker when cut. Cutting escaped text cannot
// re-open either: every surviving line keeps its own first characters.
func (o *run) fixResponseText(args json.RawMessage) string {
	msg := finishCommitMessage(args)

	if o.d.Redact != nil {
		msg = o.d.Redact(msg)
	}

	msg = escapeHeadingsAndFences(strings.TrimSpace(msg))
	if len(msg) <= fixResponseMaxBytes {
		return msg
	}

	return strings.TrimSpace(truncateBytes(msg, fixResponseMaxBytes-len(fixResponseTruncated))) + fixResponseTruncated
}

// runFixModel runs the fix coder harness with the same in-run incapable recovery
// as the subtask coder: it resolves the fix model (skipping the per-card exclude
// set), logs the pick, runs, and accounts for spend each attempt. An incapable
// model is blacklisted/excluded via recoverIncapable and the walk re-resolved
// for the SAME round, which reaches the next usable coder-row entry; the cap
// (shared with the coder path via o.reselects) parks the run when exhausted. A
// non-incapable run error returns immediately. It returns the model that ran
// and, from a run that finished, its finish call's arguments; the fixup
// targets files parsed from the findings, not the model output.
func (o *run) runFixModel(ctx context.Context, prompt string, req fixRequest) (string, json.RawMessage, error) {
	d := o.d
	cfg := d.Cfg
	fs := o.fixSizing(req)

	// Stashed, not promoted: only a round that then FAILS its gate raises the
	// floor (markFixFailed). Subtask-scoped rounds are excluded outright - the
	// pre-commit verify fix is sized on one subtask's bar and must not size the
	// card's review loop.
	if !req.NoEscalate && req.Subtask == "" {
		o.pendingFixBar = fs.Bar
	}

	est := estimateTokens(prompt)

	for attempt := 0; attempt <= reselectCap; attempt++ {
		pick, rerr := o.resolveFixModel(ctx, req, est)
		if rerr != nil {
			return "", nil, rerr
		}

		model := pick.Model

		// The entry that ran, after any incapable re-select: what a failure of
		// this round moves the card's fix position past.
		if req.Subtask == "" {
			o.lastFixIdx = pick.rowIdx
		}

		o.noteShortfall(ctx, "fix coder", "", pick.Pick, registry.SelectionReport{})

		switch {
		case o.fixBarSteps > 0:
			d.logCard(ctx, "fix coder %s selected for round %d fixes (%s, bar=%s, turns=%s) - after a fix round that %s",
				model, req.Round, o.coderSourceLabel(pick), fs.Bar, budgetLabel(fs.Budget), o.fixFailReason)
		case o.fixBudgetSteps > 0:
			d.logCard(ctx, "fix coder %s selected for round %d fixes (%s, bar=%s, turns=%s) - widened after a fix round that %s",
				model, req.Round, o.coderSourceLabel(pick), fs.Bar, budgetLabel(fs.Budget), o.fixCapReason)
		default:
			d.logCard(ctx, "fix coder %s selected for round %d fixes (%s, bar=%s, turns=%s)",
				model, req.Round, o.coderSourceLabel(pick), fs.Bar, budgetLabel(fs.Budget))
		}

		res, dur, err := o.runModelCoder(ctx, o.mainScope(), d.WriteTools, prompt, model, o.coderEffort(), fixWrapUpMessage, fs.Budget)

		o.spendAndReport(ctx, o.ledger, cfg.CardID, "review: report fix usage failed", res, model, "main", dur)

		// One row per ATTEMPT, on the same footing as the coder loop's. Three
		// call paths reach here: a review round and a gate round fix findings
		// across the card and leave the unit unset, while the pre-commit verify
		// fix is scoped to one subtask and names it. The estimate is chosen by
		// that SCOPE rather than by an empty request field, so a subtask whose
		// planner word could not be recovered reports no estimate instead of
		// borrowing the card's - the pair only means anything when both halves
		// describe the same unit.
		plannerBar := o.cardPlannerBar
		if req.Subtask != "" {
			plannerBar = req.PlannerBar
		}

		maxTurns, wrapUp := coderTurnCfg(cfg.MaxTurns, fs.Budget)

		o.lastFixExhausted = windowExhausted(res.Turns, maxTurns)

		o.emitSizingObs(sizingObs{
			Phase: o.curPhase, Solver: "fix", Subtask: req.Subtask, Reselect: attempt,
			Model: model, Bar: string(fs.Bar), BudgetStep: fs.Budget,
			PlannerBar: plannerBar, MaxTurns: maxTurns, WrapUpTurns: wrapUp,
			Turns: res.Turns, Outcome: sizingOutcome(err, res.Turns, maxTurns), DurationMS: dur.Milliseconds(),
		})

		if ie, ok := errors.AsType[*IncapableError](err); ok {
			if rerr := o.recoverIncapable(ctx, ie); rerr != nil {
				return "", nil, rerr
			}

			continue
		}

		if err != nil {
			// The slug rides out with the error: the caller attributes the round
			// to the model that ran it, and a failed round that reported no model
			// leaves the exclusion set empty forever.
			return model, nil, fmt.Errorf("fix run: %w", err)
		}

		return model, res.CompletionArgs, nil
	}

	// Unreachable: recoverIncapable errors at the cap before the loop exhausts.
	return "", nil, fmt.Errorf("review fix (card=%s): re-selection loop exhausted", o.d.Cfg.CardID)
}

// runFix runs one coder fix pass against the outstanding findings, lands the
// changes (see commitFix), and pushes. Budget is checked before the model
// call. It reports whether the fix landed a commit - a round that landed
// nothing is a failed round to the review loop - and returns a turn cap
// ALONGSIDE that verdict, so the caller learns the round was truncated without
// the round's edits being thrown away. It also returns the fixer's finish
// message as fixResponseText renders it, from a round that got as far as its
// commit, whether or not anything landed. After a failed round it parks
// instead of running when the round would run a fixer that already failed in
// this run (the last coder-row entry, a one-entry row, the pin or the channel
// default); a request that says NoEscalate is exempt from that park.
func (o *run) runFix(ctx context.Context, req fixRequest) (bool, string, error) {
	d := o.d
	cfg := d.Cfg
	findings := req.Findings

	// Keyed on the BAR counter alone: a widened budget is not a reason to refuse
	// to re-run the same model - running it wider is precisely the correction.
	if !req.NoEscalate && o.fixBarSteps > 0 {
		fp, rerr := o.resolveFixModel(ctx, req, 0)
		if rerr != nil || o.fixFailed[fp.Model] {
			d.logCard(ctx, "%s", reviewParkNote(
				fmt.Sprintf("review parked: the previous fix round %s and no other fix model is available (tried: %s) - outstanding findings:\n",
					o.fixFailReason, strings.Join(sortedKeys(o.fixFailed), ", ")), findings))

			if rerr != nil {
				return false, "", fmt.Errorf("resolve fix model: %w", rerr)
			}

			return false, "", &ReviewParkedError{Reason: reviewParkedFixExhausted, NoModel: true}
		}
	}

	if err := o.ledger.Check(); err != nil {
		return false, "", err
	}

	var prompt string
	if strings.HasPrefix(findings, verifyFailedPrefix) {
		// No reviewer ran: the finding is the one failing command, not a critique
		// of the whole card, so the parent card goes in title-only with an
		// explicit scope block instead of the full description.
		prompt = fmt.Sprintf(verifyFixPrompt, o.skillEngage(), o.grounding, cfg.Workspace,
			fixVerifyLine(o.resolvedVerifyPlan()), o.tc.Title, findings)
	} else {
		prompt = fmt.Sprintf(fixPrompt, o.skillEngage(), o.grounding, cfg.Workspace,
			fixVerifyLine(o.resolvedVerifyPlan()), o.tc.Title, o.taskDescription, findings)
	}

	model, args, ferr := o.runFixModel(ctx, prompt, req)
	response := o.fixResponseText(args)

	// A cap is not a reason to throw the round's edits away. The model ran out of
	// room, but what it wrote is the only evidence the round produced, and
	// leaving it uncommitted in the tree makes any retry the caller attempts
	// unsound - the next round would start from a dirty workspace it did not
	// write. Fall through to the fixup and the push, and return the cap
	// alongside whether anything landed.
	var mte *MaxTurnsError

	if ferr != nil && !errors.As(ferr, &mte) {
		return false, "", ferr
	}

	// The slug is only ever recorded, never cleared: the next markFixFailed keys
	// the exclusion set off it, and a value wiped to empty means the failed model
	// is never excluded and the exhausted-fixers park can never trip. Guarded
	// here rather than trusting every runFixModel return path, because that
	// coupling is what produced the defect.
	if model != "" {
		o.lastFixModel = model
	}

	committed, err := o.commitFix(ctx, req, args)
	if err != nil {
		return false, "", err
	}

	if !committed {
		// The fix produced no commit: HEAD is unchanged, so the reviewed-head
		// snapshot captured this round would make the NEXT round diff HEAD...HEAD
		// (an empty delta). An empty-delta panel sees nothing to critique and can
		// approve, integrating the card with the unresolved finding and bypassing
		// the authoritative pass. Drop the snapshot so the next round re-widens to
		// the full base-branch diff and actually re-examines the outstanding work.
		o.lastReviewBase = ""

		return false, response, ferr
	}

	if err := d.Git.Push(ctx, cfg.Branch); err != nil {
		return false, "", fmt.Errorf("push fix: %w", err)
	}

	return true, response, ferr
}

// commitFix lands a fix round's changes. A review round's fix is a fixup onto
// the commit that last touched the fixed files (HEAD when the lookup yields
// nothing), for integrate to autosquash. A pr_gates round runs after that
// autosquash and its PR merges with a merge commit, so it commits normally,
// with the fixer's finish message or one naming the gate.
func (o *run) commitFix(ctx context.Context, req fixRequest, args json.RawMessage) (bool, error) {
	d := o.d

	if req.Gate != "" {
		msg := finishCommitMessage(args)
		if msg == "" {
			msg = fmt.Sprintf("fix: address %s findings", req.Gate)
		}

		committed, err := d.Git.CommitWithMessage(ctx, msg)
		if err != nil {
			return false, fmt.Errorf("commit %s fix: %w", req.Gate, err)
		}

		return committed, nil
	}

	target, lerr := d.Git.LastCommitTouching(ctx, fixFiles(req.Findings))
	if lerr != nil || target == "" {
		target = "HEAD"
	}

	committed, err := d.Git.CommitFixup(ctx, target)
	if err != nil {
		return false, fmt.Errorf("commit review fixup: %w", err)
	}

	return committed, nil
}

// markFixFailed records that the most recent fix round failed for the given
// reason: runFix parks rather than run its model again, the next round's
// budget is sized one bar rung up, and the card's fix position moves one past
// the coder-row entry that ran when coderMove allows it (not for a pin, the
// channel default, a row of fewer than two entries or the last entry), and is
// saved on the parent's marker.
func (o *run) markFixFailed(ctx context.Context, reason string) {
	if o.fixFailed == nil {
		o.fixFailed = map[string]bool{}
	}

	if o.lastFixModel != "" {
		o.fixFailed[o.lastFixModel] = true
	}

	// The floor and the bar step share one trigger, so the round that failed is
	// the round the next one is sized against. Highest wins: a later failure at
	// a weaker bar never lowers what an earlier one earned.
	if tierRank(o.pendingFixBar) > tierRank(o.lastFixBar) {
		o.lastFixBar = o.pendingFixBar
	}

	if pos, ok := o.coderMove(o.lastFixIdx, o.fixPos); ok {
		o.fixPos = pos
		o.saveFixPos(ctx)
	}

	o.fixBarSteps++
	o.fixFailReason = reason
}

// saveFixPos writes the card's fix position onto the parent's marker when the
// stored value differs. It goes through o.body, the run's only copy of the
// parent body: a write built from a fresh fetch would be overwritten by the
// next recordSection push, and would drop any section whose own push failed.
// Best-effort, like recordSection.
func (o *run) saveFixPos(ctx context.Context) {
	kv, _ := readMeta(o.body)

	v := strconv.Itoa(o.fixPos)
	if kv[fixPosKey] == v {
		return
	}

	kv[fixPosKey] = v
	o.body = writeMeta(o.body, kv)

	if err := o.d.Ops.UpdateCardBody(ctx, o.d.Cfg.CardID, o.body); err != nil {
		slog.Warn("save card fix position failed",
			"card_id", o.d.Cfg.CardID, "fix_position", o.fixPos, "error", err)
	}
}

// sortedKeys lists a set's members in a stable order for log lines.
func sortedKeys(set map[string]bool) []string {
	keys := slices.Collect(maps.Keys(set))
	slices.Sort(keys)

	return keys
}

// resolveFixModel picks the coder model for the fix run: the card's coder pin
// when it applies to the run's channel. Otherwise it walks the coder row with
// only the in-run exclusion and the blacklist skipped and a window estimate of
// estTokens, and falls back to the channel default when it is usable. A
// subtask-scoped round (the pre-commit verify fix) walks from the subtask's
// position; a card-scoped round from the card's fix position, which every
// card fix seat shares, the cleanup pass and the authoritative fix included.
// A fixer that failed this run is not skipped: the position has already moved
// past it, and runFix decides whether running it again is allowed.
func (o *run) resolveFixModel(ctx context.Context, req fixRequest, estTokens int) (coderPick, error) {
	if resolvePin(o.d.Registry, o.tc.ModelCoder) {
		// A pinned model is returned even if it is in o.excluded: we never override
		// an explicit operator pin with an auto-selected substitute. A pinned model
		// that is harness-incapable therefore keeps being re-selected, exhausts the
		// re-selection cap, and parks - the blacklist still records it.
		p := offLadderPick(o.d.Registry, o.tc.ModelCoder, registry.RoleCoder, o.fixSizing(req).Bar, registry.SourcePinned)

		return coderPick{Pick: p, rowIdx: notARowEntry}, nil
	}

	if o.tc.ModelCoder != "" {
		o.warnUnresolvablePin(ctx, "coder", o.tc.ModelCoder, "")
	}

	pos := o.fixPos
	if req.Subtask != "" {
		pos = req.Position
	}

	return employableFixPick(o.walkCoderRow(pos, o.excludedModels(), estTokens))
}

// employableFixPick converts a walk that found nothing into a review park. The
// asymmetry with the coder path is deliberate: no coder means there is no work
// at all, while the code a fix round would touch is already written and
// pushed, so a human taking the card FROM REVIEW is the right destination.
func employableFixPick(p coderPick, ok bool) (coderPick, error) {
	if !ok {
		return coderPick{}, &ReviewParkedError{Reason: reviewParkedNoFixModel, NoModel: true}
	}

	return p, nil
}

// fixRequest is one fix round's inputs. A struct rather than four positional
// arguments because two of them are booleans, and Round is meaningful to three
// different callers who count different things.
type fixRequest struct {
	Findings string
	Round    int
	// FixTier is the synthesizer's fix_tier for this round. Empty falls back to
	// the card bar, so the fixer is never under-sized.
	FixTier string
	// CriticalFinding marks a round whose verdict carries a critical-severity
	// finding: its bar never resolves below the card bar.
	CriticalFinding bool
	// Subtask and PlannerBar name the unit a SUBTASK-SCOPED round runs on: the
	// pre-commit verify fix is sized on one subtask's bar, not the card's, so
	// its measurement row has to report that subtask's estimate rather than the
	// card's. Both are empty on a card-scoped round (a review round or a gate
	// round), which is what makes the round's scope readable off the row.
	Subtask    string
	PlannerBar string
	// Position is the coder-row position a subtask-scoped round walks from:
	// the subtask's own. Unused on a card-scoped round.
	Position      int
	Authoritative bool
	// NoEscalate marks a call site that must neither climb the counters nor be
	// refused by the exhausted-fixers park: the post-approval cleanup pass runs
	// at the un-escalated sizing on a card that has already been approved, and
	// must still run on a card whose earlier rounds failed. Its model is the
	// card's current fix position, as for every card fix seat.
	NoEscalate bool
	// Gate names the pr_gates gate a round fixes for ("CI", "Copilot review");
	// empty on every other round. See commitFix.
	Gate string
}

// fixBarBase is the bar this round starts from, before any correction. The bar
// sizes the round's turn budget; it does not pick the model. The authoritative
// pass sizes its fix one tier above the card, at least complex: it is the last
// chance before a park, and a stated policy rule is legitimate on a
// JUDGMENT-shaped call where nothing in the run measures the right answer. A
// critical finding floors the bar at the card's here because the synthesizer
// never sees the card tier, so it cannot apply that floor to the fix_tier it
// emits.
func (o *run) fixBarBase(req fixRequest) registry.Tier {
	var base registry.Tier

	switch {
	case req.Authoritative:
		base = authoritativeTier(o.cardSizing.Bar)
	case req.FixTier == "":
		return o.cardSizing.Bar
	default:
		base = tierFromString(req.FixTier)
	}

	if req.CriticalFinding && tierRank(base) < tierRank(o.cardSizing.Bar) {
		return o.cardSizing.Bar
	}

	return base
}

// fixSizing is the bar and budget this fix round runs at: the base bar climbed
// once per failed round and floored one rung above the bar a failed round ran
// at, and a budget seeded from the bar the round ACTUALLY RUNS AT, then widened
// once per capped round.
//
// The budget is seeded from the fix bar so the authoritative pass, which starts
// at complex or above, keeps its wider window.
//
// The two axes stay separate in the direction that matters: a turn cap widens
// the budget and never touches the bar or the fix position, so running out of
// room can never buy a different model. The reverse direction is this
// system's own seeding rule - seedSizing derives the budget from the bar,
// which is why a complex card opens on a wider window in the first place - so
// a climbed bar carries its window with it.
func (o *run) fixSizing(req fixRequest) sizing {
	base := o.fixBarBase(req)
	s := sizing{Bar: base, Budget: seedBudgetStep(base)}

	if req.NoEscalate {
		return s
	}

	for range o.fixBarSteps {
		s = s.raiseBar()
	}

	// Floor the CLIMBED bar, not the base: lastFixBar already carries the rungs
	// that round had climbed, so flooring the base and re-climbing on top would
	// charge one failure twice. The result is the higher of the two corrections.
	if o.fixBarSteps > 0 && o.lastFixBar != "" && tierRank(escalateTier(o.lastFixBar)) > tierRank(s.Bar) {
		s.Bar = escalateTier(o.lastFixBar)
	}

	// Re-seed from the climbed bar. raiseBar deliberately leaves the budget
	// alone - other callers depend on that - so without this a failed round
	// would hand the harder bar the base window and ask it to do the harder
	// work inside it. Widening only, and applied BEFORE the cap steps so those
	// land on top of the seed rather than instead of it.
	s.Budget = max(s.Budget, seedBudgetStep(s.Bar))

	for range o.fixBudgetSteps {
		s = s.raiseBudget()
	}

	return s
}

// markFixCapped records that the most recent fix round ran out of turns,
// without adding the model to fixFailed - it ran out of room, not shown to be
// too weak, so the fix position does not move. fixCapReason (kept separate
// from fixFailReason) keeps the card log from reporting a cap as a failed
// round or an exhausted fix pool. The quality verdict is deferred, not waived:
// the review loop's fixCappedPending flag charges a failed round
// (markFixFailed) when the capped round still leaves the verify red, because a
// full budget spent and a broken tree left behind is quality evidence on top
// of volume evidence.
func (o *run) markFixCapped() {
	o.fixBudgetSteps++
	o.fixCapReason = "hit its turn cap"
}

// reviewHistoryWindow is how many recent review rounds feed back into the run:
// the authoritative pass's prior-findings context, and the o.lastFindings seed
// newRun computes from a resumed body, read by the first non-authoritative
// panel/synthesis call before recordRoundFindings overwrites it. Each verdict
// carries every surviving finding forward, so older rounds are redundant.
const reviewHistoryWindow = 3

// recentReviewFindingsHistory returns the most recent reviewHistoryWindow
// "## Review Findings" sections recorded on the parent body, concatenated.
// Empty when none have been recorded yet.
func recentReviewFindingsHistory(body string) string {
	return strings.TrimSpace(lastSectionsWithPrefix(body, "Review Findings", reviewHistoryWindow))
}

// severityNit is the one severity that does not earn a cleanup fix pass.
const severityNit = "nit"

// validBases is the closed vocabulary a finding's basis (what the finding
// blocks on) normalizes into, mirroring validSeverities. The first five are
// blocking bases; hardening and polish are advisory and never block - see
// capAdvisorySeverity.
var validBases = map[string]bool{
	"criterion":     true,
	"defect":        true,
	"test":          true,
	"vulnerability": true,
	"unscoped":      true,
	"hardening":     true,
	"polish":        true,
}

// advisoryBases are the bases whose critical/important severities are demoted
// by capAdvisorySeverity. Deliberately closed: widening it would demote
// findings whose blocking severity is the only protection a real defect has.
var advisoryBases = map[string]bool{
	"hardening": true,
	"polish":    true,
}

// severityCritical and severityImportant are the severities that contradict an
// approved verdict - see demoteContradictoryApproval.
const (
	severityCritical  = "critical"
	severityImportant = "important"
	severityMinor     = "minor"
)

// capAdvisorySeverity is the basis gate on the review verdict: a finding whose
// basis says it is advisory (hardening or polish) can never carry a blocking
// severity. When it does, the severity is rewritten to minor and the demotion
// is logged per fix on the card - a hardening or polish finding at critical or
// important would otherwise force a fix round and can loop a card on work its
// own rules call non-blocking. The failure direction is fail-open: a real
// defect mislabelled hardening is capped and merges after a cleanup pass,
// which is why an EMPTY basis is never capped (a model that omits the field
// must not have its finding waved through, mirroring how
// promoteConsistentRevise treats an empty severity) and why every demotion is
// logged.
//
// Called at the single choke point both verdict paths return through
// (settleVerdict, covering the solo fan-out and the mob discussion), BEFORE
// the two severity gates, so they judge the capped severities. Vulnerability,
// criterion, and minor-or-empty severities are left untouched.
func (o *run) capAdvisorySeverity(ctx context.Context, v *verdict) {
	for i := range v.Fixes {
		f := &v.Fixes[i]

		if !advisoryBases[normalizeBasis(f.Basis)] {
			continue
		}

		sev := normalizeSeverity(f.Severity)

		if sev != severityCritical && sev != severityImportant {
			continue
		}

		o.d.logCard(ctx, "review: severity capped - %s's %q finding is advisory (hardening/polish never block): %s -> minor",
			f.File, f.Basis, sev)

		f.Severity = severityMinor
	}
}

// demoteContradictoryApproval is the severity gate on the review verdict: an
// approved verdict cannot carry a critical- or important-severity fix. When it
// does, the routed approved value is forced false so the round falls through to
// the existing not-approved fix + re-review loop, and the override is logged on
// the card - an approved verdict whose post-approval cleanup pass carries a fix
// this severe would otherwise land never-re-reviewed code on the branch.
//
// Called at the single choke point both verdict paths return through
// (reviewRound, covering the solo fan-out and the mob discussion), and only
// mutates the verdict when the contradiction exists: approval carrying only
// minor and/or nit fixes stays approved - minor earns the post-approval
// cleanup fix pass (worthCleanupPass), nit-only stays report-only.
func (o *run) demoteContradictoryApproval(ctx context.Context, v *verdict) {
	if !v.Approved {
		return
	}

	blocked := 0

	for _, f := range v.Fixes {
		// Compare through the same normalization the verdict parser applied,
		// so the gate cannot drift from the accepted severity vocabulary.
		switch normalizeSeverity(f.Severity) {
		case severityCritical, severityImportant:
			blocked++
		}
	}

	if blocked == 0 {
		return
	}

	v.Approved = false

	o.d.logCard(ctx, "review: approval overridden - %d critical/important finding(s) require a re-reviewed fix round", blocked)
}

// settleVerdict is the single post-verdict choke point both paths (solo
// synthesis and mob moderator) pass through: advisory severities are capped
// first, so the two severity gates run on the capped values - demote an
// approval that carries a blocker, promote a revise that carries none - then
// the convergence signal is captured and, when a revise verdict itself reports
// every prior finding resolved, called out on the card, so the operator can
// tell a failed fix from a review that only found new things.
func (o *run) settleVerdict(ctx context.Context, v *verdict, round int) {
	o.capAdvisorySeverity(ctx, v)
	o.demoteContradictoryApproval(ctx, v)
	o.promoteConsistentRevise(ctx, v)

	o.lastPriorResolved = v.PriorFindingsResolved

	if !v.Approved && v.PriorFindingsResolved && round > 1 {
		o.d.logCard(ctx, "review: round %d resolved every prior finding - the revise verdict rests only on new findings", round)
	}
}

// promoteConsistentRevise is demoteContradictoryApproval's mirror: a revise
// verdict whose every finding is minor or nit contradicts the decision rules
// the same way an approval carrying a critical does - minors and nits never
// block. Forcing approval here is what makes the convergence rule mechanical
// once severities are honest: the surviving polish flows through the existing
// approved-with-open-findings machinery (cleanup pass, or report-only for
// nits), and the review cannot loop on findings its own rules call
// non-blocking. A verdict with no fixes at all is left alone - a revise with
// an empty fix list asserts a defect the verdict failed to itemize, and
// promoting it would approve on missing information. So is one carrying an
// unlabelled severity, for the same reason worthCleanupPass treats unlabelled
// as actionable: a model that omits severity must not have its findings
// silently waved through.
func (o *run) promoteConsistentRevise(ctx context.Context, v *verdict) {
	if v.Approved || len(v.Fixes) == 0 || slices.ContainsFunc(v.Fixes, blocking) {
		return
	}

	v.Approved = true

	o.d.logCard(ctx, "review: revise verdict carried only minor/nit findings - promoted to approval with open findings (minors and nits never block)")
}

// blocking reports whether a finding's severity blocks a verdict: critical,
// important, or unlabelled, which must never be waved through.
func blocking(f fix) bool {
	switch normalizeSeverity(f.Severity) {
	case severityCritical, severityImportant, "":
		return true
	}

	return false
}

// withholdNonBlockingFixes trims a POC review's revise verdict to its blockers,
// so the fixer, the next round's prior findings and any park note see only
// what blocks. The withheld findings go to the card log; an approval keeps
// its list, which is reported and never fixed.
func (o *run) withholdNonBlockingFixes(ctx context.Context, v *verdict) {
	if !o.pocReview() || v.Approved {
		return
	}

	var kept, withheld []fix

	for _, f := range v.Fixes {
		if blocking(f) {
			kept = append(kept, f)
		} else {
			withheld = append(withheld, f)
		}
	}

	if len(withheld) == 0 {
		return
	}

	v.Fixes = kept

	o.d.logCard(ctx, "%s", truncateBytes(
		fmt.Sprintf("review: POC card - %d non-blocking finding(s) kept out of the fix request:\n", len(withheld))+
			formatFixes(verdict{Fixes: withheld}), verifyParkNoteMax))
}

// hasCriticalFinding reports whether a verdict's fix list carries a
// critical-severity finding, which floors the fix bar at the card's.
func hasCriticalFinding(fixes []fix) bool {
	return slices.ContainsFunc(fixes, func(f fix) bool {
		return normalizeSeverity(f.Severity) == severityCritical
	})
}

// validSeverities is the vocabulary the synthesis prompts ask for (see
// specialistPrompt and synthesisPrompt/reviewSynthesisPrompt in prompts.go).
var validSeverities = map[string]bool{
	"critical":  true,
	"important": true,
	"minor":     true,
	severityNit: true,
}

// worthCleanupPass reports whether a surviving fix list earns a fix-coder run,
// a fixup commit and a push on a change that already cleared review. A verdict
// carrying nothing but nits does not - they are reported in the summary and
// left alone. An unlabelled finding counts as actionable: a model that omits
// severity must not have its findings silently demoted into the discard this
// field exists to end.
func worthCleanupPass(fixes []fix) bool {
	for _, f := range fixes {
		if f.Severity != severityNit {
			return true
		}
	}

	return false
}

// normalizeSeverity lower-cases and trims s, returning "" for anything outside
// validSeverities, so the rendered tag is always one of four known words and
// worthCleanupPass can decide on it.
func normalizeSeverity(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if !validSeverities[s] {
		return ""
	}

	return s
}

// normalizeBasis lower-cases and trims s, returning "" for anything outside
// validBases, so capAdvisorySeverity and the rendered findings text always see
// one of the seven known words - or empty, which the cap deliberately never
// touches.
func normalizeBasis(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if !validBases[s] {
		return ""
	}

	return s
}

// collapseLines folds newlines in model-authored fix text into spaces. Every
// field on a fix reaches findings text that formatFixes renders one line per
// finding and fixFiles re-parses line-by-line, cutting at the first colon: an
// embedded newline in any of them would inject a synthetic fix line naming a
// file no reviewer raised, which the fix run would then target.
func collapseLines(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(s))
}

// parseVerdict extracts the synthesis verdict JSON (tolerating prose / code
// fences) and unmarshals it. A missing object or malformed JSON is an error so
// the synthesis caller can take its single repair turn. It is the single choke
// point for the verdict type - mobReviewVerdict and synthesize both route
// through it - so normalizing Severity and Basis here covers both the mob and
// solo review paths with one call site. parseCheckpointVerdict (checkpoint.go) is
// deliberately NOT covered: its fixes reach neither fixFiles nor the PR body,
// and its File/Issue/Suggestion are equally unvalidated, so validating only
// its severity would be inconsistent.
func parseVerdict(s string) (verdict, error) {
	raw, ok := extractJSON(s)
	if !ok {
		return verdict{}, fmt.Errorf("no JSON object found in synthesis output")
	}

	var v verdict
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return verdict{}, fmt.Errorf("unmarshal verdict JSON: %w", err)
	}

	for i := range v.Fixes {
		v.Fixes[i].Severity = normalizeSeverity(v.Fixes[i].Severity)
		v.Fixes[i].Basis = normalizeBasis(v.Fixes[i].Basis)
		v.Fixes[i].File = collapseLines(v.Fixes[i].File)
		v.Fixes[i].Issue = collapseLines(v.Fixes[i].Issue)
		v.Fixes[i].Suggestion = collapseLines(v.Fixes[i].Suggestion)
	}

	return v, nil
}

// formatFixes renders a verdict's fix list as the findings text carried into the
// fix run and (on cap exhaustion) the activity log. The
// "- <file>: [<severity>] <issue> - <suggestion>" line shape - severity's
// bracket is omitted entirely when empty, and basis joins severity inside it
// ("<severity>, <basis>") only when non-empty - is a contract with fixFiles,
// which parses the file path back out for fixup targeting - keep the two in
// sync.
func formatFixes(v verdict) string {
	var b strings.Builder

	if v.Summary != "" {
		b.WriteString(v.Summary)
		b.WriteString("\n")
	}

	for _, f := range v.Fixes {
		b.WriteString("- ")
		b.WriteString(f.File)
		b.WriteString(": ")

		if f.Severity != "" || f.Basis != "" {
			b.WriteString("[")
			b.WriteString(f.Severity)

			if f.Basis != "" {
				if f.Severity != "" {
					b.WriteString(", ")
				}

				b.WriteString(f.Basis)
			}

			b.WriteString("] ")
		}

		b.WriteString(f.Issue)

		if f.Suggestion != "" {
			b.WriteString(" - ")
			b.WriteString(f.Suggestion)
		}

		b.WriteString("\n")
	}

	return b.String()
}

// fixFiles extracts the file paths referenced in the findings text so the fixup
// can target the commit that last touched them. It parses the "- <file>: ..."
// line shape formatFixes emits (mirror - keep the two in sync); lines without a
// leading path are ignored.
func fixFiles(findings string) []string {
	var (
		files []string
		seen  = map[string]bool{}
	)

	for line := range strings.SplitSeq(findings, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}

		rest := strings.TrimPrefix(trimmed, "- ")

		path, _, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}

		path = strings.TrimSpace(path)
		if path == "" || seen[path] {
			continue
		}

		seen[path] = true
		files = append(files, path)
	}

	return files
}

// tierFromString maps a planner card-tier string to a registry.Tier. An empty
// or unrecognised value defaults to moderate (conservative: under-selecting a
// reviewer is worse than slightly over-paying).
func tierFromString(tier string) registry.Tier {
	switch tier {
	case "simple":
		return registry.TierSimple
	case "complex":
		return registry.TierComplex
	case "critical":
		return registry.TierCritical
	default:
		return registry.TierModerate
	}
}

// reviewSubagentTools is what the specialist panel gets on top of the
// workspace-confined read-only set harness.SpawnSubagents registers for it: the
// optional skill tool, plus read, grep and glob widened to the operator's
// declared read-only roots. SpawnSubagents builds its child registry as
// tools.NewRegistry(append(tools.ReadOnlyTools(root), extras...)...), and
// NewRegistry keeps the LAST registration for a duplicate name, so the widened
// three replace the confined ones without a harness change. With no roots
// declared the panel gets the skill tool alone. cardID must match the
// identity the worker's own construction sites log with (Config.CardID) -
// rrLog's dedup key is (cardID, workspace, outcome), so a mismatched cardID
// (e.g. "") would never collapse with the run's earlier worker-path line for
// the same declaration. rrLog is the run's shared read-roots tracker
// (Deps.ReadRootsLog); nil is safe (logs without dedup) for callers with
// none to hand in.
func reviewSubagentTools(cardID, workspace string, roots []string, skill tools.Tool, rrLog *ReadRootsLog) []tools.Tool {
	out := skillToolSlice(skill)
	if len(roots) == 0 {
		return out
	}

	// The read, grep and glob tools built here from the same (workspace, roots)
	// all sanitize identically, so only the read tool's outcome needs logging.
	readTool := tools.NewReadTool(workspace).WithReadRoots(roots)
	rrLog.Log(cardID, workspace, readTool.ReadRoots())

	return append(out,
		readTool,
		tools.NewGrepTool(workspace).WithReadRoots(roots),
		tools.NewGlobTool(workspace).WithReadRoots(roots),
	)
}

// skillToolSlice wraps an optional skill tool as a SubagentOpts.ExtraReadOnlyTools
// slice. Nil tool → nil slice.
func skillToolSlice(t tools.Tool) []tools.Tool {
	if t == nil {
		return nil
	}

	return []tools.Tool{t}
}

// panelSummary renders a review panel for the card log. Three identical slugs
// printed bare are indistinguishable from three independent judgements, and
// the synthesizer reads agreement as signal - so each seat carries the bar it
// actually met, whether it fell short of the bar the panel asked for, whether
// it came from an operator pin, and whether it merely repeats the seat above.
func panelSummary(panel []registry.Pick) string {
	seats := make([]string, 0, len(panel))

	for _, p := range panel {
		var seat string

		switch {
		case p.Source == registry.SourcePinned:
			seat = p.Model + " (pinned)"
		case p.AtBar():
			seat = p.Model + "@" + string(p.MetTier)
		default:
			seat = fmt.Sprintf("%s@%s (below %s)", p.Model, metTierLabel(p), p.RequestedTier)
		}

		if p.Duplicate {
			seat += " (repeat)"
		}

		seats = append(seats, seat)
	}

	return strings.Join(seats, ", ")
}

// shortSHA returns the first 7 characters of a commit SHA, or the entire SHA
// if it is shorter than 7 characters.
func shortSHA(s string) string {
	if len(s) < 7 {
		return s
	}

	return s[:7]
}

// panelBelowBar reports that not one seat cleared the tier the panel asked
// for. An operator pin exempts the panel: a pin is an explicit choice carrying
// no measured prior, so it has no shortfall to report.
func panelBelowBar(panel []registry.Pick) bool {
	for _, p := range panel {
		if p.Source == registry.SourcePinned || p.AtBar() {
			return false
		}
	}

	return true
}
