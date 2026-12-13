package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFromSelectionNilIsAnEmptySelection(t *testing.T) {
	r := FromSelection(nil, "capable/default", false)

	assert.Equal(t, "capable/default", r.Default())
	assert.True(t, r.DefaultUsable(nil))

	for _, role := range []Role{RoleOrchestrator, RoleCoder, RoleReviewer} {
		assert.Nil(t, r.Row(role), role)
	}

	assert.False(t, r.Has("capable/default"), "nothing is listed")
	assert.True(t, r.Usable("any/model", nil, 50000), "an empty model list bars nothing as not served")
}
