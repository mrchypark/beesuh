package beesuh

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/rhiza"
)

func TestInitStorageReopen(t *testing.T) {
	ctx := context.Background()
	data := filepath.Join(t.TempDir(), "new")
	if err := InitStorage(ctx, data); err != nil {
		t.Fatal(err)
	}
	db, lock, err := openStorage(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(); _ = lock.Close() })
	// Init must not create application tables.
	rows, err := db.Query(ctx, rhiza.QueryRequest{SQL: "SELECT name FROM sqlite_master WHERE type='table' AND name IN ('sessions', 'runs')", Consistency: rhiza.ConsistencyLinearizable})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows.Rows) != 0 {
		t.Fatalf("init ran application migrations: %v", rows.Rows)
	}
	if err := errors.Join(db.Close(), lock.Close()); err != nil {
		t.Fatal(err)
	}
	var prompts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prompts.Add(1)
		completion(w, "ok", "stop")
	}))
	defer srv.Close()
	openNative := func() *Runtime {
		r, err := Open(ctx, Options{
			DataDir:       data,
			BackendID:     "test",
			MaxConcurrent: 1,
			Native:        &NativeOptions{Provider: model.Config{BaseURL: srv.URL, APIKey: "k", Model: "m"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := openNative()
	defer r.Close()
	if err := InitStorage(ctx, data); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("init while runtime open: %v", err)
	}
	req := Request{WorkspaceID: "workspace", SessionKey: "agent", RequestID: "one", Prompt: Prompt{Text: "hello"}}
	want, err := r.Run(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := InitStorage(ctx, data); err != nil {
		t.Fatal(err)
	}
	r = openNative()
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	got, err := r.Run(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.RequestID != want.RequestID || got.Output == nil {
		t.Fatalf("lost stored result: %+v", got)
	}
	if prompts.Load() != 1 {
		t.Fatalf("replayed %d prompts", prompts.Load())
	}
}

func TestInitStorageWithConfiguredNode(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	config := &rhiza.Config{NodeID: "node-1", PeerAddr: "127.0.0.1:0"}
	if err := InitStorageWithConfig(ctx, data, config); err != nil {
		t.Fatal(err)
	}
	db, lock, err := openStorageWithConfig(ctx, data, config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close(); _ = lock.Close() }()
	if _, err := db.Query(ctx, rhiza.QueryRequest{SQL: "SELECT 1", Consistency: rhiza.ConsistencyLocal}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "configured Rhiza node becomes ready", db.Ready)
}

func TestInitStorageLockAndFailures(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	db, lock, err := openStorage(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(); _ = lock.Close() })
	if err := InitStorage(ctx, data); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("init while init open: %v", err)
	}
	_, err = Open(ctx, Options{
		DataDir:       data,
		BackendID:     "test",
		MaxConcurrent: 1,
		Native:        &NativeOptions{Provider: model.Config{BaseURL: "http://127.0.0.1:1/v1", APIKey: "k", Model: "m"}},
	})
	if err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("runtime while init open: %v", err)
	}
	if err := errors.Join(db.Close(), lock.Close()); err != nil {
		t.Fatal(err)
	}
	if err := InitStorage(ctx, ""); err == nil {
		t.Fatal("empty directory accepted")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := InitStorage(ctx, file); err == nil {
		t.Fatal("file accepted as directory")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := InitStorage(canceled, data); err == nil {
		t.Fatal("canceled open succeeded")
	}
	if err := InitStorage(ctx, data); err != nil {
		t.Fatalf("failed open leaked lock: %v", err)
	}
}
