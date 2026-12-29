package sqlite

import (
	"bytes"
	"context"
	"errors"

	"github.com/prest/prest/v2/adapters"
	"github.com/prest/prest/v2/adapters/sqlite/internal/sqlerr"
	"github.com/prest/prest/v2/scanner"
)

var (
	errNotConnector   = errors.New("adapter cannot open a connection")
	errBatchShape     = errors.New("batch values do not match columns")
	errNoBatchColumns = errors.New("batch has no columns")
)

func scanErr(err error) adapters.Scanner {
	return &scanner.PrestScanner{Error: err}
}

func jsonResult(ctx context.Context, buf []byte, err error, isQuery bool) adapters.Scanner {
	if err != nil {
		return scanErr(sqlerr.Wrap(ctx, err))
	}
	return &scanner.PrestScanner{Buff: bytes.NewBuffer(buf), IsQuery: isQuery}
}
