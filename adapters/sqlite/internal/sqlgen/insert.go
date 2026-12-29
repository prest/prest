package sqlgen

import "strings"

type Insert struct {
	Table   string
	Columns []string
}

func ParseInsert(query string) (Insert, error) {
	rest, ok := strings.CutPrefix(query, "INSERT INTO ")
	if !ok {
		return Insert{}, errNotInsert
	}
	var ins Insert
	if ins.Table, rest, ok = cutQualified(rest); !ok {
		return Insert{}, errNotInsert
	}
	if rest, ok = strings.CutPrefix(rest, "("); !ok {
		return Insert{}, errNotInsert
	}
	if ins.Columns, rest, ok = cutColumns(rest); !ok || !strings.HasPrefix(rest, " VALUES(") {
		return Insert{}, errNotInsert
	}
	return ins, nil
}

func (i Insert) Row(present []bool) string {
	columns := make([]string, 0, len(i.Columns))
	for n, column := range i.Columns {
		if n < len(present) && present[n] {
			columns = append(columns, column)
		}
	}
	if len(columns) == 0 {
		return "INSERT INTO " + i.Table + " DEFAULT VALUES RETURNING *"
	}
	return "INSERT INTO " + i.Table + "(" + strings.Join(columns, ",") + ") VALUES" + placeholders(len(columns)) + " RETURNING *"
}

func cutColumns(s string) (columns []string, rest string, ok bool) {
	if rest, ok = strings.CutPrefix(s, ")"); ok {
		return nil, rest, true
	}
	for {
		column, after, ok := cutQuoted(s)
		if !ok {
			return nil, s, false
		}
		columns = append(columns, column)
		if rest, ok := strings.CutPrefix(after, ")"); ok {
			return columns, rest, true
		}
		if after, ok = strings.CutPrefix(after, ","); !ok {
			return nil, s, false
		}
		s = strings.TrimPrefix(after, " ")
	}
}

func cutQualified(s string) (name, rest string, ok bool) {
	rest = s
	for {
		if _, rest, ok = cutQuoted(rest); !ok {
			return "", s, false
		}
		after, more := strings.CutPrefix(rest, ".")
		if !more {
			return s[:len(s)-len(rest)], rest, true
		}
		rest = after
	}
}

func cutQuoted(s string) (name, rest string, ok bool) {
	if !strings.HasPrefix(s, `"`) {
		return "", s, false
	}
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}
		if i+1 < len(s) && s[i+1] == '"' {
			i++
			continue
		}
		return s[:i+1], s[i+1:], true
	}
	return "", s, false
}

func placeholders(n int) string {
	return "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")"
}
