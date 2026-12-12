package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode"
)

// recordSection upserts a "## <heading>" markdown section into the parent card
// body and pushes it to CM, mirroring the workflow-skills that write the same
// sections. section must be the COMPLETE block, starting with its "## " line.
// Best-effort: a failure is logged, not fatal - even for the SHA-bound Review
// Approval gate, where a failed write means the next run re-reviews.
func (o *run) recordSection(ctx context.Context, heading, section string) {
	o.body = upsertSection(o.body, heading, section)

	if err := o.d.Ops.UpdateCardBody(ctx, o.d.Cfg.CardID, o.body); err != nil {
		slog.Warn("record parent card section failed",
			"card_id", o.d.Cfg.CardID, "heading", heading, "error", err)
	}
}

// clearSection removes the "## <heading>" section from the parent card body
// and pushes the body to CM. Best-effort, like recordSection.
func (o *run) clearSection(ctx context.Context, heading string) {
	o.body = removeSection(o.body, heading)

	if err := o.d.Ops.UpdateCardBody(ctx, o.d.Cfg.CardID, o.body); err != nil {
		slog.Warn("clear parent card section failed",
			"card_id", o.d.Cfg.CardID, "heading", heading, "error", err)
	}
}

// recordReview records one review round on the parent card body, matching
// CM's review-task workflow skill: round 1 uses the bare "## Review Findings"
// heading, later rounds use "## Review Findings (Round N)". Each round is
// preserved (the per-round heading makes the upsert effectively an append),
// while a re-run of the same round on resume replaces rather than duplicates.
// Every round leads with the round's verify result, so a human reading the card
// sees whether the change was verified - never inferring it from silence.
func (o *run) recordReview(ctx context.Context, round int, findings string, approved bool, vres verifyResult) {
	verdict := "revise"
	if approved {
		verdict = "approve"
	}

	// The run-level verify status tracks the latest round's gate result, feeding
	// the PR-body and completion-note trailers.
	o.lastVerify = vres

	heading := reviewRoundHeading(round)

	if o.reviewRounds == nil {
		o.reviewRounds = map[int]bool{}
	}

	o.reviewRounds[round] = true

	o.recordSection(ctx, heading,
		reviewRoundSection(heading, verifyRoundLine(vres, o.resolvedVerifyPlan()), findings, verdict))
}

// recordReviewVerifyCorrection rewrites an APPROVED round's recorded section
// when a later gate proves the branch is no longer the tree that round
// measured - the post-approval cleanup fixup is still on it and did not pass a
// gate of its own. Only the verify line changes: the round's findings and its
// verdict still stand, since what the reviewers approved is unaffected by what
// the cleanup pass did to the tree afterwards.
//
// Without this the body would keep a PASSED line for a tree already known red,
// while the PR trailer built from the same run said FAILED - the two surfaces
// contradicting each other on the one fact this gate exists to get right.
func (o *run) recordReviewVerifyCorrection(ctx context.Context, round int, findings string, vres verifyResult) {
	heading := reviewRoundHeading(round)

	line := verifyRoundLine(vres, o.resolvedVerifyPlan()) + " - " + cleanupVerifyCorrection

	o.recordSection(ctx, heading, reviewRoundSection(heading, line, findings, "approve"))
}

// fixResponseHeading opens the subsection a review fix round's response is
// recorded under. A "### " heading, never "## ": every section reader ends a
// section at the next column-0 "## ", so the response stays inside its round.
const fixResponseHeading = "### Fix response"

// escapeHeadingsAndFences backslash-escapes every line whose first
// non-whitespace characters open a markdown heading or a code fence, dropping
// that whitespace. Whitespace is judged by unicode.IsSpace, as the section
// readers' strings.TrimSpace judges it, so escaped text can neither start nor
// end a section for them, nor leave a fence open for a fence-aware reader.
func escapeHeadingsAndFences(s string) string {
	lines := strings.Split(s, "\n")

	for i, l := range lines {
		t := strings.TrimLeftFunc(l, unicode.IsSpace)
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			lines[i] = "\\" + t
		}
	}

	return strings.Join(lines, "\n")
}

// recordFixResponse carries a review fix round's finish message forward: it
// becomes the slot beside the findings it answered (priorContext), and a
// non-empty one is appended to the round's recorded section. response must
// already be fixResponseText's output. An empty response records nothing and
// clears the slot, so an earlier round's response never answers later findings.
func (o *run) recordFixResponse(ctx context.Context, req fixRequest, response string) {
	o.lastFixResponse = response

	if !strings.HasPrefix(req.Findings, verifyFailedPrefix) {
		o.lastPanelFixResponse = response
	}

	if response == "" {
		return
	}

	heading := reviewRoundHeading(req.Round)

	section := extractSection(o.body, heading)
	if section == "" {
		return
	}

	o.recordSection(ctx, heading, section+"\n\n"+fixResponseHeading+"\n\n"+response)
}

// reviewRoundHeading is the card-body heading for one review round: round 1
// takes the bare heading (matching CM's review-task workflow skill), later
// rounds carry their number, which is what makes the upsert an append.
func reviewRoundHeading(round int) string {
	if round > 1 {
		return fmt.Sprintf("Review Findings (Round %d)", round)
	}

	return "Review Findings"
}

// reviewRoundSection renders one recorded round: the verify line first, then
// the findings, then the recommendation.
func reviewRoundSection(heading, verifyLine, findings, verdict string) string {
	return fmt.Sprintf("## %s\n\n%s\n\n%s\n\n### Recommendation\n\n%s",
		heading, verifyLine, strings.TrimSpace(findings), verdict)
}

// verifyRoundLine renders the "**Verify:** ..." status line prepended to each
// recorded review round. It is derived BY CODE from the round's verify result
// and the resolved plan's provenance, so the honesty of the record does not
// depend on any model choosing to mention it.
func verifyRoundLine(vres verifyResult, plan verifyPlan) string {
	switch vres.Status {
	case verifyPassed:
		return fmt.Sprintf("**Verify:** PASSED _(source: %s)_", plan.Source)
	case verifyFailed:
		return fmt.Sprintf("**Verify:** FAILED _(source: %s)_", plan.Source)
	default:
		note := vres.Note
		if note == "" {
			note = "no verify command resolved"
		}

		if plan.Source == verifySourceNone {
			return "**Verify:** SKIPPED - " + note
		}

		return fmt.Sprintf("**Verify:** SKIPPED - %s _(source: %s)_", note, plan.Source)
	}
}

// sectionFrom normalizes content into a "## <heading>" section: if content
// already begins with that heading (the planner / diagnose models emit it), it
// is returned as-is; otherwise the heading is prepended. This keeps
// upsertSection's replace-detection working whether or not the model included
// the heading.
func sectionFrom(heading, content string) string {
	c := strings.TrimSpace(content)
	if strings.HasPrefix(c, "## "+heading) {
		return c
	}

	return "## " + heading + "\n\n" + c
}

// designChoiceHeading opens the planner's design-choice block inside "## Plan".
const designChoiceHeading = "### Design choice"

// writeDesignChoice writes the design-choice block, or nothing when choice is
// blank. Escaping keeps a "### " line in the text from ending the block early.
func writeDesignChoice(b *strings.Builder, choice string) {
	choice = strings.TrimSpace(choice)
	if choice == "" {
		return
	}

	b.WriteString(designChoiceHeading + "\n\n")
	b.WriteString(escapeHeadingsAndFences(choice))
	b.WriteString("\n\n")
}

// designChoiceFromBody returns the "### Design choice" block of the card
// body's "## Plan" section, up to the next "### " line, trimmed; "" if absent.
func designChoiceFromBody(body string) string {
	lines := strings.Split(extractSection(body, "Plan"), "\n")

	var out []string

	in := false

	for _, l := range lines {
		switch {
		case !in && strings.TrimSpace(l) == designChoiceHeading:
			in = true
		case !in && strings.HasPrefix(l, "### "):
			// The block is the opening one; a subtask body is unescaped.
			return ""
		case in && strings.HasPrefix(l, "### "):
			return strings.TrimSpace(strings.Join(out, "\n"))
		case in:
			out = append(out, l)
		}
	}

	return strings.TrimSpace(strings.Join(out, "\n"))
}

// formatPlan renders the subtask decomposition as the "## Plan" body, so the
// parent card shows the whole plan, not just scattered subtask cards. Each
// subtask is a numbered heading plus an italic bar/turns/deps line and its own
// body block, keeping multi-line bodies readable rather than crammed onto one
// line.
func formatPlan(choice string, subs []subtaskRef) string {
	var b strings.Builder

	writeDesignChoice(&b, choice)

	for i, s := range subs {
		deps := "none"
		if len(s.DependsOnIDs) > 0 {
			deps = strings.Join(s.DependsOnIDs, ", ")
		}

		fmt.Fprintf(&b, "### %d. %s - %s\n", i+1, s.ID, s.Title)
		fmt.Fprintf(&b, "_Bar: %s · Turns: %s · Depends on: %s_\n", s.Sizing.Bar, budgetLabel(s.Sizing.Budget), deps)

		if body := strings.TrimSpace(s.Body); body != "" {
			b.WriteString("\n")
			b.WriteString(body)
			b.WriteString("\n")
		}

		b.WriteString("\n")
	}

	return strings.TrimRight(b.String(), "\n")
}

// formatPlannedPlan renders a parsed (not-yet-created) plan for the HITL
// plan-approval gate: numbered subtasks with the planner's bar and
// depends-on-by-index, so the human sees the decomposition before any subtask
// card exists. No turn budget here: a not-yet-created plan has no persisted
// ladder step. Also renders any follow-up cards and any acceptance criteria
// the planner declared unreachable, so a human approving the plan sees both
// before subtasks are created - approval would otherwise hide which
// criteria review will exempt from the verdict.
func formatPlannedPlan(p plan) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Overall bar: %s\n\n", p.CardTier)

	writeDesignChoice(&b, p.DesignChoice)

	for i, st := range p.Subtasks {
		deps := "none"

		if len(st.DependsOn) > 0 {
			parts := make([]string, len(st.DependsOn))
			for j, dep := range st.DependsOn {
				parts[j] = fmt.Sprintf("#%d", dep+1)
			}

			deps = strings.Join(parts, ", ")
		}

		fmt.Fprintf(&b, "### %d. %s\n", i+1, st.Title)
		fmt.Fprintf(&b, "_Bar: %s · Depends on: %s_\n", st.Tier, deps)

		if body := strings.TrimSpace(st.Description); body != "" {
			b.WriteString("\n")
			b.WriteString(body)
			b.WriteString("\n")
		}

		b.WriteString("\n")
	}

	if len(p.FollowupCards) > 0 {
		b.WriteString("### Follow-up cards\n")
		b.WriteString("These deliverables will be created as separate cards, inheriting this card's autonomous flag, once the plan is approved:\n\n")

		for i, fc := range p.FollowupCards {
			var deps []string

			if fc.DependsOnOriginal {
				deps = append(deps, "this card")
			}

			for _, dep := range fc.DependsOn {
				deps = append(deps, fmt.Sprintf("follow-up #%d", dep+1))
			}

			depsStr := "none"
			if len(deps) > 0 {
				depsStr = strings.Join(deps, ", ")
			}

			fmt.Fprintf(&b, "- Follow-up #%d: %s _(depends on: %s)_\n", i+1, fc.Title, depsStr)
		}
	}

	if len(p.Unreachable) > 0 {
		b.WriteString("\n### Unreachable acceptance criteria\n")
		b.WriteString("These are excluded from execution and verified by review, not implemented:\n\n")

		for _, u := range p.Unreachable {
			fmt.Fprintf(&b, "- %q - %s\n", u.Criterion, u.Reason)
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

// upsertSection replaces the "## <heading>" block in body (from that heading to
// the next "## " heading, or the end of the body) with section, or appends
// section when the heading is absent. section must be the complete block,
// starting with its "## <heading>" line. Heading matching is exact, so
// "## Review Findings" does not match "## Review Findings (Round 2)".
func upsertSection(body, heading, section string) string {
	marker := "## " + heading
	section = strings.TrimRight(section, "\n")

	lines := strings.Split(body, "\n")

	start := -1

	for i, l := range lines {
		if strings.TrimSpace(l) == marker {
			start = i

			break
		}
	}

	if start < 0 {
		trimmed := strings.TrimRight(body, "\n")
		if trimmed == "" {
			return section + "\n"
		}

		return trimmed + "\n\n" + section + "\n"
	}

	// Find the end of the existing block: the next "## " heading after start.
	end := len(lines)

	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i

			break
		}
	}

	before := strings.TrimRight(strings.Join(lines[:start], "\n"), "\n")
	after := strings.TrimLeft(strings.Join(lines[end:], "\n"), "\n")

	var b strings.Builder

	if before != "" {
		b.WriteString(before)
		b.WriteString("\n\n")
	}

	b.WriteString(section)

	if after != "" {
		b.WriteString("\n\n")
		b.WriteString(after)
	}

	b.WriteString("\n")

	return b.String()
}

// removeSection removes the "## <heading>" block from body and returns the
// result. Heading matching is exact, matching upsertSection/extractSection.
// Returns the input byte-identical when the heading is absent.
func removeSection(body, heading string) string {
	marker := "## " + heading

	lines := strings.Split(body, "\n")

	start := -1

	for i, l := range lines {
		if strings.TrimSpace(l) == marker {
			start = i

			break
		}
	}

	if start < 0 {
		return body
	}

	// Find the end of the existing block: the next "## " heading after start.
	end := len(lines)

	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i

			break
		}
	}

	before := strings.TrimRight(strings.Join(lines[:start], "\n"), "\n")
	after := strings.TrimLeft(strings.Join(lines[end:], "\n"), "\n")

	var b strings.Builder

	if before != "" {
		b.WriteString(before)
	}

	if after != "" {
		if before != "" {
			b.WriteString("\n\n")
		}

		b.WriteString(after)
	}

	b.WriteString("\n")

	return b.String()
}

// extractSection returns the "## <heading>" block in body, from that heading
// line through the line before the next "## " heading (or the end of the body),
// trimmed of trailing newlines. It returns "" when the heading is absent. The
// returned block includes its "## <heading>" line, so it is a complete section
// ready to hand back to upsertSection. Heading matching is exact, mirroring
// upsertSection.
func extractSection(body, heading string) string {
	marker := "## " + heading

	lines := strings.Split(body, "\n")

	start := -1

	for i, l := range lines {
		if strings.TrimSpace(l) == marker {
			start = i

			break
		}
	}

	if start < 0 {
		return ""
	}

	end := len(lines)

	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i

			break
		}
	}

	return strings.TrimRight(strings.Join(lines[start:end], "\n"), "\n")
}

// agentSectionHeadings is the canonical list of run-history headings the FSM
// records onto the parent card body once per run - every recordSection caller
// writes one of these or one of agentRoundSectionHeadings.
var agentSectionHeadings = []string{
	"Diagnosis",
	"Design",
	"Plan",
	"Discussion",
	"Execute Discussions",
	"Best-of-N Report", // written by older versions; old card bodies still carry it
	"Verify Command",
	"Review Approval",
	"Review Parked",
	"PR Gates",
}

// agentRoundSectionHeadings is the canonical list of run-history headings the
// FSM records once PER ROUND, suffixing later rounds with "(Round N)". They are
// matched as prefixes so every numbered variant is covered, mirroring
// sectionsWithPrefix. A heading belongs here, not above, as soon as any
// recordSection caller numbers it.
var agentRoundSectionHeadings = []string{
	"Review Findings",
	"Copilot Review",
}

// isAgentHeading reports whether the trimmed line opens a recorded run-history
// section: an exact match on a once-per-run heading, or a prefix match on a
// per-round one.
func isAgentHeading(trimmed string) bool {
	title, ok := strings.CutPrefix(trimmed, "## ")
	if !ok {
		return false
	}

	title = strings.TrimSpace(title)

	if slices.Contains(agentSectionHeadings, title) {
		return true
	}

	for _, h := range agentRoundSectionHeadings {
		if strings.HasPrefix(title, h) {
			return true
		}
	}

	return false
}

// removeSectionsWithPrefix drops every section sectionsWithPrefix returns for
// heading and keeps the rest of body in order. Returns the input byte-identical
// when there is none.
func removeSectionsWithPrefix(body, heading string) string {
	marker := "## " + heading

	lines := strings.Split(body, "\n")
	kept := make([]string, 0, len(lines))
	in := false

	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			in = strings.HasPrefix(line, marker)
		}

		if !in {
			kept = append(kept, line)
		}
	}

	if len(kept) == len(lines) {
		return body
	}

	return strings.Join(kept, "\n")
}

// sectionsWithPrefix returns every "## <heading>..." section recorded on the
// body, concatenated in body order - the whole recorded history of a per-round
// heading, whose later rounds carry a "(Round N)" suffix. Empty when none have
// been recorded yet.
func sectionsWithPrefix(body, heading string) string {
	var b strings.Builder

	marker := "## " + heading
	in := false

	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "## ") {
			in = strings.HasPrefix(line, marker)
		}

		if in {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}

	return b.String()
}

// lastSectionsWithPrefix is sectionsWithPrefix bounded to the n most recent
// matching sections. The review-findings history grows one section per round
// across rounds AND resumes, while each recorded verdict already carries every
// finding that survived it - so a bounded recent window loses nothing a
// consumer needs, and keeps the prompts that embed it proportional to what
// they actually decide.
func lastSectionsWithPrefix(body, heading string, n int) string {
	marker := "## " + heading

	var (
		sections [][]string
		in       bool
	)

	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "## ") {
			in = strings.HasPrefix(line, marker)
			if in {
				sections = append(sections, nil)
			}
		}

		if in {
			sections[len(sections)-1] = append(sections[len(sections)-1], line)
		}
	}

	if len(sections) > n {
		sections = sections[len(sections)-n:]
	}

	var b strings.Builder

	for _, s := range sections {
		for _, line := range s {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}

	return b.String()
}

// stripAgentSections returns body with every recorded run-history section
// removed, keeping the human-written content - the pre-heading intro and any
// heading isAgentHeading does not recognize, i.e. not an exact match in
// agentSectionHeadings and not a prefix match on agentRoundSectionHeadings.
// Prompt sites read the stripped view so resumed runs do not re-absorb the
// accumulated history; o.body stays raw because it is the sole recordSection
// write-back source.
//
// Boundary semantics deliberately match upsertSection/extractSection: a
// section starts at a line whose trimmed text is a recorded heading and ends
// at the next column-0 "## " line. Fences are not tracked - the writer has
// the same limitation, and a filter with different boundary rules could keep
// text the writer considers inside a section.
//
// Returns the input byte-identical when no recorded heading is present, so
// fresh-run prompts cannot churn.
func stripAgentSections(body string) string {
	if body == "" {
		return body
	}

	lines := strings.Split(body, "\n")

	var (
		kept     []string
		skipping bool
		stripped bool
	)

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		switch {
		case strings.HasPrefix(line, "## "):
			// Column-0 heading: block boundary per the writer's end scan.
			skipping = isAgentHeading(trimmed)
		case !skipping && isAgentHeading(trimmed):
			// Indented recorded heading still starts a section per the
			// writer's TrimSpace start scan.
			skipping = true
		}

		if skipping {
			stripped = true

			continue
		}

		kept = append(kept, line)
	}

	if !stripped {
		return body
	}

	return strings.TrimSpace(strings.Join(kept, "\n"))
}
