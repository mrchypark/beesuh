package beesuh

import (
	"context"
	"fmt"

	"github.com/mrchypark/rhiza/pkg/managedsql"
)

// PrepareManagedPassive applies the direct schema plus the managed inbox schema. It does
// not construct a business runtime, reconcile business state, or start workers.
// Any migration error, including an unknown commit, must stop startup.
func PrepareManagedPassive(ctx context.Context, host *managedsql.Host) error {
	return prepareManagedPassive(ctx, host)
}

type passiveMigrationHost interface {
	Migrate(context.Context, []managedsql.Migration) error
	Ready(context.Context) error
}

func prepareManagedPassive(ctx context.Context, host passiveMigrationHost) error {
	if err := host.Migrate(ctx, managedMigrations()); err != nil {
		return fmt.Errorf("managed schema migration: %w", err)
	}
	if err := host.Ready(ctx); err != nil {
		return fmt.Errorf("managed host readiness: %w", err)
	}
	return nil
}
