package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/negroni/v3"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/rowbudget"
)

func TestRowBudgetMiddleware(t *testing.T) {
	t.Parallel()

	var seen []*rowbudget.Budget
	app := negroni.New(RowBudget(7))
	app.UseHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := rowbudget.FromContext(r.Context())
		require.True(t, ok)
		assert.Equal(t, 7, b.Remaining())
		_, err := b.Reserve(3)
		require.NoError(t, err)
		seen = append(seen, b)
		w.WriteHeader(http.StatusOK)
	}))

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	require.Len(t, seen, 2)
	assert.NotSame(t, seen[0], seen[1])
}

func TestNewAttachesRowBudget(t *testing.T) {
	t.Parallel()

	cfg := &config.Prest{HTTPMaxRows: 9}
	app := New(cfg)
	remaining := -1
	app.UseHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := rowbudget.FromContext(r.Context())
		if ok {
			remaining = b.Remaining()
		}
	}))
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.Equal(t, 9, remaining)
}
