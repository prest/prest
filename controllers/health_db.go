package controllers

import (
	"context"
	"fmt"

	"github.com/prest/prest/v2/adapters"
)

// DefaultCheckList returns the default liveness checks for /_health.
func DefaultCheckList(pinger adapters.DatabasePinger) CheckList {
	return CheckList{
		CheckDBHealth(pinger),
	}
}

// CheckDBHealth verifies the default database connection is alive.
func CheckDBHealth(pinger adapters.DatabasePinger) HealthCheckFunc {
	return func(ctx context.Context) error {
		return pinger.Ping(ctx)
	}
}

// DefaultReadyCheckList returns readiness checks for /_ready.
func DefaultReadyCheckList(checker adapters.ReadinessChecker) CheckList {
	return CheckList{
		func(ctx context.Context) error {
			return checker.PingAll(ctx)
		},
	}
}

func RegistryReadyCheckList(reg adapters.Registry) CheckList {
	return CheckList{
		CheckRegistryHealth(reg),
	}
}

func CheckRegistryHealth(reg adapters.Registry) HealthCheckFunc {
	return func(ctx context.Context) error {
		for _, alias := range reg.GetAll() {
			adapter, err := reg.Get(alias)
			if err != nil {
				return fmt.Errorf("ready check for %q: %w", alias, err)
			}
			pinger, ok := adapter.(adapters.DatabasePinger)
			if !ok {
				continue
			}
			if err := pinger.Ping(ctx); err != nil {
				return fmt.Errorf("ready check for %q: %w", alias, err)
			}
		}
		return nil
	}
}
