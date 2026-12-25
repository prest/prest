package template

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
)

const DefaultMaxRows = 10000

const DefaultPageSize = 10

var ErrInvalidPage = errors.New("invalid page")

var ErrInvalidPageSize = errors.New("invalid page size")

const (
	pageKey     = "_page"
	pageSizeKey = "_page_size"
)

func PageWindow(values url.Values, maxRows int) (offset, limit int, err error) {
	pages, sizes := values[pageKey], values[pageSizeKey]
	if len(pages) > 1 {
		return 0, 0, ErrInvalidPage
	}
	if len(sizes) > 1 {
		return 0, 0, ErrInvalidPageSize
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
	offset, limit, err := PageWindow(values, maxRows)
	if err != nil {
		return "", err
	}
	return clause(offset, limit), nil
}

func clause(offset, limit int) string {
	return fmt.Sprintf("LIMIT %d OFFSET %d", limit, offset)
}

func window(page, size *string, maxRows int) (offset, limit int, err error) {
	if maxRows <= 0 {
		return 0, 0, ErrInvalidPageSize
	}
	limit = maxRows
	sizeGiven := size != nil
	if sizeGiven {
		n, perr := strconv.Atoi(*size)
		if perr != nil || n < 0 || n > maxRows {
			return 0, 0, ErrInvalidPageSize
		}
		limit = n
	}
	if page == nil {
		return 0, limit, nil
	}
	pageNumber, perr := strconv.Atoi(*page)
	if perr != nil {
		return 0, 0, ErrInvalidPage
	}
	if pageNumber < 1 {
		pageNumber = 1
	}
	if !sizeGiven {
		limit = min(DefaultPageSize, maxRows)
	}
	if limit > 0 && pageNumber-1 > math.MaxInt/limit {
		return 0, 0, ErrInvalidPage
	}
	return (pageNumber - 1) * limit, limit, nil
}
