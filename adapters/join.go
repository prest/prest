package adapters

import "net/http"

type SchemaJoinBuilder interface {
	JoinByRequestInSchema(r *http.Request, schema string) (values []string, err error)
}
