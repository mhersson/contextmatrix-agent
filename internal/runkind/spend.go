package runkind

import (
	"context"

	"github.com/mhersson/contextmatrix-agent/internal/orchestrator"
	"github.com/mhersson/contextmatrix-harness/harness"
	"github.com/mhersson/contextmatrix-harness/llm"
	protocol "github.com/mhersson/contextmatrix-protocol"
)

// meteredClient enforces a run kind's own ceiling: a run kind has no MCP key,
// so nothing else prices its calls.
type meteredClient struct {
	next   llm.LLM
	ledger *orchestrator.Ledger
	prices map[string]protocol.ModelInfo
}

// newMeteredClient lists prices from the payload's model list, keyed by slug.
func newMeteredClient(next llm.LLM, maxUSD float64, sel *protocol.SelectionContext) *meteredClient {
	prices := map[string]protocol.ModelInfo{}

	if sel != nil {
		for _, m := range sel.Models {
			prices[m.Slug] = m
		}
	}

	return &meteredClient{next: next, ledger: orchestrator.NewLedger(maxUSD, 0), prices: prices}
}

func (m *meteredClient) Send(ctx context.Context, req llm.Request) (llm.Response, error) {
	if err := m.ledger.Check(); err != nil {
		return llm.Response{}, err
	}

	resp, err := m.next.Send(ctx, req)

	return m.charge(req, resp, err)
}

func (m *meteredClient) SendStream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	if err := m.ledger.Check(); err != nil {
		return llm.Response{}, err
	}

	resp, err := m.next.SendStream(ctx, req, onDelta)

	return m.charge(req, resp, err)
}

func (m *meteredClient) charge(req llm.Request, resp llm.Response, err error) (llm.Response, error) {
	if err != nil {
		return resp, err
	}

	c, listed := m.prices[req.Model]
	m.ledger.Spend(callCost(resp.Usage, c.PromptPricePerTok, c.CompletionPricePerTok, listed))

	return resp, nil
}

// callCost prices one call: the gateway's cost when reported, else the list
// price of a listed model, else 0, so the ceiling cannot bind for that call.
func callCost(u llm.Usage, prompt, completion float64, listed bool) float64 {
	if u.Cost > 0 {
		return u.Cost
	}

	if !listed {
		return 0
	}

	// Cache tokens are priced as plain input: an upper bound, never an undercount.
	in, cacheRead, cacheCreation := u.Buckets()

	return float64(in+cacheRead+cacheCreation)*prompt + float64(u.CompletionTokens)*completion
}

// usageRow is the terminal status's row for one model. On the endpoint the
// cost is the gateway's sum only, so ContextMatrix applies its own estimate
// when the gateway reported none; on Claude Code it is Claude Code's
// API-equivalent figure, never billed money.
func usageRow(model string, res harness.Result, claudeCode bool, windows []protocol.SubscriptionUsage) protocol.RunUsage {
	row := protocol.RunUsage{Model: model, LogTokenUsage: protocol.LogTokenUsage{
		InputTokens:       res.PromptTokens,
		OutputTokens:      res.CompletionTokens,
		CacheReadTokens:   res.CacheReadTokens,
		CacheCreateTokens: res.CacheCreationTokens,
		CostUSD:           res.TotalCostUSD,
	}}

	if claudeCode {
		row.CostBasis = protocol.CostBasisSubscription
		row.Subscription = windows
	}

	return row
}
