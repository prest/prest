package mock_test

import (
	"errors"
	"testing"

	"github.com/prest/prest/v2/adapters/mock"
)

// TestQueryExample shows how to exercise a caller without a running database.
func TestQueryExample(t *testing.T) {
	// New registers a database/sql driver, so keep this test serial.
	db := mock.New(t)
	unavailable := errors.New("database unavailable")
	db.Items = []mock.Item{
		{Body: []byte(`[{"id":42}]`)},
		{Error: unavailable},
	}

	// QueryCtx consumes one item per call, regardless of the SQL or arguments.
	const query = "SELECT id FROM books WHERE id = $1"
	result := db.QueryCtx(t.Context(), query, 42)
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}

	var books []struct {
		ID int `json:"id"`
	}
	if _, err := result.Scan(&books); err != nil {
		t.Fatal(err)
	}
	if len(books) != 1 || books[0].ID != 42 {
		t.Fatalf("expected one book with ID 42, got %v", books)
	}

	// Check Err before Scan. The second item has an error and no JSON body.
	result = db.QueryCtx(t.Context(), query, 42)
	if !errors.Is(result.Err(), unavailable) {
		t.Fatalf("expected %v, got %v", unavailable, result.Err())
	}
	if len(db.Items) != 0 {
		t.Fatalf("%d unused mock responses", len(db.Items))
	}
}
