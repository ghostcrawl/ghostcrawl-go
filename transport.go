package ghostcrawl

// Transport contract (Wave7 V4a): Idempotency-Key + timeout + credits,
// mirroring the Python (_idempotency_request_hook + timeout=) and Node
// (IdempotencyTimeoutMiddleware + timeoutMs) reference implementations.
//
//   - One UUID Idempotency-Key per logical POST, stamped by a Kiota
//     middleware that runs FIRST (outside the retry handler) on the shared
//     *http.Request, so transport retries (5xx/429) reuse the same key and
//     the backend replays instead of double-charging. A caller-supplied key
//     always wins: either an existing header or WithIdempotencyKey(ctx, key).
//     Non-POSTs are not stamped.
//   - Client timeout (WithTimeout) bounds the Kiota transport, not only
//     raw-HTTP escape hatches. Validated > 0.
//   - Billable methods accept MaxCredits (number > 0) and surface the
//     billing receipt (credits_charged, request_class, balance_remaining,
//     request_id) without dropping unknown fields.

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"
	khttp "github.com/microsoft/kiota-http-go"

	genmodels "github.com/GhostCrawl/ghostcrawl-go/v2/models"
)

// idempotencyKeyContextKey carries a caller-supplied Idempotency-Key.
type idempotencyKeyContextKey struct{}

// WithIdempotencyKey returns a context carrying a caller-supplied
// Idempotency-Key for the next logical POST made with it. The transport
// stamps exactly this key (never a generated one) and reuses it across
// transport retries, so a caller retrying across processes dedupes against
// the original charge. An empty key is ignored (a UUID is generated).
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithValue(ctx, idempotencyKeyContextKey{}, key)
}

func idempotencyKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	key, _ := ctx.Value(idempotencyKeyContextKey{}).(string)
	return key
}

// stampIdempotencyKey stamps Idempotency-Key on a POST request that does not
// already carry one. Returns the key used ("" for non-POSTs). The header is
// set on the shared request object, so a retry that re-sends the same
// request carries the identical key.
func stampIdempotencyKey(req *http.Request) string {
	if req.Method != http.MethodPost {
		return ""
	}
	if existing := req.Header.Get("Idempotency-Key"); existing != "" {
		return existing
	}
	key := idempotencyKeyFromContext(req.Context())
	if key == "" {
		key = uuid.NewString()
	}
	req.Header.Set("Idempotency-Key", key)
	return key
}

// idempotencyMiddleware is the outermost Kiota middleware: it stamps the
// Idempotency-Key before the retry handler runs, so every retry attempt
// downstream carries the same key.
type idempotencyMiddleware struct{}

func (idempotencyMiddleware) Intercept(
	pipeline khttp.Pipeline, middlewareIndex int, req *http.Request,
) (*http.Response, error) {
	stampIdempotencyKey(req)
	return pipeline.Next(req, middlewareIndex)
}

// clientConfig collects NewWithOptions settings.
type clientConfig struct {
	baseURL    string
	timeout    time.Duration
	timeoutSet bool
}

// ClientOption configures a Client created with NewWithOptions.
type ClientOption func(*clientConfig)

// WithBaseURL overrides the API base URL (self-hosted deployments).
func WithBaseURL(baseURL string) ClientOption {
	return func(c *clientConfig) { c.baseURL = baseURL }
}

// WithTimeout sets the per-request transport timeout bounding Kiota-modeled
// calls (including retries' individual attempts). Must be > 0; NewWithOptions
// returns an error otherwise. Zero value (option absent) keeps the Kiota
// transport default (100s).
func WithTimeout(timeout time.Duration) ClientOption {
	return func(c *clientConfig) {
		c.timeout = timeout
		c.timeoutSet = true
	}
}

// validateMaxCredits enforces the credits contract: max_credits, when
// supplied, is a finite number > 0. It checks both the typed MaxCredits
// field and an Extra["max_credits"] pass-through, and writes the typed
// value into data when present.
func validateMaxCredits(data map[string]any, maxCredits *float64) error {
	if maxCredits != nil {
		if err := checkMaxCreditsValue(*maxCredits); err != nil {
			return err
		}
		data["max_credits"] = *maxCredits
		return nil
	}
	if raw, ok := data["max_credits"]; ok {
		f, err := toFloat64(raw)
		if err != nil {
			return fmt.Errorf("ghostcrawl: max_credits must be a number > 0")
		}
		if err := checkMaxCreditsValue(f); err != nil {
			return err
		}
	}
	return nil
}

func checkMaxCreditsValue(f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return fmt.Errorf("ghostcrawl: max_credits must be a number > 0")
	}
	return nil
}

func toFloat64(v interface{}) (float64, error) {
	switch n := v.(type) {
	case float64:
		return n, nil
	case float32:
		return float64(n), nil
	case int:
		return float64(n), nil
	case int64:
		return float64(n), nil
	case int32:
		return float64(n), nil
	default:
		return 0, fmt.Errorf("not a number")
	}
}

// EstimateCreditsRequest holds parameters for EstimateCredits().
type EstimateCreditsRequest struct {
	// Verb is the billable verb to price: scrape|extract|content|screenshot|pdf|behavior.
	Verb string
	// URLCount is the number of URLs to price (1..100, default 1).
	URLCount int
	// RequestClass is standard|premium|auto (default auto).
	RequestClass string
	// ByteCap is an optional per-URL egress byte ceiling to fund.
	ByteCap int64
	Extra   map[string]interface{}
}

// EstimateCredits prices a billable request before running it —
// POST /v1/credits/estimate via the generated CreditsEstimate builder.
// Returns the estimator envelope (min_credits, max_credits,
// estimated_credits, request_class, tier, …) as a map.
func (c *Client) EstimateCredits(ctx context.Context, req EstimateCreditsRequest) (map[string]interface{}, error) {
	if req.Verb == "" {
		return nil, fmt.Errorf("ghostcrawl: EstimateCredits verb is required")
	}
	data := map[string]any{"verb": req.Verb}
	if req.URLCount != 0 {
		data["url_count"] = req.URLCount
	}
	if req.RequestClass != "" {
		data["request_class"] = req.RequestClass
	}
	if req.ByteCap != 0 {
		data["byte_cap"] = req.ByteCap
	}
	for k, v := range req.Extra {
		data[k] = v
	}
	body := newCreditEstimateBody(data)
	result, err := c.v1.Credits().Estimate().Post(ctx, body, nil)
	if err != nil {
		return nil, wrapAPIError(err)
	}
	return resultToMap(result), nil
}

func newCreditEstimateBody(data map[string]any) *genmodels.CreditEstimateRequest {
	body := genmodels.NewCreditEstimateRequest()
	body.SetAdditionalData(data)
	return body
}
