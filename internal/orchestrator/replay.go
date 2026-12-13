package orchestrator

import (
	"context"
	"sync"

	"github.com/mhersson/contextmatrix-harness/events"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/llm"
)

// replayMinContextWindow keeps replay to models whose window absorbs the
// reasoning carried on every later request; narrower models, and models whose
// window the run's model list does not give, run without it.
const replayMinContextWindow = 400_000

// replays reports whether a harness run on model sends back each reply's
// reasoning with its later requests. A model the window floor excludes is
// reported once per run.
func (o *run) replays(model string) bool {
	// Replay is a harness-only setting; Claude Code runs have no decision to report.
	if !o.d.Cfg.ReplayReasoning || o.d.Cfg.ClaudeCode {
		return false
	}

	window := o.d.Registry.ContextWindow(model)
	if window >= replayMinContextWindow {
		return true
	}

	o.replayMu.Lock()

	if o.replayExcluded[model] {
		o.replayMu.Unlock()

		return false
	}

	if o.replayExcluded == nil {
		o.replayExcluded = map[string]bool{}
	}

	o.replayExcluded[model] = true
	o.replayMu.Unlock()

	if o.d.Emit != nil {
		reason := "under_window_floor"
		if window == 0 {
			reason = "uncatalogued"
		}

		o.d.Emit.Emit(events.StateChange, map[string]any{
			"event":          "replay_excluded",
			"model":          model,
			"reason":         reason,
			"context_window": window,
		})
	}

	return false
}

// spawnSubagents fans specs out, splitting them by replay decision because the
// harness takes one replay setting per fan-out. effort is every child's Claude
// Code effort, "" for the executor's own. Results keep spec order.
func (o *run) spawnSubagents(ctx context.Context, client llm.LLM, root, effort string, specs []harness.SubagentSpec, opts harness.SubagentOpts) ([]harness.SubagentResult, error) {
	// Replay is a harness-only setting, so Claude Code sends one fan-out: the
	// panel's equal budget share is computed over every spec.
	if o.d.Cfg.ClaudeCode {
		return o.execFanout(ctx, FanoutRequest{Client: client, Root: root, Emit: o.d.Emit, Specs: specs, Opts: opts, Effort: effort})
	}

	var on, off []int

	for i, s := range specs {
		model := s.Model
		if model == "" {
			model = opts.DefaultModel
		}

		if o.replays(model) {
			on = append(on, i)
		} else {
			off = append(off, i)
		}
	}

	if len(on) == 0 || len(off) == 0 {
		opts.ReplayReasoning = len(on) > 0

		return o.execFanout(ctx, FanoutRequest{Client: client, Root: root, Emit: o.d.Emit, Specs: specs, Opts: opts, Effort: effort})
	}

	results := make([]harness.SubagentResult, len(specs))
	errs := make([]error, 2)

	var wg sync.WaitGroup

	for n, idx := range [][]int{on, off} {
		wg.Add(1)

		go func() {
			defer wg.Done()

			sub := make([]harness.SubagentSpec, len(idx))
			for j, i := range idx {
				sub[j] = specs[i]
			}

			side := opts
			side.ReplayReasoning = n == 0

			res, err := o.execFanout(ctx, FanoutRequest{Client: client, Root: root, Emit: o.d.Emit, Specs: sub, Opts: side, Effort: effort})
			errs[n] = err

			for j, i := range idx {
				if j < len(res) {
					results[i] = res[j]
				}
			}
		}()
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	return results, nil
}

// withoutReasoning copies msgs with every ReasoningDetails dropped, leaving
// msgs untouched.
func withoutReasoning(msgs []llm.Message) []llm.Message {
	if len(msgs) == 0 {
		return nil
	}

	out := make([]llm.Message, len(msgs))
	copy(out, msgs)

	for i := range out {
		out[i].ReasoningDetails = nil
	}

	return out
}
