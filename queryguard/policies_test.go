package queryguard

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A policy set is empty only when neither the default nor any override enforces
// a rule; a single enforcing override is enough to require guarding.
func TestPoliciesIsZero(t *testing.T) {
	t.Parallel()

	require.True(t, Policies{}.IsZero())
	require.True(t, Policies{Databases: map[string]Policy{"a": {}}}.IsZero())
	require.False(t, Policies{Default: Policy{MaxCost: 1}}.IsZero())
	require.False(t, Policies{Databases: map[string]Policy{"a": {RejectSeqScan: true}}}.IsZero())
}
