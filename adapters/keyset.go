package adapters

import (
	"context"

	"github.com/prest/prest/v2/keyset"
)

type KeysetReader interface {
	KeysetTable(ctx context.Context, ref keyset.Ref) (keyset.Table, error)
	KeysetSelect(read keyset.Read) (keyset.Statement, error)
	KeysetStale(ref keyset.Ref, err error) bool
}
