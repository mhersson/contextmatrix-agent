package registry

import protocol "github.com/mhersson/contextmatrix-protocol"

// FromSelection builds the registry CM's SelectionContext describes for a run
// on the endpoint or, with claudeCode, on Claude Code: the rows, the model
// list and the blacklist. capable is the channel default. A nil sc is an empty
// selection: no rows and nothing listed.
func FromSelection(sc *protocol.SelectionContext, capable string, claudeCode bool) *Registry {
	r := &Registry{claudeCode: claudeCode, capable: capable}

	if sc != nil {
		if sc.Rows != nil {
			r.rows = cloneRows(*sc.Rows)
		}

		r.models = modelIndex(sc.Models)
		r.blacklist = blacklistSet(sc.Blacklist)
	}

	return r
}
