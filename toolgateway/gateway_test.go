package toolgateway

import (
	"context"
	"encoding/json"
	"testing"
)

func TestGatewayValidationAndExecution(t *testing.T) {
	var seenCall Call
	var seenScope ExecutionScope
	exec := ExecutorFunc(func(ctx context.Context, call Call) (json.RawMessage, error) {
		seenCall = call
		seenScope, _ = ExecutionScopeFromContext(ctx)
		return json.RawMessage(`{"ok":true}`), nil
	})

	gw, err := New(Config{
		Tools: []ToolSpec{
			{Name: "records_get", Mode: ModeQuery, Description: "Read record"},
			{Name: "records_upsert", Mode: ModeMutation, Description: "Write record", RequireApproval: true},
		},
		Executor:     exec,
		RequireScope: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Missing scope is rejected.
	if _, err := gw.Execute(context.Background(), Call{WorkspaceID: "ws1", ToolName: "records_get", Arguments: json.RawMessage(`{"id":"1"}`)}); err == nil {
		t.Fatal("expected error without execution scope")
	}

	scopedCtx := WithExecutionScope(context.Background(), ExecutionScope{OrganizationID: "org1", UserID: "u1", WorkspaceID: "ws1", ConnectionID: "c1"})

	// Query succeeds without IdempotencyKey.
	out, err := gw.Execute(scopedCtx, Call{WorkspaceID: "ws1", ToolName: "records_get", Arguments: json.RawMessage(`{"id":"1"}`)})
	if err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("query Execute = %s, %v", out, err)
	}
	if seenScope.ConnectionID != "c1" || seenCall.ToolName != "records_get" {
		t.Fatalf("unexpected scope/call: %+v %+v", seenScope, seenCall)
	}

	// Mutation requires IdempotencyKey.
	if _, err := gw.Execute(scopedCtx, Call{WorkspaceID: "ws1", ToolName: "records_upsert", Arguments: json.RawMessage(`{"id":"1"}`)}); err == nil {
		t.Fatal("expected error for mutation without idempotency key")
	}

	// Mutation with IdempotencyKey succeeds.
	if _, err := gw.Execute(scopedCtx, Call{WorkspaceID: "ws1", ToolName: "records_upsert", Arguments: json.RawMessage(`{"id":"1"}`), IdempotencyKey: "idem_1"}); err != nil {
		t.Fatalf("mutation Execute: %v", err)
	}

	// Reject invalid configs.
	for _, bad := range []Config{
		{},
		{Tools: []ToolSpec{{Name: "q", Mode: ModeQuery, RequireApproval: true}}, Executor: exec},
		{Tools: []ToolSpec{{Name: "q", Mode: "invalid"}}, Executor: exec},
		{Tools: []ToolSpec{{Name: "q"}, {Name: "q"}}, Executor: exec},
		{Tools: []ToolSpec{{Name: "memory_save"}}, Executor: exec},
		{Tools: []ToolSpec{{Name: "q", InputSchema: json.RawMessage(`{bad`)}}, Executor: exec},
	} {
		if _, err := New(bad); err == nil {
			t.Fatalf("expected error for invalid config %+v", bad)
		}
	}
}
