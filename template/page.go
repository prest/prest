package template

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"strconv"
	"strings"
)

const DefaultMaxRows = 10000

const DefaultPageSize = 10

var ErrInvalidPage = errors.New("invalid page")

var ErrInvalidPageSize = errors.New("invalid page size")

var ErrInvalidCursor = errors.New("invalid cursor")

const (
	pageKey     = "_page"
	pageSizeKey = "_page_size"
	cursorKey   = "_cursor"
	selectKey   = "_select"
	rendererKey = "_renderer"
)

type Page struct {
	Offset int
	Limit  int
	Capped bool
}

func (p Page) Clause() string {
	return fmt.Sprintf("LIMIT %d OFFSET %d", p.Limit, p.Offset)
}

func PageWindow(values url.Values, maxRows int) (offset, limit int, err error) {
	page, err := ParsePage(values, maxRows)
	return page.Offset, page.Limit, err
}

func ParsePage(values url.Values, maxRows int) (Page, error) {
	pages, sizes := values[pageKey], values[pageSizeKey]
	if len(pages) > 1 {
		return Page{}, ErrInvalidPage
	}
	if len(sizes) > 1 {
		return Page{}, ErrInvalidPageSize
	}
	var page, size *string
	if len(pages) == 1 {
		page = &pages[0]
	}
	if len(sizes) == 1 {
		size = &sizes[0]
	}
	return window(page, size, maxRows)
}

func Paginate(values url.Values, maxRows int) (string, error) {
	page, err := ParsePage(values, maxRows)
	if err != nil {
		return "", err
	}
	return page.Clause(), nil
}

func CursorParam(values url.Values) (raw string, present bool, err error) {
	cursors, present := values[cursorKey]
	if !present {
		return "", false, nil
	}
	if len(cursors) != 1 || cursors[0] == "" || values.Has(pageKey) {
		return "", true, ErrInvalidCursor
	}
	return cursors[0], true, nil
}

func NextPage(values url.Values, maxRows int) (url.Values, bool) {
	page, err := ParsePage(values, maxRows)
	if err != nil || page.Limit == 0 {
		return nil, false
	}
	sent, _ := strconv.Atoi(values.Get(pageKey))
	number := max(sent, 1)
	if number == math.MaxInt {
		return nil, false
	}
	next := withPageSize(values)
	next.Set(pageKey, strconv.Itoa(number+1))
	if !next.Has(pageSizeKey) {
		next.Set(pageSizeKey, strconv.Itoa(maxRows))
	}
	if _, err := ParsePage(next, maxRows); err != nil {
		return nil, false
	}
	return next, true
}

func NextCursor(values url.Values, cursor string) url.Values {
	next := withPageSize(values)
	next.Del(pageKey)
	next.Set(cursorKey, cursor)
	return next
}

func ReadFilters(values url.Values) url.Values {
	filters := url.Values{}
	maps.Copy(filters, values)
	for _, key := range []string{pageKey, pageSizeKey, cursorKey, selectKey, rendererKey} {
		filters.Del(key)
	}
	return filters
}

func withPageSize(values url.Values) url.Values {
	next := url.Values{}
	maps.Copy(next, values)
	if next.Has(pageKey) && !next.Has(pageSizeKey) {
		next.Set(pageSizeKey, strconv.Itoa(DefaultPageSize))
	}
	return next
}

func window(page, size *string, maxRows int) (Page, error) {
	if maxRows <= 0 {
		return Page{}, ErrInvalidPageSize
	}
	requested := math.MaxInt
	switch {
	case size != nil:
		n, err := pageSize(*size)
		if err != nil {
			return Page{}, err
		}
		requested = n
	case page != nil:
		requested = DefaultPageSize
	}
	p := Page{Limit: min(requested, maxRows), Capped: requested > maxRows}
	if page == nil {
		return p, nil
	}
	number, err := strconv.Atoi(*page)
	if err != nil {
		return Page{}, ErrInvalidPage
	}
	skipped := max(number, 1) - 1
	if p.Limit > 0 && skipped > math.MaxInt/p.Limit {
		return Page{}, ErrInvalidPage
	}
	p.Offset = skipped * p.Limit
	return p, nil
}

func pageSize(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if n < 0 || (err != nil && !tooLarge(raw, err)) {
		return 0, ErrInvalidPageSize
	}
	return n, nil
}

func tooLarge(raw string, err error) bool {
	return errors.Is(err, strconv.ErrRange) && strings.Trim(strings.TrimPrefix(raw, "+"), "0123456789") == ""
}
