package main

import (
	"context"
	"strings"
	"testing"
	"time"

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
// never used the index is indistinguishable in its output.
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

func TestBuildLogSearchQueryShape(t *testing.T) {
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	scope := []string{"#chan"}

	sql, args := buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "needle", Events: defaultLogEvents}, from, true, to, true, 20)
	assert.Contains(t, sql, "channel IN ?")
	assert.Contains(t, sql, "created_at >= ?")
	assert.Contains(t, sql, "irc_logs_fts MATCH ?", "indexed and >=3 runes: the trigram conjunct")
	assert.Equal(t, `"needle"`, args[len(args)-2], "the MATCH arg is the quoted phrase")
	assert.Equal(t, 20, args[len(args)-1])

	sql, _ = buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "ab", Events: defaultLogEvents}, from, true, to, false, 20)
	assert.NotContains(t, sql, "irc_logs_fts", "short query: plain scan")

	sql, _ = buildLogSearchQuery("testnet", scope, LogSearchSpec{Events: defaultLogEvents}, from, false, to, true, 20)
	assert.NotContains(t, sql, "LIKE")
	assert.NotContains(t, sql, "irc_logs_fts", "no query: a pure listing")
	assert.NotContains(t, sql, "created_at >= ?", "all time: no lower bound")

	sql, _ = buildLogSearchQuery("testnet", scope, LogSearchSpec{Query: "needle", Nick: "bob", Events: defaultLogEvents}, from, true, to, true, 20)
	assert.Contains(t, sql, "nick = ? COLLATE NOCASE")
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
	})
	scope := []string{"#chan"}
	queries := []string{"needle", "NEEDLE", "one", "zzz"}
	// Every indexed run happens while the file is still MARKED and every
	// scan after it is unmarked, and each run is checked for the path it
	// took: identical rows are the point of the index, so they cannot show
	// that it was used.
	indexed := make([][]int64, len(queries))
	for i, q := range queries {
		ids, used := searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: q})
		require.True(t, used, "query %q on a marked file consults the trigram index", q)
		indexed[i] = ids
	}
	unmarkLogSearchIndex(t, dir+"/2026-10.db") // scan path: LIKE decides, the index is ignored
	for i, q := range queries {
		scanned, used := searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: q})
		require.False(t, used, "query %q on an unmarked file scans", q)
		assert.Equal(t, indexed[i], scanned, "query %q: the same rows either way", q)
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
	assert.True(t, used, "3 code points on a marked file: the trigram conjunct is in the statement")
	_, used = searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: "本語"})
	assert.False(t, used, "2 code points have no trigram window: plain LIKE scan")
	unmarkLogSearchIndex(t, dir+"/2026-10.db")
	_, used = searchOneFileUsesIndex(t, dir, "2026-10", scope, LogSearchSpec{Query: "日本語"})
	assert.False(t, used, "3 code points on an UNMARKED file: the index is not trusted, plain LIKE scan")
}

// TestSearchStatementQueryPlan pins that the exact production statement
// consults the trigram index when it can, and rides the (network, channel,
// created_at) index when it cannot — never a bare table scan for a ranged
// query (imgsite's TestTier3TrigramPrefilterPlan pattern).
func TestSearchStatementQueryPlan(t *testing.T) {
	dir := t.TempDir()
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", needleRows(3, from))
	db := openTestLogHandle(t, dir+"/2026-10.db")
	scope := []string{"#chan"}
	spec := LogSearchSpec{Query: "needle", Events: defaultLogEvents}

	sql, args := buildLogSearchQuery("testnet", scope, spec, from, true, from.Add(time.Hour), true, 20)
	plan := explainLogSearch(t, db, sql, args)
	t.Logf("indexed plan: %s", plan)
	assert.Contains(t, plan, logFTSTable+" VIRTUAL TABLE INDEX", "the trigram index must be consulted: %s", plan)

	sql, args = buildLogSearchQuery("testnet", scope, spec, from, true, from.Add(time.Hour), false, 20)
	plan = explainLogSearch(t, db, sql, args)
	t.Logf("scan plan: %s", plan)
	assert.NotContains(t, plan, logFTSTable)
	assert.Contains(t, plan, "USING INDEX idx_irc_logs_channel_time", "the scan must ride the channel/time index: %s", plan)
}
