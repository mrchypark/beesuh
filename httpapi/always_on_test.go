package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/model"
)

func TestAlwaysOnHTTPAPITimersEventsAndCheckpoints(t *testing.T) {
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer modelSrv.Close()

	rt, err := beesuh.Open(context.Background(), beesuh.Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-http-always-on",
		MaxConcurrent: 1,
		Native: &beesuh.NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
			Timers:   true,
			AgentProfiles: map[string]beesuh.AgentProfile{
				"watcher": {AgentID: "watcher", Version: "v1", System: "Watch"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	const tok = "test-operator-token-12345"
	h, err := New(rt, tok)
	if err != nil {
		t.Fatal(err)
	}

	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Schedule timer -> 201 Created.
	rec := do(http.MethodPost, "/v1/timers", map[string]any{
		"workspace_id":        "ws1",
		"timer_id":            "t1",
		"session_key":         "s1",
		"target_key":          "doc:1",
		"fire_at":             time.Now().UTC().Add(time.Hour),
		"cancel_on_event_key": "doc:1:updated",
		"prompt":              map[string]any{"text": "check doc"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/timers = %d (%s), want 201", rec.Code, rec.Body.String())
	}

	// 2. List timers -> 200 OK with 1 timer.
	rec = do(http.MethodGet, "/v1/timers?workspace_id=ws1&target_key=doc:1", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"t1"`)) {
		t.Fatalf("GET /v1/timers = %d (%s)", rec.Code, rec.Body.String())
	}

	// 3. Ingest event -> 202 Accepted and cancels matching timer.
	rec = do(http.MethodPost, "/v1/events", map[string]any{
		"workspace_id": "ws1",
		"event_id":     "ev1",
		"event_key":    "doc:1:updated",
		"session_key":  "s1",
		"target_key":   "doc:1",
		"prompt":       map[string]any{"text": "process update"},
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/events = %d (%s), want 202", rec.Code, rec.Body.String())
	}

	// 4. Delete timer endpoint -> 204 No Content.
	rec = do(http.MethodDelete, "/v1/timers/t1?workspace_id=ws1", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /v1/timers/t1 = %d, want 204", rec.Code)
	}

	// 5. Checkpoint PUT & GET.
	rec = do(http.MethodPut, "/v1/checkpoints", map[string]any{
		"workspace_id":    "ws1",
		"agent_id":        "watcher",
		"target_key":      "doc:1",
		"checkpoint_json": map[string]any{"rev": 5},
		"last_request_id": "evt_ev1",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("PUT /v1/checkpoints = %d (%s), want 204", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/v1/checkpoints?workspace_id=ws1&agent_id=watcher&target_key=doc:1", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"rev":5`)) {
		t.Fatalf("GET /v1/checkpoints = %d (%s)", rec.Code, rec.Body.String())
	}

	// 6. Profiles & profile timer policy sync.
	rec = do(http.MethodGet, "/v1/profiles", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"watcher"`)) {
		t.Fatalf("GET /v1/profiles = %d (%s)", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPut, "/v1/profiles/watcher/timers", map[string]any{
		"workspace_id": "ws1",
		"schedules": []map[string]any{{
			"schedule_id": "hourly-check",
			"cron":        "0 * * * *",
			"timezone":    "Asia/Seoul",
			"target_key":  "ws:docs",
			"enabled":     true,
		}},
		"followup_policy": map[string]any{
			"enabled":                  true,
			"max_chain_depth":          2,
			"max_active_per_workspace": 20,
			"max_ttl_seconds":          3600,
		},
	})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"hourly-check"`)) {
		t.Fatalf("PUT /v1/profiles/watcher/timers = %d (%s)", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/v1/profiles/watcher/timers?workspace_id=ws1", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"hourly-check"`)) {
		t.Fatalf("GET /v1/profiles/watcher/timers = %d (%s)", rec.Code, rec.Body.String())
	}
}
