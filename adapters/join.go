package adapters

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/prest/prest/v2/internal/ident"
)

var ErrInvalidJoinTarget = errors.New("invalid join target")

type SchemaJoinBuilder interface {
	JoinByRequestInSchema(r *http.Request, schema string) (values []string, err error)
}

func JoinFromRequest(builder RequestQueryBuilder, r *http.Request, schema string) (values []string, err error) {
	query := r.URL.Query()
	bare, err := qualifyJoins(query, schema)
	if err != nil {
		return nil, err
	}
	if joiner, ok := builder.(SchemaJoinBuilder); ok {
		return joiner.JoinByRequestInSchema(r, schema)
	}
	if !bare {
		return builder.JoinByRequest(r)
	}
	if !ident.IsValid(schema) {
		return nil, ErrInvalidJoinTarget
	}
	qualified := r.Clone(r.Context())
	qualified.URL.RawQuery = query.Encode()
	return builder.JoinByRequest(qualified)
}

func qualifyJoins(query url.Values, schema string) (bare bool, err error) {
	for i, clause := range query["_join"] {
		args := strings.Split(clause, ":")
		if len(args) != 5 {
			continue
		}
		switch strings.Count(args[1], ".") {
		case 0:
			if schema == "" {
				return false, ErrInvalidJoinTarget
			}
			args[1] = schema + "." + args[1]
			query["_join"][i] = strings.Join(args, ":")
			bare = true
		case 1:
		default:
			return false, ErrInvalidJoinTarget
		}
	}
	return bare, nil
}
