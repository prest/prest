package sqlgen

import (
	"net/http"
	"strings"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/template"
)

type Builder struct {
	cfg *config.Prest
}

func New(cfg *config.Prest) *Builder { return &Builder{cfg: cfg} }

func (b *Builder) SelectFields(fields []string) (string, error) {
	if len(fields) == 0 {
		return "", errMustSelectOneField
	}
	list, err := selectList(fields)
	if err != nil {
		return "", err
	}
	return "SELECT " + list + " FROM", nil
}

func (b *Builder) SelectSQL(selectStr, _, schema, table string) string {
	return selectStr + " " + TableRef(schema, table)
}

func (b *Builder) InsertSQL(_, schema, table, names, placeholders string) string {
	return "INSERT INTO " + TableRef(schema, table) + "(" + names + ") VALUES" + placeholders
}

func (b *Builder) UpdateSQL(_, schema, table, setSyntax string) string {
	return "UPDATE " + TableRef(schema, table) + " SET " + setSyntax
}

func (b *Builder) DeleteSQL(_, schema, table string) string {
	return "DELETE FROM " + TableRef(schema, table)
}

func (b *Builder) OrderByRequest(r *http.Request) (string, error) {
	query := r.URL.Query()
	if query.Get("_korder") != "" {
		return "", errUnsupported
	}
	order := query.Get("_order")
	if order == "" {
		return "", nil
	}
	terms := strings.Split(order, ",")
	for i, term := range terms {
		name, descending := strings.CutPrefix(term, "-")
		quoted, err := quoteRequestName(name)
		if err != nil {
			return "", err
		}
		if descending {
			quoted += " DESC"
		}
		terms[i] = quoted
	}
	return " ORDER BY " + strings.Join(terms, " , "), nil
}

func (b *Builder) PaginateIfPossible(r *http.Request) (string, error) {
	return template.Paginate(r.URL.Query(), b.cfg.MaxRows())
}

func (b *Builder) DistinctClause(r *http.Request) (string, error) {
	if r.URL.Query().Get("_distinct") == "true" {
		return "SELECT DISTINCT", nil
	}
	return "", nil
}

func (b *Builder) CountByRequest(r *http.Request) (string, error) {
	query := r.URL.Query()
	count := query.Get("_count")
	if count == "" {
		return "", nil
	}
	selected := ""
	if raw := query.Get("_select"); raw != "" {
		list, err := selectList(strings.Split(raw, ","))
		if err != nil {
			return "", err
		}
		selected = ", " + list
	}
	fields := strings.Split(count, ",")
	for i, field := range fields {
		if field == "*" {
			continue
		}
		quoted, err := quoteRequestName(field)
		if err != nil {
			return "", err
		}
		fields[i] = quoted
	}
	return "SELECT COUNT(" + strings.Join(fields, ",") + `) AS "count"` + selected + " FROM", nil
}

func (b *Builder) TimeBucketClause(*http.Request) (string, error) { return "", nil }

func (b *Builder) ReturningByRequest(r *http.Request) (string, error) {
	var columns []string
	seen := map[string]bool{}
	star := false
	for _, name := range r.URL.Query()["_returning"] {
		if name == "*" {
			star = true
			continue
		}
		if table, found := strings.CutSuffix(name, ".*"); found {
			if _, err := QuoteIdent(table); err != nil {
				return "", err
			}
			return "", errReturningTable
		}
		quoted, err := QuoteIdent(name)
		if err != nil {
			return "", err
		}
		key := strings.ToLower(name[strings.LastIndexByte(name, '.')+1:])
		if !seen[key] {
			seen[key] = true
			columns = append(columns, quoted)
		}
	}
	if star {
		return "*", nil
	}
	return strings.Join(columns, ", "), nil
}

func selectList(fields []string) (string, error) {
	quoted := make([]string, len(fields))
	for i, field := range fields {
		q, err := selectField(strings.TrimSpace(field))
		if err != nil {
			return "", err
		}
		quoted[i] = q
	}
	return strings.Join(quoted, ","), nil
}
