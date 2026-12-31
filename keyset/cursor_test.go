package keyset

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCursorRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		cursor Cursor
		terms  int
	}{
		{"one value", Cursor{Position: Position{new("42")}}, 1},
		{"a NULL", Cursor{Position: Position{nil, new("42")}}, 2},
		{"an empty text is not a NULL", Cursor{Position: Position{new(""), new("42")}}, 2},
		{"the text null is not a NULL", Cursor{Position: Position{new("null")}}, 1},
		{"a position and a skip", Cursor{Position: Position{new("a")}, Skip: 7}, 1},
		{"a skip without a position", Cursor{Skip: 10}, 3},
		{"the largest skip", Cursor{Skip: MaxSkip}, 1},
		{"quotes, controls and non-ASCII", Cursor{Position: Position{new("\"\\/<&>\x00\r\n\t\u2028 é 日本 \U0001F600 \uFFFD")}}, 1},
		{"every term", Cursor{Position: make(Position, MaxTerms)}, MaxTerms},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, ok := tc.cursor.Encode("fp")
			require.True(t, ok)
			require.Regexp(t, `^[A-Za-z0-9_-]+$`, raw)
			got, err := Decode(raw, "fp", tc.terms)
			require.NoError(t, err)
			require.Equal(t, tc.cursor, got)
		})
	}
}

// What Encode cannot represent it refuses, so that the caller falls back to a skip.
func TestEncodeRefuses(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]Cursor{
		"text that is not UTF-8": {Position: Position{new("ok"), new("a\xffb")}},
		"a negative skip":        {Position: Position{new("a")}, Skip: -1},
		"a skip over the cap":    {Position: Position{new("a")}, Skip: MaxSkip + 1},
		"no position, no skip":   {},
		"an empty position":      {Position: Position{}},
	} {
		raw, ok := c.Encode("fp")
		require.False(t, ok, name)
		require.Empty(t, raw, name)
	}
}

func TestCursorLengthCap(t *testing.T) {
	t.Parallel()

	fingerprint := Fingerprint(Ref{}, nil, nil)
	longest, size := 0, 0
	for n := range MaxCursor {
		raw, ok := Cursor{Position: Position{new(strings.Repeat("x", n))}}.Encode(fingerprint)
		if !ok {
			break
		}
		longest, size = n, len(raw)
		require.LessOrEqual(t, len(raw), MaxCursor)
		_, err := Decode(raw, fingerprint, 1)
		require.NoError(t, err)
	}
	require.Greater(t, longest, 600, "a normal key must fit")
	require.Equal(t, MaxCursor, size, "a cursor of exactly the cap is accepted")

	over := base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"f":"fp","k":["` + strings.Repeat("x", MaxCursor) + `"],"s":0}`))
	_, err := Decode(over, "fp", 1)
	require.ErrorIs(t, err, ErrInvalid)
}

func TestCursorFormat(t *testing.T) {
	t.Parallel()

	raw, ok := Cursor{Position: Position{nil, new("7")}, Skip: 3}.Encode("fp")
	require.True(t, ok)
	text, err := base64.RawURLEncoding.DecodeString(raw)
	require.NoError(t, err)
	require.Equal(t, `{"v":1,"f":"fp","k":[null,"7"],"s":3}`, string(text))
}

func TestDecodeRefuses(t *testing.T) {
	t.Parallel()

	encode := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }
	valid := encode(`{"v":1,"f":"fp","k":["7"],"s":0}`)
	_, err := Decode(valid, "fp", 1)
	require.NoError(t, err)

	cases := map[string]string{
		"nothing":                   "",
		"not base64":                "%%%",
		"padding":                   base64.URLEncoding.EncodeToString([]byte(`{"v":1,"f":"fp","k":["7"],"s":10}`)) + "=",
		"a line break":              valid[:4] + "\r\n" + valid[4:],
		"standard alphabet":         strings.ReplaceAll(encode(`{"v":1,"f":"fp","k":["???~~~"],"s":0}`), "_", "/"),
		"cut short":                 valid[:len(valid)-2],
		"not JSON":                  encode("7"),
		"JSON null":                 encode("null"),
		"an empty object":           encode("{}"),
		"an unknown field":          encode(`{"v":1,"f":"fp","k":["7"],"s":0,"x":1}`),
		"a repeated field":          encode(`{"v":1,"f":"no","f":"fp","k":["7"],"s":0}`),
		"a field in another case":   encode(`{"V":1,"f":"fp","k":["7"],"s":0}`),
		"a missing field":           encode(`{"v":1,"f":"fp","k":["7"]}`),
		"trailing data":             encode(`{"v":1,"f":"fp","k":["7"],"s":0}{}`),
		"trailing space":            encode(`{"v":1,"f":"fp","k":["7"],"s":0} `),
		"another version":           encode(`{"v":2,"f":"fp","k":["7"],"s":0}`),
		"another fingerprint":       encode(`{"v":1,"f":"fq","k":["7"],"s":0}`),
		"too few values":            encode(`{"v":1,"f":"fp","k":[],"s":0}`),
		"too few values and a skip": encode(`{"v":1,"f":"fp","k":null,"s":5}`),
		"too many values":           encode(`{"v":1,"f":"fp","k":["7","8"],"s":0}`),
		"a number as a value":       encode(`{"v":1,"f":"fp","k":[7],"s":0}`),
		"a nested value":            encode(`{"v":1,"f":"fp","k":[["7"]],"s":0}`),
		"a negative skip":           encode(`{"v":1,"f":"fp","k":["7"],"s":-1}`),
		"a skip over the cap":       encode(`{"v":1,"f":"fp","k":["7"],"s":9007199254740993}`),
		"a skip over int64":         encode(`{"v":1,"f":"fp","k":["7"],"s":99999999999999999999}`),
		"a fractional skip":         encode(`{"v":1,"f":"fp","k":["7"],"s":1.5}`),
		"text that is not UTF-8":    encode("{\"v\":1,\"f\":\"fp\",\"k\":[\"\xff\"],\"s\":0}"),
		"half a surrogate pair":     encode(`{"v":1,"f":"fp","k":["\ud800"],"s":0}`),
		"over the cap":              strings.Repeat("A", MaxCursor+1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := Decode(raw, "fp", 1)
			require.ErrorIs(t, err, ErrInvalid)
			require.Equal(t, ErrInvalid.Error(), err.Error(), "the error must not repeat the cursor")
			require.Zero(t, got)
		})
	}

	t.Run("another number of terms", func(t *testing.T) {
		t.Parallel()
		_, err := Decode(valid, "fp", 2)
		require.ErrorIs(t, err, ErrInvalid)
	})
}

func FuzzDecode(f *testing.F) {
	for _, c := range []Cursor{{Position: Position{new("7"), nil}}, {Skip: 5}, {Position: Position{new("a"), new("é\n")}, Skip: 9}} {
		raw, _ := c.Encode("fp")
		f.Add(raw, 2)
	}
	f.Add("", 0)
	f.Add("e30", 1)
	f.Add(base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"f":"fp","k":[[[[`)), 1)
	f.Fuzz(func(t *testing.T, raw string, terms int) {
		c, err := Decode(raw, "fp", terms)
		if err != nil {
			if err != ErrInvalid || c.Position != nil || c.Skip != 0 {
				t.Fatalf("refused with %+v, %v", c, err)
			}
			return
		}
		if len(c.Position) != terms && (len(c.Position) != 0 || c.Skip == 0) {
			t.Fatalf("%d values for %d terms, skip %d", len(c.Position), terms, c.Skip)
		}
		if c.Skip < 0 || c.Skip > MaxSkip || len(raw) > MaxCursor {
			t.Fatalf("out of range: %+v", c)
		}
		// one cursor has one text
		again, ok := c.Encode("fp")
		if !ok || again != raw {
			t.Fatalf("%q encodes again as %q, %v", raw, again, ok)
		}
	})
}

func TestFingerprint(t *testing.T) {
	t.Parallel()

	ref := Ref{Database: "db", Schema: "public", Table: "items"}
	order := []Term{{"grp", true}, {"id", false}}
	parse := func(raw string) url.Values {
		values, err := url.ParseQuery(raw)
		require.NoError(t, err)
		return values
	}
	base := Fingerprint(ref, order, parse("name=$eq.a&_order=-grp"))
	require.Regexp(t, `^[A-Za-z0-9_-]{43}$`, base)

	for name, raw := range map[string]string{
		"the same query":    "name=$eq.a&_order=-grp",
		"another key order": "_order=-grp&name=$eq.a",
	} {
		require.Equal(t, base, Fingerprint(ref, order, parse(raw)), name)
	}
	// every parameter counts: the caller decides which ones to pass
	for name, raw := range map[string]string{
		"another value":     "name=$eq.b&_order=-grp",
		"another filter":    "grp=$eq.a&_order=-grp",
		"one more filter":   "name=$eq.a&_order=-grp&id=1",
		"a repeated filter": "name=$eq.a&name=$eq.a&_order=-grp",
		"no filter":         "_order=-grp",
		"an _or":            "name=$eq.a&_order=-grp&_or=(id=1)",
		"a page size":       "name=$eq.a&_order=-grp&_page_size=5",
		"a page":            "name=$eq.a&_order=-grp&_page=2",
		"a select":          "name=$eq.a&_order=-grp&_select=id",
		"a renderer":        "name=$eq.a&_order=-grp&_renderer=xml",
		"a cursor":          "name=$eq.a&_order=-grp&_cursor=abc",
		"no query":          "",
	} {
		require.NotEqual(t, base, Fingerprint(ref, order, parse(raw)), name)
	}
	require.NotEqual(t,
		Fingerprint(ref, order, parse("a=1&a=2")),
		Fingerprint(ref, order, parse("a=2&a=1")), "the values of a repeated parameter keep their order")
	require.NotEqual(t,
		Fingerprint(ref, order, url.Values{"a": {"\xff"}}),
		Fingerprint(ref, order, url.Values{"a": {"\xfe"}}), "bytes that are not UTF-8 stay apart")

	query := parse("name=$eq.a&_order=-grp")
	for name, other := range map[string]string{
		"database":  Fingerprint(Ref{"other", "public", "items"}, order, query),
		"schema":    Fingerprint(Ref{"db", "other", "items"}, order, query),
		"table":     Fingerprint(Ref{"db", "public", "other"}, order, query),
		"boundary":  Fingerprint(Ref{"d", "bpublic", "items"}, order, query),
		"direction": Fingerprint(ref, []Term{{"grp", false}, {"id", false}}, query),
		"sequence":  Fingerprint(ref, []Term{{"id", false}, {"grp", true}}, query),
		"key":       Fingerprint(ref, order[:1], query),
	} {
		require.NotEqual(t, base, other, name)
	}
	require.Equal(t, parse("name=$eq.a&_order=-grp"), query, "the query is not changed")
}
