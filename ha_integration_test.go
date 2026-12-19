package beesuh

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/opencode"
	"github.com/mrchypark/rhiza"
)

// This is an opt-in integration smoke test. It uses an external S3-compatible
// service because Rhiza multi-voter HA requires shared object storage.
func TestHAThreeVotersReplicateAndSurviveOneNodeLoss(t *testing.T) {
	endpoint := strings.TrimPrefix(os.Getenv("BEESUH_HA_S3_ENDPOINT"), "http://")
	bucket := os.Getenv("BEESUH_HA_S3_BUCKET")
	access := os.Getenv("BEESUH_HA_S3_ACCESS")
	secret := os.Getenv("BEESUH_HA_S3_SECRET")
	if endpoint == "" || bucket == "" || access == "" || secret == "" {
		t.Skip("set BEESUH_HA_S3_ENDPOINT, BUCKET, ACCESS and SECRET to run HA smoke test")
	}

	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message":       map[string]any{"role": "assistant", "content": "ha reply"},
			"finish_reason": "stop",
		}}})
	}))
	defer modelServer.Close()

	const clusterID = "beesuh-ha-smoke"
	const adminToken = "beesuh-ha-admin"
	nodes := []string{"node-1", "node-2", "node-3"}
	ports := []int{29101, 29102, 29103}
	members := make([]rhiza.Member, len(nodes))
	for i, id := range nodes {
		members[i] = rhiza.Member{
			ID: rhiza.NodeID(id), PeerURL: "quic://127.0.0.1:" + strconv.Itoa(ports[i]),
			PublicKey: rhiza.PeerPublicKey(clusterID, id, id+"-peer-token"),
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	runtimes := make([]*Runtime, len(nodes))
	errs := make([]error, len(nodes))
	dirs := make([]string, len(nodes))
	for i := range dirs {
		dirs[i] = t.TempDir()
	}
	t.Cleanup(func() {
		for i, r := range runtimes {
			if r != nil {
				if err := r.Close(); err != nil {
					t.Errorf("closing node %s: %v", nodes[i], err)
				}
			}
		}
	})
	var wg sync.WaitGroup
	for i := range nodes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cfg := &rhiza.Config{
				ClusterID: clusterID, NodeID: nodes[i],
				PeerAddr: "127.0.0.1:" + strconv.Itoa(ports[i]), PeerToken: nodes[i] + "-peer-token",
				AdminToken: adminToken, Members: members, EnableReconfiguration: true,
				ObjStoreProvider: rhiza.ObjectStoreProviderS3, ObjStoreEndpoint: endpoint,
				ObjStoreBucket: bucket, ObjStoreRegion: "us-east-1", ObjStoreInsecure: true,
				ObjStoreAccessKey: access, ObjStoreSecretKey: secret,
				ObjStoreDurability: rhiza.ObjectStoreDurabilityBeforeAck,
			}
			for {
				runtimes[i], errs[i] = Open(ctx, Options{
					DataDir: dirs[i], BackendID: "ha-smoke", MaxConcurrent: 1, MaxWaiting: 1,
					Timeout: 30 * time.Second, Storage: cfg,
					Native: &NativeOptions{Provider: model.Config{BaseURL: modelServer.URL + "/v1", Model: "test"}},
				})
				if errs[i] == nil || ctx.Err() != nil {
					return
				}
				time.Sleep(500 * time.Millisecond)
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("node %s: %v", nodes[i], err)
		}
	}
	for i, r := range runtimes {
		if r == nil {
			t.Fatalf("node %s did not open", nodes[i])
		}
	}
	request := Request{WorkspaceID: "ha", SessionKey: "shared", RequestID: "one", Prompt: opencode.Prompt{Text: "hello"}}
	if _, err := runtimes[0].Run(ctx, request); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(runtimes); i++ {
		out, err := runtimes[i].GetRun(ctx, "ha", "one")
		if err != nil || out.State != "succeeded" || !strings.Contains(string(out.Output), "ha reply") {
			t.Fatalf("node %s read = %#v, %v", nodes[i], out, err)
		}
	}

	// Losing one voter must leave a two-node quorum available for a write and
	// a linearizable read from the remaining nodes.
	if err := runtimes[0].Close(); err != nil {
		t.Fatal(err)
	}
	runtimes[0] = nil
	request.RequestID = "two"
	request.Prompt.Text = "after one node stopped"
	if _, err := runtimes[1].Run(ctx, request); err != nil {
		t.Fatal(err)
	}
	out, err := runtimes[2].GetRun(ctx, "ha", "two")
	if err != nil || out.State != "succeeded" {
		t.Fatalf("surviving node read = %#v, %v", out, err)
	}
}
