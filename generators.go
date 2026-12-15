package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lrstanley/girc"
)

const respondToolName = "respond"

// generatorLogQuery is the per-run log-retrieval context a log-fed
// generator carries on its runner: the defaulted spec plus the raw and
// normalized channel names the SQL match needs (setChannel keeps only
// the normalized one) and the generator name for logs.
type generatorLogQuery struct {
	spec       LogQuerySpec
	channelRaw string
	channel    string
	name       string
}

type generatorToolEntry struct {
	handler func(cr *chatRunner, turn *turnContext, call ToolCall)
}

// generatorTools are the ephemeral-turn-only tools generators offer besides
// the log tools (respond for respond_tool generators — query_channel_logs
// lives in the logTools registry in logtools.go). Deliberately separate from
// the global builtinTools map: definitions are per-run and handlers need the
// runner's generator context. Both honor disabled_builtin_tools and
// hidden_tools exactly like builtins.
var generatorTools = map[string]generatorToolEntry{
	respondToolName: {handler: handleGeneratorRespond},
}

// generatorRespondToolDef builds the respond tool definition. Its text
// argument is the model's complete final answer for the user.
func generatorRespondToolDef() Tool {
	return Tool{
		Type: "function",
		Function: &FunctionDefinition{
			Name:        respondToolName,
			Description: "Deliver your complete final answer to the user and end your turn. Use this once your task is finished; the text is rendered and sent verbatim. Do not call any other tool after this.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{
						"type":        "string",
						"description": "Your complete final answer for the user.",
					},
				},
				"required": []string{"text"},
			},
		},
	}
}

// handleGeneratorRespond delivers the model's final answer and ends
// the turn: the text goes through the normal render/pastebin plumbing,
// and the responded flag tells every runTurn variant to return right
// after executeToolCalls — no second API round-trip (a respond
// iteration carries a tool call, so it never hits the empty-response
// machinery by the existing definition: tool-call branches reset
// emptyRetries). When respond rides alongside other tool calls in one
// iteration, calls execute in order and the rest still run (results
// logged; the turn is ephemeral anyway) — the flag simply ends the
// loop after the batch.
func handleGeneratorRespond(cr *chatRunner, turn *turnContext, call ToolCall) {
	if !cr.ephemeral {
		// Offered only on ephemeral turns; a hallucinated call from a
		// chat turn gets an error result.
		turn.Add(toolResultMsg(call.ID, "error: respond is not available on this command"))
		return
	}
	var args struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		turn.Add(toolResultMsg(call.ID, "error: failed to parse tool arguments: "+err.Error()))
		return
	}
	text := strings.TrimSpace(args.Text)
	if text == "" {
		turn.Add(toolResultMsg(call.ID, "error: respond requires a non-empty \"text\" argument — provide your complete final answer"))
		return
	}
	cr.sendRendered(text)
	cr.responded = true
	cr.logger.Info("generator respond delivered", "chars", len(text))
	turn.Add(toolResultMsg(call.ID, "delivered"))
}

// generator is the executor for one-shot generator commands (spec
// docs/superpowers/specs/2026-10-09-generators-tool-driven-design.md):
// chat() minus persistence. It renders the system prompt, builds one
// user message from the verbatim args, and runs the UNCHANGED runTurn
// agentic loop on an ephemeral turn — streaming, tools, empty-response
// retry all apply. Log-fed generators expose the query_channel_logs
// tool (the model chooses its windows; [name.log] configures defaults
// and caps). No session row is created; usage rows are attributed with
// SessionID 0; the run's API traffic logs to its own api-log file
// under a unique negative id.
func generator(network Network, c *girc.Client, e girc.Event, cfg GeneratorConfig, ctx context.Context, output chan<- string, resolvedUser *User, args ...string) {
	runner := newChatRunnerFn(network, c, cfg.AIConfig, ctx, output).(*chatRunner)
	nick := e.Source.Name
	channelRaw := e.Params[0]
	channel := normalizeIRC(channelRaw, getCasemapping(network.Name))
	if resolvedUser == nil {
		resolvedUser = resolvedUserFromCtx(ctx)
	}
	if resolvedUser == nil {
		var err error
		resolvedUser, err = resolveIRCUser(network, c, e)
		if err != nil {
			runner.logger.Error("failed to resolve user in generator()", "error", err)
		}
		proceed, _ := handleResolveResult(c, e, resolvedUser, err)
		if !proceed {
			return
		}
	}
	if resolvedUser == nil {
		runner.logger.Warn("generator() got nil resolved user, dropping message", "nick", nick)
		return
	}
	if resolvedUser.Flagged {
		runner.logger.Warn("generator() proceeding with flagged user",
			"user_id", resolvedUser.ID, "nick", nick, "reason", resolvedUser.FlaggedReason)
	}
	runner.userID = resolvedUser.ID
	runner.hostmask = e.Source.Name + "!" + e.Source.Ident + "@" + e.Source.Host
	runner.ephemeral = true
	runner.respondTool = cfg.RespondTool
	if cfg.Log != nil {
		spec := *cfg.Log
		// Production specs are defaulted at config-load time; hand-built
		// or partial specs (tests, future callers) re-default here so an
		// empty window never becomes the tool's advertised default.
		applyLogQueryDefaults(&spec)
		runner.logQuery = &generatorLogQuery{
			spec:       spec,
			channelRaw: channelRaw,
			channel:    channel,
			name:       cfg.Name,
		}
	}
	// One api-log session per run: a unique negative id (never a DB
	// session id; unique across concurrent runs and restarts) opened
	// with the run's real identity. sessionID stays 0 — load-bearing
	// for usage attribution (SessionID-0 turn_usage rows) and the
	// apiLogger's legacy no-session guard.
	runner.apiLogSessionID = nextEphemeralAPILogID()
	apiLogger.RestoreSession(runner.apiLogSessionID, network.Name, channel, resolvedUser.ID)
	// setChannel syncs the transport (apiLogger under apiLogID()).
	runner.setChannel(channel, nick, resolvedUser.ID)

	userText := ""
	if len(args) > 0 {
		userText = args[0]
	}
	if userText == "" {
		// Bare invocation (optional-args dispatch) — log-fed generators
		// default the window via the tool; prompt-set generators use the
		// configured prompt as the instruction.
		userText = cfg.Prompt
	}
	if userText == "" {
		userText = "Summarize the following channel activity."
	}

	systemContent := cfg.System
	if cfg.SystemTmpl != nil {
		data := buildSystemPromptData(network, c, channel, nick)
		data.AsyncResultRole = asyncResultRole(cfg.AIConfig)
		var buf strings.Builder
		if err := cfg.SystemTmpl.Execute(&buf, data); err != nil {
			runner.logger.Error("system prompt template execution error:", err)
		} else {
			systemContent = buf.String()
		}
	}

	turn := newEphemeralTurnContext([]ChatMessage{
		{Role: RoleSystem, Content: systemContent},
		{Role: RoleUser, Content: userText},
	})
	// Generators suppress ALL intermediate output by design (the output
	// policy), so a long tool loop is otherwise total silence from
	// dispatch to the final answer. One line up front says it started:
	// it rides outputCh — displayed immediately for a delivery-current
	// run, and right after the ▶ Processing message for a queued one —
	// and it cannot go stale the way turn-side WAIT notices could ("is
	// running" holds until the answer arrives).
	if n := getNotices(); n.Queue.GeneratorStarted != "" {
		sendToOutput(expandNotice(n.Queue.GeneratorStarted, map[string]string{
			"nick": nick, "name": cfg.Name,
		}), output, ctx)
	}
	runner.runTurn(turn)
	runner.logger.Debug("generator finished", "api_log", apiLogger.GetSessionFilePath(runner.apiLogID()))
}
