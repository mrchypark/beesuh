// Package toolgateway defines the product-neutral external tool execution
// contract used by Beesuh. Hosting applications provide an Executor that
// bridges Beesuh's fenced tool calls to any external system.
package toolgateway

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

const (
	// ModeMutation marks a tool that may change external state and must be
	// protected by Beesuh's write-ahead uncertain-effect fence and idempotency key.
	ModeMutation = "mutation"
	// ModeQuery marks a synchronous read-only tool that does not mutate remote
	// state and therefore bypasses uncertain-effect fencing.
	ModeQuery = "query"

	maxArgsBytes = 256 << 10
	maxIDBytes   = 256
)

// ExecutionScope identifies the authenticated caller and connection bound by
// Beesuh in service mode. Executors use it to enforce downstream authorization
// and tenant isolation without accepting scope from model-generated arguments.
type ExecutionScope struct {
	OrganizationID string
	UserID         string
	WorkspaceID    string
	ConnectionID   string
}

type executionScopeKey struct{}

// WithExecutionScope attaches an authenticated ExecutionScope to ctx.
func WithExecutionScope(ctx context.Context, scope ExecutionScope) context.Context {
	return context.WithValue(ctx, executionScopeKey{}, scope)
}

// ExecutionScopeFromContext returns the ExecutionScope attached to ctx, if any.
func ExecutionScopeFromContext(ctx context.Context) (ExecutionScope, bool) {
	scope, ok := ctx.Value(executionScopeKey{}).(ExecutionScope)
	return scope, ok
}

// ToolSpec declares one external tool exposed to the model.
type ToolSpec struct {
	Name            string          `json:"name"`
	Description     string          `json:"description,omitempty"`
	Mode            string          `json:"mode,omitempty"`
	InputSchema     json.RawMessage `json:"input_schema,omitempty"`
	RequireApproval bool            `json:"require_approval,omitempty"`
}

// IsQuery reports whether t is a synchronous read-only query tool.
func (t ToolSpec) IsQuery() bool { return t.Mode == ModeQuery }

// Call carries one validated external tool invocation from Beesuh to an Executor.
type Call struct {
	WorkspaceID    string          `json:"workspace_id"`
	ToolName       string          `json:"tool_name"`
	Arguments      json.RawMessage `json:"arguments"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
}

// Executor executes validated external tool calls on behalf of Beesuh.
type Executor interface {
	Execute(ctx context.Context, call Call) (json.RawMessage, error)
}

// ExecutorFunc adapts a function to the Executor interface.
type ExecutorFunc func(ctx context.Context, call Call) (json.RawMessage, error)

// Execute invokes f(ctx, call).
func (f ExecutorFunc) Execute(ctx context.Context, call Call) (json.RawMessage, error) {
	return f(ctx, call)
}

// Config configures one external tool gateway.
type Config struct {
	// Tools is the explicit allowlist of external tools exposed through this gateway.
	Tools []ToolSpec
	// Executor runs tool calls in operator mode. In service mode with
	// RequireScope=true, Executor must be nil and is supplied per connection by
	// Runtime's ResolveCredential callback.
	Executor Executor
	// RequireScope enforces that every execution carries a context ExecutionScope.
	RequireScope bool
}

// Gateway validates and dispatches external tool calls against an allowlisted
// set of ToolSpecs.
type Gateway struct {
	tools        map[string]ToolSpec
	ordered      []ToolSpec
	executor     Executor
	requireScope bool
}

// New validates cfg and constructs a Gateway.
func New(cfg Config) (*Gateway, error) {
	if len(cfg.Tools) == 0 {
		return nil, errors.New("toolgateway: at least one tool must be configured")
	}
	if !cfg.RequireScope && cfg.Executor == nil {
		return nil, errors.New("toolgateway: executor is required")
	}
	tools := make(map[string]ToolSpec, len(cfg.Tools))
	ordered := make([]ToolSpec, 0, len(cfg.Tools))
	for _, spec := range cfg.Tools {
		if err := validateToolSpec(spec); err != nil {
			return nil, err
		}
		if _, dup := tools[spec.Name]; dup {
			return nil, errors.New("toolgateway: duplicate tool name")
		}
		tools[spec.Name] = spec
		ordered = append(ordered, spec)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	return &Gateway{
		tools:        tools,
		ordered:      ordered,
		executor:     cfg.Executor,
		requireScope: cfg.RequireScope,
	}, nil
}

// Tool returns the configured ToolSpec for name.
func (g *Gateway) Tool(name string) (ToolSpec, bool) {
	spec, ok := g.tools[name]
	return spec, ok
}

// Tools returns all configured ToolSpecs in deterministic name order.
func (g *Gateway) Tools() []ToolSpec {
	out := make([]ToolSpec, len(g.ordered))
	copy(out, g.ordered)
	return out
}

// ValidateCall verifies that call is allowed and well-formed before Beesuh
// records an uncertain-effect intent or dispatches the call.
func (g *Gateway) ValidateCall(ctx context.Context, call Call) error {
	if g.requireScope {
		if _, ok := ExecutionScopeFromContext(ctx); !ok {
			return errors.New("toolgateway: execution scope is required")
		}
	}
	spec, ok := g.tools[call.ToolName]
	if !ok {
		return errors.New("toolgateway: tool is not allowed")
	}
	if err := validID(call.WorkspaceID); err != nil {
		return errors.New("toolgateway: workspace_id is invalid")
	}
	if !spec.IsQuery() {
		if err := validID(call.IdempotencyKey); err != nil {
			return errors.New("toolgateway: mutation call requires a valid idempotency_key")
		}
	}
	if len(call.Arguments) == 0 || len(call.Arguments) > maxArgsBytes {
		return errors.New("toolgateway: arguments are empty or exceed size limit")
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(call.Arguments, &obj) != nil || obj == nil {
		return errors.New("toolgateway: arguments must be a JSON object")
	}
	return nil
}

// Execute validates call and delegates execution to the configured Executor.
func (g *Gateway) Execute(ctx context.Context, call Call) (json.RawMessage, error) {
	if g.executor == nil {
		return nil, errors.New("toolgateway: executor is not configured")
	}
	if err := g.ValidateCall(ctx, call); err != nil {
		return nil, err
	}
	out, err := g.executor.Execute(ctx, call)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(out) {
		return nil, errors.New("toolgateway: executor returned invalid JSON")
	}
	return out, nil
}

func validateToolSpec(spec ToolSpec) error {
	if err := validToolName(spec.Name); err != nil {
		return err
	}
	if spec.Mode != "" && spec.Mode != ModeMutation && spec.Mode != ModeQuery {
		return errors.New("toolgateway: mode must be query or mutation")
	}
	if spec.RequireApproval && spec.IsQuery() {
		return errors.New("toolgateway: query tool cannot require approval")
	}
	if len(spec.InputSchema) > 0 {
		var obj map[string]json.RawMessage
		if json.Unmarshal(spec.InputSchema, &obj) != nil || obj == nil {
			return errors.New("toolgateway: input_schema must be a JSON object")
		}
	}
	return nil
}

func validToolName(name string) error {
	if len(name) == 0 || len(name) > 64 {
		return errors.New("toolgateway: tool name must be 1-64 characters")
	}
	if strings.HasPrefix(name, "browser_") || strings.HasPrefix(name, "memory_") || name == "load_skill" {
		return errors.New("toolgateway: tool name collides with built-in tool")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return errors.New("toolgateway: tool name contains invalid characters")
		}
	}
	return nil
}

func validID(s string) error {
	if strings.TrimSpace(s) == "" || len(s) > maxIDBytes || strings.ContainsAny(s, "\r\n\x00") {
		return errors.New("toolgateway: invalid identifier")
	}
	return nil
}
