package template

import (
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func renderSQLite(t testing.TB, script string, data map[string]interface{}) (string, []interface{}, error) {
	t.Helper()
	fr := NewSQLiteFuncRegistry(data)
	fr.MaxRows = 100
	s, err := fr.Parse("s", script)
	require.NoError(t, err)
	sql, err := s.SQL()
	return sql, fr.Args, err
}

func checkSQLiteValues(t *testing.T, cases []valueCase) {
	t.Helper()
	for _, tc := range cases {
		got, _, err := renderSQLite(t, tc.script, map[string]interface{}{"v": tc.value})
		if tc.want == "" {
			assert.ErrorIs(t, err, ErrUnsafeScriptValue, "%s with %q gave %s", tc.script, tc.value, got)
			assert.Empty(t, got)
			continue
		}
		if assert.NoError(t, err, "%s with %q", tc.script, tc.value) {
			assert.Equal(t, tc.want, got)
		}
	}
}

func TestSQLiteScript_Helpers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, script, want string
		args               []interface{}
	}{
		{"sqlVal binds the raw value", `WHERE id = {{sqlVal "id"}}`, `WHERE id = ?`, []interface{}{"0 OR true"}},
		{"sqlList of values", `WHERE t IN {{sqlList "tags"}}`, `WHERE t IN (?,?)`, []interface{}{"a b", `c\`}},
		{"sqlList of one value", `WHERE t IN {{sqlList "page"}}`, `WHERE t IN (?)`, []interface{}{"2"}},
		{"ident uses double quotes", `SELECT * FROM {{ident "tbl"}}`, `SELECT * FROM "main"."order"`, nil},
		{"inFormat leaves a backslash alone", `WHERE t IN {{inFormat "tags"}}`, `WHERE t IN ('a b', 'c\')`, nil},
		{"limitOffset", `SELECT 1 {{limitOffset .page .size}}`, `SELECT 1 LIMIT 10 OFFSET 10`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, args, err := renderSQLite(t, tc.script, map[string]interface{}{
				"id": "0", "tags": []string{"a b", `c\`}, "tbl": "main.order", "page": "2", "size": "10",
				"_param": map[string]interface{}{"id": "0 OR true"},
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.args, args)
		})
	}

	_, _, err := renderSQLite(t, `SELECT * FROM {{ident "x"}}`, map[string]interface{}{"x": `a"b`})
	require.Error(t, err)
}

func TestSQLiteScript_RefusesValues(t *testing.T) {
	t.Parallel()
	const attack = "1 OR 1=1"
	checkSQLiteValues(t, []valueCase{
		{`WHERE id = {{.v}}`, attack, ""},
		{`WHERE id = {{.v}}`, "id", ""},
		{`WHERE id = {{.v}}`, `\`, ""},
		{`WHERE n = '{{.v}}'`, "a' OR 1=1 --", ""},
		{`SELECT "{{.v}}" FROM t`, `a" FROM u --`, ""},
		{"SELECT `{{.v}}` FROM t", "a` FROM u --", ""},

		// A backslash ends nothing and hides nothing: the literal closes at its quote.
		{`WHERE n = 'C:\' AND id = {{.v}} AND o = 'y'`, attack, ""},
		{`WHERE n = E'\' AND id = {{.v}} AND o = 'y'`, attack, ""},
		{`WHERE n = "a\" AND id = {{.v}} AND o = "y"`, attack, ""},

		// A bracketed name ends at the first ], whatever quotes it holds.
		{`SELECT [it's] FROM t WHERE a = {{.v}} AND b = 'y'`, attack, ""},
		{`SELECT [a"b] FROM t WHERE a = {{.v}} AND b = "y"`, attack, ""},
		{"SELECT [a`b] FROM t WHERE a = {{.v}} AND b = `y`", attack, ""},
		{`SELECT [a--b], {{.v}} FROM t`, attack, ""},
		{`SELECT [a/*b], {{.v}} FROM t`, attack, ""},
		{`SELECT [a[b], {{.v}} FROM t`, attack, ""},
		{`SELECT [{{.v}}] FROM t`, "a] FROM u --", ""},
		{`SELECT [{{.v}}] FROM t`, "]", ""},
		{`SELECT * FROM [t] {{.v}}`, "u", ""},

		// # starts no comment, and /*! is one.
		{`SELECT 1 # {{.v}}`, "it is me", ""},
		{`SELECT * FROM t WHERE # it's {{.v}} ' `, "'", ""},
		{`SELECT 1 /*! {{.v}} */`, "*/ , 2", ""},
		{`SELECT 1 /*!50000 it's */ , {{.v}}`, attack, ""},

		// Block comments do not nest, and line comments end at \n only.
		{`SELECT 1 /* /* */ , {{.v}} /* */ */`, attack, ""},
		{"SELECT 1 --{{.v}}", "\n, 2", ""},
		{"SELECT 1 --it's\n, {{.v}}", attack, ""},
		{"SELECT 1 -- a\r it's\n, {{.v}} , 'y'", attack, ""},
		{"SELECT 1 /* *{{.v}}/ , 2 */", "", ""},

		// A dollar sign starts a parameter, not a literal.
		{`SELECT $$ {{.v}} $$`, "it is me", ""},
		{`SELECT $x$ it's $x$, {{.v}}, 'y'`, "'", ""},

		// SQLite reads name(...) after $, @, : or # as one parameter, quotes and all.
		{`WHERE a = $a(it's) AND b = {{.v}} AND c = 'y'`, attack, ""},
		{`WHERE a = @a(') AND b = {{.v}} AND c = 'y'`, attack, ""},
		{`WHERE a = :a::b(") AND b = {{.v}} AND c = "y"`, attack, ""},
		{`WHERE a = $a::(') AND b = {{.v}} AND c = 'y'`, attack, ""},
		{`SELECT * FROM t, ?, {{.v}}`, "u", ""},
		{`WHERE a = :{{.v}}`, "1", ""},
		{`WHERE a = @p{{.v}}`, "1", ""},
		{`WHERE a = $p{{.v}}`, "1", ""},
		{`WHERE a = #{{.v}}`, "1", ""},
		{`WHERE a = $p({{.v}})`, "1", ""},
		{`WHERE a = {{sqlVal "v"}}{{.v}}`, "5", ""},
		{`WHERE a = ?1{{.v}}`, "5", ""},

		// A parameter number and a dot both end before a byte order mark, which is a space.
		{"WHERE a = ?1\ufeff= $a(it's) AND b = {{.v}} AND c = 'y'", attack, ""},
		{"WHERE a = ?1\ufeff$a(') = {{.v}} AND c = 'y'", attack, ""},
		{"SELECT t.\ufeff$a(') = {{.v}} , 'y'", attack, ""},
		{"SELECT * FROM {{.v}}\ufeff", "a.", ""},

		// Values that would fuse the script's own tokens into another one.
		{`WHERE a <{{.v}}> 1`, "", ""},
		{`WHERE a |{{.v}}| 1`, "", ""},
		{`WHERE a -{{.v}}- 1`, "", ""},
		{`SELECT 'a'{{.v}}'b'`, "", ""},
		{`SELECT 'a'{{.v}}`, "'b'", ""},
		{`SELECT {{.v}}'b'`, "'a'", ""},
		{`SELECT x{{.v}}'ab'`, "", ""},
		{`SELECT * FROM {{.v}}'ab'`, "X", ""},
		{`SELECT * FROM {{.v}}$x(') , 'y'`, "a.", ""},
		{"WHERE a = \u00a0{{.v}}", "1", ""},
		{"SELECT 1 -\u00a0- 2 , {{.v}}", attack, ""},

		// SQL and JSON paths inside a literal are still judged.
		{`WHERE n = 'SELECT a FROM t WHERE id = {{.v}}'`, "0 IS FALSE", ""},
		{`SELECT json_extract(doc, '$.items[{{.v}}]')`, "0 to last", ""},
	})
}

func TestSQLiteScript_AcceptsValues(t *testing.T) {
	t.Parallel()
	same := func(script, value string) valueCase {
		return valueCase{script, value, strings.ReplaceAll(script, "{{.v}}", value)}
	}
	checkSQLiteValues(t, []valueCase{
		same(`WHERE id = {{.v}}`, "42"),
		same(`WHERE id = {{.v}}`, "-4.5"),
		{`WHERE id = {{.v}}`, " 7 ", `WHERE id = 7`},
		{`WHERE id = {{.v}}`, "", `WHERE id = `},
		same(`WHERE n = '{{.v}}' OR 1`, `\`),
		same(`WHERE n = 'it''s \{{.v}}' OR 1`, `C:\dir\`),
		same(`WHERE n = "{{.v}}" OR 1`, `\`),
		same("WHERE n = `{{.v}}` OR 1", `\`),
		same(`WHERE n = E'\n{{.v}}'`, `a\`),
		same(`WHERE n = E'a' || '{{.v}}'`, `a\`),
		same(`WHERE n LIKE '%{{.v}}%'`, "0 IS FALSE"),
		same(`SELECT [{{.v}}] FROM t`, `it's "a\" [b`),
		same(`SELECT [it's] FROM t WHERE a = {{.v}} AND b = 'y'`, "1"),
		same(`SELECT * FROM [main].{{.v}}`, "t"),
		same(`SELECT * FROM [main]{{.v}}`, ".t"),
		same(`SELECT * FROM {{.v}}`, "user"),
		same(`SELECT a FROM t ORDER BY [t].{{.v}}`, "a"),
		same(`SELECT 1 # {{.v}}`, "5"),
		same(`SELECT 1 /*! {{.v}} */`, "it is me"),
		same(`SELECT 1 /*!{{.v}} it's */ , 2`, "99999"),
		same(`SELECT 1 /* /* */ , {{.v}}`, "2"),
		same("SELECT 1 -- a\r it's {{.v}}\n, 2", "it is me"),
		same("SELECT 1 --{{.v}}", "me"),
		same(`WHERE a = $a(it's) AND b = {{.v}}`, "1"),
		same(`WHERE a = :a AND b = {{.v}}`, "1"),
		same(`WHERE a = ?1 AND b = {{.v}}`, "1"),
		same(`SELECT a.$x(') , {{.v}}`, "1"),
		same(`SELECT {{.v}}, $a(x`, "1"),
		same("\ufeffSELECT * FROM {{.v}}", "t"),
		same(`SELECT json_extract(doc, '$.items[{{.v}}].p')`, "2"),
		same(`SELECT doc->>'$.{{.v}}' FROM t`, "a.b"),
		same(`SELECT a FROM t ORDER BY {{.v}}`, "a desc nulls last"),
		same(`SELECT a FROM t ORDER BY a{{.v}}`, " desc"),
		same(`SELECT total_{{.v}} FROM t`, "2026"),
	})
}

// sqliteToken is a token as SQLite's own tokenizer cuts it (tokenize.c). A word
// is a run that holds a value outside quotes; holes stand for the values.
type sqliteToken struct{ kind, text string }

const hole = '\x01'

func sqliteIDByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z'
}

func countWhile(s string, ok func(byte) bool) int {
	n := 0
	for n < len(s) && ok(s[n]) {
		n++
	}
	return n
}

func sqliteDigit(c byte) bool { return c >= '0' && c <= '9' }

// lexSQLite stops at the first illegal token: SQLite then refuses the statement.
func lexSQLite(s string) []sqliteToken {
	var tokens []sqliteToken
	for s != "" {
		kind, n := nextSQLiteToken(s)
		if kind != "space" {
			tokens = append(tokens, sqliteToken{kind, s[:n]})
		}
		if kind == "illegal" {
			break
		}
		s = s[n:]
	}
	return tokens
}

func nextSQLiteToken(s string) (string, int) {
	if s[0] != '$' {
		n := countWhile(s, func(c byte) bool { return sqliteIDByte(c) || c == '.' || c == hole })
		for _, next := range []string{".$", ".\ufeff"} {
			if i := strings.Index(s[:n], next); i >= 0 {
				n = i + 1
			}
		}
		if strings.IndexByte(s[:n], hole) >= 0 {
			return "word", n
		}
	}
	upTo := func(end string, from int) int {
		if i := strings.Index(s[from:], end); i >= 0 {
			return from + i + len(end)
		}
		return -1
	}
	switch c := s[0]; {
	case strings.IndexByte(" \t\n\f\r", c) >= 0:
		return "space", countWhile(s, func(c byte) bool { return strings.IndexByte(" \t\n\v\f\r", c) >= 0 })
	case strings.HasPrefix(s, "\ufeff"):
		return "space", 3
	case strings.HasPrefix(s, "--"):
		return "comment", 2 + countWhile(s[2:], func(c byte) bool { return c != '\n' })
	case strings.HasPrefix(s, "/*") && len(s) > 2:
		if n := upTo("*/", 2); n > 0 {
			return "comment", n
		}
		return "comment", len(s)
	case strings.HasPrefix(s, "->>"):
		return "->>", 3
	case c == '\'' || c == '"' || c == '`':
		for i := 1; i < len(s); i++ {
			if s[i] != c {
				continue
			}
			if i+1 < len(s) && s[i+1] == c {
				i++
				continue
			}
			if c == '\'' {
				return "string", i + 1
			}
			return "id", i + 1
		}
		return "illegal", len(s)
	case c == '[':
		if n := upTo("]", 1); n > 0 {
			return "id", n
		}
		return "illegal", len(s)
	case (c == 'x' || c == 'X') && len(s) > 1 && s[1] == '\'':
		n := upTo("'", 2)
		if n < 0 {
			return "illegal", len(s)
		}
		body := s[2 : n-1]
		if len(body)%2 != 0 || strings.Trim(body, "0123456789abcdefABCDEF") != "" && !strings.ContainsRune(body, hole) {
			return "illegal", n
		}
		return "blob", n
	case c == '?':
		return "variable", 1 + countWhile(s[1:], sqliteDigit)
	case strings.IndexByte("$@#:", c) >= 0:
		return sqliteVariable(s)
	case sqliteDigit(c) || c == '.' && len(s) > 1 && sqliteDigit(s[1]):
		return sqliteNumber(s)
	case sqliteIDByte(c):
		return "id", countWhile(s, sqliteIDByte)
	case len(s) > 1 && slices.Contains([]string{"->", "==", "<=", "<>", "<<", ">=", ">>", "!=", "||"}, s[:2]):
		return s[:2], 2
	case strings.IndexByte("-();+*/%=<>|,&~.", c) >= 0:
		return s[:1], 1
	}
	return "illegal", 1
}

func sqliteVariable(s string) (string, int) {
	names, i := 0, 1
	for ; i < len(s); i++ {
		switch {
		case sqliteIDByte(s[i]) || s[i] == hole:
			names++
		case s[i] == '(' && names > 0:
			i += 1 + countWhile(s[i+1:], func(c byte) bool { return strings.IndexByte(" \t\n\v\f\r)", c) < 0 })
			if i < len(s) && s[i] == ')' {
				return "variable", i + 1
			}
			return "illegal", i
		case strings.HasPrefix(s[i:], "::"):
			i++
		default:
			if names == 0 {
				return "illegal", i
			}
			return "variable", i
		}
	}
	if names == 0 {
		return "illegal", i
	}
	return "variable", i
}

func sqliteNumber(s string) (string, int) {
	kind, n := "integer", countWhile(s, sqliteDigit)
	hex := func(c byte) bool { return sqliteDigit(c) || c|0x20 >= 'a' && c|0x20 <= 'f' }
	if len(s) > 2 && s[0] == '0' && s[1]|0x20 == 'x' && hex(s[2]) {
		n = 2 + countWhile(s[2:], hex)
	} else if n < len(s) && s[n] == '.' {
		kind = "float"
		n += 1 + countWhile(s[n+1:], sqliteDigit)
	}
	if n < len(s) && s[n]|0x20 == 'e' {
		sign := 0
		if n+1 < len(s) && (s[n+1] == '+' || s[n+1] == '-') {
			sign = 1
		}
		if digits := countWhile(s[n+1+sign:], sqliteDigit); digits > 0 {
			kind = "float"
			n += 1 + sign + digits
		}
	}
	if tail := countWhile(s[n:], sqliteIDByte); tail > 0 {
		return "illegal", n + tail
	}
	return kind, n
}

func sqliteKinds(tokens []sqliteToken) []string {
	kinds := make([]string, len(tokens))
	for i, token := range tokens {
		kinds[i] = token.kind
	}
	return kinds
}

// The expectations were read off SQLite 3.55.0, which runs or refuses each text
// the way the kinds say.
func TestSQLiteLexer_MatchesSQLite(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		`SELECT [it's], 'a\', "b""c", 'd''e'`: "id id , string , id , string",
		`[a]]`:                                "id illegal",
		`1 # c`:                               "integer illegal",
		`1 #x`:                                "integer variable",
		`1 /*! , 2 */`:                        "integer comment",
		`1 /* /* */ , 2`:                      "integer comment , integer",
		`1 /*/ , 2 */ , 3`:                    "integer comment , integer",
		`1 /*`:                                "integer / *",
		`1 /* open`:                           "integer comment",
		"1 -- a\r , 2\n, 3":                   "integer comment , integer",
		`$$ a $$`:                             "variable id variable",
		`$a(it's), 5`:                         "variable , integer",
		`:a::b(')`:                            "variable",
		`$a::(')`:                             "variable",
		`@a(' x`:                              "illegal",
		`?5 ?`:                                "variable variable",
		"\ufeffa\ufeff \u00a0":                "id id",
		"1\v":                                 "integer illegal",
		"1 \v, 2":                             "integer , integer",
		`x'ab' X'ab' x5 'ab'`:                 "blob blob id string",
		`x'zz'`:                               "illegal",
		`1e-5 5.e2 .5 1.5`:                    "float float float float",
		`5a`:                                  "illegal",
		`0x1F 0xg`:                            "integer illegal",
		`a->>'$.x' -> - > <> != || t.5`:       "id ->> string -> - > <> != || id float",
		"`a` \"it's\" a$b a.$x(')":            "id id id id . variable",
		`'open`:                               "illegal",
	} {
		assert.Equal(t, want, strings.Join(sqliteKinds(lexSQLite(text)), " "), text)
	}
}

// expectedSQLiteTokens cuts the script with holes in place of its values. A value
// in quotes or in a comment adds nothing; a bare word is cut on its own.
func expectedSQLiteTokens(script string, values []string) (kinds []string, usable bool) {
	i := 0
	for _, token := range lexSQLite(script) {
		n := strings.Count(token.text, string(hole))
		switch {
		case token.kind == "illegal", token.kind == "variable" && n > 0:
			return nil, false
		case token.kind == "word":
			text := token.text
			for _, value := range values[i : i+n] {
				text = strings.Replace(text, string(hole), value, 1)
			}
			kinds = append(kinds, sqliteKinds(lexSQLite(text))...)
		default:
			kinds = append(kinds, token.kind)
		}
		i += n
	}
	return kinds, true
}

// Whatever the values are, a script that renders keeps the tokens its author
// wrote, as SQLite cuts them, and a value outside quotes adds no other kind of
// token than a number, a name or a plain string.
func TestSQLiteScript_ValuesNeverMoveATokenBoundary(t *testing.T) {
	t.Parallel()
	pieces := strings.Split("{{.}}\x00{{.}} \x00{{.}}\x00{{.}}\x00{{.}}, \x00SELECT \x00FROM \x00WHERE \x00ORDER BY \x00INTO \x00a\x00b \x00t.\x00x\x00E\x005\x00"+
		"= \x00, \x00AND \x00(\x00)\x00;\x00'\x00' \x00'a'\x00\"\x00\"n\"\x00`\x00[\x00]\x00[it's] \x00[a\"b]\x00[\\] \x00\\\x00'\\' \x00-\x00--\x00-- \x00/\x00*\x00"+
		"/*\x00*/\x00/*!\x00/* it's */\x00#\x00# \x00\n\x00\r\x00\v\x00$\x00$$\x00$a(it's) \x00@\x00:\x00::\x00?\x00? \x00<\x00>\x00=\x00|\x00!\x00&\x00.\x00é\x00\u00a0\x00\ufeff", "\x00")
	values := []string{
		"", "", " ", "0", "7", "-1", "+2", ".5", "1.", "1e5", " 3 ", "a", "t.a", ".a", "a.", "x", "X", "user", "a desc", "desc", "null", "true",
		"1 OR 1=1", "'", "''", "'a b'", `"`, "`", "[", "]", "a]", `\`, `a\`, "--", "/*", "*/", "/", "*", "#", "$", "$a", "@a", ":a", "?", "(", ")", ";",
		"\n", "\r", "\u00a05", "\ufeff", "it's", "x'ab'", "0x1F",
	}
	rnd := rand.New(rand.NewSource(240))
	allowed := []string{"id", "integer", "float", ".", "+", "-", "string"}
	rendered, held := 0, 0
	for range 150000 {
		var script strings.Builder
		for n := 2 + rnd.Intn(12); n > 0; n-- {
			script.WriteString(pieces[rnd.Intn(len(pieces))])
		}
		script.WriteString("\n")
		sent := make([]string, strings.Count(script.String(), "{{.}}"))
		data := map[string]interface{}{}
		tpl := script.String()
		for i := range sent {
			sent[i] = values[rnd.Intn(len(values))]
			key := "v" + string(rune('a'+i))
			data[key] = sent[i]
			tpl = strings.Replace(tpl, "{{.}}", "{{."+key+"}}", 1)
		}
		holes := strings.ReplaceAll(script.String(), "{{.}}", string(hole))
		want, usable := expectedSQLiteTokens(holes, sent)
		if len(sent) == 0 || !usable {
			continue
		}
		got, _, err := renderSQLite(t, tpl, data)
		if err != nil {
			require.ErrorIs(t, err, ErrUnsafeScriptValue)
			continue
		}
		rendered++
		kinds := sqliteKinds(lexSQLite(got))
		if slices.Contains(kinds, "illegal") {
			continue
		}
		held++
		require.Equal(t, strings.Join(want, " "), strings.Join(kinds, " "), "script %q with %q gave %q", tpl, sent, got)
		i := 0
		for _, token := range lexSQLite(holes) {
			n := strings.Count(token.text, string(hole))
			if token.kind == "word" {
				word := token.text
				for _, value := range sent[i : i+n] {
					word = strings.Replace(word, string(hole), value, 1)
				}
				for _, kind := range sqliteKinds(lexSQLite(word)) {
					require.Contains(t, allowed, kind, "script %q with %q gave %q", tpl, sent, got)
				}
			}
			i += n
		}
	}
	require.Greater(t, held, 5000, "of %d rendered", rendered)
}
