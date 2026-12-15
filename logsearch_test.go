package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logxi "github.com/mgutz/logxi/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// searchOneFileIDs runs searchLogFile over one period file, all time, and
// returns the hit ids (newest first; nil when nothing matched).
func searchOneFileIDs(t *testing.T, dir, key string, channels []string, spec LogSearchSpec) []int64 {
	t.Helper()
	db := openTestLogHandle(t, dir+"/"+key+".db")
	hits, err := searchLogFile(db, "testnet", channels, spec, time.Time{}, false, time.Now().Add(time.Hour), 1000)
	require.NoError(t, err)
	var ids []int64
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	return ids
}

// sqlRecorder is a gorm logger that keeps every statement executed through
// its handle: gorm re-emits each one to the handle's logger via Trace — the
// hook the production gormLogxiLogger logs through, swapped the same way as
// quietSlowQueries (logindex_test.go).
type sqlRecorder struct {
	gormlogger.Interface
	statements []string
}

func (r *sqlRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	r.statements = append(r.statements, sql)
}

// searchOneFileUsesIndex runs the same search as searchOneFileIDs and
// reports, besides the hit ids, whether the statement consulted the trigram
// index. The results alone cannot show which path ran: the indexed and the
// scan statement return the same rows BY DESIGN, so a searchLogFile that
// never used the index is indistinguishable in its output. All-time, as
// here, the indexed statement is the FTS-DRIVEN form, which names the index
// in its MATCH clause just as the filter form does — and its join order is
// TestSearchStatementQueryPlan's to pin, not this helper's.
func searchOneFileUsesIndex(t *testing.T, dir, key string, channels []string, spec LogSearchSpec) ([]int64, bool) {
	t.Helper()
	db := openTestLogHandle(t, dir+"/"+key+".db")
	rec := &sqlRecorder{Interface: gormlogger.Discard}
	db.Config.Logger = rec
	hits, err := searchLogFile(db, "testnet", channels, spec, time.Time{}, false, time.Now().Add(time.Hour), 1000)
	require.NoError(t, err)
	require.NotEmpty(t, rec.statements, "gorm re-emits every executed statement to the handle's logger; nothing recorded means that hook changed")
	var ids []int64
	for _, h := range hits {
		ids = append(ids, h.ID)
	}
	for _, s := range rec.statements {
		if strings.Contains(s, logFTSTable+" MATCH") {
			return ids, true
		}
	}
	return ids, false
}

func explainLogSearch(t *testing.T, db *gorm.DB, sql string, args []any) string {
	t.Helper()
	var plan []struct{ Detail string }
	require.NoError(t, db.Raw("EXPLAIN QUERY PLAN "+sql, args...).Scan(&plan).Error)
	require.NotEmpty(t, plan)
	lines := make([]string, len(plan))
	for i, p := range plan {
		lines[i] = p.Detail
	}
	return strings.Join(lines, " | ")
}

func TestLogScopeChannels(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		norm   string
		events []string
		want   []string
	}{
		{"two spellings", "#Chan", "#chan", defaultLogEvents, []string{"#Chan", "#chan"}},
		{"QUIT adds the network arm", "#Chan", "#chan", []string{"PRIVMSG", "QUIT"}, []string{"#Chan", "#chan", ""}},
		{"NICK adds the network arm", "#c", "#c", []string{"NICK"}, []string{"#c", ""}},
		{"raw equals normalized: one entry", "#chan", "#chan", defaultLogEvents, []string{"#chan"}},
		{"raw unknown: normalized only", "", "#chan", defaultLogEvents, []string{"#chan"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, logScopeChannels(tc.raw, tc.norm, tc.events))
		})
	}
}

func TestEscapeLike(t *testing.T) {
	assert.Equal(t, `100\%`, escapeLike("100%"))
	assert.Equal(t, `under\_score`, escapeLike("under_score"))
	assert.Equal(t, `a\\b`, escapeLike(`a\b`))
}

// TestValidateLogSearchSpec calls the search's validator directly — the
// walk and handler tests reach it only through a search (or a refused one).
// It rejects only what can only be mistakes: limit and context are not its
// business (applyLogSearchDefaults maps zero and negative to the defaults),
// and a range mistake is left to searchRange, whose wording the model
// already knows from the transcript tool.
func TestValidateLogSearchSpec(t *testing.T) {
	const short = "is shorter than 3 characters and cannot use the search index — add a time range (window, or from/to) to scan a bounded period"
	cases := []struct {
		name    string
		spec    LogSearchSpec
		wantErr string // "" = valid
	}{
		{"the zero spec is a valid listing", LogSearchSpec{}, ""},
		{"a NUL byte in the query", LogSearchSpec{Query: "a\x00b"}, "query contains a NUL byte"},
		{"the NUL check comes before the event check", LogSearchSpec{Query: "a\x00b", Events: []string{"FOO"}}, "query contains a NUL byte"},
		{"a query under 3 code points with no range", LogSearchSpec{Query: "ab"}, `query "ab" ` + short},
		{"a query of exactly 3 code points needs no range", LogSearchSpec{Query: "abc"}, ""},
		{"3 code points of multi-byte text", LogSearchSpec{Query: "日本語"}, ""},
		{"a short query with a window is accepted", LogSearchSpec{Query: "ab", Window: "1h"}, ""},
		{"a short query with from/to is accepted", LogSearchSpec{Query: "ab", From: "2026-10-06 18:00"}, ""},
		{"a short query with only to is not rejected here: searchRange asks for from", LogSearchSpec{Query: "ab", To: "2026-10-06 18:00"}, ""},
		{"window together with from", LogSearchSpec{Window: "1h", From: "2026-10-01 00:00"}, "provide either window or from/to, not both"},
		{"window together with to", LogSearchSpec{Window: "1h", To: "2026-10-01 00:00"}, "provide either window or from/to, not both"},
		{"an unknown event", LogSearchSpec{Events: []string{"FOO"}}, `events: "FOO" is not a loggable IRC command (valid: ` + strings.Join(knownLogEventNames, ", ") + `)`},
		{"a known event beside an unknown one", LogSearchSpec{Events: []string{"QUIT", "PARTY"}}, `events: "PARTY" is not a loggable IRC command (valid: ` + strings.Join(knownLogEventNames, ", ") + `)`},
		{"event names are case-sensitive", LogSearchSpec{Events: []string{"quit"}}, `events: "quit" is not a loggable IRC command (valid: ` + strings.Join(knownLogEventNames, ", ") + `)`},
		{"zero limit and context are defaulted, not rejected", LogSearchSpec{Limit: 0, Context: 0}, ""},
		{"negative limit and context are defaulted, not rejected", LogSearchSpec{Limit: -5, Context: -3}, ""},
		{"a window that is not a duration is searchRange's to report", LogSearchSpec{Window: "12x"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateLogSearchSpec(&tc.spec)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.wantErr)
		})
	}
}

// TestValidateLogEvents calls the event validator directly (the handler
// tests reach it through a refused call): every known event alone and all of
// them together; an empty list is valid (applyLogSearchDefaults fills it);
// the first unknown name is reported with the whole valid list.
func TestValidateLogEvents(t *testing.T) {
	assert.NoError(t, validateLogEvents(nil))
	assert.NoError(t, validateLogEvents([]string{}))
	for _, ev := range knownLogEventNames {
		assert.NoError(t, validateLogEvents([]string{ev}), ev)
	}
	assert.NoError(t, validateLogEvents(knownLogEventNames))

	err := validateLogEvents([]string{"PRIVMSG", "PARTY", "QUIT"})
	assert.EqualError(t, err, `events: "PARTY" is not a loggable IRC command (valid: `+strings.Join(knownLogEventNames, ", ")+`)`)
	for _, ev := range knownLogEventNames {
		assert.Contains(t, err.Error(), ev, "the valid list names %s", ev)
	}
}

// TestApplyLogSearchDefaults calls the search's defaulting directly: a zero
// or negative limit becomes the default, a negative context 0 (which is the
// default context), an empty event list the transcript default set, a
// whitespace-only query "" (a listing); every explicit value is kept as
// given; and a second pass changes nothing.
func TestApplyLogSearchDefaults(t *testing.T) {
	defaulted := func(q string) LogSearchSpec {
		return LogSearchSpec{Query: q, Events: defaultLogEvents, Limit: defaultLogSearchLimit}
	}
	explicit := LogSearchSpec{Query: "needle", Nick: "bob", Events: []string{"QUIT"}, Window: "1h", Limit: 7, Context: 4}
	cases := []struct {
		name string
		in   LogSearchSpec
		want LogSearchSpec
	}{
		{"the zero spec", LogSearchSpec{}, defaulted("")},
		{"zero limit and context", LogSearchSpec{Query: "needle", Limit: 0, Context: 0}, defaulted("needle")},
		{"negative limit and context", LogSearchSpec{Limit: -5, Context: -3}, defaulted("")},
		{"explicit values are kept", explicit, explicit},
		{"a whitespace-only query is a listing", LogSearchSpec{Query: "  \t "}, defaulted("")},
		{"a query is otherwise kept verbatim", LogSearchSpec{Query: " needle "}, defaulted(" needle ")},
		{"an empty event list is the default set", LogSearchSpec{Events: []string{}}, defaulted("")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.in
			applyLogSearchDefaults(&spec)
			assert.Equal(t, tc.want, spec)
			again := spec
			applyLogSearchDefaults(&again)
			assert.Equal(t, spec, again, "idempotent")
		})
	}
}

// TestLogSearchSpecSearchRange calls the search's range resolver directly.
// No window and no from/to is ALL TIME — a zero from and hasStart false —
// which is also the shape an UNRESOLVABLE range returns, with its error: a
// caller that ignored the error would read "all time", never a half-resolved
// range. The grammar is the transcript tool's (queryBounds).
func TestLogSearchSpecSearchRange(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	local := func(s string) time.Time {
		tm, err := time.ParseInLocation(logRangeLayout, s, time.Local)
		require.NoError(t, err)
		return tm
	}
	zero := time.Time{}
	cases := []struct {
		name      string
		spec      LogSearchSpec
		wantFrom  time.Time
		wantTo    time.Time
		wantStart bool
		wantErr   string // "" = resolved
	}{
		{"no range is all time", LogSearchSpec{}, zero, now, false, ""},
		{"a window", LogSearchSpec{Window: "2h"}, now.Add(-2 * time.Hour), now, true, ""},
		{"a compound window", LogSearchSpec{Window: "1d12h"}, now.Add(-36 * time.Hour), now, true, ""},
		{"from and to", LogSearchSpec{From: "2026-10-06 18:00", To: "2026-10-06 23:59"}, local("2026-10-06 18:00"), local("2026-10-06 23:59"), true, ""},
		{"from alone: to is now", LogSearchSpec{From: "2026-10-06 18:00"}, local("2026-10-06 18:00"), now, true, ""},
		{"to without from", LogSearchSpec{To: "2026-10-06 23:59"}, zero, zero, false, `range query needs "from" (got only "to" "2026-10-06 23:59")`},
		{"from after to", LogSearchSpec{From: "2026-10-07 18:00", To: "2026-10-06 23:59"}, zero, zero, false, `"from" 2026-10-07 18:00 is after "to" 2026-10-06 23:59`},
		{"a window that is not a duration", LogSearchSpec{Window: "12x"}, zero, zero, false, `invalid window duration "12x" (expected e.g. "24h", "7d", "1d12h")`},
		{"an unparseable from", LogSearchSpec{From: "2026-10-06"}, zero, zero, false, `invalid "from" "2026-10-06" (expected date-time like "2006-01-02 15:04")`},
		{"an unparseable to", LogSearchSpec{From: "2026-10-06 18:00", To: "10/06 11pm"}, zero, zero, false, `invalid "to" "10/06 11pm" (expected date-time like "2006-01-02 15:04")`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			from, to, hasStart, err := tc.spec.searchRange(now)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				assert.True(t, from.Equal(tc.wantFrom), "from: got %v want %v", from, tc.wantFrom)
				assert.True(t, to.Equal(tc.wantTo), "to: got %v want %v", to, tc.wantTo)
				assert.Equal(t, tc.wantStart, hasStart)
				return
			}
			assert.EqualError(t, err, tc.wantErr)
			assert.True(t, from.IsZero() && to.IsZero(), "an unresolvable range returns zero bounds, got %v..%v", from, to)
			assert.False(t, hasStart)
		})
	}
}

// TestLogSearchSpecRangeLabel calls the header's range label directly: it
// is rendered from the RESOLVED bounds, so a from with no to labels the
// defaulted end, not an empty one.
func TestLogSearchSpecRangeLabel(t *testing.T) {
	from := time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC)
	to := from.Add(2 * time.Hour)
	assert.Equal(t, "all time", LogSearchSpec{}.rangeLabel(time.Time{}, to, false))
	assert.Equal(t, "last 2h0m", LogSearchSpec{Window: "2h"}.rangeLabel(from, to, true))
	assert.Equal(t, "last 1d12h", LogSearchSpec{Window: "1d12h"}.rangeLabel(from, from.Add(36*time.Hour), true))
	assert.Equal(t, "from 2026-10-06 18:00 to 2026-10-06 20:00", LogSearchSpec{From: "2026-10-06 18:00", To: "2026-10-06 20:00"}.rangeLabel(from, to, true))
	assert.Equal(t, "from 2026-10-06 18:00 to 2026-10-06 20:00", LogSearchSpec{From: "2026-10-06 18:00"}.rangeLabel(from, to, true),
		"to defaulted to now: the label carries the resolved bound")
}

func TestBuildLogSearchQueryShape(t *testing.T) {
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	scope := []string{"#chan"}

	// RANGED, indexed: the `IN (… MATCH …)` conjunct — the index as a
	// FILTER on a walk the range bounds (by design;
	// TestSearchStatementQueryPlan).
	sql, args := buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "needle", Events: defaultLogEvents}, from, true, to, true, 20)
	assert.Contains(t, sql, "channel IN ?")
	assert.Contains(t, sql, "created_at >= ?")
	assert.Contains(t, sql, "irc_logs_fts MATCH ?", "indexed and >=3 runes: the trigram conjunct")
	assert.Equal(t, `"needle"`, args[len(args)-2], "the MATCH arg is the quoted phrase")
	assert.Equal(t, 20, args[len(args)-1])
	assert.NotContains(t, sql, "WITH hits AS MATERIALIZED", "a ranged search keeps the filter form")
	assert.NotContains(t, sql, "CROSS JOIN")

	// ALL TIME, indexed: the FTS-DRIVEN form. The hit set is computed once
	// (AS MATERIALIZED) and CROSS JOIN fixes the join order, so the plan
	// cannot depend on statistics a period file does not have. The MATCH
	// phrase is the FIRST bound argument; every other filter is unchanged
	// and still applied.
	sql, args = buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "needle", Events: defaultLogEvents}, from, false, to, true, 20)
	assert.Contains(t, sql, "WITH hits AS MATERIALIZED")
	assert.Contains(t, sql, "CROSS JOIN")
	assert.Equal(t, `"needle"`, args[0], "the MATCH phrase is the first bound argument on the driven form")
	assert.Equal(t, []any{`"needle"`, "testnet", scope, defaultLogEvents, to, "%needle%", 20}, args,
		"then the remaining args in their existing order")
	for _, filter := range []string{
		"l.network = ?", "l.channel IN ?", "l.command IN ?", "l.created_at <= ?",
		`l.message LIKE ? ESCAPE '\'`, "ORDER BY l.created_at DESC, l.id DESC LIMIT ?",
	} {
		assert.Contains(t, sql, filter)
	}
	assert.NotContains(t, sql, "created_at >= ?", "all time: no lower bound")

	sql, args = buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "needle", Nick: "bob", Events: defaultLogEvents}, from, false, to, true, 20)
	assert.Contains(t, sql, "l.nick = ? COLLATE NOCASE", "the nick filter rides the driven form too")
	assert.Equal(t, []any{`"needle"`, "testnet", scope, defaultLogEvents, to, "bob", "%needle%", 20}, args)

	sql, _ = buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "ab", Events: defaultLogEvents}, from, true, to, false, 20)
	assert.NotContains(t, sql, "irc_logs_fts", "short query: plain scan")

	sql, _ = buildLogSearchQuery("testnet", scope, LogSearchSpec{Events: defaultLogEvents}, from, false, to, true, 20)
	assert.NotContains(t, sql, "LIKE")
	assert.NotContains(t, sql, "irc_logs_fts", "no query: a pure listing")
	assert.NotContains(t, sql, "created_at >= ?", "all time: no lower bound")

	sql, args = buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "needle", Nick: "bob", Events: defaultLogEvents}, from, true, to, true, 20)
	assert.Contains(t, sql, "nick = ? COLLATE NOCASE")
	assert.Equal(t, `"needle"`, args[len(args)-2], "the ranged form keeps the MATCH phrase where it was")
}

func TestSearchLogFileScopeAndFilters(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	rows := []ircLog{
		mkRow("PRIVMSG", "alice", "#chan", "needle one", ts),                          // 1
		mkRow("PRIVMSG", "bob", "#chan", "a NEEDLE two", ts.Add(time.Minute)),         // 2
		mkRow("PRIVMSG", "carol", "#other", "needle three", ts.Add(2*time.Minute)),    // 3
		mkRow("PRIVMSG", "alice", "#chan", "needle four", ts.Add(3*time.Minute)),      // 4
		mkRow("JOIN", "alice", "#chan", "needle noise", ts.Add(4*time.Minute)),        // 5
		mkRow("QUIT", "quitter", "", "gone needle", ts.Add(5*time.Minute)),            // 6
		mkRow("PRIVMSG", "alice", "#chan", "needle elsewhere", ts.Add(6*time.Minute)), // 7
	}
	// mkRow hard-codes Channel "#chan": set the stored channel explicitly.
	rows[2].Channel = "#other"
	rows[5].Channel = "" // QUIT rows are network-scoped
	rows[6].Network = "elsewhere"
	writeLogRows(t, dir, "2026-10", rows)
	scope := []string{"#chan", ""}

	assert.Equal(t, []int64{4, 2, 1}, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "needle"}),
		"newest first; this channel, this network, conversation events only; case-insensitive")
	assert.Equal(t, []int64{6}, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "needle", Events: []string{"QUIT"}}),
		"QUIT rows carry no channel and match through the network arm")
	assert.Equal(t, []int64{6, 4, 2, 1}, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "needle", Events: []string{"PRIVMSG", "QUIT"}}))
	assert.Equal(t, []int64{4, 1}, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "needle", Nick: "ALICE"}),
		"the nick filter is ASCII case-insensitive")
	assert.Equal(t, []int64{5}, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "needle", Events: []string{"JOIN"}}))
	assert.Nil(t, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "zzz"}))
}

// TestSearchLogFileEmptyScopeRunsNoStatement: an empty scope set matches
// nothing AND runs nothing. The walk decides a channel-less turn on its
// inputs before it gets here (searchChannelLogFrom; a scope set it builds
// is never empty), so the guard under test is searchLogFile's own defensive
// floor. "Nothing ran" is observed, not assumed: the handle's logger
// records every statement gorm executes (the searchOneFileUsesIndex
// recorder), and the same run against a real scope is the control that
// proves the recorder sees statements at all.
func TestSearchLogFileEmptyScopeRunsNoStatement(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", ctxRows(3, map[int]bool{2: true}))
	spec := LogSearchSpec{Query: "needle"}
	run := func(channels []string) ([]int64, []string) {
		db := openTestLogHandle(t, dir+"/2026-10.db")
		rec := &sqlRecorder{Interface: gormlogger.Discard}
		db.Config.Logger = rec
		hits, err := searchLogFile(db, "testnet", channels, spec, time.Time{}, false, time.Now().Add(time.Hour), 1000)
		require.NoError(t, err)
		var ids []int64
		for _, h := range hits {
			ids = append(ids, h.ID)
		}
		return ids, rec.statements
	}
	for _, tc := range []struct {
		name     string
		channels []string
	}{
		{"a nil scope", nil},
		{"an empty slice", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids, statements := run(tc.channels)
			assert.Empty(t, ids)
			assert.Empty(t, statements, "no statement ran — not even the index-marker read")
		})
	}
	ids, statements := run([]string{"#chan"})
	assert.Equal(t, []int64{2}, ids)
	assert.NotEmpty(t, statements, "the control: the recorder does see the statements of a real scope")
}

func TestSearchMatchesLiterally(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	msgs := []string{
		"100% sure", "under_score here", "underXscore there", "a NEAR( b", "AND OR NOT",
		`he said "hi" there`, "http://x/y?a:b", "plain",
		"1000 sure", // a wildcard % would reach it from the "100%" query
	}
	rows := make([]ircLog, len(msgs))
	for i, m := range msgs {
		rows[i] = mkRow("PRIVMSG", "u", "#chan", m, ts.Add(time.Duration(i)*time.Minute))
	}
	writeLogRows(t, dir, "2026-10", rows)
	scope := []string{"#chan"}

	cases := []struct {
		query string
		want  []int64
		why   string
	}{
		{"100%", []int64{1}, "% is literal, not a wildcard"},
		{"under_score", []int64{2}, "_ is literal: row 3 must not match"},
		{"NEAR(", []int64{4}, "FTS5 operator text stays literal"},
		{"AND", []int64{5}, "a bare boolean keyword is just text"},
		{`"hi"`, []int64{6}, "embedded double quote"},
		{"y?a:b", []int64{7}, "URL punctuation"},
		{"zzz", nil, "no match"},
	}
	// The same table on both paths. On the MARKED file the trigram conjunct
	// already excludes rows 3 and 9 for the escaped cases, so there an
	// UNescaped LIKE is never the decider and these cases cannot tell; on
	// the UNMARKED file LIKE is the only filter and escapeLike is
	// load-bearing — which is also what every query under 3 code points
	// and every not-yet-indexed file runs.
	for _, path := range []string{"indexed", "scan"} {
		if path == "scan" {
			unmarkLogSearchIndex(t, dir+"/2026-10.db")
		}
		for _, tc := range cases {
			t.Run(path+" "+tc.query, func(t *testing.T) {
				assert.Equal(t, tc.want, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query}), tc.why)
			})
		}
	}
}

func TestSearchIndexedAndScannedPathsAgree(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "needle one", ts),
		mkRow("PRIVMSG", "b", "#chan", "NEEDLE two", ts.Add(time.Minute)),
		mkRow("PRIVMSG", "c", "#chan", "nothing here", ts.Add(2*time.Minute)),
		mkRow("PRIVMSG", "d", "#chan", "find a needle in a haystack", ts.Add(3*time.Minute)), // id 4: a multi-word phrase
		mkRow("PRIVMSG", "e", "#chan", "caf\xe9 needle latine-1", ts.Add(4*time.Minute)),     // id 5: an invalid UTF-8 byte adjacent to the hit
	})
	scope := []string{"#chan"}
	// want is the ABSOLUTE answer per query, newest first, asserted on BOTH
	// paths: parity alone would also hold if the two paths returned nothing.
	cases := []struct {
		query string
		want  []int64
		why   string
	}{
		{"needle", []int64{5, 4, 2, 1}, "every row carrying the term"},
		{"NEEDLE", []int64{5, 4, 2, 1}, "ASCII case-insensitive"},
		{"one", []int64{1}, "3 code points: index path"},
		{"zzz", nil, "no match"},
		{"needle in a", []int64{4}, "a multi-word phrase is one window sequence"},
		{"\xe9 needle", []int64{5}, "an invalid UTF-8 byte inside the phrase: stored verbatim, read alike by LIKE and the trigram index"},
	}
	// Every indexed run happens while the file is still MARKED and every
	// scan after it is unmarked, and each run is checked for the path it
	// took: identical rows are the point of the index, so they cannot show
	// that it was used. The indexed runs here are ALL-TIME searches: they
	// take the FTS-driven statement (logSearchDrivenQuery), so this is also
	// the driven form's parity net against the LIKE scan — absolute answers
	// on both paths, not just agreement.
	for _, tc := range cases {
		ids, used := searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query})
		require.True(t, used, "query %q on a marked file consults the trigram index", tc.query)
		assert.Equal(t, tc.want, ids, "indexed, query %q: %s", tc.query, tc.why)
	}
	unmarkLogSearchIndex(t, dir+"/2026-10.db") // scan path: LIKE decides, the index is ignored
	for _, tc := range cases {
		ids, used := searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query})
		require.False(t, used, "query %q on an unmarked file scans", tc.query)
		assert.Equal(t, tc.want, ids, "scanned, query %q: %s", tc.query, tc.why)
	}
}

// TestSearchIndexNarrowsLikeDecides pins WHY the driven statement keeps its
// LIKE: the trigram index is only ever a SUPERSET of it. The tokenizer
// case-folds Unicode — É and é, Ω and ω — while SQLite's LIKE is
// case-insensitive for ASCII alone, which is the spec's definition of a
// match. So for "café" the index offers the "CAFÉ" row too, and LIKE is
// what removes it. No other fixture here tells the two apart (their rows
// agree on both), so dropping LIKE from the indexed statement changed no
// result anywhere else: the raw index answers are asserted first, to prove
// this fixture really is a superset case, then the search's answers on
// both paths — the marked file's are the FTS-driven statement's.
func TestSearchIndexNarrowsLikeDecides(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "CAF\u00c9 needle", ts),                     // id 1: É
		mkRow("PRIVMSG", "b", "#chan", "caf\u00e9 needle", ts.Add(time.Minute)),    // id 2: é
		mkRow("PRIVMSG", "c", "#chan", "\u03a9mega needle", ts.Add(2*time.Minute)), // id 3: Ω
		mkRow("PRIVMSG", "d", "#chan", "\u03c9mega needle", ts.Add(3*time.Minute)), // id 4: ω
	})
	db := openTestLogHandle(t, dir+"/2026-10.db")
	require.True(t, logSearchIndexed(db), "born marked: the indexed answers below come from the driven statement")
	assert.Equal(t, []int64{1, 2}, ftsMatchIDs(t, db, "caf\u00e9 needle"), "the index folds É and é together: a superset of LIKE")
	assert.Equal(t, []int64{3, 4}, ftsMatchIDs(t, db, "\u03c9mega"), "...and Ω and ω")
	scope := []string{"#chan"}

	cases := []struct {
		query string
		want  []int64
		why   string
	}{
		{"caf\u00e9 needle", []int64{2}, "the lowercase query does not return the É row"},
		{"CAF\u00c9", []int64{1}, "the uppercase query does not return the é row"},
		{"\u03c9mega needle", []int64{4}, "nor ω the Ω row"},
		{"\u03a9MEGA", []int64{3}, "nor Ω the ω row"},
		{"needle", []int64{4, 3, 2, 1}, "the ASCII term still finds every row, newest first"},
	}
	for _, tc := range cases {
		ids, used := searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query})
		require.True(t, used, "query %q on the marked file ran an indexed statement", tc.query)
		assert.Equal(t, tc.want, ids, "indexed, query %q: %s", tc.query, tc.why)
	}
	unmarkLogSearchIndex(t, dir+"/2026-10.db")
	for _, tc := range cases {
		assert.Equal(t, tc.want, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query}), "scanned, query %q: %s", tc.query, tc.why)
	}
}

func TestSearchMultibyteQueryUsesIndexAtThreeCodePoints(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "日本語 です", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)),
	})
	scope := []string{"#chan"}
	assert.Equal(t, []int64{1}, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "日本語"}), "3 code points: index path")
	assert.Equal(t, []int64{1}, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: "本語"}), "2 code points: scan path, still found")

	// Which path each one took — the rows above cannot show it.
	_, used := searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: "日本語"})
	assert.True(t, used, "3 code points on a marked file: the index-DRIVEN all-time statement runs — its MATCH clause names the index")
	_, used = searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: "本語"})
	assert.False(t, used, "2 code points have no trigram window: plain LIKE scan")
	unmarkLogSearchIndex(t, dir+"/2026-10.db")
	_, used = searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: "日本語"})
	assert.False(t, used, "3 code points on an UNMARKED file: the index is not trusted, plain LIKE scan")
}

// TestLogSearchUsesIndex calls the index decision directly. searchLogFile
// supplies the two facts — the query, and a function that reads whether the
// file is marked — and this predicate alone decides, so its boundary is
// pinned here rather than inferred from which statement a search ran: the
// floor is 3 CODE POINTS (never bytes — "éé" is 4 bytes and 2 code points,
// and stays off the index), inclusive; an empty query is a listing and never
// consults it; and no query shape can use the index of an unmarked file.
//
// The `reads` column pins LAZINESS: marked() is a function and is evaluated
// LAST, so the short-circuit keeps the marker from being read — not one
// statement — unless the query qualifies. A counting closure stands in for
// the read: never consulted for an ineligible query, exactly once for an
// eligible one (on an unmarked file too — that read is how the answer is
// known). The call site's own behavior is
// TestSearchLogFileReadsTheMarkerOnlyForAnEligibleQuery.
func TestLogSearchUsesIndex(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		marked bool
		want   bool
		reads  int // how many times marked() may be consulted
	}{
		{"empty query on a marked file: a listing", "", true, false, 0},
		{"empty query on an unmarked file", "", false, false, 0},
		{"2 ASCII code points", "ab", true, false, 0},
		{"3 ASCII code points: the floor is inclusive", "abc", true, true, 1},
		{"a long term", "needle in a haystack", true, true, 1},
		{"3 code points of CJK text (9 bytes)", "日本語", true, true, 1},
		{"3 emoji code points (12 bytes)", "🙂🙂🙂", true, true, 1},
		{"3 code points: a letter and two combining marks", "e\u0301\u0302", true, true, 1},
		{"2 code points: a letter and one combining mark", "e\u0301", true, false, 0},
		{"2 code points in 4 bytes (precomposed): counted in code points, not bytes", "\u00e9\u00e9", true, false, 0},
		{"3 code points in 6 bytes (precomposed)", "\u00e9\u00e9\u00e9", true, true, 1},
		{"a long term on an UNMARKED file", "needle", false, false, 1},
		{"3 code points on an unmarked file", "abc", false, false, 1},
		{"a multi-byte term on an unmarked file", "日本語", false, false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			consulted := 0
			marked := func() bool { consulted++; return tc.marked }
			assert.Equal(t, tc.want, logSearchUsesIndex(tc.query, marked))
			assert.Equal(t, tc.reads, consulted, "marked(): consulted exactly once once the query qualifies, never before")
		})
	}
}

// TestSearchLogFileReadsTheMarkerOnlyForAnEligibleQuery pins, at the call
// site, what the predicate's laziness buys: searchLogFile does not read the
// index marker — one statement on schema_meta — unless the query qualifies
// for the index. A listing and a sub-trigram query never read it; an
// eligible query reads it exactly once, on a marked file and on an unmarked
// one alike (the answer differs, the read does not). Observed through the
// statement recorder, with the hit counts as the control that each search
// really ran.
func TestSearchLogFileReadsTheMarkerOnlyForAnEligibleQuery(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", ctxRows(3, map[int]bool{2: true}))
	search := func(spec LogSearchSpec, from time.Time, hasStart bool) (hits, markerReads int) {
		db := openTestLogHandle(t, dir+"/2026-10.db")
		rec := &sqlRecorder{Interface: gormlogger.Discard}
		db.Config.Logger = rec
		rows, err := searchLogFile(db, "testnet", []string{"#chan"}, spec, from, hasStart, time.Now().Add(time.Hour), 1000)
		require.NoError(t, err)
		return len(rows), countStatements(rec.statements, "FROM schema_meta")
	}
	from := time.Now().Add(-2000 * time.Hour)

	hits, reads := search(LogSearchSpec{Events: []string{"PRIVMSG"}}, from, true)
	assert.Equal(t, 3, hits, "the listing ran: every row is a hit")
	assert.Equal(t, 0, reads, "a listing never reads the index marker")

	hits, reads = search(LogSearchSpec{Query: "pl"}, from, true) // 2 code points, inside a range: a scan
	assert.Equal(t, 2, hits, "the scan ran: both 'plain' rows")
	assert.Equal(t, 0, reads, "a sub-trigram query never reads the index marker")

	hits, reads = search(LogSearchSpec{Query: "needle"}, time.Time{}, false)
	assert.Equal(t, 1, hits)
	assert.Equal(t, 1, reads, "an eligible query reads the marker exactly once")

	unmarkLogSearchIndex(t, dir+"/2026-10.db")
	hits, reads = search(LogSearchSpec{Query: "needle"}, time.Time{}, false)
	assert.Equal(t, 1, hits, "the same row from the scan")
	assert.Equal(t, 1, reads, "an unmarked file: the marker is still read exactly once — that read is how the answer is known")
}

// TestSearchStatementQueryPlan pins the ACCESS PATH of the exact production
// statements — which loop the planner lets DRIVE each one — not merely that
// the index is "consulted": an `id IN (SELECT … MATCH …)` conjunct appears
// in the plan whether the index is the outer loop or a passive filter on a
// walk driven by something else, so "consults" cannot tell driver from
// filter (imgsite's TestTier3TrigramPrefilterPlan pattern).
//
// ALL-TIME, indexed — the FTS-driven form DRIVES. No range bounds this
// search, so it is the one the index exists for: the outer loop is the FTS
// table, each hit is one primary-key lookup, and the channel/time index is
// never read. Before this form, on an un-ANALYZEd period file (dave never
// runs ANALYZE), the planner drove the very same query from
// idx_irc_logs_channel_time — every index entry of the channel in the file —
// and used the FTS result as a passive filter (`CREATE BLOOM FILTER`): the
// index bought only the 5× its filter spared the LIKE (357 ms scanned, 71 ms
// filtered, 2.1 ms driven on the same file — logSearchDrivenQuery has the
// table), a fraction of what it can do.
//
// RANGED, indexed — the conjunct is a FILTER, by design, and only the weaker
// "consults" assertion applies: the range bounds the walk, and the driven
// form is O(term hits in the file), which loses for a common term in a
// narrow range.
//
// NOT indexed (an unmarked file, or a term under 3 code points) — the scan
// rides the (network, channel, created_at) index; never a bare table scan
// for a ranged query.
func TestSearchStatementQueryPlan(t *testing.T) {
	dir := t.TempDir()
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", needleRows(3, from))
	db := openTestLogHandle(t, dir+"/2026-10.db")
	scope := []string{"#chan"}
	spec := LogSearchSpec{Query: "needle", Events: defaultLogEvents}

	// EXPLAIN QUERY PLAN names a loop by the table's ALIAS, and the driven
	// form aliases irc_logs as `l` — so its primary-key probe reads
	// `SEARCH l USING …`.
	sql, args := buildLogSearchQuery("testnet", scope, spec, time.Time{}, false, from.Add(time.Hour), true, 20)
	plan := explainLogSearch(t, db, sql, args)
	t.Logf("all-time indexed plan (FTS-driven): %s", plan)
	assert.Contains(t, plan, "SEARCH l USING INTEGER PRIMARY KEY (rowid=?)", "the FTS table drives and each hit is one primary-key lookup into irc_logs: %s", plan)
	assert.NotContains(t, plan, "CREATE BLOOM FILTER", "the hit set is the driver, never a passive filter on another walk: %s", plan)
	assert.NotContains(t, plan, "idx_irc_logs_channel_time", "no plan line may ride the channel/time index: %s", plan)

	// Ranged, indexed: filter-only by design (the comment above says why).
	sql, args = buildLogSearchQuery("testnet", scope, spec, from, true, from.Add(time.Hour), true, 20)
	plan = explainLogSearch(t, db, sql, args)
	t.Logf("ranged indexed plan: %s", plan)
	assert.Contains(t, plan, logFTSTable+" VIRTUAL TABLE INDEX", "the trigram index must be consulted: %s", plan)

	sql, args = buildLogSearchQuery("testnet", scope, spec, from, true, from.Add(time.Hour), false, 20)
	plan = explainLogSearch(t, db, sql, args)
	t.Logf("scan plan: %s", plan)
	assert.NotContains(t, plan, logFTSTable)
	assert.Contains(t, plan, "USING INDEX idx_irc_logs_channel_time", "the scan must ride the channel/time index: %s", plan)
}

func blockIDs(b LogSearchBlock) []int64 {
	ids := make([]int64, len(b))
	for i, r := range b {
		ids[i] = r.row.ID
	}
	return ids
}

// hitIDs lists the hit rows' ids, walking blocks in order (so within one
// block they ascend by log position).
func hitIDs(blocks []LogSearchBlock) []int64 {
	var ids []int64
	for _, b := range blocks {
		for _, r := range b {
			if r.hit {
				ids = append(ids, r.row.ID)
			}
		}
	}
	return ids
}

var searchNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// searchTest runs a search over dir with a roomy budget, on a context that
// is never cancelled (the walk's ctx checks are TestSearchChannelLogCanceled*).
func searchTest(t *testing.T, dir string, spec LogSearchSpec) *LogSearchResult {
	t.Helper()
	res, err := searchChannelLogFrom(context.Background(), dir, spec, "testnet", "#chan", "#chan", "qwen3", 1_000_000, searchNow)
	require.NoError(t, err)
	return res
}

// ctxRows builds n consecutive #chan rows one minute apart; the 1-based
// positions in hits carry the search term.
func ctxRows(n int, hits map[int]bool) []ircLog {
	ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	rows := make([]ircLog, n)
	for i := range rows {
		msg := fmt.Sprintf("plain %d", i+1)
		if hits[i+1] {
			msg = fmt.Sprintf("needle %d", i+1)
		}
		rows[i] = mkRow("PRIVMSG", "u", "#chan", msg, ts.Add(time.Duration(i)*time.Minute))
	}
	return rows
}

// blockFrom builds a block over n rows one minute apart (ids 1..n), marking
// the given 0-based positions as hits.
func blockFrom(start time.Time, n int, hits ...int) LogSearchBlock {
	blk := make(LogSearchBlock, n)
	for i := 0; i < n; i++ {
		blk[i] = searchRow{row: ircLog{
			ID: int64(i + 1), Network: "testnet", Channel: "#chan", Command: "PRIVMSG", Nick: "u",
			Message: fmt.Sprintf("m%d", i+1), CreatedAt: start.Add(time.Duration(i) * time.Minute),
		}}
	}
	for _, h := range hits {
		blk[h].hit = true
	}
	return blk
}

func TestSearchChannelLogNewestFirstAndEarlyStop(t *testing.T) {
	dir := t.TempDir()
	sep := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	oct := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-09", []ircLog{mkRow("PRIVMSG", "a", "#chan", "needle sept", sep)})
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "b", "#chan", "needle oct 1", oct),
		mkRow("PRIVMSG", "c", "#chan", "needle oct 2", oct.Add(24*time.Hour)),
	})

	res := searchTest(t, dir, LogSearchSpec{Query: "needle", Limit: 1})
	assert.Equal(t, 1, res.Found)
	assert.Equal(t, 1, res.FilesWalked, "stopped in the newest file")
	assert.True(t, res.More, "the walk stopped at the limit")
	assert.Equal(t, []int64{2}, hitIDs(res.Blocks), "the newest hit")

	res = searchTest(t, dir, LogSearchSpec{Query: "needle", Limit: 10})
	assert.Equal(t, 3, res.Found)
	assert.Equal(t, 2, res.FilesWalked)
	assert.False(t, res.More)
	assert.Equal(t, "all time", res.Range)
	require.Len(t, res.Blocks, 2, "the two adjacent October hits form one block; September is the next")
	assert.Equal(t, []int64{1, 2}, blockIDs(res.Blocks[0]), "newest file first, chronological inside the block")
	assert.Equal(t, []int64{1}, blockIDs(res.Blocks[1]))
	assert.Equal(t, []int64{1, 2, 1}, hitIDs(res.Blocks), "ids are per file: the September hit is id 1 of 2026-09")
}

// TestSearchChannelLogLimitIsTotalAcrossFiles: each file's LIMIT is what is
// still owed (limit minus the hits already collected), so the walk never
// fetches more than limit hits in total — an older file with more matches
// than that contributes only its newest ones.
func TestSearchChannelLogLimitIsTotalAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	sep := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	oct := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", []ircLog{mkRow("PRIVMSG", "a", "#chan", "needle oct", oct)})
	var old []ircLog
	for i := 0; i < 5; i++ {
		old = append(old, mkRow("PRIVMSG", "b", "#chan", fmt.Sprintf("needle sept %d", i+1), sep.Add(time.Duration(i)*time.Minute)))
	}
	writeLogRows(t, dir, "2026-09", old)

	res := searchTest(t, dir, LogSearchSpec{Query: "needle", Limit: 3})
	assert.Equal(t, 3, res.Found, "never more than limit hits in total")
	assert.Equal(t, []int64{1, 4, 5}, hitIDs(res.Blocks),
		"the October hit, then only the two still owed from September — its newest, in log order inside their block")
	assert.Equal(t, 2, res.FilesWalked)
	assert.True(t, res.More, "the walk stopped at the limit")
	assert.Equal(t, 3, res.Shown, "a roomy budget: everything found is shown")
}

func TestSearchChannelLogRangeSkipsNonOverlappingFiles(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-08", []ircLog{mkRow("PRIVMSG", "a", "#chan", "needle aug", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC))})
	writeLogRows(t, dir, "2026-10", []ircLog{mkRow("PRIVMSG", "b", "#chan", "needle oct", time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC))})
	writeLogRows(t, dir, "2026-11", []ircLog{mkRow("PRIVMSG", "c", "#chan", "needle nov", time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC))})

	res := searchTest(t, dir, LogSearchSpec{Query: "needle", From: "2026-08-10 00:00", To: "2026-08-20 00:00"})
	assert.Equal(t, 1, res.Found)
	assert.Equal(t, 1, res.FilesWalked, "only August's file can hold the range")
	assert.Equal(t, "from 2026-08-10 00:00 to 2026-08-20 00:00", res.Range)

	res = searchTest(t, dir, LogSearchSpec{Query: "needle", Window: "2h"})
	assert.Equal(t, 0, res.Found, "the rows are months before now")
	assert.Equal(t, "last 2h0m", res.Range)
}

// TestSearchChannelLogRangeReachesBoundaryMisfiledRows: the writer files a
// flush batch under its FIRST entry's period, so a row from just across a
// period boundary can sit in the neighbouring file. overlapsRange widens a
// file's nominal period by logPeriodSlack on each side so a range touching
// that boundary still opens it — and by exactly that much: each arm is
// pinned one minute INSIDE the edge (found) and one minute PAST it (not
// found), so the slack's application is pinned to within a minute either
// way, and the constant itself is asserted exactly. In every case the range
// lies entirely OUTSIDE the file's own period; only the row's presence
// decides. (May–July: no DST transition in the common zones, so the
// wall-clock edges hold on every machine.)
func TestSearchChannelLogRangeReachesBoundaryMisfiledRows(t *testing.T) {
	assert.Equal(t, 24*time.Hour, logPeriodSlack, "the spec's exact value; the cases below pin how it is applied")
	// The 2026-06 file covers June 1 .. July 1; with the slack its reach is
	// May 31 00:00 .. July 2 00:00.
	cases := []struct {
		name     string
		at       time.Time // the misfiled row
		from, to string    // a range covering just that instant
		want     int       // hits found
		walked   int       // period files opened
	}{
		{"filed early: inside the slack edge", time.Date(2026, 7, 1, 23, 59, 0, 0, time.Local), "2026-07-01 23:59", "2026-07-02 00:00", 1, 1},
		{"filed early: one minute past the slack", time.Date(2026, 7, 2, 0, 1, 0, 0, time.Local), "2026-07-02 00:01", "2026-07-02 00:02", 0, 0},
		{"filed late: inside the slack edge", time.Date(2026, 5, 31, 0, 0, 0, 0, time.Local), "2026-05-31 00:00", "2026-05-31 00:01", 1, 1},
		{"filed late: one minute past the slack", time.Date(2026, 5, 30, 23, 58, 0, 0, time.Local), "2026-05-30 23:58", "2026-05-30 23:59", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeLogRows(t, dir, "2026-06", []ircLog{mkRow("PRIVMSG", "a", "#chan", "needle misfiled", tc.at)})

			res := searchTest(t, dir, LogSearchSpec{Query: "needle", From: tc.from, To: tc.to})
			assert.Equal(t, tc.want, res.Found, "a range %s..%s against a row filed in 2026-06", tc.from, tc.to)
			assert.Equal(t, tc.walked, res.FilesWalked, "a file outside the range (slack included) is never opened")
			if tc.want > 0 {
				assert.Equal(t, []int64{1}, hitIDs(res.Blocks))
			}
		})
	}
}

func TestSearchChannelLogNetworkScopedListingHasNoContext(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	rows := []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "chat before", ts),
		mkRow("QUIT", "quitter", "", "gone fishing", ts.Add(time.Minute)),
		mkRow("PRIVMSG", "a", "#chan", "chat after", ts.Add(2*time.Minute)),
		mkRow("NICK", "old", "new", "", ts.Add(3*time.Minute)), // 4: network-scoped too, and NOT a hit of any query below
	}
	rows[1].Channel = "" // QUIT rows are network-scoped
	rows[3].Channel = "" // NICK rows too
	writeLogRows(t, dir, "2026-10", rows)

	res := searchTest(t, dir, LogSearchSpec{Events: []string{"QUIT"}, Context: 3})
	require.Len(t, res.Blocks, 1)
	assert.Equal(t, []int64{2}, blockIDs(res.Blocks[0]), "a network-scoped hit gets no context")
	assert.Equal(t, "gone fishing", res.Blocks[0][0].row.Message)

	// Not even from a neighbouring network-scoped row that IS in the event
	// filter: context is a position in a channel's transcript, and a QUIT
	// has none. (Without the empty-channel guard the NICK row logged right
	// after the QUIT would be pulled in as the hit's after-context.)
	res = searchTest(t, dir, LogSearchSpec{Query: "gone", Events: []string{"QUIT", "NICK"}, Context: 3})
	require.Len(t, res.Blocks, 1)
	assert.Equal(t, []int64{2}, blockIDs(res.Blocks[0]), "the NICK row beside the QUIT (in scope for the events, not a hit) is not context")

	res = searchTest(t, dir, LogSearchSpec{Events: []string{"QUIT"}, Nick: "QuiTter", Context: 3})
	assert.Equal(t, []int64{2}, hitIDs(res.Blocks), "the nick filter is case-insensitive")

	res = searchTest(t, dir, LogSearchSpec{Events: []string{"PRIVMSG"}})
	assert.Equal(t, []int64{1, 3}, hitIDs(res.Blocks), "without QUIT/NICK in the event set the network row is out of scope")
}

func TestSearchContextMergesWindows(t *testing.T) {
	cases := []struct {
		name     string
		hits     map[int]bool
		want     [][]int64 // blocks, newest first
		quitAt   int       // 1-based position rewritten as a network-scoped QUIT row; 0 = none
		events   []string  // nil = the transcript default set
		ctxLines int       // lines of context; 0 = 1
	}{
		{"overlapping windows merge", map[int]bool{2: true, 4: true}, [][]int64{{1, 2, 3, 4, 5}}, 0, nil, 0},
		{"adjacent windows merge", map[int]bool{2: true, 5: true}, [][]int64{{1, 2, 3, 4, 5, 6}}, 0, nil, 0},
		{"a gap keeps blocks apart", map[int]bool{2: true, 6: true}, [][]int64{{5, 6, 7}, {1, 2, 3}}, 0, nil, 0},
		{"far-apart hits never fuse", map[int]bool{2: true, 8: true}, [][]int64{{7, 8}, {1, 2, 3}}, 0, nil, 0},
		{"a hit inside another hit's context is promoted", map[int]bool{3: true, 4: true}, [][]int64{{2, 3, 4, 5}}, 0, nil, 0},
		// Blocks from DIFFERENT scopes never merge. A network-scoped hit (a
		// QUIT: no channel) is a singleton with no position in the channel's
		// transcript, so the channel block's rows skip it — but its SPAN
		// straddles the QUIT's id, and the range test looks only at a
		// block's ends. Both directions, because the merge branches on which
		// block is older; then the same shape within ONE scope, as the
		// control: the span alone never kept two blocks apart.
		{"a network-scoped hit newer than the channel hit stays its own block", map[int]bool{3: true, 5: true}, [][]int64{{5}, {1, 2, 3, 4, 6}}, 5, []string{"PRIVMSG", "QUIT"}, 2},
		{"a network-scoped hit older than the channel hit stays its own block", map[int]bool{3: true, 5: true}, [][]int64{{2, 4, 5, 6, 7}, {3}}, 3, []string{"PRIVMSG", "QUIT"}, 2},
		{"the control: the same span in one scope still merges", map[int]bool{3: true, 5: true}, [][]int64{{1, 2, 3, 4, 5, 6, 7}}, 0, nil, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rows := ctxRows(8, tc.hits)
			if tc.quitAt > 0 {
				q := &rows[tc.quitAt-1]
				q.Command, q.Channel, q.Target = "QUIT", "", "" // network-scoped: no channel
			}
			writeLogRows(t, dir, "2026-10", rows)
			contextLines := tc.ctxLines
			if contextLines == 0 {
				contextLines = 1
			}
			res := searchTest(t, dir, LogSearchSpec{Query: "needle", Events: tc.events, Context: contextLines})
			require.Len(t, res.Blocks, len(tc.want))
			var wantHits []int64
			for pos, isHit := range tc.hits {
				if isHit {
					wantHits = append(wantHits, int64(pos))
				}
			}
			for i, want := range tc.want {
				assert.Equal(t, want, blockIDs(res.Blocks[i]), "block %d", i)
			}
			assert.ElementsMatch(t, wantHits, hitIDs(res.Blocks))
		})
	}
}

func TestSearchContextAtFileEdges(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", ctxRows(12, map[int]bool{1: true, 12: true}))
	res := searchTest(t, dir, LogSearchSpec{Query: "needle", Context: 3})
	require.Len(t, res.Blocks, 2)
	assert.Equal(t, []int64{9, 10, 11, 12}, blockIDs(res.Blocks[0]), "the last row has only before-context")
	assert.Equal(t, []int64{1, 2, 3, 4}, blockIDs(res.Blocks[1]), "the first row has only after-context")
	assert.Equal(t, []int64{12, 1}, hitIDs(res.Blocks))
}

// TestSearchContextWindowIsRowCountBound pins the context window at both
// edges and on both sides: logNeighborRows examines exactly logContextWindow
// ids on each side of a hit, so the in-scope line at id hit+logContextWindow
// (and at id hit−logContextWindow) is context and the one a single id
// further is not — whatever out-of-scope rows fill the ids between (here
// JOINs: in position, outside the event filter). A busy channel therefore
// does not cut the context off early, and the fetch stays row-count bounded.
// The noise counts are LITERALS on purpose — the spec's exact ±2000-id window
// (hit id 1: the edge is id 2001, one past is 2002; hit id 2001: the edge is
// id 1) — so the constant's value is pinned, not merely its consistent use:
// a test deriving them from logContextWindow passes with any value of it.
func TestSearchContextWindowIsRowCountBound(t *testing.T) {
	cases := []struct {
		name  string
		side  string // where the line sits, relative to the hit
		noise int    // out-of-scope rows between the hit and the line
		want  []int64
	}{
		{"after: the line at the window's edge is context", "after", 1999, []int64{1, 2001}},
		{"after: one id past the window it is not", "after", 2000, []int64{1}},
		{"before: the line at the window's edge is context", "before", 1999, []int64{1, 2001}},
		{"before: one id past the window it is not", "before", 2000, []int64{2002}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
			hit := mkRow("PRIVMSG", "a", "#chan", "needle here", ts)
			line := mkRow("PRIVMSG", "b", "#chan", "the line beside it", ts.Add(time.Duration(tc.noise+2)*time.Second))
			noise := make([]ircLog, tc.noise)
			for i := range noise {
				noise[i] = mkRow("JOIN", "x", "#chan", "", ts.Add(time.Duration(i+1)*time.Second))
			}
			rows := append([]ircLog{hit}, noise...)
			rows = append(rows, line)
			if tc.side == "before" {
				rows[0], rows[len(rows)-1] = line, hit // the line first, the hit last
			}
			makeLargePreUpgradeLog(t, dir, "2026-10", rows) // writeLogRows is one INSERT: past SQLite's variable limit at this size

			res := searchTest(t, dir, LogSearchSpec{Query: "needle", Context: 1})
			require.Len(t, res.Blocks, 1)
			assert.Equal(t, tc.want, blockIDs(res.Blocks[0]))
		})
	}
}

// TestLogNeighborQueryWalksTheRowidWindow pins the access path the context
// fetch is proportional BY: both directional statements walk the rowid range
// and stop at their LIMIT — no TEMP B-TREE, and no ride on the channel/time
// index, which would read every index entry of the channel in the whole
// file before sorting (see logNeighborSQL).
func TestLogNeighborQueryWalksTheRowidWindow(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", ctxRows(8, map[int]bool{4: true}))
	db := openTestLogHandle(t, dir+"/2026-10.db")
	anchor := ircLog{ID: 4, Network: "testnet", Channel: "#chan"}
	for _, side := range []struct {
		name  string
		after bool
	}{{"before", false}, {"after", true}} {
		sql, args := logNeighborQuery(anchor, defaultLogEvents, 1, side.after)
		plan := explainLogSearch(t, db, sql, args)
		t.Logf("%s plan: %s", side.name, plan)
		assert.Contains(t, plan, "INTEGER PRIMARY KEY (rowid>? AND rowid<?)", "%s: the rowid RANGE is the access path — %s", side.name, plan)
		assert.NotContains(t, plan, "TEMP B-TREE", "%s: nothing is sorted — %s", side.name, plan)
		assert.NotContains(t, plan, "idx_irc_logs_channel_time", "%s: the channel/time index is not consulted — %s", side.name, plan)
	}
}

// captureQueryLogger redirects the gorm logger of every log handle opened
// from here on into a buffer, and returns it: a test that provokes a
// database error on purpose would otherwise print it at ERROR with a stack.
// Restored when the test ends.
func captureQueryLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := logQueryLogger
	logQueryLogger = logxi.NewLogger3(buf, "irclog.query", logxi.NewJSONFormatter("irclog.query"))
	logQueryLogger.SetLevel(logxi.LevelAll)
	t.Cleanup(func() { logQueryLogger = prev })
	return buf
}

// TestSearchChannelLogProbeFailureIsAnError: a failed adjacency probe must
// fail the search. Reading it as "not adjacent" would hand back two blocks
// where one was due, with no error at all — a merge decision resting on a
// swallowed failure. With context 0 the probe is the only query the search
// runs besides the hit query, so the failure here is the probe's and nothing
// else's: the row right after the older hit carries a created_at the driver
// cannot scan into time.Time (the store's mixed-offset text makes such rows
// a real possibility), and that row is exactly what the probe reads.
func TestSearchChannelLogProbeFailureIsAnError(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "needle one", ts),                    // id 1: hit
		mkRow("PRIVMSG", "b", "#chan", "between", ts.Add(time.Minute)),      // id 2: no hit — the probe's one row
		mkRow("PRIVMSG", "c", "#chan", "needle two", ts.Add(2*time.Minute)), // id 3: hit
	})
	db := openTestLogHandle(t, dir+"/2026-10.db")
	require.NoError(t, db.Exec(`UPDATE irc_logs SET created_at = 'not-a-timestamp' WHERE id = 2`).Error)
	logged := captureQueryLogger(t)

	res, err := searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Query: "needle"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	require.Error(t, err, "the failed probe must surface — never two blocks and no error")
	assert.Nil(t, res, "no result rides along with a failed search")
	assert.ErrorContains(t, err, "searching ", "the same wrapped path every context-fetch failure takes")
	assert.ErrorContains(t, err, "adjacency", "and it says the probe was what failed")
	assert.ErrorContains(t, err, "created_at", "the wrapping keeps the driver's reason")
	assert.Contains(t, logged.String(), "database error", "and the failure is logged, not only returned")

	// For contrast: read by the MAIN context fetch (context 1), the same row
	// fails through the pre-existing path — which does not claim to be the
	// probe.
	res, err = searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Query: "needle", Context: 1}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	require.Error(t, err)
	assert.Nil(t, res)
	assert.ErrorContains(t, err, "fetching context")
	assert.NotContains(t, err.Error(), "adjacency")
}

// TestSearchChannelLogFailureNamesTheFileOnce: when a file's hit query
// itself fails, the search returns an error naming that file — ONCE. (The
// text is model-facing, and it used to read "searching <file>: searching
// logs: …" — the per-file statement added its own prefix under the walk's.)
// The fixture is a period-named file that HAS an irc_logs table, of the
// wrong shape, so the statement fails on a real driver error.
func TestSearchChannelLogFailureNamesTheFileOnce(t *testing.T) {
	dir := t.TempDir()
	malformed, err := openLogReadHandle(dir + "/2026-09.db")
	require.NoError(t, err)
	require.NoError(t, malformed.Exec(`CREATE TABLE irc_logs (id INTEGER PRIMARY KEY, message TEXT)`).Error)
	closeLogDB(malformed)
	logged := captureQueryLogger(t)

	res, err := searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Query: "needle"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	require.Error(t, err)
	assert.Nil(t, res, "no result rides along with a failed search")
	assert.ErrorContains(t, err, "searching "+dir+"/2026-09.db", "the failing file is named")
	assert.ErrorContains(t, err, "no such column", "and the driver's reason survives the wrapping")
	assert.Equal(t, 1, strings.Count(err.Error(), "searching "), "one prefix — got %q", err.Error())
	assert.Contains(t, logged.String(), "database error", "and the failure is logged, not only returned")
}

func TestSearchContextIgnoresNickAndOtherChannels(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	rows := []ircLog{
		mkRow("PRIVMSG", "alice", "#chan", "one", ts),                          // 1
		mkRow("PRIVMSG", "bob", "#chan", "two", ts.Add(time.Minute)),           // 2
		mkRow("PRIVMSG", "zed", "#other", "intruder", ts.Add(2*time.Minute)),   // 3
		mkRow("PRIVMSG", "alice", "#chan", "three", ts.Add(3*time.Minute)),     // 4
		mkRow("PRIVMSG", "bob", "#chan", "needle four", ts.Add(4*time.Minute)), // 5
		mkRow("JOIN", "zed", "#chan", "", ts.Add(5*time.Minute)),               // 6 (in position, out of the event filter)
		mkRow("PRIVMSG", "zed", "#other", "intruder", ts.Add(6*time.Minute)),   // 7
		mkRow("PRIVMSG", "alice", "#chan", "five", ts.Add(7*time.Minute)),      // 8
	}
	rows[2].Channel, rows[6].Channel = "#other", "#other"
	writeLogRows(t, dir, "2026-10", rows)

	res := searchTest(t, dir, LogSearchSpec{Query: "needle", Nick: "bob", Context: 1})
	require.Len(t, res.Blocks, 1)
	assert.Equal(t, []int64{4, 5, 8}, blockIDs(res.Blocks[0]),
		"context is the conversation under the same event filter (alice's lines count, the nick filter does not apply) and skips JOINs and other channels' rows")
}

func TestSearchChannelLogUnmarkedFileAgreesWithMarked(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", ctxRows(8, map[int]bool{2: true, 6: true}))
	marked := searchTest(t, dir, LogSearchSpec{Query: "needle", Context: 1})
	unmarkLogSearchIndex(t, dir+"/2026-10.db")
	scanned := searchTest(t, dir, LogSearchSpec{Query: "needle", Context: 1})
	require.Len(t, scanned.Blocks, len(marked.Blocks))
	for i := range marked.Blocks {
		assert.Equal(t, blockIDs(marked.Blocks[i]), blockIDs(scanned.Blocks[i]), "block %d", i)
	}
}

func TestSearchChannelLogToleratesMissingDirAndStrayFile(t *testing.T) {
	empty := searchTest(t, t.TempDir()+"/nope", LogSearchSpec{Query: "needle"})
	assert.Equal(t, 0, empty.Found)
	assert.Equal(t, 0, empty.FilesWalked)
	assert.Empty(t, empty.Blocks)

	dir := t.TempDir()
	stray, err := openLogReadHandle(dir + "/2026-09.db") // period-named, but no irc_logs table
	require.NoError(t, err)
	closeLogDB(stray)
	writeLogRows(t, dir, "2026-10", ctxRows(8, map[int]bool{3: true}))
	res := searchTest(t, dir, LogSearchSpec{Query: "needle"})
	assert.Equal(t, []int64{3}, hitIDs(res.Blocks))
	assert.Equal(t, 1, res.FilesWalked, "the stray file was skipped, not counted, not fatal")
}

func TestSearchChannelLogValidation(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", ctxRows(8, map[int]bool{3: true}))
	_, err := searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Query: "ab"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	require.ErrorContains(t, err, `query "ab" is shorter than 3 characters and cannot use the search index — add a time range (window, or from/to) to scan a bounded period`)

	res := searchTest(t, dir, LogSearchSpec{Query: "pl", Window: "2000h"}) // a short query WITH a range scans
	assert.ElementsMatch(t, []int64{1, 2, 4, 5, 6, 7, 8}, hitIDs(res.Blocks), "every 'plain' row")

	res = searchTest(t, dir, LogSearchSpec{Query: "   "})
	assert.Equal(t, 8, res.Found, "a whitespace-only query counts as omitted: defaults run before validation, so it is a listing and every in-scope row is a hit")

	noScope, err := searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Query: "needle"}, "testnet", "", "", "qwen3", 1000, searchNow)
	require.NoError(t, err)
	assert.Equal(t, 0, noScope.Found, "no scope (both channel spellings empty): nothing matches — an explicit decision, not the network arm the scope set would otherwise be")
	assert.Equal(t, 0, noScope.FilesWalked, "and opens no file")

	_, err = searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Query: "x", Window: "1h", From: "2026-10-01 00:00"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	assert.ErrorContains(t, err, "provide either window or from/to, not both")

	_, err = searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Events: []string{"FOO"}}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	require.ErrorContains(t, err, `"FOO" is not a loggable IRC command`)
	assert.Contains(t, err.Error(), "QUIT", "the valid list is in the message")

	_, err = searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Query: "a\x00b"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	assert.ErrorContains(t, err, "NUL")

	_, err = searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Window: "12x"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	assert.ErrorContains(t, err, "invalid window duration")
}

// TestSearchChannelLogNoScopeIsDecidedOnTheInputs pins WHY the no-scope
// guard tests the two channel spellings rather than the scope set's length:
// logScopeChannels always includes the normalized spelling, so for two empty
// ones the set is ("") — the network arm — and never empty. A guard on the
// set is unreachable, and without the guard a channel-less search with
// QUIT/NICK in the event set lists every channel's rows.
func TestSearchChannelLogNoScopeIsDecidedOnTheInputs(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	rows := []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "chat", ts),
		mkRow("QUIT", "quitter", "", "gone fishing", ts.Add(time.Minute)), // id 2, network-scoped
	}
	rows[1].Channel = ""
	writeLogRows(t, dir, "2026-10", rows)
	assert.Equal(t, []string{""}, logScopeChannels("", "", []string{"QUIT"}),
		"the scope set for two empty spellings is the network arm, not an empty set")

	// Sanity: the row exists and is in scope for the channel that shares the
	// network — so the zeros below are the guard, not an empty fixture.
	res := searchTest(t, dir, LogSearchSpec{Events: []string{"QUIT"}})
	assert.Equal(t, []int64{2}, hitIDs(res.Blocks))

	res, err := searchChannelLogFrom(context.Background(), dir, LogSearchSpec{Events: []string{"QUIT"}}, "testnet", "", "", "qwen3", 1000, searchNow)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Found, "a channel-less turn gets no network-wide listing")
	assert.Equal(t, 0, res.FilesWalked, "and opens no file")
	assert.Equal(t, "all time", res.Range, "the result is still a well-formed one")
}

// recordLogQueries makes every statement the log handles execute from here
// on observable: the gorm logger behind them (logQueryLogger) writes into a
// buffer, and its per-statement DEBUG line is switched on for the test
// (logDBQueries — the dbLogger_test.go precedent). The search walk opens its
// own handles (openLogReadHandle), so a test cannot hand it a recorder the
// way searchOneFileUsesIndex does; this is the one seam its statements can
// be read through. The returned function lists the SQL of every statement
// executed so far, in order.
func recordLogQueries(t *testing.T) func() []string {
	t.Helper()
	logged := captureQueryLogger(t)
	prev := logDBQueries
	logDBQueries = true
	t.Cleanup(func() { logDBQueries = prev })
	return func() []string {
		t.Helper()
		var stmts []string
		for _, l := range strings.Split(strings.TrimSpace(logged.String()), "\n") {
			if l == "" {
				continue
			}
			entry := map[string]any{}
			require.NoError(t, json.Unmarshal([]byte(l), &entry), "log line: %s", l)
			if entry["_m"] == "query" {
				sql, _ := entry["sql"].(string)
				stmts = append(stmts, sql)
			}
		}
		return stmts
	}
}

// countStatements counts the recorded statements containing substr.
func countStatements(stmts []string, substr string) int {
	n := 0
	for _, s := range stmts {
		if strings.Contains(s, substr) {
			n++
		}
	}
	return n
}

// TestSearchChannelLogCanceledBeforeTheWalk: a ctx that is already done when
// the search is called returns the wrapped sentinel at once — a nil result,
// never a partial one — and runs NO statement. "No statement" is observed,
// not assumed: every handle the walk opens records its statements
// (recordLogQueries), and the live control proves the recorder sees them.
// Two fixtures, because the check sits BEFORE the walk: on an empty log
// directory there is no file for the per-file check to fire on, so only the
// up-front check stands between a cancelled turn and an "empty" success.
func TestSearchChannelLogCanceledBeforeTheWalk(t *testing.T) {
	populated := t.TempDir()
	writeLogRows(t, populated, "2026-10", ctxRows(3, map[int]bool{2: true}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct{ name, dir string }{
		{"a populated log directory", populated},
		{"an empty log directory", t.TempDir()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded := recordLogQueries(t)
			res, err := searchChannelLogFrom(ctx, tc.dir, LogSearchSpec{Query: "needle"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
			require.ErrorIs(t, err, context.Canceled, "the wrapped sentinel satisfies errors.Is")
			assert.Nil(t, res, "no partial result rides along with a cancelled search")
			assert.EqualError(t, err, "searching logs: context canceled")
			assert.Empty(t, recorded(), "no statement ran")
		})
	}

	t.Run("the control: a live ctx records its statements and finds the hit", func(t *testing.T) {
		recorded := recordLogQueries(t)
		res, err := searchChannelLogFrom(context.Background(), populated, LogSearchSpec{Query: "needle"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
		require.NoError(t, err)
		assert.Equal(t, []int64{2}, hitIDs(res.Blocks))
		assert.Equal(t, 1, countStatements(recorded(), "FROM irc_logs"), "the hit statement was recorded: the emptiness above is the cancel, not a blind recorder")
	})
}

// TestSearchChannelLogCancelStopsBeforeTheNextFile: the per-file check. A
// cancel that lands once the FIRST file has been searched — the after-file
// hook cancels the ctx (the logIndexBackfillChunkHook pattern) — stops the
// walk before the second file: the error is the cancel sentinel, the first
// file's hit is not returned (no partial search), the hook fired once, and
// the second file's statements never ran — exactly one file's worth was
// recorded, where the uncancelled control records two.
func TestSearchChannelLogCancelStopsBeforeTheNextFile(t *testing.T) {
	dir := t.TempDir()
	writeLogRows(t, dir, "2026-10", []ircLog{mkRow("PRIVMSG", "a", "#chan", "needle oct", time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC))})
	writeLogRows(t, dir, "2026-09", []ircLog{mkRow("PRIVMSG", "b", "#chan", "needle sep", time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))})
	spec := LogSearchSpec{Query: "needle", Limit: 10} // roomy: the walk would go on to the second file
	var walked []string
	t.Cleanup(func() { logSearchAfterFileHook = nil })

	t.Run("cancelled after the first file", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		walked = nil
		logSearchAfterFileHook = func(path string) {
			walked = append(walked, filepath.Base(path))
			cancel()
		}
		recorded := recordLogQueries(t)

		res, err := searchChannelLogFrom(ctx, dir, spec, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, res, "the first file's hit is not returned: a stopped turn gets no partial search")
		assert.EqualError(t, err, "searching logs: context canceled")
		assert.Equal(t, []string{"2026-10.db"}, walked, "the walk stopped after the first file")
		assert.Equal(t, 1, countStatements(recorded(), "FROM irc_logs"), "one file's hit statement: the second file's never ran")
		assert.Equal(t, 1, countStatements(recorded(), "FROM schema_meta"), "and one index-marker read")
	})

	t.Run("the control: nothing cancelled, both files are searched", func(t *testing.T) {
		walked = nil
		logSearchAfterFileHook = func(path string) { walked = append(walked, filepath.Base(path)) }
		recorded := recordLogQueries(t)

		res, err := searchChannelLogFrom(context.Background(), dir, spec, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
		require.NoError(t, err)
		assert.Equal(t, 2, res.Found)
		assert.Equal(t, []string{"2026-10.db", "2026-09.db"}, walked)
		assert.Equal(t, 2, countStatements(recorded(), "FROM irc_logs"), "a file per hit statement: the count tells the two runs apart")
		assert.Equal(t, 2, countStatements(recorded(), "FROM schema_meta"))
	})
}

func TestRenderSearchBlock(t *testing.T) {
	blk := blockFrom(time.Date(2026, 12, 13, 23, 59, 0, 0, time.UTC), 3, 1) // crosses midnight
	assert.Equal(t, []string{
		"--- 2026-12-13 ---",
		"[23:59] <u> m1",
		"--- 2026-12-14 ---",
		"> [00:00] <u> m2",
		"[00:01] <u> m3",
	}, renderSearchBlock(blk))
}

func TestApplyBudgetKeepsNewestBlocks(t *testing.T) {
	ts := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ten := func(string) int { return 10 } // every line costs 10: a block is 2 lines = 20
	newRes := func() *LogSearchResult {
		return &LogSearchResult{Found: 3, Blocks: []LogSearchBlock{
			blockFrom(ts.Add(48*time.Hour), 1, 0), blockFrom(ts.Add(24*time.Hour), 1, 0), blockFrom(ts, 1, 0),
		}}
	}

	res := newRes()
	res.ApplyBudget(60, ten)
	assert.Equal(t, []string{"--- 2026-12-03 ---", "> [00:00] <u> m1", "---", "--- 2026-12-02 ---", "> [00:00] <u> m1"}, res.Lines)
	assert.Equal(t, 50, res.Tokens, "two blocks plus the separator between them")
	assert.Equal(t, 2, res.Shown)
	assert.Equal(t, 1, res.Dropped)

	res = newRes()
	res.ApplyBudget(5, ten) // even the newest block busts it — kept anyway
	assert.Equal(t, 1, res.Shown, "the newest block is the floor")
	assert.Equal(t, 2, res.Dropped)
	assert.Equal(t, 20, res.Tokens)
	assert.False(t, res.Trimmed, "a one-row block has nothing to trim: this is the absolute floor, not a trim")

	// Shown and Dropped count HITS, not blocks: the one dropped block here
	// holds two (the header's "showing the newest {shown}" and the footer's
	// "{found − shown} older matches" are match counts).
	res = &LogSearchResult{Found: 3, Blocks: []LogSearchBlock{
		blockFrom(ts.Add(time.Hour), 1, 0), blockFrom(ts, 2, 0, 1),
	}}
	res.ApplyBudget(5, ten)
	assert.Equal(t, []string{"--- 2026-12-01 ---", "> [01:00] <u> m1"}, res.Lines)
	assert.Equal(t, 1, res.Shown)
	assert.Equal(t, 2, res.Dropped, "the dropped block's two hits")
	assert.Equal(t, res.Found-res.Shown, res.Dropped)
	assert.False(t, res.Trimmed, "blocks are dropped whole here; nothing was trimmed")
}

// TestApplyBudgetTrimsTheNewestBlock: a block that ALONE exceeds the budget
// is not kept whole — the owner's constraint is that no result may flood a
// small local model's context (a dense cluster — context 10, limit 50, hits
// within ten lines of each other — merges into one block of ~1000 lines ≈
// 20k tokens, against a 4000-token budget). The floor is the newest block's
// NEWEST ROWS THAT FIT: it is trimmed from its OLDEST rows until the
// re-rendered remainder fits, never below one row. Every line costs 10
// under `ten`, so the arithmetic is exact. blockFrom numbers its rows
// m1..m6 oldest first; a suffix of it is the newest rows in log order.
func TestApplyBudgetTrimsTheNewestBlock(t *testing.T) {
	ten := func(string) int { return 10 }
	day1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// 23:57, 23:58, 23:59, then 00:00, 00:01, 00:02 on the next day.
	straddles := time.Date(2026, 12, 1, 23, 57, 0, 0, time.UTC)
	cases := []struct {
		name    string
		count   func(string) int // nil = ten
		blocks  []LogSearchBlock
		budget  int
		want    []string
		tokens  int
		shown   int
		dropped int
		floor   bool // the one-row absolute floor: still over the budget, by design
	}{
		{
			name:   "one day: the newest three of six rows",
			blocks: []LogSearchBlock{blockFrom(day1, 6, 0, 1, 2, 3, 4, 5)},
			budget: 45, // 40 fits (separator + 3 rows), 50 does not (separator + 4)
			want:   []string{"--- 2026-12-01 ---", "> [00:03] <u> m4", "> [00:04] <u> m5", "> [00:05] <u> m6"},
			tokens: 40, shown: 3, dropped: 3,
		},
		{
			name:   "two days, the cut lands mid-day: the suffix opens with its own separator",
			blocks: []LogSearchBlock{blockFrom(straddles, 6, 0, 1, 2, 3, 4, 5)},
			budget: 35, // 30 fits (separator + m5, m6), 40 does not (+ m4)
			want:   []string{"--- 2026-12-02 ---", "> [00:01] <u> m5", "> [00:02] <u> m6"},
			tokens: 30, shown: 2, dropped: 4,
		},
		{
			name:   "two days, the cut lands on the day boundary: one separator, not two",
			blocks: []LogSearchBlock{blockFrom(straddles, 6, 0, 1, 2, 3, 4, 5)},
			budget: 40, // exactly the separator + m4, m5, m6
			want:   []string{"--- 2026-12-02 ---", "> [00:00] <u> m4", "> [00:01] <u> m5", "> [00:02] <u> m6"},
			tokens: 40, shown: 3, dropped: 3,
		},
		{
			name:   "the absolute floor: trimmed to one row, which still busts the budget",
			blocks: []LogSearchBlock{blockFrom(day1, 3, 0, 1, 2)},
			budget: 5,
			want:   []string{"--- 2026-12-01 ---", "> [00:02] <u> m3"},
			tokens: 20, shown: 1, dropped: 2,
			floor: true,
		},
		{
			// m4 alone costs 100: the newest-four suffix is 130+ and is
			// skipped, so the newest two (30) are kept and the 30 left over
			// DO fit the one-row second block (separator + row = 20, plus
			// the "---" between blocks) — later blocks keep today's rule:
			// included only while they fit.
			name: "a later block still fits beside the trimmed one",
			count: func(s string) int {
				if strings.Contains(s, "m4") {
					return 100
				}
				return 10
			},
			blocks: []LogSearchBlock{blockFrom(day1, 6, 0, 1, 2, 3, 4, 5), blockFrom(day1.Add(24*time.Hour), 1, 0)},
			budget: 60,
			want: []string{
				"--- 2026-12-01 ---", "> [00:04] <u> m5", "> [00:05] <u> m6",
				"---",
				"--- 2026-12-02 ---", "> [00:00] <u> m1",
			},
			tokens: 60, shown: 3, dropped: 4,
		},
		{
			name: "a later block that does not fit beside the trimmed one is dropped whole",
			count: func(s string) int {
				if strings.Contains(s, "m4") {
					return 100
				}
				return 10
			},
			blocks: []LogSearchBlock{blockFrom(day1, 6, 0, 1, 2, 3, 4, 5), blockFrom(day1.Add(24*time.Hour), 1, 0)},
			budget: 45, // the trimmed block takes 30; the next needs 30 more
			want:   []string{"--- 2026-12-01 ---", "> [00:04] <u> m5", "> [00:05] <u> m6"},
			tokens: 30, shown: 2, dropped: 5,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			count := tc.count
			if count == nil {
				count = ten
			}
			total := 0
			for _, b := range tc.blocks {
				for _, r := range b {
					if r.hit {
						total++
					}
				}
			}
			res := &LogSearchResult{Found: total, Blocks: tc.blocks}
			res.ApplyBudget(tc.budget, count)
			assert.True(t, res.Trimmed, "rows of the newest block were trimmed away")
			assert.Equal(t, tc.want, res.Lines)
			assert.Equal(t, tc.tokens, res.Tokens)
			if tc.floor {
				assert.Greater(t, res.Tokens, tc.budget, "the one row that remains still exceeds the budget")
			} else {
				assert.LessOrEqualf(t, res.Tokens, tc.budget, "within the budget (case %q)", tc.name)
			}
			assert.Equal(t, tc.shown, res.Shown, "hits in the kept rows")
			assert.Equal(t, tc.dropped, res.Dropped, "hits in the trimmed-away rows (and in dropped blocks)")
			assert.Equal(t, res.Found-res.Shown, res.Dropped)
		})
	}
}

// TestApplyBudgetTrimsTheNewestBlockWithinBudget is the same end to end,
// through searchChannelLogFrom and its real offline tokenizer (qwen3
// resolves to o200k): a dense fixture — every row a hit with context 10, so
// all rows fold into ONE block — against a budget a third of its size comes
// back within that budget, as the tail of the full render, with the lost
// hits counted as dropped.
func TestApplyBudgetTrimsTheNewestBlockWithinBudget(t *testing.T) {
	dir := t.TempDir()
	all := make(map[int]bool, 40)
	for i := 1; i <= 40; i++ {
		all[i] = true
	}
	writeLogRows(t, dir, "2026-10", ctxRows(40, all))
	spec := LogSearchSpec{Query: "needle", Limit: 50, Context: 10}

	full := searchTest(t, dir, spec)
	require.Len(t, full.Blocks, 1, "a dense cluster: every hit's window overlaps the next")
	require.Len(t, full.Blocks[0], 40)
	assert.False(t, full.Trimmed, "a roomy budget trims nothing")
	assert.Equal(t, 40, full.Shown)
	assert.Zero(t, full.Dropped)

	budget := full.Tokens / 3
	res, err := searchChannelLogFrom(context.Background(), dir, spec, "testnet", "#chan", "#chan", "qwen3", budget, searchNow)
	require.NoError(t, err)
	assert.True(t, res.Trimmed)
	assert.Positive(t, res.Tokens)
	assert.LessOrEqual(t, res.Tokens, budget, "the delivered result is within the budget")
	assert.Equal(t, 40, res.Found)
	assert.Positive(t, res.Shown, "the floor: at least the newest row")
	assert.Less(t, res.Shown, 40)
	assert.Equal(t, 40, res.Shown+res.Dropped)
	// All one day, so the full render is [separator, 40 rows]; the trimmed
	// result is its separator and its tail — the newest rows, in order.
	require.NotEmpty(t, res.Lines)
	assert.True(t, strings.HasPrefix(res.Lines[0], "--- 2026-10-01 ---"), "the kept suffix opens with the day separator: %q", res.Lines[0])
	kept := len(res.Lines) - 1
	assert.Equal(t, res.Shown, kept, "every kept row is a hit here")
	assert.Equal(t, full.Lines[len(full.Lines)-kept:], res.Lines[1:], "exactly the newest rows of the full render, chronological")
}
