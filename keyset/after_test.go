package keyset

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAfterSQL(t *testing.T) {
	t.Parallel()

	const largest, smallest = true, false
	cases := []struct {
		name         string
		terms        []Compare
		nullsLargest bool
		want         string
		bound        []int
	}{
		{"one ascending column", []Compare{{Expr: "k"}}, largest,
			"(k >= $1 AND k > $2)", []int{0, 0}},
		{"one descending column", []Compare{{Expr: "k", Desc: true}}, largest,
			"(k <= $1 AND k < $2)", []int{0, 0}},
		{"mixed directions", []Compare{{Expr: "a", Desc: true}, {Expr: "b"}, {Expr: "k", Desc: true}}, largest,
			"(a <= $1 AND (a < $2 OR (a = $3 AND b > $4) OR (a = $5 AND b = $6 AND k < $7)))", []int{0, 0, 0, 1, 0, 1, 2}},

		// NULLs after the value: they are still to come, and a floor would lose them.
		{"value, ascending, NULLs largest", []Compare{{Expr: "a", Nullable: true}, {Expr: "k"}}, largest,
			"((a > $1 OR a IS NULL) OR (a = $2 AND k > $3))", []int{0, 0, 1}},
		{"value, descending, NULLs smallest", []Compare{{Expr: "a", Desc: true, Nullable: true}, {Expr: "k"}}, smallest,
			"((a < $1 OR a IS NULL) OR (a = $2 AND k > $3))", []int{0, 0, 1}},
		// NULLs before the value: they were read already.
		{"value, descending, NULLs largest", []Compare{{Expr: "a", Desc: true, Nullable: true}, {Expr: "k"}}, largest,
			"(a <= $1 AND (a < $2 OR (a = $3 AND k > $4)))", []int{0, 0, 0, 1}},
		{"value, ascending, NULLs smallest", []Compare{{Expr: "a", Nullable: true}, {Expr: "k"}}, smallest,
			"(a >= $1 AND (a > $2 OR (a = $3 AND k > $4)))", []int{0, 0, 0, 1}},
		// A NULL position: with NULLs last only its ties remain, with NULLs first every value does.
		{"NULL, ascending, NULLs largest", []Compare{{Expr: "a", Nullable: true, Null: true}, {Expr: "k"}}, largest,
			"(a IS NULL AND k > $1)", []int{1}},
		{"NULL, descending, NULLs smallest", []Compare{{Expr: "a", Desc: true, Nullable: true, Null: true}, {Expr: "k"}}, smallest,
			"(a IS NULL AND k > $1)", []int{1}},
		{"NULL, descending, NULLs largest", []Compare{{Expr: "a", Desc: true, Nullable: true, Null: true}, {Expr: "k"}}, largest,
			"(a IS NOT NULL OR (a IS NULL AND k > $1))", []int{1}},
		{"NULL, ascending, NULLs smallest", []Compare{{Expr: "a", Nullable: true, Null: true}, {Expr: "k"}}, smallest,
			"(a IS NOT NULL OR (a IS NULL AND k > $1))", []int{1}},

		{"a nullable second column", []Compare{{Expr: "a"}, {Expr: "b", Nullable: true}, {Expr: "k"}}, largest,
			"(a >= $1 AND (a > $2 OR (a = $3 AND (b > $4 OR b IS NULL)) OR (a = $5 AND b = $6 AND k > $7)))", []int{0, 0, 0, 1, 0, 1, 2}},
		{"a NULL second column", []Compare{{Expr: "a"}, {Expr: "b", Nullable: true, Null: true}, {Expr: "k"}}, largest,
			"(a >= $1 AND (a > $2 OR (a = $3 AND b IS NULL AND k > $4)))", []int{0, 0, 0, 2}},
		{"no floor on request", []Compare{{Expr: "a", NoFloor: true}, {Expr: "k"}}, largest,
			"(a > $1 OR (a = $2 AND k > $3))", []int{0, 0, 1}},
		{"no floor and one column", []Compare{{Expr: "k", NoFloor: true}}, largest,
			"k > $1", []int{0}},

		// A forged cursor can hold a NULL for a column that has none.
		{"a NULL for a NOT NULL column", []Compare{{Expr: "a", Null: true}, {Expr: "k"}}, largest,
			"(a IS NULL AND k > $1)", []int{1}},
		{"nothing can follow", []Compare{{Expr: "a", Nullable: true, Null: true}}, largest,
			"1 = 0", nil},
		{"no position", nil, largest, "1 = 1", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var bound []int
			sql := After(tc.terms, tc.nullsLargest, func(term int) string {
				bound = append(bound, term)
				return fmt.Sprintf("$%d", len(bound))
			})
			require.Equal(t, tc.want, sql)
			require.Equal(t, tc.bound, bound)
		})
	}
}

// The walks below run the SQL that After returns against rows in memory, with
// SQL's three-valued logic, and compare them with a sort that knows nothing of After.

type truth int

const (
	isFalse truth = iota
	isUnknown
	isTrue
)

type condition func(row []*string) truth

type sqlParser struct {
	tokens []string
	args   []*string
}

var sqlToken = regexp.MustCompile(`\(|\)|\$\d+|c\d+|AND|OR|IS NOT NULL|IS NULL|>=|<=|[<>=]|[01]`)

func parseSQL(sql string, args []*string) condition {
	p := &sqlParser{tokens: sqlToken.FindAllString(sql, -1), args: args}
	squeeze := func(text string) string { return strings.ReplaceAll(text, " ", "") }
	if squeeze(sql) != squeeze(strings.Join(p.tokens, "")) {
		panic("unread text in " + sql)
	}
	cond := p.condition()
	if len(p.tokens) != 0 {
		panic("trailing tokens in " + sql)
	}
	return cond
}

func (p *sqlParser) next() string {
	token := p.tokens[0]
	p.tokens = p.tokens[1:]
	return token
}

// condition panics on AND and OR in one group, so the test never relies on precedence.
func (p *sqlParser) condition() condition {
	if p.tokens[0] != "(" {
		return p.comparison()
	}
	p.next()
	parts, joiner := []condition{p.condition()}, ""
	for p.tokens[0] != ")" {
		word := p.next()
		if (word != "AND" && word != "OR") || (joiner != "" && joiner != word) {
			panic("unexpected " + word)
		}
		joiner = word
		parts = append(parts, p.condition())
	}
	p.next()
	return func(row []*string) truth {
		result := parts[0](row)
		for _, part := range parts[1:] {
			if joiner == "AND" {
				result = min(result, part(row))
			} else {
				result = max(result, part(row))
			}
		}
		return result
	}
}

func (p *sqlParser) operand() func(row []*string) *string {
	token := p.next()
	var n int
	switch token[0] {
	case 'c':
		_, _ = fmt.Sscanf(token, "c%d", &n)
		return func(row []*string) *string { return row[n] }
	case '$':
		_, _ = fmt.Sscanf(token, "$%d", &n)
		value := p.args[n-1]
		return func([]*string) *string { return value }
	default:
		return func([]*string) *string { return &token }
	}
}

func (p *sqlParser) comparison() condition {
	left := p.operand()
	op := p.next()
	if op == "IS NULL" || op == "IS NOT NULL" {
		return func(row []*string) truth {
			if (left(row) == nil) == (op == "IS NULL") {
				return isTrue
			}
			return isFalse
		}
	}
	right := p.operand()
	holds := map[string]func(int) bool{
		"=":  func(c int) bool { return c == 0 },
		">":  func(c int) bool { return c > 0 },
		"<":  func(c int) bool { return c < 0 },
		">=": func(c int) bool { return c >= 0 },
		"<=": func(c int) bool { return c <= 0 },
	}[op]
	return func(row []*string) truth {
		l, r := left(row), right(row)
		switch {
		case l == nil || r == nil:
			return isUnknown
		case holds(strings.Compare(*l, *r)):
			return isTrue
		default:
			return isFalse
		}
	}
}

// model is one random table with a random order over it.
type model struct {
	table        Table
	order        []Term
	columns      []int
	nullsLargest bool
	rows         [][]*string
	alphabet     int
}

type tally struct{ nulls, ties, descending, mixed, skips, terms int }

func newModel(rng *rand.Rand) *model {
	width := 1 + rng.IntN(4)
	m := &model{table: Table{Columns: map[string]Column{}}, nullsLargest: rng.IntN(2) == 0, alphabet: 2 + rng.IntN(4)}
	names := numbered("c", width)
	keyWidth := 1 + rng.IntN(width)
	for i, at := range rng.Perm(width) {
		column := Column{Kind: "text", Nullable: rng.IntN(2) == 0}
		if i < keyWidth {
			m.table.Key = append(m.table.Key, names[at])
			// only SQLite lets a key column hold NULL
			column.Nullable = rng.IntN(8) == 0
		}
		m.table.Columns[names[at]] = column
	}
	var raw []string
	for _, at := range rng.Perm(width)[:rng.IntN(width+1)] {
		raw = append(raw, []string{"", "-", "items.", "-items."}[rng.IntN(4)]+names[at])
	}
	order, ok := m.table.Order(strings.Join(raw, ","), "items")
	if !ok {
		panic("not eligible: " + strings.Join(raw, ","))
	}
	m.order = order
	for _, term := range order {
		m.columns = append(m.columns, slices.Index(names, term.Column))
	}
	for range rng.IntN(16) {
		m.insert(rng)
	}
	return m
}

func (m *model) insert(rng *rand.Rand) {
	row := make([]*string, len(m.table.Columns))
	for i := range row {
		if m.table.Columns[fmt.Sprintf("c%d", i)].Nullable && rng.IntN(3) == 0 {
			continue
		}
		row[i] = new(string(rune('a' + rng.IntN(m.alphabet))))
	}
	for _, other := range m.rows {
		if m.sameKey(row, other) {
			return
		}
	}
	m.rows = append(m.rows, row)
}

// sameKey is SQL uniqueness: a key with a NULL in it equals nothing.
func (m *model) sameKey(a, b []*string) bool {
	for _, name := range m.table.Key {
		var i int
		_, _ = fmt.Sscanf(name, "c%d", &i)
		if a[i] == nil || b[i] == nil || *a[i] != *b[i] {
			return false
		}
	}
	return true
}

// compare is the engine's ORDER BY, written without looking at After.
func (m *model) compare(a, b []*string) int {
	for t, term := range m.order {
		i := m.columns[t]
		rank := func(v *string) (int, string) {
			switch {
			case v != nil:
				return 0, *v
			case m.nullsLargest:
				return 1, ""
			default:
				return -1, ""
			}
		}
		ar, av := rank(a[i])
		br, bv := rank(b[i])
		c := cmp.Or(cmp.Compare(ar, br), cmp.Compare(av, bv))
		if term.Desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

func (m *model) sorted() [][]*string {
	rows := slices.Clone(m.rows)
	slices.SortStableFunc(rows, m.compare)
	return rows
}

func (m *model) position(row []*string) Position {
	p := make(Position, len(m.order))
	for t, i := range m.columns {
		p[t] = row[i]
	}
	return p
}

func (m *model) after(t *testing.T, p Position) condition {
	t.Helper()
	terms := make([]Compare, len(m.order))
	for i, term := range m.order {
		terms[i] = Compare{Expr: term.Column, Desc: term.Desc, Nullable: m.table.Columns[term.Column].Nullable, Null: p[i] == nil}
	}
	var args []*string
	sql := After(terms, m.nullsLargest, func(term int) string {
		require.NotNil(t, p[term], "a NULL has no placeholder")
		args = append(args, p[term])
		return fmt.Sprintf("$%d", len(args))
	})
	last := 0
	for _, token := range regexp.MustCompile(`\$\d+`).FindAllString(sql, -1) {
		last++
		require.Equal(t, fmt.Sprintf("$%d", last), token, "placeholders out of order in %s", sql)
	}
	require.Equal(t, len(args), last)
	return parseSQL(sql, args)
}

// read answers one page: the rows after the cursor, in order, past its skip.
func (m *model) read(t *testing.T, c Cursor, size int) [][]*string {
	t.Helper()
	rows := m.sorted()
	if c.Position != nil {
		follows := m.after(t, c.Position)
		rows = slices.DeleteFunc(rows, func(row []*string) bool { return follows(row) != isTrue })
	}
	rows = rows[min(c.Skip, len(rows)):]
	return rows[:min(size, len(rows))]
}

// advance is the rule the controller follows for the next cursor.
func (m *model) advance(c Cursor, page [][]*string) Cursor {
	if p := m.position(page[len(page)-1]); m.table.Positions(m.order, p) {
		return Cursor{Position: p}
	}
	return Cursor{Position: c.Position, Skip: c.Skip + len(page)}
}

func (m *model) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "table %+v order %+v nullsLargest %v\n", m.table, m.order, m.nullsLargest)
	for _, row := range m.sorted() {
		for _, v := range row {
			if v == nil {
				b.WriteString(" NULL")
			} else {
				b.WriteString(" " + *v)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (n *tally) count(m *model) {
	n.terms += len(m.order)
	directions := map[bool]bool{}
	for _, term := range m.order {
		directions[term.Desc] = true
	}
	if directions[true] {
		n.descending++
	}
	if len(directions) == 2 {
		n.mixed++
	}
	seen := map[string]bool{}
	var nulls, ties bool
	for _, row := range m.rows {
		first := row[m.columns[0]]
		if first == nil {
			nulls = true
			continue
		}
		ties = ties || seen[*first]
		seen[*first] = true
	}
	if nulls {
		n.nulls++
	}
	if ties {
		n.ties++
	}
}

func walkTables(t *testing.T, seed uint64, tables int) tally {
	t.Helper()
	var n tally
	rng := rand.New(rand.NewPCG(seed, 1))
	for i := range tables {
		m := newModel(rng)
		n.count(m)
		want := m.sorted()
		size := 1 + rng.IntN(7)
		var got [][]*string
		var c Cursor
		for {
			page := m.read(t, c, size)
			got = append(got, page...)
			if len(page) < size {
				break
			}
			require.LessOrEqual(t, len(got), len(want), "seed %d table %d repeats rows\n%s", seed, i, m.describe())
			c = m.advance(c, page)
			if c.Skip > 0 {
				n.skips++
			}
		}
		require.True(t, slices.EqualFunc(want, got, func(a, b []*string) bool { return &a[0] == &b[0] }),
			"seed %d table %d size %d\n%s", seed, i, size, m.describe())
	}
	return n
}

func TestAfterWalkVisitsEveryRowOnce(t *testing.T) {
	t.Parallel()

	const tables = 2000
	n := walkTables(t, 1, tables)
	// the generator has to reach the hard cases, or the walk proves nothing
	for name, hits := range map[string]int{
		"NULLs in the first column": n.nulls, "ties in the first column": n.ties,
		"descending": n.descending, "mixed directions": n.mixed, "skips": n.skips,
	} {
		require.Greater(t, hits, tables/20, name)
	}
	require.Greater(t, n.terms, 2*tables)
}

// The predicate holds for a row exactly when the row sorts after the position,
// also when the position's own row is gone.
func TestAfterMatchesTheSort(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(2, 1))
	for range 1000 {
		m := newModel(rng)
		if len(m.rows) < 2 {
			continue
		}
		at := rng.IntN(len(m.rows))
		gone := m.rows[at]
		follows := m.after(t, m.position(gone))
		for _, row := range m.rows {
			require.Equal(t, m.compare(row, gone) > 0, follows(row) == isTrue, m.describe())
		}
	}
}

// Rows that stay in the table are read exactly once while others come and go
// on both sides of the position, the position's own row included.
func walkUnderChanges(t *testing.T, seed uint64, tables int) (inserted, deleted int) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 2))
	for i := range tables {
		m := newModel(rng)
		// a skip counts rows, so only a walk whose every row is a position is stable
		if slices.ContainsFunc(m.table.Key, func(name string) bool { return m.table.Columns[name].Nullable }) {
			continue
		}
		size := 1 + rng.IntN(4)
		stays := map[*string]bool{}
		id := func(row []*string) *string {
			for _, v := range row {
				if v != nil {
					return v
				}
			}
			panic("a row without a value")
		}
		for _, row := range m.rows {
			stays[id(row)] = true
		}
		seen := map[*string]int{}
		var c Cursor
		for range 200 {
			page := m.read(t, c, size)
			for _, row := range page {
				seen[id(row)]++
			}
			if len(page) < size {
				break
			}
			c = m.advance(c, page)
			for range rng.IntN(3) {
				before := len(m.rows)
				m.insert(rng)
				inserted += len(m.rows) - before
			}
			if rng.IntN(2) == 0 {
				at := rng.IntN(len(m.rows))
				if rng.IntN(2) == 0 {
					last := page[len(page)-1]
					at = slices.IndexFunc(m.rows, func(row []*string) bool { return id(row) == id(last) })
				}
				if at >= 0 {
					delete(stays, id(m.rows[at]))
					m.rows = slices.Delete(m.rows, at, at+1)
					deleted++
				}
			}
		}
		for row := range stays {
			require.Equal(t, 1, seen[row], "seed %d table %d: a row that stayed\n%s", seed, i, m.describe())
		}
		for _, times := range seen {
			require.Equal(t, 1, times, "seed %d table %d: a row read twice\n%s", seed, i, m.describe())
		}
	}
	return inserted, deleted
}

func TestAfterWalkUnderChanges(t *testing.T) {
	t.Parallel()

	inserted, deleted := walkUnderChanges(t, 3, 1000)
	require.Greater(t, inserted, 300)
	require.Greater(t, deleted, 300)
}
