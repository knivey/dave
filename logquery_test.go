package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mkRow(cmd, nick, target, msg string, at time.Time) ircLog {
	return ircLog{Network: "testnet", Channel: "#chan", Command: cmd,
		Nick: nick, Target: target, Message: msg, CreatedAt: at}
}

func TestRenderLogLine(t *testing.T) {
	ts := time.Date(2026, 10, 8, 14, 2, 0, 0, time.Local)
	cases := []struct {
		name string
		row  ircLog
		want string
	}{
		{"privmsg", mkRow("PRIVMSG", "alice", "#chan", "hello", ts), "[14:02] <alice> hello"},
		{"action", mkRow("PRIVMSG", "alice", "#chan", "\x01ACTION waves\x01", ts), "[14:02] * alice waves"},
		{"notice", mkRow("NOTICE", "bob", "#chan", "fyi", ts), "[14:02] -bob- fyi"},
		{"topic", mkRow("TOPIC", "carol", "#chan", "new topic", ts), "[14:02] *** carol set topic: new topic"},
		{"kick", mkRow("KICK", "op", "dave2", "flooding", ts), "[14:02] *** op kicked dave2 (flooding)"},
		{"join", mkRow("JOIN", "alice", "#chan", "", ts), "[14:02] *** alice joined"},
		{"part reason", mkRow("PART", "alice", "#chan", "bye", ts), "[14:02] *** alice parted (bye)"},
		{"part bare", mkRow("PART", "alice", "#chan", "", ts), "[14:02] *** alice parted"},
		{"quit reason", mkRow("QUIT", "alice", "", "gone", ts), "[14:02] *** alice quit (gone)"},
		{"nick", mkRow("NICK", "old", "new", "", ts), "[14:02] *** old is now known as new"},
		{"mode", mkRow("MODE", "op", "#chan", "+o bob", ts), "[14:02] *** op set mode +o bob"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, renderLogLine(tc.row))
		})
	}
}

func TestBuildTranscriptLinesDaySeparators(t *testing.T) {
	d1 := time.Date(2026, 10, 7, 23, 59, 0, 0, time.Local)
	midnight := time.Date(2026, 10, 8, 0, 0, 0, 0, time.Local)
	d2 := time.Date(2026, 10, 8, 0, 1, 0, 0, time.Local)
	rows := []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "one", d1),
		mkRow("PRIVMSG", "b", "#chan", "two", midnight),
		mkRow("PRIVMSG", "c", "#chan", "three", d2),
	}
	lines := buildTranscriptLines(rows)
	var texts []string
	for _, l := range lines {
		texts = append(texts, l.text)
	}
	assert.Equal(t, []string{
		"--- 2026-10-07 ---",
		"[23:59] <a> one",
		"--- 2026-10-08 ---",
		"[00:00] <b> two",
		"[00:01] <c> three",
	}, texts)
	// separator lines carry no row pointer; message lines do
	assert.Nil(t, lines[0].row)
	assert.NotNil(t, lines[1].row)
	assert.Nil(t, lines[2].row, "boundary separator between the two days") // brief had NotNil on this index; idx 2 is the 10-08 separator per the expected-text assertion above
	assert.NotNil(t, lines[3].row)
}

func TestApplyTokenBudget(t *testing.T) {
	mk := func(n int) []transcriptLine {
		var out []transcriptLine
		for i := 0; i < n; i++ {
			out = append(out, transcriptLine{text: string(rune('a' + i)), row: &ircLog{ID: int64(i + 1)}})
		}
		return out
	}
	// count fn: 10 tokens per line
	count := func(string) int { return 10 }

	t.Run("under budget unchanged", func(t *testing.T) {
		kept, tokens, dropped := applyTokenBudget(mk(3), 100, count)
		assert.Len(t, kept, 3)
		assert.Equal(t, 30, tokens)
		assert.Equal(t, 0, dropped)
	})

	t.Run("over budget keeps newest", func(t *testing.T) {
		kept, tokens, dropped := applyTokenBudget(mk(5), 30, count)
		assert.Len(t, kept, 3, "newest 3 of 5 lines fit 30 tokens")
		assert.Equal(t, "c", kept[0].text)
		assert.Equal(t, "e", kept[len(kept)-1].text)
		assert.Equal(t, 30, tokens)
		assert.Equal(t, 2, dropped)
	})

	t.Run("budget smaller than newest line keeps one line (floor)", func(t *testing.T) {
		kept, tokens, dropped := applyTokenBudget(mk(4), 5, count)
		assert.Len(t, kept, 1, "never return an empty transcript")
		assert.Equal(t, "d", kept[0].text)
		assert.Equal(t, 10, tokens)
		assert.Equal(t, 3, dropped)
	})

	t.Run("empty input", func(t *testing.T) {
		kept, tokens, dropped := applyTokenBudget(nil, 100, count)
		assert.Empty(t, kept)
		assert.Equal(t, 0, tokens)
		assert.Equal(t, 0, dropped)
	})
}

func TestParseWindowDuration(t *testing.T) {
	ok := []struct {
		in   string
		want time.Duration
	}{
		{"90s", 90 * time.Second},
		{"45m", 45 * time.Minute},
		{"12h", 12 * time.Hour},
		{"2d", 48 * time.Hour},
		{"1d12h", 36 * time.Hour},
		{"2h30m", 150 * time.Minute},
	}
	for _, tc := range ok {
		t.Run("ok "+tc.in, func(t *testing.T) {
			got, valid := parseWindowDuration(tc.in)
			assert.True(t, valid)
			assert.Equal(t, tc.want, got)
		})
	}
	reject := []string{"24", "12x", "2w", "0h", "h2", "", "1.5h", "-3h", "summary"}
	for _, in := range reject {
		t.Run("reject "+in, func(t *testing.T) {
			_, valid := parseWindowDuration(in)
			assert.False(t, valid, "%q must stay focus text, never parse as a window", in)
		})
	}
}

func TestTokenCounterForModel(t *testing.T) {
	cnt := tokenCounterForModel("qwen3-32b") // unknown -> o200k approx
	assert.Positive(t, cnt("hello world"))
	assert.GreaterOrEqual(t, cnt(""), 0) // advisory per brief: empty string legitimately encodes to 0
	fallback := tokenCounterForModel("") // no model at all — still counts
	assert.Equal(t, 1, fallback("abcd")) // chars/4 fallback path may vary; just require sane
	_ = fallback
}

func TestApplyLogQueryDefaults(t *testing.T) {
	spec := &LogQuerySpec{}
	applyLogQueryDefaults(spec)
	assert.Equal(t, "24h", spec.Window)
	assert.Equal(t, 60000, spec.MaxTokens)
	assert.Equal(t, []string{"PRIVMSG", "NOTICE", "TOPIC", "KICK"}, spec.Events)

	set := &LogQuerySpec{Window: "1h", MaxTokens: 100, Events: []string{"PRIVMSG"}}
	applyLogQueryDefaults(set)
	assert.Equal(t, "1h", set.Window, "explicit values untouched")
	assert.Equal(t, 100, set.MaxTokens)
	assert.Equal(t, []string{"PRIVMSG"}, set.Events)
}

// TestLogQuerySpecWindowDuration pins the Window string resolver: the full
// parseWindowDuration grammar resolves, and anything else (including an
// empty string — the contract is "call after applyLogQueryDefaults") errors
// with a message naming the window.
func TestLogQuerySpecWindowDuration(t *testing.T) {
	ok := []struct {
		in   string
		want time.Duration
	}{
		{"24h", 24 * time.Hour},
		{"7d", 168 * time.Hour},
		{"1d12h", 36 * time.Hour},
		{"90m", 90 * time.Minute},
	}
	for _, tc := range ok {
		t.Run("ok "+tc.in, func(t *testing.T) {
			d, err := LogQuerySpec{Window: tc.in}.windowDuration()
			require.NoError(t, err)
			assert.Equal(t, tc.want, d)
		})
	}
	for _, in := range []string{"", "24", "12x", "-5h", "0h", "1.5h", "7w", "focus"} {
		t.Run("reject "+in, func(t *testing.T) {
			_, err := LogQuerySpec{Window: in}.windowDuration()
			require.Error(t, err, "%q must not resolve", in)
			assert.Contains(t, err.Error(), "window")
			assert.Contains(t, err.Error(), in)
		})
	}
}

// TestFetchChannelLogInvalidWindow pins the fetch-side defense in depth: a
// hand-built spec whose window fails to resolve errors clearly instead of
// being silently defaulted or scanning an unbounded range.
func TestFetchChannelLogInvalidWindow(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.Local)
	_, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "bogus"}, "testnet", "#chan", "#chan", "qwen3", now)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid window duration")
	assert.Contains(t, err.Error(), "bogus")
}

// TestRangeBounds pins the range-mode (tool from/to args) resolution: the
// "2006-01-02 15:04" server-local layout, to-defaults-to-now, and the three
// self-correcting errors.
func TestRangeBounds(t *testing.T) {
	now := time.Date(2026, 10, 12, 14, 0, 0, 0, time.Local)

	t.Run("from and to parse server-local", func(t *testing.T) {
		spec := LogQuerySpec{From: "2026-10-06 18:00", To: "2026-10-06 23:59"}
		from, to, err := spec.rangeBounds(now)
		require.NoError(t, err)
		assert.True(t, from.Equal(time.Date(2026, 10, 6, 18, 0, 0, 0, time.Local)), "got %v", from)
		assert.True(t, to.Equal(time.Date(2026, 10, 6, 23, 59, 0, 0, time.Local)), "got %v", to)
	})

	t.Run("to defaults to now", func(t *testing.T) {
		_, to, err := LogQuerySpec{From: "2026-10-06 18:00"}.rangeBounds(now)
		require.NoError(t, err)
		assert.True(t, to.Equal(now), "got %v", to)
	})

	t.Run("to without from errors", func(t *testing.T) {
		_, _, err := LogQuerySpec{To: "2026-10-06 23:59"}.rangeBounds(now)
		assert.ErrorContains(t, err, `"from"`)
	})

	t.Run("invalid formats error with the layout in the message", func(t *testing.T) {
		_, _, err := LogQuerySpec{From: "2026-10-06"}.rangeBounds(now)
		assert.ErrorContains(t, err, "2006-01-02 15:04")
		_, _, err = LogQuerySpec{From: "2026-10-06 18:00", To: "10/06 11pm"}.rangeBounds(now)
		assert.ErrorContains(t, err, "2006-01-02 15:04")
	})

	t.Run("from after to errors", func(t *testing.T) {
		_, _, err := LogQuerySpec{From: "2026-10-07 18:00", To: "2026-10-06 23:59"}.rangeBounds(now)
		assert.ErrorContains(t, err, "after")
	})

	t.Run("empty is window mode (no bounds, no error)", func(t *testing.T) {
		from, to, err := LogQuerySpec{}.rangeBounds(now)
		require.NoError(t, err)
		assert.True(t, from.IsZero() && to.IsZero())
	})
}

// TestFetchChannelLogFromRange pins range mode end to end: inclusive bounds
// filter rows, and an omitted to defaults to now.
func TestFetchChannelLogFromRange(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 12, 14, 0, 0, 0, time.Local)
	rows := []ircLog{
		mkRow("PRIVMSG", "before", "#chan", "too early", now.AddDate(0, 0, -6)),
		mkRow("PRIVMSG", "start", "#chan", "at from (inclusive)", time.Date(2026, 10, 6, 18, 0, 0, 0, time.Local)),
		mkRow("PRIVMSG", "mid", "#chan", "inside", time.Date(2026, 10, 6, 20, 0, 0, 0, time.Local)),
		mkRow("PRIVMSG", "end", "#chan", "at to (inclusive)", time.Date(2026, 10, 6, 23, 59, 0, 0, time.Local)),
		mkRow("PRIVMSG", "after", "#chan", "today", now.Add(-time.Hour)),
	}
	writeLogRows(t, dir, "2026-10", rows)

	res, err := fetchChannelLogFrom(dir, "monthly",
		LogQuerySpec{From: "2026-10-06 18:00", To: "2026-10-06 23:59"},
		"testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"--- 2026-10-06 ---",
		"[18:00] <start> at from (inclusive)",
		"[20:00] <mid> inside",
		"[23:59] <end> at to (inclusive)",
	}, res.Lines)

	// to omitted → defaults to now: the today row comes back in.
	resOpen, err := fetchChannelLogFrom(dir, "monthly",
		LogQuerySpec{From: "2026-10-12 10:00"},
		"testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"--- 2026-10-12 ---",
		"[13:00] <after> today",
	}, resOpen.Lines)

	// A past-only range must NOT walk to now's period file — the walk
	// ends at `to`, not `now` (Files is the observable pin: reverting the
	// walk to `now` would scan the extra period and list it here even
	// though the SQL `to` bound filters its rows).
	other := t.TempDir()
	writeLogRows(t, other, "2026-08", []ircLog{
		mkRow("PRIVMSG", "aug", "#chan", "august", time.Date(2026, 8, 15, 12, 0, 0, 0, time.Local)),
	})
	writeLogRows(t, other, "2026-10", []ircLog{
		mkRow("PRIVMSG", "oct", "#chan", "october", now.Add(-time.Hour)),
	})
	resPast, err := fetchChannelLogFrom(other, "monthly",
		LogQuerySpec{From: "2026-08-15 10:00", To: "2026-08-15 18:00"},
		"testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	require.Len(t, resPast.Files, 1)
	assert.Contains(t, resPast.Files[0], "2026-08", "only the range's period file is walked")
	assert.Equal(t, []string{
		"--- 2026-08-15 ---",
		"[12:00] <aug> august",
	}, resPast.Lines)
}

func writeLogRows(t *testing.T, dir, key string, rows []ircLog) {
	t.Helper()
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}
	db, err := lw.openDB(key)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()
	require.NoError(t, db.Create(&rows).Error)
}

func TestLogPeriodKeys(t *testing.T) {
	from := time.Date(2026, 9, 28, 12, 0, 0, 0, time.Local)
	to := time.Date(2026, 10, 2, 9, 0, 0, 0, time.Local)
	assert.Equal(t, []string{"2026-09", "2026-10"}, logPeriodKeys("monthly", from, to))
	assert.Equal(t, []string{"2026"}, logPeriodKeys("yearly", from, to))
	same := time.Date(2026, 10, 8, 1, 0, 0, 0, time.Local)
	assert.Equal(t, []string{"2026-10"}, logPeriodKeys("monthly", same, same.Add(time.Hour)))
}

func TestFetchChannelLogFiltersAndOrders(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 18, 0, 0, 0, time.Local)
	older := now.Add(-2 * time.Hour) // same period file
	rows := []ircLog{
		mkRow("PRIVMSG", "early", "#chan", "first", older),
		mkRow("JOIN", "noise", "#chan", "", older.Add(time.Minute)), // filtered by events
		mkRow("PRIVMSG", "late", "#chan", "second", now.Add(-time.Hour)),
		mkRow("PRIVMSG", "other", "#other", "wrong channel", now.Add(-30*time.Minute)),
		mkRow("PRIVMSG", "othernet", "#chan", "wrong network", now.Add(-30*time.Minute)),
	}
	// mkRow's 3rd arg is Target; the channel must be set explicitly on the
	// filtered row (mkRow hard-codes Channel "#chan").
	rows[3].Channel = "#other"
	rows[4].Network = "elsewhere"
	writeLogRows(t, dir, "2026-10", rows)

	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	// buildTranscriptLines always opens with a day separator (nil row).
	assert.Equal(t, []string{
		"--- 2026-10-08 ---",
		"[16:00] <early> first",
		"[17:00] <late> second",
	}, res.Lines)
	assert.False(t, res.Truncated)
	assert.Equal(t, 2, res.TotalLines)
	// SQLite round-trips timestamps in UTC; compare instants, not Location pointers.
	assert.True(t, res.FirstKept.Equal(older), "FirstKept: got %v want %v", res.FirstKept, older)
	assert.True(t, res.LastKept.Equal(now.Add(-time.Hour)), "LastKept: got %v want %v", res.LastKept, now.Add(-time.Hour))
}

func TestFetchChannelLogSpansMonthBoundary(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 1, 0, 30, 0, 0, time.Local)
	sept := time.Date(2026, 9, 30, 23, 0, 0, 0, time.Local)
	writeLogRows(t, dir, "2026-09", []ircLog{mkRow("PRIVMSG", "sep", "#chan", "september", sept)})
	writeLogRows(t, dir, "2026-10", []ircLog{mkRow("PRIVMSG", "oct", "#chan", "october", now.Add(-10*time.Minute))})

	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "2h"}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Len(t, res.Files, 2, "both period files must be queried")
	assert.Equal(t, []string{
		"--- 2026-09-30 ---",
		"[23:00] <sep> september",
		"--- 2026-10-01 ---",
		"[00:20] <oct> october",
	}, res.Lines)
}

func TestFetchChannelLogMatchesChannelCaseVariants(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.Local)
	rows := []ircLog{
		mkRow("PRIVMSG", "a", "#Chan", "typed casing", now.Add(-time.Hour)),
		mkRow("PRIVMSG", "b", "#chan", "join casing", now.Add(-30*time.Minute)),
	}
	// mkRow's 3rd arg is Target; the stored channel must carry mixed casing.
	rows[0].Channel = "#Chan"
	writeLogRows(t, dir, "2026-10", rows)

	// invoking event carried "#Chan"; normalized form is "#chan"
	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{}, "testnet", "#Chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, 2, res.TotalLines, "both casings of the channel must match")
}

func TestFetchChannelLogEmptyAndMissing(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.Local)
	// no files at all
	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, 0, res.TotalLines)
	assert.Empty(t, res.Lines)

	// file exists but window has nothing
	writeLogRows(t, dir, "2026-10", []ircLog{mkRow("PRIVMSG", "a", "#chan", "old", now.Add(-48*time.Hour))})
	res, err = fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "1h"}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, 0, res.TotalLines)
}

func TestFetchChannelLogTruncationMarker(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.Local)
	var rows []ircLog
	for i := 0; i < 50; i++ {
		rows = append(rows, mkRow("PRIVMSG", "u", "#chan", strings.Repeat("x", 100), now.Add(-time.Duration(50-i)*time.Minute)))
	}
	writeLogRows(t, dir, "2026-10", rows)

	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{MaxTokens: 200}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.True(t, res.Truncated)
	assert.Positive(t, res.DroppedLines)
	assert.NotEmpty(t, res.Lines)
	assert.Contains(t, res.Lines[0], "earlier lines omitted to fit the 200-token budget", "marker must be the first line")
	assert.Equal(t, 1, len(res.Files))
}

// TestTranscriptFetchCap pins the clamp at its boundaries: budget/5, kept
// inside [200, 20000]. Exactly at either bound stays there and one step
// outside is pulled back in; a non-positive budget (a hand-built spec that
// skipped its defaults) gets the FLOOR, never a zero or negative cap —
// fetchChannelLogFrom reads `FetchCap > 0` as "capped", so a negative one
// would silently be the full walk.
func TestTranscriptFetchCap(t *testing.T) {
	cases := []struct {
		budget int
		want   int
		why    string
	}{
		{999999, 20000, "the ceiling"},
		{100001, 20000, "one token past the ceiling's budget: still the ceiling"},
		{100000, 20000, "exactly the ceiling, which is also budget/5"},
		{99999, 19999, "one token under it: budget/5 applies"},
		{4000, 800, "the chat default: budget/5"},
		{1001, 200, "just above the floor's budget: already the floor"},
		{1000, 200, "exactly the floor, which is also budget/5"},
		{999, 200, "one token under it: the floor pulls 199 back up"},
		{500, 200, "well under it: the floor"},
		{1, 200, "a one-token budget: the floor"},
		{0, 200, "a zero budget: the floor"},
		{-5, 200, "a negative budget: the floor"},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("budget %d", tc.budget), func(t *testing.T) {
			assert.Equal(t, tc.want, transcriptFetchCap(tc.budget), tc.why)
		})
	}
	assert.Positive(t, transcriptFetchCap(0), "never a zero cap: that would read as the uncapped generator walk")
}

// TestFetchChannelLogIncludesNetworkScopedEvents: QUIT and NICK rows are
// logged with no channel, so they are in a channel transcript's scope only
// when the event filter names them — through the scope set's network arm.
// Both arms: the default event set keeps them out (unchanged behavior for
// transcripts that never asked), and naming either brings its rows in.
func TestFetchChannelLogIncludesNetworkScopedEvents(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	quit := mkRow("QUIT", "quitter", "", "gone", now.Add(-time.Hour))
	quit.Channel = "" // QUIT rows are network-scoped
	nick := mkRow("NICK", "old", "new", "", now.Add(-30*time.Minute))
	nick.Channel = "" // NICK rows too
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "hello", now.Add(-2*time.Hour)),
		quit,
		nick,
	})

	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h"}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{"--- 2026-10-08 ---", "[10:00] <a> hello"}, res.Lines,
		"the default event set keeps QUIT and NICK rows out of scope — unchanged behavior")

	res, err = fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h", Events: []string{"PRIVMSG", "QUIT"}}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{"--- 2026-10-08 ---", "[10:00] <a> hello", "[11:00] *** quitter quit (gone)"}, res.Lines,
		"naming QUIT brings the network-scoped row in")

	res, err = fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h", Events: []string{"PRIVMSG", "NICK"}}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{"--- 2026-10-08 ---", "[10:00] <a> hello", "[11:30] *** old is now known as new"}, res.Lines,
		"and so does naming NICK — without QUIT, and without the QUIT row")

	res, err = fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h", Events: []string{"NICK"}}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{"--- 2026-10-08 ---", "[11:30] *** old is now known as new"}, res.Lines,
		"the NICK arm alone: neither the channel's lines nor the QUIT row")
}

func TestFetchChannelLogNickFilter(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "alice", "#chan", "from alice", now.Add(-2*time.Hour)),
		mkRow("PRIVMSG", "Bob", "#chan", "from bob", now.Add(-time.Hour)),
	})
	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h", Nick: "bob"}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{"--- 2026-10-08 ---", "[11:00] <Bob> from bob"}, res.Lines, "nick filter, ASCII case-insensitive")
}

func TestFetchChannelLogFetchCapKeepsNewest(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	var rows []ircLog
	for i := 0; i < 50; i++ {
		rows = append(rows, mkRow("PRIVMSG", "u", "#chan", fmt.Sprintf("msg %02d", i), now.Add(-time.Duration(50-i)*time.Minute)))
	}
	fetch := func(t *testing.T, dir string, spec LogQuerySpec) *LogWindowResult {
		t.Helper()
		res, err := fetchChannelLogFrom(dir, "monthly", spec, "testnet", "#chan", "#chan", "qwen3", now)
		require.NoError(t, err)
		return res
	}

	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", rows)
	res := fetch(t, dir, LogQuerySpec{Window: "24h", MaxTokens: 100000, FetchCap: 10})
	assert.True(t, res.FetchCapped)
	assert.Equal(t, 10, res.TotalLines)
	assert.False(t, res.Truncated, "a roomy token budget: only the fetch cap clipped")
	assert.Equal(t, "[11:50] <u> msg 40", res.Lines[1], "chronological order is restored after the newest-first walk")
	assert.Equal(t, "[11:59] <u> msg 49", res.Lines[len(res.Lines)-1], "the newest row is kept")

	exact := t.TempDir() // exactly as many rows as the cap: nothing more exists
	writeLogRows(t, exact, "2026-10", rows[:10])
	res = fetch(t, exact, LogQuerySpec{Window: "24h", MaxTokens: 100000, FetchCap: 10})
	assert.False(t, res.FetchCapped, "the +1 probe row proved nothing was left")
	assert.Equal(t, 10, res.TotalLines)

	res = fetch(t, dir, LogQuerySpec{Window: "24h", MaxTokens: 100000}) // FetchCap 0: the legacy full walk
	assert.False(t, res.FetchCapped)
	assert.Equal(t, 50, res.TotalLines)
}

// TestFetchChannelLogFetchCapAcrossFiles pins the parts of the capped walk
// a single-file fixture cannot show (spec §6: files newest first, stopping
// at the cap): the cap must keep the newest rows of the RANGE, not of
// whichever file is walked first, and the +1 probe row may have to come
// from the NEXT file.
func TestFetchChannelLogFetchCapAcrossFiles(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	fetch := func(t *testing.T, dir string, spec LogQuerySpec) *LogWindowResult {
		t.Helper()
		res, err := fetchChannelLogFrom(dir, "monthly", spec, "testnet", "#chan", "#chan", "qwen3", now)
		require.NoError(t, err)
		return res
	}
	// Two period files inside the 48h window (from 2026-09-30 12:00): the
	// newest file holds 3 rows, the older one 5.
	newFixture := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		writeLogRows(t, dir, "2026-10", []ircLog{
			mkRow("PRIVMSG", "u", "#chan", "oct-a", time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)),
			mkRow("PRIVMSG", "u", "#chan", "oct-b", time.Date(2026, 10, 1, 11, 0, 0, 0, time.UTC)),
			mkRow("PRIVMSG", "u", "#chan", "oct-c", time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)),
		})
		var sept []ircLog
		for i := 1; i <= 5; i++ {
			sept = append(sept, mkRow("PRIVMSG", "u", "#chan", fmt.Sprintf("sep-%d", i), time.Date(2026, 9, 30, 12+i, 0, 0, 0, time.UTC)))
		}
		writeLogRows(t, dir, "2026-09", sept)
		return dir
	}

	t.Run("newest rows span two files", func(t *testing.T) {
		res := fetch(t, newFixture(t), LogQuerySpec{Window: "48h", MaxTokens: 100000, FetchCap: 6})
		assert.True(t, res.FetchCapped)
		assert.Equal(t, 6, res.TotalLines)
		assert.Equal(t, []string{
			"--- 2026-09-30 ---",
			"[15:00] <u> sep-3",
			"[16:00] <u> sep-4",
			"[17:00] <u> sep-5",
			"--- 2026-10-01 ---",
			"[10:00] <u> oct-a",
			"[11:00] <u> oct-b",
			"[12:00] <u> oct-c",
		}, res.Lines, "the newest 6 rows of the range, in chronological order (an oldest-file-first walk would keep sep-1..sep-5 + oct-c)")
	})

	t.Run("the probe row comes from the next file", func(t *testing.T) {
		// The newest file holds exactly the cap and an older file has more:
		// the walk must continue into the older file to learn that, or it
		// would report "not capped" over rows it never read.
		res := fetch(t, newFixture(t), LogQuerySpec{Window: "48h", MaxTokens: 100000, FetchCap: 3})
		assert.True(t, res.FetchCapped, "older rows in range exist — the header must disclose it")
		assert.Equal(t, 3, res.TotalLines)
		assert.Equal(t, []string{
			"--- 2026-10-01 ---",
			"[10:00] <u> oct-a",
			"[11:00] <u> oct-b",
			"[12:00] <u> oct-c",
		}, res.Lines)
	})
}

// TestFetchChannelLogNickFilterWithFetchCap: the nick filter applies BEFORE
// the cap, so the cap keeps the newest MATCHING rows of the range across
// files — a nick filter is not starved by other nicks' newer lines — and
// the kept rows come back chronological like any capped walk. (The cap
// tests above filter nothing; the nick-filter test above runs uncapped.)
func TestFetchChannelLogNickFilterWithFetchCap(t *testing.T) {
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "alice", "#chan", "oct noise 1", time.Date(2026, 10, 1, 13, 0, 0, 0, time.UTC)),
		mkRow("PRIVMSG", "bob", "#chan", "oct bob 1", time.Date(2026, 10, 1, 14, 0, 0, 0, time.UTC)), // id 2: bob's newest
		mkRow("PRIVMSG", "alice", "#chan", "oct noise 2", time.Date(2026, 10, 1, 15, 0, 0, 0, time.UTC)),
	})
	var sept []ircLog
	for i := 1; i <= 5; i++ {
		sept = append(sept, mkRow("PRIVMSG", "alice", "#chan", fmt.Sprintf("sep noise %d", i), time.Date(2026, 9, 30, 12+i, 0, 0, 0, time.UTC)))
	}
	sept = append(sept,
		mkRow("PRIVMSG", "Bob", "#chan", "sep bob 1", time.Date(2026, 9, 30, 18, 0, 0, 0, time.UTC)),
		mkRow("PRIVMSG", "BOB", "#chan", "sep bob 2", time.Date(2026, 9, 30, 19, 0, 0, 0, time.UTC)),
	)
	writeLogRows(t, dir, "2026-09", sept)

	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "48h", MaxTokens: 100000, Nick: "bob", FetchCap: 2}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.True(t, res.FetchCapped, "bob has a third, older line in range: the cap was reached on MATCHING rows")
	assert.Equal(t, []string{
		"--- 2026-09-30 ---",
		"[19:00] <BOB> sep bob 2",
		"--- 2026-10-01 ---",
		"[14:00] <bob> oct bob 1",
	}, res.Lines, "the newest two of bob's lines across both files, chronological — an unfiltered cap would have kept alice's")
	assert.Len(t, res.Files, 2, "the walk went on to the older file for bob's second line")
}

// TestFetchChannelLogCappedAndTruncated: the two fetch-side guards can fire
// on ONE fetch — the cap bounds the rows read, the token budget then bounds
// the lines kept — and the tool's header discloses BOTH. The cap tests and
// the truncation-marker test each show one guard alone; TestHandleChannel-
// LogQueryChatTurn shows the capped header from a stub. The second half is
// end to end: the real transcript tool against a log directory of the
// config's own, with the chat defaults (cap 800 for the 4,000-token budget).
func TestFetchChannelLogCappedAndTruncated(t *testing.T) {
	setupNoticesDefaults(t)
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	// 1,000 lines of ~10 tokens each, one a minute — 16h40m, all inside 24h.
	lines := func(base time.Time) []ircLog {
		rows := make([]ircLog, 1000)
		for i := range rows {
			rows[i] = mkRow("PRIVMSG", "u", "#chan", fmt.Sprintf("message number %d", i), base.Add(-time.Duration(1020-i)*time.Minute))
			rows[i].Channel = "#st"
		}
		return rows
	}

	t.Run("both guards fire on one fetch", func(t *testing.T) {
		dir := t.TempDir()
		makeLargePreUpgradeLog(t, dir, "2026-10", lines(now))
		res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h", MaxTokens: 4000, FetchCap: 800}, "testnet", "#St", "#st", "qwen3", now)
		require.NoError(t, err)
		assert.True(t, res.FetchCapped, "1,000 rows in range, 800 read")
		assert.True(t, res.Truncated, "800 lines of ~10 tokens do not fit a 4,000-token budget")
		assert.Equal(t, 800, res.TotalLines, "the cap bounds what was read and rendered")
		assert.Positive(t, res.DroppedLines)
		assert.Less(t, len(res.Lines), 800, "...and the budget bounds what was kept (the marker line included)")
		assert.Contains(t, res.Lines[0], "earlier lines omitted to fit the 4000-token budget", "the truncation marker leads the kept lines")
	})

	t.Run("the header discloses both", func(t *testing.T) {
		// On the real clock: the handler resolves its window from time.Now(),
		// and the walk reaches the rows through the current period's file.
		dir := t.TempDir()
		makeLargePreUpgradeLog(t, dir, time.Now().Format("2006-01"), lines(time.Now()))
		configMu.Lock()
		oldDir, oldRotation := config.Logging.Dir, config.Logging.Rotation
		config.Logging.Dir, config.Logging.Rotation = dir, "monthly"
		configMu.Unlock()
		t.Cleanup(func() {
			configMu.Lock()
			config.Logging.Dir, config.Logging.Rotation = oldDir, oldRotation
			configMu.Unlock()
		})
		cr := newChatLogToolTestRunner(t)
		result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{"window":"24h"}`))
		assert.Regexp(t, `^Channel activity for #st on testnet, last 1d0h \(\d+ of 800 lines \(\d+ dropped to fit the 4000-token budget\), \d+ tokens, covering \d\d:\d\d to \d\d:\d\d\) \(only the newest 800 lines of this range were read — use a narrower window for older lines\):\n`,
			result, "the budget truncation inside the counts, the fetch cap in its own clause")
		assert.Contains(t, result, "\n[... ", "...and the body leads with the truncation marker")
		assert.Positive(t, cr.logTokensUsed, "the kept lines are charged to the turn")
	})
}

// TestLogQuerySpecToolArgumentFields pins, at the type level, how the three
// tool-argument-only fields of LogQuerySpec stay out of config — which is
// NOT one mechanism for all three. Nick is never a config field at all
// (toml:"-": the decoder ignores a stray key; the handler sets it from the
// tool call). From and To are deliberately DECODABLE, so that a static
// range in [name.log] reaches validateLogQuerySpec, which rejects it loudly
// (TestLoadConfigDirRejectsLogRangeFields) — with toml:"-" it would be a
// silent ignore instead ("Loud rejection beats silent ignore", config.go).
func TestLogQuerySpecToolArgumentFields(t *testing.T) {
	st := reflect.TypeOf(LogQuerySpec{})
	nick, ok := st.FieldByName("Nick")
	require.True(t, ok)
	from, ok := st.FieldByName("From")
	require.True(t, ok)
	to, ok := st.FieldByName("To")
	require.True(t, ok)
	assert.Equal(t, "-", nick.Tag.Get("toml"), "never a config field: not even decodable")
	assert.Equal(t, "from", from.Tag.Get("toml"), "decodable on purpose: the load-time validator is what keeps it out of config")
	assert.Equal(t, "to", to.Tag.Get("toml"), "same")

	for _, spec := range []LogQuerySpec{{From: "2026-10-06 18:00"}, {To: "2026-10-06 18:00"}, {From: "2026-10-06 18:00", To: "2026-10-06 19:00"}} {
		err := validateLogQuerySpec(&spec, "summary")
		require.Error(t, err, "a config range is rejected at load: %+v", spec)
		assert.Contains(t, err.Error(), "log from/to are tool arguments (range mode), not config fields")
	}
	require.NoError(t, validateLogQuerySpec(&LogQuerySpec{Nick: "bob"}, "summary"),
		"a nick on a hand-built spec is the handler's business (the tool call), not a config error")
}
