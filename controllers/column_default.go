package controllers

import (
	"sort"
	"strings"
	"unicode/utf8"
)

const redactedDefault = "redacted"

const (
	maxDefaultLength = 256
	maxDefaultDepth  = 8
)

var defaultKeywords = wordSet(
	"current_timestamp", "current_date", "current_time", "localtimestamp", "localtime",
	"current_user", "session_user",
)

var defaultFunctions = wordSet(
	"now", "gen_random_uuid", "uuid", "uuid_generate_v4", "clock_timestamp", "statement_timestamp",
	"transaction_timestamp", "current_timestamp", "localtimestamp", "curdate", "utc_timestamp",
)

var defaultTypes = longestFirst(
	"text", "character varying", "varchar", "character", "char", "bpchar", "smallint", "integer",
	"int", "bigint", "int2", "int4", "int8", "numeric", "decimal", "real", "double precision",
	"float4", "float8", "boolean", "bool", "date", "time", "time without time zone",
	"time with time zone", "timetz", "timestamp", "timestamp without time zone",
	"timestamp with time zone", "timestamptz", "interval", "uuid", "json", "jsonb", "bytea", "inet",
	"cidr", "macaddr", "money", "bit", "bit varying", "varbit", "xml",
)

func wordSet(words ...string) map[string]bool {
	set := make(map[string]bool, len(words))
	for _, word := range words {
		set[word] = true
	}
	return set
}

func longestFirst(words ...string) []string {
	sort.SliceStable(words, func(i, j int) bool { return len(words[i]) > len(words[j]) })
	return words
}

func columnDefault(expr string) string {
	if expr == "" || relationFreeDefault(expr) {
		return expr
	}
	return redactedDefault
}

func columnDefaultValue(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return columnDefault(v)
	default:
		return redactedDefault
	}
}

func relationFreeDefault(expr string) bool {
	if len(expr) > maxDefaultLength || !utf8.ValidString(expr) || strings.IndexByte(expr, 0) >= 0 {
		return false
	}
	p := &defaultParser{s: expr}
	return p.expr() && p.end()
}

type defaultParser struct {
	s     string
	pos   int
	depth int
}

func (p *defaultParser) peekAt(offset int) byte {
	if i := p.pos + offset; i < len(p.s) {
		return p.s[i]
	}
	return 0
}

func (p *defaultParser) peek() byte {
	return p.peekAt(0)
}

func (p *defaultParser) advance() bool {
	p.pos++
	return true
}

func (p *defaultParser) space() {
	for p.peek() == ' ' || p.peek() == '\t' {
		p.pos++
	}
}

func (p *defaultParser) accept(token string) bool {
	if strings.HasPrefix(p.s[p.pos:], token) {
		p.pos += len(token)
		return true
	}
	return false
}

func (p *defaultParser) end() bool {
	p.space()
	return p.pos == len(p.s)
}

func (p *defaultParser) expr() bool {
	if !p.term() {
		return false
	}
	for {
		p.space()
		if !p.operator() {
			return true
		}
		if !p.term() {
			return false
		}
	}
}

func (p *defaultParser) operator() bool {
	if p.accept("||") {
		return true
	}
	switch p.peek() {
	case '+', '*':
		return p.advance()
	case '-':
		return p.peekAt(1) != '-' && p.advance()
	case '/':
		return p.peekAt(1) != '*' && p.advance()
	}
	return false
}

func (p *defaultParser) term() bool {
	p.space()
	switch c := p.peek(); {
	case c == '+' || c == '-' || isDefaultDigit(c):
		return p.signedNumber()
	case c == '(':
		return p.group() && p.casts()
	default:
		return p.atom() && p.casts()
	}
}

func (p *defaultParser) signedNumber() bool {
	if c := p.peek(); c == '+' || c == '-' {
		if p.peekAt(1) == '-' {
			return false
		}
		p.pos++
		p.space()
	}
	return p.number()
}

func (p *defaultParser) number() bool {
	if !p.digits() {
		return false
	}
	if p.peek() == '.' && isDefaultDigit(p.peekAt(1)) {
		p.pos++
		p.digits()
	}
	return true
}

func (p *defaultParser) digits() bool {
	start := p.pos
	for isDefaultDigit(p.peek()) {
		p.pos++
	}
	return p.pos > start
}

func (p *defaultParser) group() bool {
	p.pos++
	p.depth++
	if p.depth > maxDefaultDepth || !p.expr() {
		return false
	}
	p.space()
	if !p.accept(")") {
		return false
	}
	p.depth--
	return true
}

func (p *defaultParser) atom() bool {
	c := p.peek()
	if c == '\'' {
		return p.quoted()
	}
	if !isDefaultWordStart(c) {
		return false
	}
	return p.wordAtom(strings.ToLower(p.word()))
}

func (p *defaultParser) quoted() bool {
	p.pos++
	for {
		i := strings.IndexByte(p.s[p.pos:], '\'')
		if i < 0 {
			return false
		}
		p.pos += i + 1
		if p.peek() != '\'' {
			return true
		}
		p.pos++
	}
}

func (p *defaultParser) word() string {
	start := p.pos
	for isDefaultWordByte(p.peek()) {
		p.pos++
	}
	return p.s[start:p.pos]
}

func (p *defaultParser) wordAtom(word string) bool {
	if word == "null" || word == "true" || word == "false" {
		return true
	}
	keyword, function := defaultKeywords[word], defaultFunctions[word]
	if !keyword && !function {
		return false
	}
	p.space()
	if p.peek() != '(' {
		return keyword
	}
	return p.callArguments(function)
}

func (p *defaultParser) callArguments(emptyAllowed bool) bool {
	p.pos++
	p.space()
	hasDigits := p.digits()
	p.space()
	return p.accept(")") && (hasDigits || emptyAllowed)
}

func (p *defaultParser) casts() bool {
	for {
		p.space()
		if !p.accept("::") {
			return true
		}
		p.space()
		if !p.castType() {
			return false
		}
	}
}

func (p *defaultParser) castType() bool {
	if !p.typeName() {
		return false
	}
	p.space()
	if p.peek() == '(' && !p.typeModifier() {
		return false
	}
	for {
		p.space()
		if !p.accept("[]") {
			return true
		}
	}
}

func (p *defaultParser) typeName() bool {
	rest := p.s[p.pos:]
	for _, name := range defaultTypes {
		if len(rest) < len(name) || !equalFoldASCII(rest[:len(name)], name) {
			continue
		}
		if len(rest) == len(name) || !isDefaultWordByte(rest[len(name)]) {
			p.pos += len(name)
			return true
		}
	}
	return false
}

func (p *defaultParser) typeModifier() bool {
	p.pos++
	p.space()
	if !p.digits() {
		return false
	}
	p.space()
	if p.accept(",") {
		p.space()
		if !p.digits() {
			return false
		}
		p.space()
	}
	return p.accept(")")
}

func equalFoldASCII(text, lower string) bool {
	for i := 0; i < len(lower); i++ {
		c := text[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func isDefaultDigit(c byte) bool {
	return '0' <= c && c <= '9'
}

func isDefaultWordStart(c byte) bool {
	return c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

func isDefaultWordByte(c byte) bool {
	return isDefaultWordStart(c) || isDefaultDigit(c)
}
