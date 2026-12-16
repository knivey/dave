package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"text/template"
	"time"
	"unicode/utf8"

	logxi "github.com/mgutz/logxi/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSessionWithResponseID(t *testing.T, responseID string) int64 {
	t.Helper()
	db := setupTestDB(t)
	_ = db

	sid, err := sessionMgr.CreateSession("testnet", "#101", ensureTestUser(t, "testnet", "shrew"), "testcmd", "testservice", "testmodel")
	require.NoError(t, err)
	if responseID != "" {
		// "test-model" matches the cfg.Model used by this helper's callers'
		// runners, so the response_model chain guard lets chaining proceed.
		require.NoError(t, sessionMgr.UpdateResponseID(sid, &responseID, "test-model"))
	}

	return sid
}

func TestExecuteToolCalls_SingleToolSendsCallNotice(t *testing.T) {
	setupNoticesDefaults(t)
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{"tool_a": "serverA"}
	mcpServers = map[string]*MCPServer{"serverA": {}}
	mcpServersMu.Unlock()
	defer func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	}()

	verbose := true
	outputCh := make(chan string, 20)
	cr := &chatRunner{
		cfg:      AIConfig{ToolVerbose: &verbose},
		network:  Network{Name: "testnet"},
		channel:  "#test",
		nick:     "test",
		logger:   logxi.New("test"),
		ctx:      context.Background(),
		outputCh: outputCh,
	}

	toolCalls := []ToolCall{
		{ID: "tc1", Function: FunctionCall{Name: "tool_a", Arguments: "{}"}},
	}

	go cr.executeToolCalls(newTurnContext(0, nil), toolCalls)

	var msgs []string
	timeout := time.After(2 * time.Second)
	for len(msgs) < 1 {
		select {
		case m := <-outputCh:
			msgs = append(msgs, m)
		case <-timeout:
			t.Fatal("timed out waiting for IRC output")
		}
	}

	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "tool_a")
	assert.Contains(t, msgs[0], "serverA")
}

func TestExecuteToolCalls_MultipleToolsSendsCallMultiNotice(t *testing.T) {
	setupNoticesDefaults(t)
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"tool_a": "serverA",
		"tool_b": "serverB",
	}
	mcpServers = map[string]*MCPServer{"serverA": {}, "serverB": {}}
	mcpServersMu.Unlock()
	defer func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	}()

	verbose := true
	outputCh := make(chan string, 20)
	cr := &chatRunner{
		cfg:      AIConfig{ToolVerbose: &verbose},
		network:  Network{Name: "testnet"},
		channel:  "#test",
		nick:     "test",
		logger:   logxi.New("test"),
		ctx:      context.Background(),
		outputCh: outputCh,
	}

	toolCalls := []ToolCall{
		{ID: "tc1", Function: FunctionCall{Name: "tool_a", Arguments: "{}"}},
		{ID: "tc2", Function: FunctionCall{Name: "tool_b", Arguments: "{}"}},
	}

	go cr.executeToolCalls(newTurnContext(0, nil), toolCalls)

	var msgs []string
	timeout := time.After(2 * time.Second)
	for len(msgs) < 1 {
		select {
		case m := <-outputCh:
			msgs = append(msgs, m)
		case <-timeout:
			t.Fatal("timed out waiting for IRC output")
		}
	}

	require.Len(t, msgs, 1, "expected single batched notification, got %d: %v", len(msgs), msgs)
	assert.Contains(t, msgs[0], "tool_a")
	assert.Contains(t, msgs[0], "tool_b")
	assert.Contains(t, msgs[0], "serverA")
	assert.Contains(t, msgs[0], "serverB")
}

func TestExecuteToolCalls_MultipleWithBuiltinOnlySendsMCP(t *testing.T) {
	setupNoticesDefaults(t)
	configMu.Lock()
	config.HiddenTools = []string{"register_background_job", "ban_user", "check_ban_history"}
	configMu.Unlock()
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"tool_a": "serverA",
	}
	mcpServers = map[string]*MCPServer{"serverA": {}}
	mcpServersMu.Unlock()
	defer func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	}()

	verbose := true
	outputCh := make(chan string, 20)
	cr := &chatRunner{
		cfg:      AIConfig{ToolVerbose: &verbose},
		network:  Network{Name: "testnet"},
		channel:  "#test",
		nick:     "test",
		logger:   logxi.New("test"),
		ctx:      context.Background(),
		outputCh: outputCh,
	}

	toolCalls := []ToolCall{
		{ID: "tc1", Function: FunctionCall{Name: "register_background_job", Arguments: `{"job_id":"j1","tool_name":"t","server_name":"s"}`}},
		{ID: "tc2", Function: FunctionCall{Name: "tool_a", Arguments: "{}"}},
	}

	go cr.executeToolCalls(newTurnContext(0, nil), toolCalls)

	var msgs []string
	timeout := time.After(2 * time.Second)
	for len(msgs) < 1 {
		select {
		case m := <-outputCh:
			msgs = append(msgs, m)
		case <-timeout:
			t.Fatal("timed out waiting for IRC output")
		}
	}

	require.Len(t, msgs, 1, "expected single notification for MCP tool, got %d: %v", len(msgs), msgs)
	assert.Contains(t, msgs[0], "tool_a")
	assert.NotContains(t, msgs[0], "register_background_job")
}

func TestRenderAPIUser(t *testing.T) {
	tests := []struct {
		name      string
		template  string
		nick      string
		channel   string
		network   string
		sessionID int64
		expected  string
	}{
		{
			name:     "simple nick",
			template: "{{.Nick}}",
			nick:     "alice",
			expected: "alice",
		},
		{
			name:     "network and nick",
			template: "dave/{{.Network}}/{{.Nick}}",
			nick:     "bob",
			network:  "libera",
			expected: "dave/libera/bob",
		},
		{
			name:     "all fields",
			template: "irc:{{.Network}}:{{.Channel}}:{{.Nick}}",
			nick:     "carol",
			channel:  "#dev",
			network:  "testnet",
			expected: "irc:testnet:#dev:carol",
		},
		{
			name:     "with bot nick",
			template: "{{.BotNick}}-{{.Nick}}",
			nick:     "dave",
			expected: "testbot-dave",
		},
		{
			name:      "with session id",
			template:  "irc:{{.Nick}}:s{{.SessionID}}",
			nick:      "erin",
			sessionID: 1234,
			expected:  "irc:erin:s1234",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := template.New("test").Parse(tt.template)
			require.NoError(t, err)

			cr := &chatRunner{
				cfg:       AIConfig{apiUserTmpl: tmpl},
				nick:      tt.nick,
				channel:   tt.channel,
				network:   Network{Name: tt.network, Nick: "testbot"},
				sessionID: tt.sessionID,
				ctx:       context.Background(),
				logger:    logxi.New("test"),
			}

			result := cr.renderAPIUser()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRenderAPIUser_NoTemplate(t *testing.T) {
	cr := &chatRunner{
		cfg:     AIConfig{},
		nick:    "alice",
		channel: "#test",
		network: Network{Name: "testnet"},
		ctx:     context.Background(),
		logger:  logxi.New("test"),
	}
	assert.Equal(t, "", cr.renderAPIUser())
}

func TestAPIIdentityMatrix(t *testing.T) {
	tmpl, err := template.New("api_user").Parse("user-v")
	require.NoError(t, err)

	tests := []struct {
		name         string
		baseURL      string
		responsesAPI bool
		want         apiIdentity
	}{
		{
			name:    "openai chat completions",
			baseURL: "https://api.openai.com/v1",
			want:    apiIdentity{SafetyID: "user-v", CacheKey: "user-v"},
		},
		{
			name:         "openai responses",
			baseURL:      "https://api.openai.com/v1",
			responsesAPI: true,
			want:         apiIdentity{SafetyID: "user-v", CacheKey: "user-v"},
		},
		{
			name:    "xai chat completions",
			baseURL: "https://api.x.ai/v1",
			want:    apiIdentity{SafetyID: "user-v"},
		},
		{
			name:         "xai responses",
			baseURL:      "https://api.x.ai/v1",
			responsesAPI: true,
			want:         apiIdentity{SafetyID: "user-v", CacheKey: "user-v"},
		},
		{
			name:    "openrouter chat completions",
			baseURL: "https://openrouter.ai/api/v1",
			want:    apiIdentity{User: "user-v"},
		},
		{
			name:         "openrouter responses",
			baseURL:      "https://openrouter.ai/api/v1",
			responsesAPI: true,
			want:         apiIdentity{SafetyID: "user-v"},
		},
		{
			name:    "unknown provider chat completions",
			baseURL: "https://llm.example.com/v1",
			want:    apiIdentity{User: "user-v"},
		},
		{
			name:         "unknown provider responses",
			baseURL:      "https://llm.example.com/v1",
			responsesAPI: true,
			want:         apiIdentity{User: "user-v"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := &chatRunner{
				cfg:     AIConfig{apiUserTmpl: tmpl},
				baseURL: tt.baseURL,
				nick:    "alice",
				channel: "#chan",
				network: Network{Name: "testnet"},
				ctx:     context.Background(),
				logger:  logxi.New("test"),
			}

			assert.Equal(t, tt.want, cr.apiIdentity(tt.responsesAPI))
		})
	}

	t.Run("no template sends nothing", func(t *testing.T) {
		cr := &chatRunner{
			cfg:     AIConfig{},
			baseURL: "https://api.openai.com/v1",
			ctx:     context.Background(),
			logger:  logxi.New("test"),
		}
		assert.Equal(t, apiIdentity{}, cr.apiIdentity(true))
		assert.Equal(t, apiIdentity{}, cr.apiIdentity(false))
	})
}

func TestProviderServiceDetection(t *testing.T) {
	tests := []struct {
		name           string
		baseURL        string
		wantOpenAI     bool
		wantGrok       bool
		wantOpenRouter bool
	}{
		{name: "openai", baseURL: "https://api.openai.com/v1", wantOpenAI: true},
		{name: "openai subdomain", baseURL: "https://eu.api.openai.com/v1", wantOpenAI: true},
		{name: "azure-like host is not openai", baseURL: "https://foo.openai.azure.com/v1"},
		{name: "grok", baseURL: "https://api.x.ai/v1", wantGrok: true},
		{name: "grok subdomain", baseURL: "https://api.staging.x.ai/v1", wantGrok: true},
		{name: "xai lookalike is not grok", baseURL: "https://x.ai.example.com/v1"},
		{name: "openrouter", baseURL: "https://openrouter.ai/api/v1", wantOpenRouter: true},
		{name: "openrouter subdomain", baseURL: "https://api.openrouter.ai/v1", wantOpenRouter: true},
		{name: "invalid url", baseURL: "://bad"},
		{name: "empty", baseURL: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantOpenAI, isOpenAIService(tt.baseURL), "isOpenAIService")
			assert.Equal(t, tt.wantGrok, isGrokService(tt.baseURL), "isGrokService")
			assert.Equal(t, tt.wantOpenRouter, isOpenRouterService(tt.baseURL), "isOpenRouterService")
		})
	}
}

func makeResponsesAPIResponse(id, text string) map[string]any {
	return map[string]any{
		"id":     id,
		"object": "response",
		"model":  "test-model",
		"output": []any{
			map[string]any{
				"type":   "message",
				"role":   "assistant",
				"id":     "msg_" + id,
				"status": "completed",
				"content": []any{
					map[string]any{
						"type": "output_text",
						"text": text,
					},
				},
			},
		},
	}
}

// makeResponsesAPIToolCallResponse builds a Responses API payload whose
// output carries a single function_call item, driving the tool-call loop.
func makeResponsesAPIToolCallResponse(id, name, args string) map[string]any {
	return map[string]any{
		"id":     id,
		"object": "response",
		"model":  "test-model",
		"output": []any{
			map[string]any{
				"type":      "function_call",
				"id":        "fc_" + id,
				"call_id":   "call_" + id,
				"name":      name,
				"arguments": args,
				"status":    "completed",
			},
		},
	}
}

// makeResponsesRunner builds a chatRunner pointed at a Responses API test
// server, for tests that drive runTurn end to end.
func makeResponsesRunner(t *testing.T, serverURL string, sid int64, cfg AIConfig) *chatRunner {
	t.Helper()
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(serverURL+"/v1"),
	)
	transport := newDaveTransport(nil, nil)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	return &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		cfg:          cfg,
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		userID:       ensureTestUser(t, "testnet", "shrew"),
		sessionID:    sid,
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     make(chan string, 100),
	}
}

// parseRecordedRequestBody decodes a captured Responses API request body
// into its previous_response_id ("" when absent) and input items. Must run
// on the test goroutine, not the HTTP handler goroutine.
func parseRecordedRequestBody(t *testing.T, raw string) (prevID string, input []json.RawMessage) {
	t.Helper()
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(raw), &body))
	if rawID, ok := body["previous_response_id"]; ok {
		require.NoError(t, json.Unmarshal(rawID, &prevID))
	}
	if rawInput, ok := body["input"]; ok {
		require.NoError(t, json.Unmarshal(rawInput, &input))
	}
	return prevID, input
}

func TestRunTurnResponses_ConcurrentSerialization(t *testing.T) {
	setupSessionWithResponseID(t, "resp-initial")

	var (
		mu                   sync.Mutex
		prevIDs              []string
		callCount            int32
		unblockFirst         = make(chan struct{})
		firstRequestReceived = make(chan struct{})
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := atomic.AddInt32(&callCount, 1)

		var body map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&body)

		var prevID string
		if raw, ok := body["previous_response_id"]; ok {
			json.Unmarshal(raw, &prevID)
		}

		mu.Lock()
		prevIDs = append(prevIDs, prevID)
		mu.Unlock()

		if count == 1 {
			close(firstRequestReceived)
			<-unblockFirst
		}

		respID := fmt.Sprintf("resp-%d", count)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(makeResponsesAPIResponse(respID, fmt.Sprintf("response %d", count)))
	}))
	defer server.Close()

	cfg := AIConfig{
		Model:              "test-model",
		ResponsesAPI:       true,
		PreviousResponseID: true,

		Timeout: 10 * time.Second,
	}

	session, _ := sessionMgr.GetActiveSession("testnet", "#101", ensureTestUser(t, "testnet", "shrew"))
	require.NotNil(t, session)
	shrewUserID := ensureTestUser(t, "testnet", "shrew")

	makeRunner := func() *chatRunner {
		client := openai.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL+"/v1"),
		)
		transport := newDaveTransport(nil, nil)
		return &chatRunner{
			openaiClient: &client,
			transport:    transport,
			httpClient:   &http.Client{Transport: transport},
			cfg:          cfg,
			network:      Network{Name: "testnet"},
			channel:      "#101",
			nick:         "shrew",
			userID:       shrewUserID,
			sessionID:    session.ID,
			logger:       logxi.New("test"),
			ctx:          context.Background(),
			outputCh:     make(chan string, 100),
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		sessionMgr.AddMessage(session.ID, ChatMessage{Role: RoleUser, Content: "msg 1"})
		messages, _ := sessionMgr.GetMessages(session.ID)
		runner := makeRunner()
		runner.runTurn(newTurnContext(runner.sessionID, messages))
	}()

	go func() {
		defer wg.Done()
		time.Sleep(50 * time.Millisecond)
		sessionMgr.AddMessage(session.ID, ChatMessage{Role: RoleSystem, Content: "bg job result"})
		messages, _ := sessionMgr.GetMessages(session.ID)
		runner := makeRunner()
		runner.runTurn(newTurnContext(runner.sessionID, messages))
	}()

	<-firstRequestReceived
	time.Sleep(100 * time.Millisecond)
	unblockFirst <- struct{}{}

	wg.Wait()

	mu.Lock()
	ids := make([]string, len(prevIDs))
	copy(ids, prevIDs)
	mu.Unlock()

	require.Len(t, ids, 2, "expected 2 API calls")
	assert.Equal(t, "resp-initial", ids[0], "first request prevID")
	assert.Equal(t, "resp-1", ids[1], "second request prevID (should use first response's ID)")
}

func TestRunTurnResponses_DifferentCtxKeysParallel(t *testing.T) {
	setupTestDB(t)

	cfg := AIConfig{
		Model:              "test-model",
		ResponsesAPI:       true,
		PreviousResponseID: true,

		Timeout: 10 * time.Second,
	}

	var (
		mu        sync.Mutex
		prevIDs   []string
		callCount int32
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := atomic.AddInt32(&callCount, 1)

		var body map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&body)

		var prevID string
		if raw, ok := body["previous_response_id"]; ok {
			json.Unmarshal(raw, &prevID)
		}

		mu.Lock()
		prevIDs = append(prevIDs, prevID)
		mu.Unlock()

		respID := fmt.Sprintf("resp-%d", count)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(makeResponsesAPIResponse(respID, fmt.Sprintf("response %d", count)))
	}))
	defer server.Close()

	sid1, err := sessionMgr.CreateSession("testnet", "#101", ensureTestUser(t, "testnet", "alice"), "testcmd", "svc", "model")
	require.NoError(t, err)
	require.NoError(t, sessionMgr.UpdateResponseID(sid1, strPtrOrNil("resp-alice"), "test-model"))

	sid2, err := sessionMgr.CreateSession("testnet", "#101", ensureTestUser(t, "testnet", "bob"), "testcmd", "svc", "model")
	require.NoError(t, err)
	require.NoError(t, sessionMgr.UpdateResponseID(sid2, strPtrOrNil("resp-bob"), "test-model"))

	makeRunner := func(sessionID int64, nick string, userID int64) *chatRunner {
		client := openai.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL+"/v1"),
		)
		transport := newDaveTransport(nil, nil)
		return &chatRunner{
			openaiClient: &client,
			transport:    transport,
			httpClient:   &http.Client{Transport: transport},
			cfg:          cfg,
			network:      Network{Name: "testnet"},
			channel:      "#101",
			nick:         nick,
			userID:       userID,
			sessionID:    sessionID,
			logger:       logxi.New("test"),
			ctx:          context.Background(),
			outputCh:     make(chan string, 100),
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		sessionMgr.AddMessage(sid1, ChatMessage{Role: RoleUser, Content: "msg"})
		messages, _ := sessionMgr.GetMessages(sid1)
		runner := makeRunner(sid1, "alice", ensureTestUser(t, "testnet", "alice"))
		runner.runTurn(newTurnContext(sid1, messages))
	}()

	go func() {
		defer wg.Done()
		sessionMgr.AddMessage(sid2, ChatMessage{Role: RoleUser, Content: "msg"})
		messages, _ := sessionMgr.GetMessages(sid2)
		runner := makeRunner(sid2, "bob", ensureTestUser(t, "testnet", "bob"))
		runner.runTurn(newTurnContext(sid2, messages))
	}()

	wg.Wait()

	mu.Lock()
	ids := make([]string, len(prevIDs))
	copy(ids, prevIDs)
	mu.Unlock()

	require.Len(t, ids, 2, "expected 2 API calls")

	found := make(map[string]bool)
	for _, id := range ids {
		found[id] = true
	}
	assert.True(t, found["resp-alice"], "missing prevID %q in %v", "resp-alice", ids)
	assert.True(t, found["resp-bob"], "missing prevID %q in %v", "resp-bob", ids)
}

// TestRunTurnResponsesSkipsChainOnModelChange covers the Layer 1 chain guard:
// a stored response produced by a different model must never be chained —
// cross-model previous_response_id either errors with wording we may not
// recognize or silently drops the prior assistant history (no error, so no
// recovery would be possible). The guard falls back to full history, exactly
// like an expired chain. Legacy NULL response_model rows still chain and rely
// on the isResponseIDError net.
func TestRunTurnResponsesSkipsChainOnModelChange(t *testing.T) {
	setupTestDB(t)

	var (
		mu      sync.Mutex
		prevIDs []string
		inputs  []int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&body)

		var prevID string
		if raw, ok := body["previous_response_id"]; ok {
			json.Unmarshal(raw, &prevID)
		}
		var input []json.RawMessage
		json.Unmarshal(body["input"], &input)

		mu.Lock()
		prevIDs = append(prevIDs, prevID)
		inputs = append(inputs, len(input))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(makeResponsesAPIResponse("resp-new", "ok"))
	}))
	defer server.Close()

	seed := func(t *testing.T, responseModel *string) *Session {
		t.Helper()
		sid, err := sessionMgr.CreateSession("testnet", "#101", ensureTestUser(t, "testnet", "shrew"), "testcmd", "svc", "m")
		require.NoError(t, err)
		require.NoError(t, theDB.Model(&Session{}).Where("id = ?", sid).
			Updates(map[string]interface{}{"response_id": "resp-old", "response_model": responseModel}).Error)
		require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
		require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "one"}))
		require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "two"}))
		s, err := sessionMgr.GetSession(sid)
		require.NoError(t, err)
		return s
	}

	runTurn := func(t *testing.T, session *Session, model string) (prevID string, inputLen int) {
		t.Helper()
		cfg := AIConfig{
			Model:              model,
			ResponsesAPI:       true,
			PreviousResponseID: true,

			Timeout: 10 * time.Second,
		}
		client := openai.NewClient(
			option.WithAPIKey("test-key"),
			option.WithBaseURL(server.URL+"/v1"),
		)
		transport := newDaveTransport(nil, nil)
		runner := &chatRunner{
			openaiClient: &client,
			transport:    transport,
			httpClient:   &http.Client{Transport: transport},
			cfg:          cfg,
			network:      Network{Name: "testnet"},
			channel:      "#101",
			nick:         "shrew",
			userID:       ensureTestUser(t, "testnet", "shrew"),
			sessionID:    session.ID,
			logger:       logxi.New("test"),
			ctx:          context.Background(),
			outputCh:     make(chan string, 100),
		}
		messages, err := sessionMgr.GetMessages(session.ID)
		require.NoError(t, err)
		runner.runTurn(newTurnContext(runner.sessionID, messages))

		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, prevIDs, "expected an API call")
		return prevIDs[len(prevIDs)-1], inputs[len(inputs)-1]
	}

	t.Run("model change skips chain and sends full history", func(t *testing.T) {
		s := seed(t, strPtrOrNil("old-model"))
		prevID, inputLen := runTurn(t, s, "new-model")
		assert.Empty(t, prevID, "previous_response_id must be omitted on model change")
		assert.Equal(t, 3, inputLen, "full history (system + 2 user messages) must be sent when the chain is skipped")
	})

	t.Run("matching model chains last message only", func(t *testing.T) {
		s := seed(t, strPtrOrNil("same-model"))
		prevID, inputLen := runTurn(t, s, "same-model")
		assert.Equal(t, "resp-old", prevID, "matching model must chain")
		assert.Equal(t, 1, inputLen, "chained turn sends only the new message")
	})

	t.Run("legacy null response_model still chains", func(t *testing.T) {
		s := seed(t, nil)
		prevID, _ := runTurn(t, s, "any-model")
		assert.Equal(t, "resp-old", prevID, "NULL response_model (legacy) must still chain")
	})
}

// TestRunTurnResponsesEmptyRetryDropsChainAndCorrects pins the Responses API
// empty-retry behavior: the first (chained) attempt returns a reasoning-only
// response; the retry must drop previous_response_id (handleResponseIDSave
// already cleared the stored id — chaining the old head on top of a
// full-history resend would duplicate context), send the full history plus
// the persisted correction (design D7), and a successful retry
// re-establishes the chain.
func TestRunTurnResponsesEmptyRetryDropsChainAndCorrects(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	userID := ensureTestUser(t, "testnet", "shrew")
	sid, err := sessionMgr.CreateSession("testnet", "#101", userID, "testcmd", "svc", "m")
	require.NoError(t, err)
	require.NoError(t, theDB.Model(&Session{}).Where("id = ?", sid).
		Updates(map[string]interface{}{"response_id": "resp-old", "response_model": "m"}).Error)
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "one"}))

	emptyReasoningOnly := func(id string) map[string]any {
		return map[string]any{
			"id": id, "object": "response", "model": "m",
			"output": []any{map[string]any{
				"type": "reasoning", "id": "rs_" + id,
				"summary": []any{map[string]any{"type": "summary_text", "text": "answer stranded in reasoning"}},
			}},
		}
	}

	var (
		mu       sync.Mutex
		prevIDs  []string
		inputs   []string
		requests []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		// No require/assert here: testify FailNow must not run off the
		// handler goroutine; a malformed body simply yields empty fields.
		_ = json.Unmarshal(raw, &body)

		var prevID string
		if raw, ok := body["previous_response_id"]; ok {
			json.Unmarshal(raw, &prevID)
		}
		inputJSON, _ := json.Marshal(body["input"])

		mu.Lock()
		n := len(prevIDs)
		prevIDs = append(prevIDs, prevID)
		inputs = append(inputs, string(inputJSON))
		requests = append(requests, string(raw))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if n == 0 {
			json.NewEncoder(w).Encode(emptyReasoningOnly("resp-empty"))
			return
		}
		json.NewEncoder(w).Encode(makeResponsesAPIResponse("resp-good", "recovered answer"))
	}))
	defer server.Close()

	cfg := AIConfig{
		Model:              "m",
		ResponsesAPI:       true,
		PreviousResponseID: true,
		RetryOnEmpty:       intPtr(1),

		Timeout: 10 * time.Second,
	}
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
	)
	transport := newDaveTransport(nil, nil)
	outputCh := make(chan string, 100)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	runner := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		cfg:          cfg,
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		userID:       userID,
		sessionID:    sid,
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	runner.runTurn(newTurnContext(sid, messages))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, prevIDs, 2, "expected initial attempt + 1 retry, got %d", len(prevIDs))
	assert.Equal(t, "resp-old", prevIDs[0], "initial attempt chains the stored response")
	assert.Empty(t, prevIDs[1], "retry must drop previous_response_id (full-history resend would duplicate context)")
	assert.NotContains(t, inputs[1], "resp-old")
	assert.Contains(t, requests[1], "EMPTY response", "retry must carry the correction")
	assert.Contains(t, inputs[1], `"role":"system"`, "retry input must include the correction payload under the default Knob 1 role")
	assert.Contains(t, inputs[1], "automated notice", "correction must be marked as not-from-the-user")
	assert.Contains(t, inputs[1], "one", "retry must resend the full history")

	lines := drainOutput(t, outputCh, 4, time.Second)
	assert.Contains(t, strings.Join(lines, "\n"), "recovered answer")

	// The successful retry re-establishes the chain in the DB.
	s, err := sessionMgr.GetSession(sid)
	require.NoError(t, err)
	require.NotNil(t, s.ResponseID)
	assert.Equal(t, "resp-good", *s.ResponseID)
}

// TestRunTurnResponsesDisabledPrevIDSendsNoID reproduces the OpenRouter
// incident (2026-10-09, session 1806): a command with responses_api = true
// but previous_response_id = false still attached the session's stored
// response_id to the request. OpenRouter's stateless Responses proxy
// rejects any previous_response_id with 400 invalid_prompt, so the stored
// id must only ever be sent when chaining is actually enabled.
func TestRunTurnResponsesDisabledPrevIDSendsNoID(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	// The stored id is a real OpenRouter generation id, saved by an earlier
	// successful turn (handleResponseIDSave stores every response id).
	sid := setupSessionWithResponseID(t, "gen-1791535207-prodIncident")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "one"}))

	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(makeResponsesAPIResponse("resp-ok", "fine"))
	}))
	defer server.Close()

	cfg := AIConfig{
		Model:              "test-model",
		ResponsesAPI:       true,
		PreviousResponseID: false,
		Timeout:            10 * time.Second,
	}
	runner := makeResponsesRunner(t, server.URL, sid, cfg)
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	runner.runTurn(newTurnContext(sid, messages))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 1, "expected exactly one API call")
	prevID, input := parseRecordedRequestBody(t, bodies[0])
	assert.Empty(t, prevID, "previous_response_id must NOT be sent when the command disables it")
	assert.Len(t, input, 2, "full history (system + user) must be sent when chaining is disabled")
}

// TestRunTurnResponsesDisabledPrevIDToolLoopSendsNoID pins the tool-call
// round of the disabled-chaining path: the follow-up request after a tool
// result must also be id-free and carry the full history (the model's
// function_call + the tool result ride along as input items).
func TestRunTurnResponsesDisabledPrevIDToolLoopSendsNoID(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := setupSessionWithResponseID(t, "gen-toolloop")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "one"}))

	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(bodies)
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 0 {
			json.NewEncoder(w).Encode(makeResponsesAPIToolCallResponse("resp-1", "fake_tool", "{}"))
			return
		}
		json.NewEncoder(w).Encode(makeResponsesAPIResponse("resp-2", "done"))
	}))
	defer server.Close()

	cfg := AIConfig{
		Model:              "test-model",
		ResponsesAPI:       true,
		PreviousResponseID: false,
		Timeout:            10 * time.Second,
	}
	runner := makeResponsesRunner(t, server.URL, sid, cfg)
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	runner.runTurn(newTurnContext(sid, messages))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 2, "expected tool round-trip (call + follow-up)")
	for i, raw := range bodies {
		prevID, input := parseRecordedRequestBody(t, raw)
		assert.Empty(t, prevID, "request %d: previous_response_id must NOT be sent when chaining is disabled", i+1)
		if i == 1 {
			// Full history resend: system + user + assistant function_call
			// + tool result.
			assert.GreaterOrEqual(t, len(input), 4, "follow-up must resend the full history, not just the tool result")
			var joined string
			for _, item := range input {
				joined += string(item)
			}
			assert.Contains(t, joined, "function_call", "follow-up input must carry the model's function_call")
			assert.Contains(t, joined, "function_call_output", "follow-up input must carry the tool result")
		}
	}
}

// TestRunTurnResponsesToolLoopChainsFreshID guards the chaining half of the
// invariant: with previous_response_id enabled but NO stored id (the first
// turn of a session), the opening request must be id-free full history, and
// the follow-up after a tool round-trip must chain the id saved from THIS
// turn's response, sending only the tool results as input. Gating the
// previous_response_id param must never break this path.
func TestRunTurnResponsesToolLoopChainsFreshID(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			setupTestDB(t)
			setupNoticesDefaults(t)

			sid := setupSessionWithResponseID(t, "")
			require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
			require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "one"}))

			var mu sync.Mutex
			var bodies []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				n := len(bodies)
				bodies = append(bodies, string(raw))
				mu.Unlock()
				var payload map[string]any
				if n == 0 {
					payload = makeResponsesAPIToolCallResponse("resp-1", "fake_tool", "{}")
				} else {
					payload = makeResponsesAPIResponse("resp-2", "done")
				}
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					event, _ := json.Marshal(map[string]any{"type": "response.completed", "response": payload})
					fmt.Fprintf(w, "data: %s\n\n", event)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(payload)
			}))
			defer server.Close()

			cfg := AIConfig{
				Model:              "test-model",
				ResponsesAPI:       true,
				PreviousResponseID: true,
				Streaming:          streaming,
				Timeout:            10 * time.Second,
				StreamTimeout:      10 * time.Second,
			}
			runner := makeResponsesRunner(t, server.URL, sid, cfg)
			messages, err := sessionMgr.GetMessages(sid)
			require.NoError(t, err)
			runner.runTurn(newTurnContext(sid, messages))

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, bodies, 2, "expected tool round-trip (call + follow-up)")

			prevID0, input0 := parseRecordedRequestBody(t, bodies[0])
			assert.Empty(t, prevID0, "opening request of an id-less session must not send previous_response_id")
			assert.Len(t, input0, 2, "opening request must send the full history")

			prevID1, input1 := parseRecordedRequestBody(t, bodies[1])
			assert.Equal(t, "resp-1", prevID1, "tool-loop follow-up must chain the id saved from this turn's response")
			assert.Len(t, input1, 1, "chained follow-up must send only the tool result")
			assert.Contains(t, string(input1[0]), "function_call_output", "follow-up input must be the tool result")
		})
	}
}

// TestRunTurnResponsesViewImageChainDeliversImage pins the Review Focus #2
// hazard: on a previous_response_id chain the tool-loop follow-up sends
// delta-only input; the old builder (turn.LastN(numToolCalls) filtered to
// tool roles) SILENTLY DROPPED the flushed view_image injection. The
// follow-up body must carry BOTH the tool result and the injected image.
func TestRunTurnResponsesViewImageChainDeliversImage(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming=%v", streaming), func(t *testing.T) {
			setupTestDB(t)
			setupNoticesDefaults(t)
			config.ImagesDir = t.TempDir()
			t.Cleanup(func() { config.ImagesDir = "" })

			// Image server: loopback + trusted so downloadImage passes the SSRF guard.
			imgBytes := createTestJPEG(t)
			imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "image/jpeg")
				w.Write(imgBytes)
			}))
			defer imgSrv.Close()
			config.TrustedImageHosts = []string{"127.0.0.1"}
			t.Cleanup(func() { config.TrustedImageHosts = nil })

			sid := setupSessionWithResponseID(t, "")
			require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
			require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "look"}))

			var mu sync.Mutex
			var bodies []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				n := len(bodies)
				bodies = append(bodies, string(raw))
				mu.Unlock()
				var payload map[string]any
				if n == 0 {
					viewArgs, _ := json.Marshal(map[string]string{"url": imgSrv.URL + "/pic.jpg"})
					payload = makeResponsesAPIToolCallResponse("resp-1", "view_image", string(viewArgs))
				} else {
					payload = makeResponsesAPIResponse("resp-2", "done")
				}
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					event, _ := json.Marshal(map[string]any{"type": "response.completed", "response": payload})
					fmt.Fprintf(w, "data: %s\n\n", event)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(payload)
			}))
			defer server.Close()

			cfg := AIConfig{
				Model: "test-model", ResponsesAPI: true, PreviousResponseID: true,
				Streaming: streaming,
				// view_image execution knobs: DetectImages gates the offering
				// (and declares vision capability), while MaxContextImages /
				// ImageFormat / ImageQuality are required for the handler to
				// actually fetch+inject — zero values hit the budget refusal.
				DetectImages:     true,
				MaxContextImages: 5,
				ImageFormat:      "jpg",
				ImageQuality:     75,
				Timeout:          10 * time.Second, StreamTimeout: 10 * time.Second,
			}
			runner := makeResponsesRunner(t, server.URL, sid, cfg)
			messages, err := sessionMgr.GetMessages(sid)
			require.NoError(t, err)
			runner.runTurn(newTurnContext(sid, messages))

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, bodies, 2, "tool round-trip + follow-up")
			prevID1, input1 := parseRecordedRequestBody(t, bodies[1])
			assert.Equal(t, "resp-1", prevID1, "follow-up must chain")
			joined := ""
			for _, item := range input1 {
				joined += string(item)
			}
			assert.Contains(t, joined, "function_call_output", "tool result rides the delta input")
			assert.Contains(t, joined, "input_image", "view_image injection MUST ride the chained delta input")
		})
	}
}

// TestRunTurnViewImageSeesImageChatPath is the Chat Completions e2e sibling
// of TestRunTurnResponsesViewImageChainDeliversImage: round 1 returns a
// view_image tool call, and round 2's REQUEST must contain the tool result
// followed by the injected labeled image message (the full-history resend
// path — no chaining involved).
func TestRunTurnViewImageSeesImageChatPath(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)
	config.ImagesDir = t.TempDir()
	t.Cleanup(func() { config.ImagesDir = "" })

	imgBytes := createTestJPEG(t)
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write(imgBytes)
	}))
	defer imgSrv.Close()
	config.TrustedImageHosts = []string{"127.0.0.1"}
	t.Cleanup(func() { config.TrustedImageHosts = nil })

	sid := setupSessionWithResponseID(t, "")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "what is this"}))

	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(bodies)
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 0 {
			viewArgs, _ := json.Marshal(map[string]string{"url": imgSrv.URL + "/pic.jpg"})
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"view_image","arguments":%s}}]}}]}`, viewArgs)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"it is a test jpeg"}}]}`)
	}))
	defer server.Close()

	cfg := AIConfig{
		Model: "test-model",
		// view_image execution knobs (runTurn does not ApplyDefaults):
		// DetectImages gates the offering (and declares vision capability),
		// while MaxContextImages / ImageFormat / ImageQuality are required
		// for the handler to actually fetch+inject — zero values hit the
		// budget refusal.
		DetectImages:     true,
		MaxContextImages: 5,
		ImageFormat:      "jpg",
		ImageQuality:     75,
		Timeout:          10 * time.Second, StreamTimeout: 10 * time.Second,
	}
	runner := makeResponsesRunner(t, server.URL, sid, cfg) // runner builder works for either API — it just wires the client
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	runner.runTurn(newTurnContext(sid, messages))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 2)
	// Round 2 resends the FULL history: system + user carry string content,
	// only the injected image message carries a parts array — so content is
	// decoded as RawMessage and the parts array is probed per message
	// (unmarshaling mixed shapes into a typed slice returns an error).
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(bodies[1]), &req))
	var sawTool, sawImage bool
	toolIdx, imageIdx := -1, -1
	for i, m := range req.Messages {
		if m.Role == "tool" {
			sawTool = true
			toolIdx = i
		}
		if m.Role == "user" {
			var parts []struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(m.Content, &parts) != nil {
				continue // plain string content (the original user message)
			}
			for _, p := range parts {
				if p.Type == "image_url" {
					sawImage = true
					imageIdx = i
				}
			}
		}
	}
	assert.True(t, sawTool, "round-2 request carries the tool result")
	assert.True(t, sawImage, "round-2 request carries the injected image")
	assert.Greater(t, imageIdx, toolIdx, "the injected image message must follow the tool result")
}

// TestRunTurnResponsesProxyRejectRetriesWithoutID covers the Layer 2 net
// for stateless Responses proxies (OpenRouter): when chaining IS enabled
// and the proxy rejects previous_response_id outright, the turn must retry
// once with the full history and no id instead of surfacing the 400 to the
// user. OpenRouter's rejection is 400 invalid_prompt with a
// "previous_response_id is not supported on this proxy" message — wording
// the 404/expired-id cases never see.
func TestRunTurnResponsesProxyRejectRetriesWithoutID(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := setupSessionWithResponseID(t, "gen-rejected")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleSystem, Content: "sys"}))
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "one"}))

	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(bodies)
		bodies = append(bodies, string(raw))
		mu.Unlock()
		if n == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "invalid_prompt",
					"message": "previous_response_id is not supported on this proxy. Each response request is independent.",
				},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(makeResponsesAPIResponse("resp-good", "recovered answer"))
	}))
	defer server.Close()

	cfg := AIConfig{
		Model:              "test-model",
		ResponsesAPI:       true,
		PreviousResponseID: true,
		Timeout:            10 * time.Second,
	}
	outputCh := make(chan string, 100)
	runner := makeResponsesRunner(t, server.URL, sid, cfg)
	runner.outputCh = outputCh
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	runner.runTurn(newTurnContext(sid, messages))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 2, "expected initial chained attempt + 1 retry without the id")
	prevID0, _ := parseRecordedRequestBody(t, bodies[0])
	assert.Equal(t, "gen-rejected", prevID0, "initial attempt chains the stored id")
	prevID1, input1 := parseRecordedRequestBody(t, bodies[1])
	assert.Empty(t, prevID1, "retry must drop previous_response_id")
	assert.Len(t, input1, 2, "retry must resend the full history")

	lines := drainOutput(t, outputCh, 2, time.Second)
	assert.Contains(t, strings.Join(lines, "\n"), "recovered answer")
}

func TestHandleResponseIDSave_SavesToRunnerSessionNotActive(t *testing.T) {
	setupTestDB(t)

	userID := ensureTestUser(t, "testnet", "shrew")
	sid1, err := sessionMgr.CreateSession("testnet", "#101", userID, "chat", "openai", "model-a")
	require.NoError(t, err)
	require.NoError(t, sessionMgr.UpdateResponseID(sid1, strPtrOrNil("resp-old"), "model-a"))

	sid2, err := sessionMgr.CreateSession("testnet", "#101", userID, "grk", "grok", "model-b")
	require.NoError(t, err)

	_, err = sessionMgr.SwitchActive("testnet", "#101", userID, sid2)
	require.NoError(t, err)

	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)

	transport := newDaveTransport(nil, nil)
	cr := &chatRunner{
		sessionID: sid1,
		network:   Network{Name: "testnet"},
		channel:   "#101",
		userID:    userID,
		logger:    logger,
		transport: transport,
	}

	result := cr.handleResponseIDSave("resp-new", "hello", nil, "resp-old")
	assert.Equal(t, "resp-new", result)

	s1, _ := sessionMgr.GetSession(sid1)
	require.NotNil(t, s1.ResponseID)
	assert.Equal(t, "resp-new", *s1.ResponseID, "response ID should be saved to runner's session (sid1)")

	s2, _ := sessionMgr.GetSession(sid2)
	assert.Nil(t, s2.ResponseID, "response ID should NOT leak to the active session (sid2)")
}

func TestHandleResponseIDSave_ClearsRunnerSessionNotActive(t *testing.T) {
	setupTestDB(t)

	userID := ensureTestUser(t, "testnet", "shrew")
	sid1, err := sessionMgr.CreateSession("testnet", "#101", userID, "chat", "openai", "model-a")
	require.NoError(t, err)
	require.NoError(t, sessionMgr.UpdateResponseID(sid1, strPtrOrNil("resp-old"), "model-a"))

	sid2, err := sessionMgr.CreateSession("testnet", "#101", userID, "grk", "grok", "model-b")
	require.NoError(t, err)
	require.NoError(t, sessionMgr.UpdateResponseID(sid2, strPtrOrNil("resp-grk"), "model-b"))

	_, err = sessionMgr.SwitchActive("testnet", "#101", userID, sid2)
	require.NoError(t, err)

	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)

	transport := newDaveTransport(nil, nil)
	cr := &chatRunner{
		sessionID: sid1,
		network:   Network{Name: "testnet"},
		channel:   "#101",
		userID:    userID,
		logger:    logger,
		transport: transport,
	}

	result := cr.handleResponseIDSave("resp-empty", "", nil, "resp-old")
	assert.Equal(t, "resp-old", result)

	s1, _ := sessionMgr.GetSession(sid1)
	assert.Nil(t, s1.ResponseID, "runner's session should have response_id cleared")

	s2, _ := sessionMgr.GetSession(sid2)
	require.NotNil(t, s2.ResponseID)
	assert.Equal(t, "resp-grk", *s2.ResponseID, "active session's response_id should be untouched")
}

func TestIsToolDisabled(t *testing.T) {
	tests := []struct {
		name     string
		tool     string
		disabled []string
		want     bool
	}{
		{name: "empty disabled list", tool: "ban_user", disabled: nil, want: false},
		{name: "tool in disabled list", tool: "ban_user", disabled: []string{"ban_user"}, want: true},
		{name: "tool not in disabled list", tool: "ban_user", disabled: []string{"check_ban_history"}, want: false},
		{name: "multiple disabled includes tool", tool: "register_background_job", disabled: []string{"ban_user", "register_background_job"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isToolDisabled(tt.tool, tt.disabled))
		})
	}
}

func TestIsToolHidden(t *testing.T) {
	tests := []struct {
		name   string
		tool   string
		hidden []string
		want   bool
	}{
		{name: "empty hidden list", tool: "ban_user", hidden: nil, want: false},
		{name: "tool in hidden list", tool: "ban_user", hidden: []string{"ban_user"}, want: true},
		{name: "tool not in hidden list", tool: "ban_user", hidden: []string{"register_background_job"}, want: false},
		{name: "multiple hidden includes tool", tool: "check_ban_history", hidden: []string{"ban_user", "check_ban_history"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isToolHidden(tt.tool, tt.hidden))
		})
	}
}

func TestTruncateForLog(t *testing.T) {
	const max = 512
	emojiBoundary := strings.Repeat("a", 511) + "😀" + "b"              // rune 512 is the emoji, rune 513 exists
	cjkEmojiMix := strings.Repeat("汉", 256) + strings.Repeat("😀", 344) // 600 runes; the cut at 512 falls between two emoji

	tests := []struct {
		name       string
		input      string
		max        int
		unchanged  bool   // input must come back exactly as-is, no marker
		total      int    // total rune count the marker must carry (0 = no marker expected)
		wantPrefix string // expected prefix before the marker; empty = derive from input's first max runes
	}{
		{name: "short string unchanged", input: "tool result: 42", max: max, unchanged: true},
		{name: "empty string unchanged", input: "", max: max, unchanged: true},
		{name: "exactly max runes unchanged", input: strings.Repeat("a", max), max: max, unchanged: true},
		{name: "max plus one rune truncates", input: strings.Repeat("b", max+1), max: max, total: max + 1, wantPrefix: strings.Repeat("b", max)},
		{name: "long string marker carries total", input: strings.Repeat("x", 5000), max: max, total: 5000, wantPrefix: strings.Repeat("x", max)},
		{name: "multi-byte cut never splits runes", input: cjkEmojiMix, max: max, total: 600},
		{name: "boundary rune kept whole", input: emojiBoundary, max: max, total: 513, wantPrefix: strings.Repeat("a", 511) + "😀"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateForLog(tt.input, tt.max)
			assert.True(t, utf8.ValidString(got), "output must be valid UTF-8")
			if tt.unchanged {
				assert.Equal(t, tt.input, got)
				return
			}
			marker := fmt.Sprintf("…[truncated, %d chars total]", tt.total)
			require.True(t, strings.HasSuffix(got, marker), "result must end with %q, got %q", marker, got)
			prefix := strings.TrimSuffix(got, marker)
			assert.Equal(t, tt.max, utf8.RuneCountInString(prefix), "prefix must be exactly %d runes", tt.max)
			if tt.wantPrefix != "" {
				assert.Equal(t, tt.wantPrefix, prefix)
			} else {
				// No expected literal: the prefix must be exactly the input's first max runes.
				assert.Equal(t, []rune(tt.input)[:tt.max], []rune(prefix))
			}
		})
	}
}

func TestGetBuiltinToolDefsFiltering(t *testing.T) {
	configMu.Lock()
	config.Bans.MaxDuration = "6h"
	config.Bans.DefaultDuration = "5m"
	configMu.Unlock()

	allTools := getBuiltinToolDefs(AIConfig{}, nil)
	assert.Len(t, allTools, 4, "all builtin tools should be returned with nil disabled")

	allToolsEmpty := getBuiltinToolDefs(AIConfig{}, []string{})
	assert.Len(t, allToolsEmpty, 4, "empty disabled list should return all tools")

	filteredBan := getBuiltinToolDefs(AIConfig{}, []string{"ban_user"})
	assert.Len(t, filteredBan, 3, "disabling ban_user should leave 3 tools")
	names := make(map[string]bool, len(filteredBan))
	for _, tool := range filteredBan {
		names[tool.Function.Name] = true
	}
	assert.True(t, names["register_background_job"], "register_background_job should remain")
	assert.True(t, names["check_ban_history"], "check_ban_history should remain")
	assert.False(t, names["ban_user"], "ban_user should be filtered out")

	filteredAll := getBuiltinToolDefs(AIConfig{}, []string{"register_background_job", "ban_user", "check_ban_history", currentTimeToolName})
	assert.Len(t, filteredAll, 0, "disabling all tools should return empty")
}

// TestGetBuiltinToolDefsBackgroundJobRoleDescription pins the per-config
// register_background_job description: the model is told the wire role its
// background results will arrive under (guidance Knob 1), so a
// user-role config never promises a system message.
func TestGetBuiltinToolDefsBackgroundJobRoleDescription(t *testing.T) {
	find := func(tools []Tool) *FunctionDefinition {
		for i := range tools {
			if tools[i].Function.Name == backgroundJobToolName {
				return tools[i].Function
			}
		}
		return nil
	}

	def := find(getBuiltinToolDefs(AIConfig{}, nil))
	require.NotNil(t, def)
	assert.Contains(t, def.Description, "in a system message", "default Knob 1 role wording")

	def = find(getBuiltinToolDefs(AIConfig{InjectionRole: RoleUser}, nil))
	require.NotNil(t, def)
	assert.Contains(t, def.Description, "in a user message")
	assert.NotContains(t, def.Description, "in a system message")

	def = find(getBuiltinToolDefs(AIConfig{InjectionRole: RoleDeveloper}, nil))
	require.NotNil(t, def)
	assert.Contains(t, def.Description, "in a developer message")

	// Tool-delivery mode: passive delivery fact, no role wording and no
	// meta-instruction inviting tool-call reasoning.
	def = find(getBuiltinToolDefs(AIConfig{AsyncResultDelivery: asyncDeliveryTool}, nil))
	require.NotNil(t, def)
	assert.Contains(t, def.Description, "delivered as a tool response")
	assert.NotContains(t, def.Description, "in a system message")
	assert.NotContains(t, def.Description, "as you would any tool result")

	// Both delivery modes now carry the explicit underway instruction
	// (production session 1898: the old "Continue the conversation
	// normally" tail was read as "silence is fine" — the registered job
	// needs a user-visible underway message) plus the wait-instruction
	// tail ported from the harness s4 experiment (0/10 delivery-marker
	// forgeries at the register decision point): name the exact notice
	// to wait for, forbid writing it, forbid inventing links. The marker
	// prefix is identical in both delivery modes, so one tail fits both.
	messageDef := find(getBuiltinToolDefs(AIConfig{}, nil))
	require.NotNil(t, messageDef)
	toolDef := find(getBuiltinToolDefs(AIConfig{AsyncResultDelivery: asyncDeliveryTool}, nil))
	require.NotNil(t, toolDef)
	for _, d := range []*FunctionDefinition{messageDef, toolDef} {
		assert.Contains(t, d.Description, "always send the user a short message telling them the task is underway",
			"the underway instruction is the model's contract, read fresh each turn")
		assert.Contains(t, d.Description, "Do not poll for status")
		assert.Contains(t, d.Description, `the result arrives automatically as a notice beginning with "[System: Background task completed"`,
			"the wait instruction names the exact notice (harness s4: naming it drove forgery to 0/10)")
		assert.Contains(t, d.Description, "NEVER write that notice yourself, and never invent a link: real links only ever arrive inside that notice",
			"the forgery ban is load-bearing at the register decision point")
		assert.NotContains(t, d.Description, "the result arrives automatically.",
			"the old bare tail (no named notice, no forgery ban) must be gone")
		assert.NotContains(t, d.Description, "Continue the conversation normally",
			"the vague tail read as 'silence is fine' must be gone")
	}

	// The static base def in builtinTools is unreachable (both branches
	// above overwrite the description), but it is what a refactor dropping
	// the overwrite would serve — its tail must stay in sync with the live
	// variants instead of rotting back to the old vague wording.
	baseDef := builtinTools[backgroundJobToolName].def.Function
	require.NotNil(t, baseDef)
	assert.Contains(t, baseDef.Description, "always send the user a short message telling them the task is underway",
		"the dead base def must carry the same underway instruction as the live variants")
	assert.Contains(t, baseDef.Description, "Do not poll for status")
	assert.Contains(t, baseDef.Description, `the result arrives automatically as a notice beginning with "[System: Background task completed"`,
		"the dead base def must carry the wait instruction like the live variants")
	assert.Contains(t, baseDef.Description, "NEVER write that notice yourself, and never invent a link: real links only ever arrive inside that notice")
	assert.NotContains(t, baseDef.Description, "the result arrives automatically.",
		"the dead base def must not rot back to the bare tail")
	assert.NotContains(t, baseDef.Description, "Continue the conversation normally",
		"the dead base def must not rot back to the 'silence is fine' tail")
}

// TestToolDefsForConfig pins the cfg-level tool-assembly contract that
// /tokencount and the compaction trigger log reuse: a config with no
// MCP servers yields NO tools (builtins are appended only when MCP
// tools exist — a tool-less config has nothing to call), and a config
// pointing at a registered server yields that server's live tools plus
// the builtins. The fixture seeds the mcpServers map directly: getMCPTools
// reads only that in-memory map (no MCP I/O — the same guarantee that
// makes toolDefsForConfig safe to call from accounting paths), so no
// live server or transport is needed to exercise the real assembly
// logic. This mirrors the fixture pattern of TestGetMCPToolsHidden.
func TestToolDefsForConfig(t *testing.T) {
	fixtureServer := &MCPServer{
		Tools: []*mcp.Tool{
			{Name: "generate_image", Description: "Generate an image"},
			{Name: "get_transcript", Description: "Fetch a transcript"},
		},
	}
	origServers := mcpServers
	mcpServers = map[string]*MCPServer{"img-mcp": fixtureServer}
	t.Cleanup(func() { mcpServers = origServers })

	toolNames := func(tools []Tool) map[string]bool {
		names := make(map[string]bool, len(tools))
		for _, tool := range tools {
			require.NotNil(t, tool.Function, "every assembled tool must be a serializable function definition")
			names[tool.Function.Name] = true
		}
		return names
	}

	t.Run("no MCPs configured yields no tools, builtins withheld", func(t *testing.T) {
		assert.Empty(t, toolDefsForConfig(AIConfig{Name: "chat"}))
	})

	t.Run("unknown server name contributes nothing", func(t *testing.T) {
		assert.Empty(t, toolDefsForConfig(AIConfig{Name: "chat", MCPs: []string{"nonexistent"}}))
	})

	t.Run("MCP tools present pulls in the builtins", func(t *testing.T) {
		tools := toolDefsForConfig(AIConfig{Name: "chat", MCPs: []string{"img-mcp"}})
		names := toolNames(tools)
		assert.True(t, names["generate_image"], "live MCP tool included")
		assert.True(t, names["get_transcript"], "live MCP tool included")
		assert.True(t, names["register_background_job"], "builtins appended when MCP tools exist")
		assert.True(t, names["ban_user"], "builtins appended when MCP tools exist")
		assert.True(t, names["check_ban_history"], "builtins appended when MCP tools exist")
	})

	t.Run("hidden MCP tools are excluded", func(t *testing.T) {
		tools := toolDefsForConfig(AIConfig{Name: "chat", MCPs: []string{"img-mcp"}, HiddenMCPTools: []string{"get_transcript"}})
		names := toolNames(tools)
		assert.True(t, names["generate_image"])
		assert.False(t, names["get_transcript"], "hidden tool must not be offered (or counted)")
	})
}

// TestToolDefsForConfigOrderIsStable pins that the assembled tool list is
// byte-identical call after call. Tools are part of the cached prompt
// prefix on OpenAI (they lead the prompt) and on llama.cpp (the template
// renders them in array order), so an order that changes per request —
// builtinTools is a map, so ranging over it shuffled the builtins — broke
// prompt caching on EVERY turn of any command with MCP tools, and made the
// prefix-cache compaction summarizer (callSummarizerPrefix) unable to match
// the session's last request. The config's MCP tools keep their configured
// order; the builtins follow in name order.
func TestToolDefsForConfigOrderIsStable(t *testing.T) {
	fixtureServer := &MCPServer{
		Tools: []*mcp.Tool{{Name: "generate_image", Description: "Generate an image"}},
	}
	mcpServersMu.Lock()
	origServers := mcpServers
	mcpServers = map[string]*MCPServer{"img-mcp": fixtureServer}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	cfg := AIConfig{Name: "chat", MCPs: []string{"img-mcp"}, DetectImages: true}
	first := mustMarshalJSON(t, toolDefsForConfig(cfg))
	for i := 0; i < 50; i++ {
		require.JSONEq(t, string(first), string(mustMarshalJSON(t, toolDefsForConfig(cfg))),
			"tool serialization changed between calls")
	}

	var names []string
	for _, tool := range toolDefsForConfig(cfg) {
		require.NotNil(t, tool.Function)
		names = append(names, tool.Function.Name)
	}
	assert.Equal(t, []string{
		"generate_image", "ban_user", "check_ban_history", currentTimeToolName, "register_background_job", "view_image",
	}, names)

	// With the log tools opted in the clock tool is still ONE entry (it comes
	// from the builtins list; the log-tools branch must not add it again), and
	// disabled it leaves the list while the log tools stay.
	withLoggingEnabled(t, true)
	cfg.LogTools = boolPtr(true)
	assert.Equal(t, []string{
		"generate_image", "ban_user", "check_ban_history", currentTimeToolName, "register_background_job", "view_image", queryChannelLogsToolName, searchChannelLogsToolName,
	}, logToolNames(toolDefsForConfig(cfg)))
	cfg.DisabledBuiltinTools = []string{currentTimeToolName}
	assert.Equal(t, []string{
		"generate_image", "ban_user", "check_ban_history", "register_background_job", "view_image", queryChannelLogsToolName, searchChannelLogsToolName,
	}, logToolNames(toolDefsForConfig(cfg)))
}

func TestRegisterBackgroundJob_ServerNameAutoDetection(t *testing.T) {
	setupTestDB(t)
	setupTestJobManager(t)
	setupNoticesDefaults(t)

	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"generate_image_async":       "img-mcp-async",
		"enhance_and_generate_async": "img-mcp-async",
	}
	mcpServers = map[string]*MCPServer{"img-mcp-async": {}}
	mcpServersMu.Unlock()
	defer func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	}()

	verbose := false
	uid := ensureTestUser(t, "testnet", "testuser")
	cr := &chatRunner{
		cfg:      AIConfig{ToolVerbose: &verbose},
		network:  Network{Name: "testnet"},
		channel:  "#test",
		nick:     "test",
		logger:   logxi.New("test"),
		ctx:      context.Background(),
		outputCh: make(chan string, 20),
		userID:   uid,
	}

	sid, err := sessionMgr.CreateSession("testnet", "#test", uid, "testcmd", "testservice", "testmodel")
	require.NoError(t, err)
	cr.sessionID = sid

	t.Run("auto-detect server_name from tool_name", func(t *testing.T) {
		tc := ToolCall{
			ID:       "tc-auto",
			Function: FunctionCall{Name: "register_background_job", Arguments: `{"job_id":"j-auto","tool_name":"enhance_and_generate_async"}`},
		}
		turn := newTurnContext(sid, nil)
		cr.handleRegisterBackgroundJob(turn, tc)
		require.Len(t, turn.Messages(), 1)

		pj := PendingJob{}
		require.NoError(t, theDB.Where("job_id = ?", "j-auto").First(&pj).Error)
		assert.Equal(t, "img-mcp-async", pj.MCPServer, "server_name should be auto-detected")
	})

	t.Run("explicit server_name still works", func(t *testing.T) {
		tc := ToolCall{
			ID:       "tc-explicit",
			Function: FunctionCall{Name: "register_background_job", Arguments: `{"job_id":"j-explicit","tool_name":"enhance_and_generate_async","server_name":"img-mcp-async"}`},
		}
		turn := newTurnContext(sid, nil)
		cr.handleRegisterBackgroundJob(turn, tc)
		require.Len(t, turn.Messages(), 1)

		pj := PendingJob{}
		require.NoError(t, theDB.Where("job_id = ?", "j-explicit").First(&pj).Error)
		assert.Equal(t, "img-mcp-async", pj.MCPServer, "server_name should match explicit value")
	})

	t.Run("unknown tool_name returns error", func(t *testing.T) {
		tc := ToolCall{
			ID:       "tc-unknown",
			Function: FunctionCall{Name: "register_background_job", Arguments: `{"job_id":"j-unknown","tool_name":"nonexistent_tool"}`},
		}
		turn := newTurnContext(sid, nil)
		cr.handleRegisterBackgroundJob(turn, tc)
		require.Len(t, turn.Messages(), 1)
		assert.Contains(t, turn.Messages()[0].Content, "error: could not determine MCP server")
	})

	t.Run("missing job_id returns error", func(t *testing.T) {
		tc := ToolCall{
			ID:       "tc-nojob",
			Function: FunctionCall{Name: "register_background_job", Arguments: `{"tool_name":"enhance_and_generate_async"}`},
		}
		turn := newTurnContext(sid, nil)
		cr.handleRegisterBackgroundJob(turn, tc)
		require.Len(t, turn.Messages(), 1)
		assert.Contains(t, turn.Messages()[0].Content, "error: job_id and tool_name are required")
	})

	t.Run("missing tool_name returns error", func(t *testing.T) {
		tc := ToolCall{
			ID:       "tc-notool",
			Function: FunctionCall{Name: "register_background_job", Arguments: `{"job_id":"j1"}`},
		}
		turn := newTurnContext(sid, nil)
		cr.handleRegisterBackgroundJob(turn, tc)
		require.Len(t, turn.Messages(), 1)
		assert.Contains(t, turn.Messages()[0].Content, "error: job_id and tool_name are required")
	})

	t.Run("empty server_name triggers auto-detect", func(t *testing.T) {
		tc := ToolCall{
			ID:       "tc-emptyserver",
			Function: FunctionCall{Name: "register_background_job", Arguments: `{"job_id":"j-emptyserver","tool_name":"enhance_and_generate_async","server_name":""}`},
		}
		turn := newTurnContext(sid, nil)
		cr.handleRegisterBackgroundJob(turn, tc)
		require.Len(t, turn.Messages(), 1)

		pj := PendingJob{}
		require.NoError(t, theDB.Where("job_id = ?", "j-emptyserver").First(&pj).Error)
		assert.Equal(t, "img-mcp-async", pj.MCPServer, "empty server_name should trigger auto-detect")
	})
}

// TestRegisterBackgroundJobReturnSignal pins the handler's success-only
// signal at the unit level: every error path returns false (no monitor
// exists, nothing will ever arrive — an empty final after one must keep the
// correction machinery) and the benign already-registered duplicate returns
// true (the earlier register's monitor guarantees the delivery). The
// actual-registration fall-through and the inline-result branch are
// timing-dependent (the 500ms window vs monitor resolution) and are covered
// by the runTurn integration tests: fall-through via the stalled-pending
// fixture, inline delivery by its absence.
func TestRegisterBackgroundJobReturnSignal(t *testing.T) {
	setupTestDB(t)
	setupTestJobManager(t)
	setupNoticesDefaults(t)

	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"enhance_and_generate_async": "img-mcp-async",
	}
	mcpServers = map[string]*MCPServer{"img-mcp-async": {}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	verbose := false
	sid := createTestSession(t, "testnet", "#dup", "dupnick", "testcmd", "svc", "m")
	newRunner := func() *chatRunner {
		logger := logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
		return &chatRunner{
			cfg:       AIConfig{ToolVerbose: &verbose},
			network:   Network{Name: "testnet"},
			channel:   "#dup",
			nick:      "dupnick",
			logger:    logger,
			ctx:       context.Background(),
			outputCh:  make(chan string, 8),
			sessionID: sid,
		}
	}
	regCall := func(id, args string) ToolCall {
		return ToolCall{ID: id, Function: FunctionCall{Name: "register_background_job", Arguments: args}}
	}

	// The benign duplicate: seed the job exactly the way a prior
	// successful register would have, with a monitor that never resolves
	// (cancelled and drained by setupTestJobManager's cleanup).
	dupEntry := &jobEntry[asyncJobPayload]{
		jobID:   "j-seeded",
		payload: asyncJobPayload{sessionID: sid, inlineResultCh: make(chan string)},
	}
	require.True(t, asyncJobMgr.register(dupEntry, func(ctx context.Context, e *jobEntry[asyncJobPayload]) {
		<-ctx.Done()
	}))

	tests := []struct {
		name       string
		noSession  bool
		call       ToolCall
		wantSignal bool
		wantMsg    string
	}{
		{
			name:       "unparseable arguments",
			call:       regCall("tc-bad", `{invalid`),
			wantSignal: false,
			wantMsg:    "error: failed to parse arguments",
		},
		{
			name:       "missing job_id",
			call:       regCall("tc-nojob", `{"tool_name":"enhance_and_generate_async"}`),
			wantSignal: false,
			wantMsg:    "error: job_id and tool_name are required",
		},
		{
			name:       "missing tool_name",
			call:       regCall("tc-notool", `{"job_id":"j1"}`),
			wantSignal: false,
			wantMsg:    "error: job_id and tool_name are required",
		},
		{
			name:       "unknown tool_name — no server resolves",
			call:       regCall("tc-unknown", `{"job_id":"j-unknown","tool_name":"nonexistent_tool"}`),
			wantSignal: false,
			wantMsg:    "error: could not determine MCP server",
		},
		{
			name:       "no active session",
			noSession:  true,
			call:       regCall("tc-nosess", `{"job_id":"j-nosess","tool_name":"enhance_and_generate_async"}`),
			wantSignal: false,
			wantMsg:    "error: no active session",
		},
		{
			name:       "already registered — benign duplicate keeps the signal true",
			call:       regCall("tc-dup", `{"job_id":"j-seeded","tool_name":"enhance_and_generate_async"}`),
			wantSignal: true,
			wantMsg:    "Job already registered and being monitored",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := newRunner()
			if tt.noSession {
				cr.sessionID = 0
			}
			turn := newTurnContext(sid, nil)
			got := cr.handleRegisterBackgroundJob(turn, tt.call)
			assert.Equal(t, tt.wantSignal, got)
			require.Len(t, turn.Messages(), 1)
			assert.Contains(t, turn.Messages()[0].Content, tt.wantMsg)
		})
	}
}

// TestRegisterBackgroundJobResultNamesNotice pins the register result's
// model-facing contract (prod session 3179: the result said only "Job
// registered. You will receive the result when it completes." — at the
// register decision point the model had no job id to match the eventual
// injection against and no concrete shape of the incoming notice; the
// waitinstr named the marker only in the tool DESCRIPTION, never in the
// result): every terminal success branch names the delivery notice —
// character-for-character against jobManager.go's marker, em dash
// included, stopping before ". Result:" — with THIS job's tool name and
// id interpolated. The duplicate branch is asserted here because it needs
// no 500ms inline window; the fresh branch's text is the same builder and
// is covered end-to-end by TestRunTurnEmptyAcceptedAfterDuplicateRegister
// (the stalled-pending fixture walks the real fall-through).
func TestRegisterBackgroundJobResultNamesNotice(t *testing.T) {
	setupTestDB(t)
	setupTestJobManager(t)
	setupNoticesDefaults(t)

	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"enhance_and_generate_async": "img-mcp-async",
	}
	mcpServers = map[string]*MCPServer{"img-mcp-async": {}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	verbose := false
	sid := createTestSession(t, "testnet", "#dup", "dupnick", "testcmd", "svc", "m")
	cr := &chatRunner{
		cfg:       AIConfig{ToolVerbose: &verbose},
		network:   Network{Name: "testnet"},
		channel:   "#dup",
		nick:      "dupnick",
		logger:    logxi.New("test"),
		ctx:       context.Background(),
		outputCh:  make(chan string, 8),
		sessionID: sid,
	}
	cr.logger.SetLevel(logxi.LevelAll)

	// Seed the job exactly the way a prior successful register would have
	// so the handler takes the duplicate branch (fast — no inline window).
	dupEntry := &jobEntry[asyncJobPayload]{
		jobID:   "j-seeded",
		payload: asyncJobPayload{sessionID: sid, inlineResultCh: make(chan string)},
	}
	require.True(t, asyncJobMgr.register(dupEntry, func(ctx context.Context, e *jobEntry[asyncJobPayload]) {
		<-ctx.Done()
	}))

	turn := newTurnContext(sid, nil)
	cr.handleRegisterBackgroundJob(turn, ToolCall{
		ID:       "tc-dup",
		Function: FunctionCall{Name: "register_background_job", Arguments: `{"job_id":"j-seeded","tool_name":"enhance_and_generate_async"}`},
	})
	require.Len(t, turn.Messages(), 1)
	got := turn.Messages()[0].Content

	assert.Contains(t, got, "Job already registered and being monitored")
	// The marker must match jobManager.go's delivery prefix exactly, with
	// the duplicate's OWN coordinates — the model can bind the eventual
	// injection to this job and never mistake other input for it.
	assert.Contains(t, got, "[System: Background task completed — tool: enhance_and_generate_async, job: j-seeded")
	assert.Contains(t, got, "do not poll", "the result reiterates the no-poll instruction at the decision point")
}

func TestCheckEmptyRetry(t *testing.T) {
	setupNoticesDefaults(t)

	tests := []struct {
		name            string
		content         string
		parts           reasoningParts
		emptyRetries    int
		maxEmptyRetries int
		wantRetry       bool
		wantContent     string
		wantOutput      []string
		wantNotOutput   []string
	}{
		{
			name:            "content present, no retry",
			content:         "hello",
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "hello",
		},
		{
			name:            "both empty, retries remaining",
			emptyRetries:    0,
			maxEmptyRetries: 3,
			wantRetry:       true,
			wantContent:     "",
		},
		{
			name:            "both empty, max retries reached",
			emptyRetries:    3,
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "...",
			// the user must be told the turn failed instead of
			// silently waiting for a reply that already died
			wantOutput: []string{"empty response from model after 4 attempt(s)"},
		},
		{
			name:            "reasoning content only, retries remaining",
			parts:           reasoningParts{Content: "let me think about this"},
			emptyRetries:    0,
			maxEmptyRetries: 3,
			wantRetry:       true,
			wantContent:     "",
		},
		{
			name:            "reasoning content only, max retries reached",
			parts:           reasoningParts{Content: "let me think about this"},
			emptyRetries:    3,
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "...",
			// explanation notice + the reasoning content itself
			wantOutput: []string{"reasoning channel", "let me think about this"},
		},
		{
			name:            "reasoning content only, zero max retries",
			parts:           reasoningParts{Content: "thinking..."},
			emptyRetries:    0,
			maxEmptyRetries: 0,
			wantRetry:       false,
			wantContent:     "...",
			wantOutput:      []string{"reasoning channel", "thinking..."},
		},
		{
			name: "summary only, max retries reached — display falls back to summary",
			parts: reasoningParts{
				Summary: "the summarized thinking",
			},
			emptyRetries:    3,
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "...",
			wantOutput:      []string{"reasoning channel", "the summarized thinking"},
		},
		{
			name: "content and summary, max retries reached — content preferred",
			parts: reasoningParts{
				Content: "the real stranded answer",
				Summary: "the summarized thinking",
			},
			emptyRetries:    3,
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "...",
			wantOutput:      []string{"reasoning channel", "the real stranded answer"},
			wantNotOutput:   []string{"the summarized thinking"},
		},
		{
			name:            "both empty, zero max retries",
			emptyRetries:    0,
			maxEmptyRetries: 0,
			wantRetry:       false,
			wantContent:     "...",
			wantOutput:      []string{"empty response from model after 1 attempt(s)"},
		},
		{
			name:            "content present with reasoning, no retry",
			content:         "here is my answer",
			parts:           reasoningParts{Content: "let me think"},
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "here is my answer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outputCh := make(chan string, 8)
			cr := &chatRunner{
				logger:   logxi.New("test"),
				ctx:      context.Background(),
				outputCh: outputCh,
				network:  Network{Name: "testnet"},
				channel:  "#test",
			}
			cr.logger.SetLevel(logxi.LevelAll)

			retry, content := cr.checkEmptyRetry(tt.content, tt.parts, tt.emptyRetries, tt.maxEmptyRetries)
			assert.Equal(t, tt.wantRetry, retry)
			assert.Equal(t, tt.wantContent, content)

			if len(tt.wantOutput) == 0 {
				// Negative cases: a spurious notice on a healthy or
				// still-retrying response would be a regression.
				assert.Empty(t, drainOutput(t, outputCh, 1, 50*time.Millisecond),
					"no IRC output expected for this case")
				return
			}
			lines := drainOutput(t, outputCh, len(tt.wantOutput), 100*time.Millisecond)
			require.Len(t, lines, len(tt.wantOutput), "unexpected IRC output: %q", lines)
			for i, want := range tt.wantOutput {
				assert.Contains(t, lines[i], want)
			}
			joined := strings.Join(lines, "\n")
			for _, notWant := range tt.wantNotOutput {
				assert.NotContains(t, joined, notWant)
			}
		})
	}
}

// TestCheckEmptyRetryDeliveryPending pins the accepted-silent branch of
// checkEmptyRetry: while a background-job delivery is pending
// (register_background_job succeeded this turn), an empty final response is
// EARLY, not dead — the async delivery is the answer vehicle — so the empty is
// accepted with the "..." sentinel and none of the registerless correction
// machinery fires: no retry, no exhaustion notice, no reasoning dump, no
// turn rows. Production session 1898 showed the "Respond again now"
// correction producing verbatim parroting on exactly this shape.
func TestCheckEmptyRetryDeliveryPending(t *testing.T) {
	setupNoticesDefaults(t)

	tests := []struct {
		name            string
		deliveryPending bool
		content         string
		parts           reasoningParts
		emptyRetries    int
		maxEmptyRetries int
		wantRetry       bool
		wantContent     string
	}{
		{
			name:            "delivery pending, empty content — accepted",
			deliveryPending: true,
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "...",
		},
		{
			name:            "no delivery pending, empty content, retries remaining — correction machinery intact",
			deliveryPending: false,
			emptyRetries:    0,
			maxEmptyRetries: 3,
			wantRetry:       true,
			wantContent:     "",
		},
		{
			name:            "delivery pending, content present — gate never fires",
			deliveryPending: true,
			content:         "the task is underway",
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "the task is underway",
		},
		{
			name:            "delivery pending, empty, retries exhausted position — still accepted, gate precedes exhaustion",
			deliveryPending: true,
			parts:           reasoningParts{Content: "the stranded answer"},
			emptyRetries:    3,
			maxEmptyRetries: 3,
			wantRetry:       false,
			wantContent:     "...",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outputCh := make(chan string, 8)
			cr := &chatRunner{
				logger:          logxi.New("test"),
				ctx:             context.Background(),
				outputCh:        outputCh,
				network:         Network{Name: "testnet"},
				channel:         "#test",
				deliveryPending: tt.deliveryPending,
			}
			cr.logger.SetLevel(logxi.LevelAll)

			turn := newTurnContext(0, []ChatMessage{{Role: RoleUser, Content: "make me an image"}})
			rowsBefore := len(turn.Messages())

			retry, content := cr.checkEmptyRetry(tt.content, tt.parts, tt.emptyRetries, tt.maxEmptyRetries)
			assert.Equal(t, tt.wantRetry, retry)
			assert.Equal(t, tt.wantContent, content)
			assert.Len(t, turn.Messages(), rowsBefore,
				"checkEmptyRetry must add no turn rows; a false retry return means the caller never injects the correction")

			// No notice, no reasoning dump — including on the exhausted
			// row, where the registerless path would have sent both, and
			// on the reasoning-bearing row, where the reasoning would
			// have been displayed.
			assert.Empty(t, drainOutput(t, outputCh, 1, 50*time.Millisecond),
				"no IRC output expected while a delivery is pending")
		})
	}
}

// newEmptyRetryTurnRunner builds a chatRunner against a stub chat-completions
// server that replies with the given bodies in order (repeating the last one
// when exhausted), recording every request body it received.
func newEmptyRetryTurnRunner(t *testing.T, bodies []string, requests *[]string, outputCh chan string) *chatRunner {
	t.Helper()
	var mu sync.Mutex
	seq := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		idx := seq
		if idx >= len(bodies) {
			idx = len(bodies) - 1
		}
		seq++
		*requests = append(*requests, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, bodies[idx])
	}))
	t.Cleanup(server.Close)

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	return &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, RetryOnEmpty: intPtr(1)},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
}

// TestRunTurnEmptyResponseRetryInjectsCorrection verifies the retry carries a
// self-correction instruction the model can act on: the first response is
// reasoning-only (the production failure mode), and the retry must both tell
// the model what went wrong and succeed normally — with the correction
// persisted to the session exactly once (design D7: DB parity with what the
// API saw + standing guidance for later turns).
func TestRunTurnEmptyResponseRetryInjectsCorrection(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	var requests []string
	outputCh := make(chan string, 8)
	cr := newEmptyRetryTurnRunner(t, []string{
		// attempt 1: empty content, answer stranded in the reasoning field
		`{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning":"call poison control"},"finish_reason":"stop"}]}`,
		// attempt 2: proper answer
		`{"id":"cmpl-2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"here is the real answer"},"finish_reason":"stop"}]}`,
	}, &requests, outputCh)
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	require.Len(t, requests, 2, "expected one retry, got %d requests", len(requests))
	assert.Contains(t, requests[1], "EMPTY response", "retry request must carry the correction, got: %s", requests[1])
	assert.Contains(t, requests[1], "reasoning channel", "correction must name the reasoning-channel failure mode")
	assert.NotContains(t, requests[0], "EMPTY response", "first request must not carry a correction")

	lines := drainOutput(t, outputCh, 4, time.Second)
	require.NotEmpty(t, lines, "user must see the successful answer")
	assert.Contains(t, strings.Join(lines, "\n"), "here is the real answer")
	assert.NotContains(t, strings.Join(lines, "\n"), "reasoning channel", "no failure notice expected on a successful retry")

	// D7: the correction persists — the stored session is exactly what
	// the API saw, and the standing nudge keeps steering later turns.
	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	corrections := 0
	for _, msg := range final {
		if strings.Contains(msg.Content, "Your previous response was rejected") {
			corrections++
			assert.Equal(t, RoleSystem, msg.Role, "default Knob 1 payload role")
		}
	}
	assert.Equal(t, 1, corrections, "exactly one correction row may persist, got %d: %+v", corrections, final)
	assert.Equal(t, "here is the real answer", final[len(final)-1].Content)
}

// TestRunTurnEmptyResponseExhaustedShowsReasoningToUser verifies the
// user-facing failure path: when every attempt strands the answer in the
// reasoning channel, the user gets an explanatory notice plus the reasoning
// content itself, and the reasoning is NOT accepted as the assistant reply.
func TestRunTurnEmptyResponseExhaustedShowsReasoningToUser(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	var requests []string
	outputCh := make(chan string, 8)
	cr := newEmptyRetryTurnRunner(t, []string{
		`{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning":"first attempt reasoning"},"finish_reason":"stop"}]}`,
		`{"id":"cmpl-2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning":"the answer is forty-two"},"finish_reason":"stop"}]}`,
	}, &requests, outputCh)
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	require.Len(t, requests, 2, "expected initial attempt + 1 retry, got %d", len(requests))
	assert.Contains(t, requests[1], "EMPTY response", "retry must carry the correction")

	lines := drainOutput(t, outputCh, 6, time.Second)
	joined := strings.Join(lines, "\n")
	assert.Contains(t, joined, "reasoning channel", "explanation notice expected, got %q", lines)
	// The LAST attempt's reasoning is shown — that is the model's most
	// recent word, exactly like the pre-existing reasoning log line.
	assert.Contains(t, joined, "the answer is forty-two")
	assert.NotContains(t, joined, "first attempt reasoning")

	// The stored reply stays the "..." sentinel — reasoning is not a reply.
	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "...", last.Content)
}

// TestRunTurnEmptyResponseExhaustedNoReasoning verifies the plain-empty
// exhaustion path tells the user the turn failed (previously the user was
// left waiting with no feedback at all).
func TestRunTurnEmptyResponseExhaustedNoReasoning(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	var requests []string
	outputCh := make(chan string, 8)
	cr := newEmptyRetryTurnRunner(t, []string{
		`{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`,
	}, &requests, outputCh)
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	lines := drainOutput(t, outputCh, 4, time.Second)
	assert.Contains(t, strings.Join(lines, "\n"), "empty response from model after", "failure notice expected, got %q", lines)
	assert.Contains(t, strings.Join(lines, "\n"), "retries exhausted", "notice must state retries were exhausted")
}

// TestRunTurnEmptyResponseExhaustedSummaryOnly verifies the OpenRouter
// reasoning_details exhaustion path end to end: summary-only details (no
// reasoning.text entries) are captured into the Summary slot alone, the
// user is told via the reasoning_only notice, and the summary is displayed
// as the fallback (no content was captured). The per-field fallback itself
// (a higher-priority Content source not hiding the details' summary) is
// pinned by TestRunTurnStreamSplitReasoningCapture.
func TestRunTurnEmptyResponseExhaustedSummaryOnly(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	var requests []string
	outputCh := make(chan string, 8)
	cr := newEmptyRetryTurnRunner(t, []string{
		`{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_details":[{"type":"reasoning.summary","summary":"the summarized answer"}]},"finish_reason":"stop"}]}`,
	}, &requests, outputCh)
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	lines := drainOutput(t, outputCh, 6, time.Second)
	joined := strings.Join(lines, "\n")
	assert.Contains(t, joined, "reasoning channel", "explanation notice expected, got %q", lines)
	assert.Contains(t, joined, "the summarized answer",
		"summary-only capture must display the summary as the fallback")

	// The stored row carries the summary in its own slot and the sentinel
	// stays the reply (a summary is not the thinking, not the reply).
	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "...", last.Content)
	assert.Empty(t, last.ReasoningContent, "no reasoning.text detail means no content captured")
	assert.Equal(t, "the summarized answer", last.ReasoningSummary)
}

// stallMCPPendingWait installs a fake pending MCP retry-loop entry whose
// attempt counter never advances, so tool-name misses (wait_for_job against
// these fixtures) block inside waitForPendingMCPTool until their context is
// cancelled. That pins a register's monitor goroutine in the "still waiting"
// state past the handler's 500ms inline window: without the stall the
// fixture's fail-fast monitor resolves within microseconds and its error
// text is delivered INLINE — a genuinely different (and correctly false)
// handler outcome, since the delivery already happened. Restored on
// cleanup; the stalled monitor is unblocked by setupTestJobManager's cancel
// (or its next poll after the restore) and drained by its wg.Wait.
func stallMCPPendingWait(t *testing.T) {
	t.Helper()
	mcpRetryMu.Lock()
	orig := mcpPending
	mcpPending = map[string]*mcpPendingServer{
		"img-mcp-async-connecting": {nudge: make(chan struct{}, 1)},
	}
	mcpRetryMu.Unlock()
	t.Cleanup(func() {
		mcpRetryMu.Lock()
		mcpPending = orig
		mcpRetryMu.Unlock()
	})
}

// TestRunTurnEmptyAcceptedWhenDeliveryPending verifies the production
// session-1898 shape end to end on the non-streaming chat path: the model's
// only act is a successful register_background_job, the follow-up response
// comes back EMPTY (answer stranded in reasoning), and the turn accepts the
// empty — the async delivery is the answer vehicle — instead of injecting
// the correction that taught the model to parrot itself verbatim.
func TestRunTurnEmptyAcceptedWhenDeliveryPending(t *testing.T) {
	setupTestDB(t)
	setupTestJobManager(t)
	setupNoticesDefaults(t)

	// register_background_job auto-detects its MCP server from the tool
	// map; seed the fixture the way TestRegisterBackgroundJob_ServerNameAutoDetection
	// does so handleRegisterBackgroundJob succeeds against "img-mcp-async"
	// (an empty server is enough — the register itself needs no I/O).
	//
	// The stall is load-bearing: it parks the spawned monitor's wait_for_job
	// lookup so the handler's 500ms inline window EXPIRES and the register
	// reports the truthful "delivery pending" signal this test exercises.
	// Without it the fail-fast monitor delivers its error text inline (a
	// completed delivery — signal false) and the empty final would correctly
	// keep the correction machinery.
	stallMCPPendingWait(t)
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"enhance_and_generate_async": "img-mcp-async",
	}
	mcpServers = map[string]*MCPServer{"img-mcp-async": {}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "make me a picture"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	var requests []string
	outputCh := make(chan string, 8)
	cr := newEmptyRetryTurnRunner(t, []string{
		// attempt 1: the register tool call (empty content alongside it)
		`{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_reg","type":"function","function":{"name":"register_background_job","arguments":"{\"job_id\":\"j-pending\",\"tool_name\":\"enhance_and_generate_async\"}"}}]},"finish_reason":"tool_calls"}]}`,
		// attempt 2 (tool-result continuation): EMPTY final, answer
		// stranded in the reasoning field — accepted, no retry
		`{"id":"cmpl-2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning":"image job started, will deliver when done"},"finish_reason":"stop"}]}`,
	}, &requests, outputCh)
	verbose := false
	cr.cfg.ToolVerbose = &verbose
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	// The fake server saw the register iteration and the empty final —
	// and NOTHING for the empty: no retry request.
	require.Len(t, requests, 2, "empty final must not trigger a retry request while a delivery is pending, got %d requests", len(requests))
	assert.NotContains(t, requests[1], "EMPTY response", "no correction may be injected while a delivery is pending")
	assert.True(t, cr.deliveryPending, "a successful register whose monitor is still waiting must set deliveryPending")

	// No correction row in the stored history — the registerless D7
	// persistence would keep teaching the parrot pattern to later turns.
	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	for _, msg := range final {
		assert.NotContains(t, msg.Content, "Your previous response was rejected",
			"no empty-response correction may be stored while a delivery is pending")
	}
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "...", last.Content, "the accepted empty stores the sentinel, never sent to IRC")

	// Nothing reached IRC: no exhaustion notice, no reasoning dump (the
	// register tool-call notice is silenced via ToolVerbose=false).
	assert.Empty(t, drainOutput(t, outputCh, 1, 50*time.Millisecond),
		"accepted empty must produce no IRC output")
}

// TestRunTurnEmptyResponseRetryAfterFailedRegister pins the truthfulness the
// deliveryPending signal bought: a register_background_job call that FAILS
// (unknown tool_name → error tool result; no monitor ever spawns) must NOT
// set deliveryPending, so the empty final that follows is a dead empty and
// the registerless correction machinery fires exactly as if no register had
// been attempted — retry request observed, correction injected and
// persisted, good retry answer delivered. Under the pre-fix unconditional
// signal this shape was silently accepted: permanent silence for the turn.
func TestRunTurnEmptyResponseRetryAfterFailedRegister(t *testing.T) {
	setupTestDB(t)
	setupTestJobManager(t)
	setupNoticesDefaults(t)

	// Tool map WITHOUT any entry for the register's tool_name: the
	// register resolves its server from this map (fast lookup — no pending
	// wait involved) and fails before any monitor or DB row exists, so no
	// stall is needed: nothing is spawned to stall.
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"enhance_and_generate_async": "img-mcp-async",
	}
	mcpServers = map[string]*MCPServer{"img-mcp-async": {}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "make me a picture"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	var requests []string
	outputCh := make(chan string, 8)
	cr := newEmptyRetryTurnRunner(t, []string{
		// attempt 1: a register tool call that FAILS (unknown tool_name —
		// nothing maps it to a server)
		`{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_reg_fail","type":"function","function":{"name":"register_background_job","arguments":"{\"job_id\":\"j-fail\",\"tool_name\":\"nonexistent_tool\"}"}}]},"finish_reason":"tool_calls"}]}`,
		// attempt 2 (continuation after the error tool result): EMPTY
		// final — dead, not early: nothing will ever arrive
		`{"id":"cmpl-2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning":"the register failed, what now"},"finish_reason":"stop"}]}`,
		// attempt 3 (retry): proper answer
		`{"id":"cmpl-3","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"here is the real answer"},"finish_reason":"stop"}]}`,
	}, &requests, outputCh)
	verbose := false
	cr.cfg.ToolVerbose = &verbose
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	// The failed register must not buy silence: the empty final triggered
	// the correction retry, mirroring the registerless pin's assertions.
	require.Len(t, requests, 3, "empty final after a FAILED register must trigger the correction retry, got %d requests", len(requests))
	assert.NotContains(t, requests[1], "EMPTY response", "the empty's own request carries no correction yet")
	assert.Contains(t, requests[2], "EMPTY response", "retry request must carry the correction")
	assert.Contains(t, requests[2], "reasoning channel", "correction must name the reasoning-channel failure mode")

	// The model saw the register's error tool result in the continuation.
	assert.Contains(t, requests[1], "could not determine MCP server", "the register's error tool result must reach the model")

	// The signal stayed false for the whole turn.
	assert.False(t, cr.deliveryPending, "a failed register must not set deliveryPending")

	// D7: exactly one correction row persists; the good retry answer is
	// the final stored reply and reaches the user.
	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	corrections := 0
	for _, msg := range final {
		if strings.Contains(msg.Content, "Your previous response was rejected") {
			corrections++
		}
	}
	assert.Equal(t, 1, corrections, "exactly one correction row may persist, got %d", corrections)
	assert.Equal(t, "here is the real answer", final[len(final)-1].Content)

	lines := drainOutput(t, outputCh, 4, time.Second)
	require.NotEmpty(t, lines, "user must see the successful retry answer")
	assert.Contains(t, strings.Join(lines, "\n"), "here is the real answer")
}

// TestRunTurnEmptyAcceptedAfterDuplicateRegister pins the benign-duplicate
// arm of the truthful signal: when the model registers the SAME job twice in
// one turn, the second call hits the "Job already registered"
// short-circuit and still reports delivery pending — the FIRST register's
// monitor guarantees the delivery — so the empty final after it is accepted
// exactly like a fresh register's. Both register calls ride one assistant
// message (the common multi-tool-call shape).
func TestRunTurnEmptyAcceptedAfterDuplicateRegister(t *testing.T) {
	setupTestDB(t)
	setupTestJobManager(t)
	setupNoticesDefaults(t)

	// Same fixture as TestRunTurnEmptyAcceptedWhenDeliveryPending: the
	// stall keeps the FIRST register's monitor waiting past the 500ms
	// inline window (its fall-through is the true "delivery pending"
	// signal); the duplicate then short-circuits on asyncJobMgr.contains.
	stallMCPPendingWait(t)
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"enhance_and_generate_async": "img-mcp-async",
	}
	mcpServers = map[string]*MCPServer{"img-mcp-async": {}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "make me a picture"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	regArgs := `{"job_id":"j-dup","tool_name":"enhance_and_generate_async"}`
	var requests []string
	outputCh := make(chan string, 8)
	cr := newEmptyRetryTurnRunner(t, []string{
		// attempt 1: the SAME job registered twice in one tool-call batch
		fmt.Sprintf(`{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_dup_a","type":"function","function":{"name":"register_background_job","arguments":%q}},{"id":"call_dup_b","type":"function","function":{"name":"register_background_job","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, regArgs, regArgs),
		// attempt 2 (continuation): EMPTY final — accepted, the first
		// register's monitor guarantees the delivery
		`{"id":"cmpl-2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning":"image job started, will deliver when done"},"finish_reason":"stop"}]}`,
	}, &requests, outputCh)
	verbose := false
	cr.cfg.ToolVerbose = &verbose
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	// The empty final was accepted: no retry request, no correction.
	require.Len(t, requests, 2, "empty final after a duplicate register must not trigger a retry, got %d requests", len(requests))
	assert.NotContains(t, requests[1], "EMPTY response", "no correction may be injected while a delivery is pending")
	assert.True(t, cr.deliveryPending, "the duplicate register must still set deliveryPending")

	// Both tool results reached the model: the real registration
	// confirmation and the benign duplicate notice. Each names the
	// delivery notice with its own coordinates — see
	// TestRegisterBackgroundJobResultNamesNotice. (The two-fragment split
	// sidesteps the request body's JSON escaping of the marker's quotes.)
	assert.Contains(t, requests[1], `Job registered (job: j-dup). The result will arrive automatically as a notice beginning with`)
	assert.Contains(t, requests[1], `[System: Background task completed — tool: enhance_and_generate_async, job: j-dup`)
	assert.Contains(t, requests[1], `Job already registered and being monitored (job: j-dup). The result will arrive automatically as a notice beginning with`)
	assert.Contains(t, requests[1], "do not poll for it, and never write that notice yourself.")

	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	for _, msg := range final {
		assert.NotContains(t, msg.Content, "Your previous response was rejected",
			"no empty-response correction may be stored while a delivery is pending")
	}
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "...", last.Content, "the accepted empty stores the sentinel, never sent to IRC")
	assert.Empty(t, drainOutput(t, outputCh, 1, 50*time.Millisecond),
		"accepted empty must produce no IRC output")
}

// TestAddEmptyResponseCorrection pins the correction shape (guidance
// Knob 1 payload role — system by default, user/developer when configured;
// Knob 2 suffix appended for anthropic-class models), persistence (D7 —
// rows go through turn.Add and reach the session store), and the
// back-to-back dedupe: one nudge per failure shape per turn.
func TestAddEmptyResponseCorrection(t *testing.T) {
	setupTestDB(t)
	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	turn := newTurnContext(sid, nil)
	turn.Add(ChatMessage{Role: RoleUser, Content: "real"})

	newRunner := func(cfg AIConfig) *chatRunner {
		logger := logxi.New("test")
		logger.SetLevel(logxi.LevelAll)
		return &chatRunner{cfg: cfg, logger: logger}
	}

	t.Run("default role system, no suffix for plain models", func(t *testing.T) {
		cr := newRunner(AIConfig{Model: "qwen3"})
		cr.addEmptyResponseCorrection(turn, reasoningParts{Content: "some reasoning"})
		require.Len(t, turn.Messages(), 2) // real + correction
		c := turn.Messages()[1]
		assert.Equal(t, RoleSystem, c.Role)
		assert.Contains(t, c.Content, "reasoning")
		assert.Contains(t, c.Content, "automated notice", "correction must be marked as not-from-the-user")

		// identical repeat collapses (in-turn dedupe)
		cr.addEmptyResponseCorrection(turn, reasoningParts{Content: "more reasoning"})
		require.Len(t, turn.Messages(), 2)

		// different failure shape earns its own nudge, and its repeat collapses
		cr.addEmptyResponseCorrection(turn, reasoningParts{})
		require.Len(t, turn.Messages(), 3)
		assert.Contains(t, turn.Messages()[2].Content, "completely empty")
		cr.addEmptyResponseCorrection(turn, reasoningParts{})
		require.Len(t, turn.Messages(), 3)

		// D7: correction rows persist to the session store
		stored, err := sessionMgr.GetMessages(sid)
		require.NoError(t, err)
		require.Len(t, stored, 3, "correction rows must persist (design D7)")
		assert.Equal(t, RoleSystem, stored[1].Role)
		assert.Contains(t, stored[1].Content, "Your previous response was rejected")
		assert.Equal(t, RoleSystem, stored[2].Role)
	})

	t.Run("anthropic model gets the knob 2 user suffix", func(t *testing.T) {
		sid2 := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "anthropic/claude-4")
		turn2 := newTurnContext(sid2, nil)
		turn2.Add(ChatMessage{Role: RoleUser, Content: "q"})
		cr := newRunner(AIConfig{Model: "anthropic/claude-4"})

		cr.addEmptyResponseCorrection(turn2, reasoningParts{})
		require.Len(t, turn2.Messages(), 3) // user + system payload + user suffix
		assert.Equal(t, RoleSystem, turn2.Messages()[1].Role)
		assert.Equal(t, RoleUser, turn2.Messages()[2].Role)
		assert.Equal(t, correctionUserSuffix, turn2.Messages()[2].Content)

		// dedupe covers payload+suffix tail
		cr.addEmptyResponseCorrection(turn2, reasoningParts{})
		require.Len(t, turn2.Messages(), 3)
	})

	t.Run("explicit false suppresses even anthropic suffix", func(t *testing.T) {
		turn3 := newTurnContext(0, nil)
		cr := newRunner(AIConfig{Model: "anthropic/claude-4", NeedsUserSuffix: boolPtr(false)})
		cr.addEmptyResponseCorrection(turn3, reasoningParts{})
		require.Len(t, turn3.Messages(), 1)
		assert.Equal(t, RoleSystem, turn3.Messages()[0].Role)
	})

	t.Run("user payload role gets no suffix", func(t *testing.T) {
		turn4 := newTurnContext(0, nil)
		cr := newRunner(AIConfig{Model: "anthropic/claude-4", InjectionRole: RoleUser})
		cr.addEmptyResponseCorrection(turn4, reasoningParts{})
		require.Len(t, turn4.Messages(), 1)
		assert.Equal(t, RoleUser, turn4.Messages()[0].Role)
	})
}

// TestRunTurnStreamEmptyResponseRetry verifies the streaming chat
// completions retry path: a reasoning-only stream (deltas carry
// reasoning_content but never content) triggers a retry whose request
// carries the self-correction, and a good second stream reaches the user.
func TestRunTurnStreamEmptyResponseRetry(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	reasoningOnlyStream := chunk(`{"role":"assistant","reasoning_content":"answer stranded in reasoning"}`, `null`) +
		chunk(`{}`, `"stop"`) + "data: [DONE]\n\n"
	goodStream := chunk(`{"role":"assistant","content":"streamed answer"}`, `null`) +
		chunk(`{}`, `"stop"`) + "data: [DONE]\n\n"

	var requests []string
	var mu sync.Mutex
	seq := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		idx := seq
		if idx > 1 {
			idx = 1
		}
		seq++
		requests = append(requests, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if idx == 0 {
			fmt.Fprint(w, reasoningOnlyStream)
			return
		}
		fmt.Fprint(w, goodStream)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, RetryOnEmpty: intPtr(1), Streaming: true, StreamTimeout: 5 * time.Second},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 2, "expected one retry, got %d requests", len(requests))
	assert.NotContains(t, requests[0], "EMPTY response")
	assert.Contains(t, requests[1], "EMPTY response", "streaming retry must carry the correction")
	assert.Contains(t, requests[1], "reasoning channel")

	lines := drainOutput(t, outputCh, 4, time.Second)
	assert.Contains(t, strings.Join(lines, "\n"), "streamed answer")
}

// TestParseChatCompletionResponseReasoningContent pins the ExtraFields
// extraction for reasoning_content: the openai-go SDK has no typed field for
// it, so it lands in ExtraFields with status=invalid — Valid() is false but
// Raw() carries the value. Producers that strand their whole answer in
// reasoning_content (DeepSeek-style, llama-server reasoning models) must be
// detected so the reasoning-only failure path can show the user what happened.
// reasoning_content is the model's REAL thinking text → reasoningParts.Content
// only; a provider summary never arrives on this field.
func TestParseChatCompletionResponseReasoningContent(t *testing.T) {
	body := `{"id":"cmpl-1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_content":"the answer is in the reasoning"},"finish_reason":"stop"}]}`
	var resp openai.ChatCompletion
	require.NoError(t, json.Unmarshal([]byte(body), &resp))

	content, parts, toolCalls, usage := parseChatCompletionResponse(resp)
	assert.Empty(t, content)
	assert.Equal(t, "the answer is in the reasoning", parts.Content)
	assert.Empty(t, parts.Summary, "reasoning_content never fills the summary slot")
	assert.Nil(t, toolCalls)
	require.NotNil(t, usage)
	assert.Equal(t, "stop", usage.FinishReason)
}

// TestRunTurnStreamEmptyResponseExhausted verifies the streaming exhaustion
// path end to end: every attempt strands the answer in reasoning_content, so
// the user gets the explanation notice plus the reasoning itself — and only
// that (the "..." stored on the session is never sent, and the post-retry
// stream flush must not double-send anything).
func TestRunTurnStreamEmptyResponseExhausted(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	reasoningOnlyStream := chunk(`{"role":"assistant","reasoning_content":"streamed reasoning answer"}`, `null`) +
		chunk(`{}`, `"stop"`) + "data: [DONE]\n\n"

	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, reasoningOnlyStream)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, RetryOnEmpty: intPtr(1), Streaming: true, StreamTimeout: 5 * time.Second},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	assert.Equal(t, int32(2), atomic.LoadInt32(&hits), "initial attempt + 1 retry expected")

	lines := drainOutput(t, outputCh, 6, time.Second)
	joined := strings.Join(lines, "\n")
	assert.Contains(t, joined, "reasoning channel", "explanation notice expected, got %q", lines)
	assert.Contains(t, joined, "streamed reasoning answer", "reasoning must be shown to the user")
	assert.Equal(t, 1, strings.Count(joined, "streamed reasoning answer"), "reasoning must be sent exactly once (no double-send from the stream flush)")

	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "...", last.Content, "reasoning is not accepted as the reply; the sentinel stays")
}

// TestRunTurnStreamEmptyAcceptedWhenDeliveryPending mirrors
// TestRunTurnEmptyAcceptedWhenDeliveryPending on the streaming chat path:
// the model registers a background job, the follow-up stream is
// reasoning-only (empty content), and the empty final is accepted — no
// retry stream, no correction row, and crucially NO exhaustion notice or
// reasoning dump (the registerless streaming path would show both).
func TestRunTurnStreamEmptyAcceptedWhenDeliveryPending(t *testing.T) {
	setupTestDB(t)
	setupTestJobManager(t)
	setupNoticesDefaults(t)

	// Same fixture as TestRunTurnEmptyAcceptedWhenDeliveryPending: seed
	// the tool map so register_background_job auto-detects
	// "img-mcp-async" and the register succeeds. The stall parks the
	// spawned monitor's wait_for_job lookup so the handler's 500ms inline
	// window EXPIRES (truthful "delivery pending" signal); without it the
	// fail-fast monitor delivers inline and the empty final would
	// correctly keep the correction machinery.
	stallMCPPendingWait(t)
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{
		"enhance_and_generate_async": "img-mcp-async",
	}
	mcpServers = map[string]*MCPServer{"img-mcp-async": {}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	})

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "make me a picture"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	registerStream := chunk(`{"role":"assistant","content":"","tool_calls":[{"index":0,"id":"call_reg","type":"function","function":{"name":"register_background_job","arguments":"{\"job_id\":\"j-pending-s\",\"tool_name\":\"enhance_and_generate_async\"}"}}]}`, `null`) +
		chunk(`{}`, `"tool_calls"`) + "data: [DONE]\n\n"
	reasoningOnlyStream := chunk(`{"role":"assistant","reasoning_content":"image job started, will deliver when done"}`, `null`) +
		chunk(`{}`, `"stop"`) + "data: [DONE]\n\n"

	var requests []string
	var mu sync.Mutex
	seq := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		idx := seq
		if idx > 1 {
			idx = 1
		}
		seq++
		requests = append(requests, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if idx == 0 {
			fmt.Fprint(w, registerStream)
			return
		}
		fmt.Fprint(w, reasoningOnlyStream)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	verbose := false
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, RetryOnEmpty: intPtr(1), Streaming: true, StreamTimeout: 5 * time.Second, ToolVerbose: &verbose},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	mu.Lock()
	require.Len(t, requests, 2, "empty final must not trigger a retry stream while a delivery is pending, got %d requests", len(requests))
	assert.NotContains(t, requests[1], "EMPTY response", "no correction may be injected while a delivery is pending")
	mu.Unlock()
	assert.True(t, cr.deliveryPending, "a successful register whose monitor is still waiting must set deliveryPending")

	// Nothing reached IRC: no exhaustion notice, no reasoning dump.
	assert.Empty(t, drainOutput(t, outputCh, 1, 50*time.Millisecond),
		"accepted empty must produce no IRC output")

	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	for _, msg := range final {
		assert.NotContains(t, msg.Content, "Your previous response was rejected",
			"no empty-response correction may be stored while a delivery is pending")
	}
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "...", last.Content, "the accepted empty stores the sentinel, never sent to IRC")
}

// TestRunTurnStreamSplitReasoningCapture pins the streaming split capture:
// OpenRouter reasoning_details chunks split per fidelity — reasoning.text
// deltas accumulate into the Content buffer, reasoning.summary deltas into
// the Summary buffer — and the stored assistant row carries BOTH slots.
// The per-chunk fallback priority also applies per field: a reasoning_content
// delta fills Content without hiding the same chunk's details summary.
func TestRunTurnStreamSplitReasoningCapture(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	stream := chunk(`{"role":"assistant","content":"","reasoning_details":[{"type":"reasoning.text","text":"real think "},{"type":"reasoning.summary","summary":"sum "}]}`, `null`) +
		chunk(`{"reasoning_content":"more real think","reasoning_details":[{"type":"reasoning.summary","summary":"more sum"}]}`, `null`) +
		chunk(`{"content":"the answer"}`, `"stop"`) + "data: [DONE]\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, stream)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, RetryOnEmpty: intPtr(1), Streaming: true, StreamTimeout: 5 * time.Second},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "the answer", last.Content)
	// Chunk 1's reasoning.text detail fills the empty Content slot; chunk
	// 2's reasoning_content yield extends it. Chunk 2 carries no
	// reasoning.text detail, so the no-overwrite rule (details' text parts
	// only fill an EMPTY Content slot — the `if chunkParts.Content == ""`
	// guard in the per-chunk capture, structural in the code) is NOT
	// exercised by this chunk; what chunk 2 pins is the still-empty
	// Summary slot: the same chunk's reasoning.summary yield lands in
	// Summary alongside the reasoning_content-filled Content slot.
	assert.Equal(t, "real think more real think", last.ReasoningContent,
		"reasoning.text deltas + reasoning_content deltas accumulate into the Content buffer")
	// The details summaries land in Summary even though Content was filled
	// by higher-priority sources (per-field fallback).
	assert.Equal(t, "sum more sum", last.ReasoningSummary,
		"reasoning.summary deltas accumulate into the separate Summary buffer")
}

// TestRunTurnNonStreamCapturesReasoningDetails pins the exact-replay capture
// on the non-streaming chat path: the assistant row's stored envelope carries
// message.reasoning_details VERBATIM (signature/id/format/encrypted data —
// fields the fidelity split drops) under source "chat", while the existing
// Content/Summary split behavior is unchanged.
func TestRunTurnNonStreamCapturesReasoningDetails(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	body := `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":"the answer","reasoning_details":[` +
		`{"type":"reasoning.text","text":"real think","signature":"sha256:abc","id":"rs_1","format":"anthropic-claude-v1","index":0},` +
		`{"type":"reasoning.encrypted","data":"eyJkYXRhIjoiIn0=","id":"rc_2"}]},` +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, RetryOnEmpty: intPtr(1)},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "the answer", last.Content)
	// The existing split behavior is unchanged.
	assert.Equal(t, "real think", last.ReasoningContent)
	// The exact-replay envelope: verbatim items, source "chat". The
	// signature and encrypted data bytes the typed split drops must be
	// present here.
	src, items, ok := parseReasoningDetailsEnvelope(last.ReasoningDetails)
	require.True(t, ok, "envelope stored on the row: %q", last.ReasoningDetails)
	assert.Equal(t, detailsSourceChat, src)
	assert.Equal(t, []json.RawMessage{
		json.RawMessage(`{"type":"reasoning.text","text":"real think","signature":"sha256:abc","id":"rs_1","format":"anthropic-claude-v1","index":0}`),
		json.RawMessage(`{"type":"reasoning.encrypted","data":"eyJkYXRhIjoiIn0=","id":"rc_2"}`),
	}, items)
}

// TestRunTurnStreamCapturesReasoningDetails pins the streaming exact-replay
// capture: each chunk's delta.reasoning_details items append IN ORDER
// (OpenRouter: "the complete reasoning sequence is built by concatenating
// all chunks in order") into the row's envelope, verbatim — including
// signature and encrypted-data bytes the fidelity split drops.
func TestRunTurnStreamCapturesReasoningDetails(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	stream := chunk(`{"role":"assistant","content":"","reasoning_details":[{"type":"reasoning.text","text":"part one","signature":"sha256:first"},{"type":"reasoning.summary","summary":"sum"}]}`, `null`) +
		chunk(`{"reasoning_details":[{"type":"reasoning.encrypted","data":"eyJwYXJ0LXR3byI=","id":"rc_9"}]}`, `null`) +
		chunk(`{"content":"the answer"}`, `"stop"`) + "data: [DONE]\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, stream)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, RetryOnEmpty: intPtr(1), Streaming: true, StreamTimeout: 5 * time.Second},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	last := final[len(final)-1]
	assert.Equal(t, RoleAssistant, last.Role)
	assert.Equal(t, "the answer", last.Content)
	// The split behavior is unchanged. Chunk 2's encrypted detail adds its
	// marker to Summary (the stream path concatenates chunk summaries
	// without a separator — pre-existing behavior).
	assert.Equal(t, "part one", last.ReasoningContent)
	assert.Equal(t, "sum[encrypted reasoning, id=rc_9]", last.ReasoningSummary)
	// The envelope carries ALL items from BOTH chunks, in arrival order,
	// verbatim.
	src, items, ok := parseReasoningDetailsEnvelope(last.ReasoningDetails)
	require.True(t, ok, "envelope stored on the row: %q", last.ReasoningDetails)
	assert.Equal(t, detailsSourceChat, src)
	assert.Equal(t, []json.RawMessage{
		json.RawMessage(`{"type":"reasoning.text","text":"part one","signature":"sha256:first"}`),
		json.RawMessage(`{"type":"reasoning.summary","summary":"sum"}`),
		json.RawMessage(`{"type":"reasoning.encrypted","data":"eyJwYXJ0LXR3byI=","id":"rc_9"}`),
	}, items)
}

// TestRunTurnStreamToolCallIterationLogsReasoning pins the INFO-log gap in
// the streaming-chat tool round: the tool-call branch stores both reasoning
// slots on the assistant tool-call message but skips flushStreamedOutput
// (final iteration only), which was the only place the streaming path
// logged reasoning — tool-round thinking reached the DB, the replay path,
// and the api-logs, but never the TUI/INFO log. The branch must log it
// itself; the sibling tool-round paths (handleToolCallResponse,
// callResponsesStream) already log theirs, so this call must remain the
// only one on this path.
func TestRunTurnStreamToolCallIterationLogsReasoning(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	// Iteration 1: reasoning in BOTH fidelity slots, then a tool call.
	// Iteration 2: plain final answer, no reasoning — so any reasoning
	// line in the captured log can only come from the tool round.
	toolStream := chunk(`{"role":"assistant","content":"","reasoning_details":[{"type":"reasoning.text","text":"planning the tool call"},{"type":"reasoning.summary","summary":"brief plan"}]}`, `null`) +
		chunk(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"nonexistent_tool","arguments":"{}"}}]}`, `null`) +
		chunk(`{}`, `"tool_calls"`) + "data: [DONE]\n\n"
	doneStream := chunk(`{"role":"assistant","content":"done now"}`, `null`) +
		chunk(`{}`, `"stop"`) + "data: [DONE]\n\n"

	var reqs int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if atomic.AddInt32(&reqs, 1) == 1 {
			fmt.Fprint(w, toolStream)
			return
		}
		fmt.Fprint(w, doneStream)
	}))
	defer server.Close()

	// Capture the runner's INFO log: logxi over a buffer writer, with the
	// JSON formatter pinned explicitly via NewLogger3 so the line shape
	// does not depend on logxi's TTY detection (the default format is
	// only JSON when stdout is not a terminal). SetLevel(LevelAll) per
	// the house convention.
	var buf bytes.Buffer
	logger := logxi.NewLogger3(logxi.NewConcurrentWriter(&buf), "test", logxi.NewJSONFormatter("test"))
	logger.SetLevel(logxi.LevelAll)

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, Streaming: true, StreamTimeout: 5 * time.Second},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	done := make(chan struct{})
	go func() { cr.runTurn(newTurnContext(sid, messages)); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runTurn did not finish")
	}

	logged := buf.String()
	assert.Contains(t, logged, `"_m":"reasoning"`, "tool-call iteration must emit the reasoning content Info line")
	assert.Contains(t, logged, `"content":"planning the tool call"`, "captured reasoning content must reach the INFO log")
	assert.Contains(t, logged, `"_m":"reasoning summary"`, "tool-call iteration must emit the reasoning summary Info line")
	assert.Contains(t, logged, `"content":"brief plan"`, "captured reasoning summary must reach the INFO log")
	assert.Equal(t, 1, strings.Count(logged, `"content":"planning the tool call"`),
		"reasoning content logged exactly once — no double-logging")
}

// TestLogStreamCompletionEmitsBothReasoningFidelities pins the api-log
// JSON shape of the reconstructed stream response: BOTH captured reasoning
// fidelities appear — reasoning_content (the real thinking text) and
// reasoning_summary (the provider's summarized form) — each only when
// non-empty, and neither key when nothing was captured.
func TestLogStreamCompletionEmitsBothReasoningFidelities(t *testing.T) {
	dir := t.TempDir()
	l, err := NewAPILogger(APILogConfig{Dir: dir}, "")
	require.NoError(t, err)
	defer l.CloseAll()

	prevLogger := apiLogger
	apiLogger = l
	t.Cleanup(func() { apiLogger = prevLogger })

	const sessionID = int64(4242)
	l.RestoreSession(sessionID, "testnet", "#log", 7)

	var detailsParts reasoningParts
	detailsParts.addDetails(detailsSourceChat, []json.RawMessage{
		json.RawMessage(`{"type":"reasoning.encrypted","data":"eyJkYXRhIjoiIn0=","id":"rc_log"}`),
	})
	logStreamCompletion(sessionID, "m", "the answer",
		reasoningParts{Content: "the real thinking", Summary: "the summarized thinking"},
		nil, nil, RoleAssistant)
	logStreamCompletion(sessionID, "m", "another",
		reasoningParts{}, nil, nil, RoleAssistant)
	logStreamCompletion(sessionID, "m", "third",
		detailsParts, nil, nil, RoleAssistant)

	data, err := os.ReadFile(l.GetSessionFilePath(sessionID))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Len(t, lines, 3)
	assert.Contains(t, lines[0], `"reasoning_content":"the real thinking"`)
	assert.Contains(t, lines[0], `"reasoning_summary":"the summarized thinking"`)
	assert.NotContains(t, lines[1], "reasoning_content", "empty parts must omit the key entirely")
	assert.NotContains(t, lines[1], "reasoning_summary", "empty parts must omit the key entirely")
	assert.Contains(t, lines[2], `"reasoning_details":[{"type":"reasoning.encrypted","data":"eyJkYXRhIjoiIn0=","id":"rc_log"}]`,
		"the exact-replay items mirror into the reconstructed completion verbatim")
	assert.NotContains(t, lines[1], "reasoning_details", "no capture, no key")
}

// TestRunTurnStreamReadsUsageTrailer pins the Oct 2026 production fix:
// the OpenAI spec streams a FINAL usage chunk (empty choices) AFTER the
// finish_reason chunk — dave used to close the stream at the finish
// chunk, so usage was NEVER captured on any streaming command. The loop
// must keep reading until [DONE].
func TestRunTurnStreamReadsUsageTrailer(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	stream := chunk(`{"role":"assistant","content":"hello"}`, `null`) +
		chunk(`{}`, `"stop"`) + // finish chunk — NOT the end of the wire
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":123,"completion_tokens":7,"total_tokens":130,"prompt_tokens_details":{"cached_tokens":100}}}` + "\n\n" +
		"data: [DONE]\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, stream)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, Streaming: true, StreamTimeout: 5 * time.Second},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	lines := drainOutput(t, outputCh, 4, time.Second)
	assert.Contains(t, strings.Join(lines, "\n"), "hello")

	// The trailer usage must land in turn_usage — this is what feeds the
	// auto-compaction trigger and /tokencount.
	tu, err := getLastTurnUsageForSession(sid)
	require.NoError(t, err)
	require.NotNil(t, tu, "turn_usage row must be written from the stream trailer")
	assert.Equal(t, 123, tu.PromptTokens)
	assert.Equal(t, 7, tu.CompletionTokens)
	assert.Equal(t, 100, tu.CachedTokens)
}

// TestRunTurnStreamToleratesMissingDoneAfterFinish pins two behaviors at
// once: the loop keeps reading AFTER the finish chunk (a usage trailer
// arriving inside the idle window is captured — pre-fix code closed at
// finish and never saw it), and the idle-timeout grace treats expiry
// after a finish reason as a normal end when the server never sends
// [DONE] (no error to the user, turn completes). Chunks are explicitly
// flushed so the client really idles between them.
func TestRunTurnStreamToleratesMissingDoneAfterFinish(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	sid := createTestSession(t, "testnet", "#101", "shrew", "testcmd", "svc", "m")
	require.NoError(t, sessionMgr.AddMessage(sid, ChatMessage{Role: RoleUser, Content: "hi"}))
	messages, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)

	chunk := func(delta string, finish any) string {
		return fmt.Sprintf(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}`+"\n\n", delta, finish)
	}
	finishStream := chunk(`{"role":"assistant","content":"done talking"}`, `null`) + chunk(`{}`, `"stop"`)
	trailer := `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":3,"total_tokens":53}}` + "\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		fmt.Fprint(w, finishStream)
		if err := rc.Flush(); err != nil {
			return
		}
		// Trailer arrives well inside the 1s idle window (300ms gap)…
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, trailer)
		if err := rc.Flush(); err != nil {
			return
		}
		// …then the server never sends [DONE]: hold the connection open
		// past StreamTimeout so the grace branch is what ends the loop.
		time.Sleep(3 * time.Second)
	}))
	defer server.Close()

	transport := newDaveTransport(nil, nil)
	client := openai.NewClient(
		option.WithAPIKey("test-key"),
		option.WithBaseURL(server.URL+"/v1"),
		option.WithHTTPClient(&http.Client{Transport: transport}),
	)
	outputCh := make(chan string, 8)
	logger := logxi.New("test")
	logger.SetLevel(logxi.LevelAll)
	cr := &chatRunner{
		openaiClient: &client,
		transport:    transport,
		httpClient:   &http.Client{Transport: transport},
		baseURL:      server.URL + "/v1",
		apiKey:       "test-key",
		cfg:          AIConfig{Model: "m", Timeout: 10 * time.Second, Streaming: true, StreamTimeout: 1 * time.Second},
		network:      Network{Name: "testnet"},
		channel:      "#101",
		nick:         "shrew",
		logger:       logger,
		ctx:          context.Background(),
		outputCh:     outputCh,
	}
	cr.sessionID = sid

	cr.runTurn(newTurnContext(sid, messages))

	lines := drainOutput(t, outputCh, 4, 3*time.Second)
	joined := strings.Join(lines, "\n")
	assert.Contains(t, joined, "done talking")
	assert.NotContains(t, joined, "timed out", "a finished generation must not error on the missing [DONE]")

	// Pre-fix this row would not exist (stream closed at the finish
	// chunk); post-fix the late trailer inside the idle window is read.
	tu, err := getLastTurnUsageForSession(sid)
	require.NoError(t, err)
	require.NotNil(t, tu, "late usage trailer inside the idle window must be captured")
	assert.Equal(t, 50, tu.PromptTokens)

	final, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	assert.Equal(t, "done talking", final[len(final)-1].Content)
}

func TestCompletionMaxTokens(t *testing.T) {
	tests := []struct {
		name string
		cfg  AIConfig
		want int64
	}{
		{
			name: "command maxcompletiontokens beats service maxtokens",
			// the cascade in ApplyDefaults fills MaxTokens from the service,
			// so this is the post-cascade shape of a command declaring
			// maxcompletiontokens=200 against a service default of 500
			cfg:  AIConfig{MaxTokens: 500, MaxCompletionTokens: 200},
			want: 200,
		},
		{
			name: "service maxtokens when command sets nothing",
			cfg:  AIConfig{MaxTokens: 500},
			want: 500,
		},
		{
			name: "command maxtokens alone",
			cfg:  AIConfig{MaxTokens: 300},
			want: 300,
		},
		{
			name: "fully unset gets bounded default, never unbounded",
			cfg:  AIConfig{},
			want: defaultCompletionMaxTokens,
		},
		{
			name: "negative values fall through to the default",
			cfg:  AIConfig{MaxTokens: -1, MaxCompletionTokens: -5},
			want: defaultCompletionMaxTokens,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, completionMaxTokens(tt.cfg))
		})
	}
}

func TestEphemeralRunnerGuards(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	t.Run("ephemeral getTools drops the session-bound builtins but keeps the clock", func(t *testing.T) {
		fixtureServer := &MCPServer{
			Tools: []*mcp.Tool{{Name: "generate_image", Description: "gen"}},
		}
		origServers := mcpServers
		mcpServers = map[string]*MCPServer{"img-mcp": fixtureServer}
		t.Cleanup(func() { mcpServers = origServers })

		cfg := AIConfig{Name: "tabloid", MCPs: []string{"img-mcp"}}
		reg := &chatRunner{cfg: cfg}
		ephe := &chatRunner{cfg: cfg, ephemeral: true}

		names := func(tools []Tool) map[string]bool {
			out := map[string]bool{}
			for _, tl := range tools {
				out[tl.Function.Name] = true
			}
			return out
		}
		assert.True(t, names(reg.getTools())["register_background_job"], "regular runner keeps builtins")
		assert.True(t, names(ephe.getTools())["generate_image"], "ephemeral keeps MCP tools")
		assert.False(t, names(ephe.getTools())["register_background_job"], "ephemeral drops builtins")
		// The one builtin a generator turn does get: the clock rides any
		// turn that offers another tool — here MCP tools alone, with no
		// log block and no respond tool (clock.go). This is the offer
		// rule's MCP arm; before this line its deletion went unnoticed.
		assert.Equal(t, []string{"generate_image", currentTimeToolName}, logToolNames(ephe.getTools()),
			"MCP tools, then the clock — exactly once")
	})

	t.Run("ephemeral storeUsage writes session-0 row", func(t *testing.T) {
		cr := &chatRunner{
			cfg:       AIConfig{Name: "summary", Model: "qwen3", Service: "svc"},
			logger:    newTestLogger(),
			ephemeral: true,
			// sessionID stays 0
		}
		var before int64
		require.NoError(t, theDB.Model(&TurnUsage{}).Count(&before).Error)
		cr.storeUsage(&Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, FinishReason: "stop"}, "chat/completions", 100)
		var after int64
		require.NoError(t, theDB.Model(&TurnUsage{}).Count(&after).Error)
		assert.Equal(t, before+1, after, "ephemeral usage rows ARE written (session 0 attribution)")
		var row TurnUsage
		require.NoError(t, theDB.Order("id desc").First(&row).Error)
		assert.Equal(t, int64(0), row.SessionID)
		assert.Equal(t, "qwen3", row.Model)
		assert.Equal(t, "svc", row.Service)
	})

	t.Run("non-ephemeral session-0 runner still skips usage rows", func(t *testing.T) {
		cr := &chatRunner{
			cfg:    AIConfig{Name: "x"},
			logger: newTestLogger(),
			// sessionID 0, ephemeral false — legacy defensive skip
		}
		var before int64
		require.NoError(t, theDB.Model(&TurnUsage{}).Count(&before).Error)
		cr.storeUsage(&Usage{PromptTokens: 1}, "chat/completions", 1)
		var after int64
		require.NoError(t, theDB.Model(&TurnUsage{}).Count(&after).Error)
		assert.Equal(t, before, after)
	})

	t.Run("ephemeral handleResponseIDSave does not persist", func(t *testing.T) {
		sid := createTestSession(t, "testnet", "#st", "shrew", "cmd", "svc", "m")
		cr := &chatRunner{cfg: AIConfig{Name: "g"}, logger: newTestLogger(), sessionID: sid, ephemeral: true}
		got := cr.handleResponseIDSave("resp_1", "text", nil, "")
		assert.Equal(t, "resp_1", got, "return value contract preserved")
		var sess Session
		require.NoError(t, theDB.First(&sess, sid).Error)
		assert.Nil(t, sess.ResponseID, "no response id persisted for ephemeral runs")
	})
}

// registeredTestMCPToolName installs one throwaway tool name in the
// tool→server map so executeToolCalls dispatch reaches the args stage
// without standing up a real in-process MCP server — the same map-swap
// pattern TestExecuteToolCalls_SingleToolSendsCallNotice uses.
func registeredTestMCPToolName(t *testing.T) string {
	t.Helper()
	const name = "edit_image_ref_args_test"
	mcpServersMu.Lock()
	origToolMap := mcpToolToServer
	origServers := mcpServers
	mcpToolToServer = map[string]string{name: "serverRefArgs"}
	mcpServers = map[string]*MCPServer{"serverRefArgs": {}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpToolToServer = origToolMap
		mcpServers = origServers
		mcpServersMu.Unlock()
	})
	return name
}

func TestExecuteToolCallsAbortsUnresolvableRef(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)
	cr := newImageViewTestRunner(t, AIConfig{DetectImages: true, MaxContextImages: 5}, 9)
	turn := newTurnContext(9, nil)
	turn.Add(ChatMessage{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1"}}})

	orig := resolveImageRefArgsFn
	resolveImageRefArgsFn = func(map[string]any) error { return fmt.Errorf("image ref %q could not be resolved: missing", "usr_x") }
	t.Cleanup(func() { resolveImageRefArgsFn = orig })

	args, _ := json.Marshal(map[string]any{"input_images": []string{"usr_x"}})
	cr.executeToolCalls(turn, []ToolCall{{ID: "c1", Type: "function",
		Function: FunctionCall{Name: registeredTestMCPToolName(t), Arguments: string(args)}}})

	last := turn.Messages()[len(turn.Messages())-1]
	assert.Equal(t, RoleTool, last.Role)
	assert.Contains(t, last.Content, "usr_x", "call aborted with an error result naming the ref")
	assert.Empty(t, cr.pendingInjections)
}

func TestBuildUserChatMessage(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)

	t.Run("detectimages off is plain text", func(t *testing.T) {
		cr := newImageViewTestRunner(t, AIConfig{}, 9)
		msg, fallback, ok := buildUserChatMessage(cr, "hello there", 0)
		assert.True(t, ok)
		assert.Empty(t, fallback)
		assert.Equal(t, RoleUser, msg.Role)
		assert.Equal(t, "hello there", msg.Content)
		assert.Empty(t, msg.MultiContent)
	})

	t.Run("no urls stays plain", func(t *testing.T) {
		cr := newImageViewTestRunner(t, AIConfig{DetectImages: true, MaxContextImages: 5}, 9)
		msg, _, ok := buildUserChatMessage(cr, "no links here", 0)
		assert.True(t, ok)
		assert.Equal(t, "no links here", msg.Content)
		assert.Empty(t, msg.MultiContent)
	})

	t.Run("image url builds multicontent", func(t *testing.T) {
		config.ImagesDir = t.TempDir()
		t.Cleanup(func() { config.ImagesDir = "" })
		config.TrustedImageHosts = []string{"127.0.0.1"}
		t.Cleanup(func() { config.TrustedImageHosts = nil })
		srv := newTestImageServer(t)
		t.Cleanup(srv.Close)

		cr := newImageViewTestRunner(t, AIConfig{DetectImages: true, MaxContextImages: 5, ImageFormat: "jpg", ImageQuality: 75}, 9)
		msg, fallback, ok := buildUserChatMessage(cr, "look "+srv.URL+"/pic.jpg", 0)
		assert.True(t, ok)
		assert.Empty(t, fallback)
		assert.Equal(t, RoleUser, msg.Role)
		require.NotEmpty(t, msg.MultiContent, "image URL should attach image parts")
	})

	t.Run("over budget warns and returns fallback text", func(t *testing.T) {
		// cr.outputCh is a send-only field, so the test holds the
		// bidirectional channel itself to assert on what was sent.
		outputCh := make(chan string, 100)
		cr := newImageViewTestRunner(t, AIConfig{DetectImages: true, MaxContextImages: 1}, 9)
		cr.outputCh = outputCh
		msg, fallback, ok := buildUserChatMessage(cr, "see https://img.example.com/x.jpg", 1)
		assert.False(t, ok)
		assert.Equal(t, "see https://img.example.com/x.jpg", fallback)
		assert.Empty(t, msg.MultiContent)
		select {
		case line := <-outputCh:
			assert.NotEmpty(t, line, "a warning notice must go out on the output channel")
		default:
			t.Fatal("expected a warning notice on the output channel")
		}
	})
}
