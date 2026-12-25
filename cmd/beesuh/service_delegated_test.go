package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/model"
)

func TestServiceDelegatedPrepareAsync(t *testing.T) {
	var delegatedSubject string
	var oauthServer *httptest.Server
	oauthServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/delegated":
			u, p, ok := r.BasicAuth()
			if !ok || u != "beesuh-client" || p != "super-secret" {
				http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
				return
			}
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:delegated-agent" {
				http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "delegated-tok-" + delegatedSubject,
				"token_type":   "Bearer",
			})
		case "/introspect":
			_ = r.ParseForm()
			tok := r.Form.Get("token")
			sub := delegatedSubject
			if tok != "delegated-tok-"+sub {
				http.Error(w, `{"error":"invalid_token"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"active":     true,
				"sub":        sub,
				"iss":        oauthServer.URL,
				"aud":        "beesuh-api",
				"exp":        time.Now().Add(time.Hour).Unix(),
				"nbf":        time.Now().Add(-time.Minute).Unix(),
				"scope":      "openid beesuh:run",
				"token_type": "Bearer",
			})
		case "/userinfo":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"sub": delegatedSubject})
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthServer.Close()

	dir := t.TempDir()
	secretPath := filepath.Join(dir, "client_secret")
	if err := os.WriteFile(secretPath, []byte("super-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "service.json")
	cfgBytes, _ := json.Marshal(map[string]any{
		"issuer":             oauthServer.URL,
		"introspection_url":  oauthServer.URL + "/introspect",
		"userinfo_url":       oauthServer.URL + "/userinfo",
		"delegated_auth_url": oauthServer.URL + "/delegated",
		"client_id":          "beesuh-client",
		"client_secret_file": secretPath,
		"audience":           "beesuh-api",
		"required_scopes":    []string{"openid", "beesuh:run"},
	})
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	svc, err := loadService(cfgPath)
	if err != nil {
		t.Fatalf("loadService: %v", err)
	}
	opts := beesuh.Options{
		Native: &beesuh.NativeOptions{
			Providers: map[string]model.Config{
				"default": {BaseURL: "https://api.example.invalid/v1", Model: "m"},
			},
			DefaultProvider: "default",
		},
	}
	if err := svc.configure(&opts); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if opts.PrepareAsync == nil {
		t.Fatal("expected PrepareAsync to be wired when delegated_auth_url is configured")
	}

	delegatedSubject = "alice"
	uid := serviceUserID(oauthServer.URL, "alice")
	principal := beesuh.Principal{UserID: uid, WorkspaceID: uid}
	authCtx, err := opts.PrepareAsync(context.Background(), principal)
	if err != nil {
		t.Fatalf("PrepareAsync valid principal: %v", err)
	}
	if err := opts.Authorize(authCtx, principal); err != nil {
		t.Fatalf("Authorize after PrepareAsync: %v", err)
	}

	// Mismatched subject returned by delegated endpoint must be rejected.
	delegatedSubject = "bob"
	if _, err := opts.PrepareAsync(context.Background(), principal); !errors.Is(err, beesuh.ErrForbidden) {
		t.Fatalf("expected ErrForbidden on mismatched delegated principal, got %v", err)
	}

	// Non-personal principals (org or role agent) fail closed in standalone OIDC mode.
	delegatedSubject = "alice"
	if _, err := opts.PrepareAsync(context.Background(), beesuh.Principal{OrganizationID: "org1", UserID: uid, WorkspaceID: uid}); !errors.Is(err, beesuh.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for org principal, got %v", err)
	}
}
