package querystore

// StoredQuery is a row from prest_queries.
type StoredQuery struct {
	ID            int64  `json:"id,omitempty"`
	DatabaseAlias string `json:"database"`
	Location      string `json:"location"`
	Name          string `json:"name"`
	ReadSQL       string `json:"read_sql,omitempty"`
	WriteSQL      string `json:"write_sql,omitempty"`
	UpdateSQL     string `json:"update_sql,omitempty"`
	DeleteSQL     string `json:"delete_sql,omitempty"`
	Description   string `json:"description,omitempty"`
	CreatedBy     string `json:"created_by,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
	UpdatedAt     string `json:"updated_at,omitempty"`
}

// ImportReport summarizes a filesystem import run.
type ImportReport struct {
	Inserted int
	Updated  int
	Skipped  int
}
