package adapters

import (
	"net/http"

	"github.com/prest/prest/v2/requestcolumns"
)

// RequestColumnsLister lists every column a request filters, joins, groups,
// orders or counts by, so the controller can require read permission on each
// (GHSA-48r9-g6f9-x3gm). Implementations must include every WHERE reference;
// omitting one can bypass field ACL checks. An adapter without this optional
// interface cannot filter writes for a caller who lacks full read permission.
type RequestColumnsLister interface {
	RequestColumns(r *http.Request) (requestcolumns.RequestColumns, error)
}
