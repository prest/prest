package keyset

import "errors"

var ErrInvalid = errors.New("invalid cursor")

const (
	MaxTerms  = 16
	MaxCursor = 1024
	MaxSkip   = 1 << 53
)

type Ref struct{ Database, Schema, Table string }

type Column struct {
	Kind     string
	Nullable bool
}

type Table struct {
	Key       []string
	Columns   map[string]Column
	Unordered bool
}

type Term struct {
	Column string
	Desc   bool
}

type Position []*string

type Read struct {
	Ref
	Fields  []string
	Where   string
	Values  []any
	Order   []Term
	Columns []Column
	After   Position
	Page    string
}

type Statement struct {
	SQL           string
	Values        []any
	Hidden        int
	Row, Position string
}
