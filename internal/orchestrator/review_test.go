package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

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

// reviewPanelSize is the specialist panel's seat count: Correctness, Design &
// Maintainability, Security & Performance.
const reviewPanelSize = 3

// reviewTestDeps builds Deps wired for the review phase: scripted ops + git, the
// supplied LLM (specialist fan-out + synthesis), read+write tools, and the
// supplied registry. The workspace is a temp dir so the verify gate, when it
// runs, has a real (empty) root.
func reviewTestDeps(t *testing.T, ops *fakeOps, git *fakeGit, client llm.LLM, reg *registry.Registry) Deps {
	t.Helper()

	return Deps{
		Ops:        ops,
		Git:        git,
		Client:     client,
		Executor:   harnessExec{},
		Emit:       events.NewEmitter(nil, nil),
		Registry:   reg,
		WriteTools: tools.NewRegistry(tools.NewReadTool(".")),
		ReadTools:  tools.NewRegistry(tools.NewReadTool(".")),
		Cfg: Config{
			Project:      "proj",
			CardID:       "CARD-1",
			Branch:       "cm/card-1",
			BaseBranch:   "main",
			Workspace:    t.TempDir(),
			PayloadModel: "payload/model",
			DefaultModel: "default/model",
			// Comfortably above wrapUpTurns (5): these single-turn fixtures must
			// finish before the one-shot nudge fires, or it becomes the captured
			// "last user message" instead of the real prompt. Tests that exercise
			// the turn cap or the nudge itself override this explicitly.
			MaxTurns:          20,
			ReviewAttemptsCap: 5,
		},
	}
}

// newReviewRun builds a review run with a parent task context and the configured
// ledger cap. The verify plan is pre-resolved to "skip" so tests that don't care
// about the gate never trigger resolution (which could otherwise propose a
// command via a model call); tests that exercise the gate set o.verify to a real
// plan and override runVerify.
func newReviewRun(d Deps, tc cmclient.TaskContext, maxCost float64) *run {
	d.Cfg.MaxCardCost = maxCost
	o := newRun(context.Background(), d, tc)
	o.cardSizing = seedSizing("moderate")
	// Default: pre-resolved skip, so ensureVerify is a cached no-op and no gate runs.
	isolateVerify(o)
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{ExitCode: 0}
	}

	return o
}

// reviewerCatalog seeds a catalog of reviewer-qualifying models plus the
// coder fallback default.
func reviewerCatalog() llm.Catalog {
	return llm.Catalog{
		{ID: "rev/alpha", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "rev/beta", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "rev/gamma", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "rev/delta", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "default/model", ContextLength: 131072, SupportedParameters: []string{"tools"}},
		{ID: "pinned/model", ContextLength: 131072, SupportedParameters: []string{"tools"}},
	}
}

// reviewerRegistry scores the four rev/* models as reviewers and runs the
// orchestrator seats and the review panel on them in the same order.
func reviewerRegistry() *registry.Registry {
	alpha, beta, gamma, delta := 0.90, 0.88, 0.86, 0.84
	priors := registry.Priors{
		Models: map[string]registry.PriorEntry{
			"rev/alpha": {Reviewer: &alpha},
			"rev/beta":  {Reviewer: &beta},
			"rev/gamma": {Reviewer: &gamma},
			"rev/delta": {Reviewer: &delta},
		},
	}

	return registry.NewRegistryFromParts(reviewerCatalog(), priors, nil, nil, "default/model").
		WithRow(registry.RoleOrchestrator, modelRow(revRow...)).
		WithRow(registry.RoleReviewer, modelRow(revRow...))
}

// revRow is the four rev/* models in prior order: reviewerRegistry's
// orchestrator and reviewer rows.
var revRow = []string{"rev/alpha", "rev/beta", "rev/gamma", "rev/delta"}

// TestReviewSubagentsInheritReasoning pins the propagation contract: the three
// review specialists (SubagentOpts) and the synthesis call (harnessConfig) all
// carry the parent run's reasoning config, derived from the same builder so
// they can never drift.
func TestReviewSubagentsInheritReasoning(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: fine", 0.01),
		stopResp("Design: fine", 0.01),
		stopResp("Security: fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.ReasoningEffort = "high"

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	client.mu.Lock()
	defer client.mu.Unlock()

	require.Len(t, client.reasonings, 4, "3 specialists + 1 synthesis")

	for i := range client.reasonings {
		assert.JSONEq(t, `{"effort":"high"}`, string(client.reasonings[i]), "call %d must carry the reasoning config", i)
	}
}

func TestParseVerdict(t *testing.T) {
	t.Run("valid approved", func(t *testing.T) {
		v, err := parseVerdict(`{"approved":true,"summary":"all good","fixes":[]}`)
		require.NoError(t, err)
		assert.True(t, v.Approved)
		assert.Equal(t, "all good", v.Summary)
		assert.Empty(t, v.Fixes)
	})

	t.Run("junk-wrapped JSON", func(t *testing.T) {
		raw := "Here is my verdict:\n```json\n" +
			`{"approved":false,"summary":"needs work","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix it"}]}` +
			"\n```\nThanks."
		v, err := parseVerdict(raw)
		require.NoError(t, err)
		assert.False(t, v.Approved)
		require.Len(t, v.Fixes, 1)
		assert.Equal(t, "a.go", v.Fixes[0].File)
	})

	t.Run("bare JSON with in-string fence", func(t *testing.T) {
		raw := "{\"approved\":false,\"summary\":\"tighten the guard: ```go\\nfoo()\\n``` as discussed\",\"fixes\":[]}"
		v, err := parseVerdict(raw)
		require.NoError(t, err)
		assert.False(t, v.Approved)
		assert.Contains(t, v.Summary, "```go\nfoo()\n```")
	})

	t.Run("invalid JSON", func(t *testing.T) {
		_, err := parseVerdict("no json here at all")
		require.Error(t, err)
	})

	t.Run("malformed object", func(t *testing.T) {
		_, err := parseVerdict(`{"approved": "not-a-bool"`)
		require.Error(t, err)
	})
}

func TestParseVerdictReadsFixTier(t *testing.T) {
	v, err := parseVerdict(`{"approved":false,"summary":"s","fix_tier":"moderate","fixes":[]}`)
	require.NoError(t, err)
	assert.Equal(t, "moderate", v.FixTier)
}

// TestParseVerdictNormalizesSeverity proves Severity is validated at
// parse-verdict time: a recognized value (title-cased, as the specialist
// severity scale actually produces it) lower-cases into the vocabulary, and a
// value outside it - here one crafted with an embedded newline - normalizes to
// "" before it ever reaches formatFixes. It round-trips through
// parseVerdict -> formatFixes -> fixFiles to prove the malicious value cannot
// inject a synthetic fix line that fixFiles' first-colon re-parse would treat
// as a real file path.
func TestParseVerdictNormalizesSeverity(t *testing.T) {
	raw := `{"approved":false,"summary":"needs work","fixes":[` +
		`{"file":"a.go","issue":"bug","suggestion":"patch","severity":"Critical"},` +
		`{"file":"b.go","issue":"bug2","suggestion":"patch2","severity":"nonsense\n- evil.go: injected"}]}`

	v, err := parseVerdict(raw)
	require.NoError(t, err)
	require.Len(t, v.Fixes, 2)

	assert.Equal(t, "critical", v.Fixes[0].Severity, "a recognized, title-cased value lower-cases into the vocabulary")
	assert.Empty(t, v.Fixes[1].Severity, "a value outside the vocabulary (here, one carrying an embedded newline) normalizes to empty")

	files := fixFiles(formatFixes(v))
	assert.Equal(t, []string{"a.go", "b.go"}, files,
		"the malicious severity must not inject a synthetic fixFiles-parsed file path; got=%v", files)
}

// TestParseVerdictNormalizesBasis proves Basis is validated at parse-verdict
// time the same way Severity is: a recognized value, title-cased or padded,
// lower-cases into the closed seven-word vocabulary, and a value outside it -
// including one crafted with an embedded newline - normalizes to "" so
// capAdvisorySeverity leaves the finding uncapped rather than trusting a
// garbage label.
func TestParseVerdictNormalizesBasis(t *testing.T) {
	for _, basis := range []string{"criterion", "defect", "test", "vulnerability", "unscoped", "hardening", "polish"} {
		t.Run(basis, func(t *testing.T) {
			v, err := parseVerdict(`{"approved":false,"summary":"s","fixes":[{"file":"a.go","issue":"i","basis":"` + basis + `"}]}`)
			require.NoError(t, err)
			require.Len(t, v.Fixes, 1)

			assert.Equal(t, basis, v.Fixes[0].Basis)
		})
	}

	t.Run("case and padding fold into the vocabulary", func(t *testing.T) {
		v, err := parseVerdict(`{"approved":false,"summary":"s","fixes":[{"file":"a.go","issue":"i","basis":"  Hardening "}]}`)
		require.NoError(t, err)

		assert.Equal(t, "hardening", v.Fixes[0].Basis)
	})

	t.Run("unknown value becomes empty", func(t *testing.T) {
		v, err := parseVerdict(`{"approved":false,"summary":"s","fixes":[{"file":"a.go","issue":"i","basis":"style"}]}`)
		require.NoError(t, err)

		assert.Empty(t, v.Fixes[0].Basis)
	})

	t.Run("omitted stays empty", func(t *testing.T) {
		v, err := parseVerdict(`{"approved":false,"summary":"s","fixes":[{"file":"a.go","issue":"i"}]}`)
		require.NoError(t, err)

		assert.Empty(t, v.Fixes[0].Basis)
	})
}

// TestCapAdvisorySeverity covers the basis gate finding by finding: an
// advisory-basis (hardening/polish) finding at critical or important is
// demoted to minor with exactly one card-log line naming the file, the basis,
// and the original severity; every untouched case - blocking bases, empty
// basis, already-minor - logs nothing.
func TestCapAdvisorySeverity(t *testing.T) {
	tests := []struct {
		name        string
		fixes       []fix
		wantSev     string
		wantCapped  bool
		wantLogPart string // substring the demotion line must carry
	}{
		{
			name:        "hardening important demoted",
			fixes:       []fix{{File: "a.go", Issue: "validate the field", Severity: "important", Basis: "hardening"}},
			wantSev:     severityMinor,
			wantCapped:  true,
			wantLogPart: "a.go",
		},
		{
			name:        "polish critical demoted",
			fixes:       []fix{{File: "b.go", Issue: "rename the helper", Severity: "critical", Basis: "polish"}},
			wantSev:     severityMinor,
			wantCapped:  true,
			wantLogPart: "b.go",
		},
		{
			name:       "vulnerability important untouched",
			fixes:      []fix{{File: "a.go", Issue: "sql injection", Severity: "important", Basis: "vulnerability"}},
			wantSev:    severityImportant,
			wantCapped: false,
		},
		{
			name:       "criterion important untouched",
			fixes:      []fix{{File: "a.go", Issue: "misses AC 2", Severity: "important", Basis: "criterion"}},
			wantSev:    severityImportant,
			wantCapped: false,
		},
		{
			name:       "empty basis important untouched",
			fixes:      []fix{{File: "a.go", Issue: "unlabelled", Severity: "important"}},
			wantSev:    severityImportant,
			wantCapped: false,
		},
		{
			name:       "hardening minor untouched",
			fixes:      []fix{{File: "a.go", Issue: "validate the field", Severity: "minor", Basis: "hardening"}},
			wantSev:    severityMinor,
			wantCapped: false,
		},
		{
			name:       "defect important untouched",
			fixes:      []fix{{File: "a.go", Issue: "off-by-one", Severity: "important", Basis: "defect"}},
			wantSev:    severityImportant,
			wantCapped: false,
		},
		{
			name:       "unscoped critical untouched",
			fixes:      []fix{{File: "extra.go", Issue: "added abstraction", Severity: "critical", Basis: "unscoped"}},
			wantSev:    severityCritical,
			wantCapped: false,
		},
		{
			name:       "test critical untouched",
			fixes:      []fix{{File: "a.go", Issue: "vacuous test", Severity: "critical", Basis: "test"}},
			wantSev:    severityCritical,
			wantCapped: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry())

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
			o := newReviewRun(d, tc, 0)

			v := verdict{Approved: false, Summary: "revise", Fixes: tt.fixes}
			o.settleVerdict(context.Background(), &v, 1)

			require.Len(t, v.Fixes, 1)
			assert.Equal(t, tt.wantSev, v.Fixes[0].Severity)

			capped := capLogLines(ops.logs)

			if tt.wantCapped {
				require.Len(t, capped, 1, "exactly one card-log line per demotion; logs=%v", ops.logs)

				assert.Contains(t, capped[0], tt.wantLogPart)
				assert.Contains(t, capped[0], tt.fixes[0].Basis)
				assert.Contains(t, capped[0], severityMinor)
			} else {
				assert.Empty(t, capped, "an uncapped finding must not log; logs=%v", ops.logs)
			}
		})
	}
}

// capLogLines filters a fakeOps log set to the capAdvisorySeverity demotion
// lines, so assertions on demotion logging are not confused by the sibling
// severity gates' own lines in settleVerdict.
func capLogLines(logs []string) []string {
	var out []string

	for _, m := range logs {
		if strings.Contains(m, "severity capped") {
			out = append(out, m)
		}
	}

	return out
}

// TestCapAdvisorySeverityPolishCriticalLogsExactlyOneLine pins the demotion
// line's content for the polish case: file, basis, and original severity all
// appear, exactly once.
func TestCapAdvisorySeverityPolishCriticalLogsExactlyOneLine(t *testing.T) {
	ops := &fakeOps{}
	d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	v := verdict{Approved: false, Summary: "revise", Fixes: []fix{
		{File: "style.go", Issue: "reorder imports", Severity: "critical", Basis: "polish"},
	}}
	o.settleVerdict(context.Background(), &v, 1)

	assert.Equal(t, severityMinor, v.Fixes[0].Severity)
	require.Len(t, capLogLines(ops.logs), 1, "exactly one demotion line; logs=%v", ops.logs)

	line := capLogLines(ops.logs)[0]

	assert.Contains(t, line, "style.go")
	assert.Contains(t, line, "polish")
	assert.Contains(t, line, "critical")
}

// TestSettleVerdictCapsBeforeGates proves the cap runs BEFORE the two existing
// severity gates: a revise verdict whose only important finding is advisory
// (hardening) is capped to minor first, and promoteConsistentRevise then sees
// an all-minor fix list and promotes the verdict to approval. Settle through
// reviewRound's real paths instead of calling the gates by hand so the order
// is pinned, not assumed.
func TestSettleVerdictCapsBeforeGates(t *testing.T) {
	ops := &fakeOps{}
	d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	v := verdict{Approved: false, Summary: "revise", PriorFindingsResolved: false, Fixes: []fix{
		{File: "a.go", Issue: "validate the field", Suggestion: "add a length check", Severity: "important", Basis: "hardening"},
	}}
	o.settleVerdict(context.Background(), &v, 1)

	assert.True(t, v.Approved,
		"the hardening cap must land before promoteConsistentRevise so the revise promotes to approval")
	assert.Equal(t, severityMinor, v.Fixes[0].Severity)
}

// TestFormatFixesRendersBasis proves a populated basis joins the severity
// bracket as "<severity>, <basis>", while basis-only (empty severity) renders
// as just "[<basis>]" without a leading comma or trailing space, and a finding
// with neither label still renders without a bracket.
func TestFormatFixesRendersBasis(t *testing.T) {
	v := verdict{
		Summary: "needs work",
		Fixes: []fix{
			{File: "a.go", Issue: "off-by-one", Suggestion: "use <=", Severity: "important", Basis: "criterion"},
			{File: "b.go", Issue: "validate", Severity: "minor", Basis: "hardening"},
			{File: "c.go", Issue: "no labels at all"},
		},
	}

	rendered := formatFixes(v)

	assert.Contains(t, rendered, "- a.go: [important, criterion] off-by-one - use <=",
		"a populated basis renders after the severity inside the same bracket")
	assert.Contains(t, rendered, "- b.go: [minor, hardening] validate")
	assert.Contains(t, rendered, "- c.go: no labels at all",
		"a finding with neither label still renders without a bracket")

	assert.Equal(t, []string{"a.go", "b.go", "c.go"}, fixFiles(rendered),
		"file paths survive the formatFixes -> fixFiles round trip with basis rendered")
}

// TestFormatFixesBasisOnlyBracket proves a basis-only finding (empty severity
// with a non-empty basis) renders as "[<basis>]" - no preceding comma, no
// empty severity placeholder - preserving the audit trail so a reader sees
// the basis classification without a severity tag the model never provided.
func TestFormatFixesBasisOnlyBracket(t *testing.T) {
	v := verdict{
		Summary: "findings summary",
		Fixes: []fix{
			{File: "d.go", Issue: "validate input", Basis: "hardening"},
		},
	}

	rendered := formatFixes(v)

	assert.Contains(t, rendered, "- d.go: [hardening] validate input",
		"a basis-only finding renders as [<basis>] without a leading comma or empty severity")

	assert.Equal(t, []string{"d.go"}, fixFiles(rendered),
		"file paths survive the formatFixes -> fixFiles round trip with basis-only bracket")
}

// fixRowRegistry is reviewerRegistry with coder/a, coder/b and coder/c on its
// model list and its coder row set to row.
func fixRowRegistry(row ...string) *registry.Registry {
	cat := reviewerCatalog()
	for _, m := range []string{"coder/a", "coder/b", "coder/c"} {
		cat = append(cat, llm.CatalogEntry{ID: m, ContextLength: 200000, SupportedParameters: []string{"tools"}})
	}

	priors := registry.Priors{Models: map[string]registry.PriorEntry{
		"rev/alpha": reviewerPrior(0.90),
		"rev/beta":  reviewerPrior(0.88),
		"rev/gamma": reviewerPrior(0.86),
		"rev/delta": reviewerPrior(0.84),
	}}

	return registry.NewRegistryFromParts(cat, priors, nil, nil, "default/model").
		WithRow(registry.RoleOrchestrator, modelRow(revRow...)).
		WithRow(registry.RoleReviewer, modelRow(revRow...)).
		WithRow(registry.RoleCoder, modelRow(row...))
}

// savedFixMoves lists the parent marker's fix value after every body write
// that changed it, starting from the body the run was built from.
func savedFixMoves(initial string, bodies []string) []string {
	kv, _ := readMeta(initial)
	prev := kv[fixPosKey]

	var out []string

	for _, b := range bodies {
		kv, _ := readMeta(b)
		if kv[fixPosKey] != prev {
			prev = kv[fixPosKey]
			out = append(out, prev)
		}
	}

	return out
}

// TestCardFixWalksTheCoderRowFromTheFixPosition drives resolveFixModel's card
// branch: every card fix seat walks the coder row from the card's fix
// position, skipping only hard exclusions, and the subtask scope keeps its own
// position.
func TestCardFixWalksTheCoderRowFromTheFixPosition(t *testing.T) {
	tests := []struct {
		name     string
		fixPos   int
		req      fixRequest
		excluded map[string]bool
		want     string
		wantPark bool
	}{
		{name: "a fresh card runs the first entry", want: "coder/a"},
		{name: "a moved position runs its entry", fixPos: 1, want: "coder/b"},
		{name: "an excluded entry is walked past", fixPos: 1, excluded: map[string]bool{"coder/b": true}, want: "coder/c"},
		{name: "a position past the row runs the last entry", fixPos: 5, want: "coder/c"},
		{name: "the cleanup pass reads the position", fixPos: 1, req: fixRequest{NoEscalate: true}, want: "coder/b"},
		{name: "the authoritative fix reads the position", fixPos: 1, req: fixRequest{Authoritative: true}, want: "coder/b"},
		{name: "a subtask round walks from its own position", fixPos: 2, req: fixRequest{Subtask: "SUB-1"}, want: "coder/a"},
		{
			name: "nothing usable runs the channel default", fixPos: 1,
			excluded: map[string]bool{"coder/b": true, "coder/c": true}, want: "default/model",
		},
		{
			name: "nothing usable and the default barred parks", fixPos: 1,
			excluded: map[string]bool{"coder/b": true, "coder/c": true, "default/model": true}, wantPark: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, fixRowRegistry("coder/a", "coder/b", "coder/c"))
			o := newReviewRun(d, cmclient.TaskContext{}, 0)
			o.fixPos = tt.fixPos

			if tt.excluded != nil {
				o.excluded = tt.excluded
			}

			got, err := o.resolveFixModel(context.Background(), tt.req, 0)

			if tt.wantPark {
				var rpe *ReviewParkedError

				require.ErrorAs(t, err, &rpe)
				assert.Equal(t, reviewParkedNoFixModel, rpe.Reason)
				assert.True(t, rpe.NoModel)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Model)
		})
	}
}

// TestAuthoritativeFixRunsTheCurrentFixPosition drives the authoritative pass
// at the cliff: its full-scope fix runs the entry at the card's fix position,
// not one past it. Only its budget is sized up.
func TestAuthoritativeFixRunsTheCurrentFixPosition(t *testing.T) {
	tests := []struct {
		name   string
		fixPos int
		want   string
	}{
		{name: "a fresh card", fixPos: 0, want: "coder/a"},
		{name: "after a failed round", fixPos: 1, want: "coder/b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{reviewAttempts: 4}
			git := &fakeGit{committed: true}
			client := &planLLM{responses: slices.Concat(panelRejects("bug"),
				[]llm.Response{stopResp("coder: full-scope fix", 0.05)}, panelApproves())}
			d := reviewTestDeps(t, ops, git, client, fixRowRegistry("coder/a", "coder/b", "coder/c"))

			// ReviewAttempts = cap-1 makes the first round the authoritative one.
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ReviewAttempts: 4}, 0)
			o.fixPos = tt.fixPos

			require.NoError(t, runReview(context.Background(), o))

			require.GreaterOrEqual(t, len(client.models), 5, "models=%v", client.models)
			assert.Equal(t, tt.want, client.models[4], "models=%v", client.models)
			assert.Equal(t, tt.fixPos, o.fixPos, "a fix that landed moves nothing")
			assert.Greater(t, o.fixSizing(fixRequest{Authoritative: true}).Budget, o.fixSizing(fixRequest{}).Budget,
				"the authoritative fix keeps its wider budget")
		})
	}
}

// TestFormatFixesFixFilesRoundTrip pins the line-shape contract between
// formatFixes (writer) and fixFiles (parser): every fix file path must survive
// the format -> parse round trip, deduplicated, in order.
func TestFormatFixesFixFilesRoundTrip(t *testing.T) {
	raw := `{"approved":false,"summary":"needs work","fixes":[` +
		`{"file":"internal/api/health.go","issue":"missing error wrap","suggestion":"wrap with fmt.Errorf","severity":"important"},` +
		`{"file":"web/src/App.tsx","issue":"stale prop"},` +
		`{"file":"internal/api/health.go","issue":"second issue, same file","suggestion":"dedupe me"}]}`

	v, err := parseVerdict(raw)
	require.NoError(t, err)

	rendered := formatFixes(v)
	assert.Contains(t, rendered, "- internal/api/health.go: [important] missing error wrap - wrap with fmt.Errorf",
		"severity parses through parseVerdict and renders in brackets after the colon")

	got := fixFiles(rendered)
	assert.Equal(t, []string{"internal/api/health.go", "web/src/App.tsx"}, got,
		"file paths must survive the formatFixes -> fixFiles round trip, severity included")
}

// TestFormatFixesEmptySeverityByteIdentical pins that an empty Severity emits
// no bracket, so checkpoint.go's unmodified use of formatFixes (a verdict
// whose fixes never carry a severity) keeps rendering exactly as before.
func TestFormatFixesEmptySeverityByteIdentical(t *testing.T) {
	v := verdict{
		Summary: "needs work",
		Fixes: []fix{
			{File: "a.go", Issue: "bug", Suggestion: "patch"},
		},
	}

	assert.Equal(t, "needs work\n- a.go: bug - patch\n", formatFixes(v),
		"an empty severity must render byte-identically to the pre-severity line shape")
}

func TestReviewApprovedFirstPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	// Three specialist fan-out responses + one synthesis verdict (approved).
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: looks fine", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	calls := ops.recorded()
	// StartReview called exactly once.
	startCount := 0

	for _, c := range calls {
		if c == "StartReview:CARD-1" {
			startCount++
		}
	}

	assert.Equal(t, 1, startCount, "StartReview must be called exactly once; calls=%v", calls)

	// IncrementReviewAttempts NOT called on approval.
	assert.Equal(t, -1, indexOfCall(calls, "IncrementReviewAttempts:CARD-1"),
		"IncrementReviewAttempts must not be called on approval; calls=%v", calls)

	// No surviving findings -> no cleanup fix pass, no fixup.
	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"),
		"an approval with an empty fixes array must not run a cleanup pass; git=%v", git.recorded())
}

// TestReviewApprovedWithFixesRunsOneFixPass proves an approved verdict that
// still carries surviving findings runs exactly one non-escalating cleanup
// fix pass instead of discarding v.Fixes: the fixup lands, and the pass never
// touches the review-attempts counter (it is not a review round).
func TestReviewApprovedWithFixesRunsOneFixPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	// Three specialist fan-out responses, one synthesis verdict (approved but
	// carrying a surviving finding), then exactly ONE fix-coder response. If
	// the run erroneously looped back into another review round, the queue
	// would starve and the malformed fallback response would fail synthesis
	// parsing, failing this test via a non-nil runReview error.
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: minor nit", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"nit","suggestion":"tidy","severity":"minor"}]}`, 0.02),
		stopResp("coder: tidied", 0.05),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	assert.GreaterOrEqual(t, indexOfPrefix(git.recorded(), "CommitFixup:"), 0,
		"the surviving finding must land as a fixup; git=%v", git.recorded())
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"a non-escalating cleanup pass on an approved round must not increment attempts; calls=%v", ops.recorded())
	assert.Contains(t, o.reviewSummary, "were applied in a follow-up cleanup pass",
		"the PR body must say the surviving findings were fixed, not leave them reading as open")
	assert.Contains(t, o.reviewSummary, "a.go", "the finding rides the summary")
}

// TestReviewApprovedFixCleanupNoOpKeepsTheCounters proves that when the
// cleanup pass lands no commit, the approved run still finishes cleanly: the
// fix-coder call actually ran (client.tasks), it was built from the surviving
// finding, the no-op was logged, and no attempts increment happened.
//
// The counters are NOT cleared on the way out. Clearing them was the defect:
// runFix is shared with pr_gates, which runs AFTER approval, so an approving
// verdict handed the first gate round the model that had already failed, at the
// un-escalated bar. The cleanup pass declines to escalate per-call instead.
func TestReviewApprovedFixCleanupNoOpKeepsTheCounters(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: minor nit", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"nit","suggestion":"tidy","severity":"minor"}]}`, 0.02),
		stopResp("coder: could not locate the issue", 0.05),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	// Enter already escalated, so the assertion below reads a value an approval
	// could clear rather than the zero value it would report anyway.
	o.fixBarSteps = 1

	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, client.tasks, 5,
		"three specialists, one synthesis, and the cleanup pass's fix-coder call; tasks=%v", client.tasks)
	assert.Contains(t, client.tasks[4], "a.go",
		"the cleanup pass's fix prompt must be built from the surviving finding")
	assert.Contains(t, o.reviewSummary, "were not fixed",
		"a cleanup pass that landed nothing must not leave the PR model free to narrate the findings as fixed")
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"a no-op cleanup pass must not increment attempts; calls=%v", ops.recorded())
	assert.Equal(t, 1, o.fixBarSteps,
		"an approving verdict must not clear the escalation the gate rounds after it read")
}

// TestReviewApprovedFixCleanupErrorHandling covers both arms of the cleanup
// pass's ferr != nil branch (review.go): a budget error from the fix run must
// propagate out of runReview so the worker can park, while every other error
// class (here, transport) is logged and swallowed, leaving the approved
// verdict standing.
func TestReviewApprovedFixCleanupErrorHandling(t *testing.T) {
	verdictResponses := func() []llm.Response {
		return []llm.Response{
			stopResp("Correctness: minor nit", 0.01),
			stopResp("Design: looks fine", 0.01),
			stopResp("Security: looks fine", 0.01),
			stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"nit","suggestion":"tidy","severity":"minor"}]}`, 0.02),
		}
	}

	tests := []struct {
		name       string
		maxCost    float64
		wantBudget bool
	}{
		{
			name: "budget error propagates",
			// Strictly between the ledger spend after the three specialists
			// (0.03) and the spend after synthesis (0.05): reviewRound's own two
			// ledger.Check() calls pass, and runFix's check trips.
			maxCost:    0.04,
			wantBudget: true,
		},
		{
			name: "transport error is logged and swallowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

			errAfter := 0
			if !tt.wantBudget {
				errAfter = 5 // the 5th call is the cleanup pass's fix-coder run
			}

			client := &planLLM{responses: verdictResponses(), errAfter: errAfter}
			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
			o := newReviewRun(d, tc, tt.maxCost)

			err := runReview(context.Background(), o)

			if tt.wantBudget {
				var be *BudgetExceededError
				require.ErrorAs(t, err, &be, "a budget error from the cleanup pass must propagate out of runReview")
				require.Len(t, client.tasks, 4, "the fix coder must never run once the ledger trips; tasks=%v", client.tasks)
			} else {
				require.NoError(t, err, "a non-budget cleanup-pass error must be swallowed, not returned")
				assert.Contains(t, git.hardResetRefs, "HEAD",
					"a swallowed cleanup-pass error must reset the worktree, or the failed coder's "+
						"uncommitted edits carry a dirty tree into integrate's autosquash rebase")
			}

			assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
				"the cleanup pass must never increment review attempts; calls=%v", ops.recorded())
		})
	}
}

// cleanupVerifyResponses is the LLM script every cleanup-verify test below
// shares: three specialists, an approving verdict that still carries one
// actionable finding, and the cleanup pass's fix-coder run.
func cleanupVerifyResponses() []llm.Response {
	return []llm.Response{
		stopResp("Correctness: minor issue", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"leak","suggestion":"close it","severity":"minor"}]}`, 0.02),
		stopResp("coder: tidied", 0.05),
	}
}

// TestReviewCleanupFixupVerified proves the post-approval cleanup fixup is
// verified in its own right: the resolved plan runs again after the fixup
// lands, and the run-level result - the one the PR body and the completion note
// render - is the CLEANUP run's, not the approving round's. Without the re-run
// the PASSED trailer would describe the pre-cleanup tree.
func TestReviewCleanupFixupVerified(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		headSHAs:         []string{"snapshot-sha", "pre-cleanup-sha"},
	}
	client := &planLLM{responses: cleanupVerifyResponses()}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	runs := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		runs++
		if runs == 1 {
			return verifyexec.Outcome{ExitCode: 0, Output: "round gate"}
		}

		return verifyexec.Outcome{ExitCode: 0, Output: "cleanup gate"}
	}

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, 2, runs, "the committed cleanup fixup must be verified, not shipped on the round's earlier gate")
	assert.Equal(t, verifyPassed, o.lastVerify.Status)
	assert.Equal(t, "cleanup gate", o.lastVerify.Output,
		"the run-level result must come from the run that saw the fixup")
	assert.Contains(t, verifyStatusLine(o.lastVerify, o.resolvedVerifyPlan()), "PASSED",
		"a cleanup the gate proved keeps the PASSED trailer")
	assert.Empty(t, git.hardResetRefs, "a proven cleanup fixup must not be reset away; git=%v", git.recorded())
	assert.Contains(t, o.reviewSummary, "were applied in a follow-up cleanup pass")
}

// TestReviewCleanupFixupDiscardedOnRedVerify proves a cleanup fixup that breaks
// the verify is dropped rather than shipped: the branch returns to the commit
// the pass started from, the discard is on the card, the approved run still
// finishes, the run-level result is the approving round's (which describes the
// tree that survived), and the summary stops claiming the findings were fixed.
func TestReviewCleanupFixupDiscardedOnRedVerify(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		// The snapshot head (runSpecialists), the approval head (recordApproval),
		// the head the cleanup pass commits onto, and a head only a capture taken
		// AFTER the fix run could read.
		headSHAs: []string{"snapshot-sha", "approval-sha", "pre-cleanup-sha", "post-cleanup-sha"},
	}
	client := &planLLM{responses: cleanupVerifyResponses()}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	runs := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		runs++
		if runs == 1 {
			return verifyexec.Outcome{ExitCode: 0, Output: "round gate"}
		}

		return verifyexec.Outcome{ExitCode: 1, Output: "FAIL: the cleanup broke the build"}
	}

	require.NoError(t, runReview(context.Background(), o),
		"discarding the cleanup is not a review failure - the approved change still ships")

	assert.Equal(t, []string{"pre-cleanup-sha"}, git.hardResetRefs,
		"the branch must return to the commit the cleanup pass started from; git=%v", git.recorded())
	assert.Equal(t, "round gate", o.lastVerify.Output,
		"the tree that ships is the one the approving round verified, so its result stands")
	assert.Contains(t, o.reviewSummary, "were not fixed",
		"findings whose fixup was discarded must not read as applied")
}

// TestReviewCleanupFixupRedAndUndiscardable proves the one path that keeps a
// red fixup: the discard could not be performed. Both ways that happens - the
// pre-cleanup commit was never recorded, and the reset itself failed - must
// leave the run finishing on the RED result, so the PR body and the completion
// note stop claiming the approving round's PASSED for a tree that no longer
// matches it.
func TestReviewCleanupFixupRedAndUndiscardable(t *testing.T) {
	tests := []struct {
		name         string
		git          *fakeGit
		wantResetRef []string
	}{
		{
			// An empty Head read leaves the pass no commit to fall back to.
			name: "the pre-cleanup commit was never recorded",
			git: &fakeGit{
				committed:        true,
				lastCommitTarget: "abc123",
				headSHAs:         []string{"snapshot-sha", ""},
			},
		},
		{
			name: "the reset failed",
			git: &fakeGit{
				committed:        true,
				lastCommitTarget: "abc123",
				headSHAs:         []string{"snapshot-sha", "pre-cleanup-sha"},
				hardResetErr:     assertErr("detached worktree"),
			},
			wantResetRef: []string{"pre-cleanup-sha"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			client := &planLLM{responses: cleanupVerifyResponses()}
			d := reviewTestDeps(t, ops, tt.git, client, reviewerRegistry())

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
			o := newReviewRun(d, tc, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			runs := 0
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				runs++
				if runs == 1 {
					return verifyexec.Outcome{ExitCode: 0, Output: "round gate"}
				}

				return verifyexec.Outcome{ExitCode: 1, Output: "FAIL: the cleanup broke the build"}
			}

			require.NoError(t, runReview(context.Background(), o))

			assert.Equal(t, tt.wantResetRef, tt.git.hardResetRefs)
			assert.Equal(t, verifyFailed, o.lastVerify.Status,
				"a fixup that stayed on the branch must be reported on its own gate result")
			assert.Contains(t, verifyStatusLine(o.lastVerify, o.resolvedVerifyPlan()), "FAILED",
				"the trailer must not carry the approving round's PASSED over a tree it never measured")

			// The round section was recorded before the cleanup pass ran. The
			// branch it described is gone, so the card body must not keep
			// claiming a gate that passed on it.
			body := ops.lastBody()
			assert.NotContains(t, body, "**Verify:** PASSED",
				"the recorded round must not claim PASSED for a tree already known red; body=%q", body)
			assert.Contains(t, body, "**Verify:** FAILED")
			assert.Contains(t, body, cleanupVerifyCorrection, "the correction must say why the round's gate no longer holds")
			assert.Contains(t, body, "### Recommendation\n\napprove",
				"correcting the verify line must not rewrite the verdict the reviewers reached")
		})
	}
}

// TestReviewCleanupFixupInconclusiveIsKeptNotDiscarded proves an inconclusive
// cleanup gate (here a timeout) is not a red one: the fixup stays, mirroring
// the pre-commit gate's skip arm. Both surfaces stop claiming the round's
// PASSED, because the tree that ships now carries a fixup nothing measured.
func TestReviewCleanupFixupInconclusiveIsKeptNotDiscarded(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		headSHAs:         []string{"snapshot-sha", "pre-cleanup-sha"},
	}
	client := &planLLM{responses: cleanupVerifyResponses()}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	runs := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		runs++
		if runs == 1 {
			return verifyexec.Outcome{ExitCode: 0, Output: "round gate"}
		}

		return verifyexec.Outcome{TimedOut: true, ExitCode: -1}
	}

	require.NoError(t, runReview(context.Background(), o))

	assert.Empty(t, git.hardResetRefs, "an inconclusive gate is not proof of a defect, so the fixup stays; git=%v", git.recorded())
	assert.Equal(t, verifySkipped, o.lastVerify.Status)
	assert.Contains(t, verifyStatusLine(o.lastVerify, o.resolvedVerifyPlan()), "NOT VERIFIED",
		"a kept fixup nothing could measure must not ship under the round's PASSED")

	body := ops.lastBody()
	assert.NotContains(t, body, "**Verify:** PASSED", "body=%q", body)
	assert.Contains(t, body, cleanupVerifyCorrection)
}

// TestReviewCleanupNoCommitSkipsTheVerify proves the re-run is keyed on a
// cleanup pass that actually COMMITTED: a pass that landed nothing leaves HEAD
// where the round's own gate already measured it, and re-running the suite
// there buys nothing.
func TestReviewCleanupNoCommitSkipsTheVerify(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false, headSHAs: []string{"snapshot-sha", "pre-cleanup-sha"}}
	client := &planLLM{responses: cleanupVerifyResponses()}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	runs := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		runs++

		return verifyexec.Outcome{ExitCode: 0, Output: "round gate"}
	}

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, 1, runs, "a cleanup pass that committed nothing must not re-run the verify")
	assert.Empty(t, git.hardResetRefs, "nothing landed, so there is nothing to discard; git=%v", git.recorded())
}

func TestReviewSkipsStartReviewWhenAlreadyInReview(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness ok", 0.01),
		stopResp("Design ok", 0.01),
		stopResp("Security ok", 0.01),
		stopResp(`{"approved":true,"summary":"ok","fixes":[]}`, 0.01),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, -1, indexOfCall(ops.recorded(), "StartReview:CARD-1"),
		"StartReview must be skipped when already in review")
}

func TestReviewFixLoop(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	// Round 1: 3 specialists + synthesis (fixes) -> fix coder run.
	// Round 2: 3 specialists + synthesis (approved).
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		stopResp("coder: fixed the bug", 0.05),
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	gitCalls := git.recorded()
	// Fixup committed and pushed.
	fixupIdx := indexOfPrefix(gitCalls, "CommitFixup:")
	pushIdx := indexOfCall(gitCalls, "Push:cm/card-1")
	require.GreaterOrEqual(t, fixupIdx, 0, "CommitFixup recorded; git=%v", gitCalls)
	require.GreaterOrEqual(t, pushIdx, 0, "Push recorded; git=%v", gitCalls)
	assert.Less(t, fixupIdx, pushIdx, "fixup before push")
	// LastCommitTouching consulted to find the fixup target, and it targeted the
	// commit it returned (abc123), not HEAD.
	assert.GreaterOrEqual(t, indexOfCall(gitCalls, "LastCommitTouching"), 0,
		"LastCommitTouching recorded; git=%v", gitCalls)
	assert.GreaterOrEqual(t, indexOfCall(gitCalls, "CommitFixup:abc123"), 0,
		"fixup must target the LastCommitTouching result; git=%v", gitCalls)
	// The fix file from the verdict reached LastCommitTouching.
	require.NotEmpty(t, git.lastCommitPaths)
	assert.Contains(t, git.lastCommitPaths[0], "a.go", "fix file must drive the fixup target lookup")

	// IncrementReviewAttempts called exactly once (one fix round).
	incCount := 0

	for _, c := range ops.recorded() {
		if c == "IncrementReviewAttempts:CARD-1" {
			incCount++
		}
	}

	assert.Equal(t, 1, incCount, "exactly one fix round; calls=%v", ops.recorded())
}

// TestVerifyRedRoundDoesNotConsumeAPanelAttempt proves a round whose verify
// gate fails - no panel ran, no verdict was produced - extends the attempts
// cliff instead of consuming one of the panel rounds: with the default cap of
// 3 and one verify-red round, three real panel rounds still run before the
// authoritative pass.
func TestVerifyRedRoundDoesNotConsumeAPanelAttempt(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

	// Fails on the first run, passes afterwards.
	verify := verifyPlan{
		Argv:    []string{"sh", "-c", "test -f gate-ran || { touch gate-ran; exit 1; }"},
		Display: "sh -c gate",
		Source:  verifySourceDetected,
		Timeout: time.Minute,
	}

	reject := `{"approved":false,"summary":"needs work","fix_tier":"simple","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix","severity":"important"}]}`

	var responses []llm.Response
	// Round 1 is verify-red: only a fix run happens (no panel).
	responses = append(responses, finishResp("fix build", 0.01))
	// Rounds 2 and 3: two cheap panel rounds (3 specialists + synthesis + fix
	// each) - the verify-red credit moves the cliff from round 3 to round 4, so
	// only two cheap rounds run before the authoritative pass takes over.
	for range 2 {
		responses = append(responses,
			stopResp("Correctness: bug", 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(reject, 0.02),
			finishResp("fix findings", 0.01),
		)
	}
	// Authoritative pass: strong panel + synthesis reject + authoritative fix +
	// re-review panel + synthesis reject -> park.
	responses = append(responses,
		stopResp("Correctness: bug", 0.01), stopResp("Design: ok", 0.01), stopResp("Security: ok", 0.01),
		stopResp(reject, 0.02),
		finishResp("strong fix", 0.01),
		stopResp("Correctness: bug", 0.01), stopResp("Design: ok", 0.01), stopResp("Security: ok", 0.01),
		stopResp(reject, 0.02),
	)

	d := reviewTestDeps(t, ops, git, &planLLM{responses: responses}, reviewerRegistry())
	d.Cfg.ReviewAttemptsCap = 3
	d.WriteTools = testWriteTools()

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verify
	o.runVerify = verifyexec.Exec

	err := runReview(context.Background(), o)

	var park *ReviewParkedError

	require.ErrorAs(t, err, &park)

	// Round numbering is untouched: the verify-red round is round 1 and the
	// authoritative pass starts at round 4, one later than it would without
	// the credit (round 3).
	// Not on its own discriminating: authoritativeReview's re-review always
	// records round+1, so even an UNCREDITED cliff (triggering at round 3)
	// would still produce this same heading via its re-review. Kept as
	// documentation of the round numbering; incCount below is what actually
	// proves the credit ran.
	assert.Contains(t, o.body, reviewRoundHeading(4),
		"the third full panel round must run as round 4 - the verify-red round did not consume a panel attempt")
	// Discriminating: incrementReviewAttempt runs unconditionally every round
	// (verify-red rounds included), so this count is one higher with the
	// credit than without it - 5 rounds ran here (1 verify-red + 2 cheap +
	// authoritative + its re-review) versus 4 if the verify-red round had
	// instead consumed a panel attempt and the cliff tripped one round early.
	incCount := 0

	for _, c := range ops.recorded() {
		if c == "IncrementReviewAttempts:CARD-1" {
			incCount++
		}
	}

	assert.Equal(t, 5, incCount, "5 rounds increment the counter; calls=%v", ops.recorded())
}

// TestVerifyRedCreditClampedAtServerCeiling proves the verify-red credit is
// clamped to what config.MaxReviewAttemptsCap leaves under the configured cap:
// at the maximum cap of 6 the clamp computes to zero (min(3, 6-6)), so a
// verify-red round must NOT move the cliff - it still trips at round 6, exactly
// where an uncredited run would trip, instead of being pushed past CM's
// server-side review_attempts ceiling.
func TestVerifyRedCreditClampedAtServerCeiling(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

	// Fails on the first run, passes afterwards.
	verify := verifyPlan{
		Argv:    []string{"sh", "-c", "test -f gate-ran || { touch gate-ran; exit 1; }"},
		Display: "sh -c gate",
		Source:  verifySourceDetected,
		Timeout: time.Minute,
	}

	reject := `{"approved":false,"summary":"needs work","fix_tier":"simple","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix","severity":"important"}]}`

	var responses []llm.Response
	// Round 1 is verify-red: only a fix run happens (no panel).
	responses = append(responses, finishResp("fix build", 0.01))
	// Rounds 2-5: four cheap panel rounds. With the credit clamped to zero, the
	// cliff trips at round 6 (== attemptsCap), never later.
	for range 4 {
		responses = append(responses,
			stopResp("Correctness: bug", 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(reject, 0.02),
			finishResp("fix findings", 0.01),
		)
	}
	// Authoritative pass at round 6: strong panel + synthesis reject + strong
	// fix + re-review panel + synthesis reject -> park.
	responses = append(responses,
		stopResp("Correctness: bug", 0.01), stopResp("Design: ok", 0.01), stopResp("Security: ok", 0.01),
		stopResp(reject, 0.02),
		finishResp("strong fix", 0.01),
		stopResp("Correctness: bug", 0.01), stopResp("Design: ok", 0.01), stopResp("Security: ok", 0.01),
		stopResp(reject, 0.02),
	)

	d := reviewTestDeps(t, ops, git, &planLLM{responses: responses}, reviewerRegistry())
	d.Cfg.ReviewAttemptsCap = 6
	d.WriteTools = testWriteTools()

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verify
	o.runVerify = verifyexec.Exec

	err := runReview(context.Background(), o)

	var park *ReviewParkedError

	require.ErrorAs(t, err, &park)

	// Discriminating: 7 rounds ran (1 verify-red + 4 cheap + authoritative +
	// its re-review). An uncredited-but-unclamped bug would instead let the
	// verify-red round push the cliff to round 7, running an extra cheap round
	// (8 increments) and risking the server's own ceiling of 7.
	incCount := 0

	for _, c := range ops.recorded() {
		if c == "IncrementReviewAttempts:CARD-1" {
			incCount++
		}
	}

	assert.Equal(t, 7, incCount, "7 rounds increment the counter; calls=%v", ops.recorded())
}

// TestReviewFixMaxTurnsKeepsItsPartialWork pins what a fix run truncated at the
// turn cap leaves behind when there is no wider round left to buy: the edits it
// wrote are committed and pushed rather than left in the tree for the next
// round to start from a workspace it did not write, and the run carries on -
// a round that committed never parks on its cap, because the diff it pushed
// earns the next panel.
//
// "No wider round left" has two shapes, and the arm must recognise both: the
// step counter spent, and a card whose bar already opens the budget at the top
// rung so the width cannot move however many steps remain. Neither is recorded
// as a widening, because neither bought one. Both rows land on the same window,
// which is why one burn script covers them.
func TestReviewFixMaxTurnsKeepsItsPartialWork(t *testing.T) {
	tests := []struct {
		name       string
		seed       func(o *run)
		wantBudget int
	}{
		{
			name:       "the step counter is spent",
			seed:       func(o *run) { o.fixBudgetSteps = maxBudgetStep },
			wantBudget: maxBudgetStep,
		},
		{
			name: "the width is already at the top rung",
			seed: func(o *run) {
				o.cardSizing = sizing{Bar: registry.TierCritical, Budget: seedBudgetStep(registry.TierCritical)}
				o.fixBudgetSteps = 1
			},
			wantBudget: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

			// Round 1 rejects; the coder burns the whole top-rung window and
			// returns max_turns with its work committed; round 2's panel
			// approves the diff that round pushed.
			maxTurns, _ := coderTurnCfg(1, maxBudgetStep)
			client := &planLLM{responses: slices.Concat(
				panelRejects("bug"), burnResps(maxTurns), panelApproves())}

			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
			d.Cfg.MaxTurns = 1

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
			o := newReviewRun(d, tc, 0)
			tt.seed(o)

			err := runReview(context.Background(), o)

			// Checked before the error, because a retry the width cannot serve
			// derails the run in ways that would otherwise mask this claim.
			assert.Equal(t, tt.wantBudget, o.fixBudgetSteps,
				"a round that could not run wider is not recorded as a widening")

			require.NoError(t, err,
				"a capped round that committed never parks, even with no wider window left to buy")

			assert.Zero(t, o.fixBarSteps, "a turn cap is volume evidence only - it never climbs the bar")
			assert.Equal(t, []string{"cm/card-1"}, git.pushBranches,
				"a truncated fix round's edits are pushed, not abandoned; git=%v", git.recorded())

			specialists := 0

			client.mu.Lock()

			for _, task := range client.tasks {
				if strings.Contains(task, "code-review specialist") {
					specialists++
				}
			}

			client.mu.Unlock()

			assert.Equal(t, 6, specialists,
				"the pushed diff earned a second panel; models=%v", client.models)
		})
	}
}

// TestFixRunTierScalesTurnBudget proves a complex fix tier lifts the fix coder
// turn budget above the flat base: 25 turns (more than the base of 20, fewer
// than the complex budget of 30 = 1.5x base) run to completion instead of
// capping mid-way.
func TestFixRunTierScalesTurnBudget(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: burnResps(25)}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = 20
	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	_, err := o.runFixModel(context.Background(), "fix prompt", fixRequest{Round: 1, FixTier: "complex"})
	require.NoError(t, err, "a complex fix tier scales the budget above the base, so 25 turns do not cap")
}

// TestFixRunSimpleTierCapsAtBase proves a simple fix tier is NOT scaled: the
// same 25 turns cap at the flat base of 20.
func TestFixRunSimpleTierCapsAtBase(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: burnResps(25)}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = 20
	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	_, err := o.runFixModel(context.Background(), "fix prompt", fixRequest{Round: 1, FixTier: "simple"})
	require.Error(t, err, "a simple fix tier keeps the flat base, so 25 turns cap")

	var mte *MaxTurnsError
	require.ErrorAs(t, err, &mte)
}

// TestSynthesisRunsUnderPhaseCap proves the synthesis model call gets a phase
// cap of its own instead of the flat configured budget: with a base far above
// synthesisMaxTurns, a synthesis that keeps investigating is stopped at the
// phase cap on every attempt, not at the base - the retry that follows the
// first cap is itself capped at the same phase budget, not the base, before
// the run parks.
func TestSynthesisRunsUnderPhaseCap(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	// The synthesizer keeps investigating turn after turn, never emitting a
	// verdict on its own, on either attempt.
	client := &planLLM{responses: burnResps(synthesisMaxTurns + 20)}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = synthesisMaxTurns + 20

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	_, err := o.synthesize(context.Background(), "specialist findings", 1, false)

	var park *ReviewParkedError
	require.ErrorAs(t, err, &park, "a synthesis capped on both attempts parks rather than returning a bare turn-cap error")

	// Without a phase cap the burn would consume the full base budget (32
	// turns) per attempt; with it, each of the two attempts stops at
	// synthesisMaxTurns.
	assert.Len(t, client.toolCountsSeen(), synthesisMaxTurns*2,
		"synthesis must run under its phase cap on every attempt, not the flat base budget")
}

// TestSynthesisConfigCarriesWrapUpNudge proves the synthesis call opts into
// the wrap-up nudge, exactly like the planner and the diagnosis phase: when
// the run burns down to synthesisWrapUpTurns remaining, the synthesis-specific
// nudge is injected as a user message, steering the model to emit its verdict
// before the cap instead of investigating into it.
func TestSynthesisConfigCarriesWrapUpNudge(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	// Nine burn turns, then a valid verdict: with MaxTurns=synthesisMaxTurns
	// (12) the nudge fires after 12-3=9 consumed turns, before the model emits
	// its verdict.
	responses := burnResps(synthesisMaxTurns - synthesisWrapUpTurns)
	responses = append(responses, stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.01))

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = synthesisMaxTurns

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	_, err := o.synthesize(context.Background(), "specialist findings", 1, false)
	require.NoError(t, err)

	joined := strings.Join(client.tasks, "\n")
	assert.Contains(t, joined, synthesisWrapUpMessage,
		"the wrap-up nudge reaches the synthesis conversation as a user message")
}

// TestSynthesisCapLeavesRoomForTheWrapUpNudge mirrors
// TestPlanCapLeavesRoomForTheWrapUpNudge: the nudge must land inside the
// capped budget or the cap silently removes the only forcing function the
// synthesis phase has.
func TestSynthesisCapLeavesRoomForTheWrapUpNudge(t *testing.T) {
	t.Parallel()

	assert.Greater(t, synthesisMaxTurns, synthesisWrapUpTurns,
		"synthesisMaxTurns must exceed synthesisWrapUpTurns so the wrap-up nudge still fires")
}

// TestSynthesisCapRetriesThenParks proves a synthesis that caps twice parks the
// card with the specialist findings preserved on the body, instead of failing
// the run: the work is green and read-only synthesis holds no half-done tree,
// so a park a human (or a resume) can continue from is strictly better than a
// dead run.
func TestSynthesisCapRetriesThenParks(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	responses := append([]llm.Response{}, burnResps(synthesisMaxTurns)...)
	responses = append(responses, burnResps(synthesisMaxTurns)...)

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	_, err := o.synthesize(context.Background(), "the specialist findings text", 2, false)

	var park *ReviewParkedError

	require.ErrorAs(t, err, &park, "a double-capped synthesis parks, it does not fail the run")
	assert.Equal(t, reviewParkedSynthesisCap, park.Reason)

	assert.Contains(t, o.body, "the specialist findings text",
		"the round's paid-for specialist findings must be preserved on the body for resume")
	assert.Contains(t, o.body, reviewRoundHeading(2),
		"preserved under this round's heading so a re-run of the round replaces it")
}

// TestRecordLastFixBaseSurvivesUnreadableHead proves lastFixBase's documented
// invariant - never cleared once set - holds even when a committed fix's
// preFixHead could not be read: an unreadable Head must be skipped, not
// treated as a legitimate empty base that overwrites a real one.
func TestRecordLastFixBaseSurvivesUnreadableHead(t *testing.T) {
	t.Run("unreadable head leaves a previously set base untouched", func(t *testing.T) {
		o := &run{lastFixBase: "sha-from-an-earlier-round", preFixHead: ""}

		o.recordLastFixBase(true)

		assert.Equal(t, "sha-from-an-earlier-round", o.lastFixBase,
			"an unreadable preFixHead must never erase a previously valid base")
	})

	t.Run("a readable head on a committed fix updates the base", func(t *testing.T) {
		o := &run{lastFixBase: "sha-from-an-earlier-round", preFixHead: "sha-just-read"}

		o.recordLastFixBase(true)

		assert.Equal(t, "sha-just-read", o.lastFixBase, "a committed fix with a readable head advances the base")
	})

	t.Run("a round that did not commit never updates the base", func(t *testing.T) {
		o := &run{lastFixBase: "sha-from-an-earlier-round", preFixHead: "sha-just-read"}

		o.recordLastFixBase(false)

		assert.Equal(t, "sha-from-an-earlier-round", o.lastFixBase, "a no-op round must not advance the base")
	})
}

// TestSynthesisCapThenUnparseableParks proves that a cap on attempt 0 followed
// by an unparseable (but not capped) verdict on attempt 1 still parks with the
// specialist findings preserved, instead of falling out to the fatal "verdict
// parse failed after repair" error: the round is cap-caused work either way,
// and losing its findings on the parse-failure arm would be strictly worse
// than the mirror ordering (two caps), which already parks.
func TestSynthesisCapThenUnparseableParks(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	responses := append([]llm.Response{}, burnResps(synthesisMaxTurns)...)
	responses = append(responses, stopResp("not a verdict, just prose", 0.01))

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	_, err := o.synthesize(context.Background(), "the specialist findings text", 2, false)

	var park *ReviewParkedError

	require.ErrorAs(t, err, &park, "a capped-then-unparseable synthesis parks, it does not fail the run")
	assert.Equal(t, reviewParkedSynthesisCap, park.Reason)

	assert.Contains(t, o.body, "the specialist findings text",
		"the round's paid-for specialist findings must be preserved on the body for resume")
	assert.Contains(t, o.body, reviewRoundHeading(2),
		"preserved under this round's heading so a re-run of the round replaces it")
}

// TestSynthesisCapRetrySucceeds proves one cap is recoverable: the retry runs
// with the emit-now instruction and its verdict is used.
func TestSynthesisCapRetrySucceeds(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	responses := append([]llm.Response{}, burnResps(synthesisMaxTurns)...)
	responses = append(responses,
		stopResp(`{"approved":true,"summary":"clean","fix_tier":"simple","fixes":[]}`, 0.02))

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
	o := newReviewRun(d, tc, 0)

	v, err := o.synthesize(context.Background(), "findings", 1, false)
	require.NoError(t, err)
	assert.True(t, v.Approved)
}

func TestReviewFixCoderSelectionLogged(t *testing.T) {
	// Round 1 is not approved -> fix coder run -> round 2 approves. The fix run
	// must announce the selected coder model, the round number, and the tier on
	// the activity log (mirrors the review panel-models log).
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		stopResp("coder: fixed the bug", 0.05),
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	// Find the fix-coder selection line for round 1: the message shape must match
	// the panel-models log style, and it must name BOTH sizing axes without
	// hinging on a specific value for either.
	var selection string

	for _, m := range ops.logs {
		if strings.Contains(m, "fix coder ") &&
			strings.Contains(m, "selected for round 1 fixes") &&
			strings.Contains(m, "bar=") && strings.Contains(m, "turns=") {
			selection = m

			break
		}
	}

	require.NotEmpty(t, selection,
		"fix run must log the coder selection for round 1; logs=%v", ops.logs)
}

func TestReviewRoundTwoDiffsAgainstSnapshot(t *testing.T) {
	// Round 1 reviews the full branch (Diff base == BaseBranch). It is not
	// approved, a fix lands, and round 2 reviews only the change since round 1 by
	// diffing against the reviewed head captured at the end of round 1's review.
	ops := &fakeOps{}
	git := &fakeGit{committed: true, headSHA: "sha-reviewed-1"}
	// Round 1: 3 specialists + synthesis (fixes) -> fix coder run.
	// Round 2: 3 specialists + synthesis (approved).
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		stopResp("coder: fixed the bug", 0.05),
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	require.GreaterOrEqual(t, len(git.diffBases), 2,
		"two specialist rounds must each diff once; diffBases=%v", git.diffBases)
	assert.Equal(t, d.Cfg.BaseBranch, git.diffBases[0],
		"round 1 must diff the full branch against the base branch")
	assert.Equal(t, "sha-reviewed-1", git.diffBases[1],
		"round 2 must diff the delta against the round-1 reviewed head")
}

func TestReviewNoOpFixWidensNextRoundToBaseBranch(t *testing.T) {
	// A fix round that commits nothing (the cheap coder made no edits) must not
	// leave the stale reviewed-head snapshot as the next round's diff base - that
	// makes round 2 diff HEAD...HEAD (empty), hiding the unresolved finding and
	// letting an empty-delta panel spuriously approve. The next round must
	// re-widen to the full base-branch diff.
	ops := &fakeOps{}
	git := &fakeGit{committed: false, headSHA: "sha-reviewed-1"}
	client := &planLLM{responses: []llm.Response{
		// Round 1: specialists flag a bug, synthesis returns a fix.
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		// Fix coder run makes no edits (git.committed == false).
		stopResp("coder: could not locate the issue", 0.05),
		// Round 2: specialists + synthesis.
		stopResp("Correctness: ok", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	require.GreaterOrEqual(t, len(git.diffBases), 2,
		"two specialist rounds must each diff once; diffBases=%v", git.diffBases)
	assert.Equal(t, d.Cfg.BaseBranch, git.diffBases[1],
		"after a no-op fix, round 2 must re-widen to the base branch, not the stale reviewed-head snapshot")
}

func TestReviewPriorFindingsFedToNextRound(t *testing.T) {
	// Round 1 is not approved with a recognizable finding (delta.go / nil deref);
	// round 2 approves. The round-2 specialist panel must receive the round-1
	// findings as a PRIOR FINDINGS block (cross-round memory), and round 1 - with
	// no prior - must not carry that block.
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		// Round 1: specialists + synthesis returns the distinctive finding.
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"delta.go","issue":"nil deref","suggestion":"guard the pointer"}]}`, 0.02),
		// Fix run, then round 2 approves.
		stopResp("coder: fixed", 0.05),
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	// Partition the captured specialist prompts into round 1 (before the fix coder
	// run) and round 2 (after it). The fix coder task is the one addressing review
	// feedback; specialists are the "code-review specialist" prompts.
	fixIdx := -1

	for i, task := range client.tasks {
		if strings.Contains(task, "addressing review feedback") {
			fixIdx = i

			break
		}
	}

	require.GreaterOrEqual(t, fixIdx, 0, "fix coder run must appear in captured tasks; tasks=%v", client.tasks)

	var round1Specialists, round2Specialists []string

	for i, task := range client.tasks {
		if !strings.Contains(task, "code-review specialist") {
			continue
		}

		if i < fixIdx {
			round1Specialists = append(round1Specialists, task)
		} else {
			round2Specialists = append(round2Specialists, task)
		}
	}

	require.Len(t, round1Specialists, 3, "round 1 fans out three specialists")
	require.Len(t, round2Specialists, 3, "round 2 fans out three specialists")

	// Round 1 has no prior round: no PRIOR FINDINGS block.
	for _, task := range round1Specialists {
		assert.NotContains(t, task, "PRIOR FINDINGS",
			"round 1 has no prior findings; specialist prompt must not carry the block")
	}

	// Round 2 must carry the round-1 findings (delta.go / nil deref) framed as
	// PRIOR FINDINGS so the panel verifies resolution without re-raising scope.
	carried := false

	for _, task := range round2Specialists {
		if strings.Contains(task, "PRIOR FINDINGS") &&
			strings.Contains(task, "delta.go") &&
			strings.Contains(task, "nil deref") {
			carried = true
		}
	}

	assert.True(t, carried,
		"round 2 specialist prompt must carry the round-1 findings under PRIOR FINDINGS; round2=%v", round2Specialists)
}

// TestRoundTwoCarriesFixDelta proves the round after a committed fix shows the
// panel what that fix changed, as labeled context beside the unchanged
// full-scope diff - and that round 1, which follows no fix, carries no such
// block.
func TestRoundTwoCarriesFixDelta(t *testing.T) {
	// Head is called three times on this path: once at the end of round 1's
	// runSpecialists (snapshotting o.lastReviewBase, which becomes round 2's
	// diff base), once for o.preFixHead before the fix runs (which becomes
	// o.lastFixBase once the fix commits), and once at the end of round 2's
	// runSpecialists (irrelevant here - round 2 approves). headSHAs gives the
	// first two calls distinct values and repeats the second for the third.
	ops := &fakeOps{}
	git := &fakeGit{
		committed: true,
		headSHAs:  []string{"sha-round1-snapshot", "sha-pre-fix"},
		diffByBase: map[string]string{
			"sha-round1-snapshot": "FULL-DIFF",
			"sha-pre-fix":         "THE-FIX-DELTA",
		},
	}
	// Round 1: 3 specialists + synthesis (fixes) -> fix coder run (committed).
	// Round 2: 3 specialists + synthesis (approved).
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		stopResp("coder: fixed the bug", 0.05),
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	// Partition the captured specialist prompts into round 1 (before the fix
	// coder run) and round 2 (after it), the same split
	// TestReviewPriorFindingsFedToNextRound uses.
	fixIdx := -1

	for i, task := range client.tasks {
		if strings.Contains(task, "addressing review feedback") {
			fixIdx = i

			break
		}
	}

	require.GreaterOrEqual(t, fixIdx, 0, "fix coder run must appear in captured tasks; tasks=%v", client.tasks)

	var round1Specialists, round2Specialists []string

	for i, task := range client.tasks {
		if !strings.Contains(task, "code-review specialist") {
			continue
		}

		if i < fixIdx {
			round1Specialists = append(round1Specialists, task)
		} else {
			round2Specialists = append(round2Specialists, task)
		}
	}

	require.Len(t, round1Specialists, 3, "round 1 fans out three specialists")
	require.Len(t, round2Specialists, 3, "round 2 fans out three specialists")

	for _, task := range round1Specialists {
		assert.NotContains(t, task, "PREVIOUS ROUND'S FIX",
			"round 1 follows no fix; its specialist prompt must not carry the fix-delta block")
	}

	for _, task := range round2Specialists {
		assert.Contains(t, task, "THE-FIX-DELTA",
			"round 2 specialist prompt must carry the previous round's fix delta")
		assert.Contains(t, task, "FULL-DIFF",
			"round 2 specialist prompt must still carry the unchanged full-scope diff")
	}
}

// verifyRedFixRegistry provides a two-entry coder row (beside a reviewer row
// of rev/* models) so a round-2 fix, which runs after round-1's fix failed
// (markFixFailed - the preceding fix left the verify red), runs the next
// entry: a moved fix position shows in which model each fix round ran.
func verifyRedFixRegistry() *registry.Registry {
	revAlpha, revBeta, revGamma := 0.90, 0.88, 0.86
	priors := registry.Priors{
		Models: map[string]registry.PriorEntry{
			"rev/alpha": {Reviewer: &revAlpha},
			"rev/beta":  {Reviewer: &revBeta},
			"rev/gamma": {Reviewer: &revGamma},
		},
	}

	catalog := llm.Catalog{
		{ID: "rev/alpha", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "rev/beta", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "rev/gamma", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "coder/alpha", ContextLength: 200000, SupportedParameters: []string{"tools"}},
		{ID: "coder/beta", ContextLength: 200000, SupportedParameters: []string{"tools"}},
	}

	return registry.NewRegistryFromParts(catalog, priors, nil, nil, "coder/alpha").
		WithRow(registry.RoleReviewer, modelRow("rev/alpha", "rev/beta", "rev/gamma")).
		WithRow(registry.RoleCoder, modelRow("coder/alpha", "coder/beta"))
}

// TestReviewPanelMandateSurvivesVerifyRedRound reproduces the cross-round
// memory regression: round 1's panel rejects with a real finding (F), the fix
// commits, round 2's verify gate goes red (short-circuiting straight to a fix
// without spending a panel), and round 3's panel must still see F under PRIOR
// FINDINGS - not just round 2's verify-failure tail, which would otherwise
// have clobbered it.
func TestReviewPanelMandateSurvivesVerifyRedRound(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		// Round 1: verify passes, specialists + synthesis reject with a real finding.
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"delta.go","issue":"nil deref","suggestion":"guard the pointer"}]}`, 0.02),
		// Round 1's fix.
		stopResp("coder: fixed round 1", 0.05),
		// Round 2: verify gate goes red - short-circuits straight to a fix, no panel spent.
		stopResp("coder: fixed the verify failure", 0.05),
		// Round 3: verify passes, specialists + synthesis approve.
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 3, gateRuns, "every round's verify gate ran")

	var specialistPrompts []string

	for _, task := range client.tasks {
		if strings.Contains(task, "code-review specialist") {
			specialistPrompts = append(specialistPrompts, task)
		}
	}

	// Round 1 fans out 3 specialists, round 2's verify-red short-circuit spends
	// none, round 3 fans out 3 more - so the last 3 captured specialist prompts
	// are round 3's.
	require.Len(t, specialistPrompts, 6, "round 1 and round 3 each fan out three specialists; round 2 spends none")
	round3Specialists := specialistPrompts[3:]

	carried := false

	for _, task := range round3Specialists {
		if strings.Contains(task, "PRIOR FINDINGS") &&
			strings.Contains(task, "delta.go") &&
			strings.Contains(task, "nil deref") {
			carried = true
		}
	}

	assert.True(t, carried,
		"round 3 specialist prompt must still carry round 1's panel finding under PRIOR FINDINGS, "+
			"not just round 2's verify-failure tail; round3=%v", round3Specialists)
}

// TestReviewHITLPanelMandateSurvivesVerifyRedRound is the HITL-mode sibling of
// TestReviewPanelMandateSurvivesVerifyRedRound: runReviewHITL's "adjust"
// branch has its own o.lastFindings write site, separate from reviewLoop's,
// and must apply the same lastPanelFindings guard. The human adjusts round 1
// (carrying panel finding F), adjusts again after round 2's verify goes red,
// then approves round 3 - whose panel must still see F under PRIOR FINDINGS.
func TestReviewHITLPanelMandateSurvivesVerifyRedRound(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		// Round 1: verify passes, specialists + synthesis reject with a real finding.
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"delta.go","issue":"nil deref","suggestion":"guard the pointer"}]}`, 0.02),
		// Round 1's gate classification: human adjusts.
		stopResp(`{"verdict":"adjust","feedback":"please address these"}`, 0.001),
		// Round 1's fix.
		stopResp("coder: fixed round 1", 0.05),
		// Round 2: verify gate goes red - short-circuits straight to the gate, no panel spent.
		// Round 2's gate classification: human adjusts again.
		stopResp(`{"verdict":"adjust","feedback":"fix the build"}`, 0.001),
		// Round 2's fix.
		stopResp("coder: fixed the verify failure", 0.05),
		// Round 3: verify passes, specialists + synthesis reject again (severity
		// does not matter - only the gate's approval ends the loop in HITL mode).
		stopResp("Correctness: still see something", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"minor","fixes":[]}`, 0.02),
		// Round 3's gate classification: human approves, ending the loop.
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001),
	}}
	d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())
	d.Cfg.Interactive = true
	inbox := &fakeInbox{msgs: []harness.UserMessage{
		{Content: "please look again"}, {Content: "still broken?"}, {Content: "approved, ship it"},
	}}
	d.Human = inbox

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 3, gateRuns, "every round's verify gate ran")

	var specialistPrompts []string

	for _, task := range client.tasks {
		if strings.Contains(task, "code-review specialist") {
			specialistPrompts = append(specialistPrompts, task)
		}
	}

	require.Len(t, specialistPrompts, 6, "round 1 and round 3 each fan out three specialists; round 2 spends none")
	round3Specialists := specialistPrompts[3:]

	carried := false

	for _, task := range round3Specialists {
		if strings.Contains(task, "PRIOR FINDINGS") &&
			strings.Contains(task, "delta.go") &&
			strings.Contains(task, "nil deref") {
			carried = true
		}
	}

	assert.True(t, carried,
		"round 3 specialist prompt (HITL) must still carry round 1's panel finding under PRIOR FINDINGS, "+
			"not just round 2's verify-failure tail; round3=%v", round3Specialists)
}

func TestReviewCapParks(t *testing.T) {
	// At the review cliff the gated authoritative pass runs instead of parking
	// on a cheap verdict: one strong review (rejects), ONE authoritative fix,
	// one strong re-review (still rejects) -> park with the SECOND (strong)
	// review's findings. Seed tc.ReviewAttempts = cap-1 (4) so iter 0 is the
	// authoritative round, and ops.reviewAttempts = 4 so the running totals
	// mirror the persisted count.
	ops := &fakeOps{reviewAttempts: 4}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: []llm.Response{
		// Authoritative review 1: 3 specialists + synthesis (rejects).
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"x.go","issue":"first","suggestion":"patch"}]}`, 0.02),
		// Gated authoritative fix run.
		stopResp("coder: attempted fix", 0.05),
		// Authoritative re-review: 3 specialists + synthesis (still rejects).
		stopResp("Correctness: still bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"still broken","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 4,
	}
	o := newReviewRun(d, tc, 0)

	err := runReview(context.Background(), o)

	var parked *ReviewParkedError
	require.ErrorAs(t, err, &parked, "cap exhaustion must return ReviewParkedError")

	calls := ops.recorded()
	// AddLog recorded with the SECOND (strong) re-review's outstanding
	// findings, not the first: summary, fix file, and fix issue.
	logged := false

	for _, c := range calls {
		if strings.HasPrefix(c, "AddLog:") && strings.Contains(c, "still broken") &&
			strings.Contains(c, "a.go") && strings.Contains(c, "bug") {
			logged = true
		}
	}

	assert.True(t, logged, "AddLog must record the strong re-review's findings; calls=%v", calls)

	// Exactly ONE fix run (the gated authoritative fix) happened.
	fixupCount := 0

	for _, c := range git.recorded() {
		if strings.HasPrefix(c, "CommitFixup:") {
			fixupCount++
		}
	}

	assert.Equal(t, 1, fixupCount, "exactly one gated fix run before park; git=%v", git.recorded())
}

// TestReviewLoopParksOnLowDeadline proves reviewLoop checks the container
// deadline before spending any review round: a deadline inside the reserve
// parks before any model call and names the reserve and the resume round in
// the card log, while a deadline outside the reserve - or unset - lets the
// round run to completion.
func TestReviewLoopParksOnLowDeadline(t *testing.T) {
	tests := []struct {
		name     string
		deadline time.Time
		wantPark bool
	}{
		{
			name:     "deadline inside the reserve parks before any model call",
			deadline: time.Now().Add(5 * time.Minute),
			wantPark: true,
		},
		{
			name:     "deadline outside the reserve runs the round",
			deadline: time.Now().Add(time.Hour),
			wantPark: false,
		},
		{
			name:     "zero deadline runs the round",
			deadline: time.Time{},
			wantPark: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true}
			client := &planLLM{responses: []llm.Response{
				stopResp("Correctness: fine", 0.01),
				stopResp("Design: fine", 0.01),
				stopResp("Security: fine", 0.01),
				stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
			}}
			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
			d.Cfg.Deadline = tt.deadline

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
			o := newReviewRun(d, tc, 0)

			err := runReview(context.Background(), o)

			if tt.wantPark {
				var parked *ReviewParkedError

				require.ErrorAs(t, err, &parked, "a short deadline must park before any model call")
				assert.Zero(t, modelCallCount(client), "no model call before the park")
				assert.Equal(t, reviewParkedNoTime, parked.Reason,
					"the park carries the deadline reserve as its cause")
				assert.False(t, parked.NoModel)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, 4, modelCallCount(client), "3 specialists + 1 synthesis")
		})
	}
}

func TestReviewAuthoritativeApprovesNoFix(t *testing.T) {
	// At the cliff the authoritative pass runs and APPROVES on the first strong
	// review: runReview finishes nil and NO fix runs (the gated fix is reserved for
	// confirmed issues only).
	ops := &fakeOps{reviewAttempts: 4}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: clean", 0.01),
		stopResp("Design: clean", 0.01),
		stopResp("Security: clean", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 4,
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o),
		"authoritative approval must finish the card")

	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"),
		"no fix when the authoritative review approves; git=%v", git.recorded())
}

func TestReviewAuthoritativeFullScope(t *testing.T) {
	// The cliff re-widens to full scope even when a delta snapshot is set. iter 0
	// is an INCREMENTAL round (cap-2 seed): it rejects, lands a fix, and captures
	// the reviewed head as the next round's delta base. iter 1 is authoritative and
	// must IGNORE that snapshot, diffing the full branch against the base again.
	ops := &fakeOps{reviewAttempts: 3}
	git := &fakeGit{committed: true, headSHA: "snap1"}
	client := &planLLM{responses: []llm.Response{
		// Incremental round (iter 0): 3 specialists + synthesis (rejects) -> fix.
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		stopResp("coder: fixed", 0.05),
		// Authoritative round (iter 1): 3 specialists + synthesis (approves).
		stopResp("Correctness: ok", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 3,
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	require.GreaterOrEqual(t, len(git.diffBases), 2,
		"both rounds must each diff once; diffBases=%v", git.diffBases)
	assert.Equal(t, "main", git.diffBases[0],
		"incremental round 1 has no prior snapshot -> diffs the base branch")
	assert.Equal(t, "main", git.diffBases[1],
		"authoritative round must re-widen to the base branch despite lastReviewBase==snap1")
}

func TestReviewZeroCapDefaultsToConvention(t *testing.T) {
	// A mis-wired worker passing ReviewAttemptsCap 0 must NOT park the card on
	// the first non-approval (n=1 >= 0 would otherwise trip immediately); the
	// zero cap falls back to the convention (3), so the fix loop proceeds.
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: []llm.Response{
		// Round 1: specialists + synthesis returns fixes.
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		// Fix run, then round 2 approves.
		stopResp("coder: fixed", 0.05),
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.ReviewAttemptsCap = 0

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o),
		"zero cap must behave as the default cap, not park on the first non-approval")

	// The fix round ran (one increment), proving the loop did not park early.
	incCount := 0

	for _, c := range ops.recorded() {
		if c == "IncrementReviewAttempts:CARD-1" {
			incCount++
		}
	}

	assert.Equal(t, 1, incCount, "one fix round under the defaulted cap; calls=%v", ops.recorded())
}

// reviewerRowRegistry is an endpoint registry over reviewerCatalog plus
// narrow/reviewer (an 8000-token window), with the instance blacklist set to
// blacklisted, the reviewer row set to row (none when empty) and the channel
// default default/model.
func reviewerRowRegistry(blacklisted []string, row ...string) *registry.Registry {
	cat := append(reviewerCatalog(),
		llm.CatalogEntry{ID: "narrow/reviewer", ContextLength: 8000, SupportedParameters: []string{"tools"}})

	bl := map[string]bool{}
	for _, m := range blacklisted {
		bl[m] = true
	}

	return registry.NewRegistryFromParts(cat, registry.Priors{}, bl, nil, "default/model").
		WithRow(registry.RoleReviewer, modelRow(row...))
}

// panelModels lists a panel's models and repeat flags, seat by seat.
func panelModels(panel []registry.Pick) ([]string, []bool) {
	models := make([]string, len(panel))
	dups := make([]bool, len(panel))

	for i, p := range panel {
		models[i] = p.Model
		dups[i] = p.Duplicate
	}

	return models, dups
}

// TestReviewPanelFillsFromTheReviewerRow: the panel seats the reviewer row's
// usable entries in row order, repeats them in order when the row is short
// and flags every repeat, prefers entries that did not write this run's code,
// and skips an entry that is excluded in the run, blacklisted, or whose known
// window cannot hold the diff. With no reviewer row the channel default fills
// every seat.
func TestReviewPanelFillsFromTheReviewerRow(t *testing.T) {
	const (
		alpha, beta, gamma, delta = "rev/alpha", "rev/beta", "rev/gamma", "rev/delta"
		def                       = "default/model"
	)

	tests := []struct {
		name       string
		row        []string
		coders     map[string]bool
		excluded   map[string]bool
		blacklist  []string
		estTokens  int
		want       []string
		wantDup    []bool
		wantSource registry.PickSource
	}{
		{
			name: "row order fills the seats", row: revRow,
			want: []string{alpha, beta, gamma}, wantDup: []bool{false, false, false}, wantSource: registry.SourceRow,
		},
		{
			name: "the row's order wins over the catalog's", row: []string{delta, beta, alpha},
			want: []string{delta, beta, alpha}, wantDup: []bool{false, false, false}, wantSource: registry.SourceRow,
		},
		{
			name: "a short row repeats in order", row: []string{alpha, beta},
			want: []string{alpha, beta, alpha}, wantDup: []bool{false, false, true}, wantSource: registry.SourceRow,
		},
		{
			name: "a one-entry row repeats its entry", row: []string{gamma},
			want: []string{gamma, gamma, gamma}, wantDup: []bool{false, true, true}, wantSource: registry.SourceRow,
		},
		{
			name: "a model that wrote the code is not seated", row: revRow, coders: map[string]bool{alpha: true},
			want: []string{beta, gamma, delta}, wantDup: []bool{false, false, false}, wantSource: registry.SourceRow,
		},
		{
			name: "the other entries repeat before a writer is seated", row: []string{alpha, beta, gamma}, coders: map[string]bool{alpha: true},
			want: []string{beta, gamma, beta}, wantDup: []bool{false, false, true}, wantSource: registry.SourceRow,
		},
		{
			name: "an entry excluded in the run is skipped", row: revRow, excluded: map[string]bool{beta: true},
			want: []string{alpha, gamma, delta}, wantDup: []bool{false, false, false}, wantSource: registry.SourceRow,
		},
		{
			name: "a blacklisted entry is skipped", row: revRow, blacklist: []string{alpha},
			want: []string{beta, gamma, delta}, wantDup: []bool{false, false, false}, wantSource: registry.SourceRow,
		},
		{
			name: "an entry whose window cannot hold the diff is skipped", row: []string{"narrow/reviewer", alpha}, estTokens: 20000,
			want: []string{alpha, alpha, alpha}, wantDup: []bool{false, true, true}, wantSource: registry.SourceRow,
		},
		{
			name: "no reviewer row: the channel default fills every seat",
			want: []string{def, def, def}, wantDup: []bool{false, true, true}, wantSource: registry.SourceDefault,
		},
		{
			name: "no usable entry: the channel default fills every seat", row: []string{alpha}, excluded: map[string]bool{alpha: true},
			want: []string{def, def, def}, wantDup: []bool{false, true, true}, wantSource: registry.SourceDefault,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRowRegistry(tt.blacklist, tt.row...))
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", State: "in_progress"}, 0)
			o.coderModels = maps.Clone(tt.coders)
			o.excluded = maps.Clone(tt.excluded)

			panel := o.reviewPanel(context.Background(), tt.estTokens)
			models, dups := panelModels(panel)

			assert.Equal(t, tt.want, models)
			assert.Equal(t, tt.wantDup, dups)

			for _, p := range panel {
				assert.Equal(t, tt.wantSource, p.Source)
			}

			assert.Empty(t, ops.logs, "a panel that kept its preference writes no card line")
		})
	}
}

// TestReviewPanelCoderOnlyFallback: a model that wrote this run's code is
// seated only when nothing else in the reviewer row (or, with no usable entry,
// the channel default) may run, and the card log says so once per run. An
// incapable or blacklisted writer is never seated.
func TestReviewPanelCoderOnlyFallback(t *testing.T) {
	const (
		alpha, beta, gamma, delta = "rev/alpha", "rev/beta", "rev/gamma", "rev/delta"
		def                       = "default/model"
	)

	tests := []struct {
		name      string
		row       []string
		coders    map[string]bool
		incapable map[string]bool
		blacklist []string
		want      []string
		wantLogs  int
	}{
		{
			name: "other entries exist: the writer is not seated", row: revRow, coders: map[string]bool{alpha: true},
			want: []string{beta, gamma, delta},
		},
		{
			name: "the row's only entry wrote the code: it reviews", row: []string{alpha}, coders: map[string]bool{alpha: true},
			want: []string{alpha, alpha, alpha}, wantLogs: 1,
		},
		{
			name: "every entry wrote the code: they review in order", row: []string{alpha, beta}, coders: map[string]bool{alpha: true, beta: true},
			want: []string{alpha, beta, alpha}, wantLogs: 1,
		},
		{
			name: "an incapable writer is never seated", row: []string{alpha}, coders: map[string]bool{alpha: true}, incapable: map[string]bool{alpha: true},
			want: []string{def, def, def},
		},
		{
			name: "a blacklisted writer is never seated", row: []string{alpha}, coders: map[string]bool{alpha: true}, blacklist: []string{alpha},
			want: []string{def, def, def},
		},
		{
			name: "the channel default wrote the code: it reviews", coders: map[string]bool{def: true},
			want: []string{def, def, def}, wantLogs: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRowRegistry(tt.blacklist, tt.row...))

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
			o.coderModels = tt.coders
			o.excluded = maps.Clone(tt.incapable)

			// Two panels, as two review rounds would fill: the line is written once.
			for range 2 {
				models, _ := panelModels(o.reviewPanel(context.Background(), estimateTokens("diff")))
				assert.Equal(t, tt.want, models)
			}

			assert.Equal(t, tt.wantLogs, countCall(ops.logs, fmt.Sprintf(reviewCoderOnlyFallbackLog, tt.want[0])),
				"the fallback card line is written once, exactly when a writer is seated")
		})
	}
}

// TestReviewPanelAvoidsThisRunsSubtaskCoders: a subtask coder that ran in this
// run is recorded, so the run's review panel prefers another reviewer.
func TestReviewPanelAvoidsThisRunsSubtaskCoders(t *testing.T) {
	client := &planLLM{}
	d := execTestDeps(&fakeOps{}, &fakeGit{committed: true}, client)
	d.Registry = reviewerRegistry().WithRow(registry.RoleCoder, modelRow("rev/alpha"))
	o := newExecRun(d, []subtaskRef{{ID: "SUB-1", Title: "Only", Sizing: seedSizing("simple")}}, 0)

	require.NoError(t, runExecute(context.Background(), o))
	require.Equal(t, []string{"rev/alpha"}, client.models, "the subtask ran the coder row's entry")

	models, _ := panelModels(o.reviewPanel(context.Background(), estimateTokens("diff")))
	assert.Equal(t, []string{"rev/beta", "rev/gamma", "rev/delta"}, models)
}

// TestReviewPanelAvoidsThisRunsFixCoders: every fix round that ran a model -
// a card fix round and the pre-commit verify fix alike - records it, so a
// later panel in the run prefers another reviewer.
func TestReviewPanelAvoidsThisRunsFixCoders(t *testing.T) {
	tests := []struct {
		name string
		req  fixRequest
	}{
		{name: "a card fix round", req: fixRequest{Round: 1}},
		{name: "the pre-commit verify fix", req: fixRequest{Round: 1, Subtask: "SUB-1", PlannerBar: "moderate"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &planLLM{responses: []llm.Response{stopResp("Applied the fix.", 0.01)}}
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{committed: true}, client, fixRowRegistry("rev/alpha"))
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", State: "in_progress"}, 0)

			_, err := o.runFixModel(context.Background(), "fix it", tt.req)
			require.NoError(t, err)
			require.Equal(t, []string{"rev/alpha"}, client.models, "the fix ran the coder row's entry")

			models, _ := panelModels(o.reviewPanel(context.Background(), estimateTokens("diff")))
			assert.Equal(t, []string{"rev/beta", "rev/gamma", "rev/delta"}, models)
		})
	}
}

func TestReviewPinOverridesPanel(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body", State: "in_progress",
		ModelReviewer: "pinned/model",
	}
	o := newReviewRun(d, tc, 0)
	o.coderModels = map[string]bool{"rev/alpha": true}

	specs := o.reviewPanel(context.Background(), estimateTokens("diff"))
	require.Len(t, specs, 3)

	for _, s := range specs {
		assert.Equal(t, "pinned/model", s.Model, "reviewer pin must override the whole panel")
	}
}

func TestReviewUnresolvableReviewerPinEmitsAdvisory(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body", State: "in_progress",
		ModelReviewer: "pinned/missing",
	}
	o := newReviewRun(d, tc, 0)

	_ = o.reviewPanel(context.Background(), estimateTokens("diff"))

	// Exactly one log entry for the unresolvable pin.
	require.Len(t, ops.logs, 1, "unresolvable reviewer pin must produce exactly one advisory")
	assert.Contains(t, ops.logs[0], "pinned/missing")
}

func TestReviewResolvableReviewerPinNoAdvisory(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body", State: "in_progress",
		ModelReviewer: "pinned/model",
	}
	o := newReviewRun(d, tc, 0)

	_ = o.reviewPanel(context.Background(), estimateTokens("diff"))

	assert.Empty(t, ops.logs, "resolvable reviewer pin must produce no advisory")
}

func TestResolveFixModelUnresolvablePinEmitsAdvisory(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	d := reviewTestDeps(t, ops, git, &planLLM{}, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body", State: "in_progress",
		ModelCoder: "pinned/missing",
	}
	o := newReviewRun(d, tc, 0)

	_, _ = o.resolveFixModel(context.Background(), fixRequest{FixTier: "simple"}, 0)

	require.Len(t, ops.logs, 1, "unresolvable coder pin must produce exactly one advisory")
	assert.Contains(t, ops.logs[0], "pinned/missing")
}

func TestResolveFixModelResolvablePinNoAdvisory(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	d := reviewTestDeps(t, ops, git, &planLLM{}, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body", State: "in_progress",
		ModelCoder: "pinned/model",
	}
	o := newReviewRun(d, tc, 0)

	_, _ = o.resolveFixModel(context.Background(), fixRequest{FixTier: "simple"}, 0)

	assert.Empty(t, ops.logs, "resolvable coder pin must produce no advisory")
}

func TestResolveFixModelUnresolvablePinDeduplicates(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	d := reviewTestDeps(t, ops, git, &planLLM{}, reviewerRegistry())

	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body", State: "in_progress",
		ModelCoder: "pinned/missing",
	}
	o := newReviewRun(d, tc, 0)

	// First call warns.
	_, _ = o.resolveFixModel(context.Background(), fixRequest{FixTier: "simple"}, 0)

	require.Len(t, ops.logs, 1)

	// Second call with the same pin must NOT produce another entry (once-per-run).
	_, _ = o.resolveFixModel(context.Background(), fixRequest{FixTier: "simple"}, 0)

	require.Len(t, ops.logs, 1, "resolvedFixModel must deduplicate with the coderPinWarned guard")
}

// fanoutModels lists the models of every recorded fan-out, spec by spec.
func fanoutModels(rec *recordingExec) []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	var models []string

	for _, f := range rec.fanouts {
		for _, s := range f.Specs {
			models = append(models, s.Model)
		}
	}

	return models
}

// TestAuthoritativeReviewPanelUsesTheSameRow: the authoritative pass fills its
// panel from the reviewer row exactly as an ordinary round does, with the
// same preference against this run's code writers.
func TestAuthoritativeReviewPanelUsesTheSameRow(t *testing.T) {
	for _, authoritative := range []bool{false, true} {
		t.Run(fmt.Sprintf("authoritative=%t", authoritative), func(t *testing.T) {
			rec := &recordingExec{}
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
			d.Executor = rec
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", State: "in_progress"}, 0)
			o.coderModels = map[string]bool{"rev/alpha": true}

			_, err := o.runSpecialists(context.Background(), authoritative)
			require.NoError(t, err)
			assert.Equal(t, []string{"rev/beta", "rev/gamma", "rev/delta"}, fanoutModels(rec))
		})
	}
}

// TestReviewPanelRunsAtTheReviewerRowsEffort: on Claude Code the panel's
// fan-out carries the reviewer row's effort whichever model fills the seats:
// a row entry, the reviewer pin or the channel default.
func TestReviewPanelRunsAtTheReviewerRowsEffort(t *testing.T) {
	tests := []struct {
		name     string
		pin      string
		excluded map[string]bool
		want     []string
	}{
		{name: "a row entry", want: []string{"sonnet", "opus", "sonnet"}},
		{name: "the pin", pin: "fable", want: []string{"fable", "fable", "fable"}},
		{name: "the channel default", excluded: map[string]bool{"sonnet": true, "opus": true}, want: []string{"haiku", "haiku", "haiku"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg, faults := registry.FromSelection(&protocol.SelectionContext{
				Rows: &protocol.ModelRows{Reviewer: protocol.ModelRow{Models: []string{"sonnet", "opus"}, Effort: "max"}},
			}, "haiku", false, true)
			require.Empty(t, faults)

			rec := &recordingExec{}
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reg)
			d.Executor = rec
			d.Cfg.ClaudeCode = true
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", ModelReviewer: tt.pin}, 0)
			o.excluded = maps.Clone(tt.excluded)

			_, err := o.runSpecialists(context.Background(), false)
			require.NoError(t, err)

			require.Len(t, rec.fanouts, 1)
			assert.Equal(t, "max", rec.fanouts[0].Effort)
			assert.Equal(t, tt.want, fanoutModels(rec))
		})
	}
}

func TestPanelLensesFollowPOCAndMobReview(t *testing.T) {
	specialists := []string{"correctness", "design", "security"}

	tests := []struct {
		name string
		poc  bool
		mob  MobConfig
		want []string
	}{
		{name: "production", want: specialists},
		{name: "poc", poc: true, want: []string{"generic"}},
		{name: "poc with mob review", poc: true, mob: MobConfig{Participants: 3, Review: true}, want: specialists},
		{name: "poc with mob planning only", poc: true, mob: MobConfig{Participants: 3, Plan: true}, want: []string{"generic"}},
		{name: "poc with a review phase but mob off", poc: true, mob: MobConfig{Review: true}, want: []string{"generic"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
			d.Cfg.POC = tt.poc
			d.Cfg.Mob = tt.mob
			o := newReviewRun(d, cmclient.TaskContext{}, 0)

			var roles []string
			for _, l := range o.panelLenses() {
				roles = append(roles, l.role)
			}

			assert.Equal(t, tt.want, roles)
		})
	}
}

// TestCollapsedPanelIsNotedOncePerPassKind: a panel of several seats on one
// model gets one extra card line the first time on the ordinary rounds and
// the first time on the authoritative pass, and none after.
func TestCollapsedPanelIsNotedOncePerPassKind(t *testing.T) {
	ops := &fakeOps{}
	d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRowRegistry(nil, "rev/alpha"))
	d.Executor = &recordingExec{}
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", State: "in_progress"}, 0)

	var wrote []int

	for _, authoritative := range []bool{false, false, true, true} {
		before := len(ops.logs)

		_, err := o.runSpecialists(context.Background(), authoritative)
		require.NoError(t, err)

		wrote = append(wrote, len(ops.logs)-before)
	}

	assert.Equal(t, wrote[1]+1, wrote[0], "the first ordinary panel adds the note")
	assert.Equal(t, wrote[0], wrote[2], "the first authoritative panel adds it again")
	assert.Equal(t, wrote[1], wrote[3], "later panels of either kind add nothing")
}

// TestPOCReviewPanelIsOneSeat: a POC card's cheap round and its authoritative
// pass each seat one reviewer, the reviewer row's first usable entry.
func TestPOCReviewPanelIsOneSeat(t *testing.T) {
	for _, authoritative := range []bool{false, true} {
		t.Run(fmt.Sprintf("authoritative=%t", authoritative), func(t *testing.T) {
			rec := &recordingExec{}
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
			d.Executor = rec
			d.Cfg.POC = true
			o := newReviewRun(d, cmclient.TaskContext{}, 0)

			_, err := o.runSpecialists(context.Background(), authoritative)
			require.NoError(t, err)
			assert.Equal(t, []string{"rev/alpha"}, fanoutModels(rec))
		})
	}
}

func TestPOCPinnedReviewerIsOneSeat(t *testing.T) {
	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
	d.Cfg.POC = true
	o := newReviewRun(d, cmclient.TaskContext{ModelReviewer: "pinned/model"}, 0)

	panel := o.reviewPanel(context.Background(), estimateTokens("diff"))
	require.Len(t, panel, 1)
	assert.Equal(t, "pinned/model", panel[0].Model)
	assert.False(t, panel[0].Duplicate, "a single pinned seat repeats nothing")
}

// TestPOCReviewRoundRunsOneReviewer drives a whole review on a POC card. The
// script holds one reviewer reply and one verdict: a three-seat panel would
// feed the verdict to a specialist and leave synthesis unparseable.
func TestPOCReviewRoundRunsOneReviewer(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{responses: []llm.Response{
		stopResp("Generic: does what the card asks", 0.01),
		stopResp(`{"approved":true,"summary":"works","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.POC = true

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 2, modelCallCount(client), "one generic reviewer and one synthesis; tasks=%v", client.tasks)

	for key := range o.shortfallWarned {
		assert.False(t, strings.HasPrefix(key, "panel-collapsed/"), "a one-seat panel is not a collapsed panel: %s", key)
	}
}

// TestPOCAuthoritativePassRunsOneReviewerFromTheRow drives a POC card into the
// authoritative pass: it runs one reviewer, the reviewer row's first entry,
// recorded on the transcript as a row pick.
func TestPOCAuthoritativePassRunsOneReviewerFromTheRow(t *testing.T) {
	var transcript bytes.Buffer

	ops := &fakeOps{reviewAttempts: 4}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: []llm.Response{
		stopResp("Generic: works", 0.01),
		stopResp(`{"approved":true,"summary":"works","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.POC = true
	d.Emit = events.NewEmitter(nil, &transcript)

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ReviewAttempts: 4}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 2, modelCallCount(client), "one generic reviewer and one synthesis; tasks=%v", client.tasks)

	sels := selectionsForPhase(modelSelections(t, &transcript), "review panel")
	require.Len(t, sels, 1, "the authoritative pass selected one seat")
	assert.Equal(t, "rev/alpha", sels[0].Model)
	assert.Equal(t, "row", sels[0].Source)
}

// TestPOCWithMobReviewFallsBackToTheSpecialists proves a POC card's explicit
// mob review wins: when the discussion degrades, the solo fallback is the
// three-specialist panel. A generic panel would hand the verdict slot a
// specialist reply and fail synthesis.
func TestPOCWithMobReviewFallsBackToTheSpecialists(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	llmFake := &planLLM{responses: []llm.Response{
		stopResp("Correctness: looks fine", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	eng := &scriptedEngine{outcomes: []mob.Outcome{{}}, errs: []error{mob.ErrNoQuorum}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	o.d.Cfg.POC = true

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 4, modelCallCount(llmFake), "three specialists and one synthesis; tasks=%v", llmFake.tasks)
}

// mixedReviseVerdict carries one finding at every severity, each in its own
// file, so the fixup's target lookup shows which ones reached the fixer.
const mixedReviseVerdict = `{"approved":false,"summary":"fix the bug","fixes":[` +
	`{"file":"bug.go","issue":"crashes on the main path","suggestion":"guard it","severity":"important","basis":"defect"},` +
	`{"file":"unlabelled.go","issue":"returns the wrong total","suggestion":"sum every row"},` +
	`{"file":"edge.go","issue":"no test for an empty input","suggestion":"add one","severity":"minor","basis":"hardening"},` +
	`{"file":"style.go","issue":"long function","suggestion":"split it","severity":"nit","basis":"polish"}]}`

// reviewRoundResponses scripts one solo round: one reply per panel seat, then
// the verdict.
func reviewRoundResponses(seats int, verdictJSON string) []llm.Response {
	out := make([]llm.Response, 0, seats+1)
	for range seats {
		out = append(out, stopResp("reviewer: findings", 0.01))
	}

	return append(out, stopResp(verdictJSON, 0.02))
}

func TestPOCFixRequestCarriesOnlyBlockingFindings(t *testing.T) {
	tests := []struct {
		name      string
		poc       bool
		seats     int
		wantPaths []string
		withheld  []string
	}{
		{name: "production", seats: reviewPanelSize, wantPaths: []string{"bug.go", "unlabelled.go", "edge.go", "style.go"}},
		{
			name: "poc", poc: true, seats: 1,
			wantPaths: []string{"bug.go", "unlabelled.go"},
			withheld:  []string{"no test for an empty input", "long function"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

			responses := reviewRoundResponses(tt.seats, mixedReviseVerdict)
			responses = append(responses, stopResp("coder: fixed", 0.05))
			responses = append(responses, reviewRoundResponses(tt.seats, `{"approved":true,"summary":"fixed","fixes":[]}`)...)

			client := &planLLM{responses: responses}
			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
			d.Cfg.POC = tt.poc

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
			o := newReviewRun(d, tc, 0)

			require.NoError(t, runReview(context.Background(), o))

			require.NotEmpty(t, git.lastCommitPaths, "the fix round looked up its fixup target")
			assert.Equal(t, tt.wantPaths, git.lastCommitPaths[0], "the files the fix request names")

			fixTask := client.tasks[tt.seats+1]
			for _, issue := range tt.withheld {
				assert.NotContains(t, fixTask, issue, "a non-blocking finding reached the fixer")
				assert.True(t, ops.loggedContains(issue), "the withheld finding stays on the card log")
			}
		})
	}
}

func TestPOCWithMobReviewFixesStayUnfiltered(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	llmFake := &planLLM{responses: []llm.Response{stopResp("coder: fixed", 0.05)}}
	eng := &scriptedEngine{outcomes: []mob.Outcome{
		{Synthesis: mixedReviseVerdict},
		{Synthesis: mobApprovedVerdict, Consensus: true},
	}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	o.d.Cfg.POC = true

	require.NoError(t, runReview(context.Background(), o))

	require.NotEmpty(t, git.lastCommitPaths)
	assert.Equal(t, []string{"bug.go", "unlabelled.go", "edge.go", "style.go"}, git.lastCommitPaths[0],
		"a mob-review card's fix request carries every finding")
}

func TestPOCApprovalReportsSurvivingFindingsWithoutACleanupPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		stopResp("Generic: works, one missing edge-case test", 0.01),
		stopResp(`{"approved":true,"summary":"works","fixes":[`+
			`{"file":"edge.go","issue":"no test for an empty input","suggestion":"add one","severity":"minor","basis":"hardening"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.POC = true

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, 2, modelCallCount(client), "reviewer and synthesis only, no fix coder; tasks=%v", client.tasks)
	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"), "no cleanup fixup; git=%v", git.recorded())
	assert.True(t, strings.HasPrefix(o.reviewSummary, approvedWithOpenFindings("")),
		"the PR body reports the finding as open; summary=%q", o.reviewSummary)
}

func TestPOCWithMobReviewKeepsTheCleanupPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	llmFake := &planLLM{responses: []llm.Response{stopResp("coder: tidied", 0.05)}}
	verdictJSON := `{"approved":true,"summary":"clean","fix_tier":"",` +
		`"fixes":[{"file":"a.go","issue":"missing edge-case test","suggestion":"add one","severity":"minor"}]}`
	eng := &scriptedEngine{outcomes: []mob.Outcome{{Synthesis: verdictJSON, Consensus: true}}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	o.d.Cfg.POC = true

	require.NoError(t, runReview(context.Background(), o))

	assert.GreaterOrEqual(t, indexOfPrefix(git.recorded(), "CommitFixup:"), 0,
		"a mob-review card keeps its cleanup pass; git=%v", git.recorded())
}

func TestPOCAdoptedApprovalRunsNoCleanupPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc1234", committed: true}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.POC = true

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.body = formatApproval(approval{HeadSHA: "abc1234", Summary: "works", Fixes: []fix{
		{File: "edge.go", Issue: "no test for an empty input", Suggestion: "add one", Severity: "minor"},
	}})
	o.verify = &verifyPlan{Source: verifySourceNone}

	adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
	require.NoError(t, err)
	require.True(t, adopted)

	assert.Zero(t, modelCallCount(client), "an adopted POC approval runs no fixer; tasks=%v", client.tasks)
	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"), "no cleanup fixup; git=%v", git.recorded())
}

// TestRunSpecialistsNoReviewerParksInstead pins that an empty review panel
// parks the card for a human rather than indexing into it. There is no
// reviewer row and no channel default, so the panel is empty on the very
// first seat.
func TestRunSpecialistsNoReviewerParksInstead(t *testing.T) {
	reg := registry.NewRegistryFromParts(reviewerCatalog(), registry.Priors{}, nil, nil, "")
	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reg)

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	_, err := o.runSpecialists(context.Background(), false)

	var parked *ReviewParkedError

	require.ErrorAs(t, err, &parked, "an empty panel must park rather than panic")
	assert.True(t, parked.NoModel, "an empty panel is a model-selection park")
}

// TestRunSpecialistsMaxTurnsMarksTruncated proves a specialist that hits its
// turn cap without ever emitting final-form findings gets flagged in the
// synthesis input under its own role heading - so an empty or partial section
// doesn't read as a clean bill - and named in the card log, so a human can see
// which reviewer dropped out.
func TestRunSpecialistsMaxTurnsMarksTruncated(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	// Every specialist gets exactly one turn (MaxTurns=1) and burns it on a
	// tool call that never resolves to a final answer, so every result comes
	// back with Reason=="max_turns".
	client := &planLLM{responses: []llm.Response{burnResp(""), burnResp(""), burnResp("")}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = 1

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	out, err := o.runSpecialists(context.Background(), false)
	require.NoError(t, err)

	var section string

	for s := range strings.SplitSeq(out, "## ") {
		if strings.HasPrefix(s, "correctness findings") {
			section = s

			break
		}
	}

	require.NotEmpty(t, section, "the correctness section must exist in the output; out=%q", out)

	assert.Contains(t, section, "(this specialist stopped early: max_turns",
		"a max_turns result must be flagged under its own role heading; section=%q", section)
}

// TestRunSpecialistsFlagsNonCleanStops proves specialistSection flags EVERY
// non-clean stop reason - not just max_turns - the same way: a truncation
// marker naming the reason under the role's heading, plus a card-log line,
// with the partial output still carried through. The "some_future_reason"
// row pins the polarity: a reason this code has never seen must still be
// flagged, never read as clean. The "done" row is the negative control - a
// clean stop gets neither marker nor log line, and its output passes through
// untouched.
func TestRunSpecialistsFlagsNonCleanStops(t *testing.T) {
	tests := []struct {
		reason   string
		wantFlag bool
	}{
		{reason: "max_turns", wantFlag: true},
		{reason: "context_limit", wantFlag: true},
		{reason: harness.ReasonIncapable, wantFlag: true},
		{reason: "max_cost", wantFlag: true},
		{reason: "canceled", wantFlag: true},
		{reason: "some_future_reason", wantFlag: true}, // polarity: unknown reasons are flagged, never clean
		{reason: "done", wantFlag: false},
	}

	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			ops := &fakeOps{}
			d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry())
			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
			o := newReviewRun(d, tc, 0)

			res := harness.SubagentResult{
				Role:   "correctness",
				Output: "partial findings before the stop",
				Result: harness.Result{Reason: tt.reason, Turns: 3},
			}

			section := o.specialistSection(context.Background(), res)

			assert.Contains(t, section, res.Output,
				"the partial output must always pass through; section=%q", section)

			marker := "(this specialist stopped early: " + tt.reason +
				"; anything below is truncated, and silence is NOT a clean bill)"

			if tt.wantFlag {
				assert.Contains(t, section, marker,
					"a %q result must be flagged under its own role heading; section=%q", tt.reason, section)
			} else {
				assert.NotContains(t, section, "stopped early",
					"a clean done result must carry no truncation marker; section=%q", section)
			}
		})
	}
}

// TestRunSpecialistsSpecsCarryWrapUp proves every specialist spec is built
// with a wrap-up nudge armed, so a specialist about to run out of turns is
// told to land its findings instead of dying silently at the cap.
func TestRunSpecialistsSpecsCarryWrapUp(t *testing.T) {
	require.Positive(t, reviewWrapUpTurns)
	require.NotEmpty(t, reviewWrapUpMessage)

	ops := &fakeOps{}
	git := &fakeGit{}
	// Every request burns a turn so no specialist stops on its own; MaxTurns
	// is set just above reviewWrapUpTurns so the nudge fires - once each -
	// before every one of the 3 specialists then hits its cap.
	responses := make([]llm.Response, 0, 3*(reviewWrapUpTurns+1))
	for range 3 * (reviewWrapUpTurns + 1) {
		responses = append(responses, burnResp(""))
	}

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = reviewWrapUpTurns + 1

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	_, err := o.runSpecialists(context.Background(), false)
	require.NoError(t, err)

	client.mu.Lock()
	tasks := append([]string(nil), client.tasks...)
	models := append([]string(nil), client.models...)
	client.mu.Unlock()

	// Each specialist runs a distinct model (reviewerRegistry's reviewer row
	// seats alpha, beta, gamma), so the model on each call identifies
	// which specialist it belongs to - proving the nudge reached all 3, not
	// just one specialist repeatedly.
	nudgedModels := map[string]bool{}

	for i, task := range tasks {
		if task == reviewWrapUpMessage {
			nudgedModels[models[i]] = true
		}
	}

	assert.Len(t, nudgedModels, 3,
		"every one of the 3 specialist specs must carry the wrap-up nudge; nudged models=%v tasks=%v", nudgedModels, tasks)
}

func TestReviewGateFailureSkipsSpecialists(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	// Only a fix-coder response + a second-round synthesis. If specialists ran in
	// round 1 they would consume these and the assertions on the coder model and
	// LLM call sequence would break. Round 1 must skip the fan-out entirely.
	client := &planLLM{responses: []llm.Response{
		stopResp("coder: fixed", 0.05),
		// Round 2 after the fix: gate now passes (overridden below), specialists run.
		stopResp("Correctness ok", 0.01),
		stopResp("Design ok", 0.01),
		stopResp("Security ok", 0.01),
		stopResp(`{"approved":true,"summary":"ok","fixes":[]}`, 0.01),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	// Opt into a real gate: a detected command the stub below drives.
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	// Gate fails on the first round, passes on every subsequent round.
	round := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		round++
		if round == 1 {
			return verifyexec.Outcome{ExitCode: 1, Output: "FAIL: tests broke\nexit status 1"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o))

	// Round 1 went straight to the fix run: the FIRST LLM call must be the coder
	// fix run (not a specialist). The synthesis on round 1 never happened.
	require.NotEmpty(t, client.tasks)
	assert.Contains(t, client.tasks[0], "fix",
		"gate failure must drive the coder fix run first, not specialists; first task=%q", client.tasks[0])

	// One fix round happened.
	incCount := 0

	for _, c := range ops.recorded() {
		if c == "IncrementReviewAttempts:CARD-1" {
			incCount++
		}
	}

	assert.Equal(t, 1, incCount, "gate failure increments the attempt counter via the fix path")
}

// TestRunFixRoutesByFindingsOrigin proves runFix picks verifyFixPrompt (title-only
// parent, explicit SCOPE) when the findings came from a failed verify gate, and
// keeps using the full fixPrompt (with the parent description) for panel-round
// findings.
func TestRunFixRoutesByFindingsOrigin(t *testing.T) {
	t.Run("verify-failed round", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{committed: true}
		client := &planLLM{responses: []llm.Response{
			stopResp("coder: fixed", 0.05),
		}}
		d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

		tc := cmclient.TaskContext{Title: "Parent", Description: "the distinctive parent description", State: "in_progress"}
		o := newReviewRun(d, tc, 0)
		o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
		o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
			return verifyexec.Outcome{ExitCode: 1, Output: "FAIL: tests broke"}
		}

		findings, fixTier, approved, _, _, err := o.reviewRound(context.Background(), *o.verify, 1, false)
		require.NoError(t, err)
		assert.False(t, approved)

		committed, _, err := o.runFix(context.Background(), fixRequest{Findings: findings, Round: 1, FixTier: fixTier})
		require.NoError(t, err)
		assert.True(t, committed)

		prompt := promptOfCall(client, 0)
		assert.Contains(t, prompt, "The ONLY item in scope is the failure below")
		assert.NotContains(t, prompt, "the distinctive parent description")
	})

	t.Run("panel round", func(t *testing.T) {
		ops := &fakeOps{}
		git := &fakeGit{committed: true}
		client := &planLLM{responses: []llm.Response{
			stopResp("Correctness: bug", 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
			stopResp("coder: fixed", 0.05),
		}}
		d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

		tc := cmclient.TaskContext{Title: "Parent", Description: "the distinctive parent description", State: "in_progress"}
		o := newReviewRun(d, tc, 0)

		findings, fixTier, approved, _, _, err := o.reviewRound(context.Background(), verifyPlan{}, 1, false)
		require.NoError(t, err)
		assert.False(t, approved)

		committed, _, err := o.runFix(context.Background(), fixRequest{Findings: findings, Round: 1, FixTier: fixTier})
		require.NoError(t, err)
		assert.True(t, committed)

		prompt := promptOfCall(client, 4)
		assert.Contains(t, prompt, "the distinctive parent description")
	})
}

func TestReviewGateSkippedProceedsUnverified(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	// Gate skips -> specialists run and approve; no fix coder is invoked.
	client := &planLLM{responses: []llm.Response{
		stopResp("No concerns.", 0.01), stopResp("No concerns.", 0.01), stopResp("No concerns.", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.01),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "P", Description: "b", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
	// The verify tool is missing -> a skipped (inconclusive) gate.
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{StartErr: true, ExitCode: -1}
	}

	findings, _, approved, vres, _, err := o.reviewRound(context.Background(), *o.verify, 1, false)
	require.NoError(t, err)
	assert.Equal(t, verifySkipped, vres.Status)
	assert.True(t, approved, "a skipped gate proceeds to the specialists, which approve")
	assert.NotEmpty(t, findings)
	assert.Len(t, client.tasks, 4, "a skipped gate runs the full panel (3 specialists + synthesis), not a fix loop")
}

func TestReviewGateFailureRedactsFindings(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Redact = func(s string) string { return strings.ReplaceAll(s, "SECRETTOKEN", "[MASKED]") }

	tc := cmclient.TaskContext{Title: "P", Description: "b", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{ExitCode: 1, Output: "auth error: SECRETTOKEN leaked in the log"}
	}

	findings, _, approved, vres, _, err := o.reviewRound(context.Background(), *o.verify, 1, false)
	require.NoError(t, err)
	assert.False(t, approved)
	assert.Equal(t, verifyFailed, vres.Status)
	assert.Contains(t, findings, "[MASKED]", "the verify output is redacted before it enters the findings")
	assert.NotContains(t, findings, "SECRETTOKEN", "a secret must never reach the fix prompt or the activity log")
	assert.Empty(t, client.tasks, "a gate failure short-circuits to the fix loop before any reviewer model call")
}

// TestReviewRoundResetsLastPriorResolvedOnVerifyRed proves lastPriorResolved
// reflects only the most recent round that actually produced a verdict: a
// round whose verify gate fails short-circuits to the fix loop before any
// verdict runs (settleVerdict never executes), so a true value left over from
// an earlier round must not survive it - the authoritative pass's park head
// reads this field, and a stale true there would claim a resolution the
// short-circuited round never evaluated.
func TestReviewRoundResetsLastPriorResolvedOnVerifyRed(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "P", Description: "b", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{ExitCode: 1, Output: "build failed"}
	}
	o.lastPriorResolved = true

	_, _, approved, vres, _, err := o.reviewRound(context.Background(), *o.verify, 1, false)
	require.NoError(t, err)
	assert.False(t, approved)
	assert.Equal(t, verifyFailed, vres.Status)
	assert.False(t, o.lastPriorResolved, "a verify-red round produced no verdict; the stale signal must not survive it")
}

func TestReviewBudgetParkBeforeSpecialists(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	// Seed the ledger already at the ceiling so Check trips immediately.
	o := newReviewRun(d, tc, 0.01)
	o.ledger.Spend(0.01)

	err := runReview(context.Background(), o)

	var be *BudgetExceededError
	require.ErrorAs(t, err, &be, "review must park on budget before any model call")
	assert.Empty(t, client.tasks, "no model call once the budget is exhausted")
}

// indexOfPrefix returns the position of the first call whose value has the given
// prefix, or -1. Used for recorded calls that carry an argument suffix (e.g.
// "CommitFixup:HEAD").
func indexOfPrefix(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}

	return -1
}

// hitlReviewDeps builds Deps for HITL review tests with both tool registries and
// an injected inbox; the scripted client serves specialist + synthesis + gate
// classification turns.
func hitlReviewDeps(ops *fakeOps, git *fakeGit, inbox *fakeInbox, client llm.LLM) Deps {
	return Deps{
		Ops:        ops,
		Git:        git,
		Client:     client,
		Executor:   harnessExec{},
		Emit:       events.NewEmitter(nil, nil),
		Registry:   planTestRegistry(),
		WriteTools: tools.NewRegistry(tools.NewReadTool(".")),
		ReadTools:  tools.NewRegistry(tools.NewReadTool(".")),
		Human:      inbox,
		Cfg: Config{
			Project: "proj", CardID: "CARD-1", Branch: "cm/card-1", BaseBranch: "main",
			PayloadModel: "payload/model", DefaultModel: "default/model",
			// Comfortably above wrapUpTurns (5): these single-turn fixtures must
			// finish before the one-shot nudge fires, or it becomes the captured
			// "last user message" instead of the real prompt. Tests that exercise
			// the turn cap or the nudge itself override this explicitly.
			MaxTurns: 20, ReviewAttemptsCap: 3, Interactive: true,
		},
	}
}

func TestRunReviewHITLApproveProceeds(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{} // no go.mod in cwd -> no verify gate
	inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}
	// Three specialists (no-concern findings) + one synthesis (approved) + gate approve.
	client := &planLLM{responses: []llm.Response{
		stopResp("No concerns.", 0.001),
		stopResp("No concerns.", 0.001),
		stopResp("No concerns.", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.001),
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001),
	}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 0, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"), "approve does not increment attempts")
}

// A usage limit stopping the gate classification must park the card: the
// human's reply is never turned into a fix mandate and no attempt is spent.
func TestRunReviewHITLGateLimitParksWithoutFix(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}
	client := &planLLM{responses: []llm.Response{
		stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.001),
	}, errAfter: 5, errWith: &UsageLimitError{Window: "five_hour"}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	err := runReview(context.Background(), o)

	_, ok := errors.AsType[*UsageLimitError](err)
	require.True(t, ok, "the limit error reaches the worker; err=%v", err)
	assert.Equal(t, 0, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"), "no attempt spent; calls=%v", ops.recorded())
	assert.Empty(t, git.pushBranches, "no fix run pushed anything")
	assert.Len(t, client.tasks, 5, "specialists, synthesis and the classification only; no fix run")
}

func TestRunReviewHITLAdjustFixesThenApproves(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	inbox := &fakeInbox{msgs: []harness.UserMessage{
		{Content: "tighten error handling in a.go"},
		{Content: "approve"},
	}}
	client := &planLLM{responses: []llm.Response{
		// Round 1: specialists + synthesis (approved, but the human adjusts anyway).
		stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.001),
		stopResp(`{"verdict":"adjust","feedback":"tighten error handling in a.go"}`, 0.001), // gate -> adjust
		stopResp("Fixed.", 0.001), // fix coder
		// Round 2: specialists + synthesis + gate approve.
		stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.001),
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001),
	}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))
	assert.GreaterOrEqual(t, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"), 1, "an adjust increments attempts and runs a fix")
	assert.NotEmpty(t, git.pushBranches, "the fix round pushed a fixup")
}

// TestRunReviewHITLPromotedRejectFixesThenApproves pins the incident
// regression: a card promoted to autonomous mid-run must not have a rejecting
// verdict silently approved at the review-decision gate. The promoted round's
// findings drive a fix, and the remaining rounds run with autonomous semantics.
func TestRunReviewHITLPromotedRejectFixesThenApproves(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	// Empty, non-blocking inbox: the first gate Wait reports ErrInboxClosed,
	// exactly what a promote frame produces.
	inbox := &fakeInbox{}
	client := &planLLM{responses: []llm.Response{
		// Round 1: specialists + synthesis (rejected). No gate classification -
		// promotion consumes no human turn and no model call.
		stopResp("Correctness: bug", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.001),
		stopResp("Fixed.", 0.001), // fix coder
		// Round 2 (delegated autonomous loop): specialists + synthesis approve.
		stopResp("Correctness: ok now", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.001),
	}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, 1, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"the promoted rejecting round increments attempts and runs a fix; calls=%v", ops.recorded())

	gitCalls := git.recorded()
	fixupIdx := indexOfPrefix(gitCalls, "CommitFixup:")
	pushIdx := indexOfCall(gitCalls, "Push:cm/card-1")
	require.GreaterOrEqual(t, fixupIdx, 0, "the promoted round's fix must be fixup-committed; git=%v", gitCalls)
	require.GreaterOrEqual(t, pushIdx, 0, "the fixup must be pushed; git=%v", gitCalls)
	assert.Less(t, fixupIdx, pushIdx, "fixup before push")

	assert.Equal(t, "clean now", o.reviewSummary, "an approved delegated round keeps the plain verdict summary")

	body := ops.lastBody()
	assert.Contains(t, body, "## Review Findings", "round 1 recorded")
	assert.Contains(t, body, "## Review Findings (Round 2)", "delegated round numbering continues from the HITL round")
}

// TestRunReviewHITLPromotedRejectPersistsParks pins the cliff via delegation: a
// promoted run whose findings persist must reach the authoritative pass and
// park - never approve. Seeding review_attempts=1 puts the HITL round at 2, so
// the delegated loop lands directly on the cliff (round 3 >= cap 3).
func TestRunReviewHITLPromotedRejectPersistsParks(t *testing.T) {
	ops := &fakeOps{reviewAttempts: 1}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	inbox := &fakeInbox{}
	reject := `{"approved":false,"summary":"still broken","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`
	client := &planLLM{responses: []llm.Response{
		// HITL round 2: specialists + synthesis reject, then the promoted fix.
		stopResp("Correctness: bug", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(reject, 0.001),
		stopResp("Fixed.", 0.001),
		// Authoritative round 3: specialists + synthesis reject, then the
		// authoritative fix.
		stopResp("Correctness: still bug", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(reject, 0.001),
		stopResp("Fixed again.", 0.001),
		// Strong re-review round 4: specialists + synthesis reject -> park.
		stopResp("Correctness: STILL bug", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(reject, 0.001),
	}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client),
		cmclient.TaskContext{Title: "T", Description: "b", State: "review", ReviewAttempts: 1})
	isolateVerify(o)

	err := runReview(context.Background(), o)

	var parked *ReviewParkedError

	require.ErrorAs(t, err, &parked, "persistent findings on a promoted run must park, never approve")
	assert.Equal(t, 3, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"promoted round + authoritative fix + park each increment; calls=%v", ops.recorded())
	assert.Equal(t, 2, countPrefix(git.recorded(), "CommitFixup:"),
		"the promoted fix and the strong fix each land a fixup; git=%v", git.recorded())

	body := ops.lastBody()
	assert.Contains(t, body, "## Review Findings (Round 3)", "authoritative round numbering continues")
	assert.Contains(t, body, "## Review Findings (Round 4)", "strong re-review recorded")
}

// TestRunReviewHITLPromotedAutoApproveNoFix pins that a promotion with an
// approving verdict integrates without a fix round - the legitimate passthrough.
func TestRunReviewHITLPromotedAutoApproveNoFix(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	inbox := &fakeInbox{}
	client := &planLLM{responses: []llm.Response{
		stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001), stopResp("No concerns.", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.001),
	}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 0, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"), "no fix round on an approving verdict")
	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"), "no fixup; git=%v", git.recorded())
	assert.Equal(t, "clean", o.reviewSummary, "a genuine auto-approval keeps the plain verdict summary")
}

// TestRunReviewHITLHumanApproveDespiteFindingsFramesSummary pins the PR-body
// honesty contract: when the human approves while the automated verdict still
// has open findings, the review summary must say so instead of posing as an
// approved summary the PR model could narrate as fixed.
func TestRunReviewHITLHumanApproveDespiteFindingsFramesSummary(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve anyway"}}}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(`{"approved":false,"summary":"needs work","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.001),
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001), // the human overrides the revise recommendation
	}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 0, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"), "a human approval does not increment attempts")
	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"), "no fix ran; git=%v", git.recorded())
	assert.Contains(t, o.reviewSummary, "approved integration despite", "the summary is framed as an override")
	assert.Contains(t, o.reviewSummary, "a.go", "the outstanding finding rides the summary")
	assert.Contains(t, o.reviewSummary, "bug", "the finding text rides the summary")
}

// countCall counts how many entries in calls equal name.
func countCall(calls []string, name string) int {
	n := 0

	for _, c := range calls {
		if c == name {
			n++
		}
	}

	return n
}

// countPrefix counts how many entries in calls start with prefix.
func countPrefix(calls []string, prefix string) int {
	n := 0

	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}

	return n
}

// mobReviewRun builds a review run with mob session review enabled and a
// scripted engine.
func mobReviewRun(t *testing.T, ops *fakeOps, git *fakeGit, client llm.LLM, eng *scriptedEngine) *run {
	t.Helper()

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.Mob = MobConfig{Participants: 3, Review: true, Rounds: 2, BudgetFactor: 0.75}

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.mobEngine = eng.run

	return o
}

const mobApprovedVerdict = `{"approved":true,"summary":"clean","fix_tier":"","fixes":[]}`

func TestReviewMobApprovedFirstPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	llmFake := &planLLM{}
	eng := &scriptedEngine{outcomes: []mob.Outcome{{Synthesis: mobApprovedVerdict, Consensus: true}}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	require.NoError(t, runReview(context.Background(), o))

	// The discussion replaced the whole specialist pass: zero LLM calls.
	assert.Empty(t, llmFake.tasks, "no specialist or synthesis model calls on the mob session path")
	assert.Equal(t, "clean", o.reviewSummary)
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"))

	// The review topic carried the review knobs and the diff-scoped briefing.
	require.Len(t, eng.topics, 1)
	topic := eng.topics[0]
	assert.Equal(t, "review", topic.Kind)
	assert.True(t, topic.Blind)
	assert.Equal(t, 1, topic.Rounds, "review discussions are one rebuttal round")
	assert.Equal(t, reviewLenses[:3], topic.Lenses)
	assert.Contains(t, topic.SynthesisPrompt, `"approved"`)
}

// TestReviewMobApprovedWithFixesRunsOneFixPass mirrors
// TestReviewMobApprovedFirstPass with a non-empty fixes array in the scripted
// approved outcome, proving the non-escalating cleanup pass covers the mob
// discussion synthesis path exactly like the solo path: one discussion round
// (no re-convene), one fix-coder call, one fixup, no attempts increment.
func TestReviewMobApprovedWithFixesRunsOneFixPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	llmFake := &planLLM{responses: []llm.Response{
		stopResp("coder: tidied", 0.05),
	}}
	verdictJSON := `{"approved":true,"summary":"clean","fix_tier":"",` +
		`"fixes":[{"file":"a.go","issue":"nit","suggestion":"tidy","severity":"minor"}]}`
	eng := &scriptedEngine{outcomes: []mob.Outcome{{Synthesis: verdictJSON, Consensus: true}}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, eng.topics, 1, "an approved round - even with surviving findings - must not re-convene the discussion")
	assert.Contains(t, o.reviewSummary, "clean", "the plain verdict summary survives")
	assert.Contains(t, o.reviewSummary, "a.go", "the surviving finding rides the summary too")
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"))
	assert.GreaterOrEqual(t, indexOfPrefix(git.recorded(), "CommitFixup:"), 0,
		"the surviving finding must land as a fixup on the mob path too; git=%v", git.recorded())
}

func TestReviewMobRejectWithFixesRunsFixLoop(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	// Only LLM call: the fix coder run between the two discussion rounds.
	llmFake := &planLLM{responses: []llm.Response{
		stopResp("coder: fixed the bug", 0.05),
	}}
	eng := &scriptedEngine{outcomes: []mob.Outcome{
		{Synthesis: `{"approved":false,"summary":"fix it","fix_tier":"simple",` +
			`"fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`},
		{Synthesis: mobApprovedVerdict, Consensus: true},
	}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, eng.topics, 2, "round 2 re-convenes the discussion")

	incCount := 0

	for _, c := range ops.recorded() {
		if c == "IncrementReviewAttempts:CARD-1" {
			incCount++
		}
	}

	assert.Equal(t, 1, incCount, "exactly one fix round")
	assert.GreaterOrEqual(t, indexOfPrefix(git.recorded(), "CommitFixup:"), 0, "the fix landed as a fixup")
}

func TestReviewMobFallsBackToSpecialists(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	// Solo fallback path: 3 specialists + 1 synthesis.
	llmFake := &planLLM{responses: []llm.Response{
		stopResp("Correctness: looks fine", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	eng := &scriptedEngine{outcomes: []mob.Outcome{{}}, errs: []error{mob.ErrNoQuorum}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	require.NoError(t, runReview(context.Background(), o))

	assert.Len(t, llmFake.tasks, 4, "the specialist pass ran after the discussion degraded")
}

// TestReviewMobPassesExclusionsAndPriorFindings keeps the two properties the
// old delta-scope test really covered. Its snapshot assertion went with the
// scoping: it set lastReviewBase by hand, a state round 1 cannot reach, and
// mobReviewBriefing no longer reads the field at all.
func TestReviewMobPassesExclusionsAndPriorFindings(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	llmFake := &planLLM{}
	eng := &scriptedEngine{outcomes: []mob.Outcome{{Synthesis: mobApprovedVerdict, Consensus: true}}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	o.coderModels = map[string]bool{"rev/alpha": true}
	o.lastFindings = "prior finding about a.go"

	require.NoError(t, runReview(context.Background(), o))

	// The coder's model never takes a seat.
	require.Len(t, eng.cfgs, 1)

	for _, s := range eng.cfgs[0].Seats {
		assert.NotEqual(t, "rev/alpha", s.Model, "review seats must exclude the coder's model")
	}

	assert.Equal(t, []string{"main"}, git.diffBases, "the briefing diffs the base branch")
	assert.Contains(t, eng.topics[0].Briefing, "prior finding about a.go")
}

// TestReviewMobPostFixRoundFullScope proves the mob path re-widens its
// briefing diff to the base branch on a round that follows a fix, even
// though a snapshot from round 1 would otherwise scope it down: a fix can
// land code outside the delta it targeted, and a delta-scoped round would
// never examine that code.
func TestReviewMobPostFixRoundFullScope(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123", headSHA: "snap1"}
	// Only LLM call: the fix coder run between the two discussion rounds.
	llmFake := &planLLM{responses: []llm.Response{
		stopResp("coder: fixed", 0.05),
	}}
	eng := &scriptedEngine{outcomes: []mob.Outcome{
		{Synthesis: `{"approved":false,"summary":"fix it","fix_tier":"simple",` +
			`"fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`},
		{Synthesis: mobApprovedVerdict, Consensus: true},
	}}

	o := mobReviewRun(t, ops, git, llmFake, eng)
	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, git.diffBases, 3,
		"one briefing diff per round, no specialist fan-out, plus one fix-delta diff for round 2's committed fix")
	assert.Equal(t, "main", git.diffBases[0],
		"round 1 has no snapshot yet, so it already diffs the base branch")
	assert.Equal(t, "main", git.diffBases[1],
		"round 2 follows a fix, so it re-widens despite lastReviewBase==snap1")
	assert.Equal(t, "snap1", git.diffBases[2],
		"round 2 also diffs the fix's pre-fix head for the fix-delta context block")

	require.Len(t, eng.topics, 2, "the flag adds no rounds")
	assert.Equal(t, reviewLenses[:3], eng.topics[0].Lenses, "the flag adds no seats")
	assert.Equal(t, reviewLenses[:3], eng.topics[1].Lenses, "the flag adds no seats")
}

func TestReviewPromptsUseFilteredDescriptionAndSeededFindings(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: ok", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: grownDescription, State: "in_progress", Phase: "review"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	specialist := client.tasks[0]
	assert.Contains(t, specialist, "Add a config flag to toggle the feature.")
	assert.NotContains(t, specialist, "1. SUBTASK: Add the flag", "plan stripped from the description slot")
	assert.NotContains(t, specialist, "Use a palette config", "design stripped from the description slot")
	assert.Contains(t, specialist, "PRIOR FINDINGS", "resumed findings arrive through the prior-findings framing")
	assert.Equal(t, 1, strings.Count(specialist, "naming could improve"),
		"the finding text rides the prior block exactly once, not the description too")

	synthesis := client.tasks[3]
	assert.NotContains(t, synthesis, "1. SUBTASK: Add the flag", "plan not re-imported into synthesis")
}

// TestReviewGateFailureFindingsKeepTheTail: a failing build's diagnostics sit at
// the END of its output. The finding handed to the fix coder must be the tail,
// not a head-weighted slice whose 2666-byte head lands in the build tool's
// banner and whose 1334-byte tail clips the top of the error block.
func TestReviewGateFailureFindingsKeepTheTail(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	// ~10 KB of banner, then a ~2.5 KB error block: bigger than HeadTail's
	// 1334-byte tail, so a head-weighted slice clips the block's first lines -
	// exactly the lines naming the failing test.
	banner := strings.Repeat("[INFO] downloading a dependency\n", 320)
	failures := "[ERROR] Failures:\n[ERROR]   WidgetIT.shouldPersist:42 expected true\n" +
		strings.Repeat("[ERROR]   at com.example.Widget.persist(Widget.java:88)\n", 45)
	out := banner + failures + "\nBUILD FAILURE\n"

	require.Greater(t, len(failures), verifyOutputTail/3,
		"the error block must exceed HeadTail's tail share or this test proves nothing")

	tc := cmclient.TaskContext{Title: "P", Description: "b", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "mvn -q verify", Source: verifySourceDetected, Timeout: time.Minute}
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{ExitCode: 1, Output: out}
	}

	findings, _, approved, vres, _, err := o.reviewRound(context.Background(), *o.verify, 1, false)
	require.NoError(t, err)
	require.False(t, approved)
	require.Equal(t, verifyFailed, vres.Status)

	assert.Contains(t, findings, "WidgetIT.shouldPersist",
		"the failing test name must reach the fix coder; it sits at the TOP of the error block")
	assert.Contains(t, findings, "BUILD FAILURE", "the final line of the build must survive")
	assert.Empty(t, client.tasks, "a gate failure short-circuits before any reviewer model call")
}

// TestRunReviewResetsExhaustedCounterApprove proves that a fresh run (no
// persisted phase, as on a reopened card) whose ReviewAttempts exceeds the cap
// gets the counter reset to zero at the start of runReview. The first review round uses
// the normal cheap path (round 1, not authoritative) and, on approval, does not
// call IncrementReviewAttempts.
func TestRunReviewResetsExhaustedCounterApprove(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: looks fine", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	// cap is 5; seed ReviewAttempts at cap+1 (6), where a finished
	// authoritative pass leaves it.
	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 6,
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	// The counter was reset, so the first round is a normal cheap round, not
	// authoritative. On approval, IncrementReviewAttempts is never called.
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"exhausted counter reset: approval must not increment; calls=%v", ops.recorded())
	// The round 1 specialist prompt should NOT carry the authoritative marker.
	require.NotEmpty(t, client.tasks)
	assert.NotContains(t, client.tasks[0], "full scope",
		"round 1 must be a normal cheap round, not authoritative; task=%q", client.tasks[0])
}

// TestRunReviewResetsExhaustedCounterFixThenApprove proves that an exhausted
// counter (cap+1) reset on a fresh run followed by a reject-and-fix
// cycle correctly increments attempts from 1 (not 7) and the second round uses
// normal numbering.
func TestRunReviewResetsExhaustedCounterFixThenApprove(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		// Round 1: specialists + synthesis (rejects).
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		// Fix coder run.
		stopResp("coder: fixed the bug", 0.05),
		// Round 2: specialists + synthesis (approves).
		stopResp("Correctness: ok now", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 6,
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	// Exactly one fix round: IncrementReviewAttempts called once.
	incCount := 0

	for _, c := range ops.recorded() {
		if c == "IncrementReviewAttempts:CARD-1" {
			incCount++
		}
	}

	assert.Equal(t, 1, incCount, "exhausted counter reset: exactly one fix round; calls=%v", ops.recorded())

	// The fix round committed and pushed.
	gitCalls := git.recorded()
	fixupIdx := indexOfPrefix(gitCalls, "CommitFixup:")
	pushIdx := indexOfCall(gitCalls, "Push:cm/card-1")
	require.GreaterOrEqual(t, fixupIdx, 0, "fixup committed; git=%v", gitCalls)
	require.GreaterOrEqual(t, pushIdx, 0, "fixup pushed; git=%v", gitCalls)
	assert.Less(t, fixupIdx, pushIdx, "fixup before push")
}

// TestRunReviewDoesNotResetOnInterruptedAuthoritative proves that a resumed
// review whose counter sits at the cap keeps it when the previous run left no
// cap-park record: an interrupted authoritative pass resumes at its round
// (6) rather than restarting at 1. CM launches every run from todo, so the
// card is never in review at this point.
func TestRunReviewDoesNotResetOnInterruptedAuthoritative(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{responses: []llm.Response{
		// Authoritative review: 3 specialists + synthesis (approves).
		stopResp("Correctness: clean", 0.01),
		stopResp("Design: clean", 0.01),
		stopResp("Security: clean", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	// cap is 5; the counter at the cap with the phase persisted as review is
	// an authoritative pass that was interrupted.
	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", Phase: "review", ReviewAttempts: 5,
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	// The counter was NOT reset, so the round goes to authoritative (round 6).
	// On approval, no IncrementReviewAttempts is called.
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"interrupted authoritative: approval must not increment; calls=%v", ops.recorded())

	body := ops.lastBody()
	assert.Contains(t, body, "## Review Findings (Round 6)", "interrupted authoritative at counter 5 must record round 6; body=%q", body)
	assert.Empty(t, extractSection(body, "Review Findings"), "no round-1 section; body=%q", body)
}

// TestRunReviewRestartsRoundsAfterACapPark proves the other side: a review
// loop that parked at the attempts cap or the board's server cap records it on
// the card, and the next run - resumed at the review phase with the counter
// past the cap - restarts at round 1 and clears the record.
func TestRunReviewRestartsRoundsAfterACapPark(t *testing.T) {
	capped := fmt.Errorf("increment review attempts: review attempts capped at 7: %w",
		cmclient.ErrReviewAttemptsCapped)

	tests := []struct {
		name       string
		ops        *fakeOps
		wantReason string
	}{
		{
			name:       "attempts cap",
			ops:        &fakeOps{reviewAttempts: 4},
			wantReason: reviewParkedAttemptsCap,
		},
		{
			name:       "server cap",
			ops:        &fakeOps{reviewAttempts: 4, incrementErr: capped, incrementErrAfter: 1},
			wantReason: reviewParkedServerCap,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// First run: the authoritative pass rejects, fixes, rejects again and parks.
			client := &planLLM{responses: []llm.Response{
				stopResp("Correctness: bug", 0.01),
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"x.go","issue":"first","suggestion":"patch"}]}`, 0.02),
				stopResp("coder: attempted fix", 0.05),
				stopResp("Correctness: still bug", 0.01),
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				stopResp(`{"approved":false,"summary":"still broken","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
			}}
			d := reviewTestDeps(t, tt.ops, &fakeGit{committed: true}, client, reviewerRegistry())
			tc := cmclient.TaskContext{
				Title: "Parent", Description: "body",
				State: "in_progress", Phase: "review", ReviewAttempts: 4,
			}

			var parked *ReviewParkedError

			require.ErrorAs(t, runReview(context.Background(), newReviewRun(d, tc, 0)), &parked)
			require.Equal(t, tt.wantReason, parked.Reason)
			assert.False(t, parked.NoModel, "a cap park is not a model-selection failure")

			parkedBody := tt.ops.lastBody()
			require.NotEmpty(t, extractSection(parkedBody, reviewCapParkHeading),
				"the park must leave its record on the card; body=%q", parkedBody)

			// Second run: resumed at the review phase on the parked card's body.
			ops := &fakeOps{reviewAttempts: tt.ops.reviewAttempts}
			client = &planLLM{responses: []llm.Response{
				stopResp("Correctness: clean", 0.01),
				stopResp("Design: clean", 0.01),
				stopResp("Security: clean", 0.01),
				stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
			}}
			d = reviewTestDeps(t, ops, &fakeGit{}, client, reviewerRegistry())
			tc = cmclient.TaskContext{
				Title: "Parent", Description: parkedBody,
				State: "in_progress", Phase: "review", ReviewAttempts: tt.ops.reviewAttempts,
			}

			require.NoError(t, runReview(context.Background(), newReviewRun(d, tc, 0)))

			body := ops.lastBody()
			assert.NotEmpty(t, extractSection(body, "Review Findings"), "the re-run starts at round 1; body=%q", body)
			assert.Empty(t, extractSection(body, reviewCapParkHeading), "the re-run clears the record; body=%q", body)
		})
	}
}

// TestAuthoritativePassOnAFreshRunReadsOnlyItsOwnRounds proves a reopened
// card's authoritative pass does not build on the finished run's recorded
// rounds, which the body keeps as history. A finished run that approved below
// the cap sends the fresh run straight to the authoritative pass; one that
// parked at the cap leaves its authoritative section last in the body after
// the fresh run's restart.
func TestAuthoritativePassOnAFreshRunReadsOnlyItsOwnRounds(t *testing.T) {
	const oldFinding = "old run finding"

	oldRounds := func(rounds ...int) string {
		body := "body"
		for _, r := range rounds {
			body += "\n\n" + reviewRoundSection(reviewRoundHeading(r), "**Verify:** PASSED", "- a.go: "+oldFinding, "revise")
		}

		return body
	}

	approve := []llm.Response{
		stopResp("Correctness: clean", 0.01),
		stopResp("Design: clean", 0.01),
		stopResp("Security: clean", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}

	tests := []struct {
		name      string
		cap       int
		attempts  int
		body      string
		responses []llm.Response
		// wantOwn is a finding this run recorded that the authoritative pass
		// must carry; empty when it records none before that pass.
		wantOwn string
	}{
		{
			name:      "approved below the cap",
			cap:       5,
			attempts:  4,
			body:      oldRounds(3, 4, 5),
			responses: approve,
		},
		{
			name:     "parked at the cap",
			cap:      2,
			attempts: 3,
			body:     oldRounds(1, 2, 3),
			responses: slices.Concat([]llm.Response{
				stopResp("Correctness: bug", 0.01),
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"b.go","issue":"new run finding","suggestion":"patch"}]}`, 0.02),
				stopResp("coder: fixed", 0.05),
			}, approve),
			wantOwn: "new run finding",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &planLLM{responses: tt.responses}
			d := reviewTestDeps(t, &fakeOps{reviewAttempts: tt.attempts}, &fakeGit{committed: true}, client, reviewerRegistry())
			d.Cfg.ReviewAttemptsCap = tt.cap

			tc := cmclient.TaskContext{Title: "Parent", Description: tt.body, State: "in_progress", ReviewAttempts: tt.attempts}
			require.NoError(t, runReview(context.Background(), newReviewRun(d, tc, 0)))

			authoritative := client.tasks[len(client.tasks)-4:]
			for i, task := range authoritative {
				assert.NotContains(t, task, oldFinding, "authoritative call %d replays the finished run", i)

				if tt.wantOwn != "" {
					assert.Contains(t, task, tt.wantOwn, "authoritative call %d carries this run's round", i)
				}
			}
		})
	}
}

// TestRunReviewPreservesCrashResumeCounter proves that a card whose review
// counter is below the cap (e.g. 1 of 5) is NOT reset: the round numbering
// continues from where it left off, so a crash-resume at round 2 (counter 1)
// starts the review at round 2.
func TestRunReviewPreservesCrashResumeCounter(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: looks fine", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	// Counter at 1 means one prior round already ran; cap is 5, so no reset.
	// The first round should be numbered 2.
	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 1,
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	// No IncrementReviewAttempts calls on approval.
	assert.Equal(t, -1, indexOfCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"crash-resume: approval must not increment; calls=%v", ops.recorded())

	// The round 2 heading must be recorded (not round 1).
	body := ops.lastBody()
	assert.Contains(t, body, "## Review Findings (Round 2)", "crash-resume at counter 1 must record round 2; body=%q", body)
}

// TestRunReviewHITLResetsExhaustedCounter proves that a HITL card with an
// exhausted review counter gets the counter reset, so the HITL round starts at
// round 1. On approval, no IncrementReviewAttempts is called.
func TestRunReviewHITLResetsExhaustedCounter(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}
	client := &planLLM{responses: []llm.Response{
		stopResp("No concerns.", 0.001),
		stopResp("No concerns.", 0.001),
		stopResp("No concerns.", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.001),
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001),
	}}
	d := hitlReviewDeps(ops, git, inbox, client)
	// hitlReviewDeps sets ReviewAttemptsCap: 3 and Interactive: true.
	// Seed at cap+1 (4) on a fresh run (no persisted phase), as on a
	// reopened card.
	tc := cmclient.TaskContext{
		Title: "T", Description: "b",
		State: "in_progress", ReviewAttempts: 4,
	}
	o := newRun(t.Context(), d, tc)
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))

	// No fix round, so no IncrementReviewAttempts.
	assert.Equal(t, 0, countCall(ops.recorded(), "IncrementReviewAttempts:CARD-1"),
		"HITL exhausted counter reset: approval must not increment; calls=%v", ops.recorded())

	// Round 1 (not round 4) was recorded.
	body := ops.lastBody()
	assert.Contains(t, body, "## Review Findings", "HITL must record the findings")
	assert.NotContains(t, body, "(Round 4)", "reset counter starts at round 1, not 4; body=%q", body)
}

// TestIncrementReviewAttempt covers the park-vs-fail split on the shared
// increment helper. The ceiling rejection is the one error the review loop must
// absorb: a card already at ContextMatrix's review_attempts ceiling has to park
// cleanly instead of hard-failing mid-review.
func TestIncrementReviewAttempt(t *testing.T) {
	t.Parallel()

	newRun := func(incErr error) (*run, *fakeOps) {
		ops := &fakeOps{incrementErr: incErr}

		return &run{d: Deps{Ops: ops, Cfg: Config{CardID: "CARD-1"}}}, ops
	}

	t.Run("success returns the running total", func(t *testing.T) {
		t.Parallel()

		o, ops := newRun(nil)

		n, err := o.incrementReviewAttempt(t.Context(), "findings")
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.Equal(t, 1, ops.reviewAttempts)
	})

	t.Run("ceiling rejection parks", func(t *testing.T) {
		t.Parallel()

		capped := fmt.Errorf("increment review attempts: review attempts capped at 7: %w",
			cmclient.ErrReviewAttemptsCapped)

		o, _ := newRun(capped)

		_, err := o.incrementReviewAttempt(t.Context(), "findings")

		var parked *ReviewParkedError

		require.ErrorAs(t, err, &parked)
	})

	t.Run("unrelated error fails the run", func(t *testing.T) {
		t.Parallel()

		o, _ := newRun(errors.New("connection refused"))

		_, err := o.incrementReviewAttempt(t.Context(), "findings")
		require.Error(t, err)

		var parked *ReviewParkedError

		require.NotErrorAs(t, err, &parked, "a transport failure must not be mistaken for a park")
		assert.Contains(t, err.Error(), "increment review attempts")
	})
}

// TestReviewCheapRoundParksAtServerCap pins that ContextMatrix's review_attempts
// ceiling rejection is absorbed as a park in the cheap review loop, not only on
// the authoritative pass. CM's counter is monotonic for the card's lifetime
// while runReview resets only its local snapshot for round numbering, so a card
// resumed at the ceiling re-enters at round 1 and the cheap increment is the
// first call that can be rejected.
func TestReviewCheapRoundParksAtServerCap(t *testing.T) {
	capped := fmt.Errorf("increment review attempts: review attempts capped at 7: %w",
		cmclient.ErrReviewAttemptsCapped)
	ops := &fakeOps{incrementErr: capped}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"needs fix","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	// Cap 5 with a zero starting counter puts round 1 well below the cliff, so
	// this is a cheap round, not the authoritative pass.
	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	err := runReview(context.Background(), o)
	require.Error(t, err)

	var parked *ReviewParkedError

	require.ErrorAs(t, err, &parked,
		"a cheap-round ceiling rejection must park, not hard-fail; got %v", err)
}

// TestReviewAuthoritativeFirstIncrementParksAtServerCap guards the wiring of the
// FIRST authoritative increment. Cap 1 sends round 1 straight to the
// authoritative pass, so the first increment call is the one inside
// authoritativeReview.
func TestReviewAuthoritativeFirstIncrementParksAtServerCap(t *testing.T) {
	capped := fmt.Errorf("increment review attempts: review attempts capped at 7: %w",
		cmclient.ErrReviewAttemptsCapped)
	ops := &fakeOps{incrementErr: capped}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"x.go","issue":"first","suggestion":"patch"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.ReviewAttemptsCap = 1

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	err := runReview(context.Background(), o)
	require.Error(t, err)

	var parked *ReviewParkedError

	require.ErrorAs(t, err, &parked,
		"the authoritative pass's first increment must park on the ceiling; got %v", err)
}

// TestReviewAuthoritativeSecondIncrementParksAtServerCap guards the wiring of
// the SECOND authoritative increment, the one immediately before the park. The
// first increment succeeds and the authoritative fix plus re-review run, so
// only the final call meets the ceiling.
func TestReviewAuthoritativeSecondIncrementParksAtServerCap(t *testing.T) {
	capped := fmt.Errorf("increment review attempts: review attempts capped at 7: %w",
		cmclient.ErrReviewAttemptsCapped)
	ops := &fakeOps{reviewAttempts: 4, incrementErr: capped, incrementErrAfter: 1}
	git := &fakeGit{committed: true}
	client := &planLLM{responses: []llm.Response{
		// Authoritative review 1: 3 specialists + synthesis (rejects).
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"x.go","issue":"first","suggestion":"patch"}]}`, 0.02),
		// Gated authoritative fix run.
		stopResp("coder: attempted fix", 0.05),
		// Authoritative re-review: 3 specialists + synthesis (still rejects).
		stopResp("Correctness: still bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"still broken","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	// Seed the snapshot at cap-1 (the test helper's cap is 5) so iter 0 is the cliff.
	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 4,
	}
	o := newReviewRun(d, tc, 0)

	err := runReview(context.Background(), o)
	require.Error(t, err)

	var parked *ReviewParkedError

	require.ErrorAs(t, err, &parked,
		"the authoritative pass's second increment must park on the ceiling; got %v", err)
	assert.Equal(t, 2, ops.incrementCalls, "the first increment must have succeeded")
}

// TestRunReviewHITLParksAtServerCap pins that both HITL fix sites absorb
// ContextMatrix's review_attempts ceiling rejection as a review park, like
// every autonomous increment site: the human's adjust and a mid-run promotion.
func TestRunReviewHITLParksAtServerCap(t *testing.T) {
	tests := []struct {
		name  string
		inbox *fakeInbox
		// gate is the review-decision classification; nil when a promotion
		// closes the inbox and the gate makes no model call.
		gate []llm.Response
	}{
		{
			name:  "the human asks for an adjustment",
			inbox: &fakeInbox{msgs: []harness.UserMessage{{Content: "tighten error handling in a.go"}}},
			gate:  []llm.Response{stopResp(`{"verdict":"adjust","feedback":"tighten error handling in a.go"}`, 0.001)},
		},
		{
			// An empty inbox reports ErrInboxClosed, exactly what a promote frame produces.
			name:  "the card was promoted mid-run",
			inbox: &fakeInbox{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capped := fmt.Errorf("increment review attempts: review attempts capped at 7: %w",
				cmclient.ErrReviewAttemptsCapped)
			ops := &fakeOps{incrementErr: capped}
			git := &fakeGit{committed: true}
			client := &planLLM{responses: slices.Concat(panelRejects("bug"), tt.gate)}

			o := newRun(t.Context(), hitlReviewDeps(ops, git, tt.inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
			isolateVerify(o)

			err := runReview(context.Background(), o)

			var parked *ReviewParkedError

			require.ErrorAs(t, err, &parked, "a ceiling rejection must park, not fail the run; got %v", err)
			assert.Equal(t, reviewParkedServerCap, parked.Reason)
			assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"), "no fix runs past the ceiling; git=%v", git.recorded())
		})
	}
}

// escalationRegistry has the coder row [alpha/coder, beta/coder]: the card's
// fix rounds start on alpha/coder, and a failed round moves them to beta/coder.
func escalationRegistry() *registry.Registry {
	catalog := llm.Catalog{
		{ID: "alpha/coder", ContextLength: 200000, SupportedParameters: []string{"tools"}, PromptPricePerTok: 1e-6, CompletionPricePerTok: 1e-6},
		{ID: "beta/coder", ContextLength: 200000, SupportedParameters: []string{"tools"}, PromptPricePerTok: 1e-6, CompletionPricePerTok: 1e-6},
		{ID: "capable/default", ContextLength: 200000, SupportedParameters: []string{"tools"}},
	}

	return registry.NewRegistryFromParts(catalog, registry.Priors{}, nil, nil, "capable/default").
		WithRow(registry.RoleCoder, modelRow("alpha/coder", "beta/coder"))
}

// panelRejects scripts one specialist round (three specialists + synthesis)
// that returns a single fix; panelApproves one that approves.
func panelRejects(issue string) []llm.Response {
	return []llm.Response{
		stopResp("Correctness: "+issue, 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"a.go","issue":"`+issue+`","suggestion":"patch"}]}`, 0.02),
	}
}

func panelApproves() []llm.Response {
	return []llm.Response{
		stopResp("Correctness: ok", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}
}

// TestReviewFixZeroEditRoundEscalatesModel: a fix round that lands no commit is
// a failed round - the card's fix position moves one past the entry that ran,
// so the next fix in the same run runs the next coder-row entry.
func TestReviewFixZeroEditRoundEscalatesModel(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false} // every fix round lands nothing

	var responses []llm.Response

	responses = append(responses, panelRejects("bug")...)
	responses = append(responses, stopResp("coder: tried", 0.05))
	responses = append(responses, panelRejects("still bug")...)
	responses = append(responses, stopResp("coder: tried again", 0.05))
	responses = append(responses, panelApproves()...)

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, escalationRegistry())
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

	require.NoError(t, runReview(context.Background(), o))

	// Call order per round: three specialists, synthesis, fix coder.
	require.GreaterOrEqual(t, len(client.models), 10, "models=%v", client.models)
	assert.Equal(t, "alpha/coder", client.models[4], "the first fix runs the first coder-row entry; models=%v", client.models)
	assert.Equal(t, "beta/coder", client.models[9], "a zero-edit round moves the next fix to entry 1; models=%v", client.models)
	assert.Equal(t, 1, o.fixPos, "the second failed round on the last entry stays there")
}

// TestReviewFixRedVerifyAfterFixEscalatesModel: a fix round that committed but
// left the next round's verify red failed just as surely - the next fix runs
// the next coder-row entry. Round 1's red verify, with no fix run yet, moves
// nothing: the first fix runs the first entry.
func TestReviewFixRedVerifyAfterFixEscalatesModel(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}

	var responses []llm.Response

	responses = append(responses, stopResp("coder: fix one", 0.05))
	responses = append(responses, stopResp("coder: fix two", 0.05))
	responses = append(responses, panelApproves()...)

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, escalationRegistry())
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	round := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		round++
		if round <= 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "--- FAIL: TestX\nexit status 1"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o))

	require.GreaterOrEqual(t, len(client.models), 2, "models=%v", client.models)
	assert.Equal(t, "alpha/coder", client.models[0], "round 1's red verify moves nothing; models=%v", client.models)
	assert.Equal(t, "beta/coder", client.models[1],
		"a fix that left the verify red moves the next fix to entry 1; models=%v", client.models)
	assert.Equal(t, 1, o.fixPos)
}

// TestReviewFixNoAlternativeModelParks: a card that pins its coder allows no
// other fix model, so after one failed fix round the next round parks at once
// instead of replaying the pin - over a coder row too, which the pin beats.
func TestReviewFixNoAlternativeModelParks(t *testing.T) {
	cases := []struct {
		name string
		reg  *registry.Registry
	}{
		{"pin over a two-entry coder row", fixRowRegistry("coder/a", "coder/b")},
		{"pin with no coder row", reviewerRegistry()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: false}

			var responses []llm.Response

			responses = append(responses, panelRejects("bug")...)
			responses = append(responses, stopResp("coder: tried", 0.05))
			responses = append(responses, panelRejects("still bug")...)

			client := &planLLM{responses: responses}
			d := reviewTestDeps(t, ops, git, client, tc.reg)
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ModelCoder: "pinned/model"}, 0)

			err := runReview(context.Background(), o)

			var parked *ReviewParkedError

			require.ErrorAs(t, err, &parked, "a pinned coder that failed parks; err=%v", err)
			assert.Equal(t, reviewParkedFixExhausted, parked.Reason)
			assert.True(t, parked.NoModel, "a model-selection park carries the typed flag")
			assert.Equal(t, []string{"pinned/model"}, fixCallsIn(client.models), "exactly one fix round ran, on the pin")
			assert.Equal(t, 1, countPrefix(git.recorded(), "CommitFixup:"), "git=%v", git.recorded())
			assert.Zero(t, o.fixPos, "a pin never moves the fix position")
		})
	}
}

// fixCallsIn keeps the fix-coder calls of a review run's model calls: the
// coder-row models, the channel default and the pin of fixRowRegistry and
// reviewerRegistry, none of which a review or orchestrator seat runs there.
func fixCallsIn(models []string) []string {
	var out []string

	for _, m := range models {
		if strings.HasPrefix(m, "coder/") || m == "default/model" || m == "pinned/model" {
			out = append(out, m)
		}
	}

	return out
}

// TestTheLastFixEntryRetriesTheSameModel: on the last coder-row entry, a
// one-entry row or the channel default, a failed fix round is followed by
// another round on the same model, not a park; so is a coder pin that does
// not apply, which runs as no pin. The loop still ends: every round counts
// against the attempts cap, so the cliff's authoritative pass runs its one fix
// on the same model and parks on the cap.
func TestTheLastFixEntryRetriesTheSameModel(t *testing.T) {
	cases := []struct {
		name    string
		reg     *registry.Registry
		pin     string
		fixers  []string
		wantPos int
	}{
		{"a one-entry coder row", fixRowRegistry("coder/a"), "", []string{"coder/a", "coder/a", "coder/a"}, 0},
		{"the last entry of a longer row", fixRowRegistry("coder/a", "coder/b"), "", []string{"coder/a", "coder/b", "coder/b"}, 1},
		{"the channel default with no coder row", reviewerRegistry(), "", []string{"default/model", "default/model", "default/model"}, 0},
		// A Claude Code alias does not apply on an endpoint run.
		{"a coder pin that does not apply", fixRowRegistry("coder/a"), "opus", []string{"coder/a", "coder/a", "coder/a"}, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: false} // every fix round lands nothing

			// An attempts cap of 3. Rounds 1 and 2: panel, synthesis, fix. Round
			// 3 is the cliff: the authoritative panel, its fix and its re-review.
			client := &planLLM{responses: slices.Concat(
				panelRejects("bug"), []llm.Response{stopResp("coder: tried", 0.05)},
				panelRejects("still bug"), []llm.Response{stopResp("coder: tried again", 0.05)},
				panelRejects("still bug"), []llm.Response{stopResp("coder: authoritative try", 0.05)},
				panelRejects("still bug"),
			)}
			d := reviewTestDeps(t, ops, git, client, tc.reg)
			d.Cfg.ReviewAttemptsCap = 3
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ModelCoder: tc.pin}, 0)

			err := runReview(context.Background(), o)

			var parked *ReviewParkedError

			require.ErrorAs(t, err, &parked, "err=%v models=%v", err, client.models)
			assert.Equal(t, reviewParkedAttemptsCap, parked.Reason, "the attempts cap ends the loop, not a fixer park")
			assert.Equal(t, tc.fixers, fixCallsIn(client.models), "models=%v", client.models)
			assert.Equal(t, 3, countPrefix(git.recorded(), "CommitFixup:"), "two loop rounds and the authoritative fix; git=%v", git.recorded())
			assert.Equal(t, 2, o.fixBarSteps, "both loop rounds were charged")
			assert.Equal(t, tc.wantPos, o.fixPos)
		})
	}
}

// TestReviewApprovedNitOnlyFindingsSkipCleanupPass pins that severity is a
// decision, not decoration: an approved verdict carrying nothing but nits is
// not worth a fix-coder run, a fixup commit and a push. Exactly four responses
// are queued, so a cleanup pass would show up as a fifth call.
func TestReviewApprovedNitOnlyFindingsSkipCleanupPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: nothing blocking", 0.01),
		stopResp("Design: naming nit", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[`+
			`{"file":"a.go","issue":"name could be shorter","suggestion":"rename","severity":"nit"},`+
			`{"file":"b.go","issue":"stray blank line","suggestion":"drop it","severity":"nit"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, client.tasks, 4, "three specialists and one synthesis - no fix coder; tasks=%v", client.tasks)
	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"),
		"nit-only findings must not buy a fixup commit; git=%v", git.recorded())
	assert.Contains(t, o.reviewSummary, "were not fixed",
		"the nits still reach the PR body, framed as unfixed")
	assert.Contains(t, o.reviewSummary, "a.go", "the nits ride the summary rather than being discarded")
}

// TestReviewApprovedNonNitFindingRunsCleanupPass is the other half of the nit
// gate: one finding above nit is enough to earn the pass, even alongside nits.
func TestReviewApprovedNonNitFindingRunsCleanupPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: off-by-one", 0.01),
		stopResp("Design: naming nit", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[`+
			`{"file":"a.go","issue":"name could be shorter","suggestion":"rename","severity":"nit"},`+
			`{"file":"b.go","issue":"off-by-one in the loop bound","suggestion":"use <=","severity":"minor"}]}`, 0.02),
		stopResp("coder: fixed", 0.05),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, client.tasks, 5, "the cleanup pass runs; tasks=%v", client.tasks)
	assert.GreaterOrEqual(t, indexOfPrefix(git.recorded(), "CommitFixup:"), 0,
		"the fix must land as a fixup; git=%v", git.recorded())
}

// TestReviewApprovedUnlabelledFindingRunsCleanupPass pins the fail-open half of
// the gate: a model that omits severity must not have its findings silently
// demoted to nits and skipped - that is the discard this card exists to end.
func TestReviewApprovedUnlabelledFindingRunsCleanupPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`, 0.02),
		stopResp("coder: fixed", 0.05),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, client.tasks, 5, "an unlabelled finding earns the pass; tasks=%v", client.tasks)
}

// TestReviewApprovedCriticalOrImportantFindingDemotedToFixRound pins the
// severity gate: an approved verdict carrying a critical- or important-severity
// fix is a contradiction the code resolves - the routed approved value is
// forced false, so the round falls through to the existing not-approved fix +
// re-review loop, and the card log records the override.
func TestReviewApprovedCriticalOrImportantFindingDemotedToFixRound(t *testing.T) {
	for _, sev := range []string{"critical", "important"} {
		t.Run(sev, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
			client := &planLLM{responses: []llm.Response{
				stopResp("Correctness: real bug", 0.01),
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				stopResp(`{"approved":true,"summary":"clean","fixes":[`+
					`{"file":"a.go","issue":"off-by-one in the loop bound","suggestion":"use <=","severity":"`+sev+`"}]}`, 0.02),
				stopResp("coder: fixed", 0.05),
				stopResp("Correctness: fixed now", 0.01),
				stopResp("Design: ok", 0.01),
				stopResp("Security: ok", 0.01),
				stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
			}}
			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
			o := newReviewRun(d, tc, 0)

			require.NoError(t, runReview(context.Background(), o))

			require.Len(t, client.tasks, 9, "panel + synthesis + fix coder + panel + synthesis; tasks=%v", client.tasks)
			assert.Equal(t, 1, countPrefix(git.recorded(), "CommitFixup:"),
				"the fix round landed exactly one fixup; git=%v", git.recorded())
			assert.Equal(t, 1, ops.reviewAttempts,
				"the demoted round went through the not-approved loop and incremented attempts")
		})
	}
}

// TestPromoteConsistentRevise proves the demote gate's mirror: a revise
// verdict carrying only non-blocking findings is promoted to approval, while
// any blocker, an unlabelled severity, or an empty fix list leaves the revise
// standing.
func TestPromoteConsistentRevise(t *testing.T) {
	tests := []struct {
		name         string
		fixes        []fix
		wantApproved bool
	}{
		{
			name: "minor and nit only promotes",
			fixes: []fix{
				{File: "a.go", Issue: "polish", Severity: "minor"},
				{File: "b.go", Issue: "typo", Severity: "nit"},
			},
			wantApproved: true,
		},
		{
			name: "an important finding blocks promotion",
			fixes: []fix{
				{File: "a.go", Issue: "polish", Severity: "minor"},
				{File: "b.go", Issue: "real defect", Severity: "important"},
			},
			wantApproved: false,
		},
		{
			name: "an unlabelled severity blocks promotion",
			fixes: []fix{
				{File: "a.go", Issue: "unlabelled", Severity: ""},
			},
			wantApproved: false,
		},
		{
			name:         "no fixes at all is left alone",
			fixes:        nil,
			wantApproved: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry())

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}
			o := newReviewRun(d, tc, 0)

			v := verdict{Approved: false, Summary: "revise", Fixes: tt.fixes}
			o.settleVerdict(context.Background(), &v, 2)

			assert.Equal(t, tt.wantApproved, v.Approved)
		})
	}
}

// TestRunReviewHITLAutoApprovedWithFindingsFramesSummary extends the PR-body
// honesty contract to the path this card newly made reachable: an approving
// verdict that carries surviving findings. Nothing fixes them on the HITL
// approve path, so the summary must not read as a clean approval.
func TestRunReviewHITLAutoApprovedWithFindingsFramesSummary(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	inbox := &fakeInbox{msgs: []harness.UserMessage{{Content: "approve"}}}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: minor", 0.001), stopResp("Design: ok", 0.001), stopResp("Security: ok", 0.001),
		stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch","severity":"minor"}]}`, 0.001),
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001),
	}}
	o := newRun(t.Context(), hitlReviewDeps(ops, git, inbox, client), cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
	isolateVerify(o)

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"), "no fix ran; git=%v", git.recorded())
	// The distinctive prefix, not "not fixed": approvedWithOpenFindings ends
	// "were not fixed" too, so a swapped helper would be invisible here.
	assert.Contains(t, o.reviewSummary, "The human reviewer approved integration despite",
		"the human saw these findings and approved anyway - that is what the PR body must say")
	assert.Contains(t, o.reviewSummary, "a.go", "the outstanding finding rides the summary")
}

// TestParseVerdictCollapsesNewlinesInFixText proves the line-shape contract is
// enforced for every free-text field on the line, not just severity: an
// embedded newline anywhere in File, Issue or Suggestion would inject a
// synthetic "- <path>:" line that fixFiles would target as a real file.
func TestParseVerdictCollapsesNewlinesInFixText(t *testing.T) {
	raw := `{"approved":false,"summary":"needs work","fixes":[` +
		`{"file":"a.go","issue":"bug\n- evil.go: injected","suggestion":"patch\n- worse.go: also injected","severity":"minor"}]}`

	v, err := parseVerdict(raw)
	require.NoError(t, err)

	assert.Equal(t, []string{"a.go"}, fixFiles(formatFixes(v)),
		"only the real file survives the round trip through the rendered findings")
}

// TestMobReviewBriefingAlwaysDiffsBaseBranch pins the invariant that a mob
// briefing is never scoped to a snapshot: a fix can land code outside the delta
// it targeted, and every mob round after the first follows a fix, so a
// snapshot-scoped briefing would hide exactly the code the round exists to
// re-examine.
func TestMobReviewBriefingAlwaysDiffsBaseBranch(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{}
	o := mobReviewRun(t, ops, git, &planLLM{}, &scriptedEngine{})

	o.lastReviewBase = "snap1"

	_, err := o.mobReviewBriefing(context.Background())
	require.NoError(t, err)

	assert.Equal(t, []string{"main"}, git.diffBases,
		"the briefing diffs the base branch even with a snapshot recorded")
}

// TestReviewApprovedCleanupPassPropagatesParks pins that a park sentinel raised
// by the cleanup pass on an approved verdict still reaches the worker. A
// swallowed park returns nil, the run advances to integrate with the coder's
// partial edits uncommitted, the rebase fails on the dirty tree, and the worker
// exits without pushing the WIP - so the half-done work dies with the
// container. The turn cap is the deliberate exception, pinned separately by
// TestCleanupPassTurnCapNeverParksAnApprovedCard.
func TestReviewApprovedCleanupPassPropagatesParks(t *testing.T) {
	ops := &fakeOps{}
	// headSHA is what recordApproval binds the approval to; an unreadable head
	// skips the record entirely and the assertion below could not tell an
	// approved round from one that never got a verdict.
	git := &fakeGit{committed: true, headSHA: "approved-sha", lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: minor", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch","severity":"minor"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}

	// The panel spends $0.05 - under the ceiling at every check the round makes,
	// over it by the time the cleanup pass reaches its own budget gate.
	o := newReviewRun(d, tc, 0.04)

	err := runReview(context.Background(), o)
	require.Error(t, err, "a park in the cleanup pass must reach the worker")

	// Where the park arose, not just that one did: the approval section is
	// written by the approving verdict, so a ceiling that tripped at the round's
	// own pre-synthesis budget check would leave the body without it and this
	// test would be pinning the wrong park.
	assert.Contains(t, ops.bodyFor("CARD-1"), "## Review Approval",
		"the round must have approved before the cleanup pass parked")

	var bee *BudgetExceededError
	assert.ErrorAs(t, err, &bee, "the worker parks on this sentinel and pushes the WIP; nil would integrate a dirty tree")
}

// TestCleanupPassSurfacesAUsageLimit: a cleanup fix run refused by a recorded
// usage limit parks the approved run on the limit, not "proceeding approved".
func TestCleanupPassSurfacesAUsageLimit(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, headSHA: "approved-sha"}
	client := &planLLM{}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	o.usageLimit.Store(&UsageLimitError{Window: "five_hour"})

	fixes := []fix{{File: "a.go", Issue: "bug", Suggestion: "patch", Severity: "minor"}}
	err := o.cleanupPass(context.Background(), verifyPlan{}, fixRequest{Findings: "a.go: bug", NoEscalate: true}, "a.go: bug", fixes)

	_, ok := errors.AsType[*UsageLimitError](err)
	require.True(t, ok, "err=%v", err)
	assert.Empty(t, client.tasks, "the refused fix run never reached the model")
	assert.NotContains(t, git.hardResetRefs, "HEAD", "a park keeps the tree for the WIP push")
}

// TestReviewAuthoritativeApprovedWithFindingsFramesSummary covers the honesty
// contract on the cliff path, which had none: the authoritative pass
// deliberately runs no cleanup, so an approving verdict that still carries
// findings must reach the PR body framed as unfixed.
func TestReviewAuthoritativeApprovedWithFindingsFramesSummary(t *testing.T) {
	ops := &fakeOps{reviewAttempts: 4}
	git := &fakeGit{committed: true, headSHA: "snap1"}
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: minor", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch","severity":"minor"}]}`, 0.02),
	}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	// Seed ReviewAttempts = cap-1 (the deps set the cap to 5) so the first round
	// is the authoritative one.
	tc := cmclient.TaskContext{
		Title: "Parent", Description: "body",
		State: "in_progress", ReviewAttempts: 4,
	}
	o := newReviewRun(d, tc, 0)

	require.NoError(t, runReview(context.Background(), o))

	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"),
		"the cliff runs no cleanup pass; git=%v", git.recorded())
	assert.Contains(t, o.reviewSummary, "were not fixed",
		"findings surviving an approval at the cliff must not read as addressed")
	assert.Contains(t, o.reviewSummary, "a.go", "the finding rides the summary")
}

// reviewerPrior builds a PriorEntry with only the reviewer role scored.
func reviewerPrior(v float64) registry.PriorEntry {
	return registry.PriorEntry{Reviewer: &v}
}

// TestReviewPanelIsEmptyWhenNoReviewerIsSelectable: when no reviewer-row entry
// is usable and the channel default may not run either, the panel has no seat
// and the review parks for a human with the no-reviewer reason.
func TestReviewPanelIsEmptyWhenNoReviewerIsSelectable(t *testing.T) {
	tests := []struct {
		name     string
		reg      *registry.Registry
		excluded map[string]bool
	}{
		{
			name: "no reviewer row and no channel default",
			reg:  registry.NewRegistryFromParts(reviewerCatalog(), registry.Priors{}, nil, nil, ""),
		},
		{
			name:     "every entry and the channel default excluded in the run",
			reg:      reviewerRowRegistry(nil, "rev/alpha"),
			excluded: map[string]bool{"rev/alpha": true, "default/model": true},
		},
		{
			name: "every entry and the channel default blacklisted",
			reg:  reviewerRowRegistry([]string{"rev/alpha", "default/model"}, "rev/alpha"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, tt.reg)
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", State: "in_progress"}, 0)
			o.excluded = maps.Clone(tt.excluded)

			assert.Empty(t, o.reviewPanel(context.Background(), estimateTokens("diff")))

			_, err := o.runSpecialists(context.Background(), false)

			var parked *ReviewParkedError

			require.ErrorAs(t, err, &parked)
			assert.Equal(t, reviewParkedNoReviewer, parked.Reason)
			assert.True(t, parked.NoModel)
		})
	}
}

// TestRefusalSentinelsDifferByPhase pins the deliberate asymmetry a future
// reader will otherwise "fix" into consistency: no coder means there is no work
// (blocked park), no fix model means the code is already written and pushed, so
// a human taking it from review is the right destination.
func TestRefusalSentinelsDifferByPhase(t *testing.T) {
	reg := registry.NewRegistryFromParts(llm.Catalog{}, registry.Priors{}, nil, nil, "")

	t.Run("coder refusal parks the card as blocked", func(t *testing.T) {
		d := execTestDeps(&fakeOps{}, &fakeGit{}, &planLLM{})
		d.Registry = reg
		o := newExecRun(d, nil, 5)

		_, err := o.resolveCoderModel(context.Background(),
			subtaskRef{ID: "SUB-1", Sizing: seedSizing("moderate")}, "prompt")

		var nme *NoModelError

		require.ErrorAs(t, err, &nme)

		var rp *ReviewParkedError

		assert.NotErrorAs(t, err, &rp,
			"there is no work without a coder, so this must not be a review park")
	})

	t.Run("fix refusal parks the card in review", func(t *testing.T) {
		d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reg)
		o := newReviewRun(d, cmclient.TaskContext{}, 0)

		_, err := o.resolveFixModel(context.Background(), fixRequest{FixTier: "moderate"}, 0)

		var rp *ReviewParkedError

		require.ErrorAs(t, err, &rp)

		var nme *NoModelError

		assert.NotErrorAs(t, err, &nme,
			"the code is written and pushed, so a human takes it from review, not from blocked")
	})
}

// TestReviewPinnedPanelRendersRepeatedSeats pins that three copies of one
// pinned model do not read as three independent judgements: the synthesizer
// reads agreement as signal, so the seat count and the distinct-model count
// must stay separable in the card log.
func TestReviewPinnedPanelRendersRepeatedSeats(t *testing.T) {
	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry())
	o := newReviewRun(d, cmclient.TaskContext{ModelReviewer: "pinned/model"}, 0)

	panel := o.reviewPanel(context.Background(), estimateTokens("diff"))
	require.Len(t, panel, reviewPanelSize)
	assert.Equal(t, 1, registry.DistinctModels(panel), "a pin fills every seat with the one model")

	summary := panelSummary(panel)
	assert.Equal(t, reviewPanelSize-1, strings.Count(summary, "repeat"),
		"every seat after the first repeats the pin; summary=%s", summary)
	assert.Contains(t, summary, "pinned", "and the summary says the panel came from an operator pin")
}

// TestPinnedFixModelReportsNoFabricatedShortfall pins that a selection the
// operator made by hand never produces an advisory about a bar it was never
// measured against. The pins this package synthesizes carry no prior, so a
// shortfall line for one would state a number nothing measured.
func TestPinnedFixModelReportsNoFabricatedShortfall(t *testing.T) {
	ops := &fakeOps{}
	client := &planLLM{responses: []llm.Response{stopResp("Applied the fix.", 0.01)}}
	d := reviewTestDeps(t, ops, &fakeGit{}, client, reviewerRegistry())
	o := newReviewRun(d, cmclient.TaskContext{ModelCoder: "pinned/model"}, 0)
	o.fixBarSteps = 1
	o.fixFailReason = "landed no commit"

	_, err := o.runFixModel(context.Background(), "fix it", fixRequest{Round: 2, FixTier: "moderate"})
	require.NoError(t, err)
	assert.Equal(t, []string{"pinned/model"}, client.models)

	for _, l := range ops.logs {
		assert.NotContains(t, l, "prior 0.00",
			"a pin this package synthesizes carries no measured prior, so no line may state one; logs=%v", ops.logs)
		assert.NotContains(t, l, "does not clear",
			"nothing measured this model against a bar, so no line may say it missed one; logs=%v", ops.logs)
		assert.NotContains(t, l, "no model clears",
			"a pinned model was chosen by hand, so no bar was searched; logs=%v", ops.logs)
	}
}

// TestReviewParkedErrorNamesItsCause pins that the sentinel reports the reason
// it was actually constructed with, and that a bare construction still means
// what it always meant.
func TestReviewParkedErrorNamesItsCause(t *testing.T) {
	assert.Equal(t, "review parked: attempts cap exhausted without approval",
		(&ReviewParkedError{}).Error(),
		"a bare construction keeps the meaning every existing site gave it")

	assert.Equal(t, "review parked: no fix model is selectable",
		(&ReviewParkedError{Reason: reviewParkedNoFixModel}).Error())
}

// TestFixModelRefusalNamesItsRealCause covers the one park path whose Error()
// text IS the card line: the cleanup fix pass renders the error verbatim into
// its own log entry, with no accurate line of its own ahead of it. The park
// must carry the no-fix-model reason, never the attempts-cap one, when no
// coder-row entry and no channel default may run.
func TestFixModelRefusalNamesItsRealCause(t *testing.T) {
	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, fixRowRegistry("coder/a", "coder/b"))
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent"}, 0)
	o.excluded = map[string]bool{"coder/a": true, "coder/b": true, "default/model": true}

	committed, _, err := o.runFix(context.Background(), fixRequest{Findings: "- a.go: something", Round: 2, FixTier: "moderate"})
	require.Error(t, err)
	assert.False(t, committed)

	var parked *ReviewParkedError

	require.ErrorAs(t, err, &parked, "the fix refusal still parks the card in review")
	assert.Equal(t, reviewParkedNoFixModel, parked.Reason, "the park carries the true cause")
	assert.True(t, parked.NoModel)
}

// The authoritative pass's fix, the last chance before a park, is floored at
// TierComplex, which buys it at least 1.5x the base turns. Sourcing the fix
// budget from the CARD's budget would silently cut a third of the turns off
// that last-chance fix - and would re-conflate exactly what the two-axis split
// exists to separate.
func TestFixBudgetComesFromTheFixBarNotTheCard(t *testing.T) {
	ops := &fakeOps{}
	o := newReviewRun(reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry()),
		cmclient.TaskContext{Title: "Card"}, 0)
	// A card budget ABOVE every rung these rows expect: sourcing the fix budget
	// from it would show up as 135 on all three, where a card budget at or below
	// the bar's own seed would be re-seeded back to the right answer and hide
	// the mutation entirely.
	o.cardSizing = sizing{Bar: registry.TierModerate, Budget: 3}

	auth := o.fixSizing(fixRequest{Round: 3, Authoritative: true})
	assert.Equal(t, registry.TierComplex, auth.Bar)
	assert.Equal(t, 68, turnBudget(45, auth.Budget), "the authoritative pass keeps its 1.5x")

	hot := o.fixSizing(fixRequest{Round: 1, FixTier: "critical"})
	assert.Equal(t, 90, turnBudget(45, hot.Budget), "a critical fix_tier still buys 2x on a moderate card")

	plain := o.fixSizing(fixRequest{Round: 1})
	assert.Equal(t, registry.TierModerate, plain.Bar, "an empty fix_tier falls back to the card bar")
	assert.Equal(t, 45, turnBudget(45, plain.Budget))
}

// The synthesizer cannot see the card tier, so the critical-severity floor on
// the fix bar is the code's to enforce: a critical finding never resolves below
// the card bar, while a lower fix_tier on a round without one is honored.
func TestFixBarBaseFloorsCriticalFindingsAtTheCardBar(t *testing.T) {
	tests := []struct {
		name string
		card registry.Tier
		req  fixRequest
		want registry.Tier
	}{
		{
			name: "a critical finding lifts a lower fix_tier to the card bar",
			card: registry.TierComplex,
			req:  fixRequest{FixTier: "simple", CriticalFinding: true},
			want: registry.TierComplex,
		},
		{
			name: "a lower fix_tier without a critical finding is honored",
			card: registry.TierComplex,
			req:  fixRequest{FixTier: "simple"},
			want: registry.TierSimple,
		},
		{
			name: "an omitted fix_tier falls back to the card bar",
			card: registry.TierComplex,
			req:  fixRequest{},
			want: registry.TierComplex,
		},
		{
			name: "a critical finding never lowers a higher fix_tier",
			card: registry.TierModerate,
			req:  fixRequest{FixTier: "critical", CriticalFinding: true},
			want: registry.TierCritical,
		},
		{
			name: "a critical finding leaves the authoritative pass on a critical card at critical",
			card: registry.TierCritical,
			req:  fixRequest{FixTier: "simple", Authoritative: true, CriticalFinding: true},
			want: registry.TierCritical,
		},
		{
			name: "the authoritative pass on a simple card starts at complex",
			card: registry.TierSimple,
			req:  fixRequest{FixTier: "simple", Authoritative: true},
			want: registry.TierComplex,
		},
		{
			name: "the authoritative pass on a moderate card starts at complex",
			card: registry.TierModerate,
			req:  fixRequest{FixTier: "simple", Authoritative: true},
			want: registry.TierComplex,
		},
		{
			name: "the authoritative pass on a complex card starts at critical",
			card: registry.TierComplex,
			req:  fixRequest{FixTier: "simple", Authoritative: true},
			want: registry.TierCritical,
		},
		{
			name: "the authoritative pass on a critical card stays at critical",
			card: registry.TierCritical,
			req:  fixRequest{FixTier: "simple", Authoritative: true},
			want: registry.TierCritical,
		},
		{
			name: "a critical finding never lowers the authoritative pass below complex",
			card: registry.TierSimple,
			req:  fixRequest{FixTier: "simple", Authoritative: true, CriticalFinding: true},
			want: registry.TierComplex,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := &run{cardSizing: seedSizing(string(tt.card))}

			assert.Equal(t, tt.want, o.fixBarBase(tt.req))
		})
	}
}

// Every review fix site hands the verdict's critical finding to the fix bar:
// the fix round's sizing observation reports the card bar, not the lower
// fix_tier the synthesizer named.
func TestReviewFixSitesFloorCriticalFindingsAtTheCardBar(t *testing.T) {
	critical := []llm.Response{
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fix_tier":"simple","fixes":[{"file":"a.go","issue":"bug","suggestion":"patch","severity":"critical","basis":"defect"}]}`, 0.02),
	}
	fixed := []llm.Response{stopResp("Fixed.", 0.01)}

	tests := []struct {
		name string
		card string
		// attemptsCap 1 sends round 1 straight to the authoritative pass; 0
		// keeps the deps default.
		attemptsCap int
		// inbox switches the run to HITL; nil runs it autonomously.
		inbox  *fakeInbox
		script []llm.Response
		want   registry.Tier
	}{
		{
			name:   "the autonomous loop",
			card:   "complex",
			script: slices.Concat(critical, fixed, panelApproves()),
			want:   registry.TierComplex,
		},
		{
			name:        "the authoritative pass",
			card:        "critical",
			attemptsCap: 1,
			script:      slices.Concat(critical, fixed, panelApproves()),
			want:        registry.TierCritical,
		},
		{
			name: "the HITL adjust path",
			card: "complex",
			inbox: &fakeInbox{msgs: []harness.UserMessage{
				{Content: "fix the critical bug"},
				{Content: "approve"},
			}},
			script: slices.Concat(critical,
				[]llm.Response{stopResp(`{"verdict":"adjust","feedback":"fix the critical bug"}`, 0.001)},
				fixed, panelApproves(),
				[]llm.Response{stopResp(`{"verdict":"approve","feedback":""}`, 0.001)}),
			want: registry.TierComplex,
		},
		{
			// An empty inbox reports ErrInboxClosed, exactly what a promote frame produces.
			name:   "the HITL path after a mid-run promotion",
			card:   "complex",
			inbox:  &fakeInbox{},
			script: slices.Concat(critical, fixed, panelApproves()),
			want:   registry.TierComplex,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var transcript bytes.Buffer

			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
			d := reviewTestDeps(t, &fakeOps{}, git, &planLLM{responses: tt.script}, reviewerRegistry())
			d.Emit = events.NewEmitter(nil, &transcript)

			if tt.attemptsCap > 0 {
				d.Cfg.ReviewAttemptsCap = tt.attemptsCap
			}

			if tt.inbox != nil {
				d.Human = tt.inbox
				d.Cfg.Interactive = true
			}

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}, 0)
			o.cardSizing = seedSizing(tt.card)

			require.NoError(t, runReview(context.Background(), o))

			var bars []any

			for _, rec := range eventsOfKind(t, &transcript, sizingObservationKind) {
				if rec["solver"] == "fix" {
					bars = append(bars, rec["bar"])
				}
			}

			assert.Equal(t, []any{string(tt.want)}, bars, "the one fix round ran at the card bar")
		})
	}
}

// runFix is SHARED with pr_gates, which runs AFTER approval - so resetting the
// escalation state on an approving verdict made the first Copilot fix round
// re-pick the exact model that had already failed twice, at the un-escalated
// bar. The counters and the fix position must be monotone across an approval.
func TestFixEscalationSurvivesApproval(t *testing.T) {
	ops := &fakeOps{}
	o := newReviewRun(reviewTestDeps(t, ops, &fakeGit{committed: true}, &planLLM{}, fixRowRegistry("coder/a", "coder/b", "coder/c")),
		cmclient.TaskContext{Title: "Card"}, 0)
	o.cardSizing = sizing{Bar: registry.TierModerate, Budget: 0}

	for _, reason := range []string{"produced no change", "left the verify red"} {
		_, _, err := o.runFix(context.Background(), fixRequest{Findings: "- a.go: something", Round: 1})
		require.NoError(t, err)
		o.markFixFailed(context.Background(), reason)
	}

	o.markFixCapped()

	gateReq := fixRequest{Round: 1, Gate: "CI"} // a pr_gates round, after approval
	gate := o.fixSizing(gateReq)
	assert.Equal(t, registry.TierCritical, gate.Bar, "two failed rounds climb two bar rungs")
	assert.Equal(t, maxBudgetStep, gate.Budget,
		"the critical bar re-seeds the budget at the ladder's ceiling, and the capped round has nothing left to widen")
	assert.Equal(t, 2, o.fixPos, "the fix position stays where the failed rounds moved it")

	pick, err := o.resolveFixModel(context.Background(), gateReq, 0)
	require.NoError(t, err)
	assert.Equal(t, "coder/c", pick.Model, "the gate round runs the position the two failed rounds reached")
}

// A failed round climbs the bar, and the round that runs at the CLIMBED bar
// must get the window that bar opens - which is what the pre-split code did,
// since it sized every fix run on the escalated tier. Seeding from the bar the
// round started at instead silently hands the harder bar the base window, on
// the most common escalation path there is: round 1 lands no commit, round 2
// runs climbed.
func TestEscalatedFixRoundKeepsThePreSplitTurnBudget(t *testing.T) {
	tests := []struct {
		cardBar registry.Tier
		wantBar registry.Tier
		// The cap the harness receives against an operator base of 20.
		wantTurns int
	}{
		{registry.TierSimple, registry.TierModerate, 20},
		{registry.TierModerate, registry.TierComplex, 30},
		{registry.TierComplex, registry.TierCritical, 40},
		{registry.TierCritical, registry.TierCritical, 40},
	}

	for _, tt := range tests {
		t.Run(string(tt.cardBar), func(t *testing.T) {
			o := newReviewRun(reviewTestDeps(t, &fakeOps{}, &fakeGit{}, &planLLM{}, reviewerRegistry()),
				cmclient.TaskContext{Title: "Card"}, 0)
			o.cardSizing = sizing{Bar: tt.cardBar, Budget: seedBudgetStep(tt.cardBar)}
			o.markFixFailed(context.Background(), "produced no change")

			got := o.fixSizing(fixRequest{Round: 2})
			assert.Equal(t, tt.wantBar, got.Bar)
			assert.Equal(t, tt.wantTurns, turnBudget(20, got.Budget),
				"the climbed bar must run on the window that bar opens")
		})
	}
}

// A turn cap widens the fix budget WITHOUT blaming the model: it ran out of
// room, it was not shown to be too weak, and re-running it wider is the fix.
func TestFixCapWidensBudgetWithoutBlamingTheModel(t *testing.T) {
	ops := &fakeOps{}
	o := newReviewRun(reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry()),
		cmclient.TaskContext{Title: "Card"}, 0)
	o.cardSizing = sizing{Bar: registry.TierModerate, Budget: 0}

	o.markFixCapped()

	next := o.fixSizing(fixRequest{Round: 2})
	assert.Equal(t, 1, next.Budget)
	assert.Equal(t, registry.TierModerate, next.Bar, "a cap must not raise the bar")
	assert.Zero(t, o.fixBarSteps, "a cap is not charged as a failed round")
}

// The post-approval cleanup pass must not escalate - but as a property of that
// call site, not by LOWERING shared state pr_gates later reads. NoEscalate must
// gate the park guard too, or the cleanup pass silently stops running on every
// card whose earlier rounds failed.
func TestCleanupPassNeitherEscalatesNorLowers(t *testing.T) {
	ops := &fakeOps{}
	o := newReviewRun(reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, reviewerRegistry()),
		cmclient.TaskContext{Title: "Card"}, 0)
	o.cardSizing = sizing{Bar: registry.TierModerate, Budget: 1}
	o.markFixFailed(context.Background(), "produced no change")

	cleanup := o.fixSizing(fixRequest{Round: 3, NoEscalate: true})
	assert.Equal(t, registry.TierModerate, cleanup.Bar, "the cleanup pass runs at the un-escalated bar")
	assert.Equal(t, 0, cleanup.Budget, "and at the un-escalated budget")
	assert.Equal(t, 1, o.fixBarSteps, "but it must not LOWER the counters pr_gates reads later")
}

// NoEscalate gates the exhausted-fixers park as well as the sizing. The
// cleanup pass runs on a card review has ALREADY approved, so a card whose
// earlier rounds failed must still get its pass - while an ordinary round on
// the same state parks.
func TestCleanupPassRunsDespiteExhaustedFixers(t *testing.T) {
	// A pinned fix coder that already failed a round is the one fixer that
	// parks rather than run again.
	newRunWithFailedPin := func(t *testing.T, ops *fakeOps, git *fakeGit) *run {
		t.Helper()

		client := &planLLM{responses: []llm.Response{stopResp("Applied the fix.", 0.01)}}
		d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
		o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", ModelCoder: "pinned/model"}, 0)
		o.markFixFailed(context.Background(), "produced no change")

		return o
	}

	t.Run("an ordinary round parks", func(t *testing.T) {
		o := newRunWithFailedPin(t, &fakeOps{}, &fakeGit{committed: true})

		committed, _, err := o.runFix(context.Background(), fixRequest{Findings: "- a.go: something", Round: 2})
		assert.False(t, committed)

		var parked *ReviewParkedError

		require.ErrorAs(t, err, &parked)
		assert.Equal(t, reviewParkedFixExhausted, parked.Reason)
		assert.True(t, parked.NoModel)
	})

	t.Run("the cleanup pass still runs", func(t *testing.T) {
		git := &fakeGit{committed: true}
		o := newRunWithFailedPin(t, &fakeOps{}, git)

		committed, _, err := o.runFix(context.Background(), fixRequest{Findings: "- a.go: something", Round: 3, NoEscalate: true})
		require.NoError(t, err, "the cleanup pass must not be refused by the exhausted-fixers park")
		assert.True(t, committed)
	})
}

// A capped round widens the next one; it is never evidence that a fixer
// FAILED, so a pinned coder runs again, wider, instead of taking the
// exhausted-fixers park - which would put a cause on the card that nothing
// observed.
func TestCappedRoundDoesNotClaimTheFixersAreExhausted(t *testing.T) {
	client := &planLLM{responses: []llm.Response{stopResp("Applied the fix.", 0.01)}}
	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{committed: true}, client, reviewerRegistry())
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", ModelCoder: "pinned/model"}, 0)
	o.markFixCapped()

	committed, _, err := o.runFix(context.Background(), fixRequest{Findings: "- a.go: something", Round: 2})
	require.NoError(t, err, "a cap is not evidence that any fixer was too weak")
	assert.True(t, committed, "the widened round runs the same model again instead of parking")
	assert.Equal(t, []string{"pinned/model"}, client.models)
}

// TestCleanupPassRunsTheCurrentFixPosition: the post-approval cleanup pass is
// a card fix seat, so it runs the entry at the card's fix position - and it
// never moves the position, not even when it produces no change.
func TestCleanupPassRunsTheCurrentFixPosition(t *testing.T) {
	ops := &fakeOps{}
	client := &planLLM{responses: []llm.Response{stopResp("coder: nothing to change", 0.01)}}
	d := reviewTestDeps(t, ops, &fakeGit{committed: false}, client, fixRowRegistry("coder/a", "coder/b", "coder/c"))
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent"}, 0)

	// A failed round on coder/a moved the position to entry 1.
	o.lastFixIdx = 0
	o.markFixFailed(context.Background(), "produced no change")
	require.Equal(t, 1, o.fixPos)

	saved := ops.bodyFor("CARD-1")
	before := len(ops.bodiesFor("CARD-1"))

	fixes := []fix{{File: "a.go", Issue: "bug", Suggestion: "patch", Severity: "minor"}}
	require.NoError(t, o.cleanupPass(context.Background(), verifyPlan{},
		fixRequest{Findings: "a.go: bug", Round: 3, NoEscalate: true}, "a.go: bug", fixes))

	require.Len(t, client.models, 1, "the cleanup pass ran once; models=%v", client.models)
	assert.Equal(t, "coder/b", client.models[0], "the cleanup pass runs the current fix position")
	assert.Equal(t, 1, o.fixPos, "the cleanup pass never moves the position")
	assert.Empty(t, savedFixMoves(saved, ops.bodiesFor("CARD-1")[before:]), "nor saves one")
	assert.Equal(t, 1, o.fixBarSteps, "nor charges a failed round")
}

// TestFixPositionMovesOnlyOnAFailedRound drives one card fix round and its
// charge on a run built from a parent body that may carry a saved position: a
// failed round moves the fix position one past the coder-row entry that ran,
// clamped to the last entry, and saves it on the parent's marker in one write
// that keeps the other keys; a pin, the channel default, a one-entry row, the
// last entry already and a budget-only cap move and write nothing.
func TestFixPositionMovesOnlyOnAFailedRound(t *testing.T) {
	tests := []struct {
		name      string
		row       []string
		stored    string // the parent marker's fix value; "" for none
		pin       string
		excluded  map[string]bool
		capped    bool
		wantRan   string
		wantPos   int
		wantNext  string
		wantSaved string // the fix value the charge writes; "" for no write
	}{
		{name: "a failed round moves one past the entry that ran", row: []string{"coder/a", "coder/b", "coder/c"}, wantRan: "coder/a", wantPos: 1, wantNext: "coder/b", wantSaved: "1"},
		{name: "a saved position runs its entry and moves on", row: []string{"coder/a", "coder/b", "coder/c"}, stored: "1", wantRan: "coder/b", wantPos: 2, wantNext: "coder/c", wantSaved: "2"},
		{name: "a failed round on the last entry stays there", row: []string{"coder/a", "coder/b"}, stored: "1", wantRan: "coder/b", wantPos: 1, wantNext: "coder/b"},
		{name: "a position past a shortened row runs the last entry and is saved clamped", row: []string{"coder/a", "coder/b"}, stored: "5", wantRan: "coder/b", wantPos: 1, wantNext: "coder/b", wantSaved: "1"},
		{name: "a garbage position reads as the first entry", row: []string{"coder/a", "coder/b", "coder/c"}, stored: "x", wantRan: "coder/a", wantPos: 1, wantNext: "coder/b", wantSaved: "1"},
		{name: "a one-entry row never moves", row: []string{"coder/a"}, wantRan: "coder/a", wantNext: "coder/a"},
		{name: "a pinned coder never moves", row: []string{"coder/a", "coder/b"}, pin: "pinned/model", wantRan: "pinned/model", wantNext: "pinned/model"},
		{
			name: "the channel default never moves", row: []string{"coder/a", "coder/b"},
			excluded: map[string]bool{"coder/a": true, "coder/b": true}, wantRan: "default/model", wantNext: "default/model",
		},
		{name: "a budget-only cap never moves", row: []string{"coder/a", "coder/b"}, capped: true, wantRan: "coder/a", wantNext: "coder/a"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kv := metaKV{"bar": "complex", "budget": "1", "seed": "complex"}
			if tt.stored != "" {
				kv[fixPosKey] = tt.stored
			}

			ops := &fakeOps{}
			client := &planLLM{responses: []llm.Response{stopResp("coder: fixed", 0.01)}}
			d := reviewTestDeps(t, ops, &fakeGit{committed: true}, client, fixRowRegistry(tt.row...))
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: writeMeta("body", kv), ModelCoder: tt.pin}, 0)

			if tt.excluded != nil {
				o.excluded = tt.excluded
			}

			_, _, err := o.runFix(context.Background(), fixRequest{Findings: "- a.go: something", Round: 1})
			require.NoError(t, err)
			require.Equal(t, []string{tt.wantRan}, client.models)

			before := countCalls(ops.recorded(), "UpdateCardBody:CARD-1")

			if tt.capped {
				o.markFixCapped()
			} else {
				o.markFixFailed(context.Background(), "left the verify red")
			}

			assert.Equal(t, tt.wantPos, o.fixPos)

			writes := countCalls(ops.recorded(), "UpdateCardBody:CARD-1") - before
			if tt.wantSaved == "" {
				assert.Zero(t, writes, "nothing is saved")
			} else {
				require.Equal(t, 1, writes, "the move is saved in one write")

				got, _ := readMeta(ops.bodyFor("CARD-1"))
				kv[fixPosKey] = tt.wantSaved
				assert.Equal(t, kv, got, "the write sets fix and keeps every other key")
				assert.Equal(t, "body", stripMeta(ops.bodyFor("CARD-1")))
			}

			next, err := o.resolveFixModel(context.Background(), fixRequest{Round: 2}, 0)
			require.NoError(t, err)
			assert.Equal(t, tt.wantNext, next.Model)
		})
	}
}

// TestAFailedFixRoundSavesTheFixPositionOnTheParent: a review fix round that
// lands nothing moves the card's fix position, and the move is saved on the
// parent's marker in a write that changes nothing else. Every section the run
// records after it keeps the saved position.
func TestAFailedFixRoundSavesTheFixPositionOnTheParent(t *testing.T) {
	ops := &fakeOps{}
	client := &planLLM{responses: slices.Concat(panelRejects("bug"),
		[]llm.Response{stopResp("coder: tried", 0.05)}, panelApproves())}
	d := reviewTestDeps(t, ops, &fakeGit{committed: false}, client, fixRowRegistry("coder/a", "coder/b", "coder/c"))
	initial := writeMeta("body\n\n## Plan\n\nthe plan", metaKV{"bar": "complex", "budget": "1", "seed": "complex"})
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: initial, State: "in_progress"}, 0)

	require.NoError(t, runReview(context.Background(), o))
	require.GreaterOrEqual(t, len(client.models), 5, "models=%v", client.models)
	require.Equal(t, "coder/a", client.models[4])

	bodies := ops.bodiesFor("CARD-1")
	assert.Equal(t, []string{"1"}, savedFixMoves(initial, bodies), "one failed round saves one move")

	at := slices.IndexFunc(bodies, func(b string) bool {
		kv, _ := readMeta(b)

		return kv[fixPosKey] != ""
	})
	require.GreaterOrEqual(t, at, 0)

	prev := initial
	if at > 0 {
		prev = bodies[at-1]
	}

	assert.Equal(t, stripMeta(prev), stripMeta(bodies[at]), "the save changes only the marker")

	require.Greater(t, len(bodies), at+1, "the run records a section after the save")

	final := bodies[len(bodies)-1]
	assert.NotEqual(t, stripMeta(bodies[at]), stripMeta(final))

	kv, _ := readMeta(final)
	assert.Equal(t, metaKV{"bar": "complex", "budget": "1", "seed": "complex", fixPosKey: "1"}, kv)
	assert.Equal(t, extractSection(initial, "Plan"), extractSection(final, "Plan"), "the other sections are kept")
}

// TestAResumedReviewRunsTheSavedFixPosition: a run resumed at review from the
// parent body a failed fix round saved starts at that position - its first fix
// round runs entry 1 - and loading it writes nothing. A rerun reads the
// position and does not move it again.
func TestAResumedReviewRunsTheSavedFixPosition(t *testing.T) {
	row := []string{"coder/a", "coder/b", "coder/c"}

	// The first run's fix lands nothing; its next round parks on CM's
	// review_attempts ceiling.
	capped := fmt.Errorf("increment review attempts: %w", cmclient.ErrReviewAttemptsCapped)
	ops := &fakeOps{incrementErr: capped, incrementErrAfter: 1}
	client := &planLLM{responses: slices.Concat(panelRejects("bug"),
		[]llm.Response{stopResp("coder: tried", 0.05)}, panelRejects("still bug"))}
	d := reviewTestDeps(t, ops, &fakeGit{committed: false}, client, fixRowRegistry(row...))
	initial := writeMeta("body", metaKV{"bar": "moderate", "budget": "0", "seed": "moderate"})
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: initial, State: "in_progress"}, 0)

	var parked *ReviewParkedError

	require.ErrorAs(t, runReview(context.Background(), o), &parked)
	require.Equal(t, "coder/a", client.models[4])

	stored := ops.bodyFor("CARD-1")
	require.Equal(t, []string{"1"}, savedFixMoves(initial, ops.bodiesFor("CARD-1")))

	ops2 := &fakeOps{}
	client2 := &planLLM{responses: slices.Concat(panelRejects("bug"),
		[]llm.Response{stopResp("coder: fixed", 0.05)}, panelApproves())}
	d2 := reviewTestDeps(t, ops2, &fakeGit{committed: true}, client2, fixRowRegistry(row...))
	o2 := newReviewRun(d2, cmclient.TaskContext{Title: "Parent", Description: stored, State: "in_progress", Phase: "review"}, 0)

	assert.Equal(t, 1, o2.fixPos, "the run loads the saved position")
	assert.Zero(t, countCalls(ops2.recorded(), "UpdateCardBody:CARD-1"), "loading the position writes nothing")

	require.NoError(t, runReview(context.Background(), o2))
	require.GreaterOrEqual(t, len(client2.models), 5, "models=%v", client2.models)
	assert.Equal(t, "coder/b", client2.models[4], "the first fix round runs the saved entry")
	assert.Empty(t, savedFixMoves(stored, ops2.bodiesFor("CARD-1")), "a fix that landed moves nothing")

	kv, _ := readMeta(ops2.bodyFor("CARD-1"))
	assert.Equal(t, "1", kv[fixPosKey], "every write of the rerun keeps the saved position")
}

// TestAReplanClearsTheFixPosition: a re-plan starts the card's fix rounds at
// the first coder-row entry again, in the run and on the parent's marker.
func TestAReplanClearsTheFixPosition(t *testing.T) {
	ops := &fakeOps{}
	d := reviewTestDeps(t, ops, &fakeGit{}, &planLLM{}, fixRowRegistry("coder/a", "coder/b", "coder/c"))
	stored := writeMeta("parent body", metaKV{"bar": "complex", "budget": "1", "seed": "complex", fixPosKey: "2"})
	o := newRun(t.Context(), d, cmclient.TaskContext{Title: "Parent", Description: stored, Phase: "plan"})
	require.Equal(t, 2, o.fixPos, "the run loads the saved position")

	require.NoError(t, o.createSubtasks(context.Background(), plan{
		CardTier: "moderate",
		Subtasks: []planSubtask{{Title: "A", Description: "do a", Tier: "moderate"}},
	}))

	assert.Zero(t, o.fixPos)

	kv, _ := readMeta(ops.bodyFor("CARD-1"))
	assert.NotContains(t, kv, fixPosKey, "the re-planned parent marker carries no fix position")

	pick, err := o.resolveFixModel(context.Background(), fixRequest{Round: 1}, 0)
	require.NoError(t, err)
	assert.Equal(t, "coder/a", pick.Model, "the next fix round runs the first entry")

	resumed := newRun(t.Context(), d, cmclient.TaskContext{Title: "Parent", Description: ops.bodyFor("CARD-1"), Phase: "review"})
	assert.Zero(t, resumed.fixPos, "a later run reads the cleared position")
}

// TestHITLFixRoundsNeverMoveTheFixPosition: in HITL mode the human decides, so
// a fix round followed by a red verify is not charged as a failed round, and
// the next fix runs the same coder-row entry.
func TestHITLFixRoundsNeverMoveTheFixPosition(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{
		// Round 1: specialists + synthesis reject, the human adjusts, the fix runs.
		stopResp("Correctness: bug", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"fix it","fixes":[{"file":"delta.go","issue":"nil deref","suggestion":"guard the pointer"}]}`, 0.02),
		stopResp(`{"verdict":"adjust","feedback":"please address these"}`, 0.001),
		stopResp("coder: fixed round 1", 0.05),
		// Round 2: the verify gate is red, the human adjusts, the fix runs.
		stopResp(`{"verdict":"adjust","feedback":"fix the build"}`, 0.001),
		stopResp("coder: fixed the verify failure", 0.05),
		// Round 3: the human approves.
		stopResp("Correctness: fine", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
		stopResp(`{"verdict":"approve","feedback":""}`, 0.001),
	}}
	d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())
	d.Cfg.Interactive = true
	d.Human = &fakeInbox{msgs: []harness.UserMessage{
		{Content: "please look again"}, {Content: "fix the build"}, {Content: "approved, ship it"},
	}}

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o))

	var fixers []string

	for _, m := range client.models {
		if strings.HasPrefix(m, "coder/") {
			fixers = append(fixers, m)
		}
	}

	assert.Equal(t, []string{"coder/alpha", "coder/alpha"}, fixers, "both HITL fix rounds run the first entry")
	assert.Zero(t, o.fixPos)
	assert.Empty(t, savedFixMoves("body", ops.bodiesFor("CARD-1")), "nothing is saved on the parent")
	assert.Zero(t, o.fixBarSteps, "no HITL round is charged as a failed fix")
}

// A capped round's partial edits are the only evidence it produced - leaving
// them uncommitted makes the caller's retry unsound.
func TestCappedFixRoundCommitsItsWork(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true}
	// Burn the whole (small) budget so the harness returns max_turns. A base of
	// 8 keeps the fixture clear of wrapUpTurns, so the nudge cannot become the
	// captured last user message and turn this into a test about the nudge.
	client := &planLLM{responses: burnResps(8)}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = 8

	o := newReviewRun(d, cmclient.TaskContext{Title: "Card"}, 0)
	o.cardSizing = sizing{Bar: registry.TierModerate, Budget: 0}

	committed, _, err := o.runFix(context.Background(), fixRequest{Findings: "- a.go: something", Round: 1})

	var mte *MaxTurnsError

	require.ErrorAs(t, err, &mte, "the cap must still reach the caller")
	assert.True(t, committed, "a capped fix's partial edits are the only evidence it produced")
	assert.Contains(t, git.pushBranches, "cm/card-1",
		"an uncommitted, unpushed capped fix makes the caller's retry unsound")
}

// --- read-only roots on the review panel ----------------------------------

// readProbeLLM drives every review specialist to read one path and records the
// tool result it got back; the synthesizer gets a clean approval. It routes on
// message shape, not a call counter, because SpawnSubagents runs the three
// specialists concurrently.
type readProbeLLM struct {
	mu          sync.Mutex
	path        string
	toolResults []string
}

func (c *readProbeLLM) Send(_ context.Context, req llm.Request) (llm.Response, error) {
	return c.next(req)
}

func (c *readProbeLLM) SendStream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	return c.next(req)
}

func (c *readProbeLLM) next(req llm.Request) (llm.Response, error) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
		c.mu.Lock()
		c.toolResults = append(c.toolResults, req.Messages[n-1].Content)
		c.mu.Unlock()

		return llm.Response{Content: "no findings", FinishReason: "stop"}, nil
	}

	specialist := false

	for _, m := range req.Messages {
		if strings.Contains(m.Content, "You are a code-review specialist") {
			specialist = true

			break
		}
	}

	if !specialist {
		return llm.Response{Content: `{"approved":true,"summary":"clean","fixes":[]}`, FinishReason: "stop"}, nil
	}

	args, _ := json.Marshal(map[string]string{"path": c.path})

	return llm.Response{
		ToolCalls: []llm.ToolCall{{
			ID:       "probe-1",
			Type:     "function",
			Function: llm.FunctionCall{Name: "read", Arguments: string(args)},
		}},
		FinishReason: "tool_calls",
	}, nil
}

// TestReviewSubagentReadToolsCarryExtraRoots drives the whole chain the review
// panel depends on: Deps.ReadRoots reaches SubagentOpts.ExtraReadOnlyTools, and
// tools.NewRegistry's last-registration-wins means the widened read replaces the
// workspace-confined one SpawnSubagents registers first.
func TestReviewSubagentReadToolsCarryExtraRoots(t *testing.T) {
	dep := t.TempDir()
	depFile := filepath.Join(dep, "api.go")
	require.NoError(t, os.WriteFile(depFile, []byte("package dep // WIDGET\n"), 0o600))

	tests := []struct {
		name  string
		roots []string
		want  string
	}{
		{"a declared root resolves", []string{dep}, "WIDGET"},
		{"no declaration keeps the confinement", nil, "tool error"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &readProbeLLM{path: depFile}
			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, client, reviewerRegistry())
			d.ReadRoots = tc.roots

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
			require.NoError(t, runReview(context.Background(), o))

			client.mu.Lock()
			defer client.mu.Unlock()

			require.Len(t, client.toolResults, 3, "each of the three specialists must have probed once")

			for i, got := range client.toolResults {
				assert.Contains(t, got, tc.want, "specialist %d tool result: %q", i, got)
			}
		})
	}
}

// TestReviewSubagentToolsKeepTheSkillTool: widening the panel's read tools must
// not cost it the skill tool - both ride the same ExtraReadOnlyTools slice.
func TestReviewSubagentToolsKeepTheSkillTool(t *testing.T) {
	t.Parallel()

	skillsDir := filepath.Join(t.TempDir(), "skills")
	require.NoError(t, os.MkdirAll(filepath.Join(skillsDir, "go-development"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillsDir, "go-development", "SKILL.md"),
		[]byte("---\nname: go-development\ndescription: Use for Go.\n---\nbody"), 0o644))

	skill, ok := tools.NewSkillTool(skillsDir, nil, false, nil)
	require.True(t, ok)

	ws := t.TempDir()
	dep := t.TempDir()

	var names []string
	for _, tl := range reviewSubagentTools("", ws, []string{dep}, skill, nil) {
		names = append(names, tl.Name())
	}

	assert.Subset(t, names, []string{"skill", "read", "grep", "glob"})

	// No declaration: the panel gets exactly what it got without a declaration, the skill tool alone.
	names = nil
	for _, tl := range reviewSubagentTools("", ws, nil, skill, nil) {
		names = append(names, tl.Name())
	}

	assert.Equal(t, []string{"skill"}, names)
	assert.Empty(t, reviewSubagentTools("", ws, nil, nil, nil))
}

// TestReviewSubagentToolsLogsTheDeclarationOutcome: the panel's widened tools
// go through the same sanitizeReadRoots gate as the worker's - a declared
// root the harness drops must not vanish silently here either. cardID must
// reach the line too: it is the same identity the worker's construction
// sites log with, and the dedup key depends on it matching.
func TestReviewSubagentToolsLogsTheDeclarationOutcome(t *testing.T) {
	buf := captureReadRootsLog(t)
	l := NewReadRootsLog()

	ws := t.TempDir()
	present := t.TempDir()
	absent := filepath.Join(t.TempDir(), "never-created")

	reviewSubagentTools("CMX-001", ws, []string{present, absent}, nil, l)

	logged := buf.String()
	assert.Contains(t, logged, "CMX-001", "the panel's line must carry the card id, same as the worker's")
	assert.Contains(t, logged, present, "the surviving root must be logged as effective")
	assert.Contains(t, logged, absent, "the dropped root must be named")
	assert.Contains(t, logged, string(tools.DropReasonNonexistent), "the drop reason must be named")

	// No declaration: nothing to log, matching the early-return that also
	// skips building the widened tools.
	buf.Reset()
	reviewSubagentTools("CMX-001", ws, nil, nil, l)
	assert.Empty(t, buf.String())
}

// TestReviewSubagentToolsDedupesAgainstTheWorkersLine: writeToolsFor and
// readOnlyToolsWithRoots log the same (cardID, workspace, roots)
// declaration's outcome through the run's shared tracker (Deps.ReadRootsLog)
// before the review phase ever runs. If the panel logged with a different
// identity (e.g. no card id) it would never collapse with that earlier line,
// silently defeating the shared tracker at the one seam it exists for.
func TestReviewSubagentToolsDedupesAgainstTheWorkersLine(t *testing.T) {
	buf := captureReadRootsLog(t)
	l := NewReadRootsLog()

	ws := t.TempDir()
	present := t.TempDir()

	// Simulates the worker-path line already logged through the same tracker
	// earlier in the run, for the identical declaration the panel widens with.
	readTool := tools.NewReadTool(ws).WithReadRoots([]string{present})
	l.Log("CMX-001", ws, readTool.ReadRoots())
	require.NotEmpty(t, buf.String(), "the simulated worker-path line must log")

	buf.Reset()
	reviewSubagentTools("CMX-001", ws, []string{present}, nil, l)
	assert.Empty(t, buf.String(),
		"the panel must not re-log an outcome the worker already reported through the same tracker")
}

// TestExtraReadOnlyToolsOverrideConfinedDefaults pins the harness mechanism the
// panel wiring rides on, mirroring how SpawnSubagents builds its child registry:
// a duplicate name keeps the LAST registration.
func TestExtraReadOnlyToolsOverrideConfinedDefaults(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	dep := t.TempDir()
	depFile := filepath.Join(dep, "api.go")
	require.NoError(t, os.WriteFile(depFile, []byte("package dep // WIDGET\n"), 0o600))

	reg := tools.NewRegistry(append(tools.ReadOnlyTools(ws), reviewSubagentTools("", ws, []string{dep}, nil, nil)...)...)

	read, ok := reg.Get("read")
	require.True(t, ok)

	res, err := read.Execute(context.Background(), map[string]any{"path": depFile})
	require.NoError(t, err, "the widened read must win over the confined default")
	assert.Contains(t, res.Text, "WIDGET")
}

// TestReadRootsReachTheSpecialistPrompt: the review panel reads through the same
// widened tools, so it needs the same declaration in its prompt.
func TestReadRootsReachTheSpecialistPrompt(t *testing.T) {
	tests := []struct {
		name  string
		roots []string
	}{
		{"declared roots are named", []string{"/declared/dep-source", "/declared/other"}},
		{"no declaration leaves the prompt alone", nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &planLLM{responses: []llm.Response{
				stopResp("Correctness: fine", 0.01),
				stopResp("Design: fine", 0.01),
				stopResp("Security: fine", 0.01),
				stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
			}}

			d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, client, reviewerRegistry())
			d.ReadRoots = tc.roots

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
			require.NoError(t, runReview(context.Background(), o))

			client.mu.Lock()
			defer client.mu.Unlock()

			var specialists []string

			for _, task := range client.tasks {
				if strings.Contains(task, "code-review specialist") {
					specialists = append(specialists, task)
				}
			}

			require.Len(t, specialists, 3)

			for i, task := range specialists {
				for _, r := range tc.roots {
					assert.Contains(t, task, r, "specialist %d must be told about %s", i, r)
				}

				if len(tc.roots) == 0 {
					assert.NotContains(t, task, "outside the workspace",
						"specialist %d must carry no roots line when nothing is declared", i)
				}
			}
		})
	}
}

// A capped review fix round must not park the whole run. The review loop is the
// one place a turn-cap correction is free: the round is already counted against
// attemptsCap, so the loop stays bounded and the next round simply runs wider.
//
// Response script: round 1's panel and synthesis (four one-turn calls) revise;
// the round-1 fix coder then burns the whole 5-turn budget and returns
// max_turns; round 2's panel and synthesis approve. The panel and synthesis
// calls all finish on their first turn, so the small MaxTurns caps only the fix
// coder.
func TestCappedReviewFixRoundRetriesWiderInsteadOfParking(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

	responses := []llm.Response{
		stopResp("Correctness: broken", 0.01),
		stopResp("Design: broken", 0.01),
		stopResp("Security: fine", 0.01),
		stopResp(`{"approved":false,"summary":"needs work","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix","severity":"major"}]}`, 0.02),
	}
	responses = append(responses, burnResps(5)...)
	responses = append(responses,
		stopResp("Correctness: fine", 0.01),
		stopResp("Design: fine", 0.01),
		stopResp("Security: fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	)

	d := reviewTestDeps(t, ops, git, &planLLM{responses: responses}, reviewerRegistry())
	d.Cfg.MaxTurns = 5

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

	require.NoError(t, runReview(context.Background(), o),
		"a capped fix round must not park the whole run")

	assert.Equal(t, 1, o.fixBudgetSteps, "the cap widened the next round by one rung")
	assert.Zero(t, o.fixBarSteps, "the retried round approved, so nothing climbed the bar")
	assert.GreaterOrEqual(t, indexOfPrefix(git.recorded(), "CommitFixup:"), 0,
		"the capped round's partial work is still committed; git=%v", git.recorded())
}

// A review fix round can spend its entire turn window and still return no
// error at all: the harness's grace turn grants one terminal-only call after
// the cap, and a coder that lands `finish` there completes cleanly. That is
// the same "ran out of room" evidence as a hard MaxTurnsError - it charges
// the budget axis exactly like the capped-arm sibling above - and when the
// round behind it also leaves the verify red, that red charges the bar axis
// too, through the same fixCappedPending deferral the hard cap uses: the
// next fix both climbs the bar and runs wider, on the next coder-row entry. A
// grace landing whose next gate comes back green stays widen-only: the round
// was making progress and proved it, so no bar step and no move. The registry
// needs a two-entry coder row because the red-gate row moves the fix position
// past the capped fixer (see escalationRegistry).
//
// Response script, red-gate row: round 1's panel and synthesis (four one-turn
// calls) reject; the round-1 fix coder then burns its whole 5-turn budget and
// lands `finish` on the harness's terminal-only grace call, so Turns comes
// back equal to MaxTurns with no error. Round 2's verify gate is red, so it
// skips the panel entirely and goes straight to a fix that lands cleanly;
// round 3's panel approves. Green-gate row: round 2's gate passes and its
// panel approves, ending the run there.
func TestGraceLandedFixRoundChargesBudgetAndRedVerifyEscalatesBar(t *testing.T) {
	panel := []llm.Response{
		stopResp("Correctness: broken", 0.01),
		stopResp("Design: ok", 0.01),
		stopResp("Security: ok", 0.01),
		stopResp(`{"approved":false,"summary":"needs work","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix","severity":"major"}]}`, 0.02),
	}

	graceLanding := append(burnResps(5), finishResp("fix: grace landing", 0.01))

	tests := []struct {
		name      string
		redGateOn int // 1-based gate run whose verify is red; 0 = never red
		script    []llm.Response
	}{
		{
			name:      "red verify behind the grace landing escalates the bar",
			redGateOn: 2,
			script: slices.Concat(panel, graceLanding,
				[]llm.Response{stopResp("coder: fixed it this time", 0.05)},
				panelApproves()),
		},
		{
			name:   "green gate behind the grace landing stays widen-only",
			script: slices.Concat(panel, graceLanding, panelApproves()),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
			client := &planLLM{responses: tt.script}

			d := reviewTestDeps(t, ops, git, client, escalationRegistry())
			d.Cfg.MaxTurns = 5
			// The grace call only lands when the registry has a terminal tool to offer.
			d.WriteTools = testWriteTools()

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			gateRuns := 0
			redOn := tt.redGateOn
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				gateRuns++
				if redOn != 0 && gateRuns == redOn {
					return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
				}

				return verifyexec.Outcome{ExitCode: 0}
			}

			require.NoError(t, runReview(context.Background(), o),
				"a grace-landed cap must not park the run any more than a hard one does")

			assert.Equal(t, 1, o.fixBudgetSteps, "the grace landing widened the next round by one rung")

			if tt.redGateOn != 0 {
				assert.Equal(t, 1, o.fixBarSteps, "the red verify behind the grace landing is quality evidence on top of the volume evidence")
				require.GreaterOrEqual(t, len(client.models), 6, "models=%v", client.models)
				assert.Equal(t, []string{"alpha/coder", "beta/coder"}, []string{client.models[4], client.models[len(client.models)-5]},
					"the round after the red verify runs past the fixer of the grace-landed round; models=%v", client.models)
				assert.Equal(t, 1, o.fixPos, "the red verify moved the fix position")

				next := o.fixSizing(fixRequest{Round: 3})
				assert.Equal(t, registry.TierComplex, next.Bar, "one bar step above the moderate card bar")
				assert.Equal(t, 2, next.Budget, "the bar reseed plus one cap step: two rungs above the base window")
				assert.Equal(t, 3, gateRuns, "every scripted round's gate ran")
			} else {
				assert.Zero(t, o.fixBarSteps, "the gate came back green, so the cap stays widen-only")
				assert.Zero(t, o.fixPos, "a budget-only cap never moves the fix position")
				next := o.fixSizing(fixRequest{Round: 2})
				assert.Equal(t, registry.TierModerate, next.Bar, "no bar step, so the bar is unchanged")
				assert.Equal(t, 1, next.Budget, "the cap step alone, on top of the base window")
				assert.Equal(t, 2, gateRuns, "every scripted round's gate ran")
			}
		})
	}
}

// A grace-landed round whose bar was ALREADY at the top rung (critical, so
// seedBudgetStep seeds the budget at maxBudgetStep before a single cap has
// landed) must not fire the grace-landing charge at all: fixBudgetSteps is
// the wrong key, because it stays zero on a card that opened at the ceiling.
// Keyed on the round's actual width (o.fixSizing(req).Budget) instead - the
// same key the sibling MaxTurnsError arm above already uses - the block sees
// the width is already clamped and stays out of the way, so fixRan survives
// into round 2 and that round's red verify charges the bar axis exactly like
// any other quality failure, not the budget axis a no-op cap would have
// claimed.
//
// A real bar charge moves the card's fix position, so this test needs a
// two-entry coder row - reviewerRegistry has no coder row, so its fixer is the
// channel default, and round 2 would resolve the fixer that failed and park
// for an unrelated reason.
func criticalCoderEscalationRegistry() *registry.Registry {
	return reviewerRegistry().WithRow(registry.RoleCoder, modelRow("rev/alpha", "default/model"))
}

func TestGraceLandedFixRoundAtTopRungDoesNotChargeBudgetAgain(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}

	responses := slices.Concat(
		[]llm.Response{
			stopResp("Correctness: broken", 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(`{"approved":false,"summary":"needs work","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix","severity":"major"}]}`, 0.02),
		},
		// The critical bar seeds the budget at maxBudgetStep (2 = a 2.0x
		// ladder factor), so exhausting a base-5 window at this tier takes
		// 10 turns, not 5 - the grace landing has to spend the WIDENED
		// window to be exhausted evidence at this bar.
		append(burnResps(10), finishResp("fix: grace landing", 0.01)),
		[]llm.Response{stopResp("coder: fixed it this time", 0.05)},
		[]llm.Response{
			stopResp("Correctness: fine", 0.01),
			stopResp("Design: fine", 0.01),
			stopResp("Security: fine", 0.01),
			stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
		},
	)

	d := reviewTestDeps(t, ops, git, &planLLM{responses: responses}, criticalCoderEscalationRegistry())
	d.Cfg.MaxTurns = 5
	// The grace call only lands when the registry has a terminal tool to offer.
	d.WriteTools = testWriteTools()

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
	// A card whose bar already opened at critical seeds the budget at
	// maxBudgetStep with zero fixBudgetSteps spent - the case the counter key
	// cannot see.
	o.cardSizing = sizing{Bar: registry.TierCritical, Budget: seedBudgetStep(registry.TierCritical)}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o),
		"a grace-landed round already at the ceiling must not park the run")

	assert.Zero(t, o.fixBudgetSteps, "already at the top rung - there is no wider to charge")
	assert.Equal(t, 1, o.fixBarSteps, "round 2's red verify is a real quality failure and must charge the bar")
	assert.Equal(t, 3, gateRuns, "every scripted round's gate ran")
}

// A capped review fix round that committed NOTHING must not retry wider: HEAD
// is unchanged, so a second panel would critique the exact diff round 1
// already reviewed - a full extra 3-reviewer panel bought for no new evidence.
// The CI gate's capped arm already requires a push before retrying (see
// gates.go's ciFixRound); this is the same rule ported to the review loop.
//
// Response script: round 1's panel and synthesis (four one-turn calls) revise;
// the round-1 fix coder then burns the whole 5-turn budget and returns
// max_turns, landing no commit. Only five responses beyond round 1 are
// scripted - a retried round 2 would run out of scripted panel responses and
// either hang the assertions on stale content or misreport findings, so
// exhausting the script is itself evidence the retry did not happen.
func TestCappedReviewFixRoundWithNoCommitParksInsteadOfRetrying(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: false}

	responses := []llm.Response{
		stopResp("Correctness: broken", 0.01),
		stopResp("Design: broken", 0.01),
		stopResp("Security: fine", 0.01),
		stopResp(`{"approved":false,"summary":"needs work","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix","severity":"major"}]}`, 0.02),
	}
	responses = append(responses, burnResps(5)...)

	client := &planLLM{responses: responses}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.Cfg.MaxTurns = 5

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

	err := runReview(context.Background(), o)

	var mte *MaxTurnsError
	require.ErrorAs(t, err, &mte, "a capped round that committed nothing must park, never retry")

	client.mu.Lock()
	specialists := 0

	for _, task := range client.tasks {
		if strings.Contains(task, "code-review specialist") {
			specialists++
		}
	}

	client.mu.Unlock()

	assert.Equal(t, 3, specialists, "no second panel - the capped, uncommitted round bought no new evidence")
	assert.Zero(t, o.fixBudgetSteps, "nothing widened; the round never retried")
	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "Push:"), "an uncommitted round has nothing to push")
}

// cappedFixRows are the two outcomes every review fix site distinguishes when
// its fix hits the turn cap: a round that committed pushed work no panel has
// judged and earns the next review; a round that committed nothing has nothing
// new to review and stops on the cap.
var cappedFixRows = []struct {
	name      string
	committed bool
}{
	{name: "a committed capped fix is reviewed again", committed: true},
	{name: "an uncommitted capped fix stops on the cap", committed: false},
}

// The authoritative pass's fix: a committed capped fix goes to the
// strong re-review, which approves or parks on its own verdict.
func TestAuthoritativeCappedFixIsReReviewedWhenItCommitted(t *testing.T) {
	for _, tt := range cappedFixRows {
		t.Run(tt.name, func(t *testing.T) {
			git := &fakeGit{committed: tt.committed, lastCommitTarget: "abc123"}
			client := &planLLM{}

			d := reviewTestDeps(t, &fakeOps{}, git, client, reviewerRegistry())
			d.Cfg.MaxTurns = 5
			// Cap 1 sends round 1 straight to the authoritative pass.
			d.Cfg.ReviewAttemptsCap = 1

			strongTurns := turnBudget(d.Cfg.MaxTurns, seedBudgetStep(registry.TierComplex))

			client.responses = slices.Concat(panelRejects("bug"), burnResps(strongTurns))
			if tt.committed {
				client.responses = append(client.responses, panelApproves()...)
			}

			scripted := len(client.responses)

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

			err := runReview(context.Background(), o)

			assert.Len(t, client.models, scripted, "every scripted call ran and nothing past them; models=%v", client.models)

			if !tt.committed {
				var mte *MaxTurnsError

				require.ErrorAs(t, err, &mte)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, "clean", o.reviewSummary, "the strong re-review's verdict decides the pass")
		})
	}
}

// The HITL adjust path: a committed capped fix goes back to the human with a
// fresh review round instead of ending the session as a failed run.
func TestRunReviewHITLCappedAdjustFixReturnsToTheHuman(t *testing.T) {
	for _, tt := range cappedFixRows {
		t.Run(tt.name, func(t *testing.T) {
			git := &fakeGit{committed: tt.committed, lastCommitTarget: "abc123"}
			inbox := &fakeInbox{msgs: []harness.UserMessage{
				{Content: "tighten error handling in a.go"},
				{Content: "approve"},
			}}
			client := &planLLM{}

			d := hitlReviewDeps(&fakeOps{}, git, inbox, client)
			d.Cfg.MaxTurns = 5

			o := newRun(t.Context(), d, cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
			isolateVerify(o)

			fixTurns := turnBudget(d.Cfg.MaxTurns, o.fixSizing(fixRequest{Round: 1}).Budget)

			client.responses = slices.Concat(panelRejects("bug"),
				[]llm.Response{stopResp(`{"verdict":"adjust","feedback":"tighten error handling in a.go"}`, 0.001)},
				burnResps(fixTurns))
			if tt.committed {
				client.responses = slices.Concat(client.responses, panelApproves(),
					[]llm.Response{stopResp(`{"verdict":"approve","feedback":""}`, 0.001)})
			}

			scripted := len(client.responses)

			err := runReview(context.Background(), o)

			assert.Len(t, client.models, scripted, "every scripted call ran and nothing past them; models=%v", client.models)

			if !tt.committed {
				var mte *MaxTurnsError

				require.ErrorAs(t, err, &mte)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, "clean", o.reviewSummary, "the human approved the round that reviewed the capped fix")
		})
	}
}

// The HITL path after a mid-run promotion: a committed capped fix hands over to
// the autonomous loop, whose next round reviews it.
func TestRunReviewHITLPromotedCappedFixContinuesAutonomously(t *testing.T) {
	for _, tt := range cappedFixRows {
		t.Run(tt.name, func(t *testing.T) {
			git := &fakeGit{committed: tt.committed, lastCommitTarget: "abc123"}
			// An empty inbox reports ErrInboxClosed, exactly what a promote frame produces.
			client := &planLLM{}

			d := hitlReviewDeps(&fakeOps{}, git, &fakeInbox{}, client)
			d.Cfg.MaxTurns = 5

			o := newRun(t.Context(), d, cmclient.TaskContext{Title: "T", Description: "b", State: "review"})
			isolateVerify(o)

			fixTurns := turnBudget(d.Cfg.MaxTurns, o.fixSizing(fixRequest{Round: 1}).Budget)

			client.responses = slices.Concat(panelRejects("bug"), burnResps(fixTurns))
			if tt.committed {
				client.responses = append(client.responses, panelApproves()...)
			}

			scripted := len(client.responses)

			err := runReview(context.Background(), o)

			assert.Len(t, client.models, scripted, "every scripted call ran and nothing past them; models=%v", client.models)

			if !tt.committed {
				var mte *MaxTurnsError

				require.ErrorAs(t, err, &mte)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, "clean", o.reviewSummary, "the delegated round's approval decides the review")
		})
	}
}

// A turn cap widens the budget and says nothing about the fixer's quality, so
// the round after a cap must not be reported to the operator as an escalation -
// and a cap that follows a genuine quality failure must not overwrite the
// reason that failure gave the escalation. Sharing one reason string between
// the two corrections told the operator that a turn cap had bought a stronger
// model.
func TestFixRoundReportsTheCorrectionItActuallyMade(t *testing.T) {
	tests := []struct {
		name string
		mark func(o *run)
		// The two corrections keep separate fields, so a cap can never
		// overwrite the quality reason an earlier failure earned.
		wantCapReason  string
		wantFailReason string
	}{
		{
			name:           "capped only",
			mark:           func(o *run) { o.markFixCapped() },
			wantCapReason:  "hit its turn cap",
			wantFailReason: "",
		},
		{
			name: "escalated then capped",
			mark: func(o *run) {
				o.markFixFailed(context.Background(), "produced no change")
				o.markFixCapped()
			},
			wantCapReason:  "hit its turn cap",
			wantFailReason: "produced no change",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newReviewRun(reviewTestDeps(t, &fakeOps{}, &fakeGit{committed: true},
				&planLLM{}, reviewerRegistry()),
				cmclient.TaskContext{Title: "Card"}, 0)

			tt.mark(o)

			assert.Equal(t, tt.wantCapReason, o.fixCapReason)

			if tt.wantFailReason == "" {
				assert.Empty(t, o.fixFailReason, "a cap says nothing about the fixer's quality")
			} else {
				assert.Equal(t, tt.wantFailReason, o.fixFailReason)
			}
		})
	}
}

// One fix round produces one outcome and is charged for it exactly once. The
// carrier is fixRan, which is true only when the IMMEDIATELY PRECEDING round
// both ran and committed, so a round the next iteration finds behind a red
// verify is one that has not already been judged.
//
// Three shapes, all of which charged twice or on the wrong axis at some point:
//
//   - A round truncated at its turn cap is the likeliest of all to leave the
//     verify red - it ran out of turns mid-work, and runFix committed the
//     partial result. The cap alone is volume evidence and stays off the bar
//     axis, but that red verify charges the bar too, once, in the NEXT
//     iteration: the round had a full budget, spent it, and the tree is still
//     broken.
//   - The flag is per-round, not per-run, so omitting the write on the cap path
//     covers only a FIRST-round cap; once an earlier round has completed, the
//     cap must actively clear it. The cap-with-red-verify charge is keyed the
//     same way: only the round the gate immediately follows pays for it.
//   - A round that committed nothing is charged on the spot. Its HEAD is
//     unchanged, so the next round's verify is the same subprocess against the
//     same tree and carries no new information - charging that too would jump
//     the bar two rungs on the evidence of one round.
//
// The third row pins the coder, so its one charge reaches the exhausted-fixers
// park for real.
func TestOneFixRoundOutcomeIsChargedOnce(t *testing.T) {
	panelRejects := func() []llm.Response {
		return []llm.Response{
			stopResp("Correctness: broken", 0.01),
			stopResp("Design: ok", 0.01),
			stopResp("Security: ok", 0.01),
			stopResp(`{"approved":false,"summary":"needs work","fixes":[{"file":"a.go","issue":"bug","suggestion":"fix","severity":"major"}]}`, 0.02),
		}
	}
	panelApproves := func() []llm.Response {
		return []llm.Response{
			stopResp("Correctness: fine", 0.01),
			stopResp("Design: fine", 0.01),
			stopResp("Security: fine", 0.01),
			stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
		}
	}
	// A red gate short-circuits the panel entirely, so a red round's only model
	// call is its own fix coder's.
	fixCompletes := stopResp("coder: fixed it this time", 0.05)

	tests := []struct {
		name string
		// script is the model conversation; redGate is the gate run that fails;
		// wantGates is how many rounds ran before the loop ended.
		script    []llm.Response
		redGate   int
		wantGates int
		// committed is what every fixup in the row lands. pin pins the coder;
		// wantParked marks the row that ends on the exhausted-fixers park
		// instead of an approval.
		committed  bool
		pin        string
		wantParked bool
		wantBar    int
		wantBudget int
		wantPos    int
	}{
		{
			name: "the cap is the first fix round",
			// pass/reject/cap, red/fix, pass/approve. The capped round's red
			// verify now charges BOTH axes: a full budget spent and a broken
			// tree left behind is quality evidence on top of volume evidence.
			script: slices.Concat(panelRejects(), burnResps(5),
				[]llm.Response{fixCompletes}, panelApproves()),
			redGate:    2,
			wantGates:  3,
			committed:  true,
			wantBar:    1,
			wantBudget: 1,
			wantPos:    1,
		},
		{
			name: "a completed fix round precedes the cap",
			// pass/reject/fix, pass/reject/cap, red/fix, pass/approve. The first
			// round completing is what leaves the per-round flag set going into
			// the cap.
			script: slices.Concat(panelRejects(), []llm.Response{fixCompletes},
				panelRejects(), burnResps(5),
				[]llm.Response{fixCompletes}, panelApproves()),
			redGate:    3,
			wantGates:  4,
			committed:  true,
			wantBar:    1,
			wantBudget: 1,
			wantPos:    1,
		},
		{
			name: "the round before the red verify committed nothing",
			// pass/reject/no-op fix, red. The no-op is charged on the spot, so
			// the red verify behind it adds nothing; round 2's pinned coder
			// already failed, so it parks, which is where the run ends.
			script:     slices.Concat(panelRejects(), []llm.Response{fixCompletes}),
			redGate:    2,
			wantGates:  2,
			committed:  false,
			pin:        "alpha/coder",
			wantParked: true,
			wantBar:    1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: tt.committed, lastCommitTarget: "abc123"}

			d := reviewTestDeps(t, ops, git, &planLLM{responses: tt.script}, escalationRegistry())
			d.Cfg.MaxTurns = 5

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ModelCoder: tt.pin}, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			gateRuns := 0
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				gateRuns++
				if gateRuns == tt.redGate {
					return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
				}

				return verifyexec.Outcome{ExitCode: 0}
			}

			err := runReview(context.Background(), o)

			// Asserted first: a double charge derails the run in ways that would
			// otherwise mask the count this test exists for.
			assert.Equal(t, tt.wantBar, o.fixBarSteps, "one round, one charge on the bar axis")
			assert.Equal(t, tt.wantBudget, o.fixBudgetSteps, "one round, one charge on the budget axis")
			assert.Equal(t, tt.wantPos, o.fixPos, "one charge moves an unpinned fixer once")

			if tt.wantParked {
				var parked *ReviewParkedError
				require.ErrorAs(t, err, &parked, "the row ends on the exhausted-fixers park")
				assert.Equal(t, reviewParkedFixExhausted, parked.Reason)
			} else {
				require.NoError(t, err, "the fixer must still be selectable for the round that follows")
			}

			assert.Equal(t, tt.wantGates, gateRuns, "every scripted round ran")
		})
	}
}

// regressionResponses scripts the four-round conversation every green->red
// discard test runs: round 1's panel rejects with a real finding and its fix
// commits, round 2's gate goes red (a red gate short-circuits the panel, so the
// round's only model call is its own fix coder's), and round 3's panel
// approves. The round-2 fix is the call that runs on whichever tree the discard
// decision left behind, which is what every row here is really asserting on.
func regressionResponses() []llm.Response {
	return slices.Concat(
		panelRejects("nil deref"),
		[]llm.Response{stopResp("coder: round 1 fix", 0.05)},
		[]llm.Response{stopResp("coder: round 2 fix", 0.05)},
		panelApproves(),
	)
}

// regressionGate is the gate stub for those rounds: round 2 red, every other
// round green. It reports the run's gate count through runs.
func regressionGate(runs *int) verifyRunner {
	return func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		*runs++
		if *runs == 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}
}

// A fix pass that takes the verify gate from GREEN to red did not merely fail
// to fix - it broke a tree that worked, and parking on it hands the operator a
// red branch with a mergeable commit one revision behind and nothing saying so.
// The fixup is reset away and the force-push takes the remote back with it, so
// the round that follows starts from the green tree with the panel's mandate
// rather than a verify tail that no longer describes the branch.
func TestReviewRegressingFixIsDiscarded(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		// Head reads in order: round 1's review snapshot, the head round 1's fix
		// starts from, the regressing fixup round 2 finds on the branch, the head
		// round 2's fix starts from (the branch is back at the green commit), and
		// round 3's review snapshot.
		headSHAs: []string{"snapshot-1", "green-head", "red-fixup", "green-head", "snapshot-3"},
	}
	client := &planLLM{responses: regressionResponses()}
	d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "the distinctive parent description", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = regressionGate(&gateRuns)

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 3, gateRuns, "every round's gate ran")

	calls := git.recorded()

	assert.Equal(t, []string{"green-head"}, git.hardResetRefs,
		"the branch returns to the commit the regressing fix started from; git=%v", calls)
	assert.Equal(t, []string{"cm/card-1"}, git.leaseBranches, "the discard is pushed to the card branch; git=%v", calls)
	assert.Equal(t, []string{"red-fixup"}, git.leaseTips,
		"the lease expects the regressing fixup the agent itself pushed; git=%v", calls)
	git.assertOrder(t, "HardReset:green-head", "ForcePushWithLease:cm/card-1")

	reset := indexOfCall(calls, "HardReset:green-head")
	require.GreaterOrEqual(t, reset, 0)
	assert.GreaterOrEqual(t, indexOfPrefix(calls[reset:], "CommitFixup:"), 0,
		"the fix that follows the discard commits onto the restored tree; git=%v", calls)

	require.GreaterOrEqual(t, len(client.models), 6, "models=%v", client.models)
	assert.Equal(t, []string{"coder/alpha", "coder/beta"}, client.models[4:6],
		"the round after the discard runs past the fixer that regressed the gate; models=%v", client.models)
	assert.Equal(t, 1, o.fixPos, "the regression moved the fix position once")
	assert.Equal(t, 1, o.fixBarSteps, "a regression is quality evidence: one rung on the bar axis")
	assert.Zero(t, o.fixBudgetSteps, "nothing here says the round ran out of turns")

	prompt := promptOfCall(client, 5)
	assert.Contains(t, prompt, "nil deref",
		"the round after the discard chases the mandate the discarded fixup was addressing; prompt=%q", prompt)
	assert.Contains(t, prompt, "the distinctive parent description",
		"the panel mandate routes through the review-findings prompt, not the verify one")
	assert.NotContains(t, prompt, verifyFailedPrefix,
		"a verify tail describing a tree the branch no longer holds must not reach the coder")
}

// The whole point of the discard, end to end: when the loop stops, the card
// parks on the MERGEABLE tree with the mandate on it, instead of on a red
// commit with a green one a revision behind and nothing saying so. Two fix
// rounds in a row regress the gate; both are discarded, the branch is back on
// the same green commit each time, and the board's review-attempts ceiling
// parks the card with the findings neither round landed.
//
// It also pins the half of the comparison a discard has to restore: a
// discarding round records itself as GREEN, because the branch it hands
// forward is the tree the previous gate proved. Reading the red gate result
// there instead would let the SECOND regression through unchallenged.
func TestRepeatedRegressionsParkOnTheGreenTree(t *testing.T) {
	ops := &fakeOps{
		incrementErr:      fmt.Errorf("review attempts capped at 2: %w", cmclient.ErrReviewAttemptsCapped),
		incrementErrAfter: 2,
	}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		// Round 1's snapshot, the green commit both fixes start from, and the
		// two regressing fixups found on the branch in rounds 2 and 3.
		headSHAs: []string{"snapshot-1", "green-head", "red-fixup-1", "green-head", "red-fixup-2"},
	}
	client := &planLLM{responses: slices.Concat(
		panelRejects("nil deref"),
		[]llm.Response{stopResp("coder: round 1 fix", 0.05)},
		[]llm.Response{stopResp("coder: round 2 fix", 0.05)},
	)}
	d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 1 {
			return verifyexec.Outcome{ExitCode: 0}
		}

		return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
	}

	var parked *ReviewParkedError

	require.ErrorAs(t, runReview(context.Background(), o), &parked,
		"the board's ceiling stops the loop after the second regression")
	assert.Equal(t, reviewParkedServerCap, parked.Reason)

	assert.Equal(t, []string{"green-head", "green-head"}, git.hardResetRefs,
		"every regression goes back to the same green commit; git=%v", git.recorded())
	assert.Equal(t, []string{"red-fixup-1", "red-fixup-2"}, git.leaseTips,
		"each discard leases against the fixup it is dropping; git=%v", git.recorded())
	assert.Equal(t, []string{"coder/alpha", "coder/beta"}, client.models[4:],
		"one fix round per entry, and no fix after the ceiling; models=%v", client.models)
	assert.Equal(t, 2, o.fixBarSteps, "both regressions were charged")

	assert.Contains(t, o.lastFindings, "nil deref",
		"the park hands the operator the mandate neither round landed")
	assert.NotContains(t, o.lastFindings, verifyFailedPrefix,
		"not a verify tail for a discarded tree")
}

// The authoritative pass is the loop's PRIMARY park gate, and its gated fix
// runs between two gates of its own - so an authoritative fix that takes
// the pass from green to red parks the operator on the regression with the
// mergeable commit one revision behind, the exact failure the cheap loop's arm
// exists to prevent, on the likelier route. The authoritative fixup is
// discarded, the park lands on the restored tree, and the park quotes the
// mandate the discarded fix was sent to address rather than a verify tail for a
// tree that is gone.
//
// Seeded at the cliff (ReviewAttempts = cap-1) so the first iteration IS the
// authoritative pass.
func TestAuthoritativeRegressingFixParksOnTheGreenTree(t *testing.T) {
	ops := &fakeOps{reviewAttempts: 4}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		// The pass's review snapshot, the green commit its authoritative fix
		// starts from, and the regressing fixup its re-review finds on the
		// branch.
		headSHAs: []string{"snapshot-1", "green-head", "red-fixup"},
	}
	client := &planLLM{responses: slices.Concat(
		panelRejects("nil deref"),
		[]llm.Response{stopResp("coder: strong fix", 0.05)},
	)}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ReviewAttempts: 4}
	o := newReviewRun(d, tc, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	var parked *ReviewParkedError

	require.ErrorAs(t, runReview(context.Background(), o), &parked,
		"discarding the strong fix does not save the card - it parks on a tree worth merging")
	assert.Equal(t, 2, gateRuns, "both of the pass's gates ran")

	assert.Equal(t, []string{"green-head"}, git.hardResetRefs,
		"the branch returns to the commit the strong fix started from; git=%v", git.recorded())
	assert.Equal(t, []string{"cm/card-1"}, git.leaseBranches, "git=%v", git.recorded())
	assert.Equal(t, []string{"red-fixup"}, git.leaseTips,
		"the lease expects the regressing fixup the pass itself pushed; git=%v", git.recorded())

	assert.Equal(t, 1, o.fixBarSteps, "the authoritative fix's regression is charged as a failed round, as in the loop")

	parkNote := ""

	for _, m := range ops.logs {
		if strings.Contains(m, "review parked after") {
			parkNote = m
		}
	}

	require.NotEmpty(t, parkNote, "the pass still parks; logs=%v", ops.logs)
	assert.Contains(t, parkNote, "regressed the verify and was discarded",
		"the park must say the branch is back on the tree that passed - that is the actionable fact")
	assert.Contains(t, parkNote, "nil deref",
		"the park hands over the mandate the discarded fix was addressing")
	assert.NotContains(t, parkNote, verifyFailedPrefix,
		"a verify tail for a discarded tree must not be what the operator is told is outstanding")
}

// The authoritative discard is held to the same rule as the loop's: it needs a
// green predecessor, and any git failure leaves the branch alone and parks on
// the red tree exactly as before - with the verify failure as the outstanding
// finding, which is correct precisely because it is still on the branch.
func TestAuthoritativeParkKeepsTheFixItCannotDiscard(t *testing.T) {
	tests := []struct {
		name string
		// responses is the model script; firstGateRed makes the pass's own
		// opening gate red, so its authoritative fix never had a green tree to
		// break.
		responses    []llm.Response
		firstGateRed bool
		hardResetErr error
		wantResets   []string
	}{
		{
			name:         "the pass never had a green gate",
			responses:    []llm.Response{stopResp("coder: strong fix", 0.05)},
			firstGateRed: true,
		},
		{
			name: "the reset failed",
			responses: slices.Concat(panelRejects("nil deref"),
				[]llm.Response{stopResp("coder: strong fix", 0.05)}),
			hardResetErr: assertErr("detached worktree"),
			wantResets:   []string{"green-head"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{reviewAttempts: 4}
			git := &fakeGit{
				committed:        true,
				lastCommitTarget: "abc123",
				headSHAs:         []string{"snapshot-1", "green-head", "red-fixup"},
				hardResetErr:     tt.hardResetErr,
			}
			client := &planLLM{responses: tt.responses}
			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ReviewAttempts: 4}
			o := newReviewRun(d, tc, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			gateRuns := 0
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				gateRuns++
				if gateRuns == 2 || (tt.firstGateRed && gateRuns == 1) {
					return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
				}

				return verifyexec.Outcome{ExitCode: 0}
			}

			var parked *ReviewParkedError

			require.ErrorAs(t, runReview(context.Background(), o), &parked)

			assert.Equal(t, tt.wantResets, git.hardResetRefs, "git=%v", git.recorded())
			assert.Empty(t, git.leaseBranches, "an undiscarded fixup is never force-pushed; git=%v", git.recorded())

			parkNote := ""

			for _, m := range ops.logs {
				if strings.Contains(m, "review parked after") {
					parkNote = m
				}
			}

			require.NotEmpty(t, parkNote, "logs=%v", ops.logs)
			assert.NotContains(t, parkNote, "was discarded", "the fixup is still on the branch")
			assert.Contains(t, parkNote, verifyFailedPrefix,
				"the failure is still on the branch, so it is still what is outstanding")
		})
	}
}

// A pre-fix head that could not be read is the discard's most dangerous input:
// carried over from an earlier round it still looks like a valid commit, and
// resetting to it would throw away - and force-push away - every fix round
// since, not the one that regressed the gate. So an unreadable head disables
// the discard for that round rather than falling back to the last one that
// worked.
//
// Round 1 records a head and its fix lands; round 2's head read fails and its
// fix lands too; round 3's gate goes red with a green predecessor - every
// condition for a discard except a head worth resetting to.
func TestUnreadablePreFixHeadDisablesTheDiscard(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		headSHAs:         []string{"snapshot-1", "old-head", "snapshot-2", "", "green-head", "snapshot-4"},
		// The fourth read - round 2's pre-fix capture - is the one that fails.
		headErrs: []error{nil, nil, nil, assertErr("cannot read HEAD")},
	}
	client := &planLLM{responses: slices.Concat(
		panelRejects("nil deref"),
		[]llm.Response{stopResp("coder: round 1 fix", 0.05)},
		panelRejects("still there"),
		[]llm.Response{stopResp("coder: round 2 fix", 0.05)},
		[]llm.Response{stopResp("coder: round 3 fix", 0.05)},
		panelApproves(),
	)}
	d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 3 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 4, gateRuns, "every round's gate ran")

	assert.Empty(t, git.hardResetRefs,
		"an unreadable head must never fall back to an earlier round's commit; git=%v", git.recorded())
	assert.Empty(t, git.leaseBranches, "nothing was discarded, so nothing is force-pushed; git=%v", git.recorded())
	assert.Equal(t, 1, o.fixBarSteps, "the red round is still charged, on today's reason")
}

// The regression guard needs a GREEN predecessor. A round whose gate was
// already red has no working tree to go back to, so its fix is judged the way
// it always was - charged on the bar axis, with the failure itself as the next
// round's mandate - and nothing is reset away.
func TestReviewRedToRedKeepsTheFixup(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{
		committed:        true,
		lastCommitTarget: "abc123",
		// Every Head read returns a different commit, so the discard's own
		// "nothing landed" guard cannot be what holds it back here: the missing
		// green predecessor is.
		headSHAs: []string{"h1", "h2", "h3", "h4", "h5"},
	}
	client := &planLLM{responses: slices.Concat(
		[]llm.Response{stopResp("coder: round 1 fix", 0.05)},
		[]llm.Response{stopResp("coder: round 2 fix", 0.05)},
		panelApproves(),
	)}
	d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns <= 2 {
			return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
		}

		return verifyexec.Outcome{ExitCode: 0}
	}

	require.NoError(t, runReview(context.Background(), o))
	assert.Equal(t, 3, gateRuns, "every round's gate ran")

	assert.Empty(t, git.hardResetRefs, "a red predecessor leaves nothing worth going back to; git=%v", git.recorded())
	assert.Empty(t, git.leaseBranches, "nothing was discarded, so nothing is force-pushed; git=%v", git.recorded())
	assert.Equal(t, 1, o.fixBarSteps, "one round, one charge")
}

// Every way the discard can fail leaves the branch exactly as it found it and
// the round judged exactly as it is today: charged "left the verify red", with
// the verify tail as the next fix's mandate, because that failure is still the
// one on the branch.
func TestReviewRegressingFixUndiscardable(t *testing.T) {
	tests := []struct {
		name string
		// git is the scripted repo; wantResets is every HardReset ref it must
		// see, in order, and wantLeases every force-pushed branch.
		git        func() *fakeGit
		wantResets []string
		wantLeases []string
	}{
		{
			name: "the reset failed",
			git: func() *fakeGit {
				return &fakeGit{
					committed:        true,
					lastCommitTarget: "abc123",
					headSHAs:         []string{"snapshot-1", "green-head", "red-fixup", "red-fixup", "snapshot-3"},
					hardResetErr:     assertErr("detached worktree"),
				}
			},
			wantResets: []string{"green-head"},
		},
		{
			// The remote still holds the regression, so the local tree is put
			// back on it rather than left split from it.
			name: "the lease push failed",
			git: func() *fakeGit {
				return &fakeGit{
					committed:        true,
					lastCommitTarget: "abc123",
					headSHAs:         []string{"snapshot-1", "green-head", "red-fixup", "red-fixup", "snapshot-3"},
					leasePushErr:     assertErr("stale lease"),
				}
			},
			wantResets: []string{"green-head", "red-fixup"},
			wantLeases: []string{"cm/card-1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := tt.git()
			client := &planLLM{responses: regressionResponses()}
			d := reviewTestDeps(t, ops, git, client, verifyRedFixRegistry())

			tc := cmclient.TaskContext{Title: "Parent", Description: "the distinctive parent description", State: "in_progress"}
			o := newReviewRun(d, tc, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			gateRuns := 0
			o.runVerify = regressionGate(&gateRuns)

			require.NoError(t, runReview(context.Background(), o),
				"a discard that could not be performed is not a review failure")
			assert.Equal(t, 3, gateRuns, "the loop proceeds exactly as it does today")

			assert.Equal(t, tt.wantResets, git.hardResetRefs, "git=%v", git.recorded())
			assert.Equal(t, tt.wantLeases, git.leaseBranches, "git=%v", git.recorded())

			prompt := promptOfCall(client, 5)
			assert.Contains(t, prompt, verifyFailedPrefix,
				"the failure is still on the branch, so it is still what the next fix chases; prompt=%q", prompt)
		})
	}
}

// The full escalation, end to end: round 1's fix coder spends its whole turn
// window and commits a red tree anyway, so round 2's fix must run on a raised
// bar (fixBarSteps) AND a widened budget (fixBudgetSteps), on the next
// coder-row entry, with the capped round's partial work still on the branch.
// Covered for both cap shapes: the hard MaxTurnsError and the grace-turn
// landing that returns no error, and at both ends of the budget ladder - a
// round that opens at the top rung has no wider window to buy, so nothing is
// charged on the budget axis, but it still defers its verdict rather than
// parking the run.
func TestCappedFixRoundWithRedVerifyEscalatesBarAndBudget(t *testing.T) {
	tests := []struct {
		name       string
		script     []llm.Response
		graceTools bool
		// budgetSteps seeds the budget axis before the run, so a row can open
		// at the top rung where there is no wider window left to buy.
		budgetSteps int
	}{
		{
			name: "hard turn cap",
			script: slices.Concat(panelRejects("nil deref"), burnResps(5),
				[]llm.Response{stopResp("coder: round 2 fix", 0.05)}, panelApproves()),
		},
		{
			name: "grace-turn landing",
			script: slices.Concat(panelRejects("nil deref"),
				append(burnResps(5), finishResp("fix: grace landing", 0.01)),
				[]llm.Response{stopResp("coder: round 2 fix", 0.05)}, panelApproves()),
			graceTools: true,
		},
		{
			name:        "hard turn cap at the widest window does not park",
			script:      nil, // built below from the widest window
			budgetSteps: maxBudgetStep,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{
				committed:        true,
				lastCommitTarget: "abc123",
				// Distinct on all five of the run's head reads, so the branch
				// always LOOKS like it moved: without that the discard cannot
				// fire at all, and "nothing was discarded" would hold for the
				// wrong reason. What actually keeps the capped round's work is
				// the cap having already claimed the round.
				headSHAs: []string{"h1", "h2", "h3", "h4", "h5"},
			}

			script := tt.script
			if script == nil {
				maxTurns, _ := coderTurnCfg(5, maxBudgetStep)
				script = slices.Concat(panelRejects("nil deref"), burnResps(maxTurns),
					[]llm.Response{stopResp("coder: round 2 fix", 0.05)}, panelApproves())
			}

			client := &planLLM{responses: script}
			d := reviewTestDeps(t, ops, git, client, escalationRegistry())
			d.Cfg.MaxTurns = 5

			if tt.graceTools {
				d.WriteTools = testWriteTools()
			}

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
			o.fixBudgetSteps = tt.budgetSteps

			gateRuns := 0
			o.runVerify = regressionGate(&gateRuns)

			require.NoError(t, runReview(context.Background(), o))
			assert.Equal(t, 3, gateRuns, "every round's gate ran")

			assert.Equal(t, 1, o.fixBarSteps, "the red verify behind the cap climbed the bar")
			assert.Equal(t, min(tt.budgetSteps+1, maxBudgetStep), o.fixBudgetSteps,
				"the cap widened the budget, clamped at the top rung")
			require.GreaterOrEqual(t, len(client.models), 10, "models=%v", client.models)
			assert.Equal(t, "alpha/coder", client.models[4], "the capped round ran the first entry; models=%v", client.models)
			assert.Equal(t, 1, o.fixPos, "the red verify behind the cap moved the fix position")
			assert.Equal(t, "beta/coder", client.models[len(client.models)-5],
				"round 2's fix runs the next coder-row entry; models=%v", client.models)

			next := o.fixSizing(fixRequest{Round: 3})
			assert.Equal(t, registry.TierComplex, next.Bar, "one bar step above the moderate card bar")
			assert.Equal(t, min(2+tt.budgetSteps, maxBudgetStep), next.Budget,
				"the bar reseed plus the cap steps, clamped at the top rung")

			assert.Empty(t, git.hardResetRefs, "the capped round's partial work stays; git=%v", git.recorded())
			assert.Empty(t, git.leaseBranches, "no discard, no force push; git=%v", git.recorded())
		})
	}
}

// The authoritative pass at the cliff is the OTHER gate that settles a capped
// round's deferred quality verdict: the loop delegates to it before its own
// flag-consumption block can run, so a fix round capped on the round
// immediately before the cliff carries fixCappedPending into the pass, which
// captures and clears it on entry and settles it from the captured value once
// ITS gate result is known. Red gate: the bar is raised and the fix position
// moves past the capped fixer BEFORE the authoritative fix is selected. Green
// gate: widen-only, no bar step and no move.
//
// Script shape, red row: round 4's gate is green, so its panel runs and
// rejects; the round-4 fix coder burns its whole 5-turn window and returns
// max_turns with a commit, so it caps with fixCappedPending set; round 5 is the
// cliff (attemptsCap 5), whose authoritative gate is red; the authoritative fix
// lands cleanly; the strong re-review's gate is green and its panel approves.
// Green row: the round-5 authoritative gate passes and its panel approves,
// ending the run there.
//
// Round 4's cap comes from a panel rejection, not a verify-red short-circuit:
// a verify-red round now earns a bounded credit (maxVerifyRedCredit) that
// pushes the cliff one round further out, so a verify-red round can never
// again sit immediately before the cliff the way this test needs. The
// verify-red credit itself is covered by
// TestVerifyRedRoundDoesNotConsumeAPanelAttempt; this test stays focused on
// authoritativeReview settling a cappedPending flag it inherits.
func TestAuthoritativeGateSettlesCappedRoundVerdict(t *testing.T) {
	redGate := verifyexec.Outcome{ExitCode: 1, Output: "still failing"}

	tests := []struct {
		name            string
		authGateRed     bool // whether the authoritative gate (gate run 2) is red
		strongFixScript []llm.Response
		reReviewScript  []llm.Response
	}{
		{
			name:        "red authoritative gate escalates the bar before the strong fix",
			authGateRed: true,
			strongFixScript: []llm.Response{
				stopResp("strong coder: fixed it", 0.05),
			},
			reReviewScript: panelApproves(),
		},
		{
			name:           "green authoritative gate stays widen-only",
			authGateRed:    false,
			reReviewScript: panelApproves(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
			client := &planLLM{responses: slices.Concat(panelRejects("nil deref"), burnResps(5), tt.strongFixScript, tt.reReviewScript)}

			d := reviewTestDeps(t, ops, git, client, escalationRegistry())
			d.Cfg.MaxTurns = 5

			// ReviewAttempts 3 puts the first in-process round at 4 and the
			// second at 5, the cliff - so the cheap round's fix caps one round
			// before the pass that must settle it.
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress", ReviewAttempts: 3}, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			gateRuns := 0
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				gateRuns++
				// Gate run 1 is the cheap round-4 gate (green, so the panel runs
				// and rejects, and the fix that follows caps); gate run 2 is the
				// authoritative round-5 gate; anything after is the strong
				// re-review and passes.
				if gateRuns == 2 && tt.authGateRed {
					return redGate
				}

				return verifyexec.Outcome{ExitCode: 0}
			}

			require.NoError(t, runReview(context.Background(), o))

			assert.Equal(t, 1, o.fixBudgetSteps, "the round-4 cap widened the budget exactly once")
			assert.False(t, o.fixCappedPending, "the authoritative gate consumed the pending flag whatever its verdict was")

			if tt.authGateRed {
				assert.Equal(t, 1, o.fixBarSteps, "the red authoritative gate is quality evidence on top of the volume evidence")
				require.GreaterOrEqual(t, len(client.models), 10, "models=%v", client.models)
				assert.Equal(t, []string{"alpha/coder", "beta/coder"}, client.models[8:10],
					"the authoritative fix runs the entry the red gate moved the position to; models=%v", client.models)
				assert.Equal(t, 1, o.fixPos)
				// The bar was raised BEFORE the authoritative fix was selected,
				// so the authoritative fix's sizing already carries the climb
				// on top of the authoritative floor.
				strong := o.fixSizing(fixRequest{Round: 6, Authoritative: true})
				assert.Equal(t, registry.TierCritical, strong.Bar, "one bar step above the authoritative complex floor")
				assert.Equal(t, 2, strong.Budget, "the bar reseed plus the cap step, clamped at the top rung")
				assert.Equal(t, 3, gateRuns, "every scripted round's gate ran")
			} else {
				assert.Zero(t, o.fixBarSteps, "the gate came back green, so the cap stays widen-only on the cliff too")
				assert.Zero(t, o.fixPos, "a budget-only cap never moves the fix position")
				assert.Equal(t, 2, gateRuns, "every scripted round's gate ran")
			}
		})
	}
}

// TestAuthoritativeGateChargesThePreCliffFix: the fix of the round before the
// cliff committed, and the authoritative gate judges it. A red gate is a failed
// fix round, charged before the authoritative fix is selected, so that fix runs
// the next coder-row entry; a green gate charges nothing. Under a coder pin a
// red gate charges nothing either, so the pin runs its authoritative fix
// instead of parking.
func TestAuthoritativeGateChargesThePreCliffFix(t *testing.T) {
	tests := []struct {
		name        string
		authGateRed bool
		pin         string
		// authReview is the authoritative round's model calls: none on a red
		// gate, which goes straight to the fix, else a rejecting panel.
		authReview []llm.Response
		wantFixers []string
		wantPos    int
		wantSteps  int
	}{
		{
			name: "red authoritative gate", authGateRed: true,
			wantFixers: []string{"alpha/coder", "beta/coder"}, wantPos: 1, wantSteps: 1,
		},
		{
			name: "green authoritative gate", authReview: panelRejects("still bug"),
			wantFixers: []string{"alpha/coder", "alpha/coder"},
		},
		{
			name: "red authoritative gate under a coder pin", authGateRed: true, pin: "beta/coder",
			wantFixers: []string{"beta/coder", "beta/coder"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
			client := &planLLM{responses: slices.Concat(
				panelRejects("bug"), []llm.Response{stopResp("coder: pre-cliff fix", 0.05)},
				tt.authReview, []llm.Response{stopResp("coder: authoritative fix", 0.05)},
				panelApproves())}

			d := reviewTestDeps(t, ops, git, client, escalationRegistry())

			// ReviewAttempts 3 puts the first in-process round at 4 and the
			// second at 5, the cliff.
			o := newReviewRun(d, cmclient.TaskContext{
				Title: "Parent", Description: "body", State: "in_progress", ReviewAttempts: 3, ModelCoder: tt.pin,
			}, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			gateRuns := 0
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				gateRuns++
				// Gate run 2 is the authoritative round's.
				if gateRuns == 2 && tt.authGateRed {
					return verifyexec.Outcome{ExitCode: 1, Output: "still failing"}
				}

				return verifyexec.Outcome{ExitCode: 0}
			}

			require.NoError(t, runReview(context.Background(), o))

			var fixers []string

			for _, m := range client.models {
				if strings.HasSuffix(m, "/coder") {
					fixers = append(fixers, m)
				}
			}

			assert.Equal(t, tt.wantFixers, fixers, "models=%v", client.models)
			assert.Equal(t, tt.wantPos, o.fixPos)
			assert.Equal(t, tt.wantSteps, o.fixBarSteps)
		})
	}
}

func TestReviewParkNote(t *testing.T) {
	head := "review parked after 4 attempts (authoritative pass) - outstanding findings:\n"

	t.Run("short findings pass through untouched", func(t *testing.T) {
		got := reviewParkNote(head, "1. fix the thing")
		assert.Equal(t, head+"1. fix the thing", got)
	})

	t.Run("verify findings keep their tail", func(t *testing.T) {
		noise := strings.Repeat("Hibernate: select * from person\n", 200) // ~6.4KB
		findings := verifyFailedPrefix + "cd backend && mvn -q verify\n\nVerify output (tail):\n\n" +
			noise + "[ERROR] Tests run: 130, Failures: 1, Errors: 0, Skipped: 0\n"

		got := reviewParkNote(head, findings)
		assert.LessOrEqual(t, len(got), verifyParkNoteMax)
		assert.True(t, strings.HasPrefix(got, head))
		assert.Contains(t, got, "[ERROR] Tests run: 130, Failures: 1")
		assert.Contains(t, got, verifyParkOutputElision)
	})

	t.Run("panel findings keep their head", func(t *testing.T) {
		findings := "1. [critical] the important one\n" + strings.Repeat("2. filler finding line\n", 200)

		got := reviewParkNote(head, findings)
		assert.LessOrEqual(t, len(got), verifyParkNoteMax)
		assert.Contains(t, got, "[critical] the important one")
	})
}

// TestTryAdoptApproval_MatchingHeadAndGreenVerify proves a resume whose
// recorded SHA matches HEAD and whose gate passes skips all specialist/synthesis
// model calls, runs the recorded fixes as a fixup when present, logs the
// adoption line, clears the record from the pushed body, and leaves no approval
// section behind.
func TestTryAdoptApproval_MatchingHeadAndGreenVerify(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc1234", committed: true}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	// Seed the body with a recorded approval and set the verify plan to a
	// real command whose gate we stub to pass.
	o.body = "## Review Approval\n\nCommit: abc1234\n\n```json\n{\"head_sha\":\"abc1234\",\"summary\":\"approved with minor nits\",\"fixes\":[{\"file\":\"a.go\",\"issue\":\"nit\",\"suggestion\":\"tidy\",\"severity\":\"minor\"}]}\n```"

	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{ExitCode: 0, Output: "green"}
	}

	adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
	require.NoError(t, err)
	require.True(t, adopted,
		"adoption must succeed when HEAD matches and the gate passes")

	// Exactly one model call: the cleanup fix pass, no specialist, no synthesis.
	assert.Equal(t, 1, modelCallCount(client),
		"adoption must make exactly one model call for the cleanup fix pass; tasks=%v", client.tasks)

	// The cleanup fix pass ran (committed=true from fakeGit).
	assert.GreaterOrEqual(t, indexOfPrefix(git.recorded(), "CommitFixup:"), 0,
		"the recorded fixes must run as a cleanup pass; git=%v", git.recorded())

	// The review summary is set.
	assert.Contains(t, o.reviewSummary, "approved with minor nits")

	// The approval section was cleared from the body.
	body := ops.bodyFor("CARD-1")
	assert.NotEmpty(t, body)
	assert.NotContains(t, body, "## Review Approval",
		"the approval section must be cleared from the body after adoption")
}

// TestTryAdoptApproval_NoFixesSkipsCleanup proves adoption without surviving
// fixes skips the fix-coder call entirely.
func TestTryAdoptApproval_NoFixesSkipsCleanup(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc1234"}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	o.body = "## Review Approval\n\nCommit: abc1234\n\n```json\n{\"head_sha\":\"abc1234\",\"summary\":\"clean approval\",\"fixes\":[]}\n```"

	// No verify command, so gate is vacuous - HEAD match alone suffices.
	o.verify = &verifyPlan{Source: verifySourceNone}

	adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
	require.NoError(t, err)
	assert.True(t, adopted,
		"adoption must succeed when HEAD matches and no verify command is configured")

	assert.Zero(t, modelCallCount(client),
		"no model calls when the recorded approval has no fixes and no gate runs")

	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"),
		"no cleanup pass when the recorded approval carries no fixes; git=%v", git.recorded())
}

// TestTryAdoptApproval_DifferentHeadIgnoresRecord proves a resume whose HEAD
// does not match the recorded SHA ignores the record and returns false, so the
// review loop runs normally.
func TestTryAdoptApproval_DifferentHeadIgnoresRecord(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "def456"}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	o.body = "## Review Approval\n\nCommit: abc123\n\n```json\n{\"head_sha\":\"abc123\",\"summary\":\"stale\",\"fixes\":[]}\n```"

	o.verify = &verifyPlan{Source: verifySourceNone}

	adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
	require.NoError(t, err)
	assert.False(t, adopted,
		"adoption must be refused when HEAD does not match the recorded SHA")

	// No model calls, no cleanup, no body change.
	assert.Zero(t, modelCallCount(client))
	assert.Empty(t, ops.bodyFor("CARD-1"), "the body must not be modified on a failed adoption")
}

// TestTryAdoptApproval_RedVerifyIgnoresRecord proves a red verify on the
// recorded HEAD ignores the record and returns false, so the review loop runs
// normally and an approval never bypasses a red verify.
func TestTryAdoptApproval_RedVerifyIgnoresRecord(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc123"}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	o.body = "## Review Approval\n\nCommit: abc123\n\n```json\n{\"head_sha\":\"abc123\",\"summary\":\"stale\",\"fixes\":[]}\n```"

	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{ExitCode: 1, Output: "FAIL: tests failed"}
	}

	adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
	require.NoError(t, err)
	assert.False(t, adopted,
		"adoption must be refused when the verify gate is red")

	// No model calls, no cleanup, no body change.
	assert.Zero(t, modelCallCount(client))
	assert.Empty(t, ops.bodyFor("CARD-1"))
}

// TestTryAdoptApproval_SkippedVerifyIgnoresRecord proves an inconclusive
// verify on the recorded HEAD refuses adoption like a red one: only a gate
// that passes lets a recorded approval stand in for a fresh review.
func TestTryAdoptApproval_SkippedVerifyIgnoresRecord(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc123"}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	o.body = "## Review Approval\n\nCommit: abc123\n\n```json\n{\"head_sha\":\"abc123\",\"summary\":\"stale\",\"fixes\":[]}\n```"

	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		return verifyexec.Outcome{TimedOut: true, ExitCode: -1}
	}

	adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
	require.NoError(t, err)
	require.Equal(t, verifySkipped, o.lastVerify.Status, "the timed-out gate must classify as skipped")
	assert.False(t, adopted,
		"adoption must be refused when the verify gate is skipped")

	// No model calls, no cleanup, no body change.
	assert.Zero(t, modelCallCount(client))
	assert.Empty(t, ops.bodyFor("CARD-1"))
}

// TestTryAdoptApproval_NoRecordReturnsFalse proves tryAdoptApproval returns
// false when no approval section exists on the body.
func TestTryAdoptApproval_NoRecordReturnsFalse(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc123"}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.body = "## Plan\n\njust a plan"

	adopted, err := o.tryAdoptApproval(context.Background(), verifyPlan{})
	require.NoError(t, err)
	assert.False(t, adopted,
		"adoption must return false when no approval record exists")
}

// TestTryAdoptApprovalRefusesAPOCApprovalOnAFullBarRun covers the flag being
// switched off between runs: the recorded POC verdict cleared a lower bar,
// so a full-bar run reviews again instead of adopting it.
func TestTryAdoptApprovalRefusesAPOCApprovalOnAFullBarRun(t *testing.T) {
	tests := []struct {
		name        string
		poc         bool
		mob         MobConfig
		wantAdopted bool
	}{
		{name: "poc run adopts it", poc: true, wantAdopted: true},
		{name: "full-bar run refuses it", poc: false, wantAdopted: false},
		{
			name: "mob-review run on a poc project refuses it",
			poc:  true, mob: MobConfig{Participants: 3, Review: true}, wantAdopted: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			client := &planLLM{}
			d := reviewTestDeps(t, ops, &fakeGit{headSHA: "abc1234"}, client, reviewerRegistry())
			d.Cfg.POC = tt.poc
			d.Cfg.Mob = tt.mob

			tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
			o := newReviewRun(d, tc, 0)
			o.body = formatApproval(approval{HeadSHA: "abc1234", Summary: "works", POC: true})
			o.verify = &verifyPlan{Source: verifySourceNone}

			adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
			require.NoError(t, err)
			assert.Equal(t, tt.wantAdopted, adopted)
			assert.Zero(t, modelCallCount(client))
		})
	}
}

// TestTryAdoptApproval_NitOnlySkipsCleanupPass proves a recorded approval
// whose fixes are all nits skips the cleanup pass (worthCleanupPass is false).
func TestTryAdoptApproval_NitOnlySkipsCleanupPass(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc123"}
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)

	o.body = "## Review Approval\n\nCommit: abc123\n\n```json\n{\"head_sha\":\"abc123\",\"summary\":\"nit-only\",\"fixes\":[{\"file\":\"a.go\",\"issue\":\"trailing space\",\"severity\":\"nit\"}]}\n```"

	o.verify = &verifyPlan{Source: verifySourceNone}

	adopted, err := o.tryAdoptApproval(context.Background(), *o.verify)
	require.NoError(t, err)
	assert.True(t, adopted,
		"adoption must succeed even when the cleanup pass is skipped")

	assert.Equal(t, -1, indexOfPrefix(git.recorded(), "CommitFixup:"),
		"nit-only fixes must not trigger a cleanup pass; git=%v", git.recorded())
}

// TestRunReview_AdoptsApprovalOnResume proves the integration of
// tryAdoptApproval in runReview: when the run enters the autonomous branch and
// tryAdoptApproval succeeds, runReview returns nil immediately without entering
// the review loop.
func TestRunReview_AdoptsApprovalOnResume(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc123", committed: true}
	// If adoption fails and reviewLoop runs, it needs these responses.
	// If adoption succeeds (which we expect), no client calls happen.
	client := &planLLM{}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.body = "## Review Approval\n\nCommit: abc123\n\n```json\n{\"head_sha\":\"abc123\",\"summary\":\"clean approval\",\"fixes\":[]}\n```"

	o.verify = &verifyPlan{Source: verifySourceNone}

	require.NoError(t, runReview(context.Background(), o))

	// No model calls: no specialists, no synthesis.
	assert.Zero(t, modelCallCount(client),
		"a successful adoption in runReview must skip all model calls; tasks=%v", client.tasks)

	// The review summary was set.
	assert.NotEmpty(t, o.reviewSummary)
	assert.Contains(t, o.reviewSummary, "clean approval")

	// The approval section was cleared from the card body.
	body := ops.bodyFor("CARD-1")
	assert.NotEmpty(t, body)
	assert.NotContains(t, body, "## Review Approval",
		"the approval section must be cleared after adoption")

	// StartReview was called exactly once.
	calls := ops.recorded()
	startCount := 0

	for _, c := range calls {
		if c == "StartReview:CARD-1" {
			startCount++
		}
	}

	assert.Equal(t, 1, startCount, "StartReview must be called exactly once; calls=%v", calls)
}

// TestRunReview_DifferentHeadRunsFullPanel proves a resume whose recorded SHA
// does not match HEAD ignores the record and runs the full specialist panel
// and synthesis - shown by the expected model calls.
func TestRunReview_DifferentHeadRunsFullPanel(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "def456"}
	// Three specialist + synthesis + approval.
	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: looks fine", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean","fixes":[]}`, 0.02),
	}}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.body = "## Review Approval\n\nCommit: abc123\n\n```json\n{\"head_sha\":\"abc123\",\"summary\":\"stale\",\"fixes\":[]}\n```"

	require.NoError(t, runReview(context.Background(), o))

	// The full panel ran: 3 specialists + 1 synthesis.
	assert.Equal(t, 4, modelCallCount(client),
		"a non-matching HEAD must run the full specialist panel; tasks=%v", client.tasks)
}

// TestRunReview_RedVerifyRunsFullPanel proves a resume with matching HEAD but
// a red verify gate ignores the approval and runs the normal review loop.
func TestRunReview_RedVerifyRunsFullPanel(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{headSHA: "abc123", committed: true}
	// Round 1: verify fails -> short-circuits to a fix, round 2: fix lands,
	// verify passes, specialists approve.
	client := &planLLM{responses: []llm.Response{
		// Fix for the verify-failure round.
		stopResp("coder: fixed", 0.05),
		// Round 2: specialists + synthesis approve.
		stopResp("Correctness: looks fine", 0.01),
		stopResp("Design: looks fine", 0.01),
		stopResp("Security: looks fine", 0.01),
		stopResp(`{"approved":true,"summary":"clean now","fixes":[]}`, 0.02),
	}}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())

	tc := cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}
	o := newReviewRun(d, tc, 0)
	o.body = "## Review Approval\n\nCommit: abc123\n\n```json\n{\"head_sha\":\"abc123\",\"summary\":\"stale\",\"fixes\":[]}\n```"

	o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

	gateRuns := 0
	o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
		gateRuns++
		if gateRuns == 1 {
			// First call is tryAdoptApproval's verify - red, so adoption is refused.
			return verifyexec.Outcome{ExitCode: 1, Output: "FAIL: tests failed"}
		}

		// Second call is the review loop's round 2 verify - passes.
		return verifyexec.Outcome{ExitCode: 0, Output: "green"}
	}

	require.NoError(t, runReview(context.Background(), o))

	// Round 2's 3 specialists + 1 synthesis ran (round 1 short-circuited to fix).
	assert.Equal(t, 5, modelCallCount(client),
		"a red verify on the recorded HEAD must fall through to the normal review loop; tasks=%v", client.tasks)
}

// TestCleanupPassTurnCapNeverParksAnApprovedCard proves the post-approval
// cleanup pass treats its own turn cap as an outcome rather than a park: the
// approval stands, and the fixup the capped coder committed is kept or dropped
// on the strength of its own verify gate.
func TestCleanupPassTurnCapNeverParksAnApprovedCard(t *testing.T) {
	// The findings text reviewRound renders from the approving verdict below.
	// The two framings the cleanup pass can leave behind are both built from it,
	// so the assertion names the outcome without pinning either helper's prose.
	const findings = "clean\n- a.go: [minor] nit - tidy"

	tests := []struct {
		name      string
		fixupGate verifyexec.Outcome
		want      func(string) string
		wantReset int
	}{
		{
			name:      "green fixup is kept",
			fixupGate: verifyexec.Outcome{ExitCode: 0},
			want:      approvedWithFixesApplied,
		},
		{
			name:      "red fixup is dropped",
			fixupGate: verifyexec.Outcome{ExitCode: 1, Output: "FAIL"},
			want:      approvedWithOpenFindings,
			wantReset: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, headSHA: "pre-cleanup", lastCommitTarget: "abc123"}
			client := &planLLM{responses: slices.Concat(
				[]llm.Response{
					stopResp("Correctness: minor nit", 0.01),
					stopResp("Design: looks fine", 0.01),
					stopResp("Security: looks fine", 0.01),
					stopResp(`{"approved":true,"summary":"clean","fixes":[{"file":"a.go","issue":"nit","suggestion":"tidy","severity":"minor"}]}`, 0.02),
				},
				burnResps(5), // the cleanup coder runs out of turns after committing
			)}
			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
			d.Cfg.MaxTurns = 5
			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
			o.verify = &verifyPlan{Argv: []string{"verify"}, Display: "verify", Source: verifySourceDetected, Timeout: time.Minute}

			// Two gate runs, in order: the round's own pre-panel gate, which must
			// be green or the round short-circuits to the fix loop and nothing is
			// ever approved, then verifyCleanupFixup's re-run over the committed
			// fixup - the only one this table varies.
			gates := 0
			o.runVerify = func(context.Context, string, []string, time.Duration, []string) verifyexec.Outcome {
				gates++
				if gates == 1 {
					return verifyexec.Outcome{ExitCode: 0}
				}

				return tt.fixupGate
			}

			require.NoError(t, runReview(context.Background(), o), "a capped cleanup pass is not a park")

			// A park would have surfaced as the returned error above; the
			// orchestrator never calls report_parked itself (the worker does).
			//
			// 4 panel calls + exactly the 5 scripted burns: planLLM answers a
			// 10th call with a fallback stop response, so an uncapped coder ends
			// the run cleanly and this test would pass without a cap ever firing.
			assert.Equal(t, 9, modelCallCount(client), "the coder was cut off at the cap, not by running out of script")
			assert.Equal(t, 2, gates, "the pre-panel gate and the post-fixup re-run both ran")
			assert.Equal(t, tt.want(findings), o.reviewSummary)
			assert.Len(t, git.hardResetRefs, tt.wantReset, "git=%v", git.recorded())
			assert.Contains(t, ops.bodyFor("CARD-1"), "## Review Approval",
				"the approval stands through the capped pass")
		})
	}
}

// TestAdoptedApprovalCleanupPromptNamesEachFindingOnce proves the adopted
// approval's cleanup prompt carries the recorded findings text as-is: the
// record already holds the rendered fix lines, so re-rendering them would name
// every surviving finding twice.
func TestAdoptedApprovalCleanupPromptNamesEachFindingOnce(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, headSHA: "abc123"}
	client := &planLLM{responses: []llm.Response{stopResp("coder: tidied", 0.05)}}
	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}, 0)

	// The recorded summary is the rendered findings text, fix lines included.
	rec := approval{
		HeadSHA: "abc123",
		Summary: "clean\n- a.go: [minor] unused import - drop it\n- b.go: [minor] typo - fix it",
		Fixes: []fix{
			{File: "a.go", Issue: "unused import", Suggestion: "drop it", Severity: "minor"},
			{File: "b.go", Issue: "typo", Suggestion: "fix it", Severity: "minor"},
		},
	}
	o.body = formatApproval(rec)

	require.NoError(t, runReview(context.Background(), o))

	require.Len(t, client.tasks, 1, "exactly one cleanup coder call; tasks=%d", len(client.tasks))
	assert.Equal(t, 1, strings.Count(client.tasks[0], "unused import"), "prompt=%s", client.tasks[0])
	assert.Equal(t, 1, strings.Count(client.tasks[0], "typo"), "prompt=%s", client.tasks[0])

	// The recorded text is still the line shape fixFiles parses, so the fixup
	// keeps targeting the commits that last touched the named files.
	require.Len(t, git.lastCommitPaths, 1)
	assert.Equal(t, []string{"a.go", "b.go"}, git.lastCommitPaths[0])
}

// fixResponseSecret is a credential a fixer might quote back in its finish
// message; fixResponseRedact stands in for the run's redactor.
const fixResponseSecret = "sk-live-0123456789"

func fixResponseRedact(s string) string {
	return strings.ReplaceAll(s, fixResponseSecret, "[REDACTED]")
}

// fixResponsePushback is a fix coder's finish message that pushes back on a
// finding and quotes a secret while doing it.
const fixResponsePushback = "fix(a): guard the pointer\n\nNot fixed: the b.go finding - TestB already covers the nil case (seen with token " + fixResponseSecret + ")"

// TestFixResponseReachesTheCardAndTheNextRound drives every review fix path
// with a fixer that pushes back in its finish message: the redacted message is
// recorded inside the round's section on the card, and the next round's three
// specialists and its synthesis all carry it.
func TestFixResponseReachesTheCardAndTheNextRound(t *testing.T) {
	want := fixResponseRedact(fixResponsePushback)

	rows := []struct {
		name      string
		deps      func(t *testing.T, ops *fakeOps, git *fakeGit, client *planLLM) Deps
		responses []llm.Response
		// fixCall is the fix coder's call index; nextRound are the next
		// round's specialist and synthesis call indexes.
		fixCall   int
		nextRound []int
		// slot is whether the next round reads the response from its own
		// block; the authoritative pass reads it inside the recorded history.
		slot bool
	}{
		{
			name: "review loop",
			deps: func(t *testing.T, ops *fakeOps, git *fakeGit, client *planLLM) Deps {
				t.Helper()

				return reviewTestDeps(t, ops, git, client, reviewerRegistry())
			},
			responses: slices.Concat(panelRejects("bug"), []llm.Response{finishResp(fixResponsePushback, 0.05)}, panelApproves()),
			fixCall:   4,
			nextRound: []int{5, 6, 7, 8},
			slot:      true,
		},
		{
			name: "authoritative pass",
			deps: func(t *testing.T, ops *fakeOps, git *fakeGit, client *planLLM) Deps {
				t.Helper()

				d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
				// Cap 1 sends round 1 straight to the authoritative pass.
				d.Cfg.ReviewAttemptsCap = 1

				return d
			},
			responses: slices.Concat(panelRejects("bug"), []llm.Response{finishResp(fixResponsePushback, 0.05)}, panelApproves()),
			fixCall:   4,
			nextRound: []int{5, 6, 7, 8},
		},
		{
			name: "HITL adjust",
			deps: func(t *testing.T, ops *fakeOps, git *fakeGit, client *planLLM) Deps {
				t.Helper()

				return hitlReviewDeps(ops, git, &fakeInbox{msgs: []harness.UserMessage{
					{Content: "fix the bug"},
					{Content: "approve"},
				}}, client)
			},
			responses: slices.Concat(panelRejects("bug"),
				[]llm.Response{
					stopResp(`{"verdict":"adjust","feedback":"fix the bug"}`, 0.001),
					finishResp(fixResponsePushback, 0.05),
				},
				panelApproves(),
				[]llm.Response{stopResp(`{"verdict":"approve","feedback":""}`, 0.001)}),
			fixCall:   5,
			nextRound: []int{6, 7, 8, 9},
			slot:      true,
		},
		{
			name: "HITL promoted",
			deps: func(t *testing.T, ops *fakeOps, git *fakeGit, client *planLLM) Deps {
				t.Helper()

				// An empty, non-blocking inbox reports a promotion at the gate.
				return hitlReviewDeps(ops, git, &fakeInbox{}, client)
			},
			responses: slices.Concat(panelRejects("bug"), []llm.Response{finishResp(fixResponsePushback, 0.05)}, panelApproves()),
			fixCall:   4,
			nextRound: []int{5, 6, 7, 8},
			slot:      true,
		},
	}

	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
			client := &planLLM{responses: tt.responses}

			d := tt.deps(t, ops, git, client)
			d.WriteTools = testWriteTools()
			d.Redact = fixResponseRedact

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

			require.NoError(t, runReview(context.Background(), o))
			require.Len(t, client.tasks, len(tt.responses), "every scripted call ran")

			body := ops.lastBody()
			assert.True(t, strings.HasSuffix(extractSection(body, reviewRoundHeading(1)), "\n\n"+fixResponseHeading+"\n\n"+want),
				"the fix response closes the section of the round it answered; body=%s", body)
			assert.NotContains(t, body, fixResponseSecret)

			for i := range tt.fixCall + 1 {
				assert.NotContains(t, client.tasks[i], want, "call %d runs before the fix responded", i)
			}

			for _, i := range tt.nextRound {
				assert.Equal(t, 1, strings.Count(client.tasks[i], want),
					"call %d is the next round's panel or synthesis: it carries the response exactly once", i)

				if tt.slot {
					assert.Contains(t, client.tasks[i], fixResponseBlock(want), "call %d", i)
				}
			}

			for i, task := range client.tasks {
				assert.NotContains(t, task, fixResponseSecret, "call %d", i)
			}
		})
	}
}

// TestFixResponseIsReadBackFromTheCardOnResume: a run that dies after a fix
// round leaves the fixer's response on the card, and the resumed run's next
// round carries it to every specialist and to synthesis.
func TestFixResponseIsReadBackFromTheCardOnResume(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	// Round 1 rejects and the fix answers; every call from round 2's panel on
	// fails, so the run dies in round 2's synthesis.
	client := &planLLM{
		responses: slices.Concat(panelRejects("bug"), []llm.Response{finishResp(fixResponsePushback, 0.05)}),
		errAfter:  6,
	}

	d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
	d.WriteTools = testWriteTools()
	d.Redact = fixResponseRedact

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)
	require.Error(t, runReview(context.Background(), o))

	resumedClient := &planLLM{responses: panelApproves()}
	resumedDeps := reviewTestDeps(t, &fakeOps{}, &fakeGit{committed: true}, resumedClient, reviewerRegistry())
	resumed := newReviewRun(resumedDeps, cmclient.TaskContext{
		Title: "Parent", Description: ops.lastBody(), State: "review", Phase: "review", ReviewAttempts: 1,
	}, 0)

	require.NoError(t, runReview(context.Background(), resumed))
	require.Len(t, resumedClient.tasks, 4, "one panel round and its synthesis")

	want := fixResponseRedact(fixResponsePushback)

	for i, task := range resumedClient.tasks {
		assert.Equal(t, 1, strings.Count(task, want), "resumed call %d carries the response exactly once", i)
	}
}

// TestMobReviewBriefingCarriesTheFixResponse: on the mob path the next
// round's briefing - which the moderator reads as the transcript's first
// entry - carries the fixer's response beside the findings it answered.
func TestMobReviewBriefingCarriesTheFixResponse(t *testing.T) {
	ops := &fakeOps{}
	git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
	client := &planLLM{responses: []llm.Response{finishResp(fixResponsePushback, 0.05)}}
	eng := &scriptedEngine{outcomes: []mob.Outcome{
		{Synthesis: `{"approved":false,"summary":"fix it","fix_tier":"simple",` +
			`"fixes":[{"file":"a.go","issue":"bug","suggestion":"patch"}]}`},
		{Synthesis: mobApprovedVerdict, Consensus: true},
	}}

	o := mobReviewRun(t, ops, git, client, eng)
	o.d.WriteTools = testWriteTools()
	o.d.Redact = fixResponseRedact

	require.NoError(t, runReview(context.Background(), o))
	require.Len(t, eng.topics, 2)

	want := fixResponseRedact(fixResponsePushback)

	assert.NotContains(t, eng.topics[0].Briefing, want, "round 1 follows no fix")
	assert.Contains(t, eng.topics[1].Briefing, fixResponseBlock(want))
	assert.Equal(t, 1, strings.Count(eng.topics[1].Briefing, want))
}

// TestEmptyFixResponseRecordsNothing: a fixer that finishes with an empty
// message, or never calls finish, leaves no response on the card and no slot
// in the next round.
func TestEmptyFixResponseRecordsNothing(t *testing.T) {
	rows := []struct {
		name string
		fix  llm.Response
	}{
		{name: "empty finish message", fix: finishResp("", 0.05)},
		{name: "no finish call", fix: stopResp("coder: fixed", 0.05)},
	}

	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			ops := &fakeOps{}
			git := &fakeGit{committed: true, lastCommitTarget: "abc123"}
			client := &planLLM{responses: slices.Concat(panelRejects("bug"), []llm.Response{tt.fix}, panelApproves())}

			d := reviewTestDeps(t, ops, git, client, reviewerRegistry())
			d.WriteTools = testWriteTools()

			o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

			require.NoError(t, runReview(context.Background(), o))

			assert.NotContains(t, ops.lastBody(), fixResponseHeading)
			assert.Empty(t, o.lastPanelFixResponse)
			assert.Equal(t, priorFindingsBlock(o.lastPanelFindings), o.priorContext(false),
				"the next round's prior context is the findings alone")
		})
	}
}

// TestFixResponseRidesWithTheFindingsItAnswered: the next round's prior context
// pairs the findings with the response of the fix that answered exactly them.
// A verify-red round's fix answers a build failure, so it never replaces the
// response beside the panel verdict that a later panel round re-reads.
func TestFixResponseRidesWithTheFindingsItAnswered(t *testing.T) {
	const (
		panel = "fix it\n- a.go: [important, defect] bug - patch"
		tail  = verifyFailedPrefix + "make test"
	)

	rows := []struct {
		name string
		// seed runs the rounds before the one under test.
		seed func(o *run)
		want string
	}{
		{
			name: "a panel fix's response follows the panel findings",
			seed: func(o *run) {
				o.recordRoundFindings(panel)
				o.recordFixResponse(t.Context(), fixRequest{Findings: panel, Round: 1}, "kept b.go: TestB covers it")
			},
			want: priorFindingsBlock(panel) + fixResponseBlock("kept b.go: TestB covers it"),
		},
		{
			name: "a verify-red fix leaves the panel fix's response in place",
			seed: func(o *run) {
				o.recordRoundFindings(panel)
				o.recordFixResponse(t.Context(), fixRequest{Findings: panel, Round: 1}, "kept b.go: TestB covers it")
				o.recordRoundFindings(tail)
				o.recordFixResponse(t.Context(), fixRequest{Findings: tail, Round: 2}, "fix(test): correct the expectation")
			},
			want: priorFindingsBlock(panel) + fixResponseBlock("kept b.go: TestB covers it"),
		},
		{
			name: "before any panel verdict the verify fix's response follows the verify findings",
			seed: func(o *run) {
				o.recordRoundFindings(tail)
				o.recordFixResponse(t.Context(), fixRequest{Findings: tail, Round: 1}, "fix(test): correct the expectation")
			},
			want: priorFindingsBlock(tail) + fixResponseBlock("fix(test): correct the expectation"),
		},
		{
			name: "an empty verify fix response clears the earlier verify fix's",
			seed: func(o *run) {
				o.recordRoundFindings(tail)
				o.recordFixResponse(t.Context(), fixRequest{Findings: tail, Round: 1}, "fix(test): correct the expectation")
				o.recordRoundFindings(tail)
				o.recordFixResponse(t.Context(), fixRequest{Findings: tail, Round: 2}, "")
			},
			want: priorFindingsBlock(tail),
		},
		{
			name: "an empty response clears an earlier one",
			seed: func(o *run) {
				o.recordRoundFindings(panel)
				o.recordFixResponse(t.Context(), fixRequest{Findings: panel, Round: 1}, "kept b.go: TestB covers it")
				o.recordRoundFindings(panel)
				o.recordFixResponse(t.Context(), fixRequest{Findings: panel, Round: 2}, "")
			},
			want: priorFindingsBlock(panel),
		},
	}

	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			o := &run{d: Deps{Ops: &fakeOps{}, Cfg: Config{CardID: "CARD-1"}}, body: "Task."}

			tt.seed(o)

			assert.Equal(t, tt.want, o.priorContext(false))
		})
	}
}

// TestFixResponseTextIsSafeToRecord: the finish message is redacted, bounded
// as stored, and cannot open a markdown heading or code fence of its own.
func TestFixResponseTextIsSafeToRecord(t *testing.T) {
	finish := func(msg string) json.RawMessage {
		args, err := json.Marshal(map[string]string{"commit_message": msg})
		require.NoError(t, err)

		return args
	}

	o := &run{d: Deps{Redact: fixResponseRedact}}

	t.Run("redacted", func(t *testing.T) {
		got := o.fixResponseText(finish(fixResponsePushback))

		assert.Equal(t, fixResponseRedact(fixResponsePushback), got)
	})

	t.Run("bounded and marked", func(t *testing.T) {
		got := o.fixResponseText(finish(strings.Repeat("x", 3*fixResponseMaxBytes)))

		assert.LessOrEqual(t, len(got), fixResponseMaxBytes)
		assert.True(t, strings.HasSuffix(got, fixResponseTruncated), "a cut response says so")
	})

	t.Run("bounded after escaping", func(t *testing.T) {
		// Exactly at the bound before escaping; every line grows by one byte.
		got := o.fixResponseText(finish(strings.Repeat("#\n", fixResponseMaxBytes/2)))

		assert.LessOrEqual(t, len(got), fixResponseMaxBytes)
	})

	t.Run("redacted before it is bounded", func(t *testing.T) {
		// The secret straddles the cut: cutting first would leave a prefix of
		// it that the redactor no longer recognizes.
		msg := strings.Repeat("x", fixResponseMaxBytes-len(fixResponseTruncated)-4) + fixResponseSecret +
			strings.Repeat("y", fixResponseMaxBytes)

		assert.NotContains(t, o.fixResponseText(finish(msg)), fixResponseSecret[:4])
	})

	t.Run("headings and fences escaped", func(t *testing.T) {
		got := o.fixResponseText(finish("fix(a): x\n## Plan\n  ### Fix response\n\u00a0## Review Approval\n\v# x\n" +
			"```go\n  ~~~\n\u2003```\nkept b.go"))

		for line := range strings.SplitSeq(got, "\n") {
			opened := strings.TrimLeftFunc(line, unicode.IsSpace)

			for _, markup := range []string{"#", "```", "~~~"} {
				assert.False(t, strings.HasPrefix(opened, markup), "line %q opens %q", line, markup)
			}
		}

		assert.True(t, strings.HasSuffix(got, "\nkept b.go"), "plain lines are kept as they are")
	})

	t.Run("absent", func(t *testing.T) {
		assert.Empty(t, o.fixResponseText(nil))
		assert.Empty(t, o.fixResponseText(finish("   ")))
	})
}

func TestSynthesisEmptyReplyStreakTakesRepairTurn(t *testing.T) {
	client := &planLLM{responses: append(emptyReplies(),
		stopResp(`{"approved":true,"summary":"clean","fix_tier":"simple","fixes":[]}`, 0.01))}
	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{committed: true}, client, reviewerRegistry())
	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "review"}, 0)

	v, err := o.synthesize(context.Background(), "specialist findings", 1, false)

	require.NoError(t, err)
	assert.True(t, v.Approved)
}

// TestReviewPanelReportsNoExclusionForAnUnusedDefault pins that the panel's
// reasoning lookup does not decide replay for the default model: when every
// seat runs a wide-window reviewer-row entry, a narrow default is never
// reported excluded.
func TestReviewPanelReportsNoExclusionForAnUnusedDefault(t *testing.T) {
	cat := reviewerCatalog()
	for i := range cat {
		if strings.HasPrefix(cat[i].ID, "rev/") {
			cat[i].ContextLength = 500_000
		}
	}

	reg := registry.NewRegistryFromParts(cat, registry.Priors{}, nil, nil, "default/model").
		WithRow(registry.RoleReviewer, modelRow(revRow...))

	client := &planLLM{responses: []llm.Response{
		stopResp("Correctness: fine", 0.01),
		stopResp("Design: fine", 0.01),
		stopResp("Security: fine", 0.01),
	}}

	var transcript bytes.Buffer

	d := reviewTestDeps(t, &fakeOps{}, &fakeGit{}, client, reg)
	d.Cfg.ReplayReasoning = true
	d.Cfg.ReasoningEffort = "high"
	d.Emit = events.NewEmitter(nil, &transcript)

	o := newReviewRun(d, cmclient.TaskContext{Title: "Parent", Description: "body", State: "in_progress"}, 0)

	_, err := o.runSpecialists(context.Background(), false)
	require.NoError(t, err)

	client.mu.Lock()
	ran := slices.Clone(client.models)
	client.mu.Unlock()

	require.Len(t, ran, reviewPanelSize)

	for _, m := range ran {
		assert.True(t, strings.HasPrefix(m, "rev/"), "specialist ran on %q, want a wide-window panel model", m)
	}

	for line := range strings.SplitSeq(strings.TrimSpace(transcript.String()), "\n") {
		if line == "" {
			continue
		}

		var ev struct {
			Kind string         `json:"kind"`
			Data map[string]any `json:"data"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &ev), line)

		if ev.Kind == string(events.StateChange) && ev.Data["event"] == "replay_excluded" {
			assert.NotEqual(t, "default/model", ev.Data["model"], "default model never ran in the panel")
		}
	}
}
