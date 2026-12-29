package template

import "strings"

type scriptDialect int

const (
	postgresDialect scriptDialect = iota
	mysqlDialect
	sqliteDialect
)

const byteOrderMark = "\ufeff"

var sqliteOperators = wordSet("== <= <> << >= >> != ||")

func NewSQLiteFuncRegistry(templateData map[string]interface{}) *FuncRegistry {
	fr := NewFuncRegistry(templateData)
	fr.sqlite = true
	return fr
}

func (fr *FuncRegistry) dialect() scriptDialect {
	switch {
	case fr.mysql:
		return mysqlDialect
	case fr.sqlite:
		return sqliteDialect
	}
	return postgresDialect
}

func (p *sqlPlacer) sqliteToken(rest string) (bool, error) {
	switch {
	case strings.HasPrefix(rest, byteOrderMark):
		p.copy(len(byteOrderMark))
		return true, nil
	case rest[0] == '[':
		return true, p.bracketed()
	case rest[0] == '?':
		return true, p.numberedParameter(rest)
	case strings.IndexByte("$@#:", rest[0]) >= 0:
		return p.namedParameter(rest)
	}
	return false, nil
}

func (p *sqlPlacer) bracketed() error {
	for p.pos < len(p.src) {
		if p.src[p.pos] == valueMark {
			value := p.takeValue()
			if strings.IndexByte(value, ']') >= 0 {
				return refused("inside brackets")
			}
			p.out.WriteString(value)
			continue
		}
		p.copy(1)
		if p.lastByte() == ']' {
			break
		}
	}
	p.endQuoted(false)
	return nil
}

func (p *sqlPlacer) numberedParameter(rest string) error {
	size := 1
	for size < len(rest) && rest[size] >= '0' && rest[size] <= '9' {
		size++
	}
	if size > 1 && size < len(rest) && rest[size] == valueMark {
		return refused("inside a parameter name")
	}
	p.parameter(size)
	return nil
}

func (p *sqlPlacer) parameter(size int) {
	p.copy(size)
	if p.clause == clauseTable {
		p.clause = ""
	}
	p.prev = valueToken
}

func (p *sqlPlacer) namedParameter(rest string) (bool, error) {
	size, named := 1, false
	for size < len(rest) {
		c := rest[size]
		switch {
		case c == valueMark:
			return true, refused("inside a parameter name")
		case isWordByte(c) && c != '.':
			named = true
			size++
			continue
		case strings.HasPrefix(rest[size:], "::"):
			size += 2
			continue
		case c == '(' && named:
			end := strings.IndexAny(rest[size:], " \t\r\n\f\v)")
			if end < 0 {
				end = len(rest) - size - 1
			}
			size += end + 1
			if strings.IndexByte(rest[:size], valueMark) >= 0 {
				return true, refused("inside a parameter name")
			}
		}
		break
	}
	if !named {
		return false, nil
	}
	p.parameter(size)
	return true, nil
}

func (p *sqlPlacer) endsAtDot(word string) bool {
	rest := p.src[p.pos:]
	return strings.HasSuffix(word, ".") && (strings.HasPrefix(rest, "$") || strings.HasPrefix(rest, byteOrderMark))
}

func (p *sqlPlacer) closesComment(value string) bool {
	return value == "" && p.lastByte() == '*' && p.nextByte() == '/'
}

func (p *sqlPlacer) trim(word string) string {
	if p.dialect == sqliteDialect {
		return strings.Trim(word, " \t\r\n\f\v")
	}
	return strings.TrimSpace(word)
}

func (p *sqlPlacer) joins(word string) bool {
	last, next := p.lastByte(), p.nextByte()
	if word == "" {
		return in(sqliteOperators, string([]byte{last, next}))
	}
	first, end := word[0], word[len(word)-1]
	return last == '?' && first >= '0' && first <= '9' ||
		last == '\'' && first == '\'' ||
		p.endsAtDot(word) ||
		next == '\'' && (end == '\'' || strings.EqualFold(word, "x"))
}
