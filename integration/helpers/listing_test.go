package helpers

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func listingServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("name") {
		case "broken":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"LIKE pattern"}`))
		case "leaky":
			_, _ = w.Write([]byte(`[]` + "\n" + `22025`))
		default:
			if r.Header.Get("Authorization") == "Bearer tok" {
				w.Header().Set("X-Auth", "yes")
			}
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestGetListingCapturesAnswer(t *testing.T) {
	t.Parallel()
	base := listingServer(t)
	got := GetListing(t, base+"/tables?name=x", "tok")
	require.Equal(t, http.StatusOK, got.Status)
	require.Equal(t, "application/json", got.ContentType)
	require.JSONEq(t, "[]", string(got.Body))
	require.Equal(t, http.StatusBadRequest, GetListing(t, base+"/tables?name=broken", "").Status)
}

func TestAssertReadsAsMissAcceptsEqualAnswers(t *testing.T) {
	t.Parallel()
	AssertReadsAsMiss(t, ListingPair{
		Description: "two empty answers",
		Base:        listingServer(t),
		Token:       "tok",
		Path:        "/tables",
		Hit:         url.Values{"name": {"a"}},
		Miss:        url.Values{"name": {"b"}},
	})
}

func TestListingDriverTextIsForbidden(t *testing.T) {
	t.Parallel()
	require.Contains(t, ListingDriverText, "22025")
	require.Contains(t, ListingDriverText, "Error 3141")
}
