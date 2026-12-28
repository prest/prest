package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strings"

	"github.com/prest/prest/v2/adapters"
)

const sqlWhitespace = " \t\n\r\f\v"

var errUncountedWriteRows = errors.New("write script returns rows that cannot be counted")

var rowlessKeywords = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "REPLACE": true, "LOAD": true, "SET": true,
	"DO": true, "CALL": true, "CREATE": true, "ALTER": true, "DROP": true, "RENAME": true,
	"TRUNCATE": true, "GRANT": true, "REVOKE": true, "LOCK": true, "UNLOCK": true,
}

var secondKeywordRule = map[string]func(string) bool{
	"LOAD": func(next string) bool { return next == "DATA" || next == "XML" },
	"SET":  func(next string) bool { return next != "STATEMENT" },
}

func leadingKeyword(text string) string {
	word, _, _ := keywordAt(text, 0)
	return word
}

func keywordAt(text string, i int) (string, int, bool) {
	start, ok := skipGap(text, i)
	if !ok || strings.HasPrefix(text[start:], "/*") {
		return "", start, false
	}
	end := wordEnd(text, start)
	word := []byte(text[start:end])
	for i, c := range word {
		if c >= 'a' && c <= 'z' {
			word[i] = c - 'a' + 'A'
		}
	}
	return string(word), end, true
}

func rowlessStatement(text string) bool {
	first, end, _ := keywordAt(text, 0)
	if !rowlessKeywords[first] {
		return false
	}
	rule, ok := secondKeywordRule[first]
	if !ok {
		return true
	}
	second, _, ok := keywordAt(text, end)
	return ok && rule(second)
}

func withErrorNumbers(base map[uint16]bool, numbers ...uint16) map[uint16]bool {
	m := maps.Clone(base)
	for _, n := range numbers {
		m[n] = true
	}
	return m
}

func scriptCountSQL(query, columns string) string {
	return "SELECT /*+ NO_MERGE(prest_w) */ COUNT(*) FROM (\n" + query + "\n) AS prest_w" + columns
}

func (a *Adapter) scriptWrite(ctx context.Context, query string, params []any) adapters.Scanner {
	db, err := a.dbFromCtx(ctx)
	if err != nil {
		return scanErr(err)
	}
	plain, cut := trimTerminator(query)
	texts := []string{cut}
	if plain != cut {
		texts = append(texts, plain)
	}
	for _, text := range texts {
		text = stripLeadingModifiers(text)
		if guardBare(ctx, db, text) != nil {
			continue
		}
		err := a.countScript(ctx, db, text, params)
		if err == nil {
			buf, merr := json.Marshal(map[string]int64{"rows_affected": 0})
			return scanBuf(buf, merr, false)
		}
		if !errors.Is(err, errBoundedRead) && !scriptUnwrappableErrors[mysqlErrorNumber(err)] {
			return scanErr(err)
		}
	}
	if !rowlessStatement(query) {
		slog.Warn("write script refused: it cannot be counted and may return rows")
		return scanErr(errUncountedWriteRows)
	}
	return a.execRowsAffected(ctx, nil, query, params...)
}

func guardBare(ctx context.Context, db queryer, query string) error {
	stmt, err := db.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	_ = stmt.Close()
	return nil
}

func unpreparable(err error) bool {
	n := mysqlErrorNumber(err)
	return unboundableErrors[n] || n == 1295
}

func (a *Adapter) countScript(ctx context.Context, db queryer, query string, params []any) error {
	err := a.scanCount(ctx, db, scriptCountSQL(query, ""), params)
	if mysqlErrorNumber(err) == 1060 {
		names, nerr := a.metadataColumns(ctx, db, query, params)
		if nerr != nil {
			return nerr
		}
		err = a.scanCount(ctx, db, scriptCountSQL(query, columnList(len(names))), params)
	}
	return err
}

func (a *Adapter) scanCount(ctx context.Context, db queryer, query string, params []any) error {
	row, err := a.execQueryRow(ctx, db, query, params...)
	if err != nil {
		return err
	}
	var n int64
	return row.Scan(&n)
}

func trimTerminator(script string) (plain, cut string) {
	plain = strings.TrimRight(script, sqlWhitespace+";")
	cut = plain
	for {
		next := strings.TrimRight(cutCommentTail(cut), sqlWhitespace+";")
		if next == cut {
			return plain, cut
		}
		cut = next
	}
}

func cutCommentTail(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == ';' && isCommentTail(s[i+1:]) {
			return s[:i]
		}
	}
	return s
}

func isCommentTail(t string) bool {
	for i := 0; ; i++ {
		end, ok := skipGap(t, i)
		if !ok {
			return false
		}
		if end == len(t) {
			return true
		}
		if t[end] != ';' {
			return false
		}
		i = end
	}
}

var selectOptions = map[string]bool{
	"ALL": true, "DISTINCT": true, "DISTINCTROW": true, "HIGH_PRIORITY": true,
	"STRAIGHT_JOIN": true, "SQL_SMALL_RESULT": true, "SQL_BIG_RESULT": true,
	"SQL_BUFFER_RESULT": true, "SQL_NO_CACHE": true, "SQL_CALC_FOUND_ROWS": true,
}

var strippedSelectOptions = map[string]bool{
	"HIGH_PRIORITY": true, "SQL_BUFFER_RESULT": true, "SQL_CALC_FOUND_ROWS": true,
}

func stripLeadingModifiers(text string) string {
	start, ok := skipGap(text, 0)
	end := wordEnd(text, start)
	if !ok || !strings.EqualFold(text[start:end], "SELECT") {
		return text
	}
	var b strings.Builder
	b.WriteString(text[:end])
	pos := end
	for {
		wordStart, ok := skipGap(text, pos)
		if !ok {
			break
		}
		next := wordEnd(text, wordStart)
		option := strings.ToUpper(text[wordStart:next])
		if !selectOptions[option] {
			break
		}
		if !strippedSelectOptions[option] {
			b.WriteString(text[pos:next])
		}
		pos = next
	}
	b.WriteString(text[pos:])
	return b.String()
}

func skipGap(s string, i int) (int, bool) {
	for i < len(s) {
		rest := s[i:]
		var comment string
		switch {
		case strings.IndexByte(sqlWhitespace, s[i]) >= 0:
			i++
			continue
		case s[i] == '#' || isDashComment(rest):
			end := strings.IndexByte(rest, '\n')
			if end < 0 {
				end = len(rest)
			}
			comment = rest[:end]
		case isPlainBlockComment(rest):
			end := strings.Index(rest[2:], "*/")
			if end < 0 {
				return i, false
			}
			comment = rest[:end+4]
		default:
			return i, s[i] != 0
		}
		if strings.IndexByte(comment, 0) >= 0 {
			return i, false
		}
		i += len(comment)
	}
	return i, true
}

func isPlainBlockComment(s string) bool {
	return strings.HasPrefix(s, "/*") && !strings.HasPrefix(s, "/*!") &&
		!strings.HasPrefix(s, "/*+") && !strings.HasPrefix(s, "/*M!")
}

func wordEnd(s string, i int) int {
	for i < len(s) && isWordByte(s[i]) {
		i++
	}
	return i
}

func isWordByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isDashComment(s string) bool {
	if !strings.HasPrefix(s, "--") {
		return false
	}
	return len(s) == 2 || s[2] <= ' ' || s[2] == 0x7f
}
