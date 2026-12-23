package controllers

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// columnDefaultKept lists defaults the classifier accepts as relation-free:
// they come back unchanged.
var columnDefaultKept = []string{
	"", "0", "-1", "1.5", "'-1'::integer", "(0)::numeric", "NULL", "NULL::text", "true", "false",
	"'dflt'::text", "'dflt' :: text", "'dflt'\t::text", "'it''s'::character varying",
	"'x'::character varying(20)", "'{}'::jsonb", "'{}'::text[]", "'2020-01-01'::date",
	"'a'::timestamp without time zone",
	"now()", "CURRENT_TIMESTAMP", "CURRENT_TIMESTAMP(3)", "current_timestamp()", "CURRENT_DATE",
	"gen_random_uuid()", "uuid()", "(now() + '1 day'::interval)",
	"'1.5'::numeric(10, 2)", "'a'::double precision", "'x'::text || 'y'::text", "((((((((0))))))))",
}

// columnDefaultRedacted lists defaults the classifier refuses: each comes back
// as the redacted marker.
var columnDefaultRedacted = []string{
	// relation and sequence references
	"nextval('test_id_seq'::regclass)", `nextval('"Weird"'::regclass)`, "'test'::regclass",
	"'x'::text::regclass", "currval('s')", "ROW(1)::hidden_table",
	// non-built-in or quoted types
	"'a'::status_enum", "'a'::public.mytype", `'a'::"MyType"`, "'a'::character  varying",
	// prefixed strings
	`E'\\x'::text`, "U&'x'",
	// functions outside the list
	"my_func()", "public.now()", "now(x)",
	// other constructs
	"(SELECT 1)", "ARRAY[1]", `'a' COLLATE "C"`, "0 -- x", "0 /* x */", "0;", "0--1", "0 + --1",
	// bare text and identifiers
	"dflt", "hello world", "`col`", "NEXT VALUE FOR seq", "seq.nextval",
	// malformed or over a limit
	"'abc", "(((((((((0)))))))))", overLimitDefault, "'a\x00b'", "'\xff'",
	"1.", ".5", "1.5.3", "0x1F", "CURRENT_DATE(3)x", "now", "'a'::text[", "'a'::text(1,2,3)",
	"-x", "(0", "'a'::numeric()", "'a'::numeric(1,)", "NULL(3)", "CURRENT_DATE()",
}

// overLimitDefault is a valid literal one byte over the 256-byte limit.
var overLimitDefault = "'" + strings.Repeat("a", 255) + "'"

func TestColumnDefaultClassifier(t *testing.T) {
	t.Parallel()

	require.Len(t, overLimitDefault, 257)
	atLimit := "'" + strings.Repeat("a", 254) + "'"
	require.Equal(t, atLimit, columnDefault(atLimit), "a 256-byte literal is kept")
	for _, expr := range columnDefaultKept {
		require.Equal(t, expr, columnDefault(expr), "kept: %q", expr)
	}
	for _, expr := range columnDefaultRedacted {
		require.Equal(t, redactedDefault, columnDefault(expr), "redacted: %q", expr)
	}
}

// relationFreeWords is the fixed allowlist the independent tokenizer checks
// unquoted words against: the grammar's keywords, functions and type words.
var relationFreeWords = map[string]bool{
	"null": true, "true": true, "false": true, "without": true, "with": true, "time": true,
	"zone": true, "varying": true, "precision": true,
	"current_timestamp": true, "current_date": true, "current_time": true, "localtimestamp": true,
	"localtime": true, "current_user": true, "session_user": true,
	"now": true, "gen_random_uuid": true, "uuid": true, "uuid_generate_v4": true, "clock_timestamp": true,
	"statement_timestamp": true, "transaction_timestamp": true, "curdate": true, "utc_timestamp": true,
	"text": true, "character": true, "varchar": true, "char": true, "bpchar": true, "smallint": true,
	"integer": true, "int": true, "bigint": true, "int2": true, "int4": true, "int8": true,
	"numeric": true, "decimal": true, "real": true, "double": true, "float4": true, "float8": true,
	"boolean": true, "bool": true, "date": true, "timetz": true, "timestamp": true, "timestamptz": true,
	"interval": true, "json": true, "jsonb": true, "bytea": true, "inet": true, "cidr": true,
	"macaddr": true, "money": true, "bit": true, "varbit": true, "xml": true,
}

func isTestWordByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isTestLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// unquotedSegments splits s into the text outside single-quoted literals and
// reports whether every literal is closed. It is written apart from the
// classifier so the fuzz test does not trust the parser under test.
func unquotedSegments(s string) ([]string, bool) {
	var segments []string
	inQuote := false
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '\'' {
			continue
		}
		if !inQuote {
			segments = append(segments, s[start:i])
		}
		inQuote = !inQuote
		start = i + 1
	}
	if inQuote {
		return segments, false
	}
	return append(segments, s[start:]), true
}

// checkRelationFree reports why an accepted default could name a relation, or
// "" when the independent tokenizer finds nothing.
func checkRelationFree(s string) string {
	if len(s) > 256 {
		return "longer than 256 bytes"
	}
	segments, balanced := unquotedSegments(s)
	if !balanced {
		return "unbalanced quotes"
	}
	for i, seg := range segments {
		// Every segment but the last ends right before an opening quote.
		if i < len(segments)-1 && seg != "" && isTestLetter(seg[len(seg)-1]) {
			return "a letter right before a quote"
		}
		if reason := checkSegment(seg); reason != "" {
			return reason
		}
	}
	return ""
}

func checkSegment(seg string) string {
	for _, bad := range []string{`"`, "`", "--", "/*", ";"} {
		if strings.Contains(seg, bad) {
			return "forbidden token " + bad
		}
	}
	if dotNextToLetter(seg) {
		return "a dot next to a letter"
	}
	return unknownWord(seg)
}

func dotNextToLetter(seg string) bool {
	for i := 0; i < len(seg); i++ {
		if seg[i] != '.' {
			continue
		}
		before := i > 0 && isTestLetter(seg[i-1])
		after := i+1 < len(seg) && isTestLetter(seg[i+1])
		if before || after {
			return true
		}
	}
	return false
}

func unknownWord(seg string) string {
	words := strings.FieldsFunc(seg, func(r rune) bool { return r > 127 || !isTestWordByte(byte(r)) })
	for _, word := range words {
		hasLetter := strings.IndexFunc(word, func(r rune) bool { return isTestLetter(byte(r)) }) >= 0
		if hasLetter && !relationFreeWords[strings.ToLower(word)] {
			return "unknown word " + word
		}
	}
	return ""
}

// checkColumnDefaultProperty fails when columnDefault returns anything but
// its input or the marker, or keeps an input the independent tokenizer flags.
// The marker itself is an unknown word that maps to itself, so it is skipped.
func checkColumnDefaultProperty(t *testing.T, s string) {
	got := columnDefault(s)
	if got != s && got != redactedDefault {
		t.Fatalf("columnDefault(%q) = %q: neither the input nor the marker", s, got)
	}
	if got != s || s == "" || s == redactedDefault {
		return
	}
	if reason := checkRelationFree(s); reason != "" {
		t.Fatalf("columnDefault kept %q: %s", s, reason)
	}
}

// F2: the database parses defaults, so the classifier is checked against an
// independent tokenizer. Whatever it accepts must be closed literals plus
// allowlisted words, with no comment, terminator, identifier quote or
// qualified name outside the literals.
func FuzzColumnDefaultEmitsOnlyRelationFreeText(f *testing.F) {
	for _, seed := range append(append([]string{}, columnDefaultKept...), columnDefaultRedacted...) {
		f.Add(seed)
	}
	f.Fuzz(checkColumnDefaultProperty)
}
