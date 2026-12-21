package registry

import (
	"errors"
	"sort"
	"sync"

	"github.com/prest/prest/v2/adapters"
)

// ErrAdapterNotFound is returned when a requested adapter is not registered.
var ErrAdapterNotFound = errors.New("adapter not registered for database")

// SimpleRegistry is a thread-safe map-based adapter registry.
type SimpleRegistry struct {
	mu       sync.RWMutex
	adapters map[string]adapters.Adapter
}

// NewRegistry creates an empty adapter registry.
func NewRegistry() adapters.Registry {
	return &SimpleRegistry{
		adapters: make(map[string]adapters.Adapter),
	}
}

// Register associates an adapter with a database alias.
func (r *SimpleRegistry) Register(alias string, adapter adapters.Adapter) error {
	if alias == "" {
		return errors.New("adapter alias cannot be empty")
	}
	if adapter == nil {
		return errors.New("adapter cannot be nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters[alias] = adapter
	return nil
}

// Get retrieves an adapter by alias.
func (r *SimpleRegistry) Get(alias string) (adapters.Adapter, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	adapter, ok := r.adapters[alias]
	if !ok {
		return nil, ErrAdapterNotFound
	}
	return adapter, nil
}

// GetAll returns all registered aliases in alphabetical order, so callers do
// not depend on map iteration order.
func (r *SimpleRegistry) GetAll() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	aliases := make([]string, 0, len(r.adapters))
	for alias := range r.adapters {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	return aliases
}

// Aliases is an alias for GetAll.
func (r *SimpleRegistry) Aliases() []string {
	return r.GetAll()
}

// IsRegistered reports whether an alias has an adapter.
func (r *SimpleRegistry) IsRegistered(alias string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.adapters[alias]
	return ok
}
