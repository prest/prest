package postgres

import (
	"net/http"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/internal/reqcols"
	"github.com/prest/prest/v2/requestcolumns"
)

// RequestColumns lists the columns a read request filters, groups, orders or
// counts by, plus its _join targets, so the controller can require read
// permission on each (GHSA-48r9-g6f9-x3gm).
func (adapter *postgres) RequestColumns(r *http.Request) (requestcolumns.RequestColumns, error) {
	q := r.URL.Query()
	cols := reqcols.Extract(q)
	// _korder's column, as buildVectorOrderTerm reads it.
	if col, _, ok := strings.Cut(q.Get("_korder"), ":"); ok && ident.IsValid(col) {
		cols = append(cols, col)
	}
	targets := reqcols.JoinTargets(q)
	var joins []string
	for _, target := range targets {
		joins = append(joins, target.Table)
	}
	return requestcolumns.RequestColumns{Columns: cols, JoinTables: joins, JoinTargets: targets}, nil
}
