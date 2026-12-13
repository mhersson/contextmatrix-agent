package registry

import (
	"slices"

	protocol "github.com/mhersson/contextmatrix-protocol"
)

// RoleOrchestrator is the orchestrator row's role. It exists only on the
// agent side: the protocol's role vocabulary has coder and reviewer only.
const RoleOrchestrator Role = "orchestrator"

// Row, RowEffort, Usable, Walk, Seats, Default and DefaultUsable, like Has and
// ContextWindow, are safe on a nil *Registry, which reads as no rows and
// nothing known about any model.

// Row is the role's model row in the operator's order, nil when the role has
// none: no rows sent, the role omitted, or a null or empty list.
func (r *Registry) Row(role Role) []string {
	row := r.row(role)
	if len(row.Models) == 0 {
		return nil
	}

	return slices.Clone(row.Models)
}

// RowEffort is the effort of the role's row on Claude Code; "" on the
// endpoint, for a role with no row, or for a row that sets none.
func (r *Registry) RowEffort(role Role) string {
	if r == nil || !r.claudeCode {
		return ""
	}

	row := r.row(role)
	if len(row.Models) == 0 {
		return ""
	}

	return row.Effort
}

func (r *Registry) row(role Role) protocol.ModelRow {
	if r == nil {
		return protocol.ModelRow{}
	}

	switch role {
	case RoleOrchestrator:
		return r.rows.Orchestrator
	case RoleCoder:
		return r.rows.Coder
	case RoleReviewer:
		return r.rows.Reviewer
	default:
		return protocol.ModelRow{}
	}
}

// Usable reports whether a row entry may run: it is not in skip (excluded in
// this run), not blacklisted and not absent from a non-empty model list (both
// endpoint only), and its known window holds estTokens. A window of 0 is
// unknown and fits; estTokens <= 0 skips the window check. An empty model list
// means the list could not be loaded, so nothing counts as not served.
func (r *Registry) Usable(model string, skip map[string]bool, estTokens int) bool {
	if model == "" || skip[model] {
		return false
	}

	if r == nil {
		return true
	}

	if !r.claudeCode {
		if r.blacklist[model] {
			return false
		}

		if len(r.models) > 0 && !r.Has(model) {
			return false
		}
	}

	if estTokens > 0 {
		if w := r.ContextWindow(model); w > 0 && w < estTokens {
			return false
		}
	}

	return true
}

// Walk takes the first usable entry of the role's row at or after from,
// which is clamped into the row. ok is false when the role has no row or no
// usable entry is left; idx is the entry's position in the row.
func (r *Registry) Walk(role Role, from int, skip map[string]bool, estTokens int) (model string, idx int, ok bool) {
	row := r.row(role).Models

	for i := ClampPos(from, len(row)); i < len(row); i++ {
		if r.Usable(row[i], skip, estTokens) {
			return row[i], i, true
		}
	}

	return "", 0, false
}

// Seats fills n seats from the role's row: the usable entries not in avoid, in
// row order, repeated in order when there are fewer than n, every repeat of a
// seated model flagged Duplicate. An avoid entry is seated only when no other
// entry is usable, and then broke is true. No usable entry gives no seats.
func (r *Registry) Seats(role Role, n int, avoid, skip map[string]bool, estTokens int) (seats []Pick, broke bool) {
	if n <= 0 {
		return nil, false
	}

	var preferred, avoided []string

	for _, m := range r.row(role).Models {
		switch {
		case !r.Usable(m, skip, estTokens):
		case avoid[m]:
			avoided = append(avoided, m)
		default:
			preferred = append(preferred, m)
		}
	}

	pool := preferred
	if len(pool) == 0 {
		pool, broke = avoided, len(avoided) > 0
	}

	if len(pool) == 0 {
		return nil, false
	}

	seated := make(map[string]bool, len(pool))
	seats = make([]Pick, 0, n)

	for i := range n {
		m := pool[i%len(pool)]

		seats = append(seats, Pick{
			ModelSpec: ModelSpec{Model: m, ContextWindow: r.ContextWindow(m)},
			Role:      role,
			Source:    SourceRow,
			Duplicate: seated[m],
			OK:        true,
		})

		seated[m] = true
	}

	return seats, broke
}

// Default is the channel default the registry was built with (the payload
// model, else the serve default, else the compiled-in one); "" on a nil
// registry.
func (r *Registry) Default() string {
	if r == nil {
		return ""
	}

	return r.capable
}

// DefaultUsable reports whether the channel default may run: it is not in skip
// and, on the endpoint, not blacklisted. It is never skipped as not served or
// for its window. A nil registry does not know the default, so it returns true
// and skip cannot bar it.
func (r *Registry) DefaultUsable(skip map[string]bool) bool {
	if r == nil {
		return true
	}

	if r.capable == "" || skip[r.capable] {
		return false
	}

	return r.claudeCode || !r.blacklist[r.capable]
}

// ClampPos clamps a saved row position into a row of n entries: a negative
// position is 0, one past the end is the last entry, and an empty row is 0.
func ClampPos(pos, n int) int {
	switch {
	case n <= 0 || pos < 0:
		return 0
	case pos >= n:
		return n - 1
	default:
		return pos
	}
}

// WithRows returns a copy of the registry with rows set; the receiver is
// unchanged. Production rows come from FromSelection; this is for tests.
func (r *Registry) WithRows(rows protocol.ModelRows) *Registry {
	c := *r
	c.rows = cloneRows(rows)

	return &c
}

// WithRow returns a copy of the registry with only role's row replaced; the
// other roles keep theirs, and the receiver is unchanged. An empty row clears
// the role's row, and an unknown role changes nothing. This is for tests.
func (r *Registry) WithRow(role Role, row protocol.ModelRow) *Registry {
	c := *r
	c.rows = cloneRows(r.rows)
	row.Models = slices.Clone(row.Models)

	switch role {
	case RoleOrchestrator:
		c.rows.Orchestrator = row
	case RoleCoder:
		c.rows.Coder = row
	case RoleReviewer:
		c.rows.Reviewer = row
	}

	return &c
}

func cloneRows(rows protocol.ModelRows) protocol.ModelRows {
	rows.Orchestrator.Models = slices.Clone(rows.Orchestrator.Models)
	rows.Coder.Models = slices.Clone(rows.Coder.Models)
	rows.Reviewer.Models = slices.Clone(rows.Reviewer.Models)

	return rows
}
