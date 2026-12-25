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
		"REPLACE_WITH_RHIZA_OPERATOR_IMAGE_BY_DIGEST", "ghcr.io/mrchypark/rhiza-operator@sha256:"+digest,
		"REPLACE_WITH_BEESUH_IMAGE_BY_DIGEST", "localhost/beesuh-drill@sha256:"+digest,
	).Replace(string(data))
	p, err := operator.DecodeV1Alpha2RuntimeProfile(strings.NewReader(profile))
	if err != nil {
		t.Fatal(err)
	}
	if !p.HasGuardProfile() || p.Policy.AllowDataLoss {
		t.Fatal("expected guard profile without data loss")
	}
	if p.TmpSizeLimitMiB != 256 {
		t.Fatalf("expected explicit TmpSizeLimitMiB=256, got %d", p.TmpSizeLimitMiB)
	}
	// OFF is a CR setting. The runtime Secret still requires a guard profile.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(profile), &raw); err != nil {
		t.Fatal(err)
	}
	var policy map[string]json.RawMessage
	if err := json.Unmarshal(raw["Policy"], &policy); err != nil {
		t.Fatal(err)
	}
	policy["maxRecoveriesPerDay"] = json.RawMessage(`-1`)
	raw["Policy"], err = json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	invalid, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operator.DecodeV1Alpha2RuntimeProfile(bytes.NewReader(invalid)); err == nil {
		t.Fatal("accepted invalid Policy")
	}
	raw["TmpSizeLimitMiB"] = json.RawMessage(`8193`)
	invalidTmp, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := operator.DecodeV1Alpha2RuntimeProfile(bytes.NewReader(invalidTmp)); err == nil {
		t.Fatal("accepted invalid TmpSizeLimitMiB above max")
	}
}
