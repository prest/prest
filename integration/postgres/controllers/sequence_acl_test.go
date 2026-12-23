package controllers_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prest/prest/v2/integration/helpers"
	"github.com/prest/prest/v2/integration/testutils"
)

// reservedSequences are the implicit sequence of the reserved prest_users
// table (testdata/schema.sql: prest_users(id serial, ...)) in two spellings.
var reservedSequences = []string{"prest_users_id_seq", "PREST_USERS_ID_SEQ"}

// listedNames decodes a JSON array of row objects and returns every string
// value found under the "name" key, so assertions compare decoded names and
// not substrings of the raw body.
func listedNames(rows []map[string]any) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if name, ok := row["name"].(string); ok {
			out = append(out, name)
		}
	}
	return out
}

func requireNoReservedObject(t *testing.T, names []string, description string) {
	t.Helper()
	for _, name := range names {
		require.False(t, strings.EqualFold(name, "prest_users"),
			"%s: reserved table listed (names: %v)", description, names)
		require.False(t, strings.EqualFold(name, "prest_users_id_seq"),
			"%s: reserved sequence listed (names: %v)", description, names)
	}
}

// TestCRUDReadOfReservedSequenceIsDenied: the implicit sequence of a reserved
// table is a reserved object. Expected: a CRUD read answers 401 on the open
// server and on the auth server with a token, and neither the table nor its
// sequence appears in the catalog listings, with names decoded.
func TestCRUDReadOfReservedSequenceIsDenied(t *testing.T) {
	t.Parallel()
	base := helpers.ServerURL(t)

	for _, seq := range reservedSequences {
		// GET on the reserved sequence, open server (access.restrict=false).
		// Expected 401: the sequence is denied like its table, in any case.
		testutils.DoRequest(
			t, base+"/prest-test/public/"+seq,
			nil, http.MethodGet, http.StatusUnauthorized,
			"ReservedSequenceDenied "+seq, "authorization required")
	}

	// Catalog listings on the open server.
	// Expected 200 and no decoded name equal to prest_users or its sequence.
	for _, tc := range []struct {
		description string
		path        string
	}{
		{"GET /tables filtered on the prest prefix hides the reserved table and sequence", "/tables?c.relname=$like.prest%25"},
		{"GET /prest-test/public hides the reserved table and sequence", "/prest-test/public"},
	} {
		var rows []map[string]any
		testutils.DoRequestJSON(
			t, base+tc.path, nil, http.MethodGet, http.StatusOK, tc.description, &rows)
		requireNoReservedObject(t, listedNames(rows), tc.description)
	}

	// The same read with a valid token on the auth server.
	// Expected 401: a token does not unlock a reserved object.
	authBase := helpers.AuthServerURL(t)
	token := helpers.LoginToken(t, authBase, "test@postgres.rest", "123456")
	for _, seq := range reservedSequences {
		helpers.DoAuthRequest(
			t, authBase+"/prest-test/public/"+seq,
			nil, http.MethodGet, token, http.StatusUnauthorized,
			"ReservedSequenceDeniedWithToken "+seq)
	}
}
