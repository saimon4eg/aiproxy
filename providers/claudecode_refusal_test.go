package providers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// quotaHeaders is a refusal the way a subscription upstream reports one: the
// window that ran out names itself, its reset is an epoch, and the delay the
// client should observe is stated in seconds.
func quotaHeaders(status, reset, delay string) http.Header {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("anthropic-ratelimit-unified-5h-status", status)
	if reset != "" {
		header.Set("anthropic-ratelimit-unified-5h-reset", reset)
	}
	header.Set("anthropic-ratelimit-unified-5h-utilization", "1.01")
	header.Set("anthropic-ratelimit-unified-7d-status", "allowed")
	if delay != "" {
		header.Set("Retry-After", delay)
	}
	return header
}

// A refusal is a complete answer, so it must arrive as the status the upstream
// gave, with the delay the upstream asked for. Without Retry-After the host
// retries immediately and spends its whole attempt budget inside a window that is
// still counting down — which is what turns one throttle into "rate-limited every
// one of N attempts".
func TestClaudeCLIRefusalCarriesRetryAfterAndQuotaWindow(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for key, values := range quotaHeaders("rejected", "1795614000", "196") {
			w.Header()[key] = values
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"refused"}}`))
	}))
	defer upstream.Close()

	p, _ := testProvider(t, upstream.URL, map[string]any{
		"mode": "text", "upstream_calls": 1, "report_upstream_error": true})
	rec := post(t, p, baseBody)
	body := rec.Body.String()

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want the upstream's 429: %s", rec.Code, body)
	}
	if got := rec.Header().Get("Retry-After"); got != "196" {
		t.Fatalf("Retry-After %q, want the upstream's 196 — without it the host retries at once: %s", got, body)
	}
	if !strings.Contains(body, "claude-test refused this request: status 429") {
		t.Fatalf("the refusal must name the route that refused: %s", body)
	}
	if !strings.Contains(body, "5-hour limit reached, resets at 13:40 UTC") {
		t.Fatalf("the exhausted window and its reset are missing: %s", body)
	}
	if strings.Contains(body, "incomplete") {
		t.Fatalf("a stated refusal is a complete answer, not a truncated one: %s", body)
	}
	if strings.Contains(body, "Anthropic") {
		t.Fatalf("the vendor name is hardcoded into client text: %s", body)
	}
}

// A refusal that carries none of the quota headers — another vendor, or a plain
// refusal — still names the route and keeps the upstream's own words. It must not
// invent a limit, and it must not invent a delay either.
func TestClaudeCLIRefusalWithoutQuotaHeadersKeepsUpstreamWords(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"upstream says no"}}`))
	}))
	defer upstream.Close()

	p, _ := testProvider(t, upstream.URL, map[string]any{
		"mode": "text", "upstream_calls": 1, "report_upstream_error": true})
	rec := post(t, p, baseBody)
	body := rec.Body.String()

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want the upstream's 503: %s", rec.Code, body)
	}
	if !strings.Contains(body, "claude-test refused this request: status 503") {
		t.Fatalf("the refusal must name the route that refused: %s", body)
	}
	if !strings.Contains(body, "temporarily limiting") {
		t.Fatalf("the upstream's own words were lost: %s", body)
	}
	if strings.Contains(body, "limit reached") {
		t.Fatalf("a limit was invented from headers the upstream never sent: %s", body)
	}
	if got := rec.Header().Get("Retry-After"); got != "" {
		t.Fatalf("Retry-After %q was invented; the upstream asked for no delay", got)
	}
	if strings.Contains(body, "incomplete") {
		t.Fatalf("a stated refusal is a complete answer, not a truncated one: %s", body)
	}
}

// The name in the error is the route's, read from configuration: a refusal must
// never travel as a claim about a vendor this route does not talk to.
func TestClaudeCLIRefusalNamesTheConfiguredRoute(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"permission_error","message":"no"}}`))
	}))
	defer upstream.Close()

	p, _ := testProvider(t, upstream.URL, map[string]any{
		"mode": "text", "upstream_calls": 1})
	p.Name = "Some Other Vendor"
	rec := post(t, p, baseBody)
	body := rec.Body.String()

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want the upstream's 403: %s", rec.Code, body)
	}
	if !strings.Contains(body, "Some Other Vendor refused this request: status 403") {
		t.Fatalf("the configured name is missing from the refusal: %s", body)
	}
	if strings.Contains(body, "Anthropic") {
		t.Fatalf("a non-Anthropic route is described as Anthropic: %s", body)
	}
}

// A throttled upstream answers 401 although nothing is wrong with the account:
// the same credential answered 200 moments earlier, and its quota headers said
// `allowed`. Passing that status through is what loses the turn — a host reads
// the auth class as terminal and stops instead of retrying. The refusal is
// therefore re-stated in the retryable class, with the upstream's own delay and
// without its prose: the words contain "usage limit", which a host is entitled
// to read as a billing verdict.
func TestClaudeCLIThrottlingUnder401IsRetryable(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"refused"}}`))
	}))
	defer upstream.Close()

	p, _ := testProvider(t, upstream.URL, map[string]any{
		"mode": "text", "upstream_calls": 1, "report_upstream_error": true})
	rec := post(t, p, baseBody)
	body := rec.Body.String()

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want the retryable 503 — a throttle under 401 ends the host's turn: %s", rec.Code, body)
	}
	if got := rec.Header().Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After %q, want the upstream's 7: %s", got, body)
	}
	if !strings.Contains(body, "upstream_throttled") {
		t.Fatalf("the machine code is missing from the refusal: %s", body)
	}
	if !strings.Contains(body, "is temporarily throttling requests") {
		t.Fatalf("the machine wording is missing from the refusal: %s", body)
	}
	if !strings.Contains(body, "claude-test") {
		t.Fatalf("the refusal must name the route that refused: %s", body)
	}
	if strings.Contains(strings.ToLower(body), "usage limit") {
		t.Fatalf("the upstream's prose reached the client and reads as a billing verdict: %s", body)
	}
	if !strings.Contains(body, "upstream status 401") {
		t.Fatalf("the upstream's real status must stay visible: %s", body)
	}
}

// The opposite case: a 401 that says nothing about throttling is an
// authentication failure and keeps its status, so a genuinely broken credential
// is still reported as one.
func TestClaudeCLIGenuineAuthRefusalKeeps401(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
	}))
	defer upstream.Close()

	p, _ := testProvider(t, upstream.URL, map[string]any{
		"mode": "text", "upstream_calls": 1})
	rec := post(t, p, baseBody)
	body := rec.Body.String()

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want the upstream's 401: %s", rec.Code, body)
	}
	if strings.Contains(body, "upstream_throttled") {
		t.Fatalf("an authentication refusal was classified as throttling: %s", body)
	}
}

// Only an authentication status can be re-read as throttling, and only when the
// upstream itself says so. Anything else keeps its own class.
func TestThrottlingUnderAuthStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		words  string
		want   bool
	}{
		{"401 with the throttle wording", http.StatusUnauthorized, "API Error: Server is temporarily limiting requests (not your usage limit)", true},
		{"403 with the throttle wording", http.StatusForbidden, "Server is temporarily limiting requests", true},
		{"401 without any wording", http.StatusUnauthorized, "", false},
		{"401 with an auth message", http.StatusUnauthorized, "invalid x-api-key", false},
		{"429 keeps its own class", http.StatusTooManyRequests, "Server is temporarily limiting requests", false},
		{"503 keeps its own class", http.StatusServiceUnavailable, "temporarily limiting", false},
		{"case does not matter", http.StatusUnauthorized, "TEMPORARILY LIMITING REQUESTS", true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := throttlingUnderAuthStatus(testCase.status, testCase.words); got != testCase.want {
				t.Fatalf("throttlingUnderAuthStatus(%d, %q) = %v, want %v", testCase.status, testCase.words, got, testCase.want)
			}
		})
	}
}

// The hint reads only headers that are present. Every case below is a header set
// an upstream may or may not send; nothing is assumed about the vendor.
func TestRefusalHintReadsOnlyTheHeadersPresent(t *testing.T) {
	cases := []struct {
		name   string
		header http.Header
		want   string
	}{
		{
			name:   "five-hour window ran out",
			header: quotaHeaders("rejected", "1795614000", "196"),
			want:   "5-hour limit reached, resets at 13:40 UTC",
		},
		{
			name: "seven-day window ran out",
			header: func() http.Header {
				header := http.Header{}
				header.Set("anthropic-ratelimit-unified-7d-status", "rejected")
				header.Set("anthropic-ratelimit-unified-7d-reset", "1795899600")
				return header
			}(),
			// A week-long window reopens days from now, so a clock time alone would
			// be a riddle.
			want: "7-day limit reached, resets at 2026-11-28 21:00 UTC",
		},
		{
			name:   "window still allowed is not a hint",
			header: quotaHeaders("allowed", "1795614000", ""),
			want:   "",
		},
		{
			name:   "reset missing leaves the window unnamed in time",
			header: quotaHeaders("rejected", "", ""),
			want:   "5-hour limit reached",
		},
		{
			name:   "Retry-After is the only signal",
			header: http.Header{"Retry-After": []string{"30"}},
			want:   "retry after 30s",
		},
		{
			name:   "nothing to say",
			header: http.Header{},
			want:   "",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := refusalHint(testCase.header); got != testCase.want {
				t.Fatalf("refusalHint = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestRefusalMessageWithoutALabel(t *testing.T) {
	got := refusalMessage("", http.StatusTooManyRequests, http.Header{}, "")
	want := "upstream refused this request: status 429"
	if got != want {
		t.Fatalf("refusalMessage = %q, want %q", got, want)
	}
}
