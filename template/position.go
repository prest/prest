package template

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	quotedToken = "'"
	valueToken  = "value"

	clauseTable = "table"
	clauseInto  = "into"
	clauseOrder = "order"
)

var (
	numberValue    = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)
	constantValue  = regexp.MustCompile(`^(?i)(true|false|null)$`)
	quotedValue    = regexp.MustCompile(`^'[A-Za-z0-9_.:@/% -]*'$`)
	nameValue      = regexp.MustCompile(`^\.?[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*\.?$`)
	directionValue = regexp.MustCompile(`^(?i)(asc|desc)( +nulls +(first|last))?$`)
	orderValue     = regexp.MustCompile(`^(?i)-?([a-z_][a-z0-9_.]*|[0-9]+)( +(asc|desc)( +nulls +(first|last))?)?$`)
	commentValue   = regexp.MustCompile(`^[A-Za-z0-9_.:@ -]*$`)
	digitsValue    = regexp.MustCompile(`^[0-9]*$`)
	nameStart      = regexp.MustCompile(`^\.?[A-Za-z_]`)
	dollarQuote    = regexp.MustCompile(`^\$([A-Za-z_\x{80}-\x{10FFFF}][A-Za-z0-9_\x{80}-\x{10FFFF}]*)?\$`)

	statementText = regexp.MustCompile(`(?is)(^|;)(\s|\(|\\[ntr]|--[^\n]*\n|/\*.*?\*/|explain\s*(\([^)]*\)|\s(analyze|verbose)\b)*|prepare\s+\w+\s+as\s)*(` +
		`select\b.*(\bfrom\b|\w\(.*\x00)|with\s.*\bas\s*((not\s+)?materialized\s*)?\(|` +
		`truncate\s|(drop|alter)\s+(table|view|schema|index|materialized|sequence|database|role|user|function)\s|copy\s*\(|` +
		`(insert|merge|replace)\s+(ignore\s+)?into\s|update\s.*\bset\s.*=|delete\s.*\bfrom\s.*\bwhere\s|` +
		`create\s.*\bas\b.*\bselect\s|call\s+[\w.]+\(|execute\s+\w+\(|declare\s.*\bbegin\s|do\s+(\$|language\s)|` +
		`begin\s+(select|insert|update|delete|perform|execute|if|for|return)\s|` +
		`(where|and|or|having|from\s.*\bwhere|join\s.*\son)\s.*([=<>]\s*\(?|\bin\s*\([^)]*|\bbetween\s[^;]*)\x00)`)
	pathText = regexp.MustCompile(`^(?is)\s*((strict|lax)\s+)?([-+(!\s]|exists\s*\()*\$\s*(\*\*|\.[^0-9]|[\[?)]|$)|` +
		`\?\s*\(.*@.*\x00|\$[\w.*]*\[[^\]]*\x00|(/|::).*[\w*)]\[[^\]]*\x00`)

	reservedNames = wordSet(`all and any array as asc between by case cast collate current_catalog current_date
		current_role current_schema current_time current_timestamp current_user default delete desc distinct div do
		else end except exists false fetch for from group having ilike in insert intersect into is isnull join
		lateral like limit localtime localtimestamp mod not notnull null offset on only or order over regexp
		returning rlike select session_user set similar some sounds system_user table then true union unknown
		update user using values when where window with xor`)
	clauseEnds = wordSet(`select where having on using set values limit offset fetch for window union except
		intersect returning`)
	definitionHeads = wordSet("create drop alter truncate lock table refresh")
	definitionWords = wordSet("table truncate view index schema")
	statementHeads  = wordSet("select delete update insert with")
	aliasKeywords   = wordSet("select with insert delete values materialized not")
	signedAfter     = wordSet(`= < > + - * / % | & ^ ! ~ # , ( [ : ; and or xor not when then else case select distinct by in
		like between interval limit offset is on where having return div mod all default
		symmetric using to binary with escape`)
)

func wordSet(words string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, w := range strings.Fields(words) {
		set[w] = struct{}{}
	}
	return set
}

func in(set map[string]struct{}, word string) bool {
	_, ok := set[word]
	return ok
}

type sqlFrame struct {
	opener  byte
	clause  string
	head    string
	prev    string
	named   string
	cases   int
	cte     bool
	verb    bool
	defined bool
	tables  bool
}

type sqlPlacer struct {
	src     string
	values  []string
	dialect scriptDialect
	pos     int
	out     strings.Builder
	escaped bool
	hints   int
	stack   []sqlFrame
	sqlFrame
}

func placeValues(src string, values []string, dialect scriptDialect) (string, error) {
	if len(values) == 0 {
		return src, nil
	}
	p := &sqlPlacer{src: src, values: values, dialect: dialect}
	for p.pos < len(p.src) {
		if err := p.next(); err != nil {
			return "", err
		}
	}
	return p.out.String(), nil
}

func (p *sqlPlacer) next() error {
	rest := p.src[p.pos:]
	c := rest[0]
	if p.dialect == sqliteDialect {
		if done, err := p.sqliteToken(rest); done || err != nil {
			return err
		}
	}
	switch {
	case strings.IndexByte(" \t\r\n\f\v", c) >= 0:
		p.copy(1)
		return nil
	case p.lineComment(rest):
		ends := "\r\n"
		if p.dialect != postgresDialect {
			ends = "\n"
		}
		end := strings.IndexAny(rest, ends)
		if end < 0 {
			end = len(rest)
		}
		return p.comment(end)
	case strings.HasPrefix(rest, "/*"):
		return p.blockComment(rest)
	case p.hints > 0 && strings.HasPrefix(rest, "*/"):
		p.hints--
		p.copy(2)
		return nil
	case c == '\'' || c == '"' || c == '`':
		return p.quoted(c)
	}
	p.escaped = false
	switch {
	case c == '$' && p.dialect == postgresDialect && dollarQuote.MatchString(rest):
		return p.dollarQuoted(dollarQuote.FindString(rest))
	case c == valueMark || isWordByte(c):
		return p.word()
	}
	p.symbol(c)
	return nil
}

func (p *sqlPlacer) copy(n int) {
	p.out.WriteString(p.src[p.pos : p.pos+n])
	p.pos += n
}

func (p *sqlPlacer) takeValue() string {
	end := p.pos + 1 + strings.IndexByte(p.src[p.pos+1:], valueMark)
	i, _ := strconv.Atoi(p.src[p.pos+1 : end])
	p.pos = end + 1
	return p.values[i]
}

func (p *sqlPlacer) lastByte() byte {
	if s := p.out.String(); s != "" {
		return s[len(s)-1]
	}
	return 0
}

func (p *sqlPlacer) nextByte() byte {
	if p.pos < len(p.src) {
		return p.src[p.pos]
	}
	return 0
}

func (p *sqlPlacer) lineComment(rest string) bool {
	if p.dialect == mysqlDialect {
		return rest[0] == '#' || rest == "--" || strings.HasPrefix(rest, "--") && (rest[2] <= ' ' || rest[2] == 0x7f) && rest[2] != valueMark
	}
	return strings.HasPrefix(rest, "--")
}

func (p *sqlPlacer) blockComment(rest string) error {
	if p.dialect == mysqlDialect && strings.HasPrefix(rest, "/*!") {
		n := 3
		for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
			n++
		}
		p.hints++
		p.copy(n)
		if p.nextByte() == valueMark {
			return refused("at the start of a versioned comment")
		}
		return nil
	}
	depth, i := 1, 2
	for i < len(rest) && depth > 0 {
		switch {
		case strings.HasPrefix(rest[i:], "*/"):
			depth--
			i += 2
		case p.dialect == postgresDialect && strings.HasPrefix(rest[i:], "/*"):
			depth++
			i += 2
		default:
			i++
		}
	}
	return p.comment(i)
}

func (p *sqlPlacer) comment(n int) error {
	end := p.pos + n
	for p.pos < end {
		if p.src[p.pos] != valueMark {
			p.copy(1)
			continue
		}
		value := p.takeValue()
		if !commentValue.MatchString(value) || p.dialect == sqliteDialect && p.closesComment(value) {
			return refused("inside a comment")
		}
		p.out.WriteString(value)
	}
	return nil
}

func (p *sqlPlacer) quoted(quote byte) error {
	name := quote == '`' || quote == '"' && p.dialect != mysqlDialect
	escapes := !name && (p.dialect == mysqlDialect || p.dialect == postgresDialect && (p.escaped && p.prev == quotedToken || p.escapePrefix()))
	if !name {
		if done, err := p.textHoldingCode(string(quote), escapes); done || err != nil {
			return err
		}
	}
	p.copy(1)
	for p.pos < len(p.src) {
		switch c := p.src[p.pos]; {
		case c == valueMark:
			value := p.takeValue()
			if strings.IndexByte(value, quote) >= 0 {
				return refused("inside quotes")
			}
			if escapes {
				value = escapeBackslashes(value)
			}
			p.out.WriteString(value)
		case c == '\\' && escapes && p.pos+1 < len(p.src) && p.src[p.pos+1] != valueMark:
			p.copy(2)
		case c == '\\' && escapes:
			return refused("after a backslash")
		case c == quote && strings.HasPrefix(p.src[p.pos+1:], string(quote)):
			p.copy(2)
		case c == quote:
			p.copy(1)
			p.endQuoted(escapes)
			return nil
		default:
			p.copy(1)
		}
	}
	return nil
}

func (p *sqlPlacer) endQuoted(escapes bool) {
	p.escaped = escapes
	if p.prev != quotedToken {
		p.named = p.position()
	}
	p.prev = quotedToken
}

func (p *sqlPlacer) escapePrefix() bool {
	s := p.out.String()
	n := len(s)
	return n > 0 && (s[n-1] == 'e' || s[n-1] == 'E') && (n == 1 || !isWordByte(s[n-2]))
}

func (p *sqlPlacer) textHoldingCode(quote string, escapes bool) (bool, error) {
	start, end := p.pos+1, p.pos+1
	for end < len(p.src) && (p.src[end:end+1] != quote || strings.HasPrefix(p.src[end+1:], quote)) {
		if p.src[end:end+1] == quote || escapes && p.src[end] == '\\' {
			end++
		}
		end++
	}
	if end >= len(p.src) || strings.IndexByte(p.src[start:end], valueMark) < 0 {
		return false, nil
	}
	text := strings.ReplaceAll(p.src[start:end], quote+quote, quote)
	switch {
	case !statementText.MatchString(text):
		if pathText.MatchString(text) {
			return false, p.checkPath(text)
		}
		return false, nil
	case escapes && strings.Contains(text, `\`):
		return true, refused("inside a statement held in a string")
	}
	code, err := placeValues(text, p.values, p.dialect)
	if err != nil {
		return true, err
	}
	if escapes {
		code = escapeBackslashes(code)
	}
	p.out.WriteString(quote + strings.ReplaceAll(code, quote, quote+quote) + quote)
	p.pos = end + 1
	p.endQuoted(escapes)
	return true, nil
}

func (p *sqlPlacer) checkPath(text string) error {
	var quote byte
	depth := 0
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == valueMark:
			size := strings.IndexByte(text[i+1:], valueMark)
			n, _ := strconv.Atoi(text[i+1 : i+1+size])
			value := strings.TrimSpace(p.values[n])
			key := depth == 0 && i > 0 && (text[i-1] == '.' || text[i-1] == '/') && nameValue.MatchString(value)
			constant := numberValue.MatchString(value) || constantValue.MatchString(value)
			if quote != 0 && strings.Contains(value, `\`) || quote == 0 && !key && !constant {
				return refused("inside a path")
			}
			i += size + 1
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '[' || c == '(':
			depth++
		case c == ']' || c == ')':
			depth--
		}
	}
	return nil
}

func (p *sqlPlacer) dollarQuoted(tag string) error {
	start := p.pos + len(tag)
	size := strings.Index(p.src[start:], tag)
	if size < 0 {
		return refused("after an open dollar quote")
	}
	body, err := placeValues(p.src[start:start+size], p.values, postgresDialect)
	if err != nil {
		return err
	}
	if strings.Index(body+tag, tag) != len(body) {
		return refused("inside a dollar quote")
	}
	p.out.WriteString(tag + body + tag)
	p.pos = start + size + len(tag)
	p.prev = quotedToken
	return nil
}

func (p *sqlPlacer) word() error {
	var text strings.Builder
	named := nameStart.MatchString(p.src[p.pos:])
	count := 0
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == valueMark {
			value := p.takeValue()
			named = named && digitsValue.MatchString(value)
			count++
			text.WriteString(value)
			continue
		}
		if !isWordByte(c) || p.dialect == sqliteDialect && p.endsAtDot(text.String()) {
			break
		}
		text.WriteByte(c)
		p.pos++
	}
	word := p.trim(text.String())
	if count == 0 {
		p.out.WriteString(word)
		if word == "." && p.prev == quotedToken {
			return nil
		}
		p.scriptWord(strings.ToLower(word))
		return nil
	}
	if p.dialect == sqliteDialect && p.joins(word) {
		return refused("next to another token")
	}
	if err := p.check(word, count); err != nil && !named {
		return err
	}
	p.out.WriteString(word)
	if word != "" {
		p.prev = valueToken
	}
	return nil
}

func (p *sqlPlacer) check(word string, count int) error {
	switch {
	case word == "":
		last := p.lastByte()
		if last == '-' || last == '/' || last != 0 && last == p.nextByte() && strings.IndexByte("'\"`", last) >= 0 {
			return refused("after an operator")
		}
		return nil
	case (word[0] == '-' || word[0] == '+') && (p.lastByte() == word[0] || p.prev != "" && !in(signedAfter, p.prev)):
		return refused("after an operator")
	case numberValue.MatchString(word), count == 1 && quotedValue.MatchString(word):
		return nil
	case constantValue.MatchString(word) && !p.limits():
		return nil
	}
	switch p.positionOf(word) {
	case clauseTable:
		if p.validName(word) {
			return nil
		}
	case clauseOrder:
		if m := orderValue.FindStringSubmatch(word); p.validName(word) || count == 1 && m != nil && !p.reserved(m[1]) {
			return nil
		}
	case "":
		if p.clause == clauseOrder && count == 1 && directionValue.MatchString(word) {
			return nil
		}
	}
	return refused("in this position")
}

func (p *sqlPlacer) limits() bool {
	prev := p.prev
	if n := len(p.stack); prev == "" && n > 0 {
		prev = p.stack[n-1].prev
	}
	return prev == "limit" || prev == "offset" || prev == "first" || prev == "next"
}

func (p *sqlPlacer) positionOf(word string) string {
	if p.prev != quotedToken {
		return p.position()
	}
	last := p.lastByte()
	if last == '.' || word[0] == '.' && (last == '"' || last == '`' || last == ']' && p.dialect == sqliteDialect) {
		return p.named
	}
	return ""
}

func (p *sqlPlacer) position() string {
	switch p.clause {
	case clauseInto:
		if p.prev == "into" {
			return clauseTable
		}
	case clauseOrder:
		if p.prev == "by" || p.prev == "," {
			return clauseOrder
		}
	case clauseTable:
		switch p.prev {
		case "from", "join", "update", "only", "exists", ",", "(":
			return clauseTable
		}
		if in(definitionWords, p.prev) {
			return clauseTable
		}
	}
	return ""
}

func (p *sqlPlacer) scriptWord(word string) {
	previous, item, first := p.prev, p.position() != "", p.head == ""
	p.prev = word
	if first {
		p.head = word
		if word == "insert" && p.opener != 0 && p.meetsParenthesis() {
			p.head = valueToken
		}
	}
	switch {
	case previous == "@" || previous == ":" || previous == "as" && !in(aliasKeywords, word):
		p.prev = valueToken
		return
	case word == "case":
		p.cases++
		return
	case word == "end" && p.cases > 0:
		p.cases--
		return
	case item && !in(aliasKeywords, word):
		return
	}
	switch word {
	case "begin", "then", "else", "loop":
		if p.cases == 0 && p.opener == 0 && (word != "begin" || first) {
			p.sqlFrame = sqlFrame{prev: word}
		}
	case "from":
		p.setTables(previous != "distinct" && (p.opener == 0 || p.opener == '(' && in(statementHeads, p.head)))
	case "join":
		p.setTables(p.tables)
	case "update":
		p.setTables(first && (p.opener == 0 || p.cte) || p.head == "with" && !p.verb && previous == ")")
		p.verb = true
	case "into":
		p.clause = clauseInto
	case "by":
		p.clause = ""
		if previous == "order" || previous == "group" || previous == "partition" {
			p.clause = clauseOrder
		}
	case "on", "using":
		p.clause = ""
	default:
		switch {
		case in(definitionWords, word):
			if p.opener == 0 && in(definitionHeads, p.head) && !p.defined {
				p.clause, p.defined = clauseTable, true
			}
		case in(clauseEnds, word):
			p.clause, p.tables = "", false
			p.verb = p.verb || word == "select"
		}
	}
}

func (p *sqlPlacer) setTables(ok bool) {
	p.clause, p.tables = "", ok
	if ok {
		p.clause = clauseTable
	}
}

func (p *sqlPlacer) meetsParenthesis() bool {
	return strings.HasPrefix(strings.TrimLeft(p.src[p.pos:], " \t\r\n"), "(")
}

func (p *sqlPlacer) symbol(c byte) {
	switch c {
	case '(', '[':
		cte := p.prev == "as" || p.prev == "materialized"
		tables := c == '(' && p.clause == clauseTable && p.position() != ""
		p.stack = append(p.stack, p.sqlFrame)
		p.sqlFrame = sqlFrame{opener: c, cte: cte}
		if tables {
			p.setTables(true)
			p.prev = "("
		}
		p.copy(1)
		return
	case ')', ']':
		if n := len(p.stack); n > 0 {
			p.sqlFrame = p.stack[n-1]
			p.stack = p.stack[:n-1]
		}
	case ';':
		p.stack = nil
		p.sqlFrame = sqlFrame{}
	case ',':
	default:
		if p.clause == clauseTable {
			p.clause = ""
		}
	}
	p.prev = string(c)
	p.copy(1)
}

func (p *sqlPlacer) validName(word string) bool {
	return nameValue.MatchString(word) && !p.reserved(word)
}

func (p *sqlPlacer) reserved(word string) bool {
	word = strings.ToLower(word)
	return in(reservedNames, word) && (p.dialect == postgresDialect || word != "user")
}

func isWordByte(c byte) bool {
	return c == '_' || c == '$' || c == '.' || c >= 0x80 ||
		c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func refused(where string) error {
	return fmt.Errorf("%w %s: outside quotes only a number, true, false or null is accepted; "+
		"print a column or table name with the ident template helper, or bind the value with sqlVal", ErrUnsafeScriptValue, where)
}
