package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lrstanley/girc"
	logxi "github.com/mgutz/logxi/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newChatLogToolTestRunner builds a NON-ephemeral runner whose command opted
// into the log tools, with [logging] enabled for the test.
func newChatLogToolTestRunner(t *testing.T) *chatRunner {
	t.Helper()
	withLoggingEnabled(t, true)
	cr := newGeneratorToolTestRunner(false, nil)
	cr.cfg = AIConfig{
		Name: "chat", Model: "m", ToolVerbose: boolPtr(false),
		LogTools: boolPtr(true), LogToolsMaxTokens: 4000, LogToolsMaxResults: 50, LogToolsMaxContext: 10, LogToolsWindow: "1h",
	}
	cr.channel, cr.channelRaw = "#st", "#St"
	return cr
}

// runLogToolForTest executes one log-tool call and returns the tool result.
func runLogToolForTest(t *testing.T, cr *chatRunner, call ToolCall) string {
	t.Helper()
	turn := newEphemeralTurnContext(nil)
	turn.Add(ChatMessage{Role: RoleUser, Content: "go"})
	cr.executeToolCalls(turn, []ToolCall{call})
	return lastToolResultText(t, turn)
}

func namedToolCall(name, id, argsJSON string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: argsJSON}}
}

func logToolNames(tools []Tool) []string {
	names := make([]string, len(tools))
	for i, tl := range tools {
		names[i] = tl.Function.Name
	}
	return names
}

func TestToolDefsForConfigLogToolsGated(t *testing.T) {
	on := AIConfig{LogTools: boolPtr(true), LogToolsWindow: "2h", LogToolsMaxResults: 30, LogToolsMaxContext: 4}
	withLoggingEnabled(t, true)
	assert.Equal(t, []string{currentTimeToolName, queryChannelLogsToolName, searchChannelLogsToolName}, logToolNames(toolDefsForConfig(on)),
		"no MCP servers configured: the clock tool and the log tools stand alone (not gated on MCP tools)")

	withLoggingEnabled(t, false)
	assert.Empty(t, toolDefsForConfig(on), "logging disabled: nothing to search, nothing offered")

	withLoggingEnabled(t, true)
	assert.Empty(t, toolDefsForConfig(AIConfig{LogTools: boolPtr(false)}), "the opt-in is off")
	assert.Empty(t, toolDefsForConfig(AIConfig{}), "nil (hand-built) reads as off")

	on.DisabledBuiltinTools = []string{searchChannelLogsToolName}
	assert.Equal(t, []string{currentTimeToolName, queryChannelLogsToolName}, logToolNames(toolDefsForConfig(on)), "a disabled tool is left out of the definitions")
}

func TestSearchChannelLogsToolDefTeachesBehavior(t *testing.T) {
	def := searchChannelLogsToolDef(logToolsSettings{MaxResults: 30, MaxContext: 4})
	f := def.Function
	assert.Equal(t, searchChannelLogsToolName, f.Name)
	assert.NotRegexp(t, clockPattern, f.Description, "the definition carries no clock: one would change the cached prefix every minute")
	assert.Contains(t, f.Description, currentTimeToolName, "it points at the clock tool instead")
	assert.Contains(t, f.Description, "newest first")
	assert.Contains(t, f.Description, "scope is this channel, plus network-wide quit/nick-change events")
	assert.Contains(t, f.Description, "shorter than 3 characters")
	params := f.Parameters.(map[string]any)
	props := params["properties"].(map[string]any)
	for _, p := range []string{"query", "nick", "events", "window", "from", "to", "limit", "context"} {
		assert.Contains(t, props, p, "parameter %q", p)
	}
	assert.Equal(t, []string{}, params["required"], "every argument is optional")
	assert.Contains(t, props["limit"].(map[string]any)["description"], "at most 30")
	assert.Contains(t, props["context"].(map[string]any)["description"], "at most 4")
}

func TestChannelLogQueryToolDefKeepsGeneratorContract(t *testing.T) {
	gen := channelLogQueryToolDef("24h", false)
	assert.Contains(t, gen.Function.Description, "default 24h)")
	assert.NotRegexp(t, clockPattern, gen.Function.Description, "the generator definition carries no clock either")
	assert.Contains(t, gen.Function.Description, currentTimeToolName)
	props := gen.Function.Parameters.(map[string]any)["properties"].(map[string]any)
	assert.Contains(t, props, "nick")
	assert.Contains(t, props, "events")

	chat := channelLogQueryToolDef("1h", true)
	// Both variants send the model to the clock tool for the time (the
	// explicit instruction — not merely a mention of the tool somewhere).
	assert.Contains(t, chat.Function.Description, clockInstruction, "the chat description names where the time comes from")
	assert.Contains(t, gen.Function.Description, clockInstruction, "the generator description names where the time comes from")
	// The pointer is an infix here and a suffix on the search description,
	// so it carries no trailing space of its own — which puts the separator
	// at these two sites: exactly one space between the pointer and the
	// range grammar. And its "window needs no clock" exemption stays:
	// without that clause a small model calls the clock before every window
	// query — a round-trip per log call on generator runs.
	for _, d := range []*FunctionDefinition{chat.Function, gen.Function} {
		assert.Contains(t, d.Description, "needs no clock. Retrieve a recent span",
			"one space between the pointer and the range grammar, the window exemption intact")
		assert.False(t, strings.HasSuffix(d.Description, " "), "no trailing whitespace")
	}
	assert.Contains(t, chat.Function.Description, "default 1h)")
	assert.Contains(t, chat.Function.Description, "search_channel_logs")
}

func TestHandleSearchChannelLogsChatTurn(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var gotSpec LogSearchSpec
	var gotNetwork, gotRaw, gotNorm, gotModel string
	var gotBudget int
	searchChannelLogFn = func(ctx context.Context, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
		gotSpec, gotNetwork, gotRaw, gotNorm, gotModel, gotBudget = spec, network, channelRaw, channelNorm, model, budget
		res := &LogSearchResult{Found: 3, Range: "all time", More: true, Blocks: []LogSearchBlock{
			{{row: ircLog{ID: 9, Channel: "#chan", Command: "PRIVMSG", Nick: "bob", Message: "needle nine", CreatedAt: time.Date(2026, 12, 13, 14, 2, 0, 0, time.UTC)}, hit: true}},
			{{row: ircLog{ID: 5, Channel: "#chan", Command: "PRIVMSG", Nick: "bob", Message: "needle five", CreatedAt: time.Date(2026, 11, 30, 9, 15, 0, 0, time.UTC)}, hit: true}},
			{{row: ircLog{ID: 1, Channel: "#chan", Command: "PRIVMSG", Nick: "bob", Message: "needle one", CreatedAt: time.Date(2026, 11, 1, 9, 15, 0, 0, time.UTC)}, hit: true}},
		}}
		res.ApplyBudget(60, func(string) int { return 10 }) // three 2-line blocks: only two fit
		return res, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle","nick":"Bob","limit":500,"context":40}`))

	assert.Equal(t, "testnet", gotNetwork)
	assert.Equal(t, "#St", gotRaw, "the raw channel spelling rides to the search")
	assert.Equal(t, "#st", gotNorm)
	assert.Equal(t, "m", gotModel)
	assert.Equal(t, 50, gotSpec.Limit, "limit clamped to logtools_max_results")
	assert.Equal(t, 10, gotSpec.Context, "context clamped to logtools_max_context")
	assert.Equal(t, "needle", gotSpec.Query)
	assert.Equal(t, "Bob", gotSpec.Nick)
	assert.Equal(t, 4000, gotBudget, "a fresh turn has the whole per-call budget")
	assert.Equal(t, 50, cr.logTokensUsed, "two blocks (40 tokens) plus the separator (10)")

	assert.Contains(t, result, "Found 3 matching lines in #st on testnet (all time; events: PRIVMSG, NOTICE, TOPIC, KICK; nick: Bob), newest first, 10 lines of context, limit 500 clamped to 50, context 40 clamped to 10, showing the newest 2; more matches may exist — narrow with window/from/to, nick, or events:")
	assert.Contains(t, result, "--- 2026-12-13 ---\n> [14:02] <bob> needle nine\n---\n--- 2026-11-30 ---\n> [09:15] <bob> needle five")
	assert.Contains(t, result, "[... 1 older match not shown to fit the 4000-token budget — narrow with window/from/to, nick, or events ...]")
}

// TestHandleSearchChannelLogsDisclosesOverBudgetFloor pins the two header
// clauses that report a newest block too big for the budget, and that they
// are mutually exclusive: the over-budget clause belongs to the ABSOLUTE
// floor only — one row that still exceeds the budget after trimming — while
// a block that was trimmed and now fits gets the trim clause. Both are cuts
// by SIZE, so each is followed by the header's final clause, which names the
// direct lever for a size cut, `a smaller context` (see
// TestRenderLogSearchResultAdvisoryClause). In every shape the result still
// counts against the turn. (Each call omits `context`, so the headers carry
// the built-in default context — see TestHandleSearchChannelLogsDefaultContext.)
func TestHandleSearchChannelLogsDisclosesOverBudgetFloor(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	const lever = "; narrow with a smaller context, window/from/to, nick, or events:"
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		// ApplyBudget's absolute floor in miniature: one block that alone busts
		// the budget — a one-row block that was never trimmed.
		return &LogSearchResult{Found: 1, Shown: 1, Tokens: 9000, Range: "all time", Lines: []string{"--- 2026-12-13 ---", "> [14:02] <bob> one very long line"}}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Equal(t, "Found 1 matching line in #st on testnet (all time; events: PRIVMSG, NOTICE, TOPIC, KICK), newest first, 10 lines of context, 9000 tokens — the newest block alone exceeds the 4000-token budget"+lever+"\n"+
		"--- 2026-12-13 ---\n> [14:02] <bob> one very long line", result,
		"the over-budget clause, THEN the final clause: a block over budget without ever being trimmed was still cut by size — nothing dropped, so no footer")
	assert.Equal(t, 9000, cr.logTokensUsed, "the over-budget result still counts against the turn")

	// The trimmed case: the newest block was cut from its oldest rows and now
	// fits — the header says so, in the over-budget clause's position, the
	// guidance follows as its own final clause, and the over-budget clause is
	// gone (the result is NOT over). The footer keeps the plain levers.
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		return &LogSearchResult{Found: 6, Shown: 3, Dropped: 3, Tokens: 90, Trimmed: true, Range: "all time", Lines: []string{
			"--- 2026-12-13 ---", "> [14:02] <bob> needle four", "> [14:03] <bob> needle five", "> [14:04] <bob> needle six",
		}}, nil
	}
	cr = newChatLogToolTestRunner(t)
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Contains(t, result, ", newest block trimmed to fit the 4000-token budget, showing the newest 3"+lever,
		"the trim clause sits where the over-budget clause does; the context lever names what shrinks a block")
	assert.NotContains(t, result, "alone exceeds", "a trimmed result is within the budget")
	assert.Contains(t, result, "[... 3 older matches not shown to fit the 4000-token budget — narrow with window/from/to, nick, or events ...]")
	assert.Equal(t, 90, cr.logTokensUsed)

	// Trimmed all the way to the one-row floor and STILL over: the result is
	// over, and the model must know that above all — the over-budget clause
	// wins over the trim clause; the "showing the newest 1", the final
	// advisory clause and the footer still disclose what was lost.
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		return &LogSearchResult{Found: 3, Shown: 1, Dropped: 2, Tokens: 9000, Trimmed: true, Range: "all time", Lines: []string{"--- 2026-12-13 ---", "> [14:02] <bob> one very long line"}}, nil
	}
	cr = newChatLogToolTestRunner(t)
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Contains(t, result, ", 9000 tokens — the newest block alone exceeds the 4000-token budget, showing the newest 1"+lever)
	assert.NotContains(t, result, "trimmed to fit", "it was trimmed, and did not fit — never claim it did")
}

// TestRenderLogSearchResultAdvisoryClause pins the tail of the search
// header. The "narrow with …" guidance is ONE clause, always the LAST, and
// appears at most once: the more-matches clause carries it when the walk
// stopped at the limit (`More`); otherwise a standalone `;` clause carries
// it, exactly when the result was cut by SIZE — the newest block trimmed, or
// over the budget even at its one-row floor. The guidance NAMES THE DIRECT
// LEVER for a size cut, `a smaller context` (a block is at
// most hits × (2·context + 1) rows); a result that is only `More` was cut by the
// walk's limit and keeps the plain levers. (Until the Dec 2026 polish pass
// the trim clause closed with `; narrow with …` in the middle of the
// comma-separated list, the guidance repeated when both fired, and a block
// over budget without a trim got none.) The whole header line is asserted,
// up to the `:` that ends it; the footer is unchanged and says it, with the
// plain levers, whenever hits were dropped.
func TestRenderLogSearchResultAdvisoryClause(t *testing.T) {
	const lever = "a smaller context, "
	const guidance = "narrow with " + lever + "window/from/to, nick, or events" // a size cut
	const plain = "narrow with window/from/to, nick, or events"                 // only More
	const events = " (all time; events: PRIVMSG, NOTICE, TOPIC, KICK), newest first"
	const head = "Found 3 matching lines in #st on testnet" + events
	const head1 = "Found 1 matching line in #st on testnet" + events
	const trim = ", newest block trimmed to fit the 4000-token budget"
	const over = ", 9000 tokens — the newest block alone exceeds the 4000-token budget"
	const showing = ", showing the newest 1"
	const morePlain = "; more matches may exist — " + plain
	const moreLever = "; more matches may exist — " + guidance
	const own = "; " + guidance
	lines := []string{"--- 2026-12-13 ---", "> [14:02] <bob> needle"}
	cases := []struct {
		name     string
		res      *LogSearchResult
		wantHead string
	}{
		{
			name:     "neither: no advisory clause",
			res:      &LogSearchResult{Found: 3, Shown: 3, Range: "all time", Lines: lines},
			wantHead: head,
		},
		{
			name:     "more alone: unchanged text, no context lever",
			res:      &LogSearchResult{Found: 3, Shown: 1, Dropped: 2, More: true, Range: "all time", Lines: lines},
			wantHead: head + showing + morePlain,
		},
		{
			name:     "trimmed alone: the standalone clause, with the context lever",
			res:      &LogSearchResult{Found: 3, Shown: 1, Dropped: 2, Trimmed: true, Range: "all time", Lines: lines},
			wantHead: head + trim + showing + own,
		},
		{
			name:     "trimmed and more: exactly once, in the more-matches clause, with the context lever",
			res:      &LogSearchResult{Found: 3, Shown: 1, Dropped: 2, Trimmed: true, More: true, Range: "all time", Lines: lines},
			wantHead: head + trim + showing + moreLever,
		},
		{
			name:     "a one-row block never trimmed, over budget, nothing dropped: the over-budget clause, then the standalone clause with the context lever",
			res:      &LogSearchResult{Found: 1, Shown: 1, Tokens: 9000, Range: "all time", Lines: lines},
			wantHead: head1 + over + own,
		},
		{
			name:     "the absolute floor with rows dropped: over-budget clause, showing the newest, then the standalone clause",
			res:      &LogSearchResult{Found: 3, Shown: 1, Dropped: 2, Tokens: 9000, Range: "all time", Lines: lines},
			wantHead: head + over + showing + own,
		},
		{
			name:     "the absolute floor after a trim: over-budget wins the list, the standalone clause still closes",
			res:      &LogSearchResult{Found: 3, Shown: 1, Dropped: 2, Tokens: 9000, Trimmed: true, Range: "all time", Lines: lines},
			wantHead: head + over + showing + own,
		},
		{
			name:     "over budget and more, never trimmed: the more-matches clause once, with the context lever",
			res:      &LogSearchResult{Found: 3, Shown: 1, Dropped: 2, Tokens: 9000, More: true, Range: "all time", Lines: lines},
			wantHead: head + over + showing + moreLever,
		},
	}
	tc := &logToolContext{channel: "#st", network: "testnet"}
	// The handler hands the renderer a defaulted spec; the events it lists
	// come from it.
	spec := LogSearchSpec{Query: "needle", Events: defaultLogEvents}
	const budget = 4000
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := renderLogSearchResult(c.res, spec, tc, nil, budget)
			header, body, ok := strings.Cut(out, ":\n")
			require.True(t, ok, "the header ends with a colon and a newline: %q", out)
			assert.Equal(t, c.wantHead, header)
			assert.LessOrEqual(t, strings.Count(header, "narrow with"), 1, "the guidance appears at most once in the header")
			sizeCut := c.res.Trimmed || c.res.Tokens > budget
			assert.Equal(t, sizeCut, strings.Contains(header, lever), "the context lever is named exactly when the result was cut by size")
			want := strings.Join(lines, "\n")
			if c.res.Dropped > 0 {
				want += "\n[... 2 older matches not shown to fit the 4000-token budget — narrow with window/from/to, nick, or events ...]"
			}
			assert.Equal(t, want, body, "the blocks and the footer are unchanged")
		})
	}
}

// TestHandleSearchChannelLogsCanceledTurn: a search that ended because the
// turn's context was cancelled — ^stop, a queue cancel, shutdown — or ran
// out of time is not a failure to log: the stop or timeout is already
// announced elsewhere, so an ERROR line for it is noise. The handler returns
// `error: search canceled`, logs no `channel log search failed` line (no
// ERROR line at all) and charges nothing to the turn, while every other
// error keeps today's logged path (TestHandleLogToolsFailureLinesNameTool).
// The first half runs against the seam, returning exactly what the walk
// returns once its ctx is done; the second goes through the REAL search.
func TestHandleSearchChannelLogsCanceledTurn(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var gotCtx context.Context
	searchChannelLogFn = func(ctx context.Context, _ LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		gotCtx = ctx
		// What searchChannelLogFrom returns once its ctx is done.
		return nil, fmt.Errorf("searching logs: %w", ctx.Err())
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	var buf bytes.Buffer
	logger := logxi.NewLogger3(logxi.NewConcurrentWriter(&buf), "test", logxi.NewJSONFormatter("test"))
	logger.SetLevel(logxi.LevelAll)
	errorLines := func() []string {
		var msgs []string
		for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			entry := map[string]any{}
			if err := json.Unmarshal([]byte(l), &entry); err != nil {
				t.Fatalf("log line is not JSON: %v\n%s", err, l)
			}
			if entry["_l"] == "ERR" {
				msgs = append(msgs, fmt.Sprint(entry["_m"]))
			}
		}
		return msgs
	}
	cr := newChatLogToolTestRunner(t)
	cr.logger = logger
	stopped, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cancel()
	cr.ctx = stopped      // ^stop, a queue cancel or shutdown: the runner's context
	cr.logTokensUsed = 30 // an earlier log tool's delivery this turn

	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Equal(t, cr.ctx, gotCtx, "the search runs under the runner's context")
	assert.Equal(t, "error: search canceled", result, "one stable line for the model — not the wrapped sentinel's text")
	assert.Equal(t, 30, cr.logTokensUsed, "a canceled search charges nothing to the turn")
	assert.Empty(t, errorLines(), "no ERROR line at all — the stop is already announced; got: %s", buf.String())

	// A deadline is the same non-event.
	buf.Reset()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancelExpired)
	cr = newChatLogToolTestRunner(t)
	cr.logger = logger
	cr.ctx = expired
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c2", `{"query":"needle"}`))
	assert.Equal(t, cr.ctx, gotCtx, "and so does a timed-out turn")
	assert.Equal(t, "error: search canceled", result)
	assert.Zero(t, cr.logTokensUsed)
	assert.Empty(t, errorLines(), "a timed-out search logs no ERROR line either; got: %s", buf.String())

	// End to end, through the REAL search: a log directory with a hit, and
	// a runner whose context is done. The live half proves the fixture would
	// have matched — the cancel is what stopped it.
	rows := ctxRows(3, map[int]bool{2: true})
	for i := range rows {
		rows[i].Channel = "#st"
	}
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", rows)
	configMu.Lock()
	oldDir := config.Logging.Dir
	config.Logging.Dir = dir
	configMu.Unlock()
	t.Cleanup(func() {
		configMu.Lock()
		config.Logging.Dir = oldDir
		configMu.Unlock()
	})
	searchChannelLogFn = orig

	cr = newChatLogToolTestRunner(t)
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c3", `{"query":"needle"}`))
	assert.Contains(t, result, "Found 1 matching line in #st on testnet (all time; events: PRIVMSG, NOTICE, TOPIC, KICK), newest first, 10 lines of context:",
		"the fixture matches for a live turn")
	assert.Positive(t, cr.logTokensUsed)

	cr = newChatLogToolTestRunner(t)
	stopped, cancel = context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cancel()
	cr.ctx = stopped
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c4", `{"query":"needle"}`))
	assert.Equal(t, "error: search canceled", result, "the runner's context is what the real search runs under")
	assert.Zero(t, cr.logTokensUsed)
}

func TestHandleSearchChannelLogsPerTurnBudget(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var gotBudgets []int
	searchChannelLogFn = func(ctx context.Context, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
		gotBudgets = append(gotBudgets, budget)
		// A no-hit result as searchChannelLogFrom returns it: Range set
		// (both of its return sites label the range), Lines nil — the
		// header must come from the result's own label.
		return &LogSearchResult{Range: "all time"}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	cr.logTokensUsed = 10000 // of the 12000-token per-turn cap (3 × 4000)
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Equal(t, []int{2000}, gotBudgets, "the per-call budget shrinks to what the turn has left")
	assert.Contains(t, result, "No matching lines found in #st on testnet (all time; events: PRIVMSG, NOTICE, TOPIC, KICK).")

	cr.logTokensUsed = 12000
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c2", `{"query":"needle"}`))
	assert.Len(t, gotBudgets, 1, "an exhausted turn never reaches the search")
	assert.Equal(t, "error: log tool budget for this turn is exhausted (used 12000 of 12000 tokens) — answer with what you already have", result)
}

func TestHandleSearchChannelLogsNotOfferedToGenerators(t *testing.T) {
	setupNoticesDefaults(t)
	lq := &generatorLogQuery{spec: LogQuerySpec{Window: "24h", MaxTokens: 60000, Events: defaultLogEvents}, channelRaw: "#St", channel: "#st", name: "summary"}
	cr := newGeneratorToolTestRunner(true, lq)
	assert.Equal(t, []string{currentTimeToolName, queryChannelLogsToolName}, logToolNames(cr.getTools()), "generators get the clock tool and exactly the transcript tool — never the search tool")
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Equal(t, "error: search_channel_logs is not available on this command", result)
}

func TestHandleSearchChannelLogsValidationBeforeSearch(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	searchChannelLogFn = func(ctx context.Context, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
		t.Fatal("the search must not run for invalid arguments")
		return nil, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)

	cases := []struct{ id, args, wantErr string }{
		{"short", `{"query":"ab"}`, "shorter than 3 characters"},
		{"both", `{"window":"1h","from":"2026-10-06 18:00"}`, "provide either window or from/to, not both"},
		{"event", `{"events":["FOO"]}`, `"FOO" is not a loggable IRC command`},
		{"nul", `{"query":"a\u0000b"}`, "NUL"},
		{"window", `{"window":"12x"}`, "invalid window duration"},
		{"to", `{"query":"x","to":"2026-10-06 18:00"}`, `"from"`},
		{"json", `{not json`, "failed to parse tool arguments"},
	}
	for _, tc := range cases {
		result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c_"+tc.id, tc.args))
		assert.Contains(t, result, "error: ", tc.id)
		assert.Contains(t, result, tc.wantErr, "args %s", tc.args)
	}
}

func TestHandleSearchChannelLogsAcceptsEventsAsString(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var got LogSearchSpec
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		got = spec
		return &LogSearchResult{}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)

	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"events":"QUIT","nick":"bob"}`))
	assert.Equal(t, []string{"QUIT"}, got.Events, `"events": "QUIT" is one event, not a parse error`)
	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c2", `{"events":["QUIT","NICK"]}`))
	assert.Equal(t, []string{"QUIT", "NICK"}, got.Events)
	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c3", `{"events":[]}`))
	assert.Equal(t, defaultLogEvents, got.Events, "an explicit empty list means the default")
}

// TestHandleSearchChannelLogsDefaultsForZeroAndNegativeArgs pins the LIMIT's
// rule: an absent, zero or negative limit all mean the default (a zero limit
// would return nothing, so it cannot be a value). The CONTEXT argument has
// its own rule — an explicit 0 IS a value — pinned by
// TestHandleSearchChannelLogsDefaultContext.
func TestHandleSearchChannelLogsDefaultsForZeroAndNegativeArgs(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var got LogSearchSpec
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		got = spec
		return &LogSearchResult{}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)

	for i, args := range []string{`{"query":"needle","limit":0,"context":0}`, `{"query":"needle","limit":-5,"context":-3}`, `{"query":"needle"}`} {
		runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c"+string(rune('0'+i)), args))
		assert.Equal(t, 20, got.Limit, "args %s", args)
	}
}

// TestHandleSearchChannelLogsDefaultContext pins the CONTEXT argument's
// rule: absent or negative means the configured default (the built-in 10
// here), an explicit 0 is a VALUE — matching lines only, the model's opt-out
// — an explicit value is honored, and nothing exceeds the cap. An over-cap
// EXPLICIT argument is clamped and told; an over-cap DEFAULT is capped
// silently (the model asked for nothing).
func TestHandleSearchChannelLogsDefaultContext(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var got LogSearchSpec
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		got = spec
		return &LogSearchResult{Found: 1, Range: "all time", Blocks: []LogSearchBlock{
			{{row: ircLog{ID: 9, Channel: "#st", Command: "PRIVMSG", Nick: "bob", Message: "needle", CreatedAt: time.Date(2026, 12, 13, 14, 2, 0, 0, time.UTC)}, hit: true}},
		}}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	withLoggingContextKnobs(t, 0, nil)

	tests := []struct {
		name        string
		args        string
		defaultCtx  *int // the command's logtools_default_context; nil = unset
		wantContext int
		wantNote    string // a clamp note the header must carry; "" = none
	}{
		{"absent: the built-in default", `{}`, nil, 10, ""},
		{"negative: unset, the default", `{"context":-3}`, nil, 10, ""},
		{"an explicit 0: matching lines only", `{"context":0}`, nil, 0, ""},
		{"an explicit value", `{"context":3}`, nil, 3, ""},
		{"an explicit value above the cap: clamped and told", `{"context":99}`, nil, 10, "context 99 clamped to 10"},
		{"the command's default", `{}`, intPtr(7), 7, ""},
		{"the command's default of 0: off", `{}`, intPtr(0), 0, ""},
		{"a default above the cap, absent: capped, silently", `{}`, intPtr(40), 10, ""},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cr := newChatLogToolTestRunner(t) // this runner's command caps context at 10
			cr.cfg.LogToolsDefaultContext = tc.defaultCtx
			result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, fmt.Sprintf("c%d", i), tc.args))
			assert.Equal(t, tc.wantContext, got.Context, "the context the search receives")
			if tc.wantNote == "" {
				assert.NotContains(t, result, "clamped", "no clamp note: nothing explicit was over the cap")
			} else {
				assert.Contains(t, result, tc.wantNote)
			}
			if tc.wantContext > 0 {
				assert.Contains(t, result, fmt.Sprintf(", %d lines of context", tc.wantContext), "the header states the context in effect")
			} else {
				assert.NotContains(t, result, "of context")
			}
		})
	}
}

func TestHandleChannelLogQueryChatTurn(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	var gotSpec LogQuerySpec
	var gotRaw string
	fetchChannelLogFn = func(spec LogQuerySpec, network, channelRaw, channelNorm, model string, now time.Time) (*LogWindowResult, error) {
		gotSpec, gotRaw = spec, channelRaw
		return &LogWindowResult{Lines: []string{"[09:00] <a> hello"}, Tokens: 5, TotalLines: 1, FetchCapped: true}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{"nick":"Bob","events":["QUIT"]}`))
	assert.Equal(t, "1h", gotSpec.Window, "chat turns default to logtools_window")
	assert.Equal(t, 800, gotSpec.FetchCap, "the fetch cap is budget/5")
	assert.Equal(t, 4000, gotSpec.MaxTokens)
	assert.Equal(t, "Bob", gotSpec.Nick)
	assert.Equal(t, []string{"QUIT"}, gotSpec.Events, "the tool argument overrides the default event set")
	assert.Equal(t, "#St", gotRaw, "the raw channel spelling rides to the fetch")
	assert.Equal(t, 5, cr.logTokensUsed)
	assert.Contains(t, result, "Channel activity for #st on testnet, last 1h0m (1 lines, 5 tokens) (only the newest 800 lines of this range were read — use a narrower window for older lines):")
	assert.Contains(t, result, "[09:00] <a> hello")
}

func TestHandleChannelLogQueryUnknownEvent(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	fetchChannelLogFn = func(spec LogQuerySpec, network, channelRaw, channelNorm, model string, now time.Time) (*LogWindowResult, error) {
		t.Fatal("the fetch must not run for an unknown event")
		return nil, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{"events":["NOPE"]}`))
	assert.Contains(t, result, `error: events: "NOPE" is not a loggable IRC command`)
}

func TestHandleChannelLogQueryEmptyChannelRawMatchesNormalizedOnly(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	var gotRaw string
	fetchChannelLogFn = func(spec LogQuerySpec, network, channelRaw, channelNorm, model string, now time.Time) (*LogWindowResult, error) {
		gotRaw = channelRaw
		return &LogWindowResult{}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	cr.channelRaw = "" // an async-delivery runner knows only the normalized channel
	result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{}`))
	assert.Empty(t, gotRaw)
	assert.Equal(t, []string{"#st"}, logScopeChannels(gotRaw, "#st", defaultLogEvents), "a single-entry scope, no duplicates")
	assert.Contains(t, result, "No channel activity found in the last 1h0m.")
}

func TestLogToolsHonorDisabledBuiltinTools(t *testing.T) {
	setupNoticesDefaults(t)
	cr := newChatLogToolTestRunner(t)
	cr.cfg.DisabledBuiltinTools = []string{searchChannelLogsToolName, queryChannelLogsToolName}
	assert.Contains(t, runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{}`)), "is disabled for this command")
	assert.Contains(t, runLogToolForTest(t, cr, generatorLogToolCall("c2", `{}`)), "is disabled for this command")
}

func TestGetToolServerNameLabelsLogToolsBuiltin(t *testing.T) {
	assert.Equal(t, "builtin", getToolServerName(queryChannelLogsToolName))
	assert.Equal(t, "builtin", getToolServerName(searchChannelLogsToolName))
}

func TestCountRequestTokensIncludesLogToolDefs(t *testing.T) {
	withLoggingEnabled(t, true)
	msgs := []ChatMessage{{Role: RoleUser, Content: "hi"}}
	off := countRequestTokens("gpt-4o", msgs, toolDefsForConfig(AIConfig{}))
	on := countRequestTokens("gpt-4o", msgs, toolDefsForConfig(AIConfig{LogTools: boolPtr(true)}))
	assert.Equal(t, 0, off.Tools)
	assert.Equal(t, 3, on.Tools, "/tokencount sees the same definitions the request will carry")
	assert.Greater(t, on.ToolTokens, off.ToolTokens)
}

func TestChatSetsRunnerChannelRaw(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatGateCompletion(w, "ok")
	}))
	t.Cleanup(server.Close)
	setChatGateServices(t, server.URL+"/v1")

	runnerCh := make(chan *chatRunner, 1)
	orig := newChatRunnerFn
	newChatRunnerFn = func(network Network, client *girc.Client, cfg AIConfig, ctx context.Context, out chan<- string) chatRunnerInterface {
		cr := newChatRunner(network, client, cfg)
		runnerCh <- cr
		cr.ctx = ctx
		cr.outputCh = out
		return cr
	}
	t.Cleanup(func() { newChatRunnerFn = orig })

	userID := ensureTestUser(t, "testnet", "valveuser")
	sid := createTestSession(t, "testnet", "#valve", "valveuser", "testchat", "", "")
	insertTestMessage(t, sid, "system", "sys")

	out := make(chan string, 50)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		chat(Network{Name: "testnet"}, chatGateClient(), chatGateEvent("valveuser", "#Valve"), makeTestAIConfig(), context.Background(), out, chatGateUser(userID, "valveuser"), "hi")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("chat() never returned")
	}
	runner := <-runnerCh
	assert.Equal(t, "#Valve", runner.channelRaw, "the relayed spelling is what the log store matches")
	assert.Equal(t, normalizeIRC("#Valve", getCasemapping("testnet")), runner.channel, "the normalized channel is unchanged")
}

// TestHandleChannelLogQueryDefaultsHandBuiltGeneratorSpec pins the
// defense-in-depth defaulting on the generator path: a log-retrieval
// context whose spec skipped the defaults (hand-built — production specs
// are defaulted at config load and by generator()) still runs with the
// documented defaults, and its budget is the DEFAULTED per-call budget.
// A raw zero MaxTokens read as the budget would refuse the call with the
// chat-turn "exhausted" wording on a turn that has no per-turn cap at all.
func TestHandleChannelLogQueryDefaultsHandBuiltGeneratorSpec(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	var gotSpec LogQuerySpec
	fetchChannelLogFn = func(spec LogQuerySpec, network, channelRaw, channelNorm, model string, now time.Time) (*LogWindowResult, error) {
		gotSpec = spec
		return &LogWindowResult{}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })

	cr := newGeneratorToolTestRunner(true, &generatorLogQuery{name: "x"})
	result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{}`))
	assert.NotContains(t, result, "exhausted", "a generator turn has no per-turn cap to exhaust")
	assert.Equal(t, defaultLogMaxTokens, gotSpec.MaxTokens, "the budget is the defaulted per-call budget")
	assert.Equal(t, defaultLogWindow, gotSpec.Window, "the defaulted window is the tool's default")
	assert.Equal(t, defaultLogEvents, gotSpec.Events)
	assert.Zero(t, gotSpec.FetchCap, "generators keep the full walk")
	assert.Contains(t, result, "No channel activity found in the last "+formatDuration(24*time.Hour)+".")
}

// TestHandleSearchChannelLogsRangeWording: the search tool surfaces the
// transcript tool's range wording (rangeBounds, reached through
// searchRange) for every range mistake — the text the model already knows
// from query_channel_logs — and never reaches the search with one; a
// valid range reaches the search intact.
func TestHandleSearchChannelLogsRangeWording(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var calls int
	var got LogSearchSpec
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		calls++
		got = spec
		return &LogSearchResult{Range: "from 2026-10-06 18:00 to 2026-10-06 19:00"}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)

	for _, tc := range []struct{ id, args, wantErr string }{
		{"from_format", `{"query":"needle","from":"2026-10-06"}`, `invalid "from" "2026-10-06"`},
		{"after", `{"query":"needle","from":"2026-10-07 18:00","to":"2026-10-06 23:59"}`, `"from" 2026-10-07 18:00 is after "to" 2026-10-06 23:59`},
	} {
		result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c_"+tc.id, tc.args))
		assert.Contains(t, result, "error: ", tc.id)
		assert.Contains(t, result, tc.wantErr, "args %s", tc.args)
	}
	assert.Zero(t, calls, "no range mistake reaches the search")

	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c_ok", `{"query":"needle","from":"2026-10-06 18:00","to":"2026-10-06 19:00"}`))
	assert.Equal(t, 1, calls)
	assert.Equal(t, "2026-10-06 18:00", got.From)
	assert.Equal(t, "2026-10-06 19:00", got.To)
	assert.Empty(t, got.Window, "range mode rides to the search with no relative window")
	assert.Contains(t, result, "No matching lines found in #st on testnet (from 2026-10-06 18:00 to 2026-10-06 19:00; events: PRIVMSG, NOTICE, TOPIC, KICK).")
}

// TestHandleSearchChannelLogsObservabilityLine pins the per-search INFO
// line (spec §10): the tool name, query (log-truncated), filters, resolved
// range, files walked, found/shown/dropped, tokens, budget, elapsed, and a
// bounded result preview riding the same line, like MCP tool results. The
// logger is logxi over a buffer writer with the JSON formatter pinned
// explicitly so the line shape does not depend on TTY detection;
// SetLevel(LevelAll) per the house convention.
func TestHandleSearchChannelLogsObservabilityLine(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		return &LogSearchResult{Found: 2, Shown: 1, Dropped: 1, FilesWalked: 3, Range: "all time", Tokens: 40,
			Lines: []string{"--- 2026-12-13 ---", "> [14:02] <bob> needle nine"}}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	var buf bytes.Buffer
	logger := logxi.NewLogger3(logxi.NewConcurrentWriter(&buf), "test", logxi.NewJSONFormatter("test"))
	logger.SetLevel(logxi.LevelAll)
	cr := newChatLogToolTestRunner(t)
	cr.logger = logger
	withLoggingContextKnobs(t, 0, nil) // the line must report the BUILT-IN default context (10): no ambient root value

	longQuery := strings.Repeat("x", toolResultLogLimit+100) + " needle"
	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1",
		`{"query":`+strconv.Quote(longQuery)+`,"nick":"Bob","events":["QUIT"],"window":"2h"}`))

	var dispatch, line map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		entry := map[string]any{}
		if err := json.Unmarshal([]byte(l), &entry); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, l)
		}
		switch entry["_m"] {
		case "log tool call":
			dispatch = entry
		case "channel log search":
			line = entry
		}
	}
	require.NotNil(t, dispatch, "the dispatch line names the tool; got: %s", buf.String())
	assert.Equal(t, "INF", dispatch["_l"])
	assert.Equal(t, searchChannelLogsToolName, dispatch["tool"])

	require.NotNil(t, line, "one INFO line per search; got: %s", buf.String())
	assert.Equal(t, "INF", line["_l"])
	assert.Equal(t, searchChannelLogsToolName, line["tool"], "the line names its own tool (self-sufficient without the dispatch line)")
	assert.Equal(t, "chat", line["trigger"])
	assert.Equal(t, truncateForLog(longQuery, toolResultLogLimit), line["query"], "the query is log-truncated")
	assert.Equal(t, "Bob", line["nick"])
	assert.Equal(t, []any{"QUIT"}, line["events"])
	assert.Equal(t, "all time", line["range"])
	assert.Equal(t, 10.0, line["context"], "the context lines in effect — the built-in default here, since the call omits it: an admin can tell a model-sent 0 from a config OFF")
	assert.Equal(t, 3.0, line["files"])
	assert.Equal(t, 2.0, line["found"])
	assert.Equal(t, 1.0, line["shown"])
	assert.Equal(t, 1.0, line["dropped"])
	assert.Equal(t, 40.0, line["tokens"])
	assert.Equal(t, 4000.0, line["budget"])
	assert.Contains(t, line, "elapsed")
	assert.Equal(t, "--- 2026-12-13 ---\n> [14:02] <bob> needle nine", line["result"], "the result preview rides the same line")
}

// TestChatTurnOffersAndDispatchesLogTools is the end-to-end wiring pin
// (spec "Tools and wiring"): through the real chat() path, on a command
// that opted in, the request on the wire carries both log tool
// definitions (a command that did not opt in carries neither), a
// search_channel_logs call the model makes is dispatched with the
// RELAYED channel spelling, and the result is persisted as the tool row
// the next round sends — the persistence the per-turn cap exists for.
func TestChatTurnOffersAndDispatchesLogTools(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)
	withLoggingEnabled(t, true)

	orig := searchChannelLogFn
	var gotRaw, gotNorm string
	searchChannelLogFn = func(ctx context.Context, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
		gotRaw, gotNorm = channelRaw, channelNorm
		return &LogSearchResult{Range: "last 2h0m"}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	searchArgs := strconv.Quote(`{"query":"needle","window":"2h"}`)
	var mu sync.Mutex
	var bodies []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(raw))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 2 {
			// The opted-in command's first round: the model searches.
			fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_s1","type":"function","function":{"name":"search_channel_logs","arguments":%s}}]},"finish_reason":"tool_calls"}]}`, searchArgs)
			return
		}
		chatGateCompletion(w, "done")
	}))
	t.Cleanup(func() { api.Close() })
	setChatGateServices(t, api.URL+"/v1")

	userID := ensureTestUser(t, "testnet", "loguser")
	sid := createTestSession(t, "testnet", "#logchan", "loguser", "testchat", "", "")
	insertTestMessage(t, sid, "system", "sys")
	runChat := func(cfg AIConfig, question string) {
		t.Helper()
		out := make(chan string, 50)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer close(out)
			chat(Network{Name: "testnet"}, chatGateClient(), chatGateEvent("loguser", "#LogChan"), cfg, context.Background(), out, chatGateUser(userID, "loguser"), question)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("chat() never returned")
		}
	}

	// A command that did not opt in: neither log tool is on the wire.
	runChat(makeTestAIConfig(), "plain question")
	mu.Lock()
	require.Len(t, bodies, 1, "the plain command completes in one round")
	assert.NotContains(t, bodies[0], queryChannelLogsToolName)
	assert.NotContains(t, bodies[0], searchChannelLogsToolName)
	mu.Unlock()

	// The opted-in command: definitions on the wire, the call dispatched
	// with the relayed spelling, the result in the session.
	optIn := makeTestAIConfig()
	optIn.LogTools = boolPtr(true)
	runChat(optIn, "find the needle")

	mu.Lock()
	require.GreaterOrEqual(t, len(bodies), 3)
	first, second := bodies[1], bodies[2]
	mu.Unlock()
	assert.Contains(t, first, `"name":"`+queryChannelLogsToolName+`"`, "round 1 offers the transcript tool")
	assert.Contains(t, first, `"name":"`+searchChannelLogsToolName+`"`, "round 1 offers the search tool")
	assert.Equal(t, "#LogChan", gotRaw, "the relayed spelling rides from the event to the search")
	assert.Equal(t, "#logchan", gotNorm)
	result := "No matching lines found in #logchan on testnet (last 2h0m; events: PRIVMSG, NOTICE, TOPIC, KICK)."
	assert.Contains(t, second, result, "round 2 carries the search result")

	msgs, err := sessionMgr.GetMessages(sid)
	require.NoError(t, err)
	var toolRows []ChatMessage
	for _, m := range msgs {
		if m.Role == RoleTool {
			toolRows = append(toolRows, m)
		}
	}
	require.Len(t, toolRows, 1, "exactly one tool row is persisted")
	assert.Equal(t, result, toolRows[0].Content)
	assert.Equal(t, "call_s1", toolRows[0].ToolCallID)
}

// TestHandleChannelLogQueryPerTurnBudget: the transcript tool draws on the
// SAME per-turn budget as the search tool — the counter is shared, so the
// budget shrinks with what either tool already delivered — and an
// exhausted turn refuses EITHER tool before it reads a log.
func TestHandleChannelLogQueryPerTurnBudget(t *testing.T) {
	setupNoticesDefaults(t)
	origFetch, origSearch := fetchChannelLogFn, searchChannelLogFn
	var fetchBudgets, searchBudgets []int
	fetchChannelLogFn = func(spec LogQuerySpec, _ string, _, _, _ string, _ time.Time) (*LogWindowResult, error) {
		fetchBudgets = append(fetchBudgets, spec.MaxTokens)
		return &LogWindowResult{Tokens: spec.MaxTokens}, nil // delivers exactly its budget
	}
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, budget int, _ time.Time) (*LogSearchResult, error) {
		searchBudgets = append(searchBudgets, budget)
		return &LogSearchResult{Range: "all time", Tokens: budget}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = origFetch; searchChannelLogFn = origSearch })

	cr := newChatLogToolTestRunner(t)
	runLogToolForTest(t, cr, generatorLogToolCall("t1", `{}`))
	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "s1", `{"query":"needle"}`))
	assert.Equal(t, 8000, cr.logTokensUsed, "the counter is shared by both tools")

	cr.logTokensUsed = 10000
	result := runLogToolForTest(t, cr, generatorLogToolCall("t2", `{}`))
	assert.Equal(t, []int{4000, 2000}, fetchBudgets, "the transcript's per-call budget shrinks to what the turn has left")
	assert.Equal(t, 12000, cr.logTokensUsed, "the per-turn cap (3 × 4000) is reached")
	assert.Contains(t, result, "No channel activity found in the last 1h0m.")

	exhausted := "error: log tool budget for this turn is exhausted (used 12000 of 12000 tokens) — answer with what you already have"
	result = runLogToolForTest(t, cr, generatorLogToolCall("t3", `{}`))
	assert.Equal(t, exhausted, result, "the transcript tool is refused on an exhausted turn")
	assert.Equal(t, []int{4000, 2000}, fetchBudgets, "an exhausted turn never reaches the fetch")
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "s2", `{"query":"needle"}`))
	assert.Equal(t, exhausted, result, "and so is the search tool")
	assert.Equal(t, []int{4000}, searchBudgets, "an exhausted turn never reaches the search")
}

// TestHandleChannelLogQueryGeneratorExemptFromTurnCap: generators are
// ephemeral — nothing persists — so every call gets the full [name.log]
// per-call budget no matter how much the turn already delivered; the
// 20-iteration tool-loop cap is the only multi-call bound (spec §7.5).
func TestHandleChannelLogQueryGeneratorExemptFromTurnCap(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	var budgets []int
	fetchChannelLogFn = func(spec LogQuerySpec, _ string, _, _, _ string, _ time.Time) (*LogWindowResult, error) {
		budgets = append(budgets, spec.MaxTokens)
		return &LogWindowResult{Tokens: spec.MaxTokens}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })

	cr := newGeneratorToolTestRunner(true, &generatorLogQuery{
		spec:       LogQuerySpec{Window: "24h", MaxTokens: 60000, Events: defaultLogEvents},
		channelRaw: "#St", channel: "#st", name: "summary",
	})
	// Five full-budget calls: far past the 3 × 60000 a chat turn would be
	// capped at.
	for i := 0; i < 5; i++ {
		result := runLogToolForTest(t, cr, generatorLogToolCall(fmt.Sprintf("c%d", i), `{}`))
		assert.Contains(t, result, "No channel activity found in the last 1d0h.", "call %d is served", i)
	}
	assert.Equal(t, []int{60000, 60000, 60000, 60000, 60000}, budgets, "every call gets the full per-call budget")
}

// TestToolDefsForConfigLeavesOutEachDisabledLogTool: disabled_builtin_tools
// removes exactly the named log tool from the advertised definitions —
// the transcript side and the pair, next to the search side that
// TestToolDefsForConfigLogToolsGated pins.
func TestToolDefsForConfigLeavesOutEachDisabledLogTool(t *testing.T) {
	withLoggingEnabled(t, true)
	base := AIConfig{LogTools: boolPtr(true)}
	assert.Equal(t, []string{currentTimeToolName, queryChannelLogsToolName, searchChannelLogsToolName}, logToolNames(toolDefsForConfig(base)))

	onlySearch := base
	onlySearch.DisabledBuiltinTools = []string{queryChannelLogsToolName}
	assert.Equal(t, []string{currentTimeToolName, searchChannelLogsToolName}, logToolNames(toolDefsForConfig(onlySearch)), "a disabled transcript tool is not advertised")

	onlyQuery := base
	onlyQuery.DisabledBuiltinTools = []string{searchChannelLogsToolName}
	assert.Equal(t, []string{currentTimeToolName, queryChannelLogsToolName}, logToolNames(toolDefsForConfig(onlyQuery)), "a disabled search tool is not advertised")

	both := base
	both.DisabledBuiltinTools = []string{queryChannelLogsToolName, searchChannelLogsToolName}
	assert.Empty(t, toolDefsForConfig(both), "both disabled: nothing is advertised")
}

// TestGetToolsEphemeralOffersTheGeneratorLogToolDef: the generator turn's
// query_channel_logs definition is the GENERATOR text — it must never point
// the model at search_channel_logs, which generator turns are not offered.
func TestGetToolsEphemeralOffersTheGeneratorLogToolDef(t *testing.T) {
	setupNoticesDefaults(t)
	cr := newGeneratorToolTestRunner(true, &generatorLogQuery{
		spec:       LogQuerySpec{Window: "24h", MaxTokens: 60000, Events: defaultLogEvents},
		channelRaw: "#St", channel: "#st", name: "summary",
	})
	tools := cr.getTools()
	require.Len(t, tools, 2, "the clock tool and the transcript tool")
	desc := tools[1].Function.Description
	assert.NotContains(t, desc, searchChannelLogsToolName, "a generator cannot search: its transcript def must not say so")
	assert.Contains(t, desc, "Call this before summarizing or referencing channel history.")
}

// TestLogToolsCallNoticeFollowsHiddenTools: an unhidden log-tool call emits
// the same builtin call notice as every other builtin; a hidden one emits
// nothing (both log tools are in the default hidden_tools).
func TestLogToolsCallNoticeFollowsHiddenTools(t *testing.T) {
	setupNoticesDefaults(t)
	origFetch := fetchChannelLogFn
	fetchChannelLogFn = func(spec LogQuerySpec, _ string, _, _, _ string, _ time.Time) (*LogWindowResult, error) {
		return &LogWindowResult{}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = origFetch })

	cr := newChatLogToolTestRunner(t)
	cr.cfg.ToolVerbose = boolPtr(true)

	// outputCh is send-only on the runner; the test keeps the
	// bidirectional end to read what was emitted.
	out := make(chan string, 16)
	cr.outputCh = out

	setHiddenTools(t, []string{queryChannelLogsToolName})
	runLogToolForTest(t, cr, generatorLogToolCall("c1", `{}`))
	assert.Len(t, out, 0, "a hidden log tool emits no call notice")

	out = make(chan string, 16)
	cr.outputCh = out
	setHiddenTools(t, nil)
	runLogToolForTest(t, cr, generatorLogToolCall("c2", `{}`))
	select {
	case line := <-out:
		assert.Equal(t, "\x0315🔧 ToolCall: builtin > "+queryChannelLogsToolName, line, "labelled builtin, like every builtin")
	default:
		t.Fatal("an unhidden log-tool call emits the call notice")
	}
	assert.Len(t, out, 0, "one notice per call")
}

// TestHandleSearchChannelLogsDefaultLimitHonorsMaxResults: the DEFAULT limit
// is clamped to logtools_max_results too — an admin may set the cap below
// the 20 default — and, unlike an explicit over-cap argument, a clamped
// default leaves no note in the header (the model asked for nothing; a note
// about a default would be noise). (The header's "10 lines of context" is
// the built-in DEFAULT context — this call omits `context` too; see
// TestHandleSearchChannelLogsDefaultContext.)
func TestHandleSearchChannelLogsDefaultLimitHonorsMaxResults(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var got LogSearchSpec
	searchChannelLogFn = func(_ context.Context, spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		got = spec
		return &LogSearchResult{Found: 1, Shown: 1, Range: "all time", Lines: []string{"--- 2026-12-13 ---", "> [14:02] <bob> needle nine"}}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	cr.cfg.LogToolsMaxResults = 10

	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Equal(t, 10, got.Limit, "the default limit is clamped to logtools_max_results")
	assert.Equal(t, "Found 1 matching line in #st on testnet (all time; events: PRIVMSG, NOTICE, TOPIC, KICK), newest first, 10 lines of context:\n"+
		"--- 2026-12-13 ---\n> [14:02] <bob> needle nine", result, "a clamped default carries no clamp note")

	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c2", `{"query":"needle","limit":15}`))
	assert.Equal(t, 10, got.Limit)
	assert.Contains(t, result, "limit 15 clamped to 10", "an explicit over-cap argument keeps its note")

	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c3", `{"query":"needle","limit":5}`))
	assert.Equal(t, 5, got.Limit, "an explicit in-cap argument is honored as-is")
	assert.NotContains(t, result, "clamped")
}

// TestSearchChannelLogsToolDefStatesEffectiveDefault: the limit description
// states the default that is actually in effect — min(20, cap) — so a cap
// below the default never reads "Default 20, at most 10".
func TestSearchChannelLogsToolDefStatesEffectiveDefault(t *testing.T) {
	limitDesc := func(maxResults int) string {
		def := searchChannelLogsToolDef(logToolsSettings{MaxResults: maxResults})
		props := def.Function.Parameters.(map[string]any)["properties"].(map[string]any)
		return props["limit"].(map[string]any)["description"].(string)
	}
	assert.Equal(t, fmt.Sprintf("Max matching lines to return. Default %d, at most 50.", defaultLogSearchLimit), limitDesc(50), "cap above the default")
	assert.Equal(t, fmt.Sprintf("Max matching lines to return. Default %d, at most 20.", defaultLogSearchLimit), limitDesc(20), "cap at the default")
	assert.Equal(t, "Max matching lines to return. Default 10, at most 10.", limitDesc(10), "cap below the default: the stated default is the effective one")
}

func TestSearchChannelLogsToolDefStatesEffectiveDefaultContext(t *testing.T) {
	contextDesc := func(s logToolsSettings) string {
		def := searchChannelLogsToolDef(s)
		props := def.Function.Parameters.(map[string]any)["properties"].(map[string]any)
		return props["context"].(map[string]any)["description"].(string)
	}
	assert.Equal(t, "Lines of conversation before and after each match. Omit for the default (10); at most 50. Pass 0 only when you want matching lines alone, with no surrounding conversation.",
		contextDesc(logToolsSettings{MaxContext: 50, DefaultContext: 10}), "cap above the default")
	assert.Equal(t, "Lines of conversation before and after each match. Omit for the default (6); at most 6. Pass 0 only when you want matching lines alone, with no surrounding conversation.",
		contextDesc(logToolsSettings{MaxContext: 6, DefaultContext: 10}), "cap below the default: the stated default is the effective one")
	assert.Equal(t, "Lines of conversation before and after each match. Default 0 (matching lines only), at most 50.",
		contextDesc(logToolsSettings{MaxContext: 50}), "no default: the description says so instead of dangling a 0")
}

func TestToolDefsForConfigCarriesRootContextDefault(t *testing.T) {
	withLoggingEnabled(t, true)
	withLoggingContextKnobs(t, 30, intPtr(4))
	var contextDesc string
	for _, tl := range toolDefsForConfig(AIConfig{LogTools: boolPtr(true)}) {
		if tl.Function.Name == searchChannelLogsToolName {
			props := tl.Function.Parameters.(map[string]any)["properties"].(map[string]any)
			contextDesc = props["context"].(map[string]any)["description"].(string)
		}
	}
	assert.Equal(t, "Lines of conversation before and after each match. Omit for the default (4); at most 30. Pass 0 only when you want matching lines alone, with no surrounding conversation.", contextDesc,
		"the definition the model reads carries the root [logging] values")
}

// TestHandleChannelLogQueryObservabilityLine pins the per-transcript INFO
// line on a chat turn: the tool name (the line is self-sufficient without
// the dispatch line), the resolved request, coverage, files, the line and
// token counts, the budget, and the two disclosures the header makes
// (budget truncation, fetch cap).
func TestHandleChannelLogQueryObservabilityLine(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	fetchChannelLogFn = func(spec LogQuerySpec, _ string, _, _, _ string, _ time.Time) (*LogWindowResult, error) {
		return &LogWindowResult{
			Lines:  []string{"[... 40 earlier lines omitted to fit the 4000-token budget ...]", "[14:02] <bob> hi"},
			Tokens: 120, Truncated: true, DroppedLines: 40, TotalLines: 81,
			FirstKept: time.Date(2026, 12, 13, 13, 58, 0, 0, time.Local), LastKept: time.Date(2026, 12, 13, 14, 2, 0, 0, time.Local),
			Files: []string{"a.db", "b.db"}, FetchCapped: true,
		}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })

	var buf bytes.Buffer
	logger := logxi.NewLogger3(logxi.NewConcurrentWriter(&buf), "test", logxi.NewJSONFormatter("test"))
	logger.SetLevel(logxi.LevelAll)
	cr := newChatLogToolTestRunner(t)
	cr.logger = logger

	runLogToolForTest(t, cr, generatorLogToolCall("c1", `{"window":"2h","nick":"Bob","events":["QUIT","NICK"]}`))

	var line map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		entry := map[string]any{}
		if err := json.Unmarshal([]byte(l), &entry); err != nil {
			t.Fatalf("log line is not JSON: %v\n%s", err, l)
		}
		if entry["_m"] == "channel log query" {
			line = entry
		}
	}
	require.NotNil(t, line, "one INFO line per transcript; got: %s", buf.String())
	assert.Equal(t, "INF", line["_l"])
	assert.Equal(t, queryChannelLogsToolName, line["tool"], "the line names its own tool")
	assert.Equal(t, "chat", line["trigger"])
	assert.Equal(t, "2h", line["window"])
	assert.Empty(t, line["from"])
	assert.Equal(t, "Bob", line["nick"])
	assert.Equal(t, []any{"QUIT", "NICK"}, line["events"])
	assert.Equal(t, "13:58 to 14:02", line["coverage"])
	assert.Equal(t, 2.0, line["files"])
	assert.Equal(t, 81.0, line["lines"])
	assert.Equal(t, 40.0, line["dropped"])
	assert.Equal(t, 120.0, line["tokens"])
	assert.Equal(t, 4000.0, line["budget"])
	assert.Equal(t, true, line["truncated"])
	assert.Equal(t, true, line["fetch_capped"])
}

// TestHandleLogToolsFailureLinesNameTool pins the ERROR line each log tool
// logs when its fetch or search fails: it carries `tool` — the two lines
// differ only in their message, and like the INFO lines each must be
// self-sufficient without the dispatch line — plus the trigger and the
// error; and the model gets that error as tool-result content, never a
// user-facing notice.
func TestHandleLogToolsFailureLinesNameTool(t *testing.T) {
	setupNoticesDefaults(t)
	origFetch, origSearch := fetchChannelLogFn, searchChannelLogFn
	fetchChannelLogFn = func(LogQuerySpec, string, string, string, string, time.Time) (*LogWindowResult, error) {
		return nil, errors.New("disk I/O error")
	}
	searchChannelLogFn = func(context.Context, LogSearchSpec, string, string, string, string, int, time.Time) (*LogSearchResult, error) {
		return nil, errors.New("disk I/O error")
	}
	t.Cleanup(func() { fetchChannelLogFn, searchChannelLogFn = origFetch, origSearch })

	var buf bytes.Buffer
	logger := logxi.NewLogger3(logxi.NewConcurrentWriter(&buf), "test", logxi.NewJSONFormatter("test"))
	logger.SetLevel(logxi.LevelAll)
	cr := newChatLogToolTestRunner(t)
	cr.logger = logger

	assert.Equal(t, "error: disk I/O error", runLogToolForTest(t, cr, generatorLogToolCall("q1", `{}`)), "the transcript failure is tool-result content")
	assert.Equal(t, "error: disk I/O error", runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "s1", `{"query":"needle"}`)), "and so is the search failure")

	failed := map[string]map[string]any{}
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		entry := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(l), &entry), "line: %s", l)
		if entry["_l"] == "ERR" {
			failed[entry["_m"].(string)] = entry
		}
	}
	require.Len(t, failed, 2, "one ERROR line per failed call; got: %s", buf.String())
	query := failed["channel log query failed"]
	require.NotNil(t, query)
	assert.Equal(t, queryChannelLogsToolName, query["tool"])
	assert.Equal(t, "chat", query["trigger"])
	assert.Equal(t, "disk I/O error", query["error"])
	search := failed["channel log search failed"]
	require.NotNil(t, search)
	assert.Equal(t, searchChannelLogsToolName, search["tool"], "the line names its own tool")
	assert.Equal(t, "chat", search["trigger"])
	assert.Equal(t, "disk I/O error", search["error"])
}
