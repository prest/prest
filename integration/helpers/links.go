package helpers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	// linkHeader carries the next page of a paged read.
	linkHeader = "Link"
	// listingTries bounds the walks of a catalog that other tests change.
	listingTries = 10
)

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

// WalkListing walks a catalog listing by its links and requires every entry of
// the unpaged listing that compare accepts, and none twice. Page numbers shift
// when another test creates or drops a table during the walk, so a walk that
// does not match is tried again. A fault of the server fails every try.
func WalkListing(t testing.TB, target string, size, maxPages int, compare func(row string) bool) []Answer {
	t.Helper()
	for try := 1; ; try++ {
		answers := WalkLinks(t, target+"?_page_size="+strconv.Itoa(size), "", maxPages)
		whole := Fetch(t, http.MethodGet, target, "", nil, nil)
		require.Equal(t, http.StatusOK, whole.Status, "%s: %.300s", target, whole.Body)
		problem := listingProblem(t, answers, whole, compare)
		if problem == "" {
			return answers
		}
		require.Less(t, try, listingTries, "%s: %s", target, problem)
	}
}

func listingProblem(t testing.TB, answers []Answer, whole Answer, compare func(row string) bool) string {
	t.Helper()
	seen := map[string]bool{}
	for i, a := range answers {
		page := rawRows(t, a)
		if len(page) == 0 {
			return fmt.Sprintf("page %d is empty", i+1)
		}
		for _, row := range page {
			if seen[row] {
				return "listed twice: " + row
			}
			seen[row] = true
		}
	}
	for _, row := range rawRows(t, whole) {
		if compare(row) && !seen[row] {
			return "walk missed " + row
		}
	}
	return ""
}

func rawRows(t testing.TB, a Answer) []string {
	t.Helper()
	var rows []json.RawMessage
	require.NoError(t, json.Unmarshal(a.Body, &rows), "%.300s", a.Body)
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = string(row)
	}
	return out
}
