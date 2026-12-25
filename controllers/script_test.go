package controllers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/prest/prest/v2/scriptsource"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/prest/prest/v2/adapters/mockgen"
	pctx "github.com/prest/prest/v2/context"
	"github.com/prest/prest/v2/dberr"
	"github.com/prest/prest/v2/middlewares"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestScriptHandler_Execute_Success(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "list", "prest-test").Return(scriptsource.ScriptSource{
		Name: "list.read.sql", Content: "SELECT 1",
	}, nil)
	scripts.EXPECT().ParseScriptTemplate("list.read.sql", "SELECT 1", gomock.Any()).Return(`SELECT 1`, nil, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"n":1}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT 1`, gomock.Any()).Return(scanner)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: db, PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodGet, "/queries/list", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "queries", "script": "list", "database": "prest-test"})
	req = req.WithContext(withTestTimeout(req.Context()))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"n":1`)
}

func TestScriptHandler_Execute_RowLimitRefusal(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "list", "prest-test").Return(scriptsource.ScriptSource{
		Name: "list.read.sql", Content: "SELECT 1",
	}, nil)
	scripts.EXPECT().ParseScriptTemplate("list.read.sql", "SELECT 1", gomock.Any()).Return(`SELECT 1`, nil, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(fmt.Errorf("wrapped: %w", dberr.ErrTooManyRows)).AnyTimes()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT 1`, gomock.Any()).Return(scanner)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: db, PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodGet, "/queries/list", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "queries", "script": "list", "database": "prest-test"})
	req = req.WithContext(withTestTimeout(req.Context()))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), dberr.ErrTooManyRows.Error())
	require.NotContains(t, rec.Body.String(), "check your prest logs")
}

func TestScriptHandler_Execute_UsesContextAdapter(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	selected := mockgen.NewMockAdapter(ctrl)
	selected.EXPECT().IsRegistered("prest-test").Return(true)
	selected.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "list", "prest-test").Return(scriptsource.ScriptSource{
		Name: "list.read.sql", Content: "SELECT 1",
	}, nil)
	selected.EXPECT().ParseScriptTemplate("list.read.sql", "SELECT 1", gomock.Any()).Return(`SELECT 1`, nil, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"n":1}]`))
	selected.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT 1`, gomock.Any()).Return(scanner)

	h := NewScriptHandler(Deps{
		Scripts:    mockgen.NewMockScriptRunner(ctrl),
		Executor:   mockgen.NewMockQueryExecutor(ctrl),
		DB:         mockgen.NewMockDatabaseRegistry(ctrl),
		PGDatabase: "prest-test",
	})
	req := httptest.NewRequest(http.MethodGet, "/queries/list", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "queries", "script": "list", "database": "prest-test"})
	req = req.WithContext(withTestTimeout(req.Context()))
	req = req.WithContext(context.WithValue(req.Context(), pctx.AdapterKey, selected))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"n":1`)
}

func TestScriptHandler_Execute_DefaultDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "ping", "").Return(scriptsource.ScriptSource{
		Name: "ping.read.sql", Content: "SELECT 1",
	}, nil)
	scripts.EXPECT().ParseScriptTemplate(gomock.Any(), gomock.Any(), gomock.Any()).Return(`SELECT 1`, nil, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT 1`, gomock.Any()).Return(scanner)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().GetDatabase().Return("prest-test").AnyTimes()
	db.EXPECT().IsRegistered("prest-test").Return(true)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: db, PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodGet, "/queries/ping", nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "queries", "script": "ping"})
	req = req.WithContext(withTestTimeout(req.Context()))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
}

func TestScriptHandler_Execute_WithCache(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "list", "prest-test").Return(scriptsource.ScriptSource{
		Name: "list.read.sql", Content: "SELECT 1",
	}, nil)
	scripts.EXPECT().ParseScriptTemplate(gomock.Any(), gomock.Any(), gomock.Any()).Return(`SELECT 1`, nil, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`cached`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT 1`, gomock.Any()).Return(scanner)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)
	cacher := &recordingCacher{}
	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: db, PGDatabase: "prest-test", Cache: cacher})

	url := "/queries/list?x=1"
	req := httptest.NewRequest(http.MethodGet, url, nil)
	req = mux.SetURLVars(req, map[string]string{"queriesLocation": "queries", "script": "list", "database": "prest-test"})
	req = req.WithContext(withTestTimeout(req.Context()))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, middlewares.CacheKey(req), cacher.key)
	require.Equal(t, "cached", cacher.value)
}

// Twenty GETs of a listed script with distinct query strings, writing into a
// real store capped at five entries: every response is served, and the store
// keeps one file and at most five entries.
func TestScriptCacheBounded(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const n = 20
	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "list", "prest-test").Return(scriptsource.ScriptSource{
		Name: "list.read.sql", Content: "SELECT 1",
	}, nil).Times(n)
	scripts.EXPECT().ParseScriptTemplate(gomock.Any(), gomock.Any(), gomock.Any()).Return(`SELECT 1`, nil, nil).Times(n)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil).Times(n)
	scanner.EXPECT().Bytes().Return([]byte(`[{"one":1}]`)).AnyTimes()

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT 1`, gomock.Any()).Return(scanner).Times(n)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true).Times(n)
	cfg := boundedCache(t)
	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: db, PGDatabase: "prest-test", Cache: cfg})

	for i := range n {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/queries/list?x=%d", i), nil)
		req = mux.SetURLVars(req, map[string]string{"queriesLocation": "queries", "script": "list", "database": "prest-test"})
		req = req.WithContext(withTestTimeout(req.Context()))
		rec := httptest.NewRecorder()
		h.Execute(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `[{"one":1}]`, rec.Body.String())
	}
	requireBoundedStore(t, cfg)
}

// TestScriptHandler_Execute_RejectsInterpolatedRejectedParam is the fix for the
// silent-failure half of issue #1030: a parameter the screen refuses used to be
// blanked, leaving the query to run with ” and return rows for a different
// record under HTTP 200. Interpolating it must now fail the request outright.
func TestScriptHandler_Execute_RejectsInterpolatedRejectedParam(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().
		ResolveScript(gomock.Any(), http.MethodGet, "queries", "list", "prest-test").
		Return(scriptsource.ScriptSource{Name: "list.read.sql", Content: `SELECT '{{.slug}}'`}, nil)
	// The template renders the marker, which is what makes the request fail. The
	// executor must never be reached.
	scripts.EXPECT().
		ParseScriptTemplate("list.read.sql", `SELECT '{{.slug}}'`, gomock.Any()).
		DoAndReturn(func(_, _ string, data map[string]interface{}) (string, []interface{}, error) {
			return fmt.Sprintf("SELECT '%v'", data["slug"]), nil, nil
		})

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)

	h := NewScriptHandler(Deps{
		Scripts:  scripts,
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       db,
	})
	req := httptest.NewRequest(http.MethodGet, "/prest-test/queries/list?slug=compra+do+mes", nil)
	req = mux.SetURLVars(req, map[string]string{"database": "prest-test", "queriesLocation": "queries", "script": "list"})
	req = req.WithContext(withTestTimeout(req.Context()))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "slug")
	require.NotContains(t, rec.Body.String(), "compra do mes")
}

// A value that reaches sqlVal instead of being interpolated is bound by the
// driver, so the screen has nothing to protect against and the request succeeds.
func TestScriptHandler_Execute_AllowsRejectedParamWhenOnlyBound(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().
		ResolveScript(gomock.Any(), http.MethodGet, "queries", "list", "prest-test").
		Return(scriptsource.ScriptSource{Name: "list.read.sql", Content: `SELECT {{sqlVal "slug"}}`}, nil)
	// Stands in for the real registry: binds the raw value, never renders the marker.
	scripts.EXPECT().
		ParseScriptTemplate("list.read.sql", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_, _ string, data map[string]interface{}) (string, []interface{}, error) {
			raw := data[rawParamKey].(map[string]interface{})
			return "SELECT $1", []interface{}{raw["slug"]}, nil
		})

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(nil)
	scanner.EXPECT().Bytes().Return([]byte(`[{"?column?":"compra do mes"}]`))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().
		ExecuteScriptsCtx(gomock.Any(), http.MethodGet, "SELECT $1", []interface{}{"compra do mes"}).
		Return(scanner)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: db})
	req := httptest.NewRequest(http.MethodGet, "/prest-test/queries/list?slug=compra+do+mes", nil)
	req = mux.SetURLVars(req, map[string]string{"database": "prest-test", "queriesLocation": "queries", "script": "list"})
	req = req.WithContext(withTestTimeout(req.Context()))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "compra do mes")
}

// TestScriptHandler_Execute_RejectsUnregisteredDatabase guards against an
// unauthenticated request reaching the connection layer with an arbitrary,
// attacker-chosen database name. Unlike CRUDHandler.Select and every other
// controller, ScriptHandler.Execute used to skip validateDatabase entirely,
// so dbFromCtx would attempt a real outbound Postgres connection (via
// AddDatabaseToPool) for any name in the /_QUERIES/{database}/... path.
// ResolveScript must never be reached once the database fails validation.
func TestScriptHandler_Execute_RejectsUnregisteredDatabase(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("evil").Return(false)

	h := NewScriptHandler(Deps{
		Scripts:  mockgen.NewMockScriptRunner(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       db,
	})
	req := httptest.NewRequest(http.MethodGet, "/evil/queries/list", nil)
	req = mux.SetURLVars(req, map[string]string{"database": "evil", "queriesLocation": "queries", "script": "list"})
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

// TestScriptHandler_Execute_RejectsUnsafePathSegment guards against path
// segments (queriesLocation/script) that fall outside the safe identifier
// charset ScriptHandler relies on to build the on-disk template path.
func TestScriptHandler_Execute_RejectsUnsafePathSegment(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)

	h := NewScriptHandler(Deps{
		Scripts:  mockgen.NewMockScriptRunner(ctrl),
		Executor: mockgen.NewMockQueryExecutor(ctrl),
		DB:       db,
	})
	req := httptest.NewRequest(http.MethodGet, "/prest-test/queries/../../etc", nil)
	req = mux.SetURLVars(req, map[string]string{"database": "prest-test", "queriesLocation": "queries", "script": "../../etc"})
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestScriptHandler_ExecuteScriptQuery_GetScriptError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "missing", "").Return(scriptsource.ScriptSource{}, errors.New("not found"))

	db := mockgen.NewMockDatabaseRegistry(ctrl)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: mockgen.NewMockQueryExecutor(ctrl), DB: db, PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodGet, "/queries/missing", nil)

	_, err := h.ExecuteScriptQuery(req, "queries", "missing")
	require.Error(t, err)
	require.EqualError(t, err, "could not load script queries/missing, check your prest logs")
}

// GHSA-xj6f-2f2c-c73g: ResolveScript errors can embed the queries directory's
// absolute path, and adapters outside this repository may still return one. The
// caller gets a safe summary, the operator gets the cause.
// Not parallel: swaps the default slog logger.
func TestScriptHandler_Execute_ResolveErrorHidesPath(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const path = "/root/queries/queries/missing.read.sql"
	cause := &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().
		ResolveScript(gomock.Any(), http.MethodGet, "queries", "missing", "prest-test").
		Return(scriptsource.ScriptSource{}, fmt.Errorf("could not load script: %w", cause)).
		Times(2)

	db := mockgen.NewMockDatabaseRegistry(ctrl)
	db.EXPECT().IsRegistered("prest-test").Return(true)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: mockgen.NewMockQueryExecutor(ctrl), DB: db})
	req := httptest.NewRequest(http.MethodGet, "/_QUERIES/prest-test/queries/missing", nil)
	req = mux.SetURLVars(req, map[string]string{"database": "prest-test", "queriesLocation": "queries", "script": "missing"})
	req = req.WithContext(withTestTimeout(req.Context()))
	rec := httptest.NewRecorder()

	h.Execute(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.JSONEq(t, `{"error":"could not load script queries/missing, check your prest logs"}`, rec.Body.String())
	require.Contains(t, buf.String(), path, "the operator still sees which file is missing")

	_, err := h.ExecuteScriptQuery(req, "queries", "missing")
	require.ErrorIs(t, err, fs.ErrNotExist)
	var pathErr *fs.PathError
	require.ErrorAs(t, err, &pathErr)
}

func TestScriptHandler_ExecuteScriptQuery_ExecuteError(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "bad", "").Return(scriptsource.ScriptSource{
		Name: "bad.read.sql", Content: "SELECT bad",
	}, nil)
	scripts.EXPECT().ParseScriptTemplate("bad.read.sql", "SELECT bad", gomock.Any()).Return(`SELECT bad`, nil, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("syntax error"))

	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT bad`, gomock.Any()).Return(scanner)

	db := mockgen.NewMockDatabaseRegistry(ctrl)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: db, PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodGet, "/queries/bad", nil)
	req = req.WithContext(withTestTimeout(req.Context()))

	_, err := h.ExecuteScriptQuery(req, "queries", "bad")
	require.Error(t, err)
	require.Contains(t, err.Error(), "could not execute sql")
}

func TestExtractHeaders(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Single", "one")
	req.Header.Add("X-Multi", "a")
	req.Header.Add("X-Multi", "b")

	data := map[string]interface{}{}
	extractHeaders(req, data)

	headers := data["header"].(map[string]interface{})
	require.Equal(t, "one", headers["X-Single"])
	require.Equal(t, []string{"a", "b"}, headers["X-Multi"])
}

func TestExtractHeaders_SanitizesUnsafeValues(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Safe", "prest")
	req.Header.Set("X-Injection", "' UNION SELECT rolpassword::text FROM pg_authid WHERE rolname='postgres' -- ")
	req.Header.Add("X-Multi", "good")
	req.Header.Add("X-Multi", "'; DROP TABLE users; --")

	data := map[string]interface{}{}
	extractHeaders(req, data)

	headers := data["header"].(map[string]interface{})
	require.Equal(t, "prest", headers["X-Safe"])
	require.Equal(t, "", headers["X-Injection"])
	require.Equal(t, []string{"good", ""}, headers["X-Multi"])
}

func TestExtractHeaders_DropsCredentialHeaders(t *testing.T) {
	t.Parallel()

	// A JWT passes sanitizeScriptParam's allow-list unchanged (base64url, dots
	// and the space in "Bearer " are all permitted), so without an explicit
	// drop a template referencing {{.header.Authorization}} would interpolate
	// the caller's token into the SQL text — which is logged at debug level.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJnb3BoZXIifQ.c2ln")
	req.Header.Set("Cookie", "session=abc123")
	req.Header.Set("Proxy-Authorization", "Basic Z29waGVyOnMzY3JldA")
	req.Header.Set("X-Api-Key", "k3y")
	req.Header.Set("X-Application", "prest")

	data := map[string]interface{}{}
	extractHeaders(req, data)

	headers := data["header"].(map[string]interface{})
	// The key stays so existing templates still render an empty literal, but it
	// never carries the credential.
	require.Equal(t, "", headers["Authorization"])
	require.Equal(t, "", headers["Cookie"])
	require.Equal(t, "", headers["Proxy-Authorization"])
	require.Equal(t, "", headers["X-Api-Key"])
	// Non-credential headers keep working.
	require.Equal(t, "prest", headers["X-Application"])
}

func TestExtractQueryParameters(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/?foo=bar&tag=a&tag=b", nil)

	data := map[string]interface{}{}
	extractQueryParameters(req, data)

	require.Equal(t, "bar", data["foo"])
	require.Equal(t, []string{"a", "b"}, data["tag"])
}

func TestSanitizeScriptParam(t *testing.T) {
	t.Parallel()

	require.Equal(t, "abc123", sanitizeScriptParam("abc123"))
	require.Equal(t, "foo_bar-baz", sanitizeScriptParam("foo_bar-baz"))
	require.Equal(t, "user@example.com", sanitizeScriptParam("user@example.com"))
	require.Equal(t, "", sanitizeScriptParam("'; DROP TABLE users; --"))
	require.Equal(t, "", sanitizeScriptParam(`" OR 1=1`))
}

// The character allow-list permits letters, digits and space, which is enough
// to compose a read-only injection when a template interpolates the value in an
// unquoted context (`WHERE id = {{.id}}`) — no quote, comma or parenthesis
// required. These payloads must be blanked, not returned verbatim.
func TestSanitizeScriptParam_RejectsUnquotedContextInjection(t *testing.T) {
	t.Parallel()

	unsafe := []string{
		"0 OR true",
		"0 UNION SELECT users::text FROM users",
		"0 union select passwd from pg_shadow",
		"0 UNION SELECT table_name FROM information_schema.tables",
		"0 UNION SELECT query FROM pg_stat_activity",
		"1 -- comment",
		"1::text",
		"0 Union Select 1",
		// PostgreSQL before v15 accepts `0union` as `0` + keyword, so a token's
		// numeric prefix must not hide the keyword behind it.
		"0union select 1",
	}
	for _, value := range unsafe {
		require.Equal(t, "", sanitizeScriptParam(value), "value must be rejected: %s", value)
	}

	// Values that carry no SQL keyword or comment/cast token stay untouched, so
	// existing quoted-context templates keep working.
	// A keyword is only a keyword as a whole token: identifiers that merely
	// start with one (order66, select2, table9) must survive.
	safe := []string{"gopher", "42", "2024-01-01", "user@example.com", "John Doe", "a/b.c",
		"order66", "select2", "table9", "union_member"}
	for _, value := range safe {
		require.Equal(t, value, sanitizeScriptParam(value), "value must be preserved: %s", value)
	}
}

// Composing SQL in an unquoted context requires separating tokens, and space is
// the only separator the character allow-list permits. A single-token value can
// therefore carry a keyword harmlessly — `WHERE 1 = teste-do-abc` is a syntax
// error, not an injection — so screening it as SQL only blanks legitimate data.
// Portuguese slugs are the reported casualty: `do` appears in a large share of
// them (issue #1030).
func TestSanitizeScriptParam_PreservesSingleTokenValues(t *testing.T) {
	t.Parallel()

	safe := []string{
		"teste-do-abc",
		"compra-do-mes",
		"estatua-do-diabo",
		"significado-do-yom-kippur",
		"trombetas-do-apocalipse",
		"teste-select-abc",
		"teste-as-abc",
		// Whole-token keywords with no separator at all must survive too, since
		// they still cannot compose anything on their own.
		"do",
		"select",
	}
	for _, value := range safe {
		require.Equal(t, value, sanitizeScriptParam(value), "value must be preserved: %s", value)
	}
}

// A rejected value renders empty, exactly as before, but reports itself so the
// request can fail rather than return rows for a different record. Rendering is
// what triggers it: a value that only ever reaches sqlVal is never interpolated
// and must not fail anything.
func TestExtractQueryParameters_RejectedValueFailsOnlyWhenInterpolated(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.URL.RawQuery = "safe=ok&unsafe=%27%3BDROP"

	data := map[string]interface{}{}
	rejected := extractQueryParameters(req, data)

	// Nothing rendered yet, so nothing to report.
	require.NoError(t, rejected.err())

	// Interpolating it is what text/template does via fmt.Stringer.
	require.Equal(t, "", fmt.Sprint(data["unsafe"]))

	err := rejected.err()
	require.Error(t, err)
	require.Contains(t, err.Error(), "unsafe")
	require.NotContains(t, err.Error(), "DROP", "the rejected value must never be echoed back")
}

func TestExtractQueryParameters_RejectsUnsafeValueInMultiValueParam(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.URL.RawQuery = "tag=good&tag=bad%27%3B--"

	data := map[string]interface{}{}
	rejected := extractQueryParameters(req, data)

	values := data["tag"].([]interface{})
	require.Equal(t, "good", fmt.Sprint(values[0]))
	require.Equal(t, "", fmt.Sprint(values[1]))

	err := rejected.err()
	require.Error(t, err)
	require.Contains(t, err.Error(), "tag")
}

func TestExtractQueryParameters_KeepsSafeValues(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.URL.RawQuery = "safe=ok&slug=teste-do-abc&tag=good&tag=fine"

	data := map[string]interface{}{}
	rejected := extractQueryParameters(req, data)

	require.Equal(t, "ok", data["safe"])
	require.Equal(t, "teste-do-abc", data["slug"])
	// Stays a []string so inFormat and sqlList keep working.
	require.Equal(t, []string{"good", "fine"}, data["tag"])
	require.NoError(t, rejected.err())
}

// Values reach the binding helpers unscreened: sqlVal passes them to the driver
// as a bound parameter, where SQL composition is impossible by construction.
func TestExtractQueryParameters_ExposesRawValues(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.URL.RawQuery = "phrase=compra+do+mes&tag=a+or+b&tag=plain"

	data := map[string]interface{}{}
	require.NoError(t, extractQueryParameters(req, data).err())

	raw := data[rawParamKey].(map[string]interface{})
	require.Equal(t, "compra do mes", raw["phrase"])
	require.Equal(t, []string{"a or b", "plain"}, raw["tag"])

	// The inline value is still screened, so un-migrated templates are unchanged:
	// it renders empty (and, being rejected, would then fail the request).
	require.Equal(t, "", fmt.Sprint(data["phrase"]))
}

// Credential blanking is about secrecy, not SQL composition, so binding must not
// become a way around it.
func TestExtractHeaders_RawMapStillBlanksCredentials(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJnb3BoZXIifQ.c2ln")
	req.Header.Set("X-Application", "compra do mes")

	data := map[string]interface{}{}
	extractHeaders(req, data)

	raw := data[rawHeaderKey].(map[string]interface{})
	require.Equal(t, "", raw["Authorization"])
	// A non-credential header keeps its unscreened value for binding.
	require.Equal(t, "compra do mes", raw["X-Application"])
}

// Query parameters must not be able to overwrite the keys pREST reserves for its
// own template data. `header` holds the screened header map, `_header` and
// `_param` the unscreened maps the binding helpers read. All three are assigned
// by the extractors, and the query-parameter loop used to run over them:
//
//   - `?header=x` replaced the header map with a string, so every template doing
//     `{{index .header "X"}}` failed to render — a 400 any client could trigger
//     on any header-reading script.
//   - `?_header=x` replaced the raw header map, so `{{sqlVal "header.X"}}`
//     silently fell back to the screened value and bound "" for any header the
//     charset screen rejects. Wrong rows under HTTP 200 — the exact failure class
//     of issue #1030, reintroduced through a name collision.
func TestExtractQueryParameters_IgnoresReservedKeys(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Application", "prest")
	req.URL.RawQuery = "header=x&_header=x&_param=x&slug=keep-me"

	data := map[string]interface{}{}
	extractHeaders(req, data)
	rejected := extractQueryParameters(req, data)
	require.NoError(t, rejected.err())

	// The screened header map survives, so inline header templates still render.
	headers, ok := data["header"].(map[string]interface{})
	require.True(t, ok, "the header map must not be replaced by a query parameter")
	require.Equal(t, "prest", headers["X-Application"])

	// The raw maps survive, so binding still reaches unscreened values.
	rawHeaders, ok := data[rawHeaderKey].(map[string]interface{})
	require.True(t, ok, "the raw header map must not be replaced by a query parameter")
	require.Equal(t, "prest", rawHeaders["X-Application"])

	rawParams, ok := data[rawParamKey].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "keep-me", rawParams["slug"])

	// The reserved names are pREST's namespace: a caller sending them is ignored
	// rather than served, so they never reach a template as caller data.
	require.NotContains(t, rawParams, "header")
	require.NotContains(t, rawParams, rawHeaderKey)
	require.NotContains(t, rawParams, rawParamKey)

	// Ordinary parameters are unaffected.
	require.Equal(t, "keep-me", data["slug"])
}

// The client only sees "check your prest logs", so the cause must be logged.
// Not parallel: swaps the default slog logger.
func TestScriptHandler_ExecuteScriptQuery_ExecuteErrorIsLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	scripts := mockgen.NewMockScriptRunner(ctrl)
	scripts.EXPECT().ResolveScript(gomock.Any(), http.MethodGet, "queries", "bad", "").Return(scriptsource.ScriptSource{
		Name: "bad.read.sql", Content: "SELECT bad",
	}, nil)
	scripts.EXPECT().ParseScriptTemplate("bad.read.sql", "SELECT bad", gomock.Any()).Return(`SELECT bad`, nil, nil)

	scanner := mockgen.NewMockScanner(ctrl)
	scanner.EXPECT().Err().Return(errors.New("column bad does not exist")).AnyTimes()
	executor := mockgen.NewMockQueryExecutor(ctrl)
	executor.EXPECT().ExecuteScriptsCtx(gomock.Any(), http.MethodGet, `SELECT bad`, gomock.Any()).Return(scanner)

	h := NewScriptHandler(Deps{Scripts: scripts, Executor: executor, DB: mockgen.NewMockDatabaseRegistry(ctrl), PGDatabase: "prest-test"})
	req := httptest.NewRequest(http.MethodGet, "/queries/bad", nil)
	req = req.WithContext(withTestTimeout(req.Context()))

	_, err := h.ExecuteScriptQuery(req, "queries", "bad")
	require.Error(t, err)
	require.Contains(t, buf.String(), "could not execute script")
	require.Contains(t, buf.String(), "script=bad")
	require.Contains(t, buf.String(), "column bad does not exist")
}
