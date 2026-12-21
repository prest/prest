package adapters

import (
	"context"

	"github.com/prest/prest/v2/querystore"
)

// QueryRegistry manages prest_queries rows.
type QueryRegistry interface {
	ListQueries(ctx context.Context, databaseAlias, location string) ([]querystore.StoredQuery, error)
	GetQuery(ctx context.Context, databaseAlias, location, name string) (querystore.StoredQuery, error)
	UpsertQuery(ctx context.Context, query querystore.StoredQuery) error
	DeleteQuery(ctx context.Context, databaseAlias, location, name string) error
	ImportFromFilesystem(ctx context.Context, queriesPath, policy string) (querystore.ImportReport, error)
}
