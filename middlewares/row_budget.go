package middlewares

import (
	"net/http"

	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/rowbudget"
)

func RowBudget(max int) negroni.Handler {
	return negroni.HandlerFunc(func(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
		next(w, r.WithContext(rowbudget.WithBudget(r.Context(), rowbudget.New(max))))
	})
}
