package providers

// Embeddings provider: type=embeddings serves POST /v1/embeddings as a
// passthrough to an OpenAI-compatible upstream, with the provider prefix
// stripped from the model id. Everything else stays with the Copilot handler.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// embeddingsTestConfig builds an enabled type=embeddings provider pointing at
// the given upstream, wiring the HTTP client the same way LoadConfig does.
func embeddingsTestConfig(t *testing.T, baseURL string) *Config {
	t.Helper()
	p := ProviderConfig{
		ProviderID:  "embed",
		Type:        "embeddings",
		Auth:        "api_key",
		Enabled:     true,
		BaseURL:     baseURL,
		APIKey:      "sk-embed",
		ModelPrefix: "embed",
	}
	if err := p.initHTTPClient(); err != nil {
		t.Fatalf("init http client: %v", err)
	}
	cfg := &Config{Providers: []ProviderConfig{p}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config should be valid: %v", err)
	}
	return cfg
}

func TestValidate_EmbeddingsProvider(t *testing.T) {
	ok := &Config{Providers: []ProviderConfig{
		{ProviderID: "embed", Type: "embeddings", ModelPrefix: "embed", Auth: "api_key", APIKey: "sk", BaseURL: "https://api.example.com"},
	}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("embeddings provider with base_url should validate: %v", err)
	}

	noURL := &Config{Providers: []ProviderConfig{
		{ProviderID: "embed", Type: "embeddings", ModelPrefix: "embed", Auth: "api_key", APIKey: "sk"},
	}}
	if err := noURL.Validate(); err == nil {
		t.Fatal("expected base_url to be required for type=embeddings")
	}
}

func TestValidate_EmbeddingsRejectsConversionFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    ProviderConfig
	}{
		{"convert_to_responses", ProviderConfig{ProviderID: "embed", Type: "embeddings", ModelPrefix: "embed", Auth: "api_key", APIKey: "sk", BaseURL: "https://x", ConvertToResponses: true}},
		{"convert_to_messages", ProviderConfig{ProviderID: "embed", Type: "embeddings", ModelPrefix: "embed", Auth: "api_key", APIKey: "sk", BaseURL: "https://x", ConvertToMessages: true}},
	} {
		cfg := &Config{Providers: []ProviderConfig{tc.p}}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("%s must be rejected for type=embeddings", tc.name)
		}
	}
}

// The router must refuse a chat-shaped endpoint on an embeddings provider
// instead of silently sending a Messages body to an embeddings URL.
func TestRoute_EmbeddingsProviderRejectsChatEndpoints(t *testing.T) {
	cfg := embeddingsTestConfig(t, "https://api.example.com")
	for _, endpoint := range []string{"/v1/messages", "/v1/responses", "/v1/chat/completions"} {
		body, _ := json.Marshal(map[string]any{"model": "embed-text-embedding-3-small", "max_tokens": 8})
		req := httptest.NewRequest("POST", endpoint, bytes.NewReader(body))
		if _, err := cfg.Route(req); err == nil {
			t.Fatalf("%s must not be served by an embeddings provider", endpoint)
		} else if !strings.Contains(err.Error(), "endpoint_not_supported") &&
			!strings.Contains(err.Error(), "does not support endpoint") {
			t.Fatalf("%s: unexpected error: %v", endpoint, err)
		}
	}
}

// A chat provider must not answer /v1/embeddings: the model prefix is not an
// embeddings one, and the endpoint has no handler for that type.
func TestRoute_ChatProviderRejectsEmbeddingsEndpoint(t *testing.T) {
	p := ProviderConfig{
		ProviderID: "chatty", Type: "chat", Auth: "api_key", Enabled: true,
		BaseURL: "https://api.example.com", APIKey: "sk", ModelPrefix: "chatty",
	}
	if err := p.initHTTPClient(); err != nil {
		t.Fatalf("init http client: %v", err)
	}
	cfg := &Config{Providers: []ProviderConfig{p}}
	body, _ := json.Marshal(map[string]any{"model": "chatty-glm-5.2", "input": "hi"})
	req := httptest.NewRequest("POST", "/v1/embeddings", bytes.NewReader(body))
	if _, err := cfg.Route(req); err == nil {
		t.Fatal("a chat provider must not serve /v1/embeddings")
	}
}

// End to end through ServeEmbeddings: the provider prefix is stripped and the
// request reaches the upstream with the provider's own credentials.
func TestServeEmbeddings_PassthroughStripsPrefixAndAuthenticates(t *testing.T) {
	var gotPath, gotModel, gotAuth, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		var meta struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &meta)
		gotModel = meta.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"` + meta.Model + `"}`))
	}))
	defer upstream.Close()

	cfg := embeddingsTestConfig(t, upstream.URL)
	handler := cfg.ServeEmbeddings(nil)

	body := `{"model":"embed-text-embedding-3-small","input":"hello"}`
	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/embeddings" {
		t.Fatalf("upstream path = %q, want /v1/embeddings", gotPath)
	}
	if gotModel != "text-embedding-3-small" {
		t.Fatalf("upstream model = %q, want the prefix stripped", gotModel)
	}
	if gotAuth != "Bearer sk-embed" {
		t.Fatalf("upstream authorization = %q, want the provider key", gotAuth)
	}
	if !strings.Contains(gotBody, `"input":"hello"`) {
		t.Fatalf("input did not survive the hop: %s", gotBody)
	}
	if !strings.Contains(rec.Body.String(), `"embedding":[0.1,0.2]`) {
		t.Fatalf("upstream body did not reach the client: %s", rec.Body.String())
	}
}

// A provider's api_prefix replaces /v1, as it does for the other types.
func TestServeEmbeddings_HonoursAPIPrefix(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer upstream.Close()

	p := ProviderConfig{
		ProviderID: "embed", Type: "embeddings", Auth: "api_key", Enabled: true,
		BaseURL: upstream.URL, APIKey: "sk", ModelPrefix: "embed", APIPrefix: "/v4",
	}
	if err := p.initHTTPClient(); err != nil {
		t.Fatalf("init http client: %v", err)
	}
	cfg := &Config{Providers: []ProviderConfig{p}}

	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"embed-x","input":"hi"}`))
	rec := httptest.NewRecorder()
	cfg.ServeEmbeddings(nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v4/embeddings" {
		t.Fatalf("upstream path = %q, want /v4/embeddings", gotPath)
	}
}

// Upstream failure keeps its own status instead of turning into a 200.
func TestServeEmbeddings_UpstreamErrorStatusIsForwarded(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer upstream.Close()

	cfg := embeddingsTestConfig(t, upstream.URL)
	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"embed-x","input":"hi"}`))
	rec := httptest.NewRecorder()
	cfg.ServeEmbeddings(nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
}

// Anything that is not an embeddings-provider model stays with the fallback, so
// the Copilot embeddings path is untouched.
func TestServeEmbeddings_FallsBackForOtherModels(t *testing.T) {
	var called bool
	var seenBody string
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		raw, _ := io.ReadAll(r.Body)
		seenBody = string(raw)
		w.WriteHeader(http.StatusOK)
	})

	cfg := embeddingsTestConfig(t, "https://api.example.com")
	body := `{"model":"copilot-text-embedding-3-small","input":"hello"}`
	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeEmbeddings(fallback).ServeHTTP(rec, req)

	if !called {
		t.Fatal("the fallback must serve models that belong to no embeddings provider")
	}
	if seenBody != body {
		t.Fatalf("fallback body = %q, want the original request body restored", seenBody)
	}
}

// A disabled provider must not take the request: LoadConfig drops it, so the
// prefix is unknown and the fallback (or a clean error) answers.
func TestServeEmbeddings_DisabledProviderIsNotMatched(t *testing.T) {
	cfg := &Config{Providers: nil}
	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"embed-x","input":"hi"}`))
	rec := httptest.NewRecorder()
	cfg.ServeEmbeddings(nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for an unknown model with no fallback", rec.Code)
	}
}

// The catalog must advertise the endpoint, or a client never discovers it.
func TestPopulateEndpoints_Embeddings(t *testing.T) {
	m := ModelInfo{ID: "embed-text-embedding-3-small"}
	populateEndpoints(&m, ProviderConfig{Type: "embeddings"})
	if len(m.SupportedEndpoints) != 1 || m.SupportedEndpoints[0] != "/v1/embeddings" {
		t.Fatalf("supported_endpoints = %v, want [/v1/embeddings]", m.SupportedEndpoints)
	}
}
