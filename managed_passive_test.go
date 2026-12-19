package beesuh

import (
	"context"
	"errors"
	"testing"

	"github.com/mrchypark/rhiza/pkg/managedsql"
)

type migrationProbe struct {
	err         error
	readyCalled bool
	migrations  []managedsql.Migration
}

func (m *migrationProbe) Migrate(_ context.Context, plan []managedsql.Migration) error {
	m.migrations = plan
	return m.err
}
func (m *migrationProbe) Ready(context.Context) error { m.readyCalled = true; return nil }
func TestManagedPassiveMigrationFailsClosed(t *testing.T) {
	failure := errors.New("uncertain migration")
	h := &migrationProbe{err: failure}
	if err := prepareManagedPassive(context.Background(), h); !errors.Is(err, failure) {
		t.Fatalf("error = %v", err)
	}
	if h.readyCalled {
		t.Fatal("ready called after migration failure")
	}
	if len(h.migrations) != len(managedMigrations()) || len(h.migrations) == 0 || h.migrations[0].Version != 1 {
		t.Fatal("missing shared migration plan")
	}
	h.err = nil
	if err := prepareManagedPassive(context.Background(), h); err != nil || !h.readyCalled {
		t.Fatalf("ready: %v", err)
	}
}
