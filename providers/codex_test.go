package providers

// OpenAI subscription provider (type=openai-codex): OAuth tokens from
// auth.openai.com, requests to the Codex gateway at
// https://chatgpt.com/backend-api/codex, whose endpoints sit at the root of
// base_url. These tests drive a fake gateway, so every wire-level expectation
// (paths, headers, forced streaming, catalog shape) is checked without a token.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeCodexToken is an OAuth stand-in: it can hand out a different token after
// a forced refresh, which is exactly what the 401 replay path needs.
type fakeCodexToken struct {
	mu        sync.Mutex
	token     string
	nextToken string
	accountID string
	refreshes int
	refreshFn func() error
}

func (f *fakeCodexToken) GetAccessToken() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token, nil
}

func (f *fakeCodexToken) GetAccountID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accountID
}

func (f *fakeCodexToken) RefreshAccessToken() error {
	f.mu.Lock()
	if f.refreshFn != nil {
		fn := f.refreshFn
		f.mu.Unlock()
		if err := fn(); err != nil {
			return err
		}
		f.mu.Lock()
	}
	f.refreshes++
	if f.nextToken != "" {
		f.token = f.nextToken
	}
	f.mu.Unlock()
	return nil
}

func (f *fakeCodexToken) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

// codexTestConfig builds an enabled subscription provider pointed at a fake
// gateway, wiring the client the same way LoadConfig does.
func codexTestConfig(t *testing.T, baseURL string, tp TokenProvider) *Config {
	t.Helper()
	p := ProviderConfig{
		ProviderID:  "openai",
		Type:        TypeOpenAICodex,
		Auth:        "oauth",
		Enabled:     true,
		BaseURL:     baseURL,
		ModelPrefix: "openai",
	}
	p.SetTokenProvider(tp)
	if err := p.initHTTPClient(); err != nil {
		t.Fatalf("init http client: %v", err)
	}
	cfg := &Config{Providers: []ProviderConfig{p}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config should be valid: %v", err)
	}
	return cfg
}

const codexCompletedStream = `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"gpt-6-luna","output":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":0,"delta":"Hello"}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-6-luna","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}

`

// The gateway rejects stream=false, so the provider must ask for a stream no
// matter what the client wanted and hand back the assembled response object.
func TestCodexResponsesForcesStreamAndAggregates(t *testing.T) {
	var gotPath, gotStream string
	var gotAuth, gotAccount, gotOriginator, gotVersion string

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAccount = r.Header.Get(CodexAccountIDHeaderForTest)
		gotOriginator = r.Header.Get("originator")
		gotVersion = r.Header.Get("version")
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		gotStream, _ = parsed["stream"].(string)
		if _, ok := parsed["stream"].(bool); ok {
			gotStream = "true"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer gateway.Close()

	tp := &fakeCodexToken{token: "tok-1", accountID: "acct-9"}
	cfg := codexTestConfig(t, gateway.URL, tp)

	body, _ := json.Marshal(map[string]any{"model": "openai-gpt-6-luna", "input": "hi"})
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/responses" {
		t.Errorf("upstream path = %q, want /responses (no /v1)", gotPath)
	}
	if gotStream != "true" {
		t.Errorf("stream sent upstream = %q, want true", gotStream)
	}
	if gotAuth != "Bearer tok-1" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotAccount != "acct-9" {
		t.Errorf("account header = %q, want acct-9", gotAccount)
	}
	if gotOriginator != "codex_cli_rs" {
		t.Errorf("originator = %q, want codex_cli_rs", gotOriginator)
	}
	if gotVersion == "" {
		t.Error("version header must be sent")
	}

	var out struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Output []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, rec.Body.String())
	}
	if out.ID != "resp_1" || out.Status != "completed" {
		t.Errorf("assembled response = %+v", out)
	}
	if len(out.Output) == 0 || len(out.Output[0].Content) == 0 || out.Output[0].Content[0].Text != "Hello" {
		t.Errorf("assembled output lost the text: %+v", out.Output)
	}
}

// A client that did ask for a stream gets the stream, event for event.
func TestCodexResponsesStreamsThrough(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer gateway.Close()

	cfg := codexTestConfig(t, gateway.URL, &fakeCodexToken{token: "tok", accountID: "acct"})
	body, _ := json.Marshal(map[string]any{"model": "openai-gpt-6-luna", "input": "hi", "stream": true})
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want SSE", ct)
	}
	if !strings.Contains(rec.Body.String(), "response.completed") {
		t.Fatal("stream must carry the terminal event")
	}
}

// The catalog is the Codex one: a "models" array with slug/context/modalities,
// and hidden or API-unavailable entries are dropped.
func TestCodexCatalogIsParsed(t *testing.T) {
	var gotPath, gotQuery, gotAccount string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.Query().Get("client_version")
		gotAccount = r.Header.Get(CodexAccountIDHeaderForTest)
		_, _ = io.WriteString(w, `{"models":[
			{"slug":"gpt-6-luna","display_name":"GPT-6 Luna","visibility":"list","supported_in_api":true,
			 "context_window":272000,"max_context_window":872000,
			 "input_modalities":["text","image"],
			 "supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]},
			{"slug":"hidden-model","display_name":"Hidden","visibility":"hide","supported_in_api":true},
			{"slug":"not-in-api","display_name":"No API","visibility":"list","supported_in_api":false}
		]}`)
	}))
	defer gateway.Close()

	cfg := codexTestConfig(t, gateway.URL, &fakeCodexToken{token: "tok", accountID: "acct"})
	models, err := FetchModels(t.Context(), cfg.Providers[0])
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if len(models) != 1 {
		t.Fatalf("expected only the visible API model, got %d: %+v", len(models), models)
	}
	if gotPath != "/models" {
		t.Errorf("catalog path = %q, want /models", gotPath)
	}
	if gotQuery == "" {
		t.Error("catalog request must carry client_version")
	}
	if gotAccount != "acct" {
		t.Errorf("catalog request must carry the account header, got %q", gotAccount)
	}

	m := models[0]
	if m.ID != "gpt-6-luna" || m.Name != "GPT-6 Luna" {
		t.Errorf("model identity = %+v", m)
	}
	if m.Capabilities == nil {
		t.Fatal("capabilities must be filled from the catalog")
	}
	if !m.Capabilities.Supports.Vision {
		t.Error("image modality must map to vision support")
	}
	if got := m.Capabilities.Limits.MaxContextWindowTokens; got != 872000 {
		t.Errorf("context window = %d, want the max_context_window ceiling 872000", got)
	}
	if len(m.Capabilities.Supports.ReasoningEffort) != 2 {
		t.Errorf("reasoning levels = %v", m.Capabilities.Supports.ReasoningEffort)
	}
}

// Images are native on the gateway: the model prefix is stripped and the body
// reaches /images/generations untouched.
func TestCodexImagesPassthrough(t *testing.T) {
	var gotPath, gotModel string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		gotModel, _ = parsed["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"AAA"}]}`)
	}))
	defer gateway.Close()

	cfg := codexTestConfig(t, gateway.URL, &fakeCodexToken{token: "tok", accountID: "acct"})
	body, _ := json.Marshal(map[string]any{"model": "openai-gpt-image-2", "prompt": "a cat"})
	req := httptest.NewRequest("POST", "/v1/images/generations", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeImages(nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/images/generations" {
		t.Errorf("upstream path = %q, want /images/generations", gotPath)
	}
	if gotModel != "gpt-image-2" {
		t.Errorf("upstream model = %q, want the prefix stripped", gotModel)
	}
}

// An images request for a model of any other provider keeps the old answer.
func TestServeImagesIgnoresOtherProviders(t *testing.T) {
	p := ProviderConfig{
		ProviderID: "chatty", Type: "chat", Auth: "api_key", Enabled: true,
		BaseURL: "https://api.example.com", APIKey: "sk", ModelPrefix: "chatty",
	}
	if err := p.initHTTPClient(); err != nil {
		t.Fatalf("init http client: %v", err)
	}
	cfg := &Config{Providers: []ProviderConfig{p}}

	body, _ := json.Marshal(map[string]any{"model": "chatty-gpt", "prompt": "x"})
	req := httptest.NewRequest("POST", "/v1/images/generations", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeImages(nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (endpoint does not exist for that provider)", rec.Code)
	}
}

// A 401 means the token is not accepted; the provider refreshes once and
// replays the request instead of surfacing a dead credential.
func TestCodexRefreshesTokenOn401(t *testing.T) {
	var calls int
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer tok-2" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"detail":"Unauthorized"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer gateway.Close()

	tp := &fakeCodexToken{token: "tok-1", nextToken: "tok-2", accountID: "acct"}
	cfg := codexTestConfig(t, gateway.URL, tp)

	body, _ := json.Marshal(map[string]any{"model": "openai-gpt-6-luna", "input": "hi"})
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after the refresh replay; body = %s", rec.Code, rec.Body.String())
	}
	if tp.refreshCount() != 1 {
		t.Fatalf("refresh count = %d, want exactly 1", tp.refreshCount())
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2 (rejected + replayed)", calls)
	}
}

// A second 401 is not retried a third time: the answer goes back to the client.
func TestCodexSecond401IsReturned(t *testing.T) {
	var calls int
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"detail":"Unauthorized"}`)
	}))
	defer gateway.Close()

	tp := &fakeCodexToken{token: "tok-1", accountID: "acct"}
	cfg := codexTestConfig(t, gateway.URL, tp)

	body, _ := json.Marshal(map[string]any{"model": "openai-gpt-6-luna", "input": "hi"})
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 passthrough", rec.Code)
	}
	if calls != 2 || tp.refreshCount() != 1 {
		t.Fatalf("calls = %d, refreshes = %d; want exactly one replay", calls, tp.refreshCount())
	}
}

// A configured proxy is applied centrally through the provider transport and is
// never replaced by a direct connection.
func TestCodexProxyIsAppliedToTransport(t *testing.T) {
	p := ProviderConfig{
		ProviderID: "openai", Type: TypeOpenAICodex, Auth: "oauth", Enabled: true,
		BaseURL: DefaultCodexBaseURL, ModelPrefix: "openai",
		ProxyHost: "socks5h://127.0.0.1:1080",
	}
	p.SetTokenProvider(&fakeCodexToken{token: "tok", accountID: "acct"})
	if err := p.initHTTPClient(); err != nil {
		t.Fatalf("init http client: %v", err)
	}
	if p.transport == nil || p.transport.Proxy == nil {
		t.Fatal("proxy from proxy_host must be installed on the provider transport")
	}
}

func TestValidate_CodexProvider(t *testing.T) {
	// Defaults base_url and accepts oauth.
	ok := &Config{Providers: []ProviderConfig{
		{ProviderID: "openai", Type: TypeOpenAICodex, ModelPrefix: "openai", Auth: "oauth"},
	}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("codex provider should validate: %v", err)
	}
	if got := ok.Providers[0].BaseURL; got != DefaultCodexBaseURL {
		t.Fatalf("base_url defaulted to %q, want %q", got, DefaultCodexBaseURL)
	}

	// Subscription access is OAuth only.
	apiKey := &Config{Providers: []ProviderConfig{
		{ProviderID: "openai", Type: TypeOpenAICodex, ModelPrefix: "openai", Auth: "api_key", APIKey: "sk"},
	}}
	if err := apiKey.Validate(); err == nil {
		t.Fatal("type=openai-codex with auth=api_key must be rejected")
	}

	// The type owns its path layout, so a custom prefix is a config error.
	prefix := &Config{Providers: []ProviderConfig{
		{ProviderID: "openai", Type: TypeOpenAICodex, ModelPrefix: "openai", Auth: "oauth", APIPrefix: "/v4"},
	}}
	if err := prefix.Validate(); err == nil {
		t.Fatal("api_prefix must be rejected for type=openai-codex")
	}
}

// The chat endpoint is opt-in: it converts the request to Responses, calls the
// gateway and converts the answer back.
func TestCodexChatConversionIsOptIn(t *testing.T) {
	var gotPath string
	var gotExists bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		_, gotExists = parsed["messages"]
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer gateway.Close()

	tp := &fakeCodexToken{token: "tok", accountID: "acct"}
	body, _ := json.Marshal(map[string]any{
		"model":    "openai-gpt-6-luna",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})

	// Off by default: the endpoint is not supported.
	cfg := codexTestConfig(t, gateway.URL, tp)
	req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(body))
	if _, err := cfg.Route(req); err == nil {
		t.Fatal("chat endpoint must not be served unless convert_chat_to_responses is on")
	}

	// Turned on: request converted, answer converted back.
	cfgOn := codexTestConfig(t, gateway.URL, tp)
	cfgOn.Providers[0].ConvertChatToResponses = true
	if err := cfgOn.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	req = httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfgOn.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/responses" {
		t.Errorf("upstream path = %q, want /responses", gotPath)
	}
	if gotExists {
		t.Error("upstream request must be a Responses body, not Chat Completions")
	}

	var chat struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &chat); err != nil {
		t.Fatalf("answer is not a chat completion: %v (%s)", err, rec.Body.String())
	}
	if chat.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", chat.Object)
	}
	if len(chat.Choices) == 0 || chat.Choices[0].Message.Content != "Hello" {
		t.Errorf("converted answer lost the text: %+v", chat)
	}
}

// Messages conversion reuses the existing Anthropic converter and, through
// upstreamPath, reaches the gateway's root-level /responses.
func TestCodexMessagesConversionUsesRootResponsesPath(t *testing.T) {
	var gotPath string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `event: response.completed
data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","model":"gpt-6-luna","output":[{"id":"m","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}

`)
	}))
	defer gateway.Close()

	cfg := codexTestConfig(t, gateway.URL, &fakeCodexToken{token: "tok", accountID: "acct"})
	cfg.Providers[0].ConvertToMessages = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	body, _ := json.Marshal(map[string]any{
		"model":      "openai-gpt-6-luna",
		"max_tokens": 16,
		"messages":   []map[string]any{{"role": "user", "content": "hi"}},
	})
	req := httptest.NewRequest("POST", "/v1/messages", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	cfg.ServeHTTP(rec, req)

	if rec.Code >= 400 {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/responses" {
		t.Errorf("upstream path = %q, want the root-level /responses", gotPath)
	}
}

// CodexAccountIDHeaderForTest mirrors the header name the provider sets; it is
// kept separate so a rename in codex.go shows up as a failing test.
const CodexAccountIDHeaderForTest = "chatgpt-account-id"

// The gateway never stores turns and rejects a request that asks it to, so the
// client's own stream/store values are normalised, not merely defaulted.
func TestCodexNormalisesStreamAndStore(t *testing.T) {
	var gotBody map[string]any
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = nil
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexCompletedStream)
	}))
	defer gateway.Close()

	cfg := codexTestConfig(t, gateway.URL, &fakeCodexToken{token: "tok", accountID: "acct"})
	body, _ := json.Marshal(map[string]any{
		"model":  "openai-gpt-6-luna",
		"input":  "hi",
		"stream": true,
		"store":  true,
	})
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
	cfg.ServeHTTP(httptest.NewRecorder(), req)

	if gotBody["stream"] != true {
		t.Errorf("stream = %v, want true", gotBody["stream"])
	}
	if gotBody["store"] != false {
		t.Errorf("store = %v, want false (the gateway stores nothing)", gotBody["store"])
	}
}
