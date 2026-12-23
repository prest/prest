package timescaledb_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
)

// TestTimescaleListingOrAnchorIsNoOracle: on TimescaleDB, /tables with an _or
// filter that keeps the visible hypertable sensor_data in one branch and
// carries a LIKE trap on the hidden prest_users in the other must answer like
// the same request with a missing name (zqzq).
// Expected: same status, Content-Type and body, both listing sensor_data, no
// driver text. On the pre-fix tree the hit answers [] and the miss lists it.
func TestTimescaleListingOrAnchorIsNoOracle(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	orFilter := func(prefix string) url.Values {
		return url.Values{"_or": {"c.relname=$eq.sensor_data OR c.relname=$like." + prefix + "%\\"}}
	}
	hit := helpers.GetListing(t, base+"/tables?"+orFilter("prest_user").Encode(), "")
	miss := helpers.GetListing(t, base+"/tables?"+orFilter("zqzq").Encode(), "")
	require.Equal(t, miss.Status, hit.Status, "hit body "+string(hit.Body)+" miss body "+string(miss.Body))
	require.Equal(t, miss.ContentType, hit.ContentType)
	require.JSONEq(t, string(miss.Body), string(hit.Body))
	require.Equal(t, http.StatusOK, miss.Status, string(miss.Body))
	require.Contains(t, string(miss.Body), `"sensor_data"`)
	require.Contains(t, string(hit.Body), `"sensor_data"`)
	for _, word := range helpers.ListingDriverText {
		require.NotContains(t, string(hit.Body), word)
		require.NotContains(t, string(miss.Body), word)
	}
}

// TestTimescaleListingFilterErrorsReadAsMiss: on TimescaleDB, /tables with a
// LIKE-with-trailing-escape filter on the reserved prest_users table must
// answer like the same filter on a missing table (200 "[]").
func TestTimescaleListingFilterErrorsReadAsMiss(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)
	helpers.AssertReadsAsMiss(t, helpers.ListingPair{
		Description: "TimescaleDB /tables on reserved prest_users: hidden name reads as the missing name, 200 []",
		Base:        base, Path: "/tables",
		Hit:  url.Values{"relname": {"$like.prest_users%\\"}},
		Miss: url.Values{"relname": {"$like.prest_userz%\\"}},
	})
}
