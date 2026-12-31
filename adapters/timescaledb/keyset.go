package timescaledb

import (
	"context"
	"errors"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/keyset"
)

var ErrNoKeysetReader = errors.New("wrapped adapter does not support keyset reads")

func (a *Adapter) KeysetTable(ctx context.Context, ref keyset.Ref) (keyset.Table, error) {
	reader, ok := a.Adapter.(adapters.KeysetReader)
	if !ok {
		return keyset.Table{}, nil
	}
	return reader.KeysetTable(ctx, ref)
}

func (a *Adapter) KeysetSelect(read keyset.Read) (keyset.Statement, error) {
	reader, ok := a.Adapter.(adapters.KeysetReader)
	if !ok {
		return keyset.Statement{}, ErrNoKeysetReader
	}
	return reader.KeysetSelect(read)
}

func (a *Adapter) KeysetStale(ref keyset.Ref, err error) bool {
	reader, ok := a.Adapter.(adapters.KeysetReader)
	return ok && reader.KeysetStale(ref, err)
}
