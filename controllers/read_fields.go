package controllers

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/internal/ident"
	"github.com/prest/prest/v2/internal/reqcols"
)

// columnNotReadableMsg is the 403 a read request gets when it filters, joins,
// groups, orders or counts by a column the caller cannot read
// (GHSA-48r9-g6f9-x3gm, GHSA-r67c-j9x6-j893).
const columnNotReadableMsg = "column %q is not readable on this table"

// tableNotReadableMsg is the 403 a read request gets when it joins a table the
// caller cannot read (GHSA-4w7f-9j4w-86gp).
const tableNotReadableMsg = "table %q is not readable"

// requestColumns returns what the request references outside _select, or
// nothing when the builder does not list it.
func (h *CRUDHandler) requestColumns(r *http.Request) (adapters.RequestColumns, error) {
	lister, ok := h.builder.(adapters.RequestColumnsLister)
	if !ok {
		return adapters.RequestColumns{}, nil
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
		fields, err := h.perms.FieldsPermissions(columnRequest(r, col), database, schema, table, "read", userName)
		return len(fields) > 0, err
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

// unreadableJoin returns the first _join target userName could not read with a
// plain GET, or "". Such a join cannot return a column, but the rows it
// multiplies still count the hidden table's (GHSA-4w7f-9j4w-86gp).
func (h *CRUDHandler) unreadableJoin(r *http.Request, database, schema, userName string) (string, error) {
	refs, err := h.requestColumns(r)
	if err != nil {
		return "", err
	}
	targets := refs.JoinTargets
	if len(targets) == 0 {
		for _, table := range refs.JoinTables {
			targets = append(targets, adapters.JoinTarget{Table: table})
		}
	}
	for _, target := range targets {
		if target.Schema == "" {
			target.Schema = schema
		}
		if !h.perms.TablePermissions(database, target.Schema, target.Table, "read", userName) {
			return target.Table, nil
		}
		fields, err := h.perms.FieldsPermissions(permissionRequest(r), database, target.Schema, target.Table, "read", userName)
		if err != nil {
			return "", err
		}
		if len(fields) == 0 {
			return target.Table, nil
		}
	}
	return "", nil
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
