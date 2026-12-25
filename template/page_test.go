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
		{"size above max without page", "_page_size=10001", max, 0, 0, ErrInvalidPageSize},
		{"size above max with page", "_page=1&_page_size=10001", max, 0, 0, ErrInvalidPageSize},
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

	_, _, err := PageWindow(url.Values{"_page_size": {"99999"}}, 10000)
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
	if _, err = Paginate(url.Values{"_page_size": {"51"}}, 50); !errors.Is(err, ErrInvalidPageSize) {
		t.Fatalf("err = %v", err)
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
