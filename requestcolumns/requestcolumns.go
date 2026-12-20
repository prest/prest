package requestcolumns

// RequestColumns is what a request references outside _select.
type RequestColumns struct {
	// Columns are the columns filtered, joined, grouped, ordered or counted
	// by, as the request names them: "ssn" or "employee_secret.ssn". List a
	// reference you cannot parse as written rather than leaving it out: an
	// invalid identifier is refused unless the caller reads every column.
	Columns []string
	// JoinTables are the _join target tables, schema stripped.
	JoinTables []string
	// JoinTargets are the same tables with the schema the request names, so the
	// controller can require read permission on each.
	JoinTargets []JoinTarget
}

// JoinTarget is a table a _join clause brings into the query. Schema is empty
// when the request names none: the table is then in the queried schema.
type JoinTarget struct {
	Schema string
	Table  string
}
