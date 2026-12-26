package main

import (
	"testing"
	"time"

	"github.com/mrchypark/rhiza"
)

func TestRhizaV055ConfigFromEnvTuning(t *testing.T) {
	t.Setenv("RHIZA_NODE_ID", "beesuh-test")
	t.Setenv("RHIZA_DATA_DIR", t.TempDir())
	t.Setenv("RHIZA_PEER_ADDR", "127.0.0.1:0")
	t.Setenv("RHIZA_WAL_SYNC_INTERVAL", "250ms")
	t.Setenv("RHIZA_WAL_GROUP_COMMIT_DELAY", "2ms")
	t.Setenv("RHIZA_WAL_ASYNC_PERIODIC_SYNC", "true")
	t.Setenv("RHIZA_GENERATION_GUARD_LEASE_TTL", "500ms")
	t.Setenv("RHIZA_ADMISSION_LEASE_TTL", "500ms")
	t.Setenv("RHIZA_OBJSTORE_FLUSH_MAX_SLOTS", "1024")
	t.Setenv("RHIZA_OBJSTORE_FLUSH_MAX_BYTES", "8388608")
	t.Setenv("RHIZA_MAX_UNFLUSHED_WAL_BYTES", "16777216")

	cfg, err := rhiza.ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv valid v0.55.0 tuning: %v", err)
	}
	if cfg.WALSyncInterval != 250*time.Millisecond ||
		cfg.WALGroupCommitDelay != 2*time.Millisecond ||
		!cfg.WALAsyncPeriodicSync ||
		cfg.GenerationGuardLeaseTTL != 500*time.Millisecond ||
		cfg.AdmissionLeaseTTL != 500*time.Millisecond ||
		cfg.ObjStoreFlushMaxSlots != 1024 ||
		cfg.ObjStoreFlushMaxBytes != 8<<20 ||
		cfg.MaxUnflushedWALBytes != 16<<20 {
		t.Fatalf("unexpected parsed v0.55.0 tuning config: %+v", cfg)
	}

	// Out-of-range WAL group commit delay (>10ms) must fail closed.
	t.Setenv("RHIZA_WAL_GROUP_COMMIT_DELAY", "50ms")
	if _, err := rhiza.ConfigFromEnv(); err == nil {
		t.Fatal("expected ConfigFromEnv to reject RHIZA_WAL_GROUP_COMMIT_DELAY=50ms")
	}
}
