package main

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfigDirCompactionUserPrompt: both knobs load from [compaction]
// and are absent by default — "" is what each one reads as "use the
// built-in".
func TestLoadConfigDirCompactionUserPrompt(t *testing.T) {
	t.Run("set", func(t *testing.T) {
		dir := createTestConfigDir(t, `
[compaction]
enabled = true
user_prompt_template = "Archive the earlier part of this conversation."
user_prompt_extra = "Keep every URL verbatim."
`, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, "Archive the earlier part of this conversation.", cfg.Compaction.UserPromptTemplate)
		assert.Equal(t, "Keep every URL verbatim.", cfg.Compaction.UserPromptExtra)
	})

	t.Run("unset", func(t *testing.T) {
		dir := createTestConfigDir(t, "[compaction]\nenabled = true\n", nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Empty(t, cfg.Compaction.UserPromptTemplate)
		assert.Empty(t, cfg.Compaction.UserPromptExtra)
	})
}

// TestLoadConfigDirPrefixCacheRemoved: the prefix_cache knob is gone — the
// session's-own-request summarizer is the only shape. Configs that still
// carry the key keep loading (unknown TOML keys are ignored, like other
// removed knobs), and no field of the three structs is mapped from it any
// more — checked by TOML tag, so a field renamed but still fed by
// prefix_cache would fail here.
func TestLoadConfigDirPrefixCacheRemoved(t *testing.T) {
	dir := createTestConfigDir(t, "[compaction]\nenabled = true\nprefix_cache = true\n", map[string]string{
		"services.toml": "[s]\nbaseurl = \"http://localhost:1\"\nprefix_cache = true\n",
		"chats.toml":    "[c]\nservice = \"s\"\nmodel = \"m\"\nprefix_cache = true\n",
	})
	defer os.RemoveAll(dir)

	cfg := loadConfigDirOrDie(dir)
	assert.True(t, cfg.Compaction.Enabled)
	require.Contains(t, cfg.Commands.Chats, "c", "the chat still loads")
	for name, ty := range map[string]any{"AIConfig": AIConfig{}, "Service": Service{}, "CompactionConfig": CompactionConfig{}} {
		typ := reflect.TypeOf(ty)
		for i := 0; i < typ.NumField(); i++ {
			assert.NotEqual(t, "prefix_cache", strings.Split(typ.Field(i).Tag.Get("toml"), ",")[0],
				"%s still maps a field from prefix_cache", name)
		}
	}
}

// fixtureBoundaryLines is dave's pair of boundary lines for the
// setupPrefixCompaction fixture: its cut preserves live rows 12–15, starting
// at the user message "fourth question".
const fixtureBoundaryLines = "- Summarize: everything before the user message that begins \"fourth question\".\n" +
	"- Kept verbatim, do not summarize or comment on it: the last 4 messages, starting with that user message."

// TestCompactSession_SummarizerUserPromptKnobs drives the real summarizer
// request and compares its FINAL message, whole, against the expected text:
// [compaction] user_prompt_template REPLACES the framing prose — the marker
// line above it and dave's two boundary lines below it stay — and
// user_prompt_extra is APPENDED after the summarization prompt, one blank
// line before it.
func TestCompactSession_SummarizerUserPromptKnobs(t *testing.T) {
	// The built-in framing prose as a literal: the unset rows compare the
	// whole message against it, so an edit to the constant — even a stray
	// space — fails here and not only in a reader's eye.
	const builtIn = "This conversation is being compacted. Summarize the EARLIER portion of it.\n" +
		"The most recent exchange is kept verbatim and is NOT part of the summary.\n" +
		"Any images in this conversation are visible to you, but the summary replaces them just like the text."
	assert.Equal(t, builtIn, defaultSummarizerFraming, "the built-in framing prose")
	const extra = "Keep every URL and error message verbatim."

	tests := []struct {
		name        string
		framing     string
		add         string
		wantFraming string
		wantExtra   string // "" = nothing appended
	}{
		{"unset: the built-in message, byte for byte", "", "", builtIn, ""},
		{"override: the framing prose is replaced; the marker and the boundary lines stay",
			"Archive the earlier part of this conversation for the bot's memory.", "",
			"Archive the earlier part of this conversation for the bot's memory.", ""},
		{"append: after the summarization prompt, one blank line before it",
			"", extra, builtIn, extra},
		{"both", "Archive it.", extra, "Archive it.", extra},
		{"values are trimmed", "  Archive it.  ", "  " + extra + "  ", "Archive it.", extra},
		{"whitespace-only values read as unset", " \n ", "\t", builtIn, ""},
		{"a multi-line override keeps its line breaks", "Line one.\nLine two.", "", "Line one.\nLine two.", ""},
		{"a multi-line extra keeps its line breaks, after the prompt",
			"", "Keep every URL.\nKeep every error.", builtIn, "Keep every URL.\nKeep every error."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := setupPrefixCompaction(t, nil)
			configMu.Lock()
			config.Compaction.UserPromptTemplate = tt.framing
			config.Compaction.UserPromptExtra = tt.add
			configMu.Unlock()

			f.compact(t)

			w := decodeWireArrays(t, f.singleRawRequest(t))
			// Everything before the last message is the session's own
			// request — pinned byte for byte by
			// TestCompactSession_SummarizerChatCompletionsRequest.
			require.Len(t, w.Messages, len(f.live)+1, "the session's request plus one final message")
			final := decodeWireMessage(t, w.Messages[len(w.Messages)-1])
			assert.Equal(t, RoleUser, final.Role)
			assert.Equal(t, wantFinal(tt.wantFraming, tt.wantExtra), final.Content, "the final message, exactly")
		})
	}
}

// TestCompactSession_SummarizerUserPromptKnobsResponses: the knobs reach the
// Responses API dialect too. One builder serves both, but the knobs travel
// through the request's input struct — a break that dropped them on only one
// dialect would otherwise pass the chat-completions test above.
func TestCompactSession_SummarizerUserPromptKnobsResponses(t *testing.T) {
	f := setupPrefixCompaction(t, func(cfg *AIConfig, _ *Service) { cfg.ResponsesAPI = true })
	configMu.Lock()
	config.Compaction.UserPromptTemplate = "Archive it."
	config.Compaction.UserPromptExtra = "Keep every URL."
	configMu.Unlock()

	f.compact(t)

	w := decodeWireArrays(t, f.singleRawRequest(t))
	require.NotEmpty(t, w.Input, "a Responses request carries input items")
	final := decodeWireMessage(t, w.Input[len(w.Input)-1])
	assert.Equal(t, RoleUser, final.Role)
	assert.Equal(t, wantFinal("Archive it.", "Keep every URL."), final.Content, "the final input item, exactly")
}

// wantFinal is the final message for the fixture: marker, framing, dave's
// boundary lines, the built-in compaction prompt, then any extra.
func wantFinal(framing, extra string) string {
	want := prefixSummarizerMarker + "\n\n" + framing + "\n\n" + fixtureBoundaryLines + "\n\n" + defaultCompactionPrompt
	if extra != "" {
		want += "\n\n" + extra
	}
	return want
}

// TestSummarizerConfig pins the one request's parameters: never streaming,
// no reasoning summaries, the session's own dialect and effort kept, and
// the max_summary_tokens cap written into the cap field the command already
// uses.
func TestSummarizerConfig(t *testing.T) {
	base := AIConfig{Service: "s", Model: "m", Streaming: true, ReasoningSummary: "detailed",
		ResponsesAPI: true, ReasoningEffort: "low", MaxTokens: 500, MCPs: []string{"img-mcp"}}

	got := summarizerConfig(base, 0)
	assert.False(t, got.Streaming, "a one-shot, non-streaming request")
	assert.Empty(t, got.ReasoningSummary, "reasoning summaries are never requested")
	assert.True(t, got.ResponsesAPI, "the session's own API dialect")
	assert.Equal(t, "low", got.ReasoningEffort, "the session's own reasoning effort")
	assert.Equal(t, "s", got.Service)
	assert.Equal(t, "m", got.Model)
	assert.Equal(t, 500, got.MaxTokens, "0 = inherit the command's cap")
	assert.Equal(t, 0, got.MaxCompletionTokens)
	assert.Nil(t, got.MCPs, "no tool set of its own — the tool definitions are attached by the caller")

	assert.Equal(t, 256, summarizerConfig(base, 256).MaxTokens, "the cap rides the legacy field when that is what the command uses")

	completion := base
	completion.MaxCompletionTokens = 900
	capped := summarizerConfig(completion, 256)
	assert.Equal(t, 256, capped.MaxCompletionTokens, "…and max_completion_tokens when the command sets it")
	assert.Equal(t, 500, capped.MaxTokens, "the legacy field is left alone beside it")
}
