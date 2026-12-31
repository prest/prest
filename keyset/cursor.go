package keyset

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"unicode/utf8"
)

const cursorVersion = 1

type Cursor struct {
	Position Position
	Skip     int
}

type envelope struct {
	Version     int       `json:"v"`
	Fingerprint string    `json:"f"`
	Values      []*string `json:"k"`
	Skip        int       `json:"s"`
}

func Fingerprint(ref Ref, order []Term, query url.Values) string {
	text, _ := json.Marshal([]any{ref, order, query.Encode()})
	sum := sha256.Sum256(text)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (c Cursor) Encode(fingerprint string) (string, bool) {
	if !c.valid() {
		return "", false
	}
	values := append([]*string{}, c.Position...)
	text, err := json.Marshal(envelope{Version: cursorVersion, Fingerprint: fingerprint, Values: values, Skip: c.Skip})
	if err != nil || base64.RawURLEncoding.EncodedLen(len(text)) > MaxCursor {
		return "", false
	}
	return base64.RawURLEncoding.EncodeToString(text), true
}

func Decode(raw, fingerprint string, terms int) (Cursor, error) {
	if len(raw) > MaxCursor {
		return Cursor{}, ErrInvalid
	}
	text, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return Cursor{}, ErrInvalid
	}
	var e envelope
	if err := json.Unmarshal(text, &e); err != nil {
		return Cursor{}, ErrInvalid
	}
	c := Cursor{Skip: e.Skip}
	if len(e.Values) > 0 {
		c.Position = e.Values
		if len(e.Values) != terms {
			return Cursor{}, ErrInvalid
		}
	}
	if canonical, ok := c.Encode(fingerprint); !ok || canonical != raw {
		return Cursor{}, ErrInvalid
	}
	return c, nil
}

func (c Cursor) valid() bool {
	if c.Skip < 0 || int64(c.Skip) > MaxSkip || (len(c.Position) == 0 && c.Skip == 0) {
		return false
	}
	for _, value := range c.Position {
		if value != nil && !utf8.ValidString(*value) {
			return false
		}
	}
	return true
}
