package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	logxi "github.com/mgutz/logxi/v1"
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
user_prompt_template = "Summarize this IRC log:"
user_prompt_extra = "Keep every URL verbatim."
`, nil)
		defer os.RemoveAll(dir)

		cfg := loadConfigDirOrDie(dir)
		assert.Equal(t, "Summarize this IRC log:", cfg.Compaction.UserPromptTemplate)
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

// flattenedFixtureTranscript is the transcript part of the flattened USER
// message for setupPrefixCompaction's archived range (rows 1–10), exactly as
// callSummarizer's flattener renders it: role-tagged lines, an image part as
// "[image]", a tool-calling row as "{tool_calls: …}", a tool result as its
// own "[tool]" line. LITERAL on purpose — with the built-in opening line in
// front, this is the default request's user message pinned byte for byte.
const flattenedFixtureTranscript = "[user] first question\n" +
	"[assistant] first answer\n" +
	"[user] look at this [image]\n" +
	"[assistant]  {tool_calls: generate_image}\n" +
	"[tool] image url: https://img.example/1\n" +
	"[assistant] second answer\n" +
	"[user] third question\n" +
	"[assistant]  {tool_calls: generate_image}\n" +
	"[tool] image url: https://img.example/2\n" +
	"[assistant] third answer\n"

// TestCompactSession_FlattenedUserPromptKnobs drives the real flattened
// summarizer request and compares its USER message, whole, against the
// expected text: [compaction] user_prompt_template REPLACES the opening
// line, user_prompt_extra is APPENDED after the transcript with exactly one
// blank line before it, and the transcript and the SYSTEM message (the
// compaction prompt) are untouched.
func TestCompactSession_FlattenedUserPromptKnobs(t *testing.T) {
	// The built-in opening line as a literal: the unset rows compare the
	// whole message against it, so an edit to the constant — even a stray
	// space — fails here and not only in a reader's eye.
	const builtIn = "Conversation transcript to summarize:"
	assert.Equal(t, builtIn, defaultTranscriptIntro, "the built-in opening line")
	const extra = "Keep every URL and error message verbatim."

	tests := []struct {
		name      string
		intro     string
		add       string
		wantIntro string
		wantExtra string // "" = nothing appended
	}{
		{"unset: the built-in message, byte for byte", "", "", builtIn, ""},
		{"override: the opening line is replaced, the transcript still follows",
			"Summarize this IRC log for the bot's memory:", "", "Summarize this IRC log for the bot's memory:", ""},
		{"append: instructions after the transcript, one blank line before them",
			"", extra, builtIn, extra},
		{"both", "Summarize this IRC log:", extra, "Summarize this IRC log:", extra},
		{"values are trimmed", "  Summarize this IRC log:  ", "  " + extra + "  ", "Summarize this IRC log:", extra},
		{"whitespace-only override falls back to the built-in; whitespace-only extra is dropped",
			" \n ", "\t", builtIn, ""},
		{"a multi-line override puts its lines before the transcript",
			"Summarize this IRC log.\nLeave out the chatter:", "", "Summarize this IRC log.\nLeave out the chatter:", ""},
		{"a multi-line extra keeps its line breaks, after the transcript",
			"", "Keep every URL.\nKeep every error.", builtIn, "Keep every URL.\nKeep every error."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := setupPrefixCompaction(t, nil)
			configMu.Lock()
			config.Compaction.UserPromptTemplate = tt.intro
			config.Compaction.UserPromptExtra = tt.add
			configMu.Unlock()

			f.compact(t)

			w := decodeWireArrays(t, f.singleRawRequest(t))
			require.Len(t, w.Messages, 2, "still the two-message flattened request")
			assert.Equal(t, defaultCompactionPrompt, decodeWireMessage(t, w.Messages[0]).Content,
				"the SYSTEM message — the compaction prompt — is untouched")
			want := tt.wantIntro + "\n\n" + flattenedFixtureTranscript
			if tt.wantExtra != "" {
				want += "\n" + tt.wantExtra + "\n"
			}
			assert.Equal(t, want, decodeWireMessage(t, w.Messages[1]).Content, "the USER message, exactly")
		})
	}

	// The knobs are for the flattened request only: the prefix request's
	// final message is boundary explanation + compaction prompt, and does
	// not change shape.
	t.Run("the prefix request ignores both", func(t *testing.T) {
		f := setupPrefixCompaction(t, func(cfg *AIConfig, _ *Service) { cfg.PrefixCache = boolPtr(true) })
		configMu.Lock()
		config.Compaction.UserPromptTemplate = "Summarize this IRC log:"
		config.Compaction.UserPromptExtra = extra
		configMu.Unlock()

		f.compact(t)

		w := decodeWireArrays(t, f.singleRawRequest(t))
		final := decodeWireMessage(t, w.Messages[len(w.Messages)-1])
		assert.Equal(t, RoleUser, final.Role)
		assert.NotContains(t, final.Content, "Summarize this IRC log:")
		assert.NotContains(t, final.Content, "Keep every URL")
		assert.Contains(t, final.Content, defaultCompactionPrompt, "the compaction prompt itself still rides the prefix instruction")
	})
}

// userPromptInertWarn is how the compaction's WARN begins when the knobs are
// set on a session that compacts with the prefix summarizer.
const userPromptInertWarn = "[compaction] user_prompt_template and user_prompt_extra apply only to the flattened summarizer request"

// TestCompactSession_PrefixShapeWarnsWhenUserPromptKnobsAreSet: the knobs
// do nothing under the prefix summarizer, so the compaction says so — one
// WARN — instead of leaving an admin to wonder why their setting changed
// nothing. Nothing is logged when they are unset or whitespace-only, and
// nothing on the flattened shape, where they are in use.
func TestCompactSession_PrefixShapeWarnsWhenUserPromptKnobsAreSet(t *testing.T) {
	tests := []struct {
		name      string
		prefix    bool
		intro     string
		add       string
		wantWarns int
	}{
		{"prefix shape, override set", true, "Summarize this IRC log:", "", 1},
		{"prefix shape, extra set", true, "", "Keep every URL.", 1},
		{"prefix shape, both set: still one line", true, "Summarize this IRC log:", "Keep every URL.", 1},
		{"prefix shape, unset", true, "", "", 0},
		{"prefix shape, whitespace-only", true, " \n ", "\t", 0},
		{"flattened shape, both set: in use, no warning", false, "Summarize this IRC log:", "Keep every URL.", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := captureCompactionLog(t)
			f := setupPrefixCompaction(t, func(cfg *AIConfig, _ *Service) {
				if tt.prefix {
					cfg.PrefixCache = boolPtr(true)
				}
			})
			configMu.Lock()
			config.Compaction.UserPromptTemplate = tt.intro
			config.Compaction.UserPromptExtra = tt.add
			configMu.Unlock()

			f.compact(t)

			var warns []string
			for _, line := range strings.Split(buf.String(), "\n") {
				var rec struct {
					Level   string `json:"_l"`
					Message string `json:"_m"`
				}
				if json.Unmarshal([]byte(line), &rec) == nil && rec.Level == "WRN" && strings.HasPrefix(rec.Message, userPromptInertWarn) {
					warns = append(warns, line)
				}
			}
			assert.Len(t, warns, tt.wantWarns, "compaction WARNs that the knobs are ignored\nlog:\n%s", buf.String())
		})
	}
}

// captureCompactionLog redirects CompactSession's logger into a JSON buffer
// for the test and restores after. logxi.New builds a fresh stdout logger on
// every call, so the logger's constructor is the seam (newCompactionLogger —
// the connectMCPServerImpl pattern). Not safe under t.Parallel.
func captureCompactionLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := newCompactionLogger
	newCompactionLogger = func() logxi.Logger {
		l := logxi.NewLogger3(buf, "compaction", logxi.NewJSONFormatter("compaction"))
		l.SetLevel(logxi.LevelAll)
		return l
	}
	t.Cleanup(func() { newCompactionLogger = prev })
	return buf
}
