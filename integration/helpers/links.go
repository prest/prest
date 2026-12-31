package helpers

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// linkHeader carries the next page of a paged read.
const linkHeader = "Link"

// NextLink returns the target of the answer's rel="next" link, as sent. It is
// empty unless the answer has exactly one Link value and that value is one.
func NextLink(a Answer) string {
	values := a.Header.Values(linkHeader)
	if len(values) != 1 {
		return ""
	}
	target, ok := strings.CutPrefix(values[0], "<")
	if !ok {
		return ""
	}
	target, params, ok := strings.Cut(target, ">")
	if !ok || strings.TrimSpace(params) != `; rel="next"` {
		return ""
	}
	return target
}

// WalkLinks reads first and follows each next link, resolved against the URL
// that answered it, until an answer has none. It fails on a status other than
// 200, on a Link header that is not one next link, and when a link is left
// after maxPages answers.
func WalkLinks(t testing.TB, first, token string, maxPages int) []Answer {
	t.Helper()
	at, err := url.Parse(first)
	require.NoError(t, err)

	var answers []Answer
	for len(answers) < maxPages {
		a := Fetch(t, http.MethodGet, at.String(), token, nil, nil)
		require.Equal(t, http.StatusOK, a.Status, "%s: %.300s", at, a.Body)
		answers = append(answers, a)
		if len(a.Header.Values(linkHeader)) == 0 {
			return answers
		}
		next := NextLink(a)
		require.NotEmpty(t, next, "%s: Link %q", at, a.Header.Values(linkHeader))
		ref, err := url.Parse(next)
		require.NoError(t, err)
		at = at.ResolveReference(ref)
	}
	t.Fatalf("still linked after %d pages", maxPages)
	return nil
}
