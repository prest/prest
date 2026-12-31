package template

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

const DefaultMaxRows = 10000

const DefaultPageSize = 10

var ErrInvalidPage = errors.New("invalid page")

var ErrInvalidPageSize = errors.New("invalid page size")

const (
	pageKey     = "_page"
	pageSizeKey = "_page_size"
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
