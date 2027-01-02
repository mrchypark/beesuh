package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/auth"
	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func (s *serviceConfig) readClientSecret() (string, error) {
	f, err := os.Open(s.ClientSecretFile)
	if err != nil {
		return "", auth.ErrUnavailable
	}
	defer f.Close()
	secret, err := io.ReadAll(io.LimitReader(f, (16<<10)+1))
	v := strings.TrimSpace(string(secret))
	if err != nil || len(secret) > 16<<10 || v == "" || strings.ContainsAny(v, "\r\n\x00") {
		return "", auth.ErrUnavailable
	}
	return v, nil
}

type resolvedCredentialPayload struct {
	AuthKind         string `json:"auth_kind,omitempty"`
	BearerToken      string `json:"bearer_token,omitempty"`
	AccessToken      string `json:"access_token,omitempty"`
	CodexAccessToken string `json:"codex_access_token,omitempty"`
	AccountID        string `json:"account_id,omitempty"`
	PlanType         string `json:"plan_type,omitempty"`
	ToolEndpoint     string `json:"tool_endpoint,omitempty"`
}

func (s *serviceConfig) setOutboundServiceAuth(req *http.Request) error {
	if s.ClientID != "" && s.ClientSecretFile != "" {
		secret, err := s.readClientSecret()
		if err != nil {
			return err
		}
		req.SetBasicAuth(url.QueryEscape(s.ClientID), url.QueryEscape(secret))
		return nil
	}
	if s.isTrustedGateway() {
		tok, err := s.readGatewayServiceToken()
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+string(tok))
		return nil
	}
	return auth.ErrUnavailable
}

func (s *serviceConfig) fetchCredentialPayload(ctx context.Context, conn beesuh.Connection, refreshReason, previousAccountID string) (resolvedCredentialPayload, error) {
	if s.CredentialResolverURL == "" {
		return resolvedCredentialPayload{}, beesuh.ErrConnectionUnavailable
	}
	reqBody, err := json.Marshal(struct {
		ConnectionID      string `json:"connection_id"`
		OrganizationID    string `json:"organization_id,omitempty"`
		UserID            string `json:"user_id"`
		WorkspaceID       string `json:"workspace_id"`
		Kind              string `json:"kind"`
		TargetID          string `json:"target_id"`
		CredentialRef     string `json:"credential_ref"`
		Generation        int64  `json:"generation"`
		RefreshReason     string `json:"refresh_reason,omitempty"`
		PreviousAccountID string `json:"previous_account_id,omitempty"`
	}{
		ConnectionID:      conn.ID,
		OrganizationID:    conn.OrganizationID,
		UserID:            conn.UserID,
		WorkspaceID:       conn.WorkspaceID,
		Kind:              conn.Kind,
		TargetID:          conn.TargetID,
		CredentialRef:     conn.CredentialRef,
		Generation:        conn.Generation,
		RefreshReason:     refreshReason,
		PreviousAccountID: previousAccountID,
	})
	if err != nil {
		return resolvedCredentialPayload{}, auth.ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.CredentialResolverURL, bytes.NewReader(reqBody))
	if err != nil {
		return resolvedCredentialPayload{}, auth.ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if err := s.setOutboundServiceAuth(req); err != nil {
		return resolvedCredentialPayload{}, err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return resolvedCredentialPayload{}, ctx.Err()
		}
		return resolvedCredentialPayload{}, auth.ErrUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if err != nil || len(body) > 64<<10 {
		return resolvedCredentialPayload{}, auth.ErrUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusTooManyRequests {
			return resolvedCredentialPayload{}, auth.ErrRateLimited
		}
		var failure struct {
			Code string `json:"error"`
		}
		if json.Unmarshal(body, &failure) == nil && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			switch failure.Code {
			case "invalid_credentials", "invalid_token", "invalid_grant":
				return resolvedCredentialPayload{}, auth.ErrInvalidCredentials
			case "access_denied", "forbidden", "insufficient_scope":
				return resolvedCredentialPayload{}, auth.ErrForbidden
			}
		}
		if resp.StatusCode == http.StatusForbidden {
			return resolvedCredentialPayload{}, auth.ErrForbidden
		}
		// Bare 401 (e.g. rotated BasicAuth client secret) stays ErrUnavailable
		// so healthy user connections are not flipped to needs_login.
		return resolvedCredentialPayload{}, auth.ErrUnavailable
	}
	var resolved resolvedCredentialPayload
	dec := json.NewDecoder(bytes.NewReader(body))
	if dec.Decode(&resolved) != nil || dec.Decode(new(any)) != io.EOF {
		return resolvedCredentialPayload{}, auth.ErrUnavailable
	}
	return resolved, nil
}

// resolveCredential calls the configured CredentialResolverURL to resolve a
// scoped provider HTTP client, Codex OAuth source, or scoped toolgateway.Executor for conn.
func (s *serviceConfig) resolveCredential(ctx context.Context, conn beesuh.Connection) (beesuh.Credential, error) {
	resolved, err := s.fetchCredentialPayload(ctx, conn, "", "")
	if err != nil {
		return beesuh.Credential{}, err
	}
	switch conn.Kind {
	case "provider":
		if resolved.AuthKind == "codex_oauth" || resolved.CodexAccessToken != "" {
			accessToken := resolved.CodexAccessToken
			if accessToken == "" {
				accessToken = resolved.AccessToken
			}
			if accessToken == "" {
				accessToken = resolved.BearerToken
			}
			initial := model.CodexAuthTokens{
				AccessToken: accessToken,
				AccountID:   resolved.AccountID,
				PlanType:    resolved.PlanType,
			}
			if err := initial.Validate(resolved.AccountID); err != nil {
				return beesuh.Credential{}, auth.ErrInvalidCredentials
			}
			return beesuh.Credential{
				AccountID: resolved.AccountID,
				CodexAuth: func(tokenCtx context.Context, req model.CodexAuthRequest) (model.CodexAuthTokens, error) {
					if req.Reason == "" || req.Reason == "initial" {
						return initial, nil
					}
					refreshed, rerr := s.fetchCredentialPayload(tokenCtx, conn, req.Reason, req.PreviousAccountID)
					if rerr != nil {
						return model.CodexAuthTokens{}, rerr
					}
					if refreshed.AuthKind != "" && refreshed.AuthKind != "codex_oauth" {
						return model.CodexAuthTokens{}, auth.ErrInvalidCredentials
					}
					tok := refreshed.CodexAccessToken
					if tok == "" {
						tok = refreshed.AccessToken
					}
					if tok == "" {
						tok = refreshed.BearerToken
					}
					out := model.CodexAuthTokens{
						AccessToken: tok,
						AccountID:   refreshed.AccountID,
						PlanType:    refreshed.PlanType,
					}
					if err := out.Validate(resolved.AccountID); err != nil {
						return model.CodexAuthTokens{}, auth.ErrInvalidCredentials
					}
					return out, nil
				},
			}, nil
		}
		bearerTok := resolved.BearerToken
		if bearerTok == "" {
			bearerTok = resolved.AccessToken
		}
		if !validBearer(bearerTok) {
			return beesuh.Credential{}, auth.ErrInvalidCredentials
		}
		return beesuh.Credential{
			HTTPClient: newBearerHTTPClient(bearerTok),
			AccountID:  resolved.AccountID,
		}, nil
	case "tool_gateway":
		if !secureEndpoint(resolved.ToolEndpoint) {
			return beesuh.Credential{}, auth.ErrUnavailable
		}
		bearerTok := resolved.BearerToken
		if bearerTok == "" {
			bearerTok = resolved.AccessToken
		}
		if bearerTok != "" && !validBearer(bearerTok) {
			return beesuh.Credential{}, auth.ErrInvalidCredentials
		}
		return beesuh.Credential{
			ToolExecutor: newWebhookToolExecutor(conn, resolved.ToolEndpoint, bearerTok),
			AccountID:    resolved.AccountID,
		}, nil
	default:
		return beesuh.Credential{}, beesuh.ErrConnectionUnavailable
	}
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (b *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(clone)
}

func newBearerHTTPClient(token string) *http.Client {
	return &http.Client{
		Timeout:       2 * time.Minute,
		Transport:     &bearerRoundTripper{base: http.DefaultTransport, token: token},
		CheckRedirect: noServiceRedirect,
	}
}

func newWebhookToolExecutor(conn beesuh.Connection, endpoint, bearerToken string) toolgateway.Executor {
	client := &http.Client{
		Timeout:       60 * time.Second,
		CheckRedirect: noServiceRedirect,
	}
	return toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
		scope, ok := toolgateway.ExecutionScopeFromContext(ctx)
		if !ok {
			return nil, errors.Join(beesuh.ErrForbidden, errors.New("beesuh: missing execution scope for tool gateway"))
		}
		if scope.OrganizationID != conn.OrganizationID || scope.UserID != conn.UserID || scope.WorkspaceID != conn.WorkspaceID || scope.ConnectionID != conn.ID {
			return nil, errors.Join(beesuh.ErrForbidden, errors.New("beesuh: execution scope does not match resolved connection"))
		}
		payload, err := json.Marshal(struct {
			Scope toolgateway.ExecutionScope `json:"scope"`
			Call  toolgateway.Call           `json:"call"`
		}{Scope: scope, Call: call})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, auth.ErrUnavailable
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if bearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+bearerToken)
		}
		if call.IdempotencyKey != "" {
			req.Header.Set("Idempotency-Key", call.IdempotencyKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, auth.ErrUnavailable
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
		if err != nil || len(out) > 64<<10 {
			return nil, auth.ErrUnavailable
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			switch resp.StatusCode {
			case http.StatusUnauthorized:
				return nil, auth.ErrInvalidCredentials
			case http.StatusForbidden:
				return nil, auth.ErrForbidden
			case http.StatusTooManyRequests:
				return nil, auth.ErrRateLimited
			default:
				return nil, auth.ErrUnavailable
			}
		}
		trimmed := bytes.TrimSpace(out)
		if len(trimmed) == 0 {
			return json.RawMessage(`{}`), nil
		}
		if !json.Valid(trimmed) {
			return nil, auth.ErrUnavailable
		}
		return json.RawMessage(trimmed), nil
	})
}

// postOutcome delivers async run outcomes (terminal or awaiting_approval) to
// the configured OutcomeWebhookURL.
func (s *serviceConfig) postOutcome(ctx context.Context, out beesuh.Outcome) {
	if s.OutcomeWebhookURL == "" {
		return
	}
	body, err := json.Marshal(out)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.OutcomeWebhookURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	idemKey := out.WorkspaceID + ":" + out.RequestID + ":" + out.State
	if out.PendingApproval != nil && out.PendingApproval.CallID != "" {
		idemKey += ":" + out.PendingApproval.CallID
	}
	req.Header.Set("Idempotency-Key", idemKey)
	if err := s.setOutboundServiceAuth(req); err != nil {
		slog.Error("beesuh: outcome webhook auth unavailable", "error", err)
		return
	}
	resp, err := s.client.Do(req)
	if err != nil {
		slog.Error("beesuh: outcome webhook delivery failed", "workspace", out.WorkspaceID, "request", out.RequestID, "error", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Error("beesuh: outcome webhook returned non-2xx", "workspace", out.WorkspaceID, "request", out.RequestID, "status", resp.StatusCode)
	}
}
