package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	logxi "github.com/mgutz/logxi/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Stub + fixture
// ---------------------------------------------------------------------------

// recordedSummarizerRequest is one request captured by
// newPrefixSummarizerStub.
type recordedSummarizerRequest struct {
	Path string
	Body []byte
}

// newPrefixSummarizerStub returns a server that answers BOTH summarizer
// dialects — chat completions and the Responses API — with reply, recording
// every request. The replies carry cache telemetry so the plumbing is
// observable: the chat-completions reply reports 30 cached prompt tokens and
// a llama.cpp `timings` object (70 of 100 prompt tokens reused), the
// Responses reply 60 cached input tokens and the same timings object. Any
// other path 404s unrecorded (the model-gate /props probe fails open there).
func newPrefixSummarizerStub(t *testing.T, reply string) (*httptest.Server, func() []recordedSummarizerRequest) {
	t.Helper()
	return newPrefixSummarizerStubWith(t, reply, false)
}

// newPrefixSummarizerStubWith is newPrefixSummarizerStub with a switch: with
// rejectChainHead, any request naming a previous_response_id is refused the
// way a provider refuses a stale head (404, code response_not_found).
func newPrefixSummarizerStubWith(t *testing.T, reply string, rejectChainHead bool) (*httptest.Server, func() []recordedSummarizerRequest) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recordedSummarizerRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isChat := strings.HasSuffix(r.URL.Path, "/chat/completions")
		isResponses := strings.HasSuffix(r.URL.Path, "/responses")
		if !isChat && !isResponses {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body failed", http.StatusInternalServerError)
			return
		}
		mu.Lock()
		reqs = append(reqs, recordedSummarizerRequest{Path: r.URL.Path, Body: body})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if rejectChainHead && strings.Contains(string(body), "\"previous_response_id\"") {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"message": "No response found with id 'resp_head'.",
					"type":    "invalid_request_error",
					"code":    "response_not_found",
				},
			})
			return
		}
		if isResponses {
			resp := makeResponsesAPIResponse("resp_stub", reply)
			resp["status"] = "completed"
			resp["usage"] = map[string]any{
				"input_tokens":         100,
				"output_tokens":        20,
				"total_tokens":         120,
				"input_tokens_details": map[string]any{"cached_tokens": 60},
			}
			resp["timings"] = map[string]any{
				"cache_n":      70,
				"prompt_n":     100,
				"prompt_ms":    12.5,
				"predicted_n":  20,
				"predicted_ms": 310.0,
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "stub-cmpl-prefix",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   "stub-model",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": reply},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens":         100,
				"completion_tokens":     20,
				"total_tokens":          120,
				"prompt_tokens_details": map[string]any{"cached_tokens": 30},
			},
			"timings": map[string]any{
				"cache_n":      70,
				"prompt_n":     100,
				"prompt_ms":    12.5,
				"predicted_n":  20,
				"predicted_ms": 310.0,
			},
		})
	}))
	return server, func() []recordedSummarizerRequest {
		mu.Lock()
		defer mu.Unlock()
		out := make([]recordedSummarizerRequest, len(reqs))
		copy(out, reqs)
		return out
	}
}

// Fixture landmarks (see setupPrefixCompaction for the row layout).
const (
	prefixAnchorMessage = "fourth question" // content of live row 11 — the preserved tail's first row
	prefixArchivedRows  = 10                // live rows 1..10 are the archived range
	prefixTailMessages  = 4                 // live rows 11..14 are the preserved tail
	prefixStubSummary   = "PREFIX_SUMMARY"
)

// prefixFixture is a session one compaction away from being compacted, on a
// llama-type stub service, with a command whose request carries everything
// the prefix-cache summarizer must mirror: MCP tools,
// chat_template_kwargs, extra_body, a reasoning effort and an api_user
// template.
//
// Live history (15 rows): a system row, then five turns. Turn 2 holds a
// multimodal user message (image part) and a tool round-trip; turn 3 holds a
// tool round-trip whose assistant row carries reasoning (replay-eligible).
// The 2/3 cut lands after turn 3, so rows 1..10 are archived and rows 11..14
// (starting with the user message prefixAnchorMessage) are the tail.
type prefixFixture struct {
	sid      int64
	cfg      AIConfig
	live     []ChatMessage // live history as the last regular turn would load it
	requests func() []recordedSummarizerRequest
}

func setupPrefixCompaction(t *testing.T, mutate func(cfg *AIConfig, svc *Service)) *prefixFixture {
	t.Helper()
	return setupPrefixCompactionWith(t, false, mutate)
}

// setupPrefixCompactionWith is setupPrefixCompaction whose stub optionally
// refuses chain heads (see newPrefixSummarizerStubWith).
func setupPrefixCompactionWith(t *testing.T, rejectChainHead bool, mutate func(cfg *AIConfig, svc *Service)) *prefixFixture {
	t.Helper()
	setupTestDB(t)

	// Seed the mcpServers map directly — getMCPTools reads only that
	// in-memory map (no MCP I/O). Mutex-guarded for -race hygiene, per
	// TestCompactSession_ToolTokensDeBiasTailSizing's pattern.
	mcpServersMu.Lock()
	origServers := mcpServers
	mcpServers = map[string]*MCPServer{"img-mcp": {
		Tools: []*mcp.Tool{{Name: "generate_image", Description: "Generate an image"}},
	}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	stub, requests := newPrefixSummarizerStubWith(t, prefixStubSummary, rejectChainHead)
	t.Cleanup(stub.Close)

	svc := Service{Type: "llama", BaseURL: stub.URL + "/v1", Timeout: 5 * time.Second}
	apiUser, err := template.New("api_user").Parse(`{{.Nick}}-s{{.SessionID}}`)
	require.NoError(t, err)
	cfg := AIConfig{
		Service:            "stubsvc",
		Model:              "m",
		Timeout:            5 * time.Second,
		MaxTokens:          256,
		MCPs:               []string{"img-mcp"},
		ChatTemplateKwargs: map[string]any{"thinking": false},
		ExtraBody:          map[string]any{"foo": "bar"},
		ReasoningEffort:    "low",
		apiUserTmpl:        apiUser,
	}
	if mutate != nil {
		mutate(&cfg, &svc)
	}

	prevServices := config.Services
	config.Services = map[string]Service{"stubsvc": svc}
	t.Cleanup(func() { config.Services = prevServices })

	prevCompaction := config.Compaction
	config.Compaction = CompactionConfig{Enabled: true, MinTurns: 3}
	t.Cleanup(func() { config.Compaction = prevCompaction })

	sid := createTestSession(t, "net", "#c", "u1", "cmd", "stubsvc", "m")
	call := func(id string) []ToolCall {
		return []ToolCall{{ID: id, Type: "function", Function: FunctionCall{Name: "generate_image", Arguments: "{}"}}}
	}
	rows := []ChatMessage{
		{Role: RoleSystem, Content: "sys prompt"},
		{Role: RoleUser, Content: "first question"},
		{Role: RoleAssistant, Content: "first answer"},
		{Role: RoleUser, MultiContent: []MessagePart{
			{Type: PartTypeText, Text: "look at this"},
			{Type: PartTypeImageURL, ImageURL: &ImageURL{URL: "data:image/png;base64,AAAA"}},
		}},
		{Role: RoleAssistant, ToolCalls: call("call_1")},
		toolResultMsg("call_1", "image url: https://img.example/1"),
		{Role: RoleAssistant, Content: "second answer"},
		{Role: RoleUser, Content: "third question"},
		{Role: RoleAssistant, ReasoningContent: "thinking hard", ToolCalls: call("call_2")},
		toolResultMsg("call_2", "image url: https://img.example/2"),
		{Role: RoleAssistant, Content: "third answer"},
		{Role: RoleUser, Content: prefixAnchorMessage},
		{Role: RoleAssistant, Content: "fourth answer"},
		{Role: RoleUser, Content: "fifth question"},
		{Role: RoleAssistant, Content: "fifth answer"},
	}
	for _, m := range rows {
		require.NoError(t, sessionMgr.AddMessage(sid, m))
	}
	live, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	require.Len(t, live, 15)
	// Fixture sanity: the tail the compaction cut will preserve starts on
	// row 11 (buildTurns + the 2/3 rule land it there).
	cut := pickCompactionCutTurn(live, buildTurns(live))
	require.Equal(t, 11, buildTurns(live)[cut].end, "fixture cut moved — update the landmarks")

	return &prefixFixture{sid: sid, cfg: cfg, live: live, requests: requests}
}

func (f *prefixFixture) compact(t *testing.T) *CompactionResult {
	t.Helper()
	res, err := sessionMgr.CompactSession(context.Background(), CompactSessionInputs{
		SessionID: f.sid, Network: Network{Name: "net"}, Channel: "#c", UserNick: "u1", Trigger: "manual",
	}, f.cfg)
	require.NoError(t, err)
	return res
}

// singleRawRequest returns the one summarizer request the stub recorded.
func (f *prefixFixture) singleRawRequest(t *testing.T) []byte {
	t.Helper()
	reqs := f.requests()
	require.Len(t, reqs, 1, "exactly one summarizer request expected")
	return reqs[0].Body
}

func (f *prefixFixture) singleRequest(t *testing.T) map[string]any {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(f.singleRawRequest(t), &body))
	return body
}

// wireArrays splits a request body into its raw JSON element arrays — the
// comparison unit for prefix identity: two serializations are identical iff
// every element's bytes are.
type wireArrays struct {
	Messages []json.RawMessage `json:"messages"`
	Tools    []json.RawMessage `json:"tools"`
	Input    []json.RawMessage `json:"input"`
}

func decodeWireArrays(t *testing.T, raw []byte) wireArrays {
	t.Helper()
	var w wireArrays
	require.NoError(t, json.Unmarshal(raw, &w))
	return w
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

type wireMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func decodeWireMessage(t *testing.T, raw json.RawMessage) wireMessage {
	t.Helper()
	var m wireMessage
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func requirePrefixInstruction(t *testing.T, content, anchor string, tailCount int) {
	t.Helper()
	assert.True(t, strings.HasPrefix(content, prefixSummarizerMarker),
		"instruction must open with the automated-request marker; got %q", content)
	assert.Contains(t, content, fmt.Sprintf(`begins "%s"`, anchor), "boundary anchor")
	assert.Contains(t, content, fmt.Sprintf("the last %d message", tailCount), "tail message count")
	assert.Contains(t, content, defaultCompactionPrompt, "the compaction prompt rides embedded")
}

func kvMap(kv []interface{}) map[string]interface{} {
	m := make(map[string]interface{}, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		m[fmt.Sprint(kv[i])] = kv[i+1]
	}
	return m
}

func withCompactionConfig(t *testing.T, services map[string]Service, ccfg CompactionConfig) {
	t.Helper()
	prevServices, prevCompaction := config.Services, config.Compaction
	config.Services, config.Compaction = services, ccfg
	t.Cleanup(func() { config.Services, config.Compaction = prevServices, prevCompaction })
}

// ---------------------------------------------------------------------------
// Instruction text
// ---------------------------------------------------------------------------

func TestPrefixSummarizerInstruction(t *testing.T) {
	user := func(content string) ChatMessage { return ChatMessage{Role: RoleUser, Content: content} }
	assistant := ChatMessage{Role: RoleAssistant, Content: "sure"}

	t.Run("quotes the tail head and counts the tail", func(t *testing.T) {
		got := prefixSummarizerInstruction("PROMPT_BODY", []ChatMessage{
			user("can you also   add\n  a test?"), assistant,
		})
		assert.True(t, strings.HasPrefix(got, prefixSummarizerMarker), "marker first; got %q", got)
		assert.Contains(t, got, `begins "can you also add a test?"`, "anchor is whitespace-collapsed")
		assert.Contains(t, got, "the last 2 messages", "tail count")
		assert.Contains(t, got, "starting with that user message")
		assert.Contains(t, got, "images in this conversation are visible to you",
			"the images ride along in this shape — the default prompt's 'images are removed' line must not stand uncorrected; "+
				"worded for both shapes (a chained request holds them server-side, not in its body)")
		assert.True(t, strings.HasSuffix(got, "PROMPT_BODY"), "prompt embedded verbatim at the end; got %q", got)
	})

	t.Run("singular count", func(t *testing.T) {
		got := prefixSummarizerInstruction("P", []ChatMessage{user("go on")})
		assert.Contains(t, got, "the last 1 message")
	})

	t.Run("long tail head is truncated", func(t *testing.T) {
		long := strings.Repeat("x", prefixAnchorRunes+50)
		got := prefixSummarizerInstruction("P", []ChatMessage{user(long)})
		assert.Contains(t, got, strings.Repeat("x", prefixAnchorRunes)+"…")
		assert.NotContains(t, got, strings.Repeat("x", prefixAnchorRunes+1))
	})

	t.Run("textless tail head drops the quote and keeps the count", func(t *testing.T) {
		imageOnly := ChatMessage{Role: RoleUser, MultiContent: []MessagePart{
			{Type: PartTypeImageURL, ImageURL: &ImageURL{URL: "data:image/png;base64,AAAA"}},
		}}
		got := prefixSummarizerInstruction("P", []ChatMessage{imageOnly, assistant, user("thanks")})
		assert.NotContains(t, got, `begins "`)
		assert.Contains(t, got, "the last 3 messages")
		assert.True(t, strings.HasSuffix(got, "P"), "prompt still embedded")
	})

	t.Run("multimodal tail head anchors on its text part", func(t *testing.T) {
		head := ChatMessage{Role: RoleUser, MultiContent: []MessagePart{
			{Type: PartTypeText, Text: "what is in this picture"},
			{Type: PartTypeImageURL, ImageURL: &ImageURL{URL: "data:image/png;base64,AAAA"}},
		}}
		got := prefixSummarizerInstruction("P", []ChatMessage{head})
		assert.Contains(t, got, `begins "what is in this picture"`)
	})

	t.Run("empty tail returns the prompt unchanged", func(t *testing.T) {
		assert.Equal(t, "P", prefixSummarizerInstruction("P", nil))
	})
}

// ---------------------------------------------------------------------------
// Knob cascade
// ---------------------------------------------------------------------------

func TestPrefixCacheEnabled(t *testing.T) {
	tests := []struct {
		name string
		cmd  *bool
		svc  *bool
		root bool
		want bool
	}{
		{name: "all unset falls to root false", want: false},
		{name: "all unset falls to root true", root: true, want: true},
		{name: "service true", svc: boolPtr(true), want: true},
		{name: "service false overrides root true", svc: boolPtr(false), root: true, want: false},
		{name: "command true overrides service false", cmd: boolPtr(true), svc: boolPtr(false), want: true},
		{name: "command false overrides service and root true", cmd: boolPtr(false), svc: boolPtr(true), root: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withCompactionConfig(t, map[string]Service{"svc": {PrefixCache: tt.svc}}, CompactionConfig{PrefixCache: tt.root})
			assert.Equal(t, tt.want, prefixCacheEnabled(AIConfig{Service: "svc", PrefixCache: tt.cmd}))
		})
	}

	t.Run("unknown service falls to root", func(t *testing.T) {
		withCompactionConfig(t, map[string]Service{}, CompactionConfig{PrefixCache: true})
		assert.True(t, prefixCacheEnabled(AIConfig{Service: "gone"}), "unknown service")
		assert.True(t, prefixCacheEnabled(AIConfig{Service: "gone", PrefixCache: boolPtr(true)}), "command still wins")
	})
}

// TestLoadConfigDirPrefixCache loads the knob from all three files and pins
// the cascade end to end: command > service > [compaction].
func TestLoadConfigDirPrefixCache(t *testing.T) {
	dir := createTestConfigDir(t, `
[compaction]
enabled = true
prefix_cache = true
`, map[string]string{
		"services.toml": `
[plain]
baseurl = "http://localhost:1"
[on]
baseurl = "http://localhost:2"
prefix_cache = true
[off]
baseurl = "http://localhost:3"
prefix_cache = false
`,
		"chats.toml": `
[c_root]
service = "plain"
model = "m"
[c_svc_on]
service = "on"
model = "m"
[c_svc_off]
service = "off"
model = "m"
[c_over_on]
service = "off"
model = "m"
prefix_cache = true
[c_over_off]
service = "on"
model = "m"
prefix_cache = false
`,
	})

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.True(t, cfg.Compaction.PrefixCache, "[compaction] prefix_cache")
	assert.Nil(t, cfg.Services["plain"].PrefixCache, "unset service stays nil")
	require.NotNil(t, cfg.Services["off"].PrefixCache)
	assert.False(t, *cfg.Services["off"].PrefixCache)

	withCompactionConfig(t, cfg.Services, cfg.Compaction)
	chats := cfg.Commands.Chats
	expect := map[string]bool{
		"c_root":     true,  // root default
		"c_svc_on":   true,  // service true
		"c_svc_off":  false, // service false
		"c_over_on":  true,  // command true beats service false
		"c_over_off": false, // command false beats service true and root true
	}
	for name, want := range expect {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want, prefixCacheEnabled(chats[name]))
		})
	}
}

// ---------------------------------------------------------------------------
// Shared request-construction helpers
// ---------------------------------------------------------------------------

func TestChatExtraBody(t *testing.T) {
	cfg := AIConfig{
		ExtraBody:          map[string]any{"provider": map[string]any{"only": []any{"groq"}}},
		ChatTemplateKwargs: map[string]any{"enable_thinking": false},
	}
	t.Run("config extras, no llama timing flag", func(t *testing.T) {
		assert.Equal(t, map[string]any{
			"provider":             map[string]any{"only": []any{"groq"}},
			"chat_template_kwargs": map[string]any{"enable_thinking": false},
		}, chatExtraBody(cfg, Service{}))
	})
	t.Run("llama service adds timings_per_token", func(t *testing.T) {
		got := chatExtraBody(cfg, Service{Type: "llama"})
		assert.Equal(t, true, got["timings_per_token"])
		assert.Equal(t, map[string]any{"enable_thinking": false}, got["chat_template_kwargs"])
		assert.Equal(t, map[string]any{"only": []any{"groq"}}, got["provider"])
		assert.Len(t, got, 3)
	})
	t.Run("no kwargs, no extras", func(t *testing.T) {
		assert.Equal(t, map[string]any{}, chatExtraBody(AIConfig{}, Service{}))
		assert.Equal(t, map[string]any{"timings_per_token": true}, chatExtraBody(AIConfig{}, Service{Type: "llama"}))
	})
}

func TestAPIIdentityFor(t *testing.T) {
	tests := []struct {
		name         string
		baseURL      string
		responsesAPI bool
		want         apiIdentity
	}{
		{name: "openai chat completions", baseURL: "https://api.openai.com/v1", want: apiIdentity{SafetyID: "id-v", CacheKey: "id-v"}},
		{name: "openai responses", baseURL: "https://api.openai.com/v1", responsesAPI: true, want: apiIdentity{SafetyID: "id-v", CacheKey: "id-v"}},
		{name: "xai chat completions", baseURL: "https://api.x.ai/v1", want: apiIdentity{SafetyID: "id-v"}},
		{name: "xai responses", baseURL: "https://api.x.ai/v1", responsesAPI: true, want: apiIdentity{SafetyID: "id-v", CacheKey: "id-v"}},
		{name: "openrouter chat completions", baseURL: "https://openrouter.ai/api/v1", want: apiIdentity{User: "id-v"}},
		{name: "openrouter responses", baseURL: "https://openrouter.ai/api/v1", responsesAPI: true, want: apiIdentity{SafetyID: "id-v"}},
		{name: "unknown provider", baseURL: "http://127.0.0.1:8080/v1", want: apiIdentity{User: "id-v"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, apiIdentityFor(tt.baseURL, tt.responsesAPI, "id-v"))
		})
	}
	t.Run("empty rendering sends nothing", func(t *testing.T) {
		assert.Equal(t, apiIdentity{}, apiIdentityFor("https://api.openai.com/v1", true, ""))
	})
}

func TestRenderAPIUserFor(t *testing.T) {
	tmpl, err := template.New("api_user").Parse(`{{.Nick}}@{{.Channel}}/{{.Network}}/s{{.SessionID}}`)
	require.NoError(t, err)

	got := renderAPIUserFor(AIConfig{apiUserTmpl: tmpl}, Network{Name: "testnet"}, "#chan", "alice", 42, logxi.New("test"))
	assert.Equal(t, "alice@#chan/testnet/s42", got)

	t.Run("no template", func(t *testing.T) {
		assert.Empty(t, renderAPIUserFor(AIConfig{}, Network{Name: "n"}, "#c", "a", 1, logxi.New("test")))
	})
}

// TestSummarizerExtraHeaders pins parity with chatRunner.syncConvID, which
// sends the conversation header to EVERY provider when the session has a
// conv id: the prefix request must carry what a regular turn carries.
func TestSummarizerExtraHeaders(t *testing.T) {
	assert.Equal(t, map[string]string{"x-grok-conv-id": "c1"}, summarizerExtraHeaders("c1"), "a conv id rides every provider")
	assert.Nil(t, summarizerExtraHeaders(""), "no conv id, no header")
}

// ---------------------------------------------------------------------------
// Log fields
// ---------------------------------------------------------------------------

func TestSummarizerLogKV(t *testing.T) {
	t.Run("prefix with cache telemetry", func(t *testing.T) {
		m := kvMap(summarizerLogKV(summarizerRequestPrefix, &summarizerReply{
			Usage:   &Usage{PromptTokensDetails: &PromptTokensDetails{CachedTokens: 60}},
			Timings: &Timings{CacheN: 70, PromptN: 100, PromptMs: 12.5, PredictedMs: 310},
		}))
		assert.Equal(t, "prefix", m["summarizer_request"])
		assert.Equal(t, int64(60), m["cached_tokens"])
		assert.Equal(t, 70, m["prompt_cache_n"])
		assert.Equal(t, 100, m["prompt_n"])
		assert.Equal(t, 12.5, m["prompt_ms"])
		assert.Equal(t, 310.0, m["predicted_ms"])
	})

	t.Run("flattened without telemetry", func(t *testing.T) {
		m := kvMap(summarizerLogKV(summarizerRequestFlattened, nil))
		assert.Equal(t, "flattened", m["summarizer_request"])
		assert.Equal(t, int64(0), m["cached_tokens"])
		assert.NotContains(t, m, "prompt_n")
	})
}

// ---------------------------------------------------------------------------
// Summarizer call: cache telemetry on the reply
// ---------------------------------------------------------------------------

// TestCallSummarizerReplyCarriesCacheTelemetry pins that both dialects
// surface what the provider said about the cache — the numbers the
// completion log prints so a cache hit is observable.
func TestCallSummarizerReplyCarriesCacheTelemetry(t *testing.T) {
	stub, requests := newPrefixSummarizerStub(t, prefixStubSummary)
	t.Cleanup(stub.Close)
	withCompactionConfig(t, map[string]Service{"stubsvc": {Type: "llama", BaseURL: stub.URL + "/v1"}},
		CompactionConfig{})

	t.Run("chat completions", func(t *testing.T) {
		reply, err := callSummarizer(context.Background(),
			AIConfig{Service: "stubsvc", Model: "m", Timeout: 5 * time.Second},
			"sys", []ChatMessage{{Role: RoleUser, Content: "x"}}, 1, 100, flattenedUserPrompt{})
		require.NoError(t, err)
		assert.Equal(t, prefixStubSummary, reply.Text)
		require.NotNil(t, reply.Usage)
		require.NotNil(t, reply.Usage.PromptTokensDetails)
		assert.Equal(t, int64(30), reply.Usage.PromptTokensDetails.CachedTokens)
		require.NotNil(t, reply.Timings, "llama timings")
		assert.Equal(t, 70, reply.Timings.CacheN)
		assert.Equal(t, 100, reply.Timings.PromptN)
	})

	t.Run("responses", func(t *testing.T) {
		reply, err := callSummarizerPrefix(context.Background(),
			AIConfig{Service: "stubsvc", Model: "m", Timeout: 5 * time.Second, ResponsesAPI: true},
			prefixSummarizerInput{
				Chain:  []ChatMessage{{Role: RoleUser, Content: "x"}},
				Prompt: "sys",
			}, 1, 100)
		require.NoError(t, err)
		assert.Equal(t, prefixStubSummary, reply.Text)
		require.NotNil(t, reply.Usage)
		require.NotNil(t, reply.Usage.PromptTokensDetails)
		assert.Equal(t, int64(60), reply.Usage.PromptTokensDetails.CachedTokens)
		require.NotNil(t, reply.Timings, "timings are read on the Responses dialect too")
		assert.Equal(t, 70, reply.Timings.CacheN)
	})

	reqs := requests()
	require.Len(t, reqs, 2)
	assert.True(t, strings.HasSuffix(reqs[0].Path, "/chat/completions"), reqs[0].Path)
	assert.True(t, strings.HasSuffix(reqs[1].Path, "/responses"), reqs[1].Path)
}

// ---------------------------------------------------------------------------
// Request shape through CompactSession
// ---------------------------------------------------------------------------

// TestCompactSession_PrefixCacheChatCompletionsRequest is the core pin: with
// prefix_cache on, the summarizer request is the session's own request plus
// one user message. Every message and tool of a regular turn's
// serialization must be byte-identical (that is what lets llama.cpp reuse
// its KV and providers bill cached rates), followed by the instruction.
func TestCompactSession_PrefixCacheChatCompletionsRequest(t *testing.T) {
	f := setupPrefixCompaction(t, func(cfg *AIConfig, _ *Service) { cfg.PrefixCache = boolPtr(true) })

	res := f.compact(t)

	// The compaction itself is unaffected: rows 1..10 archived, summary
	// stored, tail carried over.
	assert.Equal(t, prefixArchivedRows, res.ArchivedCount)
	live, err := loadDBSessionMessages(f.sid)
	require.NoError(t, err)
	require.Len(t, live, 2+prefixTailMessages, "fresh system + summary + tail copies")
	assert.Contains(t, live[1].Content, prefixStubSummary)

	raw := f.singleRawRequest(t)

	// Prefix identity against a request built the regular way.
	regular := decodeWireArrays(t, mustMarshalJSON(t,
		buildChatCompletionParams(f.cfg, f.live, toolDefsForConfig(f.cfg), apiIdentity{})))
	got := decodeWireArrays(t, raw)
	require.Len(t, got.Messages, len(f.live)+1, "entire live history + the instruction")
	assert.Equal(t, regular.Messages, got.Messages[:len(got.Messages)-1],
		"messages before the instruction must be byte-identical to a regular turn's serialization")
	assert.Equal(t, regular.Tools, got.Tools, "the session's tool definitions ride along, in order")
	assert.NotEmpty(t, got.Tools)
	assert.Contains(t, string(got.Messages[3]), "image_url", "archived images are not stripped")

	// The final user message is the instruction, anchored on the tail head.
	last := decodeWireMessage(t, got.Messages[len(got.Messages)-1])
	assert.Equal(t, RoleUser, last.Role)
	requirePrefixInstruction(t, last.Content, prefixAnchorMessage, prefixTailMessages)

	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, "none", body["tool_choice"], "tools are advertised but cannot be called")
	assert.Equal(t, "low", body["reasoning_effort"], "the command's reasoning effort is inherited")
	assert.Equal(t, float64(256), body["max_tokens"], "token cap unchanged")
	assert.Equal(t, map[string]any{"thinking": false}, body["chat_template_kwargs"], "template kwargs ride along")
	assert.Equal(t, "bar", body["foo"], "extra_body rides along")
	assert.Equal(t, true, body["timings_per_token"], "llama timing flag rides along")
	assert.Equal(t, fmt.Sprintf("u1-s%d", f.sid), body["user"], "api_user identity rides along")
	assert.NotContains(t, body, "stream", "non-streaming")
}

// TestCompactSession_PrefixCacheResponsesRequest pins the Responses-API
// dialect: a usable chain head makes the request delta-only (the
// instruction, plus any rows stored after the last assistant reply);
// otherwise the full history is sent — always ending in the instruction and
// never both at once.
func TestCompactSession_PrefixCacheResponsesRequest(t *testing.T) {
	// model builds a non-nil response_model for the seed (nil = the NULL
	// of a legacy row).
	model := func(s string) *string { return &s }
	type seed struct {
		chainEnabled  bool
		responseID    string
		responseModel *string
		trailing      string
	}
	run := func(t *testing.T, s seed) (raw []byte, body map[string]any, f *prefixFixture) {
		f = setupPrefixCompaction(t, func(cfg *AIConfig, _ *Service) {
			cfg.PrefixCache = boolPtr(true)
			cfg.ResponsesAPI = true
			cfg.PreviousResponseID = s.chainEnabled
		})
		if s.trailing != "" {
			require.NoError(t, sessionMgr.AddMessage(f.sid, ChatMessage{Role: RoleUser, Content: s.trailing}))
			f.live, _ = sessionMgr.GetMessages(f.sid)
		}
		if s.responseID != "" {
			require.NoError(t, theDB.Model(&Session{}).Where("id = ?", f.sid).
				Updates(map[string]interface{}{"response_id": s.responseID, "response_model": s.responseModel}).Error)
		}
		f.compact(t)
		raw = f.singleRawRequest(t)
		require.NoError(t, json.Unmarshal(raw, &body))
		return raw, body, f
	}

	regularTools := func(t *testing.T, f *prefixFixture) []json.RawMessage {
		t.Helper()
		var tools []json.RawMessage
		require.NoError(t, json.Unmarshal(mustMarshalJSON(t, toolsToResponseToolParams(toolDefsForConfig(f.cfg))), &tools))
		return tools
	}

	requireDeltaOnly := func(t *testing.T, f *prefixFixture, raw []byte, body map[string]any, head string, trailing string, tailCount int) {
		t.Helper()
		assert.Equal(t, head, body["previous_response_id"])
		w := decodeWireArrays(t, raw)
		want := 1
		if trailing != "" {
			want = 2
			assert.Equal(t, wireMessage{Role: RoleUser, Content: trailing}, decodeWireMessage(t, w.Input[0]),
				"rows stored after the chain head are sent before the instruction")
		}
		require.Len(t, w.Input, want, "delta-only input")
		requirePrefixInstruction(t, decodeWireMessage(t, w.Input[want-1]).Content, prefixAnchorMessage, tailCount)
		assert.Equal(t, regularTools(t, f), w.Tools)
	}
	requireFullInput := func(t *testing.T, f *prefixFixture, raw []byte, body map[string]any) {
		t.Helper()
		assert.NotContains(t, body, "previous_response_id")
		regular := decodeWireArrays(t, mustMarshalJSON(t, buildResponseParams(f.cfg,
			messagesToResponseInputItems(f.live, reasoningReplay(f.cfg), reasoningReplayFormat(f.cfg)),
			toolsToResponseToolParams(toolDefsForConfig(f.cfg)), "", apiIdentity{})))
		w := decodeWireArrays(t, raw)
		require.Len(t, w.Input, len(regular.Input)+1)
		assert.Equal(t, regular.Input, w.Input[:len(w.Input)-1],
			"input before the instruction must be byte-identical to a regular full-history turn")
		requirePrefixInstruction(t, decodeWireMessage(t, w.Input[len(w.Input)-1]).Content, prefixAnchorMessage, prefixTailMessages)
		assert.Equal(t, regularTools(t, f), w.Tools)
	}

	t.Run("chain head sends only the instruction", func(t *testing.T) {
		raw, body, f := run(t, seed{chainEnabled: true, responseID: "resp_head", responseModel: model("m")})
		requireDeltaOnly(t, f, raw, body, "resp_head", "", prefixTailMessages)
		assert.Equal(t, "none", body["tool_choice"], "tools are advertised but cannot be called")
		assert.Equal(t, map[string]any{"effort": "low"}, body["reasoning"], "the command's reasoning effort is inherited")
		assert.Equal(t, float64(256), body["max_output_tokens"], "token cap unchanged")
		assert.Equal(t, fmt.Sprintf("u1-s%d", f.sid), body["user"], "api_user identity rides along")
		assert.Equal(t, "m", body["model"])
		assert.NotContains(t, body, "instructions")
		assert.NotContains(t, body, "stream", "non-streaming")
	})

	t.Run("chain head plus rows stored after the last assistant reply", func(t *testing.T) {
		raw, body, f := run(t, seed{chainEnabled: true, responseID: "resp_head", responseModel: model("m"), trailing: "queued note"})
		requireDeltaOnly(t, f, raw, body, "resp_head", "queued note", prefixTailMessages+1)
	})

	t.Run("legacy chain head without a recorded model still chains", func(t *testing.T) {
		raw, body, f := run(t, seed{chainEnabled: true, responseID: "resp_legacy"})
		requireDeltaOnly(t, f, raw, body, "resp_legacy", "", prefixTailMessages)
	})

	t.Run("chaining disabled sends full history", func(t *testing.T) {
		raw, body, f := run(t, seed{responseID: "resp_head", responseModel: model("m")})
		requireFullInput(t, f, raw, body)
		assert.Equal(t, "none", body["tool_choice"])
	})

	t.Run("model change sends full history", func(t *testing.T) {
		raw, body, f := run(t, seed{chainEnabled: true, responseID: "resp_head", responseModel: model("other-model")})
		requireFullInput(t, f, raw, body)
	})

	t.Run("no chain head sends full history", func(t *testing.T) {
		raw, body, f := run(t, seed{chainEnabled: true})
		requireFullInput(t, f, raw, body)
	})
}

// TestCompactSession_PrefixCacheRootDefault pins the root knob end to end:
// [compaction] prefix_cache turns the mode on for commands and services that
// do not say, and a service-level false opts back out.
func TestCompactSession_PrefixCacheRootDefault(t *testing.T) {
	isPrefix := func(t *testing.T, f *prefixFixture) bool {
		t.Helper()
		f.compact(t)
		w := decodeWireArrays(t, f.singleRawRequest(t))
		return len(w.Tools) > 0
	}

	t.Run("root default enables it", func(t *testing.T) {
		f := setupPrefixCompaction(t, nil)
		config.Compaction.PrefixCache = true
		assert.True(t, isPrefix(t, f), "tools on the wire mean the prefix request")
	})

	t.Run("service false opts out of a true root", func(t *testing.T) {
		f := setupPrefixCompaction(t, func(_ *AIConfig, svc *Service) { svc.PrefixCache = boolPtr(false) })
		config.Compaction.PrefixCache = true
		assert.False(t, isPrefix(t, f), "no tools on the wire mean the flattened request")
	})
}

// TestCompactSession_FlattenedWhenPrefixCacheOff pins the other half of the
// knob: unset everywhere, the summarizer request is exactly today's — a
// neutral two-message transcript with none of the session's request extras.
func TestCompactSession_FlattenedWhenPrefixCacheOff(t *testing.T) {
	f := setupPrefixCompaction(t, nil)

	res := f.compact(t)
	assert.Equal(t, prefixArchivedRows, res.ArchivedCount)

	raw := f.singleRawRequest(t)
	w := decodeWireArrays(t, raw)
	require.Len(t, w.Messages, 2, "summarizer prompt + flattened transcript")
	assert.Equal(t, RoleSystem, decodeWireMessage(t, w.Messages[0]).Role)
	transcript := decodeWireMessage(t, w.Messages[1])
	assert.Equal(t, RoleUser, transcript.Role)
	assert.True(t, strings.HasPrefix(transcript.Content, "Conversation transcript to summarize:"), transcript.Content[:60])
	assert.Contains(t, transcript.Content, "[image]", "images are stripped in the flattened transcript")

	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, float64(256), body["max_tokens"], "token cap unchanged")
	for _, key := range []string{"tools", "tool_choice", "chat_template_kwargs", "foo", "timings_per_token", "user", "reasoning_effort", "stream"} {
		assert.NotContains(t, body, key)
	}
}

// ---------------------------------------------------------------------------
// Review findings
// ---------------------------------------------------------------------------

// TestCompactSession_PrefixCacheChatCompletionsIgnoresStoredChainHead is the
// regression pin for a data-loss bug the first review caught: a
// chat-completions command can carry a stored response id (left over from an
// earlier responses_api period) with previous_response_id still true. A
// chain head exists only on the Responses API — the chat request must carry
// the full history regardless, or the model is handed the instruction alone
// and the compaction "succeeds" with a summary of nothing.
func TestCompactSession_PrefixCacheChatCompletionsIgnoresStoredChainHead(t *testing.T) {
	f := setupPrefixCompaction(t, func(cfg *AIConfig, _ *Service) {
		cfg.PrefixCache = boolPtr(true)
		cfg.PreviousResponseID = true // responses_api stays false
	})
	respHead := "resp_head"
	require.NoError(t, sessionMgr.UpdateResponseID(f.sid, &respHead, "m"))

	f.compact(t)

	raw := f.singleRawRequest(t)
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.NotContains(t, body, "previous_response_id")

	regular := decodeWireArrays(t, mustMarshalJSON(t,
		buildChatCompletionParams(f.cfg, f.live, toolDefsForConfig(f.cfg), apiIdentity{})))
	got := decodeWireArrays(t, raw)
	require.Len(t, got.Messages, len(f.live)+1, "the full history — a stored chain head must never truncate a chat request")
	assert.Equal(t, regular.Messages, got.Messages[:len(got.Messages)-1])
}

// TestSummarizerSendChatCompletionsNeverTruncates pins send's own contract
// at the function that documents it: the from/prevID delta applies to the
// Responses API only; a Chat Completions request always carries every
// message, whatever its caller passed.
func TestSummarizerSendChatCompletionsNeverTruncates(t *testing.T) {
	stub, requests := newPrefixSummarizerStub(t, prefixStubSummary)
	t.Cleanup(stub.Close)

	svc := Service{BaseURL: stub.URL + "/v1"}
	c, err := newSummarizerClient(context.Background(), AIConfig{Service: "stubsvc", Model: "m"}, svc, 1, nil, nil)
	require.NoError(t, err)
	defer c.close()

	msgs := []ChatMessage{
		{Role: RoleSystem, Content: "s"},
		{Role: RoleUser, Content: "u"},
		{Role: RoleAssistant, Content: "a"},
		{Role: RoleUser, Content: "instruction"},
	}
	_, err = c.send(context.Background(),
		AIConfig{Service: "stubsvc", Model: "m", Timeout: 5 * time.Second}, msgs, 3, "resp_head", nil, apiIdentity{})
	require.NoError(t, err)

	reqs := requests()
	require.Len(t, reqs, 1)
	assert.Len(t, decodeWireArrays(t, reqs[0].Body).Messages, len(msgs))
}

// TestCompactSession_PrefixCacheResponsesRetriesWithoutExpiredChainHead: a
// rejected chain head must not fail the compaction. The request is resent
// ONCE as the full history with no id — the input shape and
// previous_response_id are one decision, the same rule the turn loops follow
// (shouldRetryWithoutResponseID). Without it, a manual ^compact on a session
// whose head expired (or whose service moved to a proxy without chaining)
// would fail outright.
func TestCompactSession_PrefixCacheResponsesRetriesWithoutExpiredChainHead(t *testing.T) {
	f := setupPrefixCompactionWith(t, true, func(cfg *AIConfig, _ *Service) {
		cfg.PrefixCache = boolPtr(true)
		cfg.ResponsesAPI = true
		cfg.PreviousResponseID = true
	})
	respHead := "resp_head"
	require.NoError(t, sessionMgr.UpdateResponseID(f.sid, &respHead, "m"))

	res := f.compact(t)
	assert.Equal(t, prefixArchivedRows, res.ArchivedCount)

	reqs := f.requests()
	require.Len(t, reqs, 2, "one rejected delta request, one full-history retry")

	var first, second map[string]any
	require.NoError(t, json.Unmarshal(reqs[0].Body, &first))
	require.NoError(t, json.Unmarshal(reqs[1].Body, &second))
	assert.Equal(t, "resp_head", first["previous_response_id"], "the first attempt chains")
	assert.NotContains(t, second, "previous_response_id", "the retry drops the head AND the delta shape together")

	regular := decodeWireArrays(t, mustMarshalJSON(t, buildResponseParams(f.cfg,
		messagesToResponseInputItems(f.live, reasoningReplay(f.cfg), reasoningReplayFormat(f.cfg)),
		toolsToResponseToolParams(toolDefsForConfig(f.cfg)), "", apiIdentity{})))
	w := decodeWireArrays(t, reqs[1].Body)
	require.Len(t, w.Input, len(regular.Input)+1, "the retry is the full history + the instruction")
	assert.Equal(t, regular.Input, w.Input[:len(w.Input)-1])
	assert.Equal(t, "none", second["tool_choice"])
}

// TestCompactSession_PrefixCacheUsesPromptTemplate pins end to end that a
// configured prompt_template is what the prefix instruction embeds.
func TestCompactSession_PrefixCacheUsesPromptTemplate(t *testing.T) {
	f := setupPrefixCompaction(t, func(cfg *AIConfig, _ *Service) { cfg.PrefixCache = boolPtr(true) })
	config.Compaction.PromptTemplate = "CUSTOM_SUMMARY_INSTRUCTIONS"

	f.compact(t)

	w := decodeWireArrays(t, f.singleRawRequest(t))
	last := decodeWireMessage(t, w.Messages[len(w.Messages)-1])
	assert.True(t, strings.HasSuffix(last.Content, "CUSTOM_SUMMARY_INSTRUCTIONS"), "custom template embedded; got %q", last.Content)
	assert.NotContains(t, last.Content, defaultCompactionPrompt)
}
