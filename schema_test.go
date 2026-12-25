package beesuh

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mrchypark/beesuh/model"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestOutputContract(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		completion(w, `{"answer":42}`, "stop")
	}))
	defer upstream.Close()
	r, err := Open(context.Background(), Options{
		DataDir:       t.TempDir(),
		BackendID:     "test",
		MaxConcurrent: 1,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: upstream.URL, APIKey: "k", Model: "m"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	req := Request{WorkspaceID: "workspace", SessionKey: "s", RequestID: "invalid-output", Prompt: Prompt{Text: "answer"}}
	req.Prompt.Schema = []byte(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	out, err := r.Run(context.Background(), req)
	if err == nil || out.State != "failed" || len(out.Output) != 0 {
		t.Fatalf("schema mismatch accepted: %+v %v", out, err)
	}
	req.RequestID = "valid-output"
	req.Prompt.Schema = []byte(`{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"]}`)
	out, err = r.Run(context.Background(), req)
	if err != nil || out.State != "succeeded" || string(out.Output) != `{"answer":42}` {
		t.Fatalf("valid output rejected: %+v %v", out, err)
	}
}

func TestSchemaPreservesIntegerPrecisionAndRejectsExternalReferences(t *testing.T) {
	schema, err := compileSchema([]byte(`{"const":9007199254740993}`))
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewBufferString(`9007199254740992`))
	if err != nil {
		t.Fatal(err)
	}
	if schema.Validate(value) == nil {
		t.Fatal("rounded integer passed const validation")
	}
	if _, err := compileSchema([]byte(`{"$ref":"https://example.invalid/schema"}`)); err == nil {
		t.Fatal("external schema accepted")
	}
}
