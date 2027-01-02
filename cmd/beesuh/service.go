package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/auth"
	"github.com/mrchypark/beesuh/toolgateway"
)

type serviceToolGatewayConfig struct {
	Tools []toolgateway.ToolSpec `json:"tools"`
}

// serviceEventIngestConfig enables opt-in OAuth2 client_credentials (M2M)
// authentication exclusively on POST /v1/events.
type serviceEventIngestConfig struct {
	AllowedClientIDs []string `json:"allowed_client_ids"`
	RequiredScopes   []string `json:"required_scopes"`
	Audiences        []string `json:"audiences,omitempty"`
}

// serviceGatewayAuthConfig configures single-boundary authentication behind a
// trusted upstream gateway/PEP (service token + verified identity headers).
type serviceGatewayAuthConfig struct {
	ServiceTokenFile    string `json:"service_token_file"`
	TokenHeader         string `json:"token_header,omitempty"`
	OrganizationHeader  string `json:"organization_header,omitempty"`
	WorkspaceHeader     string `json:"workspace_header,omitempty"`
	UserHeader          string `json:"user_header,omitempty"`
	AgentInstanceHeader string `json:"agent_instance_header,omitempty"`
	RequireOrganization bool   `json:"require_organization,omitempty"`
}

// Only trusted OAuth2/OIDC issuer or upstream gateway settings belong in this file.
type serviceConfig struct {
	AuthMode              string                              `json:"auth_mode,omitempty"`
	GatewayAuth           *serviceGatewayAuthConfig           `json:"gateway_auth,omitempty"`
	ExternalConnections   bool                                `json:"external_connections,omitempty"`
	Issuer                string                              `json:"issuer,omitempty"`
	IntrospectionURL      string                              `json:"introspection_url,omitempty"`
	UserInfoURL           string                              `json:"userinfo_url,omitempty"`
	DelegatedAuthURL      string                              `json:"delegated_auth_url,omitempty"`
	CredentialResolverURL string                              `json:"credential_resolver_url,omitempty"`
	OutcomeWebhookURL     string                              `json:"outcome_webhook_url,omitempty"`
	ToolGateways          map[string]serviceToolGatewayConfig `json:"tool_gateways,omitempty"`
	EventIngest           *serviceEventIngestConfig           `json:"event_ingest,omitempty"`
	ClientID              string                              `json:"client_id,omitempty"`
	ClientSecretFile      string                              `json:"client_secret_file,omitempty"`
	Audience              string                              `json:"audience,omitempty"`
	Audiences             []string                            `json:"audiences,omitempty"`
	RequiredScopes        []string                            `json:"required_scopes,omitempty"`
	client                *http.Client
}

const (
	serviceAuthModeOIDC           = "oidc"
	serviceAuthModeTrustedGateway = "trusted_gateway"
)

func (s *serviceConfig) isTrustedGateway() bool {
	return s != nil && s.AuthMode == serviceAuthModeTrustedGateway
}

func (s *serviceConfig) gatewayTokenHeader() string {
	if s == nil || s.GatewayAuth == nil || strings.TrimSpace(s.GatewayAuth.TokenHeader) == "" {
		return "Authorization"
	}
	return strings.TrimSpace(s.GatewayAuth.TokenHeader)
}

func (s *serviceConfig) gatewayOrgHeader() string {
	if s == nil || s.GatewayAuth == nil || strings.TrimSpace(s.GatewayAuth.OrganizationHeader) == "" {
		return "X-Organization-ID"
	}
	return strings.TrimSpace(s.GatewayAuth.OrganizationHeader)
}

func (s *serviceConfig) gatewayWorkspaceHeader() string {
	if s == nil || s.GatewayAuth == nil || strings.TrimSpace(s.GatewayAuth.WorkspaceHeader) == "" {
		return "X-Workspace-ID"
	}
	return strings.TrimSpace(s.GatewayAuth.WorkspaceHeader)
}

func (s *serviceConfig) gatewayUserHeader() string {
	if s == nil || s.GatewayAuth == nil || strings.TrimSpace(s.GatewayAuth.UserHeader) == "" {
		return "X-User-ID"
	}
	return strings.TrimSpace(s.GatewayAuth.UserHeader)
}

func (s *serviceConfig) gatewayAgentInstanceHeader() string {
	if s == nil || s.GatewayAuth == nil || strings.TrimSpace(s.GatewayAuth.AgentInstanceHeader) == "" {
		return "X-Agent-Instance-ID"
	}
	return strings.TrimSpace(s.GatewayAuth.AgentInstanceHeader)
}

func validHeaderName(h string) bool {
	if h == "" {
		return true
	}
	if len(h) > 64 {
		return false
	}
	for _, c := range h {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *serviceConfig) readGatewayServiceToken() ([]byte, error) {
	if s.GatewayAuth == nil || s.GatewayAuth.ServiceTokenFile == "" {
		return nil, beesuh.ErrUnauthenticated
	}
	tok, err := readManagedToken(s.GatewayAuth.ServiceTokenFile)
	if err != nil {
		return nil, auth.ErrUnavailable
	}
	return tok, nil
}

func serviceUserID(issuer, subject string) string {
	b, _ := json.Marshal([]string{issuer, subject})
	sum := sha256.Sum256(b)
	return "oidc_" + hex.EncodeToString(sum[:])
}

func serviceM2MUserID(issuer, clientID string) string {
	b, _ := json.Marshal([]string{"m2m", issuer, clientID})
	sum := sha256.Sum256(b)
	return "m2m_" + hex.EncodeToString(sum[:])
}

func (s *serviceConfig) effectiveAudiences() []string {
	seen := map[string]bool{}
	out := make([]string, 0, 1+len(s.Audiences))
	if s.Audience != "" {
		seen[s.Audience] = true
		out = append(out, s.Audience)
	}
	for _, a := range s.Audiences {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

func (s *serviceConfig) eventIngestAudiences() []string {
	if s.EventIngest != nil && len(s.EventIngest.Audiences) > 0 {
		return s.EventIngest.Audiences
	}
	return s.effectiveAudiences()
}

func (s *serviceConfig) isAllowedEventIngestClient(clientID string) bool {
	if s.EventIngest == nil || !validServiceText(clientID) {
		return false
	}
	for _, allowed := range s.EventIngest.AllowedClientIDs {
		if allowed == clientID {
			return true
		}
	}
	return false
}

func (s *serviceConfig) isM2MClaims(c serviceClaims) bool {
	if s.EventIngest == nil {
		return false
	}
	if hasScopes(c.Scope, []string{"openid"}) {
		return false
	}
	if c.Subject != "" && c.Subject != c.ClientID {
		return false
	}
	return s.isAllowedEventIngestClient(c.ClientID) &&
		c.hasAnyAudience(s.eventIngestAudiences()) &&
		hasScopes(c.Scope, s.EventIngest.RequiredScopes)
}

func validServiceTexts(values []string) bool {
	for _, v := range values {
		if !validServiceText(v) {
			return false
		}
	}
	return true
}
func secureEndpoint(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "https" || (u.Scheme == "http" && ip != nil && ip.IsLoopback())
}
func loadService(filename string) (*serviceConfig, error) {
	f, e := os.Open(filename)
	if e != nil {
		return nil, errors.New("cannot open service configuration")
	}
	defer f.Close()
	var s serviceConfig
	if decodeServiceJSON(f, 1<<20, &s) != nil {
		return nil, errors.New("invalid OAuth service configuration")
	}
	if (s.DelegatedAuthURL != "" && !secureEndpoint(s.DelegatedAuthURL)) ||
		(s.CredentialResolverURL != "" && !secureEndpoint(s.CredentialResolverURL)) ||
		(s.OutcomeWebhookURL != "" && !secureEndpoint(s.OutcomeWebhookURL)) {
		return nil, errors.New("invalid OAuth service configuration")
	}
	if s.ExternalConnections && s.CredentialResolverURL == "" {
		return nil, errors.New("external_connections requires credential_resolver_url")
	}
	switch s.AuthMode {
	case "", serviceAuthModeOIDC:
		s.AuthMode = serviceAuthModeOIDC
		if s.GatewayAuth != nil {
			return nil, errors.New("gateway_auth requires auth_mode trusted_gateway")
		}
		if !secureEndpoint(s.Issuer) || !secureEndpoint(s.IntrospectionURL) || !secureEndpoint(s.UserInfoURL) || !validServiceText(s.ClientID) || s.ClientSecretFile == "" || !validScopes(s.RequiredScopes) {
			return nil, errors.New("invalid OAuth service configuration")
		}
		if s.Audience != "" && !validServiceText(s.Audience) {
			return nil, errors.New("invalid OAuth service configuration")
		}
		if !validServiceTexts(s.Audiences) || len(s.effectiveAudiences()) == 0 {
			return nil, errors.New("invalid OAuth service configuration")
		}
		if s.EventIngest != nil {
			if len(s.EventIngest.AllowedClientIDs) == 0 || !validServiceTexts(s.EventIngest.AllowedClientIDs) || !validScopes(s.EventIngest.RequiredScopes) || hasScopes(strings.Join(s.EventIngest.RequiredScopes, " "), []string{"openid"}) || !validServiceTexts(s.EventIngest.Audiences) {
				return nil, errors.New("invalid OAuth service configuration")
			}
		}
	case serviceAuthModeTrustedGateway:
		if s.GatewayAuth == nil || strings.TrimSpace(s.GatewayAuth.ServiceTokenFile) == "" {
			return nil, errors.New("trusted_gateway auth_mode requires gateway_auth.service_token_file")
		}
		if !validHeaderName(s.GatewayAuth.TokenHeader) || !validHeaderName(s.GatewayAuth.OrganizationHeader) || !validHeaderName(s.GatewayAuth.WorkspaceHeader) || !validHeaderName(s.GatewayAuth.UserHeader) || !validHeaderName(s.GatewayAuth.AgentInstanceHeader) {
			return nil, errors.New("invalid gateway_auth header name")
		}
		if s.Issuer != "" || s.IntrospectionURL != "" || s.UserInfoURL != "" || s.EventIngest != nil || s.Audience != "" || len(s.Audiences) > 0 || len(s.RequiredScopes) > 0 {
			return nil, errors.New("trusted_gateway auth_mode cannot be combined with OIDC introspection fields")
		}
		if (s.ClientID != "" && s.ClientSecretFile == "") || (s.ClientID == "" && s.ClientSecretFile != "") {
			return nil, errors.New("client_id and client_secret_file must be configured together")
		}
		if s.ClientID != "" && !validServiceText(s.ClientID) {
			return nil, errors.New("invalid client_id")
		}
	default:
		return nil, errors.New("unsupported auth_mode")
	}
	s.client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: noServiceRedirect}
	return &s, nil
}

func noServiceRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
func decodeServiceJSON(r io.Reader, limit int64, out any) error {
	b, e := io.ReadAll(io.LimitReader(r, limit+1))
	if e != nil || int64(len(b)) > limit {
		return errors.New("invalid service JSON")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid service JSON")
	}
	return nil
}
func validServiceText(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= 256 && !strings.ContainsAny(s, "\r\n\x00")
}
func validScopes(scopes []string) bool {
	if len(scopes) == 0 {
		return false
	}
	for _, s := range scopes {
		if s == "" {
			return false
		}
		for _, c := range s {
			if c < 0x21 || c > 0x7e || c == '"' || c == '\\' {
				return false
			}
		}
	}
	return true
}
func hasScopes(scope string, required []string) bool {
	have := map[string]bool{}
	for _, s := range strings.Fields(scope) {
		have[s] = true
	}
	for _, s := range required {
		if !have[s] {
			return false
		}
	}
	return true
}
func validBearer(s string) bool {
	if s == "" || len(s) > 16384 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~+/=", c)) {
			return false
		}
	}
	return true
}

// OAuth responses are extensible. Configuration remains strict; protocol JSON
// accepts additional claims without accepting oversized or trailing documents.
func (s *serviceConfig) oauth(ctx context.Context, endpoint string, form url.Values, bearer string, out any) error {
	method := "POST"
	var body io.Reader
	if form == nil {
		method = "GET"
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, e := http.NewRequestWithContext(ctx, method, endpoint, body)
	if e != nil {
		return auth.ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if e := s.setOutboundServiceAuth(req); e != nil {
			return e
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, e := s.client.Do(req)
	if e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return auth.ErrUnavailable
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if e != nil || len(b) > 64<<10 {
		return auth.ErrUnavailable
	}
	if resp.StatusCode != 200 {
		if resp.StatusCode == 429 {
			return auth.ErrRateLimited
		}
		// Only standardized codes affect classification; descriptions never escape.
		var failure struct {
			Code string `json:"error"`
		}
		if json.Unmarshal(b, &failure) == nil && (resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403) {
			switch failure.Code {
			case "invalid_token", "invalid_grant":
				return beesuh.ErrUnauthenticated
			case "insufficient_scope", "invalid_scope", "invalid_target", "access_denied":
				return auth.ErrForbidden
			}
		}
		if form == nil {
			switch resp.StatusCode {
			case http.StatusUnauthorized:
				return beesuh.ErrUnauthenticated
			case http.StatusForbidden, http.StatusNotFound:
				return auth.ErrForbidden
			}
		}
		return auth.ErrUnavailable
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return auth.ErrUnavailable
	}
	return nil
}

type serviceClaims struct {
	ClientID  string          `json:"client_id"`
	Active    bool            `json:"active"`
	Subject   string          `json:"sub"`
	Issuer    string          `json:"iss"`
	Audience  json.RawMessage `json:"aud"`
	Expiry    int64           `json:"exp"`
	NotBefore int64           `json:"nbf"`
	Scope     string          `json:"scope"`
	TokenType string          `json:"token_type"`
}

func (c serviceClaims) hasAnyAudience(wants []string) bool {
	if len(wants) == 0 {
		return false
	}
	var one string
	if json.Unmarshal(c.Audience, &one) == nil {
		for _, w := range wants {
			if one == w {
				return true
			}
		}
		return false
	}
	var many []string
	if json.Unmarshal(c.Audience, &many) != nil {
		return false
	}
	for _, a := range many {
		for _, w := range wants {
			if a == w {
				return true
			}
		}
	}
	return false
}

func (s *serviceConfig) introspectRaw(ctx context.Context, token string) (serviceClaims, error) {
	var c serviceClaims
	if !validBearer(token) {
		return c, beesuh.ErrUnauthenticated
	}
	if e := s.oauth(ctx, s.IntrospectionURL, url.Values{"token": {token}, "token_type_hint": {"access_token"}}, "", &c); e != nil {
		return c, e
	}
	now := time.Now().Unix()
	if !c.Active || (c.Issuer != "" && c.Issuer != s.Issuer) || c.Expiry <= now || c.NotBefore > now || (c.TokenType != "" && !strings.EqualFold(c.TokenType, "Bearer")) {
		return c, beesuh.ErrUnauthenticated
	}
	return c, nil
}

func (s *serviceConfig) inspect(ctx context.Context, token string, audiences, scopes []string) (serviceClaims, error) {
	c, e := s.introspectRaw(ctx, token)
	if e != nil {
		return c, e
	}
	if !validServiceText(c.Subject) || !c.hasAnyAudience(audiences) || !hasScopes(c.Scope, scopes) {
		return c, beesuh.ErrUnauthenticated
	}
	return c, nil
}

type serviceAccessKey struct{}
type serviceAuthModeKey struct{}
type serviceGatewayPrincipalKey struct{}
type serviceGatewayTokenHashKey struct{}

const serviceAuthModeM2MEventIngest = "m2m_event_ingest"

func singleHeader(r *http.Request, name string) (string, bool, error) {
	vals := r.Header.Values(name)
	if len(vals) == 0 {
		return "", false, nil
	}
	if len(vals) != 1 {
		return "", false, beesuh.ErrUnauthenticated
	}
	v := strings.TrimSpace(vals[0])
	if !validServiceText(v) {
		return "", false, beesuh.ErrUnauthenticated
	}
	return v, true, nil
}

func (s *serviceConfig) authenticateTrustedGateway(r *http.Request) (beesuh.Principal, error) {
	expectedToken, err := s.readGatewayServiceToken()
	if err != nil {
		return beesuh.Principal{}, err
	}
	hdrName := s.gatewayTokenHeader()
	vals := r.Header.Values(hdrName)
	if len(vals) != 1 {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}
	raw := strings.TrimSpace(vals[0])
	if strings.EqualFold(hdrName, "Authorization") {
		parts := strings.Fields(raw)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			return beesuh.Principal{}, beesuh.ErrUnauthenticated
		}
		raw = parts[1]
	} else if parts := strings.Fields(raw); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		raw = parts[1]
	}
	if !validBearer(raw) {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}
	wantHash := sha256.Sum256(expectedToken)
	gotHash := sha256.Sum256([]byte(raw))
	if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}

	orgID, hasOrg, err := singleHeader(r, s.gatewayOrgHeader())
	if err != nil || (s.GatewayAuth.RequireOrganization && !hasOrg) {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}
	wsID, hasWS, err := singleHeader(r, s.gatewayWorkspaceHeader())
	if err != nil || !hasWS {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}
	userID, hasUser, err := singleHeader(r, s.gatewayUserHeader())
	if err != nil || !hasUser {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}
	agentInstID, _, err := singleHeader(r, s.gatewayAgentInstanceHeader())
	if err != nil {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}

	p := beesuh.Principal{
		OrganizationID:  orgID,
		WorkspaceID:     wsID,
		UserID:          userID,
		AgentInstanceID: agentInstID,
	}
	ctx := context.WithValue(r.Context(), serviceAuthModeKey{}, serviceAuthModeTrustedGateway)
	ctx = context.WithValue(ctx, serviceGatewayPrincipalKey{}, p)
	ctx = context.WithValue(ctx, serviceGatewayTokenHashKey{}, gotHash)
	*r = *r.WithContext(ctx)
	return p, nil
}

// Request-scoped only: no token cache indexed by user, no persistence, and no
// restart/background execution without a fresh authenticated request.
func (s *serviceConfig) authenticate(r *http.Request) (beesuh.Principal, error) {
	if s.isTrustedGateway() {
		return s.authenticateTrustedGateway(r)
	}
	parts := strings.Fields(r.Header.Get("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || !validBearer(parts[1]) {
		return beesuh.Principal{}, beesuh.ErrUnauthenticated
	}
	token := parts[1]
	if s.EventIngest != nil && r.Method == http.MethodPost && r.URL.Path == "/v1/events" {
		c, e := s.introspectRaw(r.Context(), token)
		if e != nil {
			return beesuh.Principal{}, e
		}
		if s.isM2MClaims(c) {
			ws, agentID, err := peekEventIngestTarget(r)
			if err != nil {
				return beesuh.Principal{}, err
			}
			ctx := context.WithValue(r.Context(), serviceAccessKey{}, token)
			ctx = context.WithValue(ctx, serviceAuthModeKey{}, serviceAuthModeM2MEventIngest)
			*r = *r.WithContext(ctx)
			return beesuh.Principal{
				UserID:          serviceM2MUserID(s.Issuer, c.ClientID),
				WorkspaceID:     ws,
				AgentInstanceID: agentID,
			}, nil
		}
		p, _, e := s.verifyHumanWithClaims(r.Context(), token, c)
		if e != nil {
			return beesuh.Principal{}, e
		}
		*r = *r.WithContext(context.WithValue(r.Context(), serviceAccessKey{}, token))
		return p, nil
	}
	p, e := s.verify(r.Context(), token)
	if e != nil {
		return beesuh.Principal{}, e
	}
	*r = *r.WithContext(context.WithValue(r.Context(), serviceAccessKey{}, token))
	return p, nil
}

func peekEventIngestTarget(r *http.Request) (string, string, error) {
	const limit = 256 << 10
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || len(raw) > limit {
		return "", "", beesuh.ErrInvalidInput
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var target struct {
		WorkspaceID string `json:"workspace_id"`
		AgentID     string `json:"agent_id"`
	}
	if err := json.Unmarshal(raw, &target); err != nil {
		return "", "", beesuh.ErrInvalidInput
	}
	if !validServiceText(target.WorkspaceID) {
		return "", "", beesuh.ErrInvalidInput
	}
	if target.AgentID != "" && !validServiceText(target.AgentID) {
		return "", "", beesuh.ErrInvalidInput
	}
	return target.WorkspaceID, target.AgentID, nil
}

func (s *serviceConfig) verify(ctx context.Context, token string) (beesuh.Principal, error) {
	p, _, e := s.verifyHuman(ctx, token)
	return p, e
}

func (s *serviceConfig) verifyHuman(ctx context.Context, token string) (beesuh.Principal, serviceClaims, error) {
	c, e := s.introspectRaw(ctx, token)
	if e != nil {
		return beesuh.Principal{}, c, e
	}
	return s.verifyHumanWithClaims(ctx, token, c)
}

func (s *serviceConfig) verifyHumanWithClaims(ctx context.Context, token string, c serviceClaims) (beesuh.Principal, serviceClaims, error) {
	if !validServiceText(c.Subject) || !c.hasAnyAudience(s.effectiveAudiences()) || !hasScopes(c.Scope, s.RequiredScopes) {
		return beesuh.Principal{}, c, beesuh.ErrUnauthenticated
	}
	// Introspection hints and Bearer usage do not prove access-token type.
	// UserInfo must validate an access token, never a refresh token.
	if s.UserInfoURL == "" {
		return beesuh.Principal{}, c, beesuh.ErrUnauthenticated
	}
	if !hasScopes(c.Scope, []string{"openid"}) {
		return beesuh.Principal{}, c, beesuh.ErrUnauthenticated
	}
	var info struct {
		Subject string `json:"sub"`
	}
	if e := s.oauth(ctx, s.UserInfoURL, nil, token, &info); e != nil {
		return beesuh.Principal{}, c, e
	}
	if info.Subject != c.Subject {
		return beesuh.Principal{}, c, beesuh.ErrUnauthenticated
	}
	id := serviceUserID(s.Issuer, c.Subject)
	return beesuh.Principal{UserID: id, WorkspaceID: id}, c, nil
}

func (s *serviceConfig) verifyEventIngestM2MToken(ctx context.Context, token string) (serviceClaims, error) {
	if s.EventIngest == nil {
		return serviceClaims{}, beesuh.ErrForbidden
	}
	c, e := s.introspectRaw(ctx, token)
	if e != nil {
		return c, e
	}
	if !s.isM2MClaims(c) {
		return c, beesuh.ErrUnauthenticated
	}
	return c, nil
}

func (s *serviceConfig) authorize(ctx context.Context, p beesuh.Principal) error {
	if s.isTrustedGateway() {
		if mode, _ := ctx.Value(serviceAuthModeKey{}).(string); mode != serviceAuthModeTrustedGateway {
			return beesuh.ErrUnauthenticated
		}
		verified, ok := ctx.Value(serviceGatewayPrincipalKey{}).(beesuh.Principal)
		if !ok || verified != p {
			return beesuh.ErrForbidden
		}
		currentTok, err := s.readGatewayServiceToken()
		if err != nil {
			return err
		}
		if reqHash, hasHash := ctx.Value(serviceGatewayTokenHashKey{}).([32]byte); hasHash {
			curHash := sha256.Sum256(currentTok)
			if subtle.ConstantTimeCompare(reqHash[:], curHash[:]) != 1 {
				return beesuh.ErrUnauthenticated
			}
		}
		return nil
	}
	token, _ := ctx.Value(serviceAccessKey{}).(string)
	if mode, _ := ctx.Value(serviceAuthModeKey{}).(string); mode == serviceAuthModeM2MEventIngest {
		c, e := s.verifyEventIngestM2MToken(ctx, token)
		if e != nil {
			return e
		}
		if p.OrganizationID != "" || serviceM2MUserID(s.Issuer, c.ClientID) != p.UserID || !validServiceText(p.WorkspaceID) {
			return beesuh.ErrForbidden
		}
		return nil
	}
	verified, _, e := s.verifyHuman(ctx, token)
	if e != nil {
		return e
	}
	if verified != p {
		return beesuh.ErrForbidden
	}
	return nil
}

func (s *serviceConfig) prepareAsync(ctx context.Context, p beesuh.Principal) (context.Context, error) {
	if s.isTrustedGateway() {
		if !validServiceText(p.WorkspaceID) || !validServiceText(p.UserID) {
			return nil, beesuh.ErrForbidden
		}
		if s.GatewayAuth.RequireOrganization && !validServiceText(p.OrganizationID) {
			return nil, beesuh.ErrForbidden
		}
		if _, err := s.readGatewayServiceToken(); err != nil {
			return nil, err
		}
		if s.DelegatedAuthURL != "" {
			form := url.Values{
				"grant_type":   {"urn:ietf:params:oauth:grant-type:delegated-agent"},
				"user_id":      {p.UserID},
				"workspace_id": {p.WorkspaceID},
			}
			if p.OrganizationID != "" {
				form.Set("organization_id", p.OrganizationID)
			}
			if p.AgentInstanceID != "" {
				form.Set("agent_instance_id", p.AgentInstanceID)
			}
			var resp struct {
				Active bool `json:"active"`
			}
			if err := s.oauth(ctx, s.DelegatedAuthURL, form, "", &resp); err != nil {
				return nil, err
			}
			if !resp.Active {
				return nil, beesuh.ErrForbidden
			}
		}
		out := context.WithValue(ctx, serviceAuthModeKey{}, serviceAuthModeTrustedGateway)
		return context.WithValue(out, serviceGatewayPrincipalKey{}, p), nil
	}
	if s.DelegatedAuthURL == "" {
		return nil, auth.ErrUnavailable
	}
	if strings.HasPrefix(p.UserID, "m2m_") {
		if s.EventIngest == nil || p.OrganizationID != "" || !validServiceText(p.WorkspaceID) {
			return nil, beesuh.ErrForbidden
		}
		form := url.Values{
			"grant_type":   {"urn:ietf:params:oauth:grant-type:delegated-agent"},
			"user_id":      {p.UserID},
			"workspace_id": {p.WorkspaceID},
			"audience":     {s.eventIngestAudiences()[0]},
			"scope":        {strings.Join(s.EventIngest.RequiredScopes, " ")},
		}
		if p.AgentInstanceID != "" {
			form.Set("agent_instance_id", p.AgentInstanceID)
		}
		var resp struct {
			AccessToken string `json:"access_token"`
			TokenType   string `json:"token_type"`
		}
		if err := s.oauth(ctx, s.DelegatedAuthURL, form, "", &resp); err != nil {
			return nil, err
		}
		if !validBearer(resp.AccessToken) || (resp.TokenType != "" && !strings.EqualFold(resp.TokenType, "Bearer")) {
			return nil, beesuh.ErrUnauthenticated
		}
		c, err := s.verifyEventIngestM2MToken(ctx, resp.AccessToken)
		if err != nil {
			return nil, err
		}
		if serviceM2MUserID(s.Issuer, c.ClientID) != p.UserID {
			return nil, beesuh.ErrForbidden
		}
		out := context.WithValue(ctx, serviceAccessKey{}, resp.AccessToken)
		return context.WithValue(out, serviceAuthModeKey{}, serviceAuthModeM2MEventIngest), nil
	}
	// Standalone OIDC service mode verifies personal principals only.
	if p.OrganizationID != "" || p.AgentInstanceID != "" {
		return nil, beesuh.ErrForbidden
	}
	form := url.Values{
		"grant_type":   {"urn:ietf:params:oauth:grant-type:delegated-agent"},
		"user_id":      {p.UserID},
		"workspace_id": {p.WorkspaceID},
		"audience":     {s.effectiveAudiences()[0]},
		"scope":        {strings.Join(s.RequiredScopes, " ")},
	}
	var resp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := s.oauth(ctx, s.DelegatedAuthURL, form, "", &resp); err != nil {
		return nil, err
	}
	if !validBearer(resp.AccessToken) || (resp.TokenType != "" && !strings.EqualFold(resp.TokenType, "Bearer")) {
		return nil, beesuh.ErrUnauthenticated
	}
	verified, _, err := s.verifyHuman(ctx, resp.AccessToken)
	if err != nil {
		return nil, err
	}
	if verified != p {
		return nil, beesuh.ErrForbidden
	}
	return context.WithValue(ctx, serviceAccessKey{}, resp.AccessToken), nil
}

func (s *serviceConfig) configure(o *beesuh.Options) error {
	if o.Native == nil || o.Native.ToolGateway != nil {
		return errors.New("service mode requires native providers without operator tool gateway configuration")
	}
	for _, cfg := range o.Native.ToolGateways {
		if !cfg.RequireScope || cfg.Executor != nil {
			return errors.New("service mode tool gateways must require scope without a static executor")
		}
	}
	if !reflect.ValueOf(o.Native.Provider).IsZero() || len(o.Native.Providers) == 0 {
		return errors.New("service mode requires named providers without a singleton provider")
	}
	for _, cfg := range o.Native.Providers {
		if cfg.APIKey != "" || cfg.APIKeyEnv != "" || cfg.CodexAuth != nil || cfg.CodexAccountID != "" || cfg.Command != "" || cfg.CodexHome != "" || cfg.HTTPClient != nil {
			return errors.New("service mode forbids shared provider credentials and login stores")
		}
	}
	if len(s.ToolGateways) > 0 {
		if o.Native.ToolGateways == nil {
			o.Native.ToolGateways = make(map[string]toolgateway.Config, len(s.ToolGateways))
		}
		for id, gw := range s.ToolGateways {
			o.Native.ToolGateways[id] = toolgateway.Config{
				Tools:        append([]toolgateway.ToolSpec(nil), gw.Tools...),
				RequireScope: true,
			}
		}
	}
	o.RequireIdentity = true
	o.ExternalConnections = s.ExternalConnections
	o.Authorize = s.authorize
	if s.CredentialResolverURL != "" {
		o.ResolveCredential = s.resolveCredential
	} else {
		o.ResolveCredential = func(context.Context, beesuh.Connection) (beesuh.Credential, error) {
			return beesuh.Credential{}, beesuh.ErrConnectionUnavailable
		}
	}
	if s.DelegatedAuthURL != "" || s.isTrustedGateway() {
		o.PrepareAsync = s.prepareAsync
	}
	if s.OutcomeWebhookURL != "" {
		o.OnOutcome = s.postOutcome
	}
	return nil
}
