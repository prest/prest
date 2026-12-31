package template

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"testing"
)

func TestPageWindow(t *testing.T) {
	t.Parallel()

	const max = 10000
	cases := []struct {
		name       string
		query      string
		maxRows    int
		wantOffset int
		wantLimit  int
		wantErr    error
	}{
		{"no paging gives max", "", max, 0, max, nil},
		{"size equal to max", "_page_size=10000", max, 0, max, nil},
		{"size above max without page", "_page_size=10001", max, 0, max, nil},
		{"size above max with page", "_page=1&_page_size=10001", max, 0, max, nil},
		// the offset uses the capped size: page 2 of 12000 starts at row 10001
		{"size above max on page two", "_page=2&_page_size=12000", max, max, max, nil},
		{"size above int64", "_page=2&_page_size=99999999999999999999", max, max, max, nil},
		{"size above int64 with a sign", "_page_size=%2B99999999999999999999", max, 0, max, nil},
		{"size above int64 with trailing text", "_page_size=99999999999999999999abc", max, 0, 0, ErrInvalidPageSize},
		{"size below int64", "_page_size=-99999999999999999999", max, 0, 0, ErrInvalidPageSize},
		{"empty size", "_page_size=", max, 0, 0, ErrInvalidPageSize},
		{"page above int64", "_page=99999999999999999999&_page_size=10", max, 0, 0, ErrInvalidPage},
		{"overflow with a capped size refused", "_page=9223372036854775807&_page_size=12000", max, 0, 0, ErrInvalidPage},
		{"non numeric size", "_page_size=abc", max, 0, 0, ErrInvalidPageSize},
		{"non numeric size with page", "_page=1&_page_size=abc", max, 0, 0, ErrInvalidPageSize},
		{"negative size", "_page=1&_page_size=-1", max, 0, 0, ErrInvalidPageSize},
		{"non numeric page", "_page=abc", max, 0, 0, ErrInvalidPage},
		{"page zero becomes one", "_page=0&_page_size=10", max, 0, 10, nil},
		{"page negative becomes one", "_page=-3&_page_size=10", max, 0, 10, nil},
		{"size zero", "_page=2&_page_size=0", max, 0, 0, nil},
		{"size zero without page", "_page_size=0", max, 0, 0, nil},
		{"default size", "_page=3", max, 20, DefaultPageSize, nil},
		{"default size clamped to small max", "_page=2", 5, 5, 5, nil},
		{"third page", "_page=3&_page_size=5", max, 10, 5, nil},
		{"max zero refused", "", 0, 0, 0, ErrInvalidPageSize},
		{"max negative refused", "_page=1&_page_size=1", -1, 0, 0, ErrInvalidPageSize},
		{"repeated size refused", "_page_size=10&_page_size=10001", max, 0, 0, ErrInvalidPageSize},
		{"repeated page refused", "_page=1&_page=2", max, 0, 0, ErrInvalidPage},
		{"overflow refused", "_page=9223372036854775807&_page_size=2", max, 0, 0, ErrInvalidPage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			values, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			offset, limit, err := PageWindow(values, tc.maxRows)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				if offset != 0 || limit != 0 {
					t.Fatalf("window on error = (%d,%d)", offset, limit)
				}
				return
			}
			if offset != tc.wantOffset || limit != tc.wantLimit {
				t.Fatalf("window = (%d,%d), want (%d,%d)", offset, limit, tc.wantOffset, tc.wantLimit)
			}
		})
	}
}

func TestPageWindowErrorTextsAreNeutral(t *testing.T) {
	t.Parallel()

	_, _, err := PageWindow(url.Values{"_page_size": {"abc"}}, 10000)
	if err == nil || err.Error() != "invalid page size" {
		t.Fatalf("err = %v", err)
	}
	_, _, err = PageWindow(url.Values{"_page": {"zzz"}}, 10000)
	if err == nil || err.Error() != "invalid page" {
		t.Fatalf("err = %v", err)
	}
}

func TestPaginate(t *testing.T) {
	t.Parallel()

	got, err := Paginate(url.Values{"_page": {"2"}, "_page_size": {"10"}}, 10000)
	if err != nil || got != "LIMIT 10 OFFSET 10" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = Paginate(url.Values{}, 50)
	if err != nil || got != "LIMIT 50 OFFSET 0" {
		t.Fatalf("got %q, %v", got, err)
	}
	got, err = Paginate(url.Values{"_page": {"3"}, "_page_size": {"51"}}, 50)
	if err != nil || got != "LIMIT 50 OFFSET 100" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err = Paginate(url.Values{"_page_size": {"-1"}}, 50); !errors.Is(err, ErrInvalidPageSize) {
		t.Fatalf("err = %v", err)
	}
}

// The largest page whose offset still fits an int is served; the next one is not.
func TestPageWindowLargestOffset(t *testing.T) {
	t.Parallel()

	const size = 10
	last := math.MaxInt/size + 1
	values := url.Values{"_page": {strconv.Itoa(last)}, "_page_size": {strconv.Itoa(size)}}
	offset, limit, err := PageWindow(values, 10000)
	if err != nil || offset != (last-1)*size || limit != size {
		t.Fatalf("window = (%d,%d), %v", offset, limit, err)
	}
	values.Set("_page", strconv.Itoa(last+1))
	if _, _, err = PageWindow(values, 10000); !errors.Is(err, ErrInvalidPage) {
		t.Fatalf("err = %v", err)
	}
}

// Capped says whether max_rows, and not the caller, set the page size.
func TestParsePageCapped(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, query string
		maxRows     int
		want        Page
	}{
		{"no paging", "", 50, Page{Limit: 50, Capped: true}},
		{"oversize", "_page_size=51", 50, Page{Limit: 50, Capped: true}},
		{"oversize second page", "_page=2&_page_size=51", 50, Page{Offset: 50, Limit: 50, Capped: true}},
		{"size equal to max is the caller's choice", "_page_size=50", 50, Page{Limit: 50}},
		{"size below max", "_page=2&_page_size=10", 50, Page{Offset: 10, Limit: 10}},
		{"size zero", "_page_size=0", 50, Page{}},
		{"default size", "_page=1", 50, Page{Limit: DefaultPageSize}},
		{"default size above max", "_page=2", 5, Page{Offset: 5, Limit: 5, Capped: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			values, err := url.ParseQuery(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParsePage(values, tc.maxRows)
			if err != nil || got != tc.want {
				t.Fatalf("page = %+v, %v, want %+v", got, err, tc.want)
			}
			clause, err := Paginate(values, tc.maxRows)
			if err != nil || got.Clause() != clause {
				t.Fatalf("clause = %q, Paginate = %q, %v", got.Clause(), clause, err)
			}
		})
	}
}

func FuzzPageWindow(f *testing.F) {
	f.Add("1", "10", 10000)
	f.Add("", "", 10000)
	f.Add("0", "0", 1)
	f.Add("9223372036854775807", "2", 10000)
	f.Add("-5", "10001", 10000)
	f.Add("abc", "1", 5)
	f.Add("2", "", 3)
	f.Add("2", "99999999999999999999", 10000)
	f.Fuzz(func(t *testing.T, page, size string, maxRows int) {
		if maxRows < 1 {
			maxRows = 1
		}
		values := url.Values{}
		if page != "" {
			values.Set("_page", page)
		}
		if size != "" {
			values.Set("_page_size", size)
		}
		offset, limit, err := PageWindow(values, maxRows)
		if err != nil {
			return
		}
		if limit < 0 || limit > maxRows || offset < 0 {
			t.Fatalf("window out of range: (%d,%d) max %d", offset, limit, maxRows)
		}
		if page != "" {
			p, perr := strconv.Atoi(page)
			if perr != nil {
				t.Fatalf("non numeric page accepted: %q", page)
			}
			if p < 1 {
				p = 1
			}
			if limit > 0 && offset/limit != p-1 && offset != (p-1)*limit {
				t.Fatalf("offset %d != (%d-1)*%d", offset, p, limit)
			}
			if limit > 0 && p-1 > math.MaxInt/limit {
				t.Fatalf("overflow accepted")
			}
		}
		clause, cerr := Paginate(values, maxRows)
		if cerr != nil {
			t.Fatalf("Paginate failed after PageWindow succeeded: %v", cerr)
		}
		var l, o int
		if _, serr := fmt.Sscanf(clause, "LIMIT %d OFFSET %d", &l, &o); serr != nil || l != limit || o != offset {
			t.Fatalf("clause %q != (%d,%d)", clause, offset, limit)
		}
	})
}

func query(t *testing.T, raw string) url.Values {
	t.Helper()
	values, err := url.ParseQuery(raw)
	if err != nil {
		t.Fatal(err)
	}
	return values
}

func TestCursorParam(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, query, want string
		present           bool
		wantErr           error
	}{
		{"absent", "_page_size=5&a=1", "", false, nil},
		{"absent with a page", "_page=2", "", false, nil},
		{"alone", "_cursor=abc", "abc", true, nil},
		{"with a size", "_cursor=abc&_page_size=5", "abc", true, nil},
		{"empty", "_cursor=", "", true, ErrInvalidCursor},
		{"repeated", "_cursor=abc&_cursor=abc", "", true, ErrInvalidCursor},
		{"with a page", "_cursor=abc&_page=1", "", true, ErrInvalidCursor},
		{"with an empty page", "_cursor=abc&_page=", "", true, ErrInvalidCursor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, present, err := CursorParam(query(t, tc.query))
			if raw != tc.want || present != tc.present || !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %q, %v, %v", raw, present, err)
			}
		})
	}
	if ErrInvalidCursor.Error() != "invalid cursor" {
		t.Fatalf("text = %q", ErrInvalidCursor)
	}
}

func TestNextPage(t *testing.T) {
	t.Parallel()

	const maxPage = "9223372036854775807"
	cases := []struct {
		name, query string
		maxRows     int
		want        string // empty means no link
	}{
		{"no paging spells out max_rows", "", 50, "_page=2&_page_size=50"},
		{"size only", "_page_size=5", 50, "_page=2&_page_size=5"},
		{"page and size", "_page=3&_page_size=5", 50, "_page=4&_page_size=5"},
		{"page only adds the default size", "_page=3", 50, "_page=4&_page_size=10"},
		{"page only with a small max_rows", "_page=3", 5, "_page=4&_page_size=10"},
		{"an oversize page keeps its size", "_page=1&_page_size=12000", 50, "_page=2&_page_size=12000"},
		{"a size above int64 as sent", "_page_size=99999999999999999999", 50, "_page=2&_page_size=99999999999999999999"},
		{"page zero counts as one", "_page=0&_page_size=5", 50, "_page=2&_page_size=5"},
		{"a negative page counts as one", "_page=-4&_page_size=5", 50, "_page=2&_page_size=5"},
		{"other parameters stay", "_order=-a&_page_size=5&b=$eq.1&b=$ne.2", 50, "_order=-a&_page=2&_page_size=5&b=%24eq.1&b=%24ne.2"},
		{"reserved characters are escaped", "_page_size=5&n=%3Ca%3E%22%0D%0AX: y", 50, "_page=2&_page_size=5&n=%3Ca%3E%22%0D%0AX%3A+y"},

		{"size zero", "_page_size=0", 50, ""},
		{"max_rows zero", "", 0, ""},
		{"the last page number", "_page=" + maxPage + "&_page_size=1", 50, ""},
		{"the next offset overflows", "_page=922337203685477581&_page_size=10", 50, ""},
		{"an invalid page", "_page=x", 50, ""},
		{"an invalid size", "_page_size=x", 50, ""},
		{"a repeated page", "_page=1&_page=2", 50, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			values := query(t, tc.query)
			next, ok := NextPage(values, tc.maxRows)
			if ok != (tc.want != "") || next.Encode() != tc.want {
				t.Fatalf("next = %q, %v, want %q", next.Encode(), ok, tc.want)
			}
			if values.Encode() != query(t, tc.query).Encode() {
				t.Fatalf("the input changed: %q", values.Encode())
			}
			if !ok {
				return
			}
			// the link starts where this page ends
			here, err := ParsePage(values, tc.maxRows)
			if err != nil {
				t.Fatal(err)
			}
			there, err := ParsePage(next, tc.maxRows)
			if err != nil || there.Offset != here.Offset+here.Limit || there.Limit != here.Limit {
				t.Fatalf("page %+v is followed by %+v, %v", here, there, err)
			}
		})
	}
	if next, ok := NextPage(nil, 50); !ok || next.Encode() != "_page=2&_page_size=50" {
		t.Fatalf("nil query: %q, %v", next.Encode(), ok)
	}
}

func TestNextCursor(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, query, want string }{
		{"no paging adds no size", "a=1", "_cursor=c1&a=1"},
		{"the size stays as sent", "_page_size=12000", "_cursor=c1&_page_size=12000"},
		{"the page goes", "_page=3&_page_size=5", "_cursor=c1&_page_size=5"},
		{"a page without a size leaves the default size", "_page=3", "_cursor=c1&_page_size=10"},
		{"the cursor before is replaced", "_cursor=c0&_page_size=5", "_cursor=c1&_page_size=5"},
		{"reserved characters are escaped", "n=%3Ca%3E%0D%0A", "_cursor=c1&n=%3Ca%3E%0D%0A"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			values := query(t, tc.query)
			if got := NextCursor(values, "c1").Encode(); got != tc.want {
				t.Fatalf("next = %q, want %q", got, tc.want)
			}
			if values.Encode() != query(t, tc.query).Encode() {
				t.Fatalf("the input changed: %q", values.Encode())
			}
		})
	}
	if got := NextCursor(nil, "c1").Encode(); got != "_cursor=c1" {
		t.Fatalf("nil query: %q", got)
	}
}

func TestReadFilters(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, query, want string }{
		{"nothing to drop", "a=1&_order=-a&_or=(b=2)", "a=1&_order=-a&_or=(b=2)"},
		{"what shapes the answer goes", "_page=2&_page_size=5&_cursor=c&_select=a&_renderer=xml&a=1", "a=1"},
		{"repeated and empty ones too", "_page=1&_page=2&_cursor=&a=1", "a=1"},
		{"values keep their order", "a=2&a=1&_page=1", "a=2&a=1"},
		{"close names stay", "_pages=1&page=2&_cursors=3&_Select=4", "_pages=1&page=2&_cursors=3&_Select=4"},
		{"no query", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			values := query(t, tc.query)
			if got, want := ReadFilters(values).Encode(), query(t, tc.want).Encode(); got != want {
				t.Fatalf("filters = %q, want %q", got, want)
			}
			if values.Encode() != query(t, tc.query).Encode() {
				t.Fatalf("the input changed: %q", values.Encode())
			}
		})
	}
	if got := ReadFilters(nil); got == nil || len(got) != 0 {
		t.Fatalf("nil query: %v", got)
	}
}
