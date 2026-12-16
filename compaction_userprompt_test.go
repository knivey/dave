package main

import (
	"os"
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

// TestCompactSession_FlattenedUserPromptKnobs drives the real flattened
// summarizer request: [compaction] user_prompt_template REPLACES the opening
// text of its USER message and user_prompt_extra is APPENDED after the
// transcript. The transcript itself and the SYSTEM message (the compaction
// prompt) are untouched.
func TestCompactSession_FlattenedUserPromptKnobs(t *testing.T) {
	const extra = "Keep every URL and error message verbatim."
	// The last transcript line the fixture's cut archives (rows 1–10).
	const lastLine = "[assistant] third answer"

	tests := []struct {
		name      string
		intro     string
		add       string
		wantIntro string
		wantExtra bool
	}{
		{"unset: built-in opening line, nothing appended", "", "", defaultTranscriptIntro, false},
		{"override: the opening line is replaced, the transcript still follows",
			"Summarize this IRC log for the bot's memory:", "", "Summarize this IRC log for the bot's memory:", false},
		{"append: instructions after the transcript, opening line unchanged",
			"", extra, defaultTranscriptIntro, true},
		{"both",
			"Summarize this IRC log:", extra, "Summarize this IRC log:", true},
		{"values are trimmed",
			"  Summarize this IRC log:  ", "  " + extra + "  ", "Summarize this IRC log:", true},
		{"whitespace-only override falls back to the built-in; whitespace-only extra is dropped",
			" \n ", "\t", defaultTranscriptIntro, false},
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
			user := decodeWireMessage(t, w.Messages[1]).Content
			assert.True(t, strings.HasPrefix(user, tt.wantIntro+"\n\n"),
				"the message opens with the intro and a blank line; opens with %q", opening(user))
			assert.Contains(t, user, "[user] first question", "the transcript still follows")
			if tt.wantExtra {
				assert.True(t, strings.HasSuffix(user, "\n\n"+extra+"\n"),
					"the extra instructions are the LAST thing in the message, after a blank line; ends with %q", ending(user))
				assert.Greater(t, strings.Index(user, extra), strings.Index(user, lastLine), "after the transcript's last line")
			} else {
				assert.True(t, strings.HasSuffix(user, lastLine+"\n"),
					"nothing appended — the message ends with the transcript; ends with %q", ending(user))
				assert.NotContains(t, user, "Keep every URL")
			}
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
		final := decodeWireMessage(t, w.Messages[len(w.Messages)-1]).Content
		assert.Equal(t, RoleUser, decodeWireMessage(t, w.Messages[len(w.Messages)-1]).Role)
		assert.NotContains(t, final, "Summarize this IRC log:")
		assert.NotContains(t, final, "Keep every URL")
		assert.Contains(t, final, defaultCompactionPrompt, "the compaction prompt itself still rides the prefix instruction")
	})
}

// opening returns the first line of s, for failure messages.
func opening(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ending returns the last line of s, for failure messages.
func ending(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
