package controllers

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

type listingRoute int

const (
	listingTablesRoute listingRoute = iota
	listingSchemaTablesRoute
	listingSchemasRoute
)

const (
	likeAnyRun rune = -1
	likeAnyOne rune = -2
	likeEnd    rune = -3
)

type listingQuery struct {
	and      []listingPredicate
	or       [][]listingPredicate
	order    []listingOrder
	distinct bool
}

type listingPredicate struct {
	column  string
	op      string
	value   string
	values  []string
	pattern []rune
}

type listingComparison func(value string, present bool, p listingPredicate) bool

type listingOrder struct {
	column string
	desc   bool
}

type listingFilterError struct {
	key string
}

func (e listingFilterError) Error() string {
	return "unsupported listing filter: " + e.key
}

var (
	listingOperatorPattern = regexp.MustCompile(`^\$[a-z]+(?:[. ]|$)`)

	listingNameAliases   = []string{"name", "c.relname", "relname", "t.tablename", "tablename", "TABLE_NAME", "table_name"}
	listingSchemaAliases = []string{"schema", "n.nspname", "nspname", "t.schemaname", "schemaname", "TABLE_SCHEMA", "table_schema"}

	listingRowKeys = map[string][]string{
		"name":        {"name", "tablename", "table_name"},
		"schema":      {"schema", "schemaname", "schema_name"},
		"schema_name": {"schema_name", "schema", "nspname"},
	}

	listingComparisons = map[string]listingComparison{
		"$null":    func(_ string, present bool, _ listingPredicate) bool { return !present },
		"$notnull": func(_ string, present bool, _ listingPredicate) bool { return present },
		"$eq":      whenPresent(func(v string, p listingPredicate) bool { return v == p.value }),
		"$ne":      whenPresent(func(v string, p listingPredicate) bool { return v != p.value }),
		"$gt":      whenPresent(func(v string, p listingPredicate) bool { return v > p.value }),
		"$gte":     whenPresent(func(v string, p listingPredicate) bool { return v >= p.value }),
		"$lt":      whenPresent(func(v string, p listingPredicate) bool { return v < p.value }),
		"$lte":     whenPresent(func(v string, p listingPredicate) bool { return v <= p.value }),
		"$in":      whenPresent(func(v string, p listingPredicate) bool { return slices.Contains(p.values, v) }),
		"$nin":     whenPresent(func(v string, p listingPredicate) bool { return !slices.Contains(p.values, v) }),
		"$like":    whenPresent(func(v string, p listingPredicate) bool { return likeMatch(p.pattern, v) }),
		"$nlike":   whenPresent(func(v string, p listingPredicate) bool { return !likeMatch(p.pattern, v) }),
		"$ilike":   whenPresent(func(v string, p listingPredicate) bool { return likeMatch(p.pattern, strings.ToLower(v)) }),
		"$nilike":  whenPresent(func(v string, p listingPredicate) bool { return !likeMatch(p.pattern, strings.ToLower(v)) }),
	}
)

func columnsFor(route listingRoute) map[string]string {
	if route == listingSchemasRoute {
		return map[string]string{"schema_name": "schema_name", "nspname": "schema_name"}
	}
	// /tables rows have no database field (TablesSelect). Accepting the key
	// there matches nothing and answers 200 with an empty list (#1189).
	columns := map[string]string{}
	if route == listingSchemaTablesRoute {
		columns["database"] = "database"
	}
	for _, alias := range listingNameAliases {
		columns[alias] = "name"
	}
	for _, alias := range listingSchemaAliases {
		columns[alias] = "schema"
	}
	if route == listingTablesRoute {
		columns["type"] = "type"
		columns["owner"] = "owner"
	}
	return columns
}

func parseListingQuery(q url.Values, columns map[string]string) (listingQuery, error) {
	var query listingQuery
	keys := make([]string, 0, len(q))
	for key := range q {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if err := query.read(key, q[key], columns); err != nil {
			return listingQuery{}, err
		}
	}
	return query, nil
}

func (q *listingQuery) read(key string, values []string, columns map[string]string) error {
	var err error
	switch {
	case !strings.HasPrefix(key, "_"):
		err = q.readFilters(key, values, columns)
	case key == "_or":
		err = q.readOr(values, columns)
	case key == "_order":
		q.order, err = parseListingOrder(values, columns)
	case key == "_distinct":
		q.distinct, err = parseListingDistinct(values)
	case key == "_korder":
		err = refuseListingValues(key, values)
	}
	return err
}

func (q *listingQuery) readFilters(key string, values []string, columns map[string]string) error {
	for _, raw := range values {
		p, err := parseListingPredicate(key, raw, columns)
		if err != nil {
			return err
		}
		q.and = append(q.and, p)
	}
	return nil
}

func refuseListingValues(key string, values []string) error {
	for _, v := range values {
		if v != "" {
			return listingFilterError{key: key}
		}
	}
	return nil
}

func (q *listingQuery) readOr(values []string, columns map[string]string) error {
	for _, v := range values {
		var group []listingPredicate
		for _, part := range splitListingOrGroup(strings.TrimSpace(v)) {
			pos := strings.Index(part, "=")
			if pos <= 0 {
				continue
			}
			p, err := parseListingPredicate(part[:pos], part[pos+1:], columns)
			if err != nil {
				return err
			}
			group = append(group, p)
		}
		if len(group) > 0 {
			q.or = append(q.or, group)
		}
	}
	return nil
}

func parseListingPredicate(key, raw string, columns map[string]string) (listingPredicate, error) {
	column, ok := columns[key]
	if !ok || raw == "" {
		return listingPredicate{}, listingFilterError{key: key}
	}
	p := listingPredicate{column: column, op: "$eq", value: raw}
	if m := listingOperatorPattern.FindString(raw); m != "" {
		p.op = strings.TrimRight(m, ". ")
		p.value = raw[len(m):]
	}
	if _, known := listingComparisons[p.op]; !known {
		return listingPredicate{}, listingFilterError{key: key}
	}
	p.shapeValue()
	return p, nil
}

func (p *listingPredicate) shapeValue() {
	switch p.op {
	case "$in", "$nin":
		p.values, p.value = strings.Split(p.value, ","), ""
	case "$null", "$notnull":
		p.value = ""
	case "$like", "$nlike", "$ilike", "$nilike":
		p.pattern = compileLike(p.value, p.op == "$ilike" || p.op == "$nilike")
	}
}

func compileLike(like string, fold bool) []rune {
	if fold {
		like = strings.ToLower(like)
	}
	runes := []rune(like)
	pattern := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); i++ {
		switch r := runes[i]; {
		case r == '%':
			pattern = append(pattern, likeAnyRun)
		case r == '_':
			pattern = append(pattern, likeAnyOne)
		case r == '\\' && i+1 < len(runes):
			i++
			pattern = append(pattern, runes[i])
		default:
			pattern = append(pattern, r)
		}
	}
	return pattern
}

func likeMatch(pattern []rune, value string) bool {
	s := []rune(value)
	p, i := 0, 0
	star, mark := -1, 0
	for i < len(s) {
		next := likeAt(pattern, p)
		switch {
		case next == likeAnyOne || next == s[i]:
			p++
			i++
		case next == likeAnyRun:
			star, mark = p, i
			p++
		case star >= 0:
			mark++
			p, i = star+1, mark
		default:
			return false
		}
	}
	for likeAt(pattern, p) == likeAnyRun {
		p++
	}
	return p == len(pattern)
}

func likeAt(pattern []rune, p int) rune {
	if p < len(pattern) {
		return pattern[p]
	}
	return likeEnd
}

func parseListingOrder(values []string, columns map[string]string) ([]listingOrder, error) {
	if len(values) == 0 || values[0] == "" {
		return nil, nil
	}
	terms := strings.Split(values[0], ",")
	order := make([]listingOrder, 0, len(terms))
	for _, term := range terms {
		desc := strings.HasPrefix(term, "-")
		column, ok := columns[strings.TrimPrefix(term, "-")]
		if !ok {
			return nil, listingFilterError{key: "_order"}
		}
		order = append(order, listingOrder{column: column, desc: desc})
	}
	return order, nil
}

func parseListingDistinct(values []string) (bool, error) {
	for _, v := range values {
		if v != "" && v != "true" && v != "false" {
			return false, listingFilterError{key: "_distinct"}
		}
	}
	return len(values) > 0 && values[0] == "true", nil
}

type orGroupSplitter struct {
	v       string
	i       int
	quote   byte
	current strings.Builder
	parts   []string
}

func splitListingOrGroup(v string) []string {
	s := &orGroupSplitter{v: v}
	for s.i < len(s.v) {
		s.step()
	}
	s.flush()
	return s.parts
}

func (s *orGroupSplitter) step() {
	ch := s.v[s.i]
	switch {
	case s.quote != 0:
		s.quoted(ch)
	case strings.HasPrefix(s.v[s.i:], "||"):
		s.flush()
		s.i += 2
	case ch == '\'' || ch == '"':
		s.quote = ch
		s.keep(1)
	case isListingOrSeparator(s.v, s.i):
		s.flush()
		s.i = skipListingSpace(s.v, s.i+2)
	default:
		s.keep(1)
	}
}

func (s *orGroupSplitter) quoted(ch byte) {
	switch {
	case ch != s.quote:
		s.keep(1)
	case strings.HasPrefix(s.v[s.i+1:], string(ch)):
		s.keep(2)
	default:
		s.keep(1)
		s.quote = 0
	}
}

func (s *orGroupSplitter) keep(n int) {
	s.current.WriteString(s.v[s.i : s.i+n])
	s.i += n
}

func (s *orGroupSplitter) flush() {
	if part := strings.TrimSpace(s.current.String()); part != "" {
		s.parts = append(s.parts, part)
	}
	s.current.Reset()
}

func skipListingSpace(v string, i int) int {
	for i < len(v) && unicode.IsSpace(rune(v[i])) {
		i++
	}
	return i
}

func isListingOrSeparator(v string, i int) bool {
	if i+2 >= len(v) || !strings.EqualFold(v[i:i+2], "OR") {
		return false
	}
	if i > 0 && !unicode.IsSpace(rune(v[i-1])) {
		return false
	}
	return unicode.IsSpace(rune(v[i+2]))
}

func (q listingQuery) apply(rows []map[string]any) []map[string]any {
	kept := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if q.matches(row) {
			kept = append(kept, row)
		}
	}
	if len(q.order) > 0 {
		slices.SortStableFunc(kept, q.compare)
	}
	if q.distinct {
		kept = distinctListingRows(kept)
	}
	return kept
}

func (q listingQuery) matches(row map[string]any) bool {
	for _, p := range q.and {
		if !p.matches(row) {
			return false
		}
	}
	if len(q.or) == 0 {
		return true
	}
	for _, group := range q.or {
		for _, p := range group {
			if p.matches(row) {
				return true
			}
		}
	}
	return false
}

func (q listingQuery) compare(a, b map[string]any) int {
	for _, o := range q.order {
		av, aok := listingValue(a, o.column)
		bv, bok := listingValue(b, o.column)
		var c int
		switch {
		case aok && bok:
			c = cmp.Compare(av, bv)
		case aok:
			c = -1
		case bok:
			c = 1
		}
		if o.desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

func listingValue(row map[string]any, column string) (string, bool) {
	keys, ok := listingRowKeys[column]
	if !ok {
		keys = []string{column}
	}
	for _, key := range keys {
		value, present := row[key]
		if !present {
			continue
		}
		if value == nil {
			return "", false
		}
		return fmt.Sprint(value), true
	}
	return "", false
}

func (p listingPredicate) matches(row map[string]any) bool {
	value, present := listingValue(row, p.column)
	compare, known := listingComparisons[p.op]
	return known && compare(value, present, p)
}

func whenPresent(compare func(value string, p listingPredicate) bool) listingComparison {
	return func(value string, present bool, p listingPredicate) bool {
		return present && compare(value, p)
	}
}

func distinctListingRows(rows []map[string]any) []map[string]any {
	seen := make(map[string]bool, len(rows))
	kept := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		key, err := json.Marshal(row)
		if err != nil {
			key = []byte(fmt.Sprint(row))
		}
		if seen[string(key)] {
			continue
		}
		seen[string(key)] = true
		kept = append(kept, row)
	}
	return kept
}
