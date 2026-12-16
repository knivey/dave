package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The IRC log tools — query_channel_logs (chronological transcript) and
// search_channel_logs (substring search with context, or an event/nick
// listing) — and where each is offered. Spec:
// docs/superpowers/specs/2026-12-14-irc-log-search-design.md §5–7, §9.
//
// Generator turns offer query_channel_logs when [section.log] configures it
// (the per-run definition carries the configured default window; the model
// gets the clock from get_current_time, never from a definition). Chat turns
// offer both when the command opts in with
// logtools = true and [logging] is enabled — an explicit opt-in that, like
// the generator tools, is NOT gated on MCP tools existing. Every failure is
// tool-result content the model can act on, never a user-facing notice.
//
// DESIGN NOTE — the result guard on chat turns is layered because chat-turn
// tool results PERSIST in session history: the argument clamps and the
// transcript fetch cap bound what is fetched, logtools_max_tokens bounds each
// result, and the per-turn cap (logToolsTurnBudgetMult × the per-call budget)
// bounds what one turn can accumulate across calls. Generators are ephemeral
// — nothing persists — so they get the per-call budget only ([section.log]
// max_tokens).

const (
	queryChannelLogsToolName  = "query_channel_logs"
	searchChannelLogsToolName = "search_channel_logs"
)

// fetchChannelLogFn is the injection point for tests (the
// connectMCPServerImpl pattern). searchChannelLogFn lives in logsearch.go.
var fetchChannelLogFn = fetchChannelLog

// logTools routes both log tools on either turn kind; executeToolCalls
// checks it before the other registries. Deliberately separate from
// builtinTools: the definitions are per-turn (caps, default window) and the
// handlers read the runner's turn kind for scope + defaults.
var logTools = map[string]func(cr *chatRunner, turn *turnContext, call ToolCall){
	queryChannelLogsToolName:  handleChannelLogQuery,
	searchChannelLogsToolName: handleSearchChannelLogs,
}

// logToolsTurnBudgetMult is the per-turn cap on log-tool results as a
// multiple of the per-call budget (spec §7.4).
const logToolsTurnBudgetMult = 3

// ---------------------------------------------------------------------------
// Definitions
// ---------------------------------------------------------------------------

// logRangeProperties are the window/from/to parameters both tools share.
func logRangeProperties() map[string]any {
	return map[string]any{
		"window": map[string]any{
			"type":        "string",
			"description": "How far back to retrieve (a duration string of <number><unit> groups with units s, m, h, d, e.g. \"90m\", \"12h\", \"7d\").",
		},
		"from": map[string]any{
			"type":        "string",
			"description": "Range start, inclusive (date-time \"2006-01-02 15:04\", server-local, e.g. \"2026-10-06 18:00\"). Resolve day names from the current time (call get_current_time).",
		},
		"to": map[string]any{
			"type":        "string",
			"description": "Range end, inclusive (same date-time format). Omit for \"now\". Provide either window or from/to, not both.",
		},
	}
}

// logToolFiltersProperties are the nick/events parameters both tools share.
func logToolFiltersProperties() map[string]any {
	return map[string]any{
		"nick": map[string]any{
			"type":        "string",
			"description": "Only lines from this nick.",
		},
		"events": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "string",
			},
			"description": "IRC commands to include: PRIVMSG, NOTICE, JOIN, PART, QUIT, KICK, NICK, TOPIC, MODE. Default: conversation lines (PRIVMSG, NOTICE, TOPIC, KICK). QUIT and NICK are network-wide events.",
		},
	}
}

// objectSchema wraps a property map as the tools' parameter schema: a JSON
// object with no required arguments (every log-tool argument is optional).
func objectSchema(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": []string{}}
}

// logRangeGrammar is the window/from/to sentence shared by the generator and
// chat descriptions (one %s: the default window). One copy, so the two
// descriptions cannot drift apart on the argument grammar.
const logRangeGrammar = "Retrieve a recent span with window (a duration string of <number><unit> groups with units s, m, h, d, e.g. \"90m\", \"12h\", \"7d\"; default %s), or retrieve an explicit range with from and to (date-times \"2006-01-02 15:04\", server-local, inclusive; from is required, to defaults to now; provide either window or from/to, not both)."

// logClockPointer stands where the two log tools used to embed the current
// time. A clock in a definition changes the tools block — part of the
// cached prompt prefix — whenever the minute does (see clock.go), so the
// definitions now send the model to get_current_time instead. It does not
// claim the model knows no time at all — a system prompt may render
// {{.Now}} — only where the time for a from/to range comes from; "once per
// turn" heads off a clock call on every tool-loop iteration. It carries no
// trailing space: the search description ends with it.
const logClockPointer = "Call get_current_time for the current time before turning a relative time (\"yesterday\", \"last Tuesday evening\") into from/to (once per turn is enough — the answer stays in your context); window is relative to now and needs no clock."

// channelLogQueryToolDef builds query_channel_logs for either turn kind. No
// clock is embedded — logClockPointer says where the model gets the time,
// because a definition must never change with the minute (see clock.go) —
// and chat turns (chat = true) get a description that points
// finding-specific-lines at search_channel_logs. The generator text is the
// pre-logtools description plus the trailing "Optional filters" sentence.
func channelLogQueryToolDef(defaultWindow string, chat bool) Tool {
	props := logRangeProperties()
	for k, v := range logToolFiltersProperties() {
		props[k] = v
	}
	var desc string
	if chat {
		desc = fmt.Sprintf("Retrieve the transcript of this IRC channel's activity as timestamped lines in chronological order (newest last), with a header giving the covered time range and line/token counts; a keep-newest token budget is applied and any truncation is disclosed in the result. Use it to catch up on a span of channel activity; to find specific lines use search_channel_logs instead. "+logClockPointer+" "+logRangeGrammar+" Resolve any time range the user names into whichever form fits, computing the dates from get_current_time's answer. Optional filters: nick, events.", defaultWindow)
	} else {
		desc = fmt.Sprintf("Retrieve the transcript of this IRC channel's activity. Returns timestamped lines (newest last) with a header giving the covered time range and line/token counts; a keep-newest token budget is applied and any truncation is disclosed in the result. Call this before summarizing or referencing channel history. "+logClockPointer+" "+logRangeGrammar+" Resolve any time range the user names — \"yesterday\", \"last Tuesday evening\", \"since this morning\", \"the 3rd\" — into whichever form fits, computing the dates from get_current_time's answer. Optional filters: nick, events.", defaultWindow)
	}
	return Tool{Type: "function", Function: &FunctionDefinition{Name: queryChannelLogsToolName, Description: desc, Parameters: objectSchema(props)}}
}

// contextPropertyDescription states the `context` argument's EFFECTIVE
// default — the configured one, never more than the cap (the limit's rule:
// the stated default is the one in effect). An explicit 0 is the model's
// opt-out of that default, which is why the description names it — worded
// as a deliberate choice, not a filler value: small models often zero-fill
// optional integer arguments, and a habitual "context": 0 would defeat the
// default for exactly the local models it exists for.
func contextPropertyDescription(s logToolsSettings) string {
	if d := s.EffectiveDefaultContext(); d > 0 {
		return fmt.Sprintf("Lines of conversation before and after each match. Omit for the default (%d); at most %d. Pass 0 only when you want matching lines alone, with no surrounding conversation.", d, s.MaxContext)
	}
	return fmt.Sprintf("Lines of conversation before and after each match. Default 0 (matching lines only), at most %d.", s.MaxContext)
}

// searchChannelLogsToolDef builds search_channel_logs; the caps in the
// argument descriptions are the command's effective ones (s comes from
// logToolsSettingsFor, so the caps are never unset).
func searchChannelLogsToolDef(s logToolsSettings) Tool {
	// The stated default is the one in effect: the handler clamps the
	// default limit to the cap, so a cap below the built-in default must
	// not read "Default 20, at most 10".
	limitDefault := defaultLogSearchLimit
	if s.MaxResults < limitDefault {
		limitDefault = s.MaxResults
	}
	props := map[string]any{
		"query": map[string]any{
			"type":        "string",
			"description": "Text to find in the message text — a case-insensitive substring (a word or phrase, not an expression). Omit to list lines by events and nick instead.",
		},
		"limit": map[string]any{
			"type":        "integer",
			"description": fmt.Sprintf("Max matching lines to return. Default %d, at most %d.", limitDefault, s.MaxResults),
		},
		"context": map[string]any{
			"type":        "integer",
			"description": contextPropertyDescription(s),
		},
	}
	for k, v := range logRangeProperties() {
		props[k] = v
	}
	for k, v := range logToolFiltersProperties() {
		props[k] = v
	}
	desc := "Search this IRC channel's logged history and return the matching lines, newest first. The scope is this channel, plus network-wide quit/nick-change events. Omit query to list lines by events and nick: events [\"QUIT\"] with a nick answers \"when did X quit\"; events [\"TOPIC\"] lists the last channel topics. Results are hit lines (marked \"> \") with up to `context` lines of surrounding conversation before and after. With no window and no from/to the whole retained history is searched, newest first, stopping at limit — narrow with window/from/to (date-times \"2006-01-02 15:04\", server-local), nick, or events when the result reports more matches. A query shorter than 3 characters cannot use the search index and needs a time range. Results fit a token budget; anything omitted is stated in the result. " + logClockPointer
	return Tool{Type: "function", Function: &FunctionDefinition{Name: searchChannelLogsToolName, Description: desc, Parameters: objectSchema(props)}}
}

// ---------------------------------------------------------------------------
// Arguments and per-turn context
// ---------------------------------------------------------------------------

// eventList accepts the events argument as an array (the documented shape)
// or a bare string — small models routinely send "events": "QUIT".
type eventList []string

func (e *eventList) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" || s == `""` {
		*e = nil
		return nil
	}
	if s[0] == '"' {
		var one string
		if err := json.Unmarshal(b, &one); err != nil {
			return err
		}
		*e = eventList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*e = many
	return nil
}

// logToolArgs is the shared argument shape of both tools.
type logToolArgs struct {
	Window string    `json:"window"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	Nick   string    `json:"nick"`
	Events eventList `json:"events"`
}

// searchToolArgs adds search_channel_logs' own arguments.
type searchToolArgs struct {
	logToolArgs
	Query   string `json:"query"`
	Limit   *int   `json:"limit"`
	Context *int   `json:"context"`
}

// logToolContext is everything a log-tool handler needs from the runner:
// the scope and this turn's defaults and caps.
type logToolContext struct {
	network, channel, channelRaw, name string
	transcript                         LogQuerySpec // transcript defaults; FetchCap 0 on generator turns
	settings                           logToolsSettings
}

// logToolContext resolves scope and defaults for a log-tool call on this
// runner. ok is false when no log tool is offered on the turn — a
// hallucinated call from any other turn gets an error result, never a panic.
// Generators: scope from [section.log] (cr.logQuery), budget from its
// max_tokens, no per-turn accounting (ephemeral — nothing persists). Chat
// turns: scope from the runner, defaults and caps from the command's
// logtools_* knobs.
func (cr *chatRunner) logToolContext() (*logToolContext, bool) {
	if cr.ephemeral {
		if cr.logQuery == nil {
			return nil, false
		}
		spec := cr.logQuery.spec
		// Defense in depth: production specs are defaulted at config load
		// and by generator(); hand-built contexts (tests) may not be. The
		// budget below is read from the DEFAULTED spec — a raw zero
		// max_tokens read as the budget would refuse the call with the
		// chat-turn "exhausted" wording on a turn that has no per-turn
		// cap at all (the pre-logtools handler defaulted before fetching).
		applyLogQueryDefaults(&spec)
		return &logToolContext{
			network:    cr.network.Name,
			channel:    cr.logQuery.channel,
			channelRaw: cr.logQuery.channelRaw,
			name:       cr.logQuery.name,
			transcript: spec,
			// Only the per-call budget is read on a generator turn
			// (remainingLogBudget). The search caps deliberately stay
			// zero: search_channel_logs is refused on ephemeral turns, so
			// no generator path reads them.
			settings: logToolsSettings{MaxTokens: spec.MaxTokens},
		}, true
	}
	if !logToolsAvailable(cr.cfg) {
		return nil, false
	}
	s := logToolsSettingsFor(cr.cfg)
	return &logToolContext{
		network:    cr.network.Name,
		channel:    cr.channel,
		channelRaw: cr.channelRaw,
		name:       cr.cfg.Name,
		settings:   s,
		transcript: LogQuerySpec{
			Window:    s.Window,
			Events:    append([]string(nil), defaultLogEvents...),
			MaxTokens: s.MaxTokens,
			FetchCap:  transcriptFetchCap(s.MaxTokens),
		},
	}, true
}

// remainingLogBudget is the per-call budget for the next log-tool result: the
// configured per-call budget, minus what this CHAT turn already consumed,
// inside the per-turn cap. Generator turns return the configured budget
// unchanged (nothing persists, so nothing accumulates).
func (cr *chatRunner) remainingLogBudget(tc *logToolContext) (remain, used, capTotal int) {
	perCall := tc.settings.MaxTokens
	if cr.ephemeral {
		return perCall, 0, perCall
	}
	capTotal = perCall * logToolsTurnBudgetMult
	used = cr.logTokensUsed
	remain = capTotal - used
	if remain > perCall {
		remain = perCall
	}
	return remain, used, capTotal
}

func logBudgetExhausted(used, capTotal int) string {
	return fmt.Sprintf("error: log tool budget for this turn is exhausted (used %d of %d tokens) — answer with what you already have", used, capTotal)
}

// logCoverageRange renders the kept rows' time range for the INFO log
// field — the bare "HH:MM to HH:MM" range, empty when either endpoint is
// unset (a hand-built result with only one endpoint would otherwise render
// "14:32 to 00:00"). The tool-result HEADER fragment keeps its own
// ", covering " prefix at the call site.
func logCoverageRange(lw *LogWindowResult) string {
	if lw.FirstKept.IsZero() || lw.LastKept.IsZero() {
		return ""
	}
	return lw.FirstKept.Format("15:04") + " to " + lw.LastKept.Format("15:04")
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// handleChannelLogQuery executes query_channel_logs on either turn kind:
// resolves the window (the turn's default when omitted), fetches via the
// injection seam, and returns the transcript as the tool result — every
// failure mode is tool-result content the model can act on.
func handleChannelLogQuery(cr *chatRunner, turn *turnContext, call ToolCall) {
	tc, ok := cr.logToolContext()
	if !ok {
		turn.Add(toolResultMsg(call.ID, "error: "+queryChannelLogsToolName+" is not available on this command"))
		return
	}
	var args logToolArgs
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		turn.Add(toolResultMsg(call.ID, "error: failed to parse tool arguments: "+err.Error()))
		return
	}
	if args.Window != "" && (args.From != "" || args.To != "") {
		// Genuinely ambiguous: a relative and an absolute range at once.
		// Error (self-correcting) rather than silent precedence — a
		// wrong-range summary is worse than one retry.
		turn.Add(toolResultMsg(call.ID, "error: provide either window or from/to, not both"))
		return
	}
	if err := validateLogEvents(args.Events); err != nil {
		turn.Add(toolResultMsg(call.ID, "error: "+err.Error()))
		return
	}
	// tc.transcript is already defaulted — logToolContext applies the
	// defaults on both branches (production specs are defaulted at config
	// load and by generator() as well), so there is exactly one defaulting
	// site and this handler never re-defaults.
	spec := tc.transcript
	if args.Window != "" {
		spec.Window = args.Window
	}
	spec.Nick = args.Nick
	if len(args.Events) > 0 {
		spec.Events = args.Events
	}
	spec.From, spec.To = args.From, args.To
	budget, used, capTotal := cr.remainingLogBudget(tc)
	if budget <= 0 {
		turn.Add(toolResultMsg(call.ID, logBudgetExhausted(used, capTotal)))
		return
	}
	spec.MaxTokens = budget
	// Resolve the requested bounds once — the header and no-activity
	// wording below use them, and fetchChannelLogFrom re-derives
	// identically from the same spec (sub-second clock drift between
	// the two reads cannot cross a minute boundary in practice; display
	// is minute-precision).
	fromT, toT, werr := spec.queryBounds(time.Now())
	if werr != nil {
		turn.Add(toolResultMsg(call.ID, "error: "+werr.Error()))
		return
	}
	lw, err := fetchChannelLogFn(spec, tc.network, tc.channelRaw, tc.channel, cr.cfg.Model, time.Now())
	if err != nil {
		if errors.Is(err, errLogWindowTooLarge) {
			turn.Add(toolResultMsg(call.ID, fmt.Sprintf(
				"error: that request exceeds the row cap (%d rows) — request a narrower window or range", logQueryRowCap)))
			return
		}
		cr.logger.Error("channel log query failed", "tool", queryChannelLogsToolName, "trigger", tc.name, "error", err)
		turn.Add(toolResultMsg(call.ID, "error: "+err.Error()))
		return
	}
	cr.logTokensUsed += lw.Tokens
	coverageRange := logCoverageRange(lw)
	coverage := ""
	if coverageRange != "" {
		coverage = ", covering " + coverageRange
	}
	cr.logger.Info("channel log query",
		"tool", queryChannelLogsToolName, "trigger", tc.name, "window", spec.Window, "from", spec.From, "to", spec.To, "nick", spec.Nick, "events", spec.Events,
		"coverage", coverageRange, "files", len(lw.Files), "lines", lw.TotalLines, "dropped", lw.DroppedLines,
		"tokens", lw.Tokens, "budget", spec.MaxTokens, "truncated", lw.Truncated, "fetch_capped", lw.FetchCapped)
	if lw.TotalLines == 0 {
		if spec.From != "" || spec.To != "" {
			turn.Add(toolResultMsg(call.ID, fmt.Sprintf("No channel activity found from %s to %s.",
				fromT.Format(logRangeLayout), toT.Format(logRangeLayout))))
		} else {
			turn.Add(toolResultMsg(call.ID, fmt.Sprintf("No channel activity found in the last %s.",
				formatDuration(toT.Sub(fromT)))))
		}
		return
	}
	var b strings.Builder
	// The header's line counts must describe what the result ACTUALLY
	// delivers. When the budget clipped lines, the header is
	// SELF-DISCLOSING (kept/total/dropped + budget) so the model cannot miss
	// the truncation even without parsing the marker.
	counts := fmt.Sprintf("%d lines, %d tokens", lw.TotalLines, lw.Tokens)
	if lw.Truncated {
		counts = fmt.Sprintf("%d of %d lines (%d dropped to fit the %d-token budget), %d tokens",
			lw.TotalLines-lw.DroppedLines, lw.TotalLines, lw.DroppedLines, spec.MaxTokens, lw.Tokens)
	}
	// Range mode shows the RESOLVED range (to defaulted to now); window mode
	// keeps the "last <duration>" shape.
	span := "last " + formatDuration(toT.Sub(fromT))
	if spec.From != "" || spec.To != "" {
		span = fmt.Sprintf("from %s to %s", fromT.Format(logRangeLayout), toT.Format(logRangeLayout))
	}
	fmt.Fprintf(&b, "Channel activity for %s on %s, %s (%s%s)", tc.channel, tc.network, span, counts, coverage)
	if lw.FetchCapped {
		fmt.Fprintf(&b, " (only the newest %d lines of this range were read — use a narrower window for older lines)", spec.FetchCap)
	}
	b.WriteString(":\n")
	b.WriteString(strings.Join(lw.Lines, "\n"))
	turn.Add(toolResultMsg(call.ID, b.String()))
}

// handleSearchChannelLogs executes search_channel_logs on a chat turn:
// clamps, validates, applies the turn's remaining budget, and renders.
func handleSearchChannelLogs(cr *chatRunner, turn *turnContext, call ToolCall) {
	// search is a chat-turn tool; generators get the transcript only. The
	// turn kind is checked FIRST: a generator turn is refused before it
	// pays logToolContext's defaulting work.
	if cr.ephemeral {
		turn.Add(toolResultMsg(call.ID, "error: "+searchChannelLogsToolName+" is not available on this command"))
		return
	}
	tc, ok := cr.logToolContext()
	if !ok {
		turn.Add(toolResultMsg(call.ID, "error: "+searchChannelLogsToolName+" is not available on this command"))
		return
	}
	var args searchToolArgs
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		turn.Add(toolResultMsg(call.ID, "error: failed to parse tool arguments: "+err.Error()))
		return
	}
	spec := LogSearchSpec{
		Query:  args.Query,
		Nick:   args.Nick,
		Events: args.Events,
		Window: args.Window,
		From:   args.From,
		To:     args.To,
	}
	// Clamping, not erroring: a model that asks for more than the cap gets
	// the cap and is told. LIMIT: absent, zero and negative all mean
	// "default" (a zero limit would return nothing). CONTEXT: absent or
	// negative means the configured default, and an explicit 0 is a VALUE —
	// matching lines only, the model's opt-out of that default.
	var clampNotes []string
	if args.Limit != nil && *args.Limit > 0 {
		spec.Limit = *args.Limit
		if spec.Limit > tc.settings.MaxResults {
			// The clamp itself happens after the defaults (one site).
			clampNotes = append(clampNotes, fmt.Sprintf("limit %d clamped to %d", *args.Limit, tc.settings.MaxResults))
		}
	}
	if args.Context != nil && *args.Context >= 0 {
		spec.Context = *args.Context
		if spec.Context > tc.settings.MaxContext {
			clampNotes = append(clampNotes, fmt.Sprintf("context %d clamped to %d", *args.Context, tc.settings.MaxContext))
			spec.Context = tc.settings.MaxContext
		}
	} else {
		// The configured default, already capped by EffectiveDefaultContext —
		// silently: the model asked for nothing, so a clamp note would be noise.
		spec.Context = tc.settings.EffectiveDefaultContext()
	}
	applyLogSearchDefaults(&spec)
	// ONE clamp for the limit, after the defaults: it bounds an explicit
	// over-cap argument (noted above) and the DEFAULT alike — an admin may
	// set logtools_max_results below the built-in default, and the
	// definition states the effective default ("Default min(20, cap), at
	// most cap"). A clamped default is silent: the model asked for
	// nothing, so a note about a default would be noise. (The default
	// context is capped at its own site above — EffectiveDefaultContext — so
	// it needs no second clamp here.)
	if spec.Limit > tc.settings.MaxResults {
		spec.Limit = tc.settings.MaxResults
	}
	if err := validateLogSearchSpec(&spec); err != nil {
		turn.Add(toolResultMsg(call.ID, "error: "+err.Error()))
		return
	}
	// The range grammar resolves here, BEFORE the search — the transcript
	// tool's queryBounds step, through the search's own resolver.
	// validateLogSearchSpec deliberately leaves window/from/to mistakes
	// to searchRange (a window that is not a duration, a "to" without a
	// "from", a from after to); resolving them here answers the model
	// with rangeBounds' wording without touching the logs and without an
	// error-level "search failed" line for what is an argument mistake.
	// searchChannelLogFrom re-validates identically, so nothing changes
	// for a valid range.
	if _, _, _, err := spec.searchRange(time.Now()); err != nil {
		turn.Add(toolResultMsg(call.ID, "error: "+err.Error()))
		return
	}
	budget, used, capTotal := cr.remainingLogBudget(tc)
	if budget <= 0 {
		turn.Add(toolResultMsg(call.ID, logBudgetExhausted(used, capTotal)))
		return
	}
	started := time.Now()
	res, err := searchChannelLogFn(cr.ctx, spec, tc.network, tc.channelRaw, tc.channel, cr.cfg.Model, budget, time.Now())
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// The turn was stopped (^stop, a queue cancel, shutdown) or ran
			// out of time: the walk returned no partial search. The stop or
			// timeout is already announced elsewhere — an ERROR line for it
			// is noise — and the model gets one stable line instead of the
			// wrapped sentinel's text. Nothing was delivered, so the turn's
			// log budget is untouched.
			turn.Add(toolResultMsg(call.ID, "error: search canceled"))
			return
		}
		cr.logger.Error("channel log search failed", "tool", searchChannelLogsToolName, "trigger", tc.name, "error", err)
		turn.Add(toolResultMsg(call.ID, "error: "+err.Error()))
		return
	}
	cr.logTokensUsed += res.Tokens
	cr.logger.Info("channel log search",
		"tool", searchChannelLogsToolName, "trigger", tc.name, "query", truncateForLog(spec.Query, toolResultLogLimit), "nick", spec.Nick, "events", spec.Events, "range", res.Range, "context", spec.Context,
		"files", res.FilesWalked, "found", res.Found, "shown", res.Shown, "dropped", res.Dropped,
		"tokens", res.Tokens, "budget", budget, "elapsed", time.Since(started).Round(time.Millisecond),
		"result", truncateForLog(strings.Join(res.Lines, "\n"), toolResultLogLimit))
	turn.Add(toolResultMsg(call.ID, renderLogSearchResult(res, spec, tc, clampNotes, budget)))
}

// renderLogSearchResult assembles the search tool result: header, blocks
// ("---" between them), and the budget footer. Every truncation is stated
// in the result itself — the model is never left believing it saw everything.
func renderLogSearchResult(res *LogSearchResult, spec LogSearchSpec, tc *logToolContext, clampNotes []string, budget int) string {
	events := strings.Join(spec.Events, ", ")
	var b strings.Builder
	if res.Found == 0 {
		fmt.Fprintf(&b, "No matching lines found in %s on %s (%s; events: %s", tc.channel, tc.network, res.Range, events)
		if spec.Nick != "" {
			fmt.Fprintf(&b, "; nick: %s", spec.Nick)
		}
		b.WriteString(").")
		return b.String()
	}
	fmt.Fprintf(&b, "Found %d %s in %s on %s (%s; events: %s", res.Found, pluralize(res.Found, "matching line"), tc.channel, tc.network, res.Range, events)
	if spec.Nick != "" {
		fmt.Fprintf(&b, "; nick: %s", spec.Nick)
	}
	fmt.Fprintf(&b, "), newest first")
	if spec.Context > 0 {
		fmt.Fprintf(&b, ", %d %s of context", spec.Context, pluralize(spec.Context, "line"))
	}
	for _, n := range clampNotes {
		fmt.Fprintf(&b, ", %s", n)
	}
	switch {
	case res.Tokens > budget:
		// The ABSOLUTE floor: one row remains — a one-row block, or a block
		// trimmed down to its newest row — and even that busts the budget.
		// It is kept anyway, and the model must know the result is over.
		fmt.Fprintf(&b, ", %d tokens — the newest block alone exceeds the %d-token budget", res.Tokens, budget)
	case res.Trimmed:
		// The newest block alone exceeded the budget and was cut from its
		// oldest rows until it fit. Say so — how to get more of it is the
		// advisory clause below.
		fmt.Fprintf(&b, ", newest block trimmed to fit the %d-token budget", budget)
	}
	if res.Dropped > 0 {
		fmt.Fprintf(&b, ", showing the newest %d", res.Shown)
	}
	// The "narrow with …" guidance is ONE clause, always the LAST of the
	// header, and appears at most once: the more-matches clause carries it
	// when the walk stopped at the limit; otherwise the standalone `;`
	// clause does, exactly when the result was cut by SIZE. It never sits in
	// the middle of the comma-separated list.
	//
	// DESIGN NOTE — the guidance names the DIRECT lever for a size cut. A
	// block is at most hits × (2·context + 1) rows — each hit brings up to
	// `context` rows on either side — so `context` is what shrinks a trimmed
	// or over-budget block; a model told only to narrow its range can keep
	// hitting the one-row floor and waste turns. "Cut by size" covers both
	// shapes, trimmed or over budget even at that floor — including a
	// one-row block that was never trimmed: it was cut by size all the
	// same. A result that is only `More` was cut by the walk's limit, not by
	// size, and keeps the plain levers.
	sizeCut := res.Trimmed || res.Tokens > budget
	guidance := "window/from/to, nick, or events"
	if sizeCut {
		guidance = "a smaller context, " + guidance
	}
	if res.More {
		b.WriteString("; more matches may exist — narrow with " + guidance)
	} else if sizeCut {
		b.WriteString("; narrow with " + guidance)
	}
	b.WriteString(":\n")
	b.WriteString(strings.Join(res.Lines, "\n"))
	if res.Dropped > 0 {
		// "older" because the trim cuts from a block's oldest rows and the
		// later blocks it drops are older still. (Not pluralize: that only
		// appends "s" — "match" takes "es".)
		matches := "older matches"
		if res.Dropped == 1 {
			matches = "older match"
		}
		fmt.Fprintf(&b, "\n[... %d %s not shown to fit the %d-token budget — narrow with window/from/to, nick, or events ...]",
			res.Dropped, matches, budget)
	}
	return b.String()
}
