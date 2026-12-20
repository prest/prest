package adapters

// Registry maps database names/aliases to their corresponding adapters.
// This allows pREST to serve multiple SQL databases simultaneously,
// each with its own adapter (Postgres, TimescaleDB, MySQL, etc).
type Registry interface {
	// Register associates an adapter with a database alias.
	Register(alias string, adapter Adapter) error

	// Get retrieves an adapter by database alias.
	// Returns ErrAdapterNotFound if the alias is not registered.
	Get(alias string) (Adapter, error)

	// GetAll returns all registered adapter aliases, sorted alphabetically.
	GetAll() []string

	// Aliases is a convenience alias for GetAll (for compatibility).
	Aliases() []string

	// IsRegistered reports whether an alias has an adapter.
	IsRegistered(alias string) bool
}
