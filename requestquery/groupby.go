package requestquery

import (
	"net/http"

	"github.com/prest/prest/v2/adapters"
)

// GroupByFromRequest uses GroupByClauseValues when the builder implements
// GroupByBinder. A string-only builder returns GroupByClause and a nil slice.
func GroupByFromRequest(builder adapters.RequestQueryBuilder, r *http.Request, initialPlaceholderID int) (clause string, values []any) {
	if binder, ok := builder.(adapters.GroupByBinder); ok {
		return binder.GroupByClauseValues(r, initialPlaceholderID)
	}
	return builder.GroupByClause(r), nil
}
