package providers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/whtsky/copilot2api/internal/sse"
	"github.com/whtsky/copilot2api/internal/types"
	"github.com/whtsky/copilot2api/proxy"
)

const (
	// DefaultCodexBaseURL is the OpenAI subscription gateway. OAuth tokens from
	// auth.openai.com are accepted there and rejected by api.openai.com.
	DefaultCodexBaseURL = "https://chatgpt.com/backend-api/codex"
	// defaultCodexOriginator is what the official Codex CLI reports.
	defaultCodexOriginator = "codex_cli_rs"
	// defaultCodexClientVersion is reported in the version header and in the
	// catalog's client_version parameter when the provider does not pin one.
	defaultCodexClientVersion = "0.162.1"

	codexAccountIDHeader  = "chatgpt-account-id"
	codexOriginatorHeader = "originator"
	codexVersionHeader    = "version"
)

// clientVersion is the Codex client version this provider presents upstream.
func (p *ProviderConfig) clientVersion() string {
	if p.ClientVersion != "" {
		return p.ClientVersion
	}
	return defaultCodexClientVersion
}

// codexURL builds an absolute upstream URL for a standard (/v1/...) client path.
func (p *ProviderConfig) codexURL(standardPath string) string {
	return strings.TrimRight(p.BaseURL, "/") + p.upstreamPath(standardPath)
}

// applyCodexHeaders adds the identity headers the subscription gateway requires
// on top of the bearer token. A client that already supplies originator or
// version keeps its own values; the account id is always replaced by the one
// that belongs to the token we send, because a mismatch is rejected.
func (p *ProviderConfig) applyCodexHeaders(req *http.Request) {
	originator := p.Originator
	if originator == "" {
		originator = defaultCodexOriginator
	}
	if req.Header.Get(codexOriginatorHeader) == "" {
		req.Header.Set(codexOriginatorHeader, originator)
	}
	if req.Header.Get(codexVersionHeader) == "" {
		req.Header.Set(codexVersionHeader, p.clientVersion())
	}
	if tp := p.tokenProvider; tp != nil {
		if aip, ok := tp.(AccountIDProvider); ok {
			if id := aip.GetAccountID(); id != "" {
				req.Header.Set(codexAccountIDHeader, id)
			}
		}
	}
}

// doCodexRequest sends body to the gateway, replaying once after a token
// refresh when the upstream answers 401. A token that was revoked or rotated
// looks valid by the clock, so a plain "not expired yet" check cannot catch it.
func (p *ProviderConfig) doCodexRequest(r *http.Request, targetURL string, body []byte) (*http.Response, error) {
	client := p.httpClient()
	if client == nil {
		return nil, fmt.Errorf("provider %s: http client is not initialized", p.ProviderID)
	}

	build := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		copyHeaders(req.Header, r.Header)
		req.Header.Set("Content-Type", "application/json")
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", defaultUserAgent)
		}
		if err := p.setAuthHeader(req); err != nil {
			return nil, err
		}
		return req, nil
	}

	req, err := build()
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}

	refresher, ok := p.tokenProvider.(TokenRefresher)
	if !ok {
		return resp, nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if rerr := refresher.RefreshAccessToken(); rerr != nil {
		slog.Warn("openai-codex: token refresh after 401 failed", "provider", p.ProviderID, "error", rerr)
		return nil, fmt.Errorf("upstream rejected the token and the refresh failed: %w", rerr)
	}
	slog.Info("openai-codex: token refreshed after 401", "provider", p.ProviderID)

	req, err = build()
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

// makeCodexResponsesHandler serves /v1/responses against the subscription
// gateway. The gateway only accepts stream=true, so a client that asked for a
// single JSON body gets the SSE stream read to the end and assembled into the
// same response object the stream would have carried.
func (p *ProviderConfig) makeCodexResponsesHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := loggerFromContext(r.Context())
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxUpstreamBody))
		if err != nil {
			writeError(w, r.URL.Path, http.StatusBadRequest, "failed to read request body")
			return
		}

		var meta struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &meta)

		// The gateway takes streaming requests only and never stores turns, so
		// the upstream body is normalised either way; a non-stream client just
		// gets the stream assembled back into one object below.
		upstreamBody := forceStreamTrue(body)

		resp, err := p.doCodexRequest(r, p.codexURL("/v1/responses"), upstreamBody)
		if err != nil {
			logger.Error("openai-codex upstream failed", "error", err)
			writeError(w, r.URL.Path, http.StatusBadGateway, err.Error())
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode >= 400 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			copyHeaders(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(errBody)
			return
		}

		if meta.Stream {
			copyHeaders(w.Header(), resp.Header)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(resp.StatusCode)
			if err := relayCodexSSE(w, resp.Body); err != nil {
				logger.Debug("openai-codex stream ended with error", "error", err)
			}
			return
		}

		agg := &codexAggregator{}
		if err := drainCodexSSE(resp.Body, agg); err != nil {
			logger.Error("openai-codex stream read failed", "error", err)
			writeError(w, r.URL.Path, http.StatusBadGateway, "upstream stream failed: "+err.Error())
			return
		}
		out, err := agg.result()
		if err != nil {
			logger.Error("openai-codex aggregation failed", "error", err)
			writeError(w, r.URL.Path, http.StatusBadGateway, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
	})
}

// makeCodexImagesHandler forwards an images request to the gateway's own images
// endpoint. Nothing is converted: the body and the JSON answer are already in
// the OpenAI Images shape.
func (p *ProviderConfig) makeCodexImagesHandler(standardPath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := loggerFromContext(r.Context())
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxUpstreamBody))
		if err != nil {
			writeError(w, r.URL.Path, http.StatusBadRequest, "failed to read request body")
			return
		}

		resp, err := p.doCodexRequest(r, p.codexURL(standardPath), body)
		if err != nil {
			logger.Error("openai-codex images upstream failed", "error", err)
			writeError(w, r.URL.Path, http.StatusBadGateway, err.Error())
			return
		}
		defer resp.Body.Close()

		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

// makeCodexChatHandler serves /v1/chat/completions for a subscription provider.
// It exists only when convert_chat_to_responses is on: the gateway has no chat
// endpoint, so the request is converted to a Responses call and the answer is
// converted back — including streaming, translated event by event.
func (p *ProviderConfig) makeCodexChatHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := loggerFromContext(r.Context())
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxUpstreamBody))
		if err != nil {
			writeError(w, r.URL.Path, http.StatusBadRequest, "failed to read request body")
			return
		}

		var chatReq types.OpenAIChatCompletionsRequest
		if err := json.Unmarshal(body, &chatReq); err != nil {
			writeError(w, r.URL.Path, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}

		responsesReq := proxy.ConvertChatToResponsesRequest(chatReq)
		responsesReq.Stream = true // the gateway requires streaming
		upstreamBody, err := json.Marshal(responsesReq)
		if err != nil {
			writeError(w, r.URL.Path, http.StatusInternalServerError, "failed to marshal request")
			return
		}

		resp, err := p.doCodexRequest(r, p.codexURL("/v1/responses"), upstreamBody)
		if err != nil {
			logger.Error("openai-codex chat upstream failed", "error", err)
			writeError(w, r.URL.Path, http.StatusBadGateway, err.Error())
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode >= 400 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			copyHeaders(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(errBody)
			return
		}

		if chatReq.Stream {
			sse.BeginSSE(w)
			w.WriteHeader(http.StatusOK)
			if err := streamResponsesAsChat(w, resp.Body, chatReq.Model); err != nil {
				logger.Debug("openai-codex chat stream ended with error", "error", err)
			}
			return
		}

		agg := &codexAggregator{}
		if err := drainCodexSSE(resp.Body, agg); err != nil {
			logger.Error("openai-codex chat stream read failed", "error", err)
			writeError(w, r.URL.Path, http.StatusBadGateway, "upstream stream failed: "+err.Error())
			return
		}
		raw, err := agg.result()
		if err != nil {
			writeError(w, r.URL.Path, http.StatusBadGateway, err.Error())
			return
		}
		var result types.ResponsesResult
		if err := json.Unmarshal(raw, &result); err != nil {
			writeError(w, r.URL.Path, http.StatusBadGateway, "failed to parse upstream response: "+err.Error())
			return
		}
		chatResp := proxy.ConvertResponsesResultToChatResponse(result, chatReq.Model)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(chatResp)
	})
}

// forceStreamTrue normalises a request body for the subscription gateway: it
// always streams and never stores turns, and it rejects a request that says
// otherwise. Both values are set unconditionally; the rest of the body is left
// exactly as the client sent it.
func forceStreamTrue(body []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var parsed map[string]interface{}
	if err := dec.Decode(&parsed); err != nil {
		return body
	}
	parsed["stream"] = true
	parsed["store"] = false
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(parsed); err != nil {
		return body
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// looksLikeSSE reports whether a body is a server-sent event stream rather than
// a plain JSON document.
func looksLikeSSE(body []byte) bool {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	return bytes.HasPrefix(trimmed, []byte("event:")) || bytes.HasPrefix(trimmed, []byte("data:"))
}

// isTerminalResponsesEvent reports whether a Responses SSE event ends the turn.
func isTerminalResponsesEvent(name string) bool {
	switch name {
	case "response.completed", "response.incomplete", "response.failed":
		return true
	}
	return false
}

// relayCodexSSE forwards every SSE line as it arrives and stops right after the
// terminal event. The gateway can hold the socket open after it, so waiting for
// EOF would hang a finished stream.
func relayCodexSSE(w http.ResponseWriter, body io.Reader) error {
	flusher, _ := w.(http.Flusher)
	reader := bufio.NewReaderSize(body, 64*1024)
	terminal := false
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			if _, werr := io.WriteString(w, line); werr != nil {
				return werr
			}
			if flusher != nil {
				flusher.Flush()
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if data, ok := sseData(trimmed); ok {
				var ev struct {
					Type string `json:"type"`
				}
				if json.Unmarshal([]byte(data), &ev) == nil && isTerminalResponsesEvent(ev.Type) {
					terminal = true
				}
			}
			if terminal && trimmed == "" {
				return nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// codexAggregator rebuilds the final response object from a Responses stream.
// The terminal event carries the whole object; output items are collected as a
// fallback so a stream cut off before it still yields something usable.
type codexAggregator struct {
	base     map[string]interface{}
	items    map[int]map[string]interface{}
	order    []int
	terminal string
}

type codexStreamEvent struct {
	Type        string                 `json:"type"`
	Delta       string                 `json:"delta"`
	Response    json.RawMessage        `json:"response"`
	Item        map[string]interface{} `json:"item"`
	OutputIndex *int                   `json:"output_index"`
}

func (a *codexAggregator) feed(data []byte) {
	var ev codexStreamEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return // keepalives and non-JSON lines carry nothing to keep
	}
	if len(ev.Response) > 0 {
		var obj map[string]interface{}
		if err := json.Unmarshal(ev.Response, &obj); err == nil && obj != nil {
			a.base = obj
		}
	}
	if ev.Type == "response.output_item.done" && ev.Item != nil {
		idx := 0
		if ev.OutputIndex != nil {
			idx = *ev.OutputIndex
		}
		if a.items == nil {
			a.items = make(map[int]map[string]interface{})
		}
		if _, seen := a.items[idx]; !seen {
			a.order = append(a.order, idx)
		}
		a.items[idx] = ev.Item
	}
	if isTerminalResponsesEvent(ev.Type) {
		a.terminal = ev.Type
	}
}

func (a *codexAggregator) result() ([]byte, error) {
	if a.base == nil {
		return nil, fmt.Errorf("upstream stream carried no response object")
	}
	if out, ok := a.base["output"].([]interface{}); !ok || len(out) == 0 {
		if len(a.order) > 0 {
			sort.Ints(a.order)
			items := make([]interface{}, 0, len(a.order))
			for _, idx := range a.order {
				items = append(items, a.items[idx])
			}
			a.base["output"] = items
		}
	}
	if a.terminal == "response.completed" {
		if status, _ := a.base["status"].(string); status == "" || status == "in_progress" {
			a.base["status"] = "completed"
		}
	}
	return json.Marshal(a.base)
}

// drainCodexSSE feeds every event of a Responses stream into agg.
func drainCodexSSE(body io.Reader, agg *codexAggregator) error {
	reader := bufio.NewReaderSize(body, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if data, ok := sseData(strings.TrimRight(line, "\r\n")); ok && data != "" {
			agg.feed([]byte(data))
			if agg.terminal != "" {
				return nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// chatStreamState carries what a Chat Completions stream needs across events.
type chatStreamState struct {
	id       string
	model    string
	created  int64
	roleSent bool
	toolIdx  map[int]int // Responses output_index -> chat tool_call index
	nextTool int
	sawTool  bool
}

func writeChatChunk(w io.Writer, id, model string, created int64, delta map[string]interface{}, finish interface{}, usage interface{}) error {
	chunk := map[string]interface{}{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []interface{}{
			map[string]interface{}{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			},
		},
	}
	if usage != nil {
		chunk["usage"] = usage
	}
	data, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, "data: "+string(data)+"\n\n"); err != nil {
		return err
	}
	return nil
}

// streamResponsesAsChat translates a Responses SSE stream into Chat Completions
// chunks, so a streaming chat client stays incremental instead of waiting for
// the whole answer.
func streamResponsesAsChat(w http.ResponseWriter, body io.Reader, model string) error {
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	state := &chatStreamState{model: model, created: time.Now().Unix(), toolIdx: make(map[int]int)}
	reader := bufio.NewReaderSize(body, 64*1024)

	for {
		line, err := reader.ReadString('\n')
		data, ok := sseData(strings.TrimRight(line, "\r\n"))
		if ok && data != "" {
			var ev codexStreamEvent
			if json.Unmarshal([]byte(data), &ev) == nil {
				if len(ev.Response) > 0 {
					var resp struct {
						ID    string `json:"id"`
						Model string `json:"model"`
					}
					if json.Unmarshal(ev.Response, &resp) == nil {
						if resp.ID != "" && state.id == "" {
							state.id = resp.ID
						}
						if resp.Model != "" && state.model == "" {
							state.model = resp.Model
						}
					}
				}
				if state.id == "" {
					state.id = "chatcmpl-" + state.createdString()
				}

				if !state.roleSent {
					state.roleSent = true
					if err := writeChatChunk(w, state.id, state.model, state.created, map[string]interface{}{"role": "assistant"}, nil, nil); err != nil {
						return err
					}
				}

				switch ev.Type {
				case "response.output_text.delta":
					if ev.Delta != "" {
						if err := writeChatChunk(w, state.id, state.model, state.created, map[string]interface{}{"content": ev.Delta}, nil, nil); err != nil {
							return err
						}
					}
				case "response.output_item.added":
					if ev.Item != nil && ev.Item["type"] == "function_call" {
						idx := 0
						if ev.OutputIndex != nil {
							idx = *ev.OutputIndex
						}
						callID, _ := ev.Item["call_id"].(string)
						name, _ := ev.Item["name"].(string)
						tool := state.nextTool
						state.nextTool++
						state.toolIdx[idx] = tool
						state.sawTool = true
						delta := map[string]interface{}{
							"tool_calls": []interface{}{
								map[string]interface{}{
									"index": tool,
									"id":    callID,
									"type":  "function",
									"function": map[string]interface{}{
										"name":      name,
										"arguments": "",
									},
								},
							},
						}
						if err := writeChatChunk(w, state.id, state.model, state.created, delta, nil, nil); err != nil {
							return err
						}
					}
				case "response.function_call_arguments.delta":
					if ev.Delta != "" {
						idx := 0
						if ev.OutputIndex != nil {
							idx = *ev.OutputIndex
						}
						tool, known := state.toolIdx[idx]
						if !known {
							tool = state.nextTool
							state.nextTool++
							state.toolIdx[idx] = tool
						}
						state.sawTool = true
						delta := map[string]interface{}{
							"tool_calls": []interface{}{
								map[string]interface{}{
									"index": tool,
									"function": map[string]interface{}{
										"arguments": ev.Delta,
									},
								},
							},
						}
						if err := writeChatChunk(w, state.id, state.model, state.created, delta, nil, nil); err != nil {
							return err
						}
					}
				case "response.failed":
					errObj := map[string]interface{}{"error": json.RawMessage(data)}
					payload, _ := json.Marshal(errObj)
					if _, werr := io.WriteString(w, "data: "+string(payload)+"\n\n"); werr != nil {
						return werr
					}
					_, werr := io.WriteString(w, "data: [DONE]\n\n")
					return werr
				}

				if isTerminalResponsesEvent(ev.Type) {
					finish := "stop"
					if state.sawTool {
						finish = "tool_calls"
					}
					var usage interface{}
					if len(ev.Response) > 0 {
						var resp struct {
							Usage map[string]interface{} `json:"usage"`
						}
						if json.Unmarshal(ev.Response, &resp) == nil {
							usage = chatUsage(resp.Usage)
						}
					}
					if err := writeChatChunk(w, state.id, state.model, state.created, map[string]interface{}{}, finish, usage); err != nil {
						return err
					}
					flush()
					_, werr := io.WriteString(w, "data: [DONE]\n\n")
					return werr
				}
			}
			flush()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				flush()
				_, werr := io.WriteString(w, "data: [DONE]\n\n")
				return werr
			}
			return err
		}
	}
}

func (s *chatStreamState) createdString() string {
	return fmt.Sprintf("%d", s.created)
}

// chatUsage maps Responses usage counters onto the Chat Completions ones.
func chatUsage(usage map[string]interface{}) interface{} {
	if usage == nil {
		return nil
	}
	out := map[string]interface{}{}
	if v, ok := usage["input_tokens"]; ok {
		out["prompt_tokens"] = v
	}
	if v, ok := usage["output_tokens"]; ok {
		out["completion_tokens"] = v
	}
	if v, ok := usage["total_tokens"]; ok {
		out["total_tokens"] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// codexCatalogModel is one entry of the subscription gateway's model catalog.
// The shape is the Codex one (`models` array with `slug`), not the OpenAI
// `/v1/models` envelope.
type codexCatalogModel struct {
	Slug                     string   `json:"slug"`
	DisplayName              string   `json:"display_name"`
	Description              string   `json:"description"`
	Visibility               string   `json:"visibility"`
	SupportedInAPI           *bool    `json:"supported_in_api"`
	Priority                 int      `json:"priority"`
	ContextWindow            int      `json:"context_window"`
	MaxContextWindow         int      `json:"max_context_window"`
	MaxOutputTokens          int      `json:"max_output_tokens"`
	InputModalities          []string `json:"input_modalities"`
	SupportedReasoningLevels []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
	ServiceTiers []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"service_tiers"`
}

// toModelInfo converts a catalog entry, dropping models the gateway hides or
// cannot serve through the API.
func (m codexCatalogModel) toModelInfo() (ModelInfo, bool) {
	if m.Slug == "" {
		return ModelInfo{}, false
	}
	if m.Visibility == "hide" || m.Visibility == "none" {
		return ModelInfo{}, false
	}
	if m.SupportedInAPI != nil && !*m.SupportedInAPI {
		return ModelInfo{}, false
	}

	name := m.DisplayName
	if name == "" {
		name = m.Slug
	}

	supports := ModelSupports{
		Streaming:         true,
		ToolCalls:         true,
		ParallelToolCalls: true,
	}
	for _, modality := range m.InputModalities {
		if modality == "image" {
			supports.Vision = true
		}
	}
	for _, level := range m.SupportedReasoningLevels {
		if level.Effort != "" {
			supports.ReasoningEffort = append(supports.ReasoningEffort, level.Effort)
		}
	}

	limits := ModelLimits{MaxOutputTokens: m.MaxOutputTokens}
	// max_context_window is the ceiling the backend accepts; context_window is
	// only the CLI's default working window, so the ceiling is what to publish.
	if m.MaxContextWindow > 0 {
		limits.MaxContextWindowTokens = m.MaxContextWindow
	} else if m.ContextWindow > 0 {
		limits.MaxContextWindowTokens = m.ContextWindow
	}

	return ModelInfo{
		ID:   m.Slug,
		Name: name,
		Capabilities: &ModelCapabilities{
			Type:     "chat",
			Supports: supports,
			Limits:   limits,
		},
	}, true
}
