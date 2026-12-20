package mysql

import (
	"net/http"

	"github.com/prest/prest/v2/internal/reqcols"
	"github.com/prest/prest/v2/requestcolumns"
)

// RequestColumns lists the columns a read request filters, groups, orders or
// counts by, plus its _join targets, so the controller can require read
// permission on each (GHSA-48r9-g6f9-x3gm). MySQL rejects _korder, so the
// shared positions are all there is.
func (a *Adapter) RequestColumns(r *http.Request) (requestcolumns.RequestColumns, error) {
	q := r.URL.Query()
	targets := reqcols.JoinTargets(q)
	var joins []string
	for _, target := range targets {
		joins = append(joins, target.Table)
	}
	return requestcolumns.RequestColumns{Columns: reqcols.Extract(q), JoinTables: joins, JoinTargets: targets}, nil
}
