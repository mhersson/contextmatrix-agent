package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/mhersson/contextmatrix-agent/internal/cmclient"
	"github.com/mhersson/contextmatrix-agent/internal/registry"
	"github.com/mhersson/contextmatrix-harness/events"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/llm"
	"github.com/mhersson/contextmatrix-harness/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replayedThinking is one reasoning block as a provider returns it.
var replayedThinking = json.RawMessage(`[{"type":"reasoning.text","text":"weigh the options","signature":"c2ln","index":0}]`)

// replayTestRegistry catalogues models on both sides of replayMinContextWindow.
func replayTestRegistry() *registry.Registry {
	return registry.NewRegistryFromParts(llm.Catalog{
		{ID: "wide/model", ContextLength: 1_048_576, SupportedParameters: []string{"tools"}},
		{ID: "other/model", ContextLength: 1_048_576, SupportedParameters: []string{"tools"}},
		{ID: "edge/model", ContextLength: 400_000, SupportedParameters: []string{"tools"}},
		{ID: "narrow/model", ContextLength: 262_144, SupportedParameters: []string{"tools"}},
	}, registry.Priors{}, nil, nil, "wide/model")
}

// thinkingToolCall reasons, then calls a tool no registry has, so the run
// takes a second turn whose request carries this reply back.
func thinkingToolCall() llm.Response {
	return llm.Response{
		FinishReason:     "tool_calls",
		ReasoningDetails: replayedThinking,
		Provider:         "Provider A",
		ToolCalls: []llm.ToolCall{{
			ID: "c1", Type: "function",
			Function: llm.FunctionCall{Name: "nope", Arguments: "{}"},
		}},
	}
}

// assistantDetails is the reasoning of the first assistant message in msgs.
func assistantDetails(msgs []llm.Message) json.RawMessage {
	for _, m := range msgs {
		if m.Role == "assistant" {
			return m.ReasoningDetails
		}
	}

	return nil
}

// modelLLM answers each model from its own script, so concurrent children
// stay deterministic, and records each model's requests.
type modelLLM struct {
	mu      sync.Mutex
	scripts map[string][]llm.Response
	seen    map[string][][]llm.Message
}

func (m *modelLLM) Send(ctx context.Context, req llm.Request) (llm.Response, error) {
	return m.SendStream(ctx, req, nil)
}

func (m *modelLLM) SendStream(_ context.Context, req llm.Request, _ func(llm.Delta)) (llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	n := len(m.seen[req.Model])
	m.seen[req.Model] = append(m.seen[req.Model], req.Messages)

	if script := m.scripts[req.Model]; n < len(script) {
		return script[n], nil
	}

	return stopResp("done", 0), nil
}

func replayRun(client llm.LLM, on bool) *run {
	d := planTestDeps(&fakeOps{}, client)
	d.Registry = replayTestRegistry()
	d.Cfg.ReplayReasoning = on

	return newRun(context.Background(), d, cmclient.TaskContext{})
}

func TestReplaysByModel(t *testing.T) {
	tests := []struct {
		name  string
		on    bool
		model string
		want  bool
	}{
		{"on, wide window", true, "wide/model", true},
		{"off", false, "wide/model", false},
		{"on, at the floor", true, "edge/model", true},
		{"on, under the floor", true, "narrow/model", false},
		{"on, uncatalogued", true, "ghost/model", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := replayRun(&planLLM{}, tt.on)

			assert.Equal(t, tt.want, o.replays(tt.model))
			assert.Equal(t, tt.want, o.harnessConfig(tt.model).ReplayReasoning, "every phase run takes the decision from harnessConfig")
		})
	}
}

func TestRunModelReplaysReasoningOnTheWire(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("replay=%t", on), func(t *testing.T) {
			client := &planLLM{responses: []llm.Response{thinkingToolCall(), stopResp("done", 0)}}
			o := replayRun(client, on)

			_, _, err := o.runModel(t.Context(), tools.NewRegistry(), "task", "wide/model", "")
			require.NoError(t, err)

			got := assistantDetails(client.messagesOf(1))
			if on {
				assert.Equal(t, replayedThinking, got, "the second request carries the first reply's reasoning")
			} else {
				assert.Empty(t, got, "off sends none")
			}
		})
	}
}

func TestSpawnSubagentsReplaysPerChildModel(t *testing.T) {
	tests := []struct {
		name   string
		models []string
		replay []bool // per model: whether its second request carries the reasoning
	}{
		{"mixed", []string{"wide/model", "narrow/model", "ghost/model"}, []bool{true, false, false}},
		{"every child wide", []string{"wide/model", "other/model"}, []bool{true, true}},
		{"every child narrow", []string{"narrow/model", "ghost/model"}, []bool{false, false}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &modelLLM{scripts: map[string][]llm.Response{}, seen: map[string][][]llm.Message{}}
			specs := make([]harness.SubagentSpec, len(tt.models))

			for i, m := range tt.models {
				client.scripts[m] = []llm.Response{thinkingToolCall(), stopResp("review by "+m, 0)}
				specs[i] = harness.SubagentSpec{Role: m, Prompt: "review", Model: m, MaxTurns: 4}
			}

			o := replayRun(client, true)

			results, err := o.spawnSubagents(t.Context(), client, t.TempDir(), "", specs, harness.SubagentOpts{})
			require.NoError(t, err)
			require.Len(t, results, len(tt.models))

			for i, m := range tt.models {
				assert.Equal(t, m, results[i].Role, "results keep spec order")
				assert.Equal(t, "review by "+m, results[i].Output)
				require.Len(t, client.seen[m], 2, "%s took two turns", m)

				got := assistantDetails(client.seen[m][1])
				if tt.replay[i] {
					assert.Equal(t, replayedThinking, got, "%s replays its reasoning", m)
				} else {
					assert.Empty(t, got, "%s gets none", m)
				}
			}
		})
	}
}

func TestSpawnSubagentsFanOutCount(t *testing.T) {
	tests := []struct {
		name   string
		on     bool
		models []string
		want   int
	}{
		{"replay off: one fan-out as today", false, []string{"wide/model", "narrow/model"}, 1},
		{"every child replays: one fan-out", true, []string{"wide/model", "other/model"}, 1},
		{"children differ: one fan-out per side", true, []string{"wide/model", "narrow/model"}, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var transcript bytes.Buffer

			client := &modelLLM{scripts: map[string][]llm.Response{}, seen: map[string][][]llm.Message{}}
			o := replayRun(client, tt.on)
			o.d.Emit = events.NewEmitter(nil, &transcript)

			specs := make([]harness.SubagentSpec, len(tt.models))
			for i, m := range tt.models {
				specs[i] = harness.SubagentSpec{Role: m, Prompt: "review", Model: m}
			}

			_, err := o.spawnSubagents(t.Context(), client, t.TempDir(), "", specs, harness.SubagentOpts{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, strings.Count(transcript.String(), `"spawn_subagents"`))
		})
	}
}

// replayExclusions returns the data of every replay_excluded state change in a
// JSON-lines transcript.
func replayExclusions(t *testing.T, transcript string) []map[string]any {
	t.Helper()

	var out []map[string]any

	for line := range strings.SplitSeq(strings.TrimSpace(transcript), "\n") {
		if line == "" {
			continue
		}

		var ev events.Event
		require.NoError(t, json.Unmarshal([]byte(line), &ev))

		if ev.Kind == events.StateChange && ev.Data["event"] == "replay_excluded" {
			out = append(out, ev.Data)
		}
	}

	return out
}

func TestReplayExclusionReported(t *testing.T) {
	t.Run("harnessConfig", func(t *testing.T) {
		for _, on := range []bool{true, false} {
			t.Run(fmt.Sprintf("replay=%t", on), func(t *testing.T) {
				var transcript bytes.Buffer

				o := replayRun(&planLLM{}, on)
				o.d.Emit = events.NewEmitter(nil, &transcript)

				for _, m := range []string{"narrow/model", "ghost/model", "narrow/model", "wide/model", "edge/model"} {
					o.harnessConfig(m)
				}

				got := replayExclusions(t, transcript.String())
				if !on {
					assert.Empty(t, got)

					return
				}

				require.Len(t, got, 2)
				assert.Equal(t, "narrow/model", got[0]["model"])
				assert.Equal(t, "under_window_floor", got[0]["reason"])
				assert.EqualValues(t, 262_144, got[0]["context_window"])
				assert.Equal(t, "ghost/model", got[1]["model"])
				assert.Equal(t, "uncatalogued", got[1]["reason"])
				assert.EqualValues(t, 0, got[1]["context_window"])
			})
		}
	})

	t.Run("concurrent calls report once", func(t *testing.T) {
		var transcript bytes.Buffer

		o := replayRun(&planLLM{}, true)
		o.d.Emit = events.NewEmitter(nil, &transcript)

		var wg sync.WaitGroup

		for range 16 {
			wg.Add(1)

			go func() {
				defer wg.Done()

				assert.False(t, o.replays("narrow/model"))
			}()
		}

		wg.Wait()

		assert.Len(t, replayExclusions(t, transcript.String()), 1)
	})
}

func TestReplayDecisionSkippedInClaudeCodeMode(t *testing.T) {
	var transcript bytes.Buffer

	o := replayRun(&planLLM{}, true)
	o.d.Cfg.ClaudeCode = true
	o.d.Emit = events.NewEmitter(nil, &transcript)

	for _, m := range []string{"narrow/model", "ghost/model"} {
		assert.False(t, o.replays(m))
		assert.False(t, o.harnessConfig(m).ReplayReasoning)
	}

	assert.Empty(t, replayExclusions(t, transcript.String()))
}

func TestSpawnSubagentsFansOutThroughTheExecutor(t *testing.T) {
	rec := &recordingExec{}
	o := replayRun(&planLLM{}, true)
	o.d.Executor = rec

	specs := []harness.SubagentSpec{
		{Role: "a", Model: "wide/model"},
		{Role: "b", Model: "narrow/model"},
		{Role: "c", Model: "wide/model"},
	}

	results, err := o.spawnSubagents(t.Context(), &planLLM{}, "/ws/main", "high", specs, harness.SubagentOpts{})
	require.NoError(t, err)
	require.Len(t, rec.fanouts, 2, "the replay split sends one fan-out per side")

	var roles []string

	for _, f := range rec.fanouts {
		assert.Equal(t, "/ws/main", f.Root)
		assert.Equal(t, "high", f.Effort, "both halves of a split carry the effort")

		for _, s := range f.Specs {
			roles = append(roles, s.Role)
		}
	}

	assert.ElementsMatch(t, []string{"a", "b", "c"}, roles)
	require.Len(t, results, 3)
	assert.Equal(t, "a", results[0].Role)
	assert.Equal(t, "b", results[1].Role)
	assert.Equal(t, "c", results[2].Role)
}

func TestSpawnSubagentsClaudeCodeSendsOneFanout(t *testing.T) {
	rec := &recordingExec{}
	o := replayRun(&planLLM{}, true)
	o.d.Executor = rec
	o.d.Cfg.ClaudeCode = true

	specs := []harness.SubagentSpec{
		{Role: "a", Model: "wide/model"},
		{Role: "b", Model: "narrow/model"},
		{Role: "c", Model: "wide/model"},
	}

	results, err := o.spawnSubagents(t.Context(), &planLLM{}, "/ws/main", "high", specs, harness.SubagentOpts{})
	require.NoError(t, err)
	require.Len(t, rec.fanouts, 1)
	assert.Len(t, rec.fanouts[0].Specs, 3)
	assert.Equal(t, "high", rec.fanouts[0].Effort)

	var roles []string
	for _, r := range results {
		roles = append(roles, r.Role)
	}

	assert.Equal(t, []string{"a", "b", "c"}, roles)
}
