package postgres

import (
	"errors"
	"log/slog"
	"strings"
)

var errCopyStatement = errors.New("statement cannot run as a bounded read")

var rowlessKeywords = map[string]bool{
	"SET": true, "RESET": true, "DISCARD": true, "LOCK": true, "NOTIFY": true, "LISTEN": true,
	"UNLISTEN": true, "VACUUM": true, "ANALYZE": true, "REFRESH": true, "CREATE": true, "ALTER": true,
	"DROP": true, "COMMENT": true, "GRANT": true, "REVOKE": true, "TRUNCATE": true, "CLUSTER": true,
	"REINDEX": true, "CHECKPOINT": true, "DO": true, "CALL": true,
}

func startsWithCopy(text string) bool {
	return driverStartsWithCopy(text) || leadingKeyword(text) == "COPY"
}

func copyRefused(text string) bool {
	if !startsWithCopy(text) {
		return false
	}
	slog.Warn("script refused: it starts with COPY")
	return true
}

func driverStartsWithCopy(query string) bool {
	if len(query) < 4 {
		return false
	}
	var linecmt, blockcmt bool
	for i := 0; i < len(query); i++ {
		c := query[i]
		if linecmt {
			linecmt = c != '\n'
			continue
		}
		if blockcmt {
			blockcmt = !(c == '/' && query[i-1] == '*')
			continue
		}
		if c == '-' && len(query) > i+1 && query[i+1] == '-' {
			linecmt = true
			continue
		}
		if c == '/' && len(query) > i+1 && query[i+1] == '*' {
			blockcmt = true
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}
		return len(query) > i+3 && c|0x20 == 'c' && query[i+1]|0x20 == 'o' &&
			query[i+2]|0x20 == 'p' && query[i+3]|0x20 == 'y'
	}
	return false
}

func leadingKeyword(text string) string {
	start := skipServerGap(text)
	if start >= len(text) || !identStart(text[start]) {
		return ""
	}
	end := start + 1
	for end < len(text) && identCont(text[end]) {
		end++
	}
	word := []byte(text[start:end])
	for i, c := range word {
		if c >= 'a' && c <= 'z' {
			word[i] = c - 'a' + 'A'
		}
	}
	return string(word)
}

func rowlessStatement(text string) bool {
	return rowlessKeywords[leadingKeyword(text)]
}

func skipServerGap(s string) int {
	for i := 0; i < len(s); {
		switch {
		case strings.IndexByte(sqlWhitespace, s[i]) >= 0:
			i++
		case strings.HasPrefix(s[i:], "--"):
			end := strings.IndexAny(s[i:], "\n\r")
			if end < 0 {
				return len(s)
			}
			i += end
		case strings.HasPrefix(s[i:], "/*"):
			n := blockCommentLen(s[i:])
			if n < 0 {
				return len(s)
			}
			i += n
		default:
			return i
		}
	}
	return len(s)
}

func identStart(c byte) bool {
	return c == '_' || c >= 0x80 || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func identCont(c byte) bool {
	return identStart(c) || c == '$' || (c >= '0' && c <= '9')
}
