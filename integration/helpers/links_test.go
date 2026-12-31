package helpers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// linkServer serves the pages 1..pages of one path, each but the last with a
// relative next link, and records every request URI.
func linkServer(t *testing.T, pages int, seen *[]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, r.URL.RequestURI()+" "+r.Header.Get("Authorization"))
		page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
		page = max(page, 1)
		if page < pages {
			w.Header().Set("Link", fmt.Sprintf(`<?_page=%d&q=a%%26b>; rel="next"`, page+1))
		}
		_, _ = fmt.Fprintf(w, `[{"id":%d}]`, page)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// failTB records the failure of a helper instead of failing the test.
type failTB struct {
	testing.TB
	failed bool
}

func (f *failTB) Helper()               {}
func (f *failTB) Errorf(string, ...any) { f.failed = true }
func (f *failTB) Fatalf(string, ...any) { f.FailNow() }
func (f *failTB) FailNow() {
	f.failed = true
	runtime.Goexit()
}

// fails reports whether fn failed the testing.TB it was given.
func fails(t *testing.T, fn func(testing.TB)) bool {
	f := &failTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(f)
	}()
	<-done
	return f.failed
}

func TestWalkLinks(t *testing.T) {
	t.Parallel()

	t.Run("relative links resolve against the request and the walk ends without one", func(t *testing.T) {
		t.Parallel()
		var seen []string
		url := linkServer(t, 3, &seen)

		// Test a walk of three pages with a token.
		// Expected every answer in order, the query of each link on the same
		// path, and the token on every request.
		answers := WalkLinks(t, url+"/db/public/items?_page_size=1", "tok", 3)

		require.Len(t, answers, 3)
		for i, a := range answers {
			require.Equal(t, []int{i + 1}, Ints(t, a.Rows(t), "id"))
		}
		require.Equal(t, []string{
			"/db/public/items?_page_size=1 Bearer tok",
			"/db/public/items?_page=2&q=a%26b Bearer tok",
			"/db/public/items?_page=3&q=a%26b Bearer tok",
		}, seen)
	})

	t.Run("an answer without a link is the only page", func(t *testing.T) {
		t.Parallel()
		var seen []string
		url := linkServer(t, 1, &seen)

		// Test a read that has no next page. Expected one answer.
		require.Len(t, WalkLinks(t, url+"/t", "", 1), 1)
	})

	t.Run("more pages than the limit fail", func(t *testing.T) {
		t.Parallel()
		var seen []string
		url := linkServer(t, 3, &seen)

		// Test a walk of three pages limited to two. Expected a failure after
		// two requests, so a link that loops cannot hang a test.
		require.True(t, fails(t, func(tb testing.TB) { WalkLinks(tb, url+"/t", "", 2) }))
		require.Len(t, seen, 2)
	})

	bad := []struct {
		description string
		status      int
		links       []string
	}{
		{"two Link values fail the walk", http.StatusOK, []string{`<?a=1>; rel="next"`, `<?a=2>; rel="next"`}},
		{"a Link without rel=next fails the walk", http.StatusOK, []string{`<?a=1>; rel="prev"`}},
		{"a status other than 200 fails the walk", http.StatusBadRequest, nil},
	}
	for _, tc := range bad {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, l := range tc.links {
					w.Header().Add("Link", l)
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)
			require.True(t, fails(t, func(tb testing.TB) { WalkLinks(tb, srv.URL, "", 3) }))
		})
	}
}

// shiftingListing serves one entry a page. Each walk, counted by its first page,
// gets the next of walks; the last one repeats. The unpaged listing is whole.
func shiftingListing(t *testing.T, walks [][]string, whole string) (string, *int) {
	t.Helper()
	walk := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			_, _ = fmt.Fprint(w, whole)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("_page"))
		page = max(page, 1)
		if page == 1 {
			walk++
		}
		pages := walks[min(walk, len(walks))-1]
		if page < len(pages) {
			w.Header().Set("Link", fmt.Sprintf(`<?_page=%d>; rel="next"`, page+1))
		}
		_, _ = fmt.Fprint(w, pages[page-1])
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &walk
}

func TestWalkListing(t *testing.T) {
	t.Parallel()
	good := []string{`["a"]`, `["b"]`}
	compared := func(row string) bool { return row != `"zz_other"` }

	cases := []struct {
		description string
		walks       [][]string
		tries       int
		failed      bool
	}{
		{"a complete walk is accepted at once", [][]string{good}, 1, false},
		{"a walk that a table change disturbs is tried again", [][]string{{`["a"]`, `["a"]`}, {`["a"]`, `[]`}, {`["a"]`}, good}, 4, false},
		{"an entry missing from every walk fails", [][]string{{`["a"]`}}, listingTries, true},
		{"an entry listed twice in every walk fails", [][]string{{`["a"]`, `["a"]`, `["b"]`}}, listingTries, true},
		{"an empty page in every walk fails", [][]string{{`["a"]`, `["b"]`, `[]`}}, listingTries, true},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			// The unpaged listing also holds an entry that is not compared.
			url, walks := shiftingListing(t, tc.walks, `["a","b","zz_other"]`)
			require.Equal(t, tc.failed, fails(t, func(tb testing.TB) { WalkListing(tb, url, 1, 5, compared) }))
			require.Equal(t, tc.tries, *walks)
		})
	}
}

func TestNextLink(t *testing.T) {
	t.Parallel()
	cases := []struct {
		description string
		links       []string
		want        string
	}{
		{"no header gives no target", nil, ""},
		{"a next link gives its target", []string{`<?_cursor=abc&n=1>; rel="next"`}, "?_cursor=abc&n=1"},
		{"another relation gives no target", []string{`<?a=1>; rel="prev"`}, ""},
		{"a value without brackets gives no target", []string{`?a=1; rel="next"`}, ""},
		{"two values give no target", []string{`<?a=1>; rel="next"`, `<?a=2>; rel="next"`}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			t.Parallel()
			a := Answer{Header: http.Header{}}
			for _, l := range tc.links {
				a.Header.Add("Link", l)
			}
			require.Equal(t, tc.want, NextLink(a))
		})
	}
}
