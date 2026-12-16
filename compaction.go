package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lrstanley/girc"
	logxi "github.com/mgutz/logxi/v1"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"gorm.io/gorm"
)

// CompactionConfig controls automatic and manual session compaction.
//
// When the prompt token count of the most recent turn exceeds AutoThreshold
// times the effective context window for the session's model, an automatic
// compaction is triggered (if AutoEnabled). Manual compaction (via the
// `^compact$` IRC command or the TUI `/compact` command) ignores these
// thresholds and runs whenever invoked, subject only to MinTurns.
//
// FUTURE DIRECTION (Option A — logical_seq):
//
//	The current implementation re-inserts preserved tail rows on each
//	compaction so that ORDER BY id ASC produces the correct logical order
//	for the live message stream. This duplicates content on disk for hot
//	sessions that compact repeatedly. We mitigate the user-visible impact
//	by tagging tail-copies with SourceCompactionID and marking them
//	superseded=true on re-archival, but disk storage still grows linearly
//	with compaction count (bounded only by MaxAgeDays session cleanup).
//
//	A cleaner long-term approach is to add a Message.LogicalSeq column,
//	query live history via ORDER BY logical_seq, and on compaction insert
//	the fresh-system + summary rows with seq values lower than the
//	existing live tail's lowest seq — never copying tail rows. This
//	eliminates duplication entirely. It requires migrating every
//	ORDER BY id on messages to ORDER BY logical_seq and backfilling the
//	column for existing rows. Not implemented in this change; consider
//	when the codebase grows other ordering needs or when production data
//	shows pathological growth.
type CompactionConfig struct {
	Enabled       bool    `toml:"enabled"`
	AutoEnabled   bool    `toml:"auto_enabled"`
	AutoThreshold float64 `toml:"auto_threshold"`
	// ContextWindow is the fallback token limit used when the session's
	// service does not set context_window. When both the service window
	// and this fallback are 0, auto-compaction is disabled for sessions
	// on services without a window.
	ContextWindow int `toml:"context_window"`
	// MinTurns: the minimum number of turns (user → assistant pairs) the
	// session must contain before any compaction will run. Below this, the
	// compactor refuses to act because there's not enough material to
	// summarize meaningfully.
	MinTurns int `toml:"min_turns"`
	// TargetFraction is the post-compaction live-context target as a
	// fraction of the effective context window (the service's
	// context_window, else this section's context_window fallback). When
	// the 2/3-rule preserved tail would exceed the budget
	// (window × fraction), the cut advances — archiving more turns and
	// shrinking the tail — until the projection fits or only one tail
	// turn remains. ApplyDefaults maps <= 0 to 0.4 (0 is the TOML zero
	// value and means unset); the feature is DISABLED by setting it to
	// >= 1.0, which passes through ApplyDefaults untouched and is
	// treated as "no budget constraint". Inert when no context window is
	// resolvable (the 2/3 rule alone governs).
	TargetFraction float64 `toml:"target_fraction"`
	// MaxSummaryTokens caps the summarizer call's output tokens, bounding
	// summary size so a verbose summarizer cannot eat the context budget
	// it is supposed to free. The cap rides the same token-cap parameter
	// the session's config uses (maxcompletiontokens when set, else
	// maxtokens — see callSummarizer; GPT-5/6-era OpenAI models reject
	// max_tokens outright). 0 = inherit the command's cap/none.
	MaxSummaryTokens int `toml:"max_summary_tokens"`
	// PromptTemplate optionally overrides the built-in summarizer prompt.
	PromptTemplate string `toml:"prompt_template"`
	// UserPromptTemplate replaces the OPENING TEXT of the flattened
	// summarizer request's USER message (callSummarizer) — the built-in
	// defaultTranscriptIntro; the flattened transcript still follows it.
	// "" (or whitespace) = the built-in. Flattened request only: the
	// prefix request's final message is prefixSummarizerInstruction's.
	UserPromptTemplate string `toml:"user_prompt_template"`
	// UserPromptExtra is appended to the flattened summarizer request's
	// USER message after the transcript — extra instructions for the
	// summarizer that leave the prompt alone. "" = nothing appended.
	// Flattened request only, like UserPromptTemplate.
	UserPromptExtra string `toml:"user_prompt_extra"`
	// PrefixCache is the ROOT default of the prefix-cache-friendly
	// summarizer request: the compaction request becomes the session's own
	// request (system prompt, full live history, tools, extras) plus the
	// summarize instruction as the final user message, so llama.cpp reuses
	// its KV and providers bill cached rates instead of cold-processing the
	// whole archived range (see callSummarizerPrefix). Cascade command >
	// service > here (prefixCacheEnabled); false keeps the flattened
	// two-message transcript byte-identical.
	PrefixCache bool `toml:"prefix_cache"`
}

// prefixCacheEnabled reports whether compaction for sessions under cfg uses
// the prefix-cache-friendly summarizer request. It is the root default of a
// three-level cascade — command > service > [compaction] prefix_cache —
// resolved at call time from the live config in ONE snapshot, exactly like
// effectiveContextWindow's context_window: no ApplyDefaults fold, so a
// /reload of services and commands applies. nil at a level = inherit;
// false at a lower level opts out of a true default.
func prefixCacheEnabled(cfg AIConfig) bool {
	if cfg.PrefixCache != nil {
		return *cfg.PrefixCache
	}
	var enabled bool
	readConfig(func() {
		if svc, ok := config.Services[cfg.Service]; ok && svc.PrefixCache != nil {
			enabled = *svc.PrefixCache
			return
		}
		enabled = config.Compaction.PrefixCache
	})
	return enabled
}

// normalizedAutoThreshold returns the effective auto-compaction
// threshold, applying the same <=0 → 0.7 default as ApplyDefaults. Shared
// by display paths that read a raw config snapshot (the -session context
// line) so the threshold shown is always the threshold enforced.
func normalizedAutoThreshold(c CompactionConfig) float64 {
	if c.AutoThreshold <= 0 {
		return 0.7
	}
	return c.AutoThreshold
}

func (c *CompactionConfig) ApplyDefaults() {
	c.AutoThreshold = normalizedAutoThreshold(*c)
	if c.MinTurns <= 0 {
		c.MinTurns = 6
	}
	if c.TargetFraction <= 0 {
		// 0 means unset (TOML zero value). Disable is expressed as
		// >= 1.0, which must pass through untouched — see the field
		// doc above.
		c.TargetFraction = 0.4
	}
}

const defaultCompactionPrompt = `You are summarizing the early portion of an ongoing IRC conversation between a user and an AI assistant.
Produce a concise but information-dense summary of what has happened so far. The summary will replace the original messages in the conversation history, so preserve everything the assistant or user might need to continue coherently:

- Names, nicknames, channels, networks mentioned.
- Key facts, decisions, conclusions, and unresolved questions.
- User preferences, instructions, or constraints stated by the user.
- Any code, identifiers, paths, URLs, numbers, or short literal strings that were discussed.
- Tools that were called and their outcomes (success/failure + key result data).
- Image content references (use abstract descriptions like "image of a sunset"; the actual images are removed).
- Open threads or topics that were paused mid-conversation.

If the transcript begins with a prior conversation summary, treat it as established context and carry its facts forward, merging them into the updated summary.

Do NOT invent details. If something was unclear, say so. Output only the summary text — no preamble, no headers, no markdown formatting.`

// Sentinels surfaced to user-facing layers via notice templates.
var (
	ErrCompactionDisabled    = errors.New("compaction disabled")
	ErrCompactionTooShort    = errors.New("not enough history to compact")
	ErrCompactionNoActive    = errors.New("no active session")
	ErrCompactionInProgress  = errors.New("compaction already in progress")
	ErrCompactionEmptyResult = errors.New("summarizer returned empty content")
	// ErrCompactionSessionChanged is returned by the optimistic guard at
	// the top of the compaction transaction when rows appeared after the
	// snapshot was taken (callSummarizer takes seconds and is uncoordinated
	// with AddMessage; the per-session compactionMu only serializes
	// compaction-vs-compaction). Aborting converts what used to be a
	// silent live-ordering corruption into a clean retry for the caller.
	ErrCompactionSessionChanged = errors.New("session changed during compaction")
	// ErrCompactionNoSystemRow is a defensive refusal when the live history
	// does not start with a system row — e.g. a legacy session that was
	// already scrambled by the mid-flight-insert race before the guard
	// above existed. Every downstream step assumes dbMsgs[0] is the system
	// prompt row.
	ErrCompactionNoSystemRow = errors.New("live history does not start with a system message")
	// ErrCompactionNothingNew refuses a degenerate repeat compaction: the
	// 2/3 cut landed entirely on tail-copies from the prior compaction, so
	// there is zero genuinely-new material to summarize. Re-summarizing
	// already-summarized tail content would burn a summarizer call and
	// degrade the rolling summary's quality for no benefit — pure churn.
	// Detected AFTER the partition loop and BEFORE the summarizer call so
	// no API cost is wasted.
	ErrCompactionNothingNew = errors.New("no new messages to compact since the last compaction")
)

// compactionMu serializes compactions per session ID.
var compactionMu sync.Map // key: int64 sessionID → *sync.Mutex

func getCompactionLock(sessionID int64) *sync.Mutex {
	v, _ := compactionMu.LoadOrStore(sessionID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// CompactionResult is returned to callers (IRC/TUI) for user-facing notices.
type CompactionResult struct {
	CompactionID     int64
	ArchivedCount    int
	FirstArchivedID  int64
	LastArchivedID   int64
	SummaryMessageID int64
	PromptTokens     int
	CompletionTokens int
	DurationMs       int
	// Observability fields, used only for notices and log lines:
	//
	//   SupersededCount    — prior-compaction tail-copies marked superseded
	//                        (content already covered by an earlier summary).
	//   PriorSummaryCount  — prior summary rows folded into this summarizer
	//                        call (the rolling-summary chain inputs).
	//   LiveMessages       — row count of live history after the compaction.
	//   LiveTokensEst      — token estimate over exactly those live rows:
	//                        countMessageTokens (real tokenizer when the
	//                        model's encoding is known, o200k_base
	//                        approximation otherwise) when a model is
	//                        configured, estimateTokens runes/4 over
	//                        Content otherwise (MultiContent / tool-call
	//                        payloads excluded on that fallback path) —
	//                        display-only, never a decision input.
	//   ContextBefore      — the pre-compaction context size shown in
	//                        notices as "was ~X": the last chat turn's REAL
	//                        prompt_tokens when a usage row exists, else
	//                        perMsg × live-message count estimate.
	//
	// The goal these serve: the owner wants session tokens kept low and
	// wants to SEE whether compaction achieves that — which requires the
	// summary's own token count and the post-compaction live-history size,
	// neither of which is visible anywhere else on IRC.
	SupersededCount   int
	PriorSummaryCount int
	LiveMessages      int
	LiveTokensEst     int
	ContextBefore     int
}

// estimateTokens is a crude chars/4 heuristic for token counts
// (English-centric: roughly four characters per token). It is used ONLY
// for user-facing estimates and log lines — never for decisions
// (thresholds, truncation, and compaction triggers all use real usage
// numbers returned by the API).
func estimateTokens(s string) int { return utf8.RuneCountInString(s) / 4 }

// summarySizeWarnRatio is the completion/prompt ratio at which the
// summarizer's output is considered suspiciously large. A good summary is
// far smaller than its input; a ratio above 0.5 means the summarizer is
// echoing the transcript rather than condensing it — worth an admin's
// attention (log tripwire only, no behavior change).
const summarySizeWarnRatio = 0.5

// summarySizeRatio returns completionTokens / promptTokens, and 0 when
// promptTokens <= 0 (an unknown prompt size says nothing about summary
// quality, so it must not look like a tiny summary).
func summarySizeRatio(promptTokens, completionTokens int) float64 {
	if promptTokens <= 0 {
		return 0
	}
	return float64(completionTokens) / float64(promptTokens)
}

// tokensPerMessage estimates the model's token cost of one live-history
// message, derived from the API's OWN usage accounting: the last recorded
// turn's prompt_tokens (de-biased, see below) divided by the number of
// live messages (the FULL live set — GetMessages is truncation-free since
// Oct 2026, so the divisor is exactly what the next request sends). This
// captures chat framing, tool-call JSON, and image tokens for the actual
// model.
//
// TOOL-DEFINITION DE-BIAS: the provider's prompt_tokens also contains
// the serialized tool DEFINITIONS — a near-constant prefix (name +
// description + schema per tool; ~2.2k tokens across 19 defs in
// production) that rides every request no matter how much history the
// session has. Dividing the WHOLE prompt by message count amortizes
// that prefix into per-message cost and inflates it badly on short
// sessions — measured in production: 3724 prompt tokens over 7 messages
// → 532/msg when the true marginal message cost was ~110, a 3-5x
// overestimate that made advanceCutForTokenBudget archive far too
// eagerly. When toolTokens > 0 (dave's own countToolTokens estimate of
// the exact tool set the next request would serialize), it is
// subtracted from the prompt before dividing. The de-biased dividend is
// floored at `effective` (one token per message): if the tool estimate
// ate the whole (or nearly the whole) prompt, the subtraction cannot
// yield a meaningful per-message average and the legacy
// prompt/effective division is used instead — never a sub-1.0 perMsg
// (the post-division 1.0 floor stays for that path's extremes).
//
// RESIDUAL ERROR, BOTH DIRECTIONS: the subtracted estimate is dave's
// own tokenization (o200k_base-approximate for most models), and a
// provider may count tool definitions with a different ratio than it
// counts prose — production measurements put OpenAI at ~0.8x our
// estimate and Grok at ~1.3x — so a remainder is always left on the
// dividend (over-subtraction inflates perMsg slightly;
// under-subtraction deflates it). That is acceptable because the
// decision math's structural invariants (>= 1 preserved tail turn, tail
// starts with RoleUser) hold regardless of estimate quality, and
// under-estimation self-corrects: ShouldAutoCompact still compares the
// RAW provider prompt — tools included — against the auto threshold, so
// a session sized too generously once crosses the trigger again on its
// next turn and the tail shrinks then. Over-estimation is merely the
// pre-de-bias status quo (conservative direction), now bounded.
//
// BASIS CASCADE (the returned basis string documents which path was
// taken for logging):
//
//   - "usage" (PRIMARY): real API numbers for THIS provider beat any
//     tokenizer — they already include the provider's own framing,
//     tool-JSON and image accounting, inflated or not. A tokenizer
//     estimate can only replace the provider's number with ours; it
//     cannot improve on it as a measure of what that provider charges.
//     toolTokens <= 0 keeps this path byte-identical to the legacy
//     behavior (configs with no tool definitions).
//
//   - "usage-net-tools": the usage path with toolTokens > 0 — dave's
//     tool-definition estimate subtracted before the division.
//     Self-describing in logs: tool_tokens is logged alongside, so the
//     subtraction (or its floor fallback) is one diff away.
//
// tokensPerMessage(...)
// BASIS CASCADE (the returned basis string documents which path was
// taken for logging):
//
//   - "usage" (PRIMARY): real API numbers for THIS provider beat any
//     tokenizer — they already include the provider's own framing,
//     tool-JSON and image accounting, inflated or not. A tokenizer
//     estimate can only replace the provider's number with ours; it
//     cannot improve on it as a measure of what that provider charges.
//     toolTokens <= 0 keeps this path byte-identical to the legacy
//     behavior (configs with no tool definitions).
//
//   - "usage-net-tools": the usage path with toolTokens > 0 — dave's
//     tool-definition estimate subtracted before the division.
//     Self-describing in logs: tool_tokens is logged alongside, so the
//     subtraction (or its floor fallback) is one diff away.
//
//   - "tokenizer:<enc>" / "tokenizer:<enc>,approx": no usage rows yet
//     (fresh sessions, manual compact before any turn) and a model is
//     configured — countMessageTokens over ALL live rows (the next
//     request sends the full live history since live-path truncation was
//     removed, Oct 2026), averaged over the rows it contains. The rows
//     are pre-filtered through replayReasoningFilter with the session's
//     resolved reasoningreplay mode so the estimate counts exactly the
//     reasoning the next request would actually carry (reasoningreplay.go).
//     "approx" marks models whose real tokenizer is unknown (o200k_base stand-in).
//     toolTokens does not apply here: with no usage row there is no
//     tool-inflated dividend to de-bias — this path never counted the
//     tool prefix in the first place.
//
//   - "chars/4": no usage rows AND no model — the old estimateTokens
//     (runes/4) fallback over the live rows' Content, still reachable
//     because tokensPerMessage must never fail a compaction.
//
// The DECISION math (budget projection) is unchanged by which basis
// wins: every path yields perMsg with the same 1.0 floor semantics.
func tokensPerMessage(lastUsage *TurnUsage, liveMsgs []Message, model string, toolTokens int, replay, format string) (perMsg float64, basis string) {
	if len(liveMsgs) == 0 {
		// Nothing to average over; the floor below is the only sane
		// answer so budget math can't divide to infinity.
		return 1.0, "chars/4"
	}
	// The next request (and the one that produced lastUsage) carried the
	// full live history — the message-count windowing this used to mirror
	// (TruncateHistory) was removed along with the maxhistory knob itself.
	effective := len(liveMsgs)
	rowsForProjection := liveMsgs
	if lastUsage != nil && lastUsage.PromptTokens > 0 {
		// Dividend de-bias (see the TOOL-DEFINITION DE-BIAS note in the
		// function comment): strip our estimate of the constant tool
		// prefix before averaging. The de-biased value is only taken
		// when it clears `effective` (a per-message cost of at least
		// 1.0); when the tool estimate ate the whole or nearly the
		// whole prompt, keep the raw prompt and let the legacy
		// prompt/effective division stand.
		msgPrompt := lastUsage.PromptTokens
		if net := msgPrompt - toolTokens; toolTokens > 0 && net >= effective {
			msgPrompt = net
		}
		perMsg = float64(msgPrompt) / float64(effective)
		if toolTokens > 0 {
			basis = "usage-net-tools"
		} else {
			basis = "usage"
		}
	} else if model != "" {
		// replayReasoningFilter keeps the estimate wire-true: stored
		// reasoning only counts when the resolved replay mode+format
		// would put it on the next request.
		tc := countMessageTokens(model, replayReasoningFilter(messagesToChat(rowsForProjection), replay, format))
		perMsg = float64(tc.Tokens) / float64(len(rowsForProjection))
		if tc.Encoding == "chars/4-estimate" {
			// Encoder init failed (corrupt embedded data — unreachable
			// with the vendored files); the structured chars/4 estimate
			// from countMessageTokens is still a per-message average.
			basis = "chars/4-estimate"
		} else if tc.Exact {
			basis = "tokenizer:" + tc.Encoding
		} else {
			basis = "tokenizer:" + tc.Encoding + ",approx"
		}
	} else {
		total := 0
		for i := range liveMsgs {
			total += estimateTokens(liveMsgs[i].Content)
		}
		perMsg = float64(total) / float64(len(liveMsgs))
		basis = "chars/4"
	}
	if perMsg < 1.0 {
		perMsg = 1.0
	}
	return perMsg, basis
}

// effectiveContextWindow resolves the token window to budget against, in
// ONE readConfig snapshot (a concurrent /reload can never splice a service
// window from one config generation onto a compaction fallback from
// another): the command's own context_window ("command" — budgeting
// varies per model more than per service) wins when set > 0, else the
// service context_window ("service"), else the global [compaction]
// context_window fallback ("compaction"), else 0 ("none").
func effectiveContextWindow(cfg AIConfig) (window int, source string) {
	readConfig(func() {
		switch {
		case cfg.ContextWindow > 0:
			window, source = cfg.ContextWindow, "command"
		case config.Services[cfg.Service].ContextWindow > 0:
			window, source = config.Services[cfg.Service].ContextWindow, "service"
		case config.Compaction.ContextWindow > 0:
			window, source = config.Compaction.ContextWindow, "compaction"
		default:
			source = "none"
		}
	})
	return window, source
}

// defaultSummaryTokensAssumed is the summary-size guess used by
// token-aware tail sizing when [compaction] max_summary_tokens is not
// configured: a mid-range estimate of a concise summary's size. When
// max_summary_tokens IS configured the cap is assumed to fill — the
// worst case for budgeting. The completion log records both the assumed
// and actual summary sizes so drift is one diff away.
const defaultSummaryTokensAssumed = 512

// projectPostCompactionTokens estimates the live-context size immediately
// after a compaction cutting at `cut`: one system message plus the
// preserved tail rows at perMsg each, plus the summary at its assumed
// size. This is the exact formula advanceCutForTokenBudget budgets
// against, reused by the trigger/completion logs so all three numbers
// can be compared directly.
func projectPostCompactionTokens(messages []ChatMessage, turns []messageTurn, cut int, perMsg float64, summaryTokensAssumed int) float64 {
	tailMessages := 0
	if cut >= 0 && cut < len(turns) {
		tailMessages = len(messages) - turns[cut].end
		if tailMessages < 0 {
			tailMessages = 0
		}
	}
	return float64(summaryTokensAssumed) + perMsg*float64(1+tailMessages)
}

// advanceCutForTokenBudget walks the cut forward (archiving more turns,
// shrinking the preserved tail) while the projected post-compaction
// context exceeds the budget. Projection = summaryTokensAssumed +
// perMsg*(1 /*system*/ + tailMessages). It never retreats below the 2/3
// cut, never leaves fewer than one tail turn, and only lands on
// boundaries whose tail starts with RoleUser (same invariant as
// pickCompactionCutTurn — reuse the same check). Returns the final cut.
//
// A budget <= 0 (no window resolvable, or TargetFraction disabled) is a
// no-op: the 2/3 cut is returned unchanged. When the budget is
// unreachable even at the smallest legal tail (one turn), the cut stops
// there anyway — estimate quality must never break the structural
// invariants; the trigger log's projection_tokens makes the miss visible.
func advanceCutForTokenBudget(messages []ChatMessage, turns []messageTurn, cut int, budgetTokens float64, perMsg float64, summaryTokensAssumed int) int {
	if budgetTokens <= 0 || perMsg <= 0 || cut < 1 {
		return cut
	}
	for cut < len(turns)-1 &&
		projectPostCompactionTokens(messages, turns, cut, perMsg, summaryTokensAssumed) > budgetTokens {
		// Advance to the next boundary whose tail starts with RoleUser,
		// skipping non-user boundaries (async-injected RoleSystem rows
		// etc.). Bounded by len(turns)-1: at least one tail turn must
		// survive. If no further valid boundary exists, keep the
		// current cut — same refusal shape pickCompactionCutTurn uses.
		next := -1
		for cand := cut + 1; cand < len(turns)-1; cand++ {
			boundary := turns[cand].end
			if boundary < len(messages) && messages[boundary].Role == RoleUser {
				next = cand
				break
			}
		}
		if next < 0 {
			return cut
		}
		cut = next
	}
	return cut
}

// pickCompactionCutTurn returns the index into `turns` such that the inclusive
// range turns[1..cut] should be archived. We always start at turn 1 because
// turn 0 contains the system prompt (msg id 0) which must never be split.
//
// The 2/3 rule: pick the smallest cut such that the archived turns cover at
// least 2/3 of the *non-system* messages, while leaving at least one turn in
// the preserved tail.
//
// CRITICAL INVARIANT: the preserved tail (messages[turns[cut].end:]) MUST
// begin with a RoleUser message. Some providers reject a message chain that
// jumps `system → assistant` with no intervening user turn (xAI/Grok and
// some Anthropic-compatible proxies are known to do this). buildTurns starts
// a new turn whenever it sees a RoleUser message, so the message at
// turns[cut].end is normally RoleUser by construction. However, if a session
// has had async-result injection or other oddities that placed a RoleSystem
// or RoleAssistant message at a turn boundary, we walk forward looking for a
// cut whose tail starts with RoleUser. If none exists before the last turn,
// we refuse the compaction.
//
// Returns -1 if there's not enough material or no safe cut exists.
func pickCompactionCutTurn(messages []ChatMessage, turns []messageTurn) int {
	if len(turns) < 3 {
		// Need: turn 0 (system) + at least one to archive + at least one tail.
		return -1
	}
	totalNonSystem := 0
	for i := 1; i < len(turns); i++ {
		totalNonSystem += turns[i].end - turns[i].start
	}
	if totalNonSystem < 2 {
		return -1
	}
	// totalNonSystem >= 2 is guaranteed by the guard above, so
	// (totalNonSystem*2)/3 >= 4/3 truncates to at least 1 — no clamp to 1
	// is needed (or possible to hit) here.
	target := (totalNonSystem * 2) / 3
	covered := 0
	for cut := 1; cut < len(turns)-1; cut++ {
		covered += turns[cut].end - turns[cut].start
		if covered < target {
			continue
		}
		// Tail starts at turns[cut].end. Verify it's a RoleUser message;
		// if not, advance until we find one or run out of turns.
		tailStart := turns[cut].end
		if tailStart < len(messages) && messages[tailStart].Role == RoleUser {
			return cut
		}
		// Advance cut forward looking for a tail boundary that starts
		// with a user message. The forward search is bounded by
		// len(turns)-1 (we must leave at least one turn in the tail).
		for next := cut + 1; next < len(turns)-1; next++ {
			boundary := turns[next].end
			if boundary < len(messages) && messages[boundary].Role == RoleUser {
				return next
			}
		}
		// No safe cut exists.
		return -1
	}
	return -1
}

// stripImagesForSummary returns a copy of messages with all image_url parts
// replaced by text placeholders. The summarizer call should never receive
// raw image data — the originals are preserved on the archived rows for the
// future history viewer.
func stripImagesForSummary(messages []ChatMessage) []ChatMessage {
	out := make([]ChatMessage, len(messages))
	for i, m := range messages {
		out[i] = m
		if len(m.MultiContent) == 0 {
			continue
		}
		newParts := make([]MessagePart, 0, len(m.MultiContent))
		hasText := false
		for _, p := range m.MultiContent {
			if p.Type == PartTypeImageURL {
				newParts = append(newParts, MessagePart{Type: PartTypeText, Text: "[image]"})
			} else {
				if p.Text != "" {
					hasText = true
				}
				newParts = append(newParts, p)
			}
		}
		if !hasText && out[i].Content == "" {
			// Belt-and-suspenders: never send a totally-empty user message.
			newParts = append(newParts, MessagePart{Type: PartTypeText, Text: "[image only]"})
		}
		out[i].MultiContent = newParts
	}
	return out
}

// renderFreshSystemPrompt re-renders the session's chat-command system
// prompt template with the current SystemPromptData. If the template is
// nil or rendering fails, falls back to fallback.
//
// client may be nil — in that case ChanNicks is left empty.
func renderFreshSystemPrompt(cfg AIConfig, network Network, client *girc.Client, channel, userNick, fallback string) string {
	if cfg.SystemTmpl == nil {
		if cfg.System != "" {
			return cfg.System
		}
		return fallback
	}
	data := buildSystemPromptData(network, client, channel, userNick)
	data.AsyncResultRole = asyncResultRole(cfg)
	var buf strings.Builder
	if err := cfg.SystemTmpl.Execute(&buf, data); err != nil {
		return fallback
	}
	return buf.String()
}

// Summarizer request shapes — the value of the summarizer_request log field.
const (
	// summarizerRequestFlattened: the legacy two-message request — a neutral
	// summarizer system prompt plus the archived range flattened into one
	// user message (callSummarizer).
	summarizerRequestFlattened = "flattened"
	// summarizerRequestPrefix: the session's own request plus the summarize
	// instruction as the final user message (callSummarizerPrefix).
	summarizerRequestPrefix = "prefix"
)

// summarizerReply is the outcome of one summarizer call.
type summarizerReply struct {
	// Text is the summary, trimmed.
	Text string
	// Usage is the provider's accounting for the call (nil when none was
	// reported) — its cached tokens say whether the request hit a cache.
	Usage *Usage
	// Timings is llama.cpp's `timings` object when the response carries
	// one — prompt_n vs cache_n is the KV-reuse count on local models.
	Timings *Timings
	// DurationMs is the request's wall-clock time.
	DurationMs int
}

// summarizerLogKV returns the completion-log fields that make a cache hit
// observable per compaction: which request shape was sent and what the
// provider reported reusing. flattened should print ~0 cached tokens,
// prefix something approaching prompt_tokens.
func summarizerLogKV(mode string, reply *summarizerReply) []interface{} {
	var cached int64
	var timings *Timings
	if reply != nil {
		timings = reply.Timings
		if reply.Usage != nil && reply.Usage.PromptTokensDetails != nil {
			cached = reply.Usage.PromptTokensDetails.CachedTokens
		}
	}
	kv := []interface{}{"summarizer_request", mode, "cached_tokens", cached}
	if timings != nil {
		kv = append(kv,
			"prompt_cache_n", timings.CacheN,
			"prompt_n", timings.PromptN,
			"prompt_ms", timings.PromptMs,
			"predicted_ms", timings.PredictedMs)
	}
	return kv
}

// prefixSummarizerMarker opens the prefix-shape instruction so the model can
// tell the request apart from something the user wrote — the same honesty
// marker the empty-response correction uses.
const prefixSummarizerMarker = "[automated system request — not from the user]"

// prefixAnchorRunes caps the quoted opening of the preserved tail's first
// message in the prefix-shape instruction: enough to identify the message,
// little enough to stay cheap.
const prefixAnchorRunes = 100

// prefixSummarizerInstruction builds the final USER message of the
// prefix-cache-friendly summarizer request (callSummarizerPrefix).
//
// DESIGN NOTE — the archive/preserve boundary is EXPLAINED here, never
// marked inside the chain. The chain must stay byte-identical to what the
// session's regular turns send: a marker row inserted at the cut would
// break the cache for everything after it, and on a chained Responses
// request the server holds the history, so nothing can be inserted at all.
// The instruction therefore names where the preserved tail starts — its
// message count and the opening of its first message — and says that
// everything before it is the part being replaced. prompt is the
// compaction prompt (default or [compaction] prompt_template), embedded
// verbatim so one template serves both request shapes; tail is the
// preserved tail (its first row is the user message the cut invariant
// guarantees).
//
// The images line corrects the default prompt for this shape: that prompt
// says "the actual images are removed" (true for the flattened transcript,
// which strips them), while the prefix request carries them — the model
// would be told the images are gone while looking at them.
func prefixSummarizerInstruction(prompt string, tail []ChatMessage) string {
	if len(tail) == 0 {
		return prompt
	}
	count := fmt.Sprintf("the last %d message", len(tail))
	if len(tail) != 1 {
		count += "s"
	}
	var summarize, kept string
	if anchor := prefixTailAnchor(tail[0]); anchor != "" {
		summarize = fmt.Sprintf("- Summarize: everything before the user message that begins %q.", anchor)
		kept = "- Kept verbatim, do not summarize or comment on it: " + count + ", starting with that user message."
	} else {
		summarize = "- Summarize: everything before " + count + " of the conversation."
		kept = "- Kept verbatim, do not summarize or comment on it: " + count + "."
	}
	return prefixSummarizerMarker + "\n\n" +
		"This conversation is being compacted. Summarize the EARLIER portion of it.\n" +
		"The most recent exchange is kept verbatim and is NOT part of the summary.\n" +
		"Any images in this conversation are visible to you, but the summary replaces them just like the text.\n\n" +
		summarize + "\n" + kept + "\n\n" +
		prompt
}

// prefixTailAnchor returns the whitespace-collapsed, length-capped opening
// of the preserved tail's first message, or "" when it carries no text
// (image-only) — the instruction then falls back to the count alone.
func prefixTailAnchor(head ChatMessage) string {
	text := strings.Join(strings.Fields(textContentFromMessage(head)), " ")
	runes := []rune(text)
	if len(runes) > prefixAnchorRunes {
		return string(runes[:prefixAnchorRunes]) + "…"
	}
	return text
}

// summarizerExtraHeaders returns the headers the prefix-shape summarizer
// request adds beyond its body: the conversation header a regular turn sends
// whenever the session has a conv id (chatRunner.syncConvID — every
// provider, not only xAI; xAI is just the one that routes its prompt cache
// by it). nil = none.
func summarizerExtraHeaders(convID string) map[string]string {
	if convID == "" {
		return nil
	}
	return map[string]string{"x-grok-conv-id": convID}
}

// summarizerService resolves the session's service for a summarizer call.
func summarizerService(cfg AIConfig) (Service, error) {
	var svc Service
	var svcOK bool
	readConfig(func() { svc, svcOK = config.Services[cfg.Service] })
	if !svcOK {
		// A zero-value Service would hand the SDK an empty BaseURL, which
		// fails downstream as an opaque upstream 401 (or a call to the
		// SDK's default endpoint with no key). Fail here instead, naming
		// the missing service — usually a chats.toml/services.toml
		// mismatch or a /reload that dropped the service.
		return Service{}, fmt.Errorf("summarizer service %q not found in config", cfg.Service)
	}
	return svc, nil
}

// summarizerClient is the one-shot API client both summarizer request
// shapes share: the session's service, the whole-turn model gate held for
// the call's duration, and a transport that logs to the session's api log.
type summarizerClient struct {
	openai       openai.Client
	transport    *daveTransport
	releaseModel func()
}

// newSummarizerClient builds the client for one summarizer call under cfg.
// extraBody and extraHeaders ride the request (the prefix shape passes the
// session's own so its body matches a regular turn's; the flattened shape
// passes nothing).
//
// Whole-turn model gate (modelGate.go): an ungated summarizer call could
// itself swap the resident model mid-turn on a single-model router. Silent
// variant — compaction has no IRC channel; a valve abort surfaces as the
// error below and flows through compaction's existing failure handling
// (session unchanged).
func newSummarizerClient(ctx context.Context, cfg AIConfig, svc Service, sessionID int64, extraBody map[string]any, extraHeaders map[string]string) (*summarizerClient, error) {
	c := &summarizerClient{}
	if capacity := resolveModelGateCapacity(svc.Type == "llama", svc.ModelsMax, svc.BaseURL, svc.Key, loggerMG); capacity > 0 {
		releaseModel, ok := acquireModelSlot(ctx, normalizeModelGateKey(svc.BaseURL), cfg.Model, capacity, modelGateWaitLimitFor(cfg.Timeout))
		if !ok {
			return nil, fmt.Errorf("summarizer service %q model gate wait aborted (model %q busy)", cfg.Service, cfg.Model)
		}
		c.releaseModel = releaseModel
	}

	transport := newDaveTransport(extraBody, extraHeaders)
	transport.setAPILogger(apiLogger, sessionID)
	transport.setCaptureBody(true)
	httpClient := &http.Client{Transport: transport}
	c.transport = transport
	c.openai = openai.NewClient(
		option.WithAPIKey(svc.Key),
		option.WithBaseURL(svc.BaseURL),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(2),
	)
	return c, nil
}

// close releases everything the client holds (the model-gate slot).
func (c *summarizerClient) close() {
	if c.releaseModel != nil {
		c.releaseModel()
	}
}

// summarizerConfig derives the request parameters for a summarizer call
// from the session's own config. Common to both shapes: never streaming, no
// reasoning summaries, and the [compaction] max_summary_tokens cap riding
// the SAME token-cap vocabulary the session's config already uses.
//
// The cap is written into whichever cap field the command already uses
// (MaxCompletionTokens when set, else the legacy MaxTokens): writing the
// legacy field unconditionally would inject `max_tokens` alongside (or
// instead of) the command's `max_completion_tokens` — GPT-5/6-era OpenAI
// models hard-reject `max_tokens` outright (production incident 2026-11-21,
// session 3069: summarizer 400 "Unsupported parameter: 'max_tokens' is not
// supported with this model. Use 'max_completion_tokens' instead."), while
// every provider that speaks the legacy dialect (llama.cpp, OpenRouter, xAI)
// accepts it. 0 = inherit the command's cap/none.
//
// prefixShape decides the dialect and the reasoning effort:
//   - flattened (the legacy request, byte-identical to the pre-knob one):
//     Chat Completions regardless of the session's API, reasoning effort
//     cleared.
//   - prefix: the session's own API and reasoning effort — the request IS
//     the session's request, and anything the regular turns send belongs
//     on it.
func summarizerConfig(cfg AIConfig, maxSummaryTokens int, prefixShape bool) AIConfig {
	summarizerCfg := cfg
	summarizerCfg.Streaming = false
	summarizerCfg.ReasoningSummary = ""
	summarizerCfg.MCPs = nil
	if !prefixShape {
		summarizerCfg.ResponsesAPI = false
		summarizerCfg.ReasoningEffort = ""
	}
	if maxSummaryTokens > 0 {
		if summarizerCfg.MaxCompletionTokens > 0 {
			summarizerCfg.MaxCompletionTokens = maxSummaryTokens
		} else {
			summarizerCfg.MaxTokens = maxSummaryTokens
		}
	}
	return summarizerCfg
}

// send issues one non-streaming summarizer request and returns the reply.
//
// msgs is the complete message list, ending in the final user turn; from is
// the index of the first message actually sent (0 = everything). A
// RESPONSES request with a chain head (prevID != "") sends only msgs[from:]
// — the server holds the rest — and names the head. Chat Completions has no
// server-side chain and ALWAYS sends the full list, whatever from/prevID
// say: a session can carry a stored response id from an earlier
// responses_api period, and honoring it here would hand the model the
// instruction alone (first-review finding — the compaction then "succeeds"
// with a summary of nothing). tools are advertised with calling disabled
// (tool_choice "none") so the tool block of the prompt matches a regular
// turn's: llama.cpp hands the tools to the template either way and only
// turns call parsing off, so the rendered prompt is unchanged.
// ident carries the api_user routing fields a regular turn sends.
func (c *summarizerClient) send(ctx context.Context, cfg AIConfig, msgs []ChatMessage, from int, prevID string, tools []Tool, ident apiIdentity) (summarizerReply, error) {
	apiCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	start := time.Now()

	if cfg.ResponsesAPI {
		build := func(from int, prevID string) responses.ResponseNewParams {
			params := buildResponseParams(cfg,
				messagesToResponseInputItems(msgs[from:], reasoningReplay(cfg), reasoningReplayFormat(cfg)),
				toolsToResponseToolParams(tools), prevID, ident)
			if len(tools) > 0 {
				params.ToolChoice = responses.ResponseNewParamsToolChoiceUnion{
					OfToolChoiceMode: openai.Opt(responses.ToolChoiceOptionsNone),
				}
			}
			return params
		}
		resp, err := c.openai.Responses.New(apiCtx, build(from, prevID))
		if err != nil && prevID != "" && isResponseIDError(err) {
			// DESIGN NOTE — the same net the turn loops have
			// (shouldRetryWithoutResponseID): a stored chain head goes stale
			// (expired id, or a service moved to a proxy without chaining),
			// and unlike a turn this call has no later request to heal it —
			// a manual ^compact would just fail. The input shape and
			// previous_response_id are ONE decision, so the retry is the
			// full history with no id, never the delta alone. The session's
			// stored head is deliberately left alone: the summarizer never
			// mutates the session (the compaction resets the id on success
			// anyway, and the next turn self-heals via its own retry).
			newLogger("compaction").Warn("summarizer chain head rejected, retrying with the full history", "error", err)
			resp, err = c.openai.Responses.New(apiCtx, build(0, ""))
		}
		reply := summarizerReply{DurationMs: int(time.Since(start) / time.Millisecond)}
		if err != nil {
			return reply, err
		}
		text, _, _ := parseSDKResponseOutput(*resp)
		reply.Text = strings.TrimSpace(text)
		reply.Usage = sdkResponseUsageToUsage(resp.Usage, string(resp.Status))
		reply.Timings = extractTimings(c.transport.getCapturedBody())
		return reply, nil
	}

	params := buildChatCompletionParams(cfg, msgs, tools, ident)
	if len(tools) > 0 {
		params.ToolChoice = openai.ChatCompletionToolChoiceOptionUnionParam{
			OfAuto: openai.Opt(string(openai.ChatCompletionToolChoiceOptionAutoNone)),
		}
	}
	resp, err := c.openai.Chat.Completions.New(apiCtx, params)
	reply := summarizerReply{DurationMs: int(time.Since(start) / time.Millisecond)}
	if err != nil {
		return reply, err
	}
	text, _, _, usage := parseChatCompletionResponse(*resp)
	reply.Text = strings.TrimSpace(text)
	reply.Usage = usage
	reply.Timings = extractTimings(c.transport.getCapturedBody())
	return reply, nil
}

// defaultTranscriptIntro opens the flattened summarizer request's USER
// message; the transcript follows it. [compaction] user_prompt_template
// replaces it.
const defaultTranscriptIntro = "Conversation transcript to summarize:"

// flattenedUserPrompt is the configurable text of the flattened request's
// USER message (callSummarizer): Intro opens the message — "" means
// defaultTranscriptIntro — and Extra, when set, is appended after the
// transcript. Both arrive trimmed (CompactSession does it), so a
// whitespace-only value reads as unset.
type flattenedUserPrompt struct {
	Intro string
	Extra string
}

// callSummarizer makes the FLATTENED one-shot request: a neutral summarizer
// system prompt plus the archived conversation flattened into a single
// user message, sent as a non-streaming Chat Completions call to the
// session's own service/model. It bypasses the session bookkeeping in
// chatRunner (no addContext, no storeUsage) and returns the summary plus
// the call's usage, timings and elapsed time.
//
// Reasoning, tools, and streaming are all disabled and the Responses API is
// never used (see summarizerConfig). The request shares no prefix with the
// session's regular turns — a different first message, no tools, no cache
// key — so it can never hit a prompt cache: every call cold-processes the
// whole archived range. That is the legacy shape, kept byte-identical for
// configs that do not enable prefix_cache; callSummarizerPrefix is the
// cache-friendly one.
func callSummarizer(ctx context.Context, cfg AIConfig, summarizerSys string, archived []ChatMessage, sessionID int64, maxSummaryTokens int, user flattenedUserPrompt) (summarizerReply, error) {
	svc, err := summarizerService(cfg)
	if err != nil {
		return summarizerReply{}, err
	}
	c, err := newSummarizerClient(ctx, cfg, svc, sessionID, nil, nil)
	if err != nil {
		return summarizerReply{}, err
	}
	defer c.close()

	// Build messages: a single system instruction asking for a summary,
	// followed by the archived conversation as context. Each archived
	// message is rendered as plain user-role text with a role tag so the
	// summarizer doesn't mistake it for a real conversation it's part of.
	// The opening text is [compaction] user_prompt_template, else the
	// built-in line.
	intro := user.Intro
	if intro == "" {
		intro = defaultTranscriptIntro
	}
	var b strings.Builder
	b.WriteString(intro + "\n\n")
	for _, m := range archived {
		switch m.Role {
		case RoleSystem:
			b.WriteString("[system] ")
		case RoleDeveloper:
			b.WriteString("[developer] ")
		case RoleUser:
			b.WriteString("[user] ")
		case RoleAssistant:
			b.WriteString("[assistant] ")
		case RoleTool:
			b.WriteString("[tool] ")
		default:
			b.WriteString("[" + m.Role + "] ")
		}
		if len(m.MultiContent) > 0 {
			parts := make([]string, 0, len(m.MultiContent))
			for _, p := range m.MultiContent {
				if p.Type == PartTypeImageURL {
					parts = append(parts, "[image]")
				} else if p.Text != "" {
					parts = append(parts, p.Text)
				}
			}
			b.WriteString(strings.Join(parts, " "))
		} else {
			b.WriteString(m.Content)
		}
		if len(m.ToolCalls) > 0 {
			b.WriteString(" {tool_calls:")
			for _, tc := range m.ToolCalls {
				b.WriteString(" ")
				b.WriteString(tc.Function.Name)
			}
			b.WriteString("}")
		}
		b.WriteString("\n")
	}

	// [compaction] user_prompt_extra rides after the transcript, separated
	// from it by a blank line: last in the message, where a model weighs it
	// most, and never interleaved with the transcript it qualifies.
	if user.Extra != "" {
		b.WriteString("\n" + user.Extra + "\n")
	}

	msgs := []ChatMessage{
		{Role: RoleSystem, Content: summarizerSys},
		{Role: RoleUser, Content: b.String()},
	}
	return c.send(ctx, summarizerConfig(cfg, maxSummaryTokens, false), msgs, 0, "", nil, apiIdentity{})
}

// prefixSummarizerInput carries what the prefix-cache-friendly summarizer
// needs beyond the session's config.
type prefixSummarizerInput struct {
	// Chain is the ENTIRE live history in wire order — everything a
	// regular turn would send, archived range and preserved tail alike.
	Chain []ChatMessage
	// Prompt is the compaction prompt (default or prompt_template).
	Prompt string
	// Tail is the preserved tail: a suffix of Chain whose first row starts
	// the part the instruction tells the model to leave alone.
	Tail []ChatMessage
	// PrevResponseID is the Responses chain head the server already holds
	// the history through ("" = send the full history). Only ever set when
	// chaining is enabled, an id is stored and its model matches — and only
	// read when cfg uses the Responses API (a chat-completions session can
	// still carry such an id from an earlier responses_api period).
	PrevResponseID string
	// ConvID is the session's conversation id — the request carries the
	// conversation header a regular turn sends with it (see
	// summarizerExtraHeaders).
	ConvID string
	// Network, Channel and UserNick render the api_user template exactly
	// as the session's regular turns do.
	Network  Network
	Channel  string
	UserNick string
}

// callSummarizerPrefix makes the PREFIX-CACHE-FRIENDLY one-shot request:
// the session's own request plus one message. The message list is the
// entire live history — system prompt, archived range AND the preserved
// tail — serialized by the regular turn builders, followed by the summarize
// instruction as the final user message (prefixSummarizerInstruction
// explains the archive/preserve boundary). Because the prompt prefix is
// byte-identical to what the session's last turn sent, llama.cpp's prompt
// cache reuses its KV for everything it has already evaluated and hosted
// providers bill the cached rate, instead of cold-processing the archived
// range from scratch as the flattened request does.
//
// DESIGN NOTE — the entire chain, not just the archived range: sending the
// tail too makes one message list serve both APIs. On the Responses API
// with a usable chain head the request is delta-only (the instruction, plus
// any rows stored after the last assistant reply): the server already holds
// the whole conversation, tail included, so previous_response_id gives the
// cheapest request of all — impossible with a cut-down list.
//
// Everything a regular turn's request carries rides along for the same
// reason (see summarizerConfig, chatExtraBody, the api_user identity and
// the tool definitions): any difference from the session's own request is
// a prefix the cache has never seen. Tool calls stay impossible
// (tool_choice "none") without changing the prompt.
//
// The summarizer's response is never saved as the chain head — the
// session keeps chaining from its own last reply.
func callSummarizerPrefix(ctx context.Context, cfg AIConfig, in prefixSummarizerInput, sessionID int64, maxSummaryTokens int) (summarizerReply, error) {
	svc, err := summarizerService(cfg)
	if err != nil {
		return summarizerReply{}, err
	}

	// The api_user identity exactly as the session's regular turns render
	// it (OpenAI routes prompt-cache entries by prompt_cache_key plus the
	// opening tokens — a request without the key can miss a cache it
	// qualifies for), and the tool definitions a regular turn advertises.
	ident := apiIdentity{}
	if cfg.apiUserTmpl != nil {
		if rendered := renderAPIUserFor(cfg, in.Network, in.Channel, in.UserNick, sessionID, newLogger("compaction")); rendered != "" {
			ident = apiIdentityFor(svc.BaseURL, cfg.ResponsesAPI, rendered)
		}
	}
	tools := toolDefsForConfig(cfg)

	c, err := newSummarizerClient(ctx, cfg, svc, sessionID,
		chatExtraBody(cfg, svc), summarizerExtraHeaders(in.ConvID))
	if err != nil {
		return summarizerReply{}, err
	}
	defer c.close()

	msgs := make([]ChatMessage, 0, len(in.Chain)+1)
	msgs = append(msgs, in.Chain...)
	msgs = append(msgs, ChatMessage{Role: RoleUser, Content: prefixSummarizerInstruction(in.Prompt, in.Tail)})

	// A chained request is delta-only — on the Responses API, the only
	// dialect with server-side context. The chain head's context runs
	// through the head's own output — the last assistant reply — so rows
	// stored after it never reached the server; they are sent ahead of the
	// instruction so the summary is built from exactly the stored history.
	// A history with no assistant row cannot have a chain head in practice;
	// rather than duplicate server context, such a request degrades to the
	// full history.
	from, prevID := 0, ""
	if cfg.ResponsesAPI && in.PrevResponseID != "" {
		if last := lastRoleIndex(in.Chain, RoleAssistant); last >= 0 {
			from, prevID = last+1, in.PrevResponseID
		}
	}
	return c.send(ctx, summarizerConfig(cfg, maxSummaryTokens, true), msgs, from, prevID, tools, ident)
}

// lastRoleIndex returns the index of the last message carrying role, or -1.
func lastRoleIndex(msgs []ChatMessage, role string) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == role {
			return i
		}
	}
	return -1
}

// CompactSessionInputs encapsulates the non-config arguments for compaction.
// We use a struct to keep the SessionManager method signature reasonable.
type CompactSessionInputs struct {
	SessionID int64
	Network   Network
	Channel   string
	UserNick  string
	Client    *girc.Client // may be nil (e.g. background trigger when client unavailable)
	Trigger   string       // "manual" or "auto"
	// OnStarted, when set, is invoked EXACTLY ONCE after every cheap
	// refusal guard has passed (compaction lock, TooShort, NoSystemRow,
	// NothingNew) and immediately BEFORE the summarizer call is spent —
	// the caller's announcement ⟺ real API cost guarantee: whatever it
	// announces is always followed by a terminal outcome (success,
	// failure, or the silent session-changed abort). Skips fire nothing,
	// so they can never dangle an announcement. Set by the auto path
	// (maybeAutoCompact) to send the auto_started notice; the manual and
	// TUI paths leave it nil (manual sends its own started notice up
	// front and follows up on every branch, TUI prints to the log view).
	// It runs synchronously inside CompactSession WHILE THE PER-SESSION
	// COMPACTION LOCK IS HELD — keep it quick and never unbounded: a
	// slow callback delays every other compaction attempt on the session
	// (an IRC send's write is bounded by girc's tx queue and drops after
	// its timeout, so the notice send is safe).
	OnStarted func()
}

// newCompactionLogger builds the logger CompactSession writes under. A
// package var because logxi.New builds a fresh stdout logger on every
// call — no instance a test could redirect survives the call — so the
// constructor is the seam (captureCompactionLog; the connectMCPServerImpl
// pattern).
var newCompactionLogger = func() logxi.Logger { return newLogger("compaction") }

// CompactSession performs a single compaction event on the given session.
// See docs/queue-and-sessions.md and the design notes in todo.md (Phase 3 →
// Session compacting). Algorithm:
//
//  1. Acquire the per-session compaction lock.
//  2. Load all live messages (loadDBSessionMessages already filters archived).
//  3. Pick a turn-aligned cut point covering the first ~2/3 of non-system
//     messages, never splitting tool-call turns.
//  4. Build a transient summarizer call (Chat Completions, no tools, images
//     stripped) using the session's own service/model.
//  5. In a transaction:
//     - Insert a freshly-rendered system prompt as a new RoleSystem message.
//     - Insert the summary as a tagged RoleSystem message.
//     - Mark the original system message + all archived turn messages as
//     archived = true with compaction_id = new row.
//     - Reset Session.ResponseID to nil so any Responses API chain restarts.
func (sm *SessionManager) CompactSession(ctx context.Context, inputs CompactSessionInputs, cfg AIConfig) (*CompactionResult, error) {
	logger := newCompactionLogger()

	mu := getCompactionLock(inputs.SessionID)
	if !mu.TryLock() {
		return nil, ErrCompactionInProgress
	}
	defer mu.Unlock()

	session, err := sm.GetSession(inputs.SessionID)
	if err != nil || session == nil {
		return nil, fmt.Errorf("loading session: %w", err)
	}

	dbMsgs, err := loadDBSessionMessages(inputs.SessionID)
	if err != nil {
		return nil, fmt.Errorf("loading messages: %w", err)
	}
	if len(dbMsgs) == 0 {
		return nil, ErrCompactionTooShort
	}

	// Defensive state check (cheap insurance against sessions that were
	// already scrambled by the mid-flight-insert race — see the
	// session-changed guard inside the transaction below): everything
	// downstream assumes dbMsgs[0] is the system prompt row —
	// renderFreshSystemPrompt's fallback content, pickCompactionCutTurn's
	// turn-0 skip, and the partition loop that starts at i=1. If it isn't,
	// refuse rather than archive the wrong rows.
	if dbMsgs[0].Role != RoleSystem {
		logger.Warn("refusing compaction: live history does not start with a system message",
			"session", inputs.SessionID, "first_role", dbMsgs[0].Role)
		return nil, ErrCompactionNoSystemRow
	}

	chatMsgs := make([]ChatMessage, len(dbMsgs))
	for i, dm := range dbMsgs {
		chatMsgs[i] = messageFromDB(dm)
	}

	turns := buildTurns(chatMsgs)

	// Single config snapshot for the whole compaction: MinTurns below and
	// PromptTemplate further down both read this one copy, so a concurrent
	// /reload can never mix two config generations into one event (e.g.
	// MinTurns from before the reload gating a prompt template from after).
	var ccfg CompactionConfig
	readConfig(func() { ccfg = config.Compaction })
	if len(turns)-1 < ccfg.MinTurns {
		return nil, ErrCompactionTooShort
	}

	cut := pickCompactionCutTurn(chatMsgs, turns)
	if cut < 1 {
		return nil, ErrCompactionTooShort
	}

	// --- Token-aware tail sizing (advances the cut only) ---
	//
	// DESIGN NOTE — why the summary size is ASSUMED, not actual: the
	// archived range must be final BEFORE the summarizer call (archiving
	// unsummarized turns after the fact would silently lose data — the
	// summary is built from exactly the rows marked archived). So the
	// budget projection uses an assumed summary size (the configured
	// max_summary_tokens cap, or a mid-range default), and the
	// completion log records assumed-vs-actual so drift is visible.
	//
	// Invariant safety: whatever the estimate quality, the advanced cut
	// still only lands on RoleUser-starting boundaries and still leaves
	// at least one tail turn (advanceCutForTokenBudget enforces both),
	// and everything downstream (partition loop, NothingNew refusal,
	// session-changed guard, prior-summary folding, supersession)
	// computes from the FINAL cut.
	//
	// The last-turn usage row is fetched here (once, reused for logging
	// and notices): ShouldAutoCompact already fetched its own copy on the
	// auto path, but manual compaction has no such prefetch, and the row
	// may have changed in between regardless.
	var lastUsage *TurnUsage
	if theDB != nil {
		if tu, err := getLastTurnUsageForSession(inputs.SessionID); err == nil {
			lastUsage = tu
		}
	}
	// Tool definitions the next request would serialize alongside those
	// messages — counted ONCE here, BEFORE the sizing decision, and
	// consumed in two places: the perMsg de-bias immediately below (the
	// provider's prompt_tokens includes the tool prefix; subtracting
	// our count of it stops that constant ~2k-token prefix from being
	// amortized into every message's cost — see tokensPerMessage's
	// TOOL-DEFINITION DE-BIAS note) and the trigger log's
	// tools/tool_tokens fields (informational THERE: display and
	// diffing against last_prompt_tokens). toolDefsForConfig reads only
	// the live in-memory MCP tool map (getMCPTools does no MCP I/O), so
	// computing it this early can never block the compaction path.
	toolDefs := toolDefsForConfig(cfg)
	toolEncName, _ := resolveEncodingForModel(cfg.Model)
	toolEnc, _ := getEncoder(toolEncName) // nil on init failure → estimateTokens, same degradation as the message side
	toolTokens := countToolTokens(toolEnc, toolDefs)

	perMsg, estBasis := tokensPerMessage(lastUsage, dbMsgs, cfg.Model, toolTokens, reasoningReplay(cfg), reasoningReplayFormat(cfg))
	// Dave's own neutral token count of the payload the NEXT request
	// would send: the FULL live history (live-path truncation was removed
	// Oct 2026 — GetMessages returns everything), converted to
	// ChatMessages. This is the number to diff against the
	// provider-reported last_prompt_tokens below — a persistent gap means
	// the provider's accounting (or template) differs from the payload,
	// not that the payload grew. Unconditional on model: an empty/unknown
	// model still counts via the o200k_base approximation (Exact=false).
	ourCount := countMessageTokens(cfg.Model, replayReasoningFilter(chatMsgs, reasoningReplay(cfg), reasoningReplayFormat(cfg)))

	// PROJECTION RECONCILIATION (supersedes the old "informational only"
	// note that used to sit where the tool tokens are now counted): the
	// projection formula summaryTokensAssumed + perMsg*(1+tailMessages)
	// below stays MESSAGE-ONLY and must NOT gain a "+ toolTokens" term.
	// Before the de-bias, perMsg amortized the tool prefix into every
	// message, so adding toolTokens to the projection would have
	// double-counted them. Now perMsg is NET of tools, so adding the
	// prefix back would count it once — no longer a double count, but
	// still wrong: the tool prefix is a CONSTANT that rides every
	// request regardless of where the cut lands, so no amount of
	// archiving reclaims it, and budgeting against it would push the
	// advancement loop to archive more to make room for tokens that can
	// never be freed — re-introducing exactly the over-eager advancement
	// the de-bias removes. Total-context awareness stays where it
	// belongs: ShouldAutoCompact compares the RAW provider prompt
	// (tools included) against the auto threshold.

	// The window snapshot is taken by effectiveContextWindow's own
	// readConfig (shared with ShouldAutoCompact); a /reload racing this
	// point could pair a new window with the event's earlier ccfg
	// snapshot. That is benign for the same reason estimate quality is
	// benign: the budget only ever ADVANCES a cut whose invariants hold
	// regardless.
	window, windowSource := effectiveContextWindow(cfg)
	// Budget disabled when no window is resolvable OR TargetFraction is
	// the >= 1.0 "no constraint" sentinel OR the config was built
	// without ApplyDefaults (zero fraction) — the 2/3 rule alone governs.
	budgetTokens := 0.0
	if window > 0 && ccfg.TargetFraction > 0 && ccfg.TargetFraction < 1.0 {
		budgetTokens = float64(window) * ccfg.TargetFraction
	}
	summaryTokensAssumed := defaultSummaryTokensAssumed
	if ccfg.MaxSummaryTokens > 0 {
		summaryTokensAssumed = ccfg.MaxSummaryTokens
	}
	baseCut := cut
	cut = advanceCutForTokenBudget(chatMsgs, turns, cut, budgetTokens, perMsg, summaryTokensAssumed)
	projectionTokens := int(projectPostCompactionTokens(chatMsgs, turns, cut, perMsg, summaryTokensAssumed))

	// Pre-compaction context size for notices ("was ~X") and the
	// completion log: the last turn's REAL prompt tokens when a usage
	// row exists, else the chars/4 estimate over the live rows.
	contextBefore := int(perMsg * float64(len(dbMsgs)))
	contextBeforeBasis := estBasis
	if lastUsage != nil && lastUsage.PromptTokens > 0 {
		contextBefore = lastUsage.PromptTokens
		contextBeforeBasis = "usage"
	}

	trigger := inputs.Trigger
	if trigger == "" {
		trigger = "manual"
	}

	firstIdx := turns[1].start
	lastIdx := turns[cut].end - 1
	if firstIdx < 1 || lastIdx < firstIdx || lastIdx >= len(dbMsgs) {
		return nil, ErrCompactionTooShort
	}
	firstArchivedID := dbMsgs[firstIdx].ID
	lastArchivedID := dbMsgs[lastIdx].ID
	archivedCount := lastIdx - firstIdx + 1

	originalSystemID := dbMsgs[0].ID
	preservedTail := dbMsgs[lastIdx+1:]
	// Highest live row id at snapshot time. The transaction rechecks this
	// before mutating anything (see the session-changed guard inside the
	// tx closure) to abort if AddMessage inserted rows mid-flight.
	snapshotMaxLiveID := dbMsgs[len(dbMsgs)-1].ID

	// Partition every non-system row into one of four buckets:
	//
	//   supersedeIDs:  rows whose SourceCompactionID is non-nil — they
	//                  were inserted as tail-copies by a prior compaction
	//                  and represent content already covered by an earlier
	//                  summary. Marking them archived would inflate the
	//                  user-visible archived count and clutter the history
	//                  viewer with the same content appearing multiple
	//                  times. Mark them superseded=true so they vanish
	//                  from every user-facing surface.
	//
	//                  These can appear in EITHER the archived range OR
	//                  the preserved tail (they're rows like any other
	//                  in dbMsgs); we treat them uniformly by id.
	//
	//   priorSummaryIDs: untagged rows BEFORE firstIdx. In a healthy
	//                  post-compaction session this bucket contains
	//                  exactly the prior compaction's summary row
	//                  (index 1): live history is [freshSys, summary,
	//                  tail-copies...], firstIdx = turns[1].start = 2,
	//                  and the summary row at index 1 is neither in the
	//                  archived slice nor in the preserved tail. They are
	//                  prior summary material — fed to the summarizer so
	//                  the rolling-summary chain ACCUMULATES, and
	//                  archived (not superseded) so the history viewer
	//                  keeps them as real archived records.
	//
	//                  BUG HISTORY: this loop's old comment claimed
	//                  tailRegularIDs covered "(lastIdx..end]" — but the
	//                  loop starts at i=1, so untagged rows before
	//                  firstIdx (the prior summary!) used to fall into
	//                  tailRegularIDs: archived as fresh material, never
	//                  fed to the summarizer, never re-inserted as live.
	//                  Every compaction after the first silently
	//                  destroyed the accumulated summary.
	//
	//   archivedRangeRegularIDs: rows in [firstIdx..lastIdx] without
	//                  SourceCompactionID set — fresh material that
	//                  this compaction is summarizing. Archive normally.
	//
	//   tailRegularIDs: rows in (lastIdx..end] without SourceCompactionID
	//                  set — fresh material we're keeping as live history.
	//                  Archive (so we can re-insert fresh copies) and
	//                  re-tag the new copies as tail-copies of THIS
	//                  compaction.
	//
	// archivedNonSupersededCount is what we report to the user as the
	// "real" archived count for this event; superseded rows are deliberately
	// excluded from CompactionResult.ArchivedCount. Prior summary rows are
	// excluded too, for the same reason as superseded rows: the count
	// reports genuinely-new material archived by THIS event.
	var supersedeIDs, archivedRangeRegularIDs, tailRegularIDs, priorSummaryIDs []int64
	var priorSummaryMsgs []ChatMessage
	for i := 1; i < len(dbMsgs); i++ {
		m := dbMsgs[i]
		if m.SourceCompactionID != nil {
			supersedeIDs = append(supersedeIDs, m.ID)
			continue
		}
		if i < firstIdx {
			priorSummaryIDs = append(priorSummaryIDs, m.ID)
			priorSummaryMsgs = append(priorSummaryMsgs, chatMsgs[i])
			continue
		}
		if i <= lastIdx {
			archivedRangeRegularIDs = append(archivedRangeRegularIDs, m.ID)
		} else {
			tailRegularIDs = append(tailRegularIDs, m.ID)
		}
	}
	archivedNonSupersededCount := len(archivedRangeRegularIDs)

	// Degenerate-case refusal: when the 2/3 cut lands entirely on
	// tail-copies from the prior compaction, archivedNonSupersededCount
	// is 0 and the event is pure churn — it would re-summarize
	// already-summarized tail content, burning a summarizer call and
	// degrading the rolling summary's quality for zero benefit. Checked
	// here (after the partition, before the summarizer) so no API cost
	// is wasted. The first compaction on a session can never hit this:
	// no rows carry SourceCompactionID yet, so the archived range always
	// contains at least one regular row.
	if archivedNonSupersededCount == 0 {
		logger.Info("refusing compaction: no new messages since the last compaction",
			"session", inputs.SessionID,
			"superseded", len(supersedeIDs),
			"prior_summaries", len(priorSummaryIDs))
		return nil, ErrCompactionNothingNew
	}

	// Which summarizer request shape this compaction sends (the
	// prefix_cache cascade — see prefixCacheEnabled). Logged on the trigger
	// line so the shape is on record even when the call fails.
	summarizerMode := summarizerRequestFlattened
	if prefixCacheEnabled(cfg) {
		summarizerMode = summarizerRequestPrefix
	}

	// The user-message knobs belong to the flattened request only (see
	// callSummarizer). Under the prefix summarizer they would be a silent
	// no-op, and the project WARNs on inert config: an admin who set them
	// is told why nothing changed. Trimmed here, once — the only place the
	// two values are read — so whitespace reads as unset everywhere.
	userPrompt := flattenedUserPrompt{
		Intro: strings.TrimSpace(ccfg.UserPromptTemplate),
		Extra: strings.TrimSpace(ccfg.UserPromptExtra),
	}
	if summarizerMode == summarizerRequestPrefix && (userPrompt.Intro != "" || userPrompt.Extra != "") {
		logger.Warn("[compaction] user_prompt_template and user_prompt_extra apply only to the flattened summarizer request; this session compacts with the prefix_cache summarizer, which ignores them (set prefix_cache = false to use them)",
			"session", inputs.SessionID, "service", cfg.Service, "model", cfg.Model,
			"summarizer_request", summarizerMode)
	}

	// Full-information trigger log — everything the sizing decision had
	// available, emitted before the summarizer call spends anything. This
	// is the "why did it compact like THIS" record: trigger, scale
	// (live messages/turns), both cuts, the budget math and its inputs
	// (window source, per-message estimate basis, assumed summary size),
	// dave's own neutral token count of the next-request payload
	// (our_token_count/our_encoding/our_exact/image_parts — diff against
	// last_prompt_tokens to attribute provider accounting divergence)
	// plus the tool definitions riding on the same request
	// (tools/tool_tokens — informational in the LOG: display and
	// diffing; the de-biased perMsg feeding the budget above is
	// computed from toolTokens, but the projection itself stays
	// message-only per the reconciliation note),
	// the post-compaction projection evaluated at the FINAL cut (the
	// value the advancement loop optimized against; compare it with
	// budget_tokens for the achieved margin, and with the completion
	// log's actual summary_tokens for assumed-vs-actual drift), and the
	// summarizer request shape about to be sent.
	triggerLogKV := []interface{}{
		"trigger", trigger,
		"summarizer_request", summarizerMode,
		"session", inputs.SessionID,
		"network", inputs.Network.Name,
		"channel", inputs.Channel,
		"nick", inputs.UserNick,
		"service", cfg.Service,
		"model", cfg.Model,
		"live_messages", len(dbMsgs),
		"live_turns", len(turns) - 1,
		"min_turns", ccfg.MinTurns,
		"base_cut", baseCut,
		"final_cut", cut,
		"tail_turns", len(turns) - 1 - cut,
		"archived_range_first", firstArchivedID,
		"archived_range_last", lastArchivedID,
		"context_window", window,
		"window_source", windowSource,
		"target_fraction", ccfg.TargetFraction,
		"budget_tokens", int(budgetTokens),
		"tokens_per_message", perMsg,
		"estimate_basis", estBasis,
		"our_token_count", ourCount.Tokens,
		"our_encoding", ourCount.Encoding,
		"our_exact", ourCount.Exact,
		"image_parts", ourCount.ImageParts,
		"tools", len(toolDefs),
		"tool_tokens", toolTokens,
		"summary_tokens_assumed", summaryTokensAssumed,
		"projection_tokens", projectionTokens,
		"max_summary_tokens", ccfg.MaxSummaryTokens,
	}
	if lastUsage != nil {
		// Last chat turn's own usage — the real number that tripped (or
		// would trip) the auto threshold. Omitted cleanly when the
		// session has no usage rows yet.
		triggerLogKV = append(triggerLogKV,
			"last_prompt_tokens", lastUsage.PromptTokens,
			"last_completion_tokens", lastUsage.CompletionTokens,
			"last_cached_tokens", lastUsage.CachedTokens,
			"last_reasoning_tokens", lastUsage.ReasoningTokens)
	}
	logger.Info("compaction triggered", triggerLogKV...)

	// The point of no return: every refusal that costs nothing is behind
	// us and the next step spends a summarizer call. Announce here (see
	// CompactSessionInputs.OnStarted) so an announcement always has a
	// real compaction behind it.
	if inputs.OnStarted != nil {
		inputs.OnStarted()
	}

	// Flattened-summarizer input: prior summary material FIRST, then the
	// newly archived range. The summary rows are RoleSystem rows whose
	// content already begins with "[CONVERSATION SUMMARY — covers N earlier
	// messages (#X–#Y)]", and callSummarizer's transcript builder renders
	// RoleSystem rows with a "[system] " role tag, so the transcript is
	// self-describing; the default prompt tells the model to carry a
	// leading prior summary forward and merge it. Built as an explicit
	// new slice to avoid aliasing surprises with chatMsgs sub-slices.
	// (The prefix shape needs none of this: it sends the live history
	// itself, so the prior summary rides along as the row it is.)
	summarizerInput := make([]ChatMessage, 0, len(priorSummaryMsgs)+int(lastIdx-firstIdx+1))
	summarizerInput = append(summarizerInput, priorSummaryMsgs...)
	summarizerInput = append(summarizerInput, chatMsgs[firstIdx:lastIdx+1]...)
	archivedSlice := stripImagesForSummary(summarizerInput)

	// Reuses the single ccfg snapshot from the top of CompactSession
	// (see the comment there) rather than re-reading config.Compaction.
	prompt := defaultCompactionPrompt
	if ccfg.PromptTemplate != "" {
		prompt = ccfg.PromptTemplate
	}

	var reply summarizerReply
	if summarizerMode == summarizerRequestPrefix {
		// The session's own request plus the instruction (see
		// callSummarizerPrefix): the entire live history — preserved tail
		// included — and, on the Responses API, the chain head the server
		// already holds the history through. session is non-nil here (the
		// load at the top returns early otherwise).
		in := prefixSummarizerInput{
			Chain:          chatMsgs,
			Prompt:         prompt,
			Tail:           chatMsgs[lastIdx+1:],
			PrevResponseID: chainableResponseID(cfg, session),
			Network:        inputs.Network,
			Channel:        inputs.Channel,
			UserNick:       inputs.UserNick,
		}
		if session.ConvID != nil {
			in.ConvID = *session.ConvID
		}
		reply, err = callSummarizerPrefix(ctx, cfg, in, inputs.SessionID, ccfg.MaxSummaryTokens)
	} else {
		reply, err = callSummarizer(ctx, cfg, prompt, archivedSlice, inputs.SessionID, ccfg.MaxSummaryTokens, userPrompt)
	}
	if err != nil {
		return nil, fmt.Errorf("summarizer call: %w", err)
	}
	summary, usage, durationMs := reply.Text, reply.Usage, reply.DurationMs
	if summary == "" {
		return nil, ErrCompactionEmptyResult
	}

	freshSystem := renderFreshSystemPrompt(cfg, inputs.Network, inputs.Client, inputs.Channel, inputs.UserNick, dbMsgs[0].Content)

	summaryHeader := fmt.Sprintf(
		"[CONVERSATION SUMMARY — covers %d earlier messages (#%d–#%d)]\n\n",
		archivedCount, firstArchivedID, lastArchivedID,
	)
	summaryMessage := summaryHeader + summary

	pTok, cTok := 0, 0
	if usage != nil {
		pTok = int(usage.PromptTokens)
		cTok = int(usage.CompletionTokens)
	}

	// Log tripwire only — no behavior change. See summarySizeWarnRatio.
	// (The prefix summarizer's prompt is the WHOLE live history, not just
	// the archived range, so the same summary reads as a smaller ratio there
	// than in the flattened shape — the tripwire stays meaningful, just a
	// little less sensitive.)
	if ratio := summarySizeRatio(pTok, cTok); ratio >= summarySizeWarnRatio {
		logger.Warn("compaction summary unusually large",
			"session", inputs.SessionID,
			"prompt_tokens", pTok,
			"completion_tokens", cTok,
			"ratio", ratio)
	}

	// Live-history observability, computed from the same locals the
	// transaction below inserts: the fresh system row + the summary row +
	// the re-inserted preserved-tail copies. This mirrors EXACTLY what the
	// transaction makes live — the session-changed guard inside the tx
	// aborts if any other row arrived mid-flight, so on success there is
	// nothing else in live history. Prior-summary rows are excluded
	// because the tx archives them (they are folded into the new summary
	// instead of surviving as live rows).
	//
	// Token basis: countMessageTokens over those rows when a model is
	// configured (real tokenizer, or the o200k_base approximation for
	// unknown models — see tokencount.go), because the owner compares
	// these numbers against provider-reported usage; estimateTokens
	// (runes/4 over Content only) remains the no-model fallback.
	postLiveChat := make([]ChatMessage, 0, 2+len(preservedTail))
	postLiveChat = append(postLiveChat,
		ChatMessage{Role: RoleSystem, Content: freshSystem},
		ChatMessage{Role: RoleSystem, Content: summaryMessage},
	)
	for i := range preservedTail {
		postLiveChat = append(postLiveChat, messageFromDB(preservedTail[i]))
	}
	// Computed once, used twice: as the completion log's our_token_count
	// (dave's neutral count of the post-compaction payload — pairs with
	// the trigger log's pre-compaction count to bracket the event) and,
	// when a model is configured, as LiveTokensEst.
	postLiveCount := countMessageTokens(cfg.Model, replayReasoningFilter(postLiveChat, reasoningReplay(cfg), reasoningReplayFormat(cfg)))
	var liveTokensEst int
	if cfg.Model != "" {
		liveTokensEst = postLiveCount.Tokens
	} else {
		liveTokensEst = estimateTokens(freshSystem) + estimateTokens(summaryMessage)
		for i := range preservedTail {
			liveTokensEst += estimateTokens(preservedTail[i].Content)
		}
	}
	liveMessages := 2 + len(preservedTail)

	var result CompactionResult
	err = sm.db.Transaction(func(tx *gorm.DB) error {
		// DESIGN NOTE — optimistic session-changed guard. This must be the
		// FIRST statement in the closure (before the compaction row Create)
		// so nothing is mutated when we abort. Between the snapshot above
		// and this transaction, seconds may have elapsed inside
		// callSummarizer with zero coordination with AddMessage (the
		// per-session compactionMu only serializes compaction-vs-
		// compaction; maybeAutoCompact fires exactly when the user's next
		// message is most likely to arrive). A row inserted mid-flight
		// gets an autoincrement id above the snapshot's max but BELOW the
		// fresh system/summary/tail-copy rows this transaction is about to
		// insert — scrambling the live ORDER BY id ASC stream into
		// [user, assistant, system, summary, tail...]. From there the
		// next compaction's dbMsgs[0]-is-system assumption breaks, and
		// (post live-truncation removal, Oct 2026) the system row rides
		// mid-list to providers that hoist/merge system rows — the old
		// "TruncateHistory silently drops it" harm is gone, the ordering
		// harm remains. Compaction-
		// vs-compaction is already excluded by the TryLock, so only
		// concurrent AddMessage traffic can trip this guard — and once new
		// messages exist the summarizer result is stale anyway. Aborting
		// converts the silent corruption into a clean retry.
		var maxLiveID int64
		if err := tx.Model(&Message{}).
			Select("COALESCE(MAX(id), 0)").
			Where("session_id = ? AND archived = ?", inputs.SessionID, false).
			Scan(&maxLiveID).Error; err != nil {
			return fmt.Errorf("session-changed guard: %w", err)
		}
		if maxLiveID > snapshotMaxLiveID {
			return ErrCompactionSessionChanged
		}

		// Archive ordering matters: archive originals first so the only
		// non-archived rows for this session at the moment of new-row
		// insertion are the tail rows we are about to re-insert. Then
		// the new rows (fresh system + summary + tail copies) end up
		// ordered correctly by autoincrement id ASC.

		// 1. Create the compaction row up front (we'll fix
		//    SummaryMessageID after we insert the summary).
		comp := Compaction{
			SessionID:        inputs.SessionID,
			SummaryMessageID: 0,
			FirstArchivedID:  firstArchivedID,
			LastArchivedID:   lastArchivedID,
			ArchivedCount:    archivedCount,
			Service:          cfg.Service,
			Model:            cfg.Model,
			PromptTokens:     pTok,
			CompletionTokens: cTok,
			DurationMs:       durationMs,
			Trigger:          trigger,
		}
		if err := tx.Create(&comp).Error; err != nil {
			return fmt.Errorf("insert compaction: %w", err)
		}

		// 2. Archive original system message + the contiguous archived
		//    range. Within that range, rows tagged with SourceCompactionID
		//    (tail-copies inserted by a prior compaction) are marked
		//    superseded=true rather than counted as fresh archived
		//    material; their content is already covered by an earlier
		//    summary. Same for any tail-copies that happen to fall in
		//    the preserved tail. The genuinely-new rows in the preserved
		//    tail are archived normally so we can re-insert them as
		//    fresh tail-copies of THIS compaction.
		if err := archiveMessageByID(tx, originalSystemID, comp.ID); err != nil {
			return fmt.Errorf("archive original system: %w", err)
		}
		if len(archivedRangeRegularIDs) > 0 {
			if err := tx.Model(&Message{}).
				Where("id IN ?", archivedRangeRegularIDs).
				Updates(map[string]interface{}{"archived": true, "compaction_id": comp.ID}).Error; err != nil {
				return fmt.Errorf("archive range (regular): %w", err)
			}
		}
		// Prior summary rows archive like any other real archived material
		// (same UPDATE shape as above; superseded stays false): unlike
		// tail-copy ghosts they are the ONLY record of what earlier
		// compactions folded away, so the history viewer must keep showing
		// them. Their content lives on in the new summary produced by this
		// compaction (fed through the summarizer above).
		if len(priorSummaryIDs) > 0 {
			if err := tx.Model(&Message{}).
				Where("id IN ?", priorSummaryIDs).
				Updates(map[string]interface{}{"archived": true, "compaction_id": comp.ID}).Error; err != nil {
				return fmt.Errorf("archive prior summaries: %w", err)
			}
		}
		if len(tailRegularIDs) > 0 {
			if err := tx.Model(&Message{}).
				Where("id IN ?", tailRegularIDs).
				Updates(map[string]interface{}{"archived": true, "compaction_id": comp.ID}).Error; err != nil {
				return fmt.Errorf("archive tail (regular): %w", err)
			}
		}
		if err := markMessagesSupersededByIDs(tx, supersedeIDs, comp.ID); err != nil {
			return fmt.Errorf("supersede prior tail copies: %w", err)
		}

		// 3. Insert fresh system row first so it gets the smallest new id.
		freshSysRow := Message{
			SessionID: inputs.SessionID,
			Role:      RoleSystem,
			Content:   freshSystem,
		}
		if err := tx.Create(&freshSysRow).Error; err != nil {
			return fmt.Errorf("insert fresh system: %w", err)
		}

		// 4. Insert the summary RoleSystem row.
		summaryRow := Message{
			SessionID: inputs.SessionID,
			Role:      RoleSystem,
			Content:   summaryMessage,
		}
		if err := tx.Create(&summaryRow).Error; err != nil {
			return fmt.Errorf("insert summary: %w", err)
		}

		// 5. Re-insert preserved tail messages as fresh rows so they end
		//    up with ids strictly greater than the summary row, making
		//    the live history (ORDER BY id ASC, archived=false) come
		//    out in the correct logical order:
		//        [fresh system] → [summary] → [preserved tail]
		//    Each tail copy is tagged with SourceCompactionID = comp.ID
		//    so the NEXT compaction can identify it as a duplicate of
		//    already-summarized content and supersede it instead of
		//    archiving it as fresh material. See the partitioning logic
		//    above and the design note in AGENTS.md.
		compIDForTag := comp.ID
		for _, orig := range preservedTail {
			newRow := Message{
				SessionID:          inputs.SessionID,
				Role:               orig.Role,
				Content:            orig.Content,
				ToolCalls:          orig.ToolCalls,
				ToolCallID:         orig.ToolCallID,
				ReasoningContent:   orig.ReasoningContent,
				ReasoningSummary:   orig.ReasoningSummary,
				ReasoningDetails:   orig.ReasoningDetails,
				MultiContent:       orig.MultiContent,
				IsAsyncResult:      orig.IsAsyncResult,
				SourceCompactionID: &compIDForTag,
				// Tail copies keep their author (per-message
				// attribution survives compaction — see Message.UserID).
				UserID: orig.UserID,
			}
			if err := tx.Create(&newRow).Error; err != nil {
				return fmt.Errorf("re-insert tail: %w", err)
			}
		}

		// 6. Now patch the compaction row with the summary message id.
		if err := tx.Model(&Compaction{}).Where("id = ?", comp.ID).
			Update("summary_message_id", summaryRow.ID).Error; err != nil {
			return fmt.Errorf("update compaction summary id: %w", err)
		}

		// 7. Reset Responses API chain — see comments at responses.go and
		//    aiCmds.go's recovery path: previous_response_id refers to a
		//    server-side history that no longer matches our compacted
		//    local history, so we must drop it and resend full history on
		//    the next turn. response_model goes with it (the pair is
		//    always written/cleared together).
		if err := tx.Model(&Session{}).Where("id = ?", inputs.SessionID).
			Updates(map[string]interface{}{"response_id": nil, "response_model": nil}).Error; err != nil {
			return fmt.Errorf("reset response_id: %w", err)
		}

		result = CompactionResult{
			CompactionID: comp.ID,
			// ArchivedCount reports the user-meaningful archived count:
			// genuinely-new rows that this compaction archived. We
			// deliberately exclude superseded tail-copies from a prior
			// compaction so the user-facing notice doesn't claim to
			// have summarized content that was already summarized.
			ArchivedCount:    archivedNonSupersededCount,
			FirstArchivedID:  firstArchivedID,
			LastArchivedID:   lastArchivedID,
			SummaryMessageID: summaryRow.ID,
			PromptTokens:     pTok,
			CompletionTokens: cTok,
			DurationMs:       durationMs,
			// Observability mirrors (see the computation above and the
			// field docs on CompactionResult).
			SupersededCount:   len(supersedeIDs),
			PriorSummaryCount: len(priorSummaryIDs),
			LiveMessages:      liveMessages,
			LiveTokensEst:     liveTokensEst,
			ContextBefore:     contextBefore,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Completion log — assumed-vs-actual drift is one diff away:
	// summary_tokens_assumed (what the cut advancement budgeted against)
	// vs summary_tokens (what the summarizer actually produced), and
	// projection_tokens (the pre-call estimate) vs live_tokens_est (the
	// post-call reality over the inserted rows). our_token_count is
	// dave's own neutral count of exactly the live rows the transaction
	// inserted (same basis as the trigger log's pre-compaction
	// our_token_count — the pair brackets the compaction's effect). The
	// summarizer_log fields (summarizerLogKV) close the loop on the request
	// shape: cached_tokens vs prompt_tokens says whether the cache was hit.
	completionLogKV := []interface{}{
		"session", inputs.SessionID,
		"compaction", result.CompactionID,
		"archived", result.ArchivedCount,
		"prompt_tokens", result.PromptTokens,
		"completion_tokens", result.CompletionTokens,
		"duration_ms", result.DurationMs,
		"summary_tokens", result.CompletionTokens,
		"summary_tokens_assumed", summaryTokensAssumed,
		"projection_tokens", projectionTokens,
		"our_token_count", postLiveCount.Tokens,
		"superseded", result.SupersededCount,
		"prior_summaries", result.PriorSummaryCount,
		"live_messages", result.LiveMessages,
		"live_tokens_est", result.LiveTokensEst,
		"context_before_est", contextBefore,
		"context_before_basis", contextBeforeBasis,
		"trigger", trigger,
	}
	completionLogKV = append(completionLogKV, summarizerLogKV(summarizerMode, &reply)...)
	if budgetTokens > 0 {
		completionLogKV = append(completionLogKV,
			"budget_tokens", int(budgetTokens),
			"target_met", float64(result.LiveTokensEst) <= budgetTokens)
	}
	logger.Info("compacted session", completionLogKV...)
	return &result, nil
}

// ShouldAutoCompact decides whether an automatic compaction is warranted
// after the most recent turn. Returns false when the feature is disabled,
// the most recent usage is unknown, or no context-window value is available.
//
// Context-window cascade (command-first): effectiveContextWindow resolves
// the command's own context_window (chats.toml — the window varies per
// model more than per service) first, then the session's service
// ([services.<name>] context_window), then the global [compaction]
// context_window fallback. When none is set,
// auto-compaction stays off — one global number is wrong for every model
// but one when services mix context sizes (e.g. 8k local next to 200k
// cloud). The flags snapshot and the window snapshot are separate
// readConfig calls (the window resolver is shared with CompactSession's
// token-aware sizing); flags short-circuit FIRST so a disabled feature
// never depends on the window lookup at all.
func (sm *SessionManager) ShouldAutoCompact(sessionID int64, cfg AIConfig) bool {
	var ccfg CompactionConfig
	readConfig(func() { ccfg = config.Compaction })
	if !ccfg.Enabled || !ccfg.AutoEnabled {
		return false
	}
	last, err := getLastTurnUsageForSession(sessionID)
	if err != nil || last == nil {
		return false
	}
	if last.PromptTokens <= 0 {
		return false
	}
	contextWindow, _ := effectiveContextWindow(cfg)
	if contextWindow <= 0 {
		return false
	}
	threshold := float64(contextWindow) * ccfg.AutoThreshold
	return float64(last.PromptTokens) >= threshold
}

// compactionNoticeVars builds the placeholder map for a compaction notice.
//
// Number provenance — two DIFFERENT API calls are represented and must not
// be conflated:
//
//   - {count}, {tokens_in}, {tokens_out}, {summary_tokens}, {superseded},
//     {prior_summaries}, {live_messages}, {live_tokens_est},
//     {context_before}, {context_after}, {duration}: all come from THIS
//     compaction — its own summarizer call's usage and its
//     CompactionResult. {tokens_out} and {summary_tokens} are the same
//     number (the alias exists because "summary_tokens" reads clearer in
//     templates). {context_after} aliases {live_tokens_est} (post-
//     compaction live-history estimate); {context_before} is the
//     pre-compaction size carried on CompactionResult.ContextBefore —
//     the last chat turn's REAL prompt tokens when a usage row exists,
//     else a chars/4 estimate over the live rows.
//
//   - {prompt}, {completion}, {total}, {cached}, {reasoning}: the LAST
//     recorded TurnUsage for the session — i.e. the most recent CHAT API
//     call's usage (the one that tripped auto-compaction), which is a
//     different call entirely from the summarizer. TurnUsage rows are
//     written per API call, so on multi-call tool-loop turns {total} is
//     only the final call of that turn. These placeholders are kept
//     filled for backward compatibility with custom templates; the
//     DEFAULT templates no longer use them.
//
// Every placeholder always has a numeric value ("0" fallbacks) — they can
// never render empty.
func compactionNoticeVars(res *CompactionResult, sessionID int64) map[string]string {
	vars := map[string]string{
		"count":           fmt.Sprintf("%d", res.ArchivedCount),
		"tokens_in":       fmt.Sprintf("%d", res.PromptTokens),
		"tokens_out":      fmt.Sprintf("%d", res.CompletionTokens),
		"summary_tokens":  fmt.Sprintf("%d", res.CompletionTokens),
		"superseded":      fmt.Sprintf("%d", res.SupersededCount),
		"prior_summaries": fmt.Sprintf("%d", res.PriorSummaryCount),
		"live_messages":   fmt.Sprintf("%d", res.LiveMessages),
		"live_tokens_est": fmt.Sprintf("%d", res.LiveTokensEst),
		"context_before":  fmt.Sprintf("%d", res.ContextBefore),
		"context_after":   fmt.Sprintf("%d", res.LiveTokensEst),
		"duration":        fmt.Sprintf("%d", res.DurationMs),
		"prompt":          "0",
		"completion":      "0",
		"total":           "0",
		"cached":          "0",
		"reasoning":       "0",
	}
	if theDB != nil {
		if tu, err := getLastTurnUsageForSession(sessionID); err == nil && tu != nil {
			vars["prompt"] = fmt.Sprintf("%d", tu.PromptTokens)
			vars["completion"] = fmt.Sprintf("%d", tu.CompletionTokens)
			vars["total"] = fmt.Sprintf("%d", tu.PromptTokens+tu.CompletionTokens)
			vars["cached"] = fmt.Sprintf("%d", tu.CachedTokens)
			vars["reasoning"] = fmt.Sprintf("%d", tu.ReasoningTokens)
		}
	}
	return vars
}

// shouldRetryAutoCompaction reports whether an auto-compaction error
// deserves the single immediate retry. Deterministic refusals (InProgress,
// TooShort, NothingNew, NoSystemRow) never retry — an immediate re-run
// would hit the same guard. Everything else does: summarizer/transaction/
// load failures are often transient, and a session-changed abort will
// succeed on a fresh snapshot (it includes the rows that raced the first
// attempt).
func shouldRetryAutoCompaction(err error) bool {
	if err == nil {
		return false
	}
	return !errors.Is(err, ErrCompactionInProgress) &&
		!errors.Is(err, ErrCompactionTooShort) &&
		!errors.Is(err, ErrCompactionNothingNew) &&
		!errors.Is(err, ErrCompactionNoSystemRow)
}

// autoCompactionFailureNotice maps a FINAL auto-compaction error (after the
// retry also failed) to the user-facing notice text, fully error-styled.
// The wording mirrors the manual path's branch for the same error class —
// only sent when the compaction had announced itself (see
// CompactSessionInputs.OnStarted), so an announced compaction always
// reaches a user-visible outcome.
func autoCompactionFailureNotice(n NoticesConfig, err error) string {
	switch {
	case errors.Is(err, ErrCompactionSessionChanged):
		return errorMsg(n.Compaction.Changed)
	case errors.Is(err, ErrCompactionInProgress):
		return errorMsg(n.Compaction.InProgress)
	case errors.Is(err, ErrCompactionEmptyResult):
		return errorNotice(n.Compaction.Failed, map[string]string{"error": "summarizer returned empty content"})
	default:
		return errorNotice(n.Compaction.Failed, map[string]string{"error": err.Error()})
	}
}

// maybeAutoCompact is invoked at the end of a successful chat() turn. If the
// most recent turn's prompt token count crossed the configured threshold,
// it spawns runAutoCompaction in a goroutine using the same chat command's
// config — the auto-compaction worker announces itself when it actually
// begins (auto_started), retries once on real failures, and guarantees a
// user-visible outcome on every announced path (see runAutoCompaction).
// Unannounced skips stay log-only.
//
// Runs in its own goroutine so it never delays the user's reply. Best-effort
// — if the bot disconnects, the session is closed, or another compaction is
// already running, we silently skip.
func maybeAutoCompact(runner *chatRunner, cfg AIConfig, network Network, c *girc.Client, channel, userNick string) {
	if runner == nil || runner.sessionID == 0 {
		return
	}
	if !sessionMgr.ShouldAutoCompact(runner.sessionID, cfg) {
		return
	}
	go runAutoCompaction(runner.sessionID, network, channel, userNick, c, cfg)
}

// sendAutoCompactionNotice delivers one auto-compaction notice line to the
// channel. A package var (not a plain func) so tests can capture sends
// without a live IRC client — same pattern as connectMCPServerImpl.
var sendAutoCompactionNotice = func(c *girc.Client, channel, msg string) {
	if c == nil || !c.IsConnected() || msg == "" {
		return
	}
	c.Cmd.Message(channel, msg)
}

// runAutoCompaction is the auto-compaction worker behind maybeAutoCompact:
// announce-on-start (auto_started, fired via CompactSessionInputs.
// OnStarted — after the refusal guards, so it can never dangle), ONE
// immediate retry on real failures (no second announcement — the user
// already knows), and a user-visible outcome on every announced path:
// auto_notice on success, the failure notice when the retry also fails.
// Unannounced skips (TooShort/NothingNew/InProgress) stay silent, exactly
// as before this notice existed.
func runAutoCompaction(sessionID int64, network Network, channel, userNick string, c *girc.Client, cfg AIConfig) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	logger := newLogger("compaction.auto")

	announced := false
	inputs := CompactSessionInputs{
		SessionID: sessionID,
		Network:   network,
		Channel:   channel,
		UserNick:  userNick,
		Client:    c,
		Trigger:   "auto",
		OnStarted: func() {
			announced = true
			sendAutoCompactionNotice(c, channel,
				expandNotice(getNotices().Compaction.AutoStarted, nil))
		},
	}

	res, err := sessionMgr.CompactSession(ctx, inputs, cfg)
	if err != nil && shouldRetryAutoCompaction(err) {
		// One immediate retry, right away: transient summarizer failures
		// often clear instantly, and a session-changed abort succeeds on
		// the fresh snapshot (it includes the rows that raced us). No
		// re-announcement — the user already saw the start notice for
		// THIS compaction event.
		logger.Info("auto-compaction retrying after error", "session", sessionID, "error", err)
		inputs.OnStarted = nil
		res, err = sessionMgr.CompactSession(ctx, inputs, cfg)
	}

	if err != nil {
		if errors.Is(err, ErrCompactionSessionChanged) {
			// Expected under load: the user sent another message while
			// the summarizer was in flight and the transaction guard
			// aborted. Nothing is wrong — INFO, not WARN. The next
			// threshold crossing (or a manual `compact`) retries.
			logger.Info("auto-compaction aborted: session changed during compaction",
				"session", sessionID)
			// If this was the announced first attempt, the retry above
			// already ran; if the retry itself aborted, the notice below
			// closes the loop for the user.
		} else if !errors.Is(err, ErrCompactionInProgress) && !errors.Is(err, ErrCompactionTooShort) && !errors.Is(err, ErrCompactionNothingNew) {
			// ErrCompactionNoSystemRow lands here on purpose: it signals an
			// already-scrambled session, which IS unexpected and deserves a
			// WARN in the admin log.
			//
			// ErrCompactionNothingNew is also expected and silent: the
			// threshold tripped on the chat turn's prompt tokens (which
			// include the summary + tail), but no genuinely-new material
			// exists to compact yet. The next crossing retries.
			logger.Warn("auto-compaction failed", "session", sessionID, "error", err)
		}
		// Announced ⟹ the user was told a compaction is running, so a
		// silent failure would dangle the start notice. Not announced
		// (pre-guard skips and load errors) ⟹ log-only, as before.
		if announced {
			sendAutoCompactionNotice(c, channel,
				autoCompactionFailureNotice(getNotices(), err))
		}
		return
	}

	sendAutoCompactionNotice(c, channel,
		expandNotice(getNotices().Compaction.AutoNotice, compactionNoticeVars(res, sessionID)))
}
