package ghostcrawl

// Final-closure-B: extract TruthEnvelope + page Network vs local fixture.
import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestExtractTruthEnvelopeAndPageNetwork(t *testing.T) {
	var bodies = map[string]map[string]interface{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]interface{}
		_ = json.Unmarshal(raw, &body)
		bodies[r.URL.Path] = body
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/extract":
			_, _ = w.Write([]byte(`{"data":{"title":"x"},"truth":{"version":"truth/1"}}`))
		case "/v1/page/network":
			_, _ = w.Write([]byte(`{"events":[],"truncated":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	client, err := NewWithOptions("gck_test", WithBaseURL(srv.URL), WithTimeout(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	out, err := client.Extract(ctx, ExtractRequest{
		URL: "https://example.com", Schema: map[string]interface{}{"type": "object"},
		TruthEnvelope: "compact"})
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if bodies["/v1/extract"]["truth_envelope"] != "compact" {
		t.Fatalf("truth_envelope not forwarded: %v", bodies["/v1/extract"])
	}
	if _, ok := out["truth"]; !ok {
		t.Fatalf("truth envelope lost: %v", out)
	}
	if _, err := client.Extract(ctx, ExtractRequest{
		URL: "https://example.com", Schema: map[string]interface{}{},
		TruthEnvelope: "bogus"}); err == nil {
		t.Fatal("bogus TruthEnvelope must error")
	}
	net, err := client.Page().Network(ctx, map[string]interface{}{"session_id": "s1", "limit": 5})
	if err != nil {
		t.Fatalf("page network: %v", err)
	}
	if bodies["/v1/page/network"]["session_id"] != "s1" {
		t.Fatalf("session_id not forwarded: %v", bodies["/v1/page/network"])
	}
	if _, ok := net["events"]; !ok {
		t.Fatalf("events lost: %v", net)
	}
}
