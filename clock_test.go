package main

import (
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clockPattern matches a live clock as dave formats it for the model —
// "<weekday> <YYYY-MM-DD> <HH:MM>".
//
// A tool DEFINITION must never carry one. The tools block leads the cached
// prompt prefix (on OpenAI; llama.cpp's chat templates render it in array
// order), and the definitions are rebuilt on every turn — so a clock that
// changes with the minute changes the prefix with it, costing a prompt-cache
// hit on every turn that crosses a minute boundary and letting the
// prefix-cache compaction summarizer miss the session's last request. Until
// Dec 2026 the two log tools embedded exactly that; the clock is a RESULT
// now (get_current_time), and results land at the end of the prompt.
const clockPattern = `(Mon|Tues|Wednes|Thurs|Fri|Satur|Sun)day 20[0-9][0-9]-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}`

// clockInstruction is how logClockPointer opens: the log tools' explicit
// instruction to call the clock tool. Every log-tool description is pinned
// to carry THIS — a definition that merely mentions the tool's name
// somewhere ("computing the dates from get_current_time's answer") would
// pass a name-only check while no longer telling the model what to do.
const clockInstruction = "Call get_current_time for the current time"

// fixedClock swaps the clock tool's time source for the test, restoring after.
func fixedClock(t *testing.T, now time.Time) {
	t.Helper()
	old := currentTimeNow
	currentTimeNow = func() time.Time { return now }
	t.Cleanup(func() { currentTimeNow = old })
}

func TestCurrentClockText(t *testing.T) {
	// One fully literal expectation: the sentence shape, the weekday, the
	// minute precision and the zone label, none of them via time.Format.
	assert.Equal(t, "The current time is Wednesday 2026-12-16 09:05 (server-local, UTC, UTC+00:00).",
		currentClockText(time.Date(2026, 12, 16, 9, 5, 0, 0, time.UTC)))

	tests := []struct {
		name string
		now  time.Time
		zone string
	}{
		{"a negative whole-hour offset; seconds dropped", time.Date(2026, 1, 2, 15, 4, 7, 0, time.FixedZone("PST", -8*3600)), "PST, UTC-08:00"},
		{"a positive offset with half hours", time.Date(2026, 1, 2, 23, 59, 59, 0, time.FixedZone("IST", 5*3600+1800)), "IST, UTC+05:30"},
		{"a negative offset with half hours", time.Date(2026, 7, 1, 0, 0, 0, 0, time.FixedZone("NDT", -(3*3600+1800))), "NDT, UTC-03:30"},
		{"a whole positive hour, past midnight", time.Date(2026, 1, 2, 1, 2, 3, 0, time.FixedZone("JST", 9*3600)), "JST, UTC+09:00"},
		{"a zone with no abbreviation is named by its offset alone", time.Date(2026, 3, 1, 8, 0, 0, 0, time.FixedZone("", 3600)), "UTC+01:00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, "The current time is "+tt.now.Format("Monday 2006-01-02 15:04")+" (server-local, "+tt.zone+").", currentClockText(tt.now))
		})
	}

	// The claim "the exact form the log tools' from/to take", as behavior:
	// the date-time part of a real answer parses under the log tools' own
	// grammar (logRangeLayout — clockLayout is built from it) and names the
	// same instant.
	for _, now := range []time.Time{
		time.Date(2026, 1, 2, 15, 4, 7, 0, time.FixedZone("PST", -8*3600)),
		time.Date(2026, 12, 16, 23, 59, 59, 0, time.UTC),
	} {
		answer := strings.TrimPrefix(currentClockText(now), "The current time is ")
		_, dateTime, _ := strings.Cut(answer, " ") // drop the weekday
		dateTime, _, _ = strings.Cut(dateTime, " (server-local")
		parsed, err := time.ParseInLocation(logRangeLayout, dateTime, now.Location())
		require.NoError(t, err, "an answer's date-time must be a valid from/to value: %q", dateTime)
		assert.True(t, parsed.Equal(now.Truncate(time.Minute)), "and name the same minute: %s vs %s", parsed, now)
	}
}

func TestGetCurrentTimeToolDef(t *testing.T) {
	def := currentTimeToolDef()
	f := def.Function
	require.NotNil(t, f)
	assert.Equal(t, "get_current_time", f.Name)
	params, ok := f.Parameters.(map[string]any)
	require.True(t, ok, "parameters must be an object schema")
	assert.Equal(t, []string{}, params["required"], "takes no arguments")
	assert.Empty(t, params["properties"], "takes no arguments")
	assert.Contains(t, f.Description, "current date and time")
	assert.Contains(t, f.Description, "server-local")
	assert.Contains(t, f.Description, "from/to", "it names the log-tool arguments that consume its answer")
	assert.NotRegexp(t, clockPattern, f.Description, "the DEFINITION carries no clock — only the result does")
	assert.Equal(t, def, currentTimeToolDef(), "the definition is a constant")
}

// TestHandleCurrentTime drives the real dispatch path: a chat turn, a
// generator turn (no ephemeral guard — the clock has nothing to do with
// sessions), arguments ignored rather than parsed, and the
// disabled_builtin_tools refusal every builtin honors.
func TestHandleCurrentTime(t *testing.T) {
	setupNoticesDefaults(t)
	fixedClock(t, time.Date(2026, 1, 2, 15, 4, 7, 0, time.FixedZone("PST", -8*3600)))
	const want = "The current time is Friday 2026-01-02 15:04 (server-local, PST, UTC-08:00)."

	t.Run("chat turn", func(t *testing.T) {
		cr := newChatLogToolTestRunner(t)
		assert.Equal(t, want, runLogToolForTest(t, cr, namedToolCall(currentTimeToolName, "c1", `{}`)))
		assert.False(t, cr.deliveryPending, "no delivery signal: nothing arrives later")
	})
	t.Run("generator turn", func(t *testing.T) {
		cr := newGeneratorToolTestRunner(true, nil)
		assert.Equal(t, want, runLogToolForTest(t, cr, namedToolCall(currentTimeToolName, "c1", `{}`)))
	})
	t.Run("arguments are ignored, not parsed", func(t *testing.T) {
		cr := newChatLogToolTestRunner(t)
		assert.Equal(t, want, runLogToolForTest(t, cr, namedToolCall(currentTimeToolName, "c1", `{"junk":true}`)))
	})
	t.Run("disabled_builtin_tools refuses it", func(t *testing.T) {
		cr := newChatLogToolTestRunner(t)
		cr.cfg.DisabledBuiltinTools = []string{currentTimeToolName}
		assert.Equal(t, `error: tool "get_current_time" is disabled for this command`,
			runLogToolForTest(t, cr, namedToolCall(currentTimeToolName, "c1", `{}`)))
	})
}

// TestToolDefsCarryNoClock is the property the clock tool exists for: no
// definition changes with the time, so two requests of the same command
// carry a byte-identical tools block however many minutes apart.
func TestToolDefsCarryNoClock(t *testing.T) {
	withLoggingEnabled(t, true)
	withLoggingContextKnobs(t, 0, nil)
	on := AIConfig{LogTools: boolPtr(true)}
	defs := toolDefsForConfig(on)
	assert.Equal(t, []string{currentTimeToolName, queryChannelLogsToolName, searchChannelLogsToolName}, logToolNames(defs),
		"a log-tool-only turn: the clock tool once, ahead of the log tools")
	assert.NotRegexp(t, clockPattern, string(mustMarshalJSON(t, defs)),
		"a live clock in a definition changes the cached prompt prefix every minute")

	require.Len(t, defs, 3, "the clock tool and the two log tools")

	// The log tools point at the clock instead of carrying one.
	transcript, search := defs[1].Function, defs[2].Function
	assert.Contains(t, transcript.Description, currentTimeToolName)
	assert.Contains(t, search.Description, currentTimeToolName)
	for _, d := range []*FunctionDefinition{transcript, search} {
		assert.Contains(t, d.Description, clockInstruction, "the explicit instruction, not merely a mention of the tool")
		assert.False(t, strings.HasSuffix(d.Description, " "), "no trailing whitespace")
	}
	assert.NotContains(t, transcript.Description, "in the tool description", "the old pointer at the embedded clock is gone")
	from := transcript.Parameters.(map[string]any)["properties"].(map[string]any)["from"].(map[string]any)["description"]
	assert.Contains(t, from, currentTimeToolName, "the argument that needs a date-time names where the clock comes from")

	// Stable across rebuilds: the builders take no clock, so nothing here
	// can vary with the time.
	first := string(mustMarshalJSON(t, toolDefsForConfig(on)))
	for i := 0; i < 20; i++ {
		assert.Equal(t, first, string(mustMarshalJSON(t, toolDefsForConfig(on))), "tool serialization changed between calls")
	}

	// The same property over every path that builds definitions for a
	// request, not only the log-tool-only list: the MCP-gated builtins, an
	// MCP turn, and a generator turn (getTools' ephemeral branch).
	seedFixtureMCPServer(t)
	builtins := string(mustMarshalJSON(t, getBuiltinToolDefs(AIConfig{DetectImages: true}, nil)))
	assert.Contains(t, builtins, currentTimeToolName, "the fixture really includes the clock tool")
	assert.NotRegexp(t, clockPattern, builtins, "a builtin definition carries no clock")
	mcpTurn := toolDefsForConfig(AIConfig{MCPs: []string{"img-mcp"}, DetectImages: true, LogTools: boolPtr(true)})
	assert.Equal(t, currentTimeToolName, logToolNames(mcpTurn)[3], "on an MCP turn the clock sits among the builtins, in name order")
	assert.NotRegexp(t, clockPattern, string(mustMarshalJSON(t, mcpTurn)), "an MCP turn's list carries no clock")
	generator := newGeneratorToolTestRunner(true, &generatorLogQuery{spec: LogQuerySpec{Window: "24h"}, channelRaw: "#St", channel: "#st", name: "summary"})
	generator.cfg.MCPs = []string{"img-mcp"}
	assert.Equal(t, []string{"generate_image", currentTimeToolName, queryChannelLogsToolName}, logToolNames(generator.getTools()))
	assert.NotRegexp(t, clockPattern, string(mustMarshalJSON(t, generator.getTools())), "a generator turn's list carries no clock")
}

// TestCurrentTimeOfferedWhereverToolsAre: the clock tool rides every turn
// that offers at least one other tool, and nothing turns a tool-less turn
// into a tool-calling one.
func TestCurrentTimeOfferedWhereverToolsAre(t *testing.T) {
	withLoggingEnabled(t, true)

	t.Run("disabled on a log-tool-only turn: omitted, the log tools stay", func(t *testing.T) {
		defs := toolDefsForConfig(AIConfig{LogTools: boolPtr(true), DisabledBuiltinTools: []string{currentTimeToolName}})
		assert.Equal(t, []string{queryChannelLogsToolName, searchChannelLogsToolName}, logToolNames(defs))
	})
	t.Run("a tool-less chat turn stays tool-less", func(t *testing.T) {
		assert.Empty(t, toolDefsForConfig(AIConfig{}))
		assert.Empty(t, toolDefsForConfig(AIConfig{MCPs: []string{"no-such-server"}}))
	})
	t.Run("generator turns", func(t *testing.T) {
		setupNoticesDefaults(t)
		lq := &generatorLogQuery{spec: LogQuerySpec{Window: "24h", MaxTokens: 60000, Events: defaultLogEvents}, channelRaw: "#St", channel: "#st", name: "summary"}

		withLog := newGeneratorToolTestRunner(true, lq)
		assert.Equal(t, []string{currentTimeToolName, queryChannelLogsToolName}, logToolNames(withLog.getTools()))

		assert.Empty(t, newGeneratorToolTestRunner(true, nil).getTools(), "a tool-less generator turn stays tool-less")

		respondOnly := newGeneratorToolTestRunner(true, nil)
		respondOnly.respondTool = true
		assert.Equal(t, []string{currentTimeToolName, respondToolName}, logToolNames(respondOnly.getTools()))

		disabled := newGeneratorToolTestRunner(true, lq)
		disabled.cfg.DisabledBuiltinTools = []string{currentTimeToolName}
		assert.Equal(t, []string{queryChannelLogsToolName}, logToolNames(disabled.getTools()))
	})
	t.Run("generator turns with MCP tools and nothing else", func(t *testing.T) {
		setupNoticesDefaults(t)
		seedFixtureMCPServer(t)
		lq := &generatorLogQuery{spec: LogQuerySpec{Window: "24h", MaxTokens: 60000, Events: defaultLogEvents}, channelRaw: "#St", channel: "#st", name: "summary"}

		mcpOnly := newGeneratorToolTestRunner(true, nil)
		mcpOnly.cfg.MCPs = []string{"img-mcp"}
		assert.Equal(t, []string{"generate_image", currentTimeToolName}, logToolNames(mcpOnly.getTools()),
			"a generator turn offering only MCP tools gets the clock — after them, exactly once")

		withLog := newGeneratorToolTestRunner(true, lq)
		withLog.cfg.MCPs = []string{"img-mcp"}
		assert.Equal(t, []string{"generate_image", currentTimeToolName, queryChannelLogsToolName}, logToolNames(withLog.getTools()),
			"ahead of the per-run tools, and still exactly once")

		disabled := newGeneratorToolTestRunner(true, nil)
		disabled.cfg.MCPs = []string{"img-mcp"}
		disabled.cfg.DisabledBuiltinTools = []string{currentTimeToolName}
		assert.Equal(t, []string{"generate_image"}, logToolNames(disabled.getTools()), "disabled_builtin_tools applies on this arm too")
	})
}

// seedFixtureMCPServer registers one MCP server with one tool for the test
// — mutex-guarded, like TestToolDefsForConfigOrderIsStable — and restores
// the map afterwards.
func seedFixtureMCPServer(t *testing.T) {
	t.Helper()
	mcpServersMu.Lock()
	orig := mcpServers
	mcpServers = map[string]*MCPServer{"img-mcp": {
		Tools: []*mcp.Tool{{Name: "generate_image", Description: "Generate an image"}},
	}}
	mcpServersMu.Unlock()
	t.Cleanup(func() {
		mcpServersMu.Lock()
		mcpServers = orig
		mcpServersMu.Unlock()
	})
}

// TestCurrentTimeCallNoticeFollowsHiddenTools: an unhidden clock call emits
// the same builtin call notice as every other builtin; a hidden one emits
// nothing (get_current_time is in the default hidden_tools — a clock call
// is not something the channel needs to see).
func TestCurrentTimeCallNoticeFollowsHiddenTools(t *testing.T) {
	setupNoticesDefaults(t)
	fixedClock(t, time.Date(2026, 12, 16, 9, 5, 0, 0, time.UTC))

	cr := newChatLogToolTestRunner(t)
	cr.cfg.ToolVerbose = boolPtr(true)
	out := make(chan string, 16)
	cr.outputCh = out

	setHiddenTools(t, []string{currentTimeToolName})
	runLogToolForTest(t, cr, namedToolCall(currentTimeToolName, "c1", `{}`))
	assert.Len(t, out, 0, "a hidden clock call emits no notice")

	out = make(chan string, 16)
	cr.outputCh = out
	setHiddenTools(t, nil)
	runLogToolForTest(t, cr, namedToolCall(currentTimeToolName, "c2", `{}`))
	select {
	case line := <-out:
		assert.Equal(t, "\x0315🔧 ToolCall: builtin > "+currentTimeToolName, line, "labelled builtin, like every builtin")
	default:
		t.Fatal("an unhidden clock call emits the call notice")
	}
	assert.Len(t, out, 0, "one notice per call")
}

// TestGetCurrentTimeIsBuiltin pins the registry facts the rest relies on:
// the server label and the default hidden_tools entry.
func TestGetCurrentTimeIsBuiltin(t *testing.T) {
	assert.Equal(t, "builtin", getToolServerName(currentTimeToolName))
	assert.Contains(t, defaultHiddenTools(), currentTimeToolName)
}

// TestCurrentTimeHiddenInABatch is the realistic small-model shape: the clock
// and a log tool called in ONE batch. A hidden clock contributes nothing to
// the notice path, and the visible call beside it keeps its own single-call
// notice — it is neither swallowed nor collapsed into a summary line. With
// both visible the batch gets the one multi-call line naming both.
func TestCurrentTimeHiddenInABatch(t *testing.T) {
	setupNoticesDefaults(t)
	fixedClock(t, time.Date(2026, 12, 16, 9, 5, 0, 0, time.UTC))
	origFetch := fetchChannelLogFn
	fetchChannelLogFn = func(spec LogQuerySpec, _ string, _, _, _ string, _ time.Time) (*LogWindowResult, error) {
		return &LogWindowResult{}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = origFetch })

	cr := newChatLogToolTestRunner(t)
	cr.cfg.ToolVerbose = boolPtr(true)
	batch := func(out chan string) {
		cr.outputCh = out
		turn := newEphemeralTurnContext(nil)
		turn.Add(ChatMessage{Role: RoleUser, Content: "go"})
		cr.executeToolCalls(turn, []ToolCall{
			namedToolCall(currentTimeToolName, "c1", `{}`),
			namedToolCall(queryChannelLogsToolName, "c2", `{}`),
		})
	}

	setHiddenTools(t, []string{currentTimeToolName})
	out := make(chan string, 16)
	batch(out)
	select {
	case line := <-out:
		assert.Equal(t, "\x0315🔧 ToolCall: builtin > "+queryChannelLogsToolName, line,
			"the visible call keeps its own single-call notice")
	default:
		t.Fatal("the visible call is not swallowed by the hidden clock call beside it")
	}
	assert.Len(t, out, 0, "one line only — a batch with ONE visible call gets no summary line")

	setHiddenTools(t, nil)
	out = make(chan string, 16)
	batch(out)
	select {
	case line := <-out:
		assert.Equal(t, "\x0315🔧 ToolCalls: [builtin] "+currentTimeToolName+", [builtin] "+queryChannelLogsToolName+"\x0F", line,
			"two visible calls get the one multi-call line")
	default:
		t.Fatal("an all-visible batch emits the multi-call line")
	}
	assert.Len(t, out, 0, "the multi-call line replaces the per-call notices")
}
