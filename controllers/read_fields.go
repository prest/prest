package controllers

import (
	"fmt"
	"github.com/prest/prest/v2/requestcolumns"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/internal/reqcols"
)

// columnNotReadableMsg is the 403 a request gets when it filters, joins,
// groups, orders or counts by a column the caller cannot read
// (GHSA-48r9-g6f9-x3gm, GHSA-r67c-j9x6-j893, GHSA-85q4-xhmq-ghr6).
const columnNotReadableMsg = "column %q is not readable on this table"

// tableNotReadableMsg is the 403 a request gets when it joins a table the
// caller cannot read (GHSA-4w7f-9j4w-86gp).
const tableNotReadableMsg = "table %q is not readable"

// requestColumns returns what the request references outside _select, or
// nothing when the builder does not list it.
func (h *CRUDHandler) requestColumns(r *http.Request) (requestcolumns.RequestColumns, error) {
	lister, ok := h.builder.(adapters.RequestColumnsLister)
	if !ok {
		return requestcolumns.RequestColumns{}, nil
	}
	return lister.RequestColumns(r)
}

// unreadableColumn returns the first column the request references outside
// _select, or aggregates in selected (the permitted select list), that the
// field ACL does not let userName read, or "". Readability is decided by the
// adapter's own FieldsPermissions, asked about one column at a time, so the ACL
// rules (bare names belong to the queried table, t.col to the joined table t,
// reserved tables, restrict=false, user overrides) stay in one place. A builder
// that does not list request columns gets only the aggregate check.
func (h *CRUDHandler) unreadableColumn(r *http.Request, database, schema, table, userName string, selected []string) (string, error) {
	refs, err := h.requestColumns(r)
	if err != nil {
		return "", err
	}
	// The adapter matches an aggregate by its quoted text or the table's "*",
	// neither of which proves the column it reads is permitted.
	cols := slices.Clone(refs.Columns)
	for _, field := range selected {
		if col := reqcols.AggregateColumn(field); col != "" {
			cols = append(cols, col)
		}
	}
	if len(cols) == 0 {
		return "", nil
	}
	readable := func(col string) (bool, error) {
		return h.columnReadable(r, database, schema, table, userName, col)
	}
	// A queried table granting "*" lets a bare name through, but SQL resolves
	// an unqualified name to whichever joined table has the column, so it must
	// then be readable on every joined table as well. A restricted join spells
	// that grant "<table>.*".
	all, err := h.perms.FieldsPermissions(columnRequest(r, ""), database, schema, table, "read", userName)
	if err != nil {
		return "", err
	}
	everything := slices.Contains(all, "*")
	wildcard := everything || slices.Contains(all, table+".*")
	for _, col := range cols {
		// What is not an identifier cannot be checked by name. With nothing to
		// hide it goes on to the builder, which rejects it.
		if !ident.IsValid(col) {
			if everything {
				continue
			}
			return col, nil
		}
		if ok, err := readable(col); err != nil || !ok {
			return col, err
		}
		if !wildcard || strings.Contains(col, ".") {
			continue
		}
		for _, joined := range refs.JoinTables {
			if ok, err := readable(joined + "." + col); err != nil || !ok {
				return col, err
			}
		}
	}
	return "", nil
}

func (h *CRUDHandler) columnReadable(r *http.Request, database, schema, table, userName, col string) (bool, error) {
	fields, err := h.perms.FieldsPermissions(columnRequest(r, col), database, schema, table, "read", userName)
	return len(fields) > 0, err
}

// unreadableJoin returns the first _join target userName could not read with a
// plain GET, or "". Such a join cannot return a column, but the rows it
// multiplies still count the hidden table's (GHSA-4w7f-9j4w-86gp). A target
// qualified with a schema the database does not serve is never readable,
// whatever the permissions say.
func (h *CRUDHandler) unreadableJoin(r *http.Request, database, schema, userName string) (string, error) {
	refs, err := h.requestColumns(r)
	if err != nil {
		return "", err
	}
	for _, target := range joinTargets(refs) {
		if h.joinOutOfScope(database, target) {
			return target.Table, nil
		}
		ok, err := h.joinReadable(r, database, schema, userName, target)
		if err != nil {
			return "", err
		}
		if !ok {
			return target.Table, nil
		}
	}
	return "", nil
}

// joinTargets returns the tables the request joins, falling back to the bare
// table names when the adapter reported no schema-qualified targets.
func joinTargets(refs requestcolumns.RequestColumns) []requestcolumns.JoinTarget {
	if len(refs.JoinTargets) > 0 {
		return refs.JoinTargets
	}
	targets := make([]requestcolumns.JoinTarget, 0, len(refs.JoinTables))
	for _, table := range refs.JoinTables {
		targets = append(targets, requestcolumns.JoinTarget{Table: table})
	}
	return targets
}

// joinOutOfScope reports whether a qualified target leaves the routed database.
// On engines whose schemas are databases it must stay in the routed one,
// whatever the table rules say. h.db is used because the request may carry no
// adapter.
func (h *CRUDHandler) joinOutOfScope(database string, target requestcolumns.JoinTarget) bool {
	qualifier := target.Schema
	if i := strings.LastIndex(target.Table, "."); i >= 0 {
		qualifier = target.Table[:i]
	}
	return qualifier != "" && checkSchemaScope(h.db, database, qualifier) != nil
}

// joinReadable reports whether userName can read target with a plain GET: the
// table is readable and at least one of its fields is.
func (h *CRUDHandler) joinReadable(r *http.Request, database, schema, userName string, target requestcolumns.JoinTarget) (bool, error) {
	if target.Schema == "" {
		target.Schema = schema
	}
	if !h.perms.TablePermissions(database, target.Schema, target.Table, "read", userName) {
		return false, nil
	}
	fields, err := h.perms.FieldsPermissions(permissionRequest(r), database, target.Schema, target.Table, "read", userName)
	if err != nil {
		return false, err
	}
	return len(fields) > 0, nil
}

// rejectUnreadable writes 403 and returns true when column, the result of a
// column check, names one the caller cannot read, or when the request joins an
// unreadable table. err is that check's error and answers 400.
func (h *CRUDHandler) rejectUnreadable(w http.ResponseWriter, r *http.Request, database, schema, userName, column string, err error) bool {
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return true
	}
	if column != "" {
		jsonError(w, fmt.Sprintf(columnNotReadableMsg, column), http.StatusForbidden)
		return true
	}
	table, err := h.unreadableJoin(r, database, schema, userName)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return true
	}
	if table != "" {
		jsonError(w, fmt.Sprintf(tableNotReadableMsg, table), http.StatusForbidden)
		return true
	}
	return false
}

// rejectUnreadableFilter is the Update and Delete counterpart of Select's
// reference check: it writes an error and returns true when the query string
// names a column or table the caller cannot read. The number of affected rows
// would otherwise tell whether a hidden value matched, and the write would pick
// its rows by it (GHSA-85q4-xhmq-ghr6).
func (h *CRUDHandler) rejectUnreadableFilter(w http.ResponseWriter, r *http.Request, database, schema, table string) bool {
	userName := currentUserName(r)
	column, err := h.unreadableFilterColumn(r, database, schema, table, userName)
	return h.rejectUnreadable(w, r, database, schema, userName, column, err)
}

// unreadableFilterColumn returns the first column the write request references
// that userName cannot read, or "". Write and delete grants do not authorize a
// filter: affected-row counts would reveal whether an unreadable value matched.
func (h *CRUDHandler) unreadableFilterColumn(r *http.Request, database, schema, table, userName string) (string, error) {
	refs, err := h.requestColumns(r)
	if err != nil || len(refs.Columns) == 0 {
		return "", err
	}
	readable, all, err := h.readableColumns(r, database, schema, table)
	if err != nil {
		return "", err
	}
	if all || len(readable) > 0 {
		return h.unreadableColumn(r, database, schema, table, userName, nil)
	}
	return refs.Columns[0], nil
}

func (h *CRUDHandler) rejectUncheckedWriteFilter(w http.ResponseWriter, r *http.Request, database, schema, table, where string) bool {
	if where == "" || h.perms == nil {
		return false
	}
	refs, err := h.requestColumns(r)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return true
	}
	if len(refs.Columns) > 0 {
		return false
	}
	_, all, err := h.readableColumns(r, database, schema, table)
	if err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return true
	}
	if !all {
		jsonError(w, "filter columns could not be checked against read permissions", http.StatusForbidden)
		return true
	}
	return false
}

// columnRequest clones r keeping only its _join clauses and, when col is set,
// _select=col, so FieldsPermissions answers for exactly that column.
func columnRequest(r *http.Request, col string) *http.Request {
	q := url.Values{}
	if joins := r.URL.Query()["_join"]; len(joins) > 0 {
		q["_join"] = joins
	}
	if col != "" {
		q.Set("_select", col)
	}
	return withQuery(r, q)
}

// countRequest clones r with _select replaced by the ACL-filtered cols, so
// CountByRequest, which re-reads _select, can never project a column the
// normal select list drops.
func countRequest(r *http.Request, cols []string) *http.Request {
	q := r.URL.Query()
	q.Set("_select", strings.Join(cols, ","))
	return withQuery(r, q)
}

func withQuery(r *http.Request, q url.Values) *http.Request {
	req := r.Clone(r.Context())
	u := *req.URL
	u.RawQuery = q.Encode()
	req.URL = &u
	return req
}
