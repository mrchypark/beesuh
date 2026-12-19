package guardonly_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/mrchypark/rhiza/pkg/operator"
)

func TestEmbeddedGuardProfile(t *testing.T) {
	data, err := os.ReadFile("profile.template.json")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	profile := strings.NewReplacer(
		"REPLACE_WITH_PRIVATE_RANDOM_ADMIN_TOKEN", digest,
		"REPLACE_WITH_YOUR_S3_HOST_AND_OPTIONAL_PORT", "s3.fixture.svc:8443",
		"REPLACE_WITH_YOUR_EXISTING_BUCKET", "fixture",
		"REPLACE_WITH_FRESH_PREFIX", "fixture",
		"REPLACE_WITH_YOUR_REGION", "us-east-1",
		"REPLACE_WITH_YOUR_ACCESS_KEY", "test",
		"REPLACE_WITH_YOUR_SECRET_KEY", "test",
		"REPLACE_WITH_BEESUH_IMAGE_BY_DIGEST", "localhost/beesuh-drill@sha256:"+digest,
	).Replace(string(data))
	p, err := operator.DecodeV1Alpha2RuntimeProfile(strings.NewReader(profile))
	if err != nil {
		t.Fatal(err)
	}
	if !p.EmbeddedRuntime || p.GuardOnly == nil || p.GuardOnly.SQLSecret != nil || p.GuardOnly.Policy.AllowDataLoss {
		t.Fatal("expected embedded GuardOnly without SQLSecret or data loss")
	}
	// OFF is a CR setting. The runtime Secret still requires positive thresholds.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(profile), &raw); err != nil {
		t.Fatal(err)
	}
	var guard map[string]json.RawMessage
	if err := json.Unmarshal(raw["GuardOnly"], &guard); err != nil {
		t.Fatal(err)
	}
	delete(guard, "Policy")
	raw["GuardOnly"], err = json.Marshal(guard)
	if err != nil {
		t.Fatal(err)
	}
	invalid, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operator.DecodeV1Alpha2RuntimeProfile(bytes.NewReader(invalid)); err == nil {
		t.Fatal("accepted GuardOnly without Policy")
	}
}
