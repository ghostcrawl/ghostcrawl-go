package ghostcrawl

// Wave7 V4a transport contract tests: Idempotency-Key stable across
// transport retries, caller key wins, GETs untouched, timeout reaches the
// Kiota transport, max_credits validated/forwarded, billing receipt
// surfaced, and an estimate -> scrape -> usage journey against a local
// fixture server (provisioned test token, run — never skipped).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedRequest struct {
	Method string
	Path   string
	Key    string
	Body   map[string]interface{}
}

type fixture struct {
	mu       sync.Mutex
	requests []recordedRequest
	scrapes  int
}

func (f *fixture) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]interface{}
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{r.Method, r.URL.Path, r.Header.Get("Idempotency-Key"), body})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/v1/credits/estimate":
		_, _ = w.Write([]byte(`{"verb":"scrape","url_count":1,"request_class":"standard","min_credits":1,"max_credits":5,"estimated_credits":5,"tier":"pro"}`))
	case "/v1/scrape":
		f.mu.Lock()
		f.scrapes++
		n := f.scrapes
		f.mu.Unlock()
		if n == 1 {
			// Retryable failure: the transport must retry with the SAME key.
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"try again"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","content":"hello","markdown":"hello","url":"https://example.com","status_code":200,"billing":{"credits_charged":2.5,"request_class":"standard","balance_remaining":97.5,"request_id":"req_1","max_credits":10}}`))
	case "/v1/me/usage":
		_, _ = w.Write([]byte(`{"period":"day","credits_used":2.5,"request_count":1}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"not found"}`))
	}
}

func (f *fixture) byPath(path string) []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedRequest
	for _, r := range f.requests {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func TestStampIdempotencyKey(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "https://api.example/v1/scrape", nil)
	key := stampIdempotencyKey(req)
	if key == "" || req.Header.Get("Idempotency-Key") != key {
		t.Fatalf("POST not stamped: %q", key)
	}
	if again := stampIdempotencyKey(req); again != key {
		t.Fatalf("retry must reuse key: %q != %q", again, key)
	}
	caller, _ := http.NewRequest(http.MethodPost, "https://api.example/v1/scrape", nil)
	caller.Header.Set("Idempotency-Key", "caller-key")
	if got := stampIdempotencyKey(caller); got != "caller-key" {
		t.Fatalf("caller header must win, got %q", got)
	}
	ctxReq, _ := http.NewRequestWithContext(
		WithIdempotencyKey(context.Background(), "ctx-key"),
		http.MethodPost, "https://api.example/v1/scrape", nil)
	if got := stampIdempotencyKey(ctxReq); got != "ctx-key" {
		t.Fatalf("caller context key must win, got %q", got)
	}
	get, _ := http.NewRequest(http.MethodGet, "https://api.example/v1/me/usage", nil)
	if got := stampIdempotencyKey(get); got != "" || get.Header.Get("Idempotency-Key") != "" {
		t.Fatalf("GET must not be stamped, got %q", got)
	}
}

func TestTimeoutValidation(t *testing.T) {
	if _, err := NewWithOptions("gck_test", WithTimeout(0)); err == nil {
		t.Fatal("WithTimeout(0) must error")
	}
	if _, err := NewWithOptions("gck_test", WithTimeout(-time.Second)); err == nil {
		t.Fatal("negative timeout must error")
	}
	client, err := NewWithOptions("gck_test", WithTimeout(7*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if client.timeout != 7*time.Second {
		t.Fatalf("timeout not retained: %v", client.timeout)
	}
}

func TestJourneyEstimateScrapeUsage(t *testing.T) {
	fx := &fixture{}
	srv := httptest.NewServer(http.HandlerFunc(fx.handler))
	defer srv.Close()
	client, err := NewWithOptions("gck_test_journey", WithBaseURL(srv.URL), WithTimeout(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	estimate, err := client.EstimateCredits(ctx, EstimateCreditsRequest{Verb: "scrape", URLCount: 1})
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if estimate["estimated_credits"] != float64(5) {
		t.Fatalf("estimate envelope lost: %v", estimate)
	}

	maxCredits := 10.0
	result, err := client.Scrape(ctx, ScrapeRequest{URL: "https://example.com", MaxCredits: &maxCredits})
	if err != nil {
		t.Fatalf("scrape (503 then 200): %v", err)
	}
	if result.CreditsCharged() != 2.5 || result.Billing["request_id"] != "req_1" {
		t.Fatalf("billing receipt not surfaced: %v", result.Billing)
	}
	scrapes := fx.byPath("/v1/scrape")
	if len(scrapes) != 2 {
		t.Fatalf("expected 1 retry (2 attempts), got %d", len(scrapes))
	}
	if scrapes[0].Key == "" || scrapes[0].Key != scrapes[1].Key {
		t.Fatalf("idempotency key not stable across retry: %q vs %q", scrapes[0].Key, scrapes[1].Key)
	}
	if scrapes[0].Body["max_credits"] != float64(10) {
		t.Fatalf("max_credits not forwarded: %v", scrapes[0].Body)
	}

	// A second logical POST gets a fresh key.
	if _, err := client.Scrape(ctx, ScrapeRequest{URL: "https://example.com"}); err != nil {
		t.Fatal(err)
	}
	scrapes = fx.byPath("/v1/scrape")
	if len(scrapes) != 3 || scrapes[2].Key == scrapes[0].Key {
		t.Fatalf("new logical POST must get a fresh key: %+v", scrapes)
	}

	usage, err := client.Usage(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if usage["credits_used"] != float64(2.5) {
		t.Fatalf("usage lost: %v", usage)
	}
	if got := fx.byPath("/v1/me/usage"); len(got) != 1 || got[0].Key != "" {
		t.Fatalf("GET usage must carry no Idempotency-Key: %+v", got)
	}
	estimates := fx.byPath("/v1/credits/estimate")
	if len(estimates) != 1 || estimates[0].Key == "" {
		t.Fatalf("estimate POST must be stamped: %+v", estimates)
	}
}

func TestMaxCreditsValidation(t *testing.T) {
	fx := &fixture{}
	srv := httptest.NewServer(http.HandlerFunc(fx.handler))
	defer srv.Close()
	client, err := New("gck_test", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if _, err := client.Scrape(context.Background(), ScrapeRequest{URL: "https://example.com", MaxCredits: &zero}); err == nil ||
		!strings.Contains(err.Error(), "max_credits") {
		t.Fatalf("max_credits=0 must error before network, got %v", err)
	}
	if _, err := client.Extract(context.Background(), ExtractRequest{
		URL: "https://example.com", Schema: map[string]interface{}{},
		Extra: map[string]interface{}{"max_credits": -1},
	}); err == nil {
		t.Fatal("negative Extra max_credits must error")
	}
	if len(fx.requests) != 0 {
		t.Fatalf("validation must happen before network, saw %d requests", len(fx.requests))
	}
}

func TestTimeoutReachesTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","content":"late"}`))
	}))
	defer srv.Close()
	client, err := NewWithOptions("gck_test", WithBaseURL(srv.URL), WithTimeout(50*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = client.Scrape(context.Background(), ScrapeRequest{URL: "https://example.com"})
	if err == nil {
		t.Fatal("slow fixture must time out")
	}
	if elapsed := time.Since(start); elapsed > 350*time.Millisecond {
		t.Fatalf("timeout did not bound transport: %v", elapsed)
	}
}
