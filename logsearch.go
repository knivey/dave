package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
)

// Search over the IRC logs (spec
// docs/superpowers/specs/2026-12-14-irc-log-search-design.md §4–5).
//
// LIKE is the semantic definition of a text match — ASCII case-insensitive
// substring, `\`/`%`/`_` escaped. The FTS5 trigram index only NARROWS: on a
// marked file (logindex.go) and a query of at least trigramMinRunes code
// points it either DRIVES an all-time search (logSearchDrivenQuery) or
// filters a ranged one (the `id IN (… MATCH …)` conjunct) — and because its
// tokenizer case-folds Unicode while LIKE folds ASCII alone, it is a
// SUPERSET of LIKE, which stays in every statement as the decider. The same
// rows come back from an indexed file, an unmarked file, and a scan.

const (
	// trigramMinRunes is the trigram tokenizer's floor: a shorter string has
	// no 3-code-point window and can never match through the index.
	trigramMinRunes = 3
	// defaultLogSearchLimit is the search tool's limit when the model omits it.
	defaultLogSearchLimit = 20
)

// LogSearchSpec is one search request after tool-argument parsing. The zero
// value is a listing of the transcript's default events over all time,
// newest first, up to defaultLogSearchLimit hits.
type LogSearchSpec struct {
	Query   string   // case-insensitive substring of message; "" = filter-only listing
	Nick    string   // "" = any nick (ASCII case-insensitive)
	Events  []string // nil = transcript default set
	Window  string   // relative range; mutually exclusive with From/To
	From    string   // "2006-01-02 15:04", server-local
	To      string   // "" = now
	Limit   int      // max hits to collect
	Context int      // lines before and after each channel-scoped hit
}

// knownLogEventNames is knownLogEvents' keys, sorted — for error messages.
var knownLogEventNames = func() []string {
	names := make([]string, 0, len(knownLogEvents))
	for name := range knownLogEvents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}()

// applyLogSearchDefaults fills unset fields: a whitespace-only query counts as
// omitted (a listing), a non-positive Limit as the default, a negative
// Context as 0, an empty event list as the transcript default.
func applyLogSearchDefaults(spec *LogSearchSpec) {
	if strings.TrimSpace(spec.Query) == "" {
		spec.Query = ""
	}
	if len(spec.Events) == 0 {
		spec.Events = defaultLogEvents
	}
	if spec.Limit <= 0 {
		spec.Limit = defaultLogSearchLimit
	}
	if spec.Context < 0 {
		spec.Context = 0
	}
}

// validateLogEvents rejects unknown event names, naming the valid ones.
func validateLogEvents(events []string) error {
	for _, ev := range events {
		if !knownLogEvents[ev] {
			return fmt.Errorf("events: %q is not a loggable IRC command (valid: %s)", ev, strings.Join(knownLogEventNames, ", "))
		}
	}
	return nil
}

// validateLogSearchSpec rejects what can only be mistakes. Every message is
// model-facing tool-result content: it says what to change.
func validateLogSearchSpec(spec *LogSearchSpec) error {
	if strings.ContainsRune(spec.Query, 0) {
		return errors.New("query contains a NUL byte")
	}
	if err := validateLogEvents(spec.Events); err != nil {
		return err
	}
	if spec.Window != "" && (spec.From != "" || spec.To != "") {
		return errors.New("provide either window or from/to, not both")
	}
	if spec.Query != "" && utf8.RuneCountInString(spec.Query) < trigramMinRunes && spec.Window == "" && spec.From == "" && spec.To == "" {
		return fmt.Errorf("query %q is shorter than 3 characters and cannot use the search index — add a time range (window, or from/to) to scan a bounded period", spec.Query)
	}
	return nil
}

// searchRange resolves the range. No window and no from/to means all time
// (zero from, hasStart false); otherwise the transcript tool's grammar
// applies verbatim through LogQuerySpec.queryBounds. An unresolvable range
// returns zero bounds with hasStart false — a caller that ignored the error
// would read "all time", never a half-resolved range.
func (s LogSearchSpec) searchRange(now time.Time) (from, to time.Time, hasStart bool, err error) {
	if s.Window == "" && s.From == "" && s.To == "" {
		return time.Time{}, now, false, nil
	}
	from, to, err = LogQuerySpec{Window: s.Window, From: s.From, To: s.To}.queryBounds(now)
	if err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	return from, to, true, nil
}

// rangeLabel renders the resolved range for the result header.
func (s LogSearchSpec) rangeLabel(from, to time.Time, hasStart bool) string {
	switch {
	case !hasStart:
		return "all time"
	case s.Window != "":
		return "last " + formatDuration(to.Sub(from))
	default:
		return fmt.Sprintf("from %s to %s", from.Format(logRangeLayout), to.Format(logRangeLayout))
	}
}

// logScopeChannels is the SQL scope set for a log query: the channel's raw
// and normalized spellings, plus the empty string when the event filter
// includes a network-scoped command — QUIT and NICK are logged with no
// channel. Equivalent to `channel IN (raw, norm) OR channel = ""` (rows with
// an empty channel exist only for those two commands) while giving the
// planner a single IN constraint. Duplicates collapse; an unknown raw
// spelling (empty) contributes nothing.
func logScopeChannels(channelRaw, channelNorm string, events []string) []string {
	var set []string
	seen := make(map[string]bool)
	add := func(c string) {
		if !seen[c] {
			seen[c] = true
			set = append(set, c)
		}
	}
	if channelRaw != "" {
		add(channelRaw)
	}
	add(channelNorm)
	for _, ev := range events {
		if ev == "QUIT" || ev == "NICK" {
			add("")
			break
		}
	}
	return set
}

// escapeLike makes s a literal LIKE pattern body for use with ESCAPE '\'
// (imgsite's escapeLike).
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// buildLogSearchQuery assembles the per-file search statement and its bound
// args. indexed selects the trigram index (a marked file AND a query of at
// least trigramMinRunes code points); the caller decides that. It picks one
// of two shapes:
//
//   - ALL TIME (no lower bound), indexed: logSearchDrivenQuery — the index
//     DRIVES the statement (the design note there).
//   - Everything else — a RANGED search, an unmarked file, a term under the
//     trigram floor, a listing: the scan statement below. On an indexed
//     file it carries the `id IN (SELECT rowid … MATCH ?)` conjunct — the
//     index as a FILTER on a walk the range bounds.
//
// LIKE stays the semantic definition of a match in both: a trigram match is
// necessary for a LIKE match, never sufficient.
func buildLogSearchQuery(network string, channels []string, spec LogSearchSpec, from time.Time, hasStart bool, to time.Time, indexed bool, limit int) (string, []any) {
	if indexed && spec.Query != "" && !hasStart {
		return logSearchDrivenQuery(network, channels, spec, to, limit)
	}
	var sb strings.Builder
	args := []any{network}
	sb.WriteString("SELECT * FROM irc_logs WHERE network = ?")
	sb.WriteString(" AND channel IN ?")
	args = append(args, channels)
	sb.WriteString(" AND command IN ?")
	args = append(args, spec.Events)
	if hasStart {
		sb.WriteString(" AND created_at >= ?")
		args = append(args, from)
	}
	sb.WriteString(" AND created_at <= ?")
	args = append(args, to)
	if spec.Nick != "" {
		sb.WriteString(" AND nick = ? COLLATE NOCASE")
		args = append(args, spec.Nick)
	}
	if spec.Query != "" {
		sb.WriteString(` AND message LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(spec.Query)+"%")
		if indexed {
			sb.WriteString(" AND id IN (SELECT rowid FROM " + logFTSTable + " WHERE " + logFTSTable + " MATCH ?)")
			args = append(args, ftsPhrase(spec.Query))
		}
	}
	sb.WriteString(" ORDER BY created_at DESC, id DESC LIMIT ?")
	args = append(args, limit)
	return sb.String(), args
}

// logSearchDrivenQuery assembles the FTS-driven statement for an ALL-TIME
// search on a marked file with a term of at least trigramMinRunes code
// points — the one search with no other bound, and therefore the one the
// index exists for:
//
//	WITH hits AS MATERIALIZED (
//	    SELECT rowid FROM irc_logs_fts WHERE irc_logs_fts MATCH ?
//	)
//	SELECT l.* FROM hits CROSS JOIN irc_logs l ON l.id = hits.rowid
//	WHERE l.network = ? AND l.channel IN ? AND l.command IN ? AND l.created_at <= ?
//	  [AND l.nick = ? COLLATE NOCASE]
//	  AND l.message LIKE ? ESCAPE '\'
//	ORDER BY l.created_at DESC, l.id DESC LIMIT ?
//
// DESIGN NOTE — driver, not filter. The scan statement's conjunct (`id IN
// (SELECT rowid FROM irc_logs_fts WHERE … MATCH ?)`) narrows the candidates
// but leaves the planner free to choose the outer loop, and dave never
// ANALYZEs a period file: without statistics it drives that statement from
// idx_irc_logs_channel_time — reading every index entry of the channel in
// the whole file — and applies the FTS result as a passive filter (`CREATE
// BLOOM FILTER` in the plan). Measured on a 300,000-row one-channel file
// (~65-character messages), rare all-time term (6 rows), best of 5, a fresh
// read handle per run:
//
//	LIKE scan, unmarked file     357 ms
//	before — the IN conjunct      71 ms
//	after  — this form            2.1 ms
//
// The conjunct bought a 5× over the scan — its filter spared most rows the
// LIKE — while still reading the channel's every index entry: the index
// cost disk, a backfill and writer-stall exposure for a fraction of what it
// can do. Two constructs move it into the driver's seat:
//
//   - `CROSS JOIN` FIXES THE JOIN ORDER — SQLite does not reorder a CROSS
//     JOIN — so the plan no longer depends on statistics: the FTS table is
//     scanned once for the term and every hit is ONE primary-key lookup
//     into irc_logs (`SEARCH l USING INTEGER PRIMARY KEY (rowid=?)`). It is
//     load-bearing, not documentation: written as a plain JOIN, the same
//     planner picks `SEARCH l USING INDEX idx_irc_logs_channel_time … |
//     BLOOM FILTER ON hits` — the channel index driving again. A plan that
//     merely consults the index says nothing about which side drives,
//     which is why TestSearchStatementQueryPlan pins the JOIN ORDER —
//     `irc_logs` reached by ONE primary-key lookup per hit, the line only
//     the hit set driving can produce.
//   - `AS MATERIALIZED` COMPUTES THE HIT SET ONCE, instead of re-running
//     the MATCH per candidate row.
//
// A COMMON term costs its hit count — one lookup per hit, then a sort for
// the ORDER BY — and nothing bounds that but the file: 132 ms for a term in
// 30,000 of those rows, 957 ms for a term in every row. The LIKE scan stops
// at its first `limit` hits walking newest first (1.3 ms and 1 ms) — though
// the conjunct form paid 36 ms / 396 ms for those same terms, building its
// filter's hit list first. Bounded, and correct in every case (the same
// rows as the scan, asserted for each of the above) — and the reason a
// RANGED search keeps the scan statement: there the range bounds the walk,
// and this form is O(term hits in the file), which loses for a common term.
// So does an unmarked file (nothing to drive from) and a term under the
// trigram floor (no trigram window to match).
//
// Every filter of the scan statement is unchanged and still applied:
// network, the scope set, the event filter, the `to` bound, the nick, and
// LIKE itself — a trigram match is necessary for a LIKE match, never
// sufficient. The MATCH phrase is the FIRST bound argument; the rest follow
// in the scan statement's order.
func logSearchDrivenQuery(network string, channels []string, spec LogSearchSpec, to time.Time, limit int) (string, []any) {
	var sb strings.Builder
	args := []any{ftsPhrase(spec.Query), network, channels, spec.Events, to}
	sb.WriteString("WITH hits AS MATERIALIZED (SELECT rowid FROM " + logFTSTable + " WHERE " + logFTSTable + " MATCH ?) ")
	sb.WriteString("SELECT l.* FROM hits CROSS JOIN irc_logs l ON l.id = hits.rowid")
	sb.WriteString(" WHERE l.network = ?")
	sb.WriteString(" AND l.channel IN ?")
	sb.WriteString(" AND l.command IN ?")
	sb.WriteString(" AND l.created_at <= ?")
	if spec.Nick != "" {
		sb.WriteString(" AND l.nick = ? COLLATE NOCASE")
		args = append(args, spec.Nick)
	}
	sb.WriteString(` AND l.message LIKE ? ESCAPE '\'`)
	args = append(args, "%"+escapeLike(spec.Query)+"%")
	sb.WriteString(" ORDER BY l.created_at DESC, l.id DESC LIMIT ?")
	args = append(args, limit)
	return sb.String(), args
}

// logSearchUsesIndex reports whether a search may go through the trigram
// index for query. Two conditions, in this order: the query has at least
// trigramMinRunes code POINTS — a shorter string has no 3-code-point window
// and can never match through the index; counted in code points, never
// bytes; an empty query is a listing — AND the file is MARKED, its index
// complete (the fact logSearchIndexed reads).
//
// marked is a FUNCTION and is evaluated LAST, on purpose: Go's `&&`
// short-circuits, so the marker is not read — not one statement — unless
// the query qualifies. (Handed in as a plain bool it forced the read for
// every search, listings included.) Pure: searchLogFile supplies the two
// facts and this predicate alone decides, so its boundary and its laziness
// are pinned directly (TestLogSearchUsesIndex) rather than inferred from
// which statement ran.
func logSearchUsesIndex(query string, marked func() bool) bool {
	return query != "" && utf8.RuneCountInString(query) >= trigramMinRunes && marked()
}

// searchLogFile runs the search against one period file and returns its
// hits, newest first, at most limit.
//
// An EMPTY scope set returns no rows and runs no statement. The walk decides
// a channel-less turn on its inputs, before it gets here
// (searchChannelLogFrom), and the scope set it builds is never empty — this
// guard is the defensive floor for any other caller. Said out loud rather
// than left to gorm, which binds an empty slice as `IN (NULL)`: no rows,
// but by an accident of binding rather than by decision.
//
// The defaults are applied here too (spec is a copy; the function is
// idempotent, so a caller that already applied them is unaffected): the
// statement binds `command IN ?` from spec.Events, and gorm renders an
// empty slice as `(NULL)` — an un-defaulted spec would match NOTHING, a
// silently empty result rather than an error. Same defense as
// fetchChannelLogFrom's applyLogQueryDefaults. limit is a parameter, so
// the Limit default is inert here.
//
// A failure returns the driver's error as it is. The caller's wrap names
// the file, and that text is model-facing: one prefix, not "searching <file>:
// searching logs: …".
func searchLogFile(db *gorm.DB, network string, channels []string, spec LogSearchSpec, from time.Time, hasStart bool, to time.Time, limit int) ([]ircLog, error) {
	if len(channels) == 0 {
		return nil, nil
	}
	applyLogSearchDefaults(&spec)
	indexed := logSearchUsesIndex(spec.Query, func() bool { return logSearchIndexed(db) })
	sql, args := buildLogSearchQuery(network, channels, spec, from, hasStart, to, indexed, limit)
	var rows []ircLog
	if err := db.Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ---------------------------------------------------------------------------
// Walking the period files
// ---------------------------------------------------------------------------

// searchRow is one row of a search block: a context line, or a hit.
type searchRow struct {
	row ircLog
	hit bool
}

// LogSearchBlock is one contiguous stretch of a channel's transcript around
// one or more hits, in log order.
type LogSearchBlock []searchRow

// LogSearchResult is the outcome of one search.
type LogSearchResult struct {
	Blocks      []LogSearchBlock // newest block first
	Found       int              // hits collected (at most spec.Limit)
	FilesWalked int              // period files opened
	Range       string           // resolved range label
	More        bool             // the walk stopped at the limit: older matches may exist

	// Filled by ApplyBudget.
	Lines   []string
	Tokens  int
	Shown   int
	Dropped int
	// Trimmed is set by ApplyBudget when at least one row of the NEWEST block
	// was trimmed away to fit the budget (a block that alone busts it is cut
	// from its oldest rows; see ApplyBudget).
	Trimmed bool
}

var (
	// searchChannelLogFn is the injection point for handler tests (the
	// fetchChannelLogFn pattern).
	searchChannelLogFn = searchChannelLog
	// logSearchAfterFileHook, when set, runs on the walk's goroutine after
	// each period file it has searched, with the file's path. Test seam
	// only (the logIndexBackfillChunkHook pattern): a test cancels the ctx
	// from here to land a cancel between two files.
	logSearchAfterFileHook func(path string)
)

// searchChannelLog resolves the log directory from the live config and
// delegates to searchChannelLogFrom.
func searchChannelLog(ctx context.Context, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
	var dir string
	readConfig(func() { dir = config.Logging.Dir })
	return searchChannelLogFrom(ctx, dir, spec, network, channelRaw, channelNorm, model, budget, now)
}

// logPeriodSlack widens a period file's nominal range when deciding whether
// it can hold rows of a search range: the writer files a flush batch under
// its FIRST entry's period, so a few rows around a boundary sit in the
// neighboring file.
const logPeriodSlack = 24 * time.Hour

// overlapsRange reports whether the file's period can hold rows in [from, to]
// (from optional — all time — when hasStart is false).
func (f logPeriodFile) overlapsRange(from time.Time, hasStart bool, to time.Time) bool {
	end := f.start.AddDate(0, f.months, 0)
	if hasStart && !end.Add(logPeriodSlack).After(from) {
		return false
	}
	return f.start.Add(-logPeriodSlack).Before(to)
}

// searchChannelLogFrom executes one search over every period file that can
// hold the range, newest file first, stopping once spec.Limit hits are
// collected — what keeps an all-time search cheap. budget is the per-call
// token budget the result must fit (ApplyBudget). Every failure is an error
// the handler turns into model-facing text.
//
// ctx is the turn's context — cancelled by ^stop, a queue cancel and
// shutdown — and is checked before the walk starts and before EACH file:
// a walk that already has hits from newer files stops before opening the
// next one. A cancel is returned as an ERROR wrapping the context's
// sentinel (`errors.Is(err, context.Canceled)` holds), never as a partial
// result: chat-turn results persist in session history, and a stopped turn
// must not get half a search. The contract is bounded by design — a cancel
// that lands mid-file costs at most that file's statement plus its context
// fetches, which run to completion (see searchFile for why they are not
// context-bound).
func searchChannelLogFrom(ctx context.Context, dir string, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("searching logs: %w", err)
	}
	applyLogSearchDefaults(&spec)
	if err := validateLogSearchSpec(&spec); err != nil {
		return nil, err
	}
	from, to, hasStart, err := spec.searchRange(now)
	if err != nil {
		return nil, err
	}
	if channelRaw == "" && channelNorm == "" {
		// No scope (both channel spellings empty): nothing can match. The
		// decision is made here, on the INPUTS, because the scope set never
		// can: logScopeChannels always includes the normalized spelling, so
		// for two empty ones it is ("") — the network arm — and a QUIT/NICK
		// search would list every channel's rows for a turn that has no
		// channel.
		return &LogSearchResult{Range: spec.rangeLabel(from, to, hasStart)}, nil
	}
	channels := logScopeChannels(channelRaw, channelNorm, spec.Events)
	files, err := logPeriodFiles(dir)
	if err != nil {
		return nil, err
	}
	res := &LogSearchResult{Range: spec.rangeLabel(from, to, hasStart)}
	// searchFile runs the whole per-file sequence on ONE short-lived read
	// handle — the hits, then their context blocks — and closes it whatever
	// happens. A period-named file that is not a log database (someone
	// dropped one in, or a half-created file) is reported with the
	// backfill's sentinel, so the walk can skip it counting nothing.
	//
	// DESIGN NOTE — the statements are deliberately NOT run under
	// db.WithContext(ctx): the linked driver does not interrupt a running
	// QUERY with a cancelled context (its exec path steps inside the armed
	// window, where sqlite3_interrupt can reach it — but no statement of the
	// search walk is an exec). github.com/glebarez/go-sqlite (the driver behind
	// github.com/glebarez/sqlite; NOT modernc.org/sqlite, which is not
	// linked here) arms sqlite3_interrupt only around a query's prepare and
	// bind — for a single-statement query, which every statement of ours is:
	// (*stmt).query returns the final statement's rows UNSTEPPED, and every
	// sqlite3_step of ours runs later, in rows.Next, after the interrupt
	// goroutine has been disarmed. Measured on a statement whose single
	// first step takes 8.6 s: a cancel landed at 5%, 33% and 75% of the run
	// each returned after 8.55 s. database/sql then only closes the Rows at
	// the next row boundary — the heavy first step of a materialized or
	// aggregate statement always completes — and gorm's logger reports the
	// context-cancelled statement at ERROR ("database error", dbLogger.go):
	// the one line a cancelled search must not leave (the handler's
	// contract in handleSearchChannelLogs). So the between-files checks are
	// the whole mechanism, and the bound they give — one file's statement
	// plus its context fetches; the statement is about a second for a term
	// in every row of a 300,000-row file (logSearchDrivenQuery's
	// measurement) — is the stated contract. Revisit only with a driver
	// that steps inside the armed window, and together with that logger.
	searchFile := func(path string, limit int) (hits []ircLog, blocks []LogSearchBlock, err error) {
		db, err := openLogReadHandle(path)
		if err != nil {
			return nil, nil, err
		}
		defer closeLogDB(db)
		if !logTablePresent(db) {
			return nil, nil, errNotALogDB
		}
		if hits, err = searchLogFile(db, network, channels, spec, from, hasStart, to, limit); err != nil {
			return nil, nil, fmt.Errorf("searching %s: %w", path, err)
		}
		if blocks, err = collectContext(db, hits, spec); err != nil {
			return nil, nil, fmt.Errorf("searching %s: %w", path, err)
		}
		return hits, blocks, nil
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("searching logs: %w", err)
		}
		if !f.overlapsRange(from, hasStart, to) {
			continue
		}
		hits, blocks, err := searchFile(f.path, spec.Limit-res.Found)
		if errors.Is(err, errNotALogDB) {
			continue
		}
		if err != nil {
			return nil, err
		}
		res.FilesWalked++
		res.Blocks = append(res.Blocks, blocks...)
		res.Found += len(hits)
		if logSearchAfterFileHook != nil {
			logSearchAfterFileHook(f.path)
		}
		if res.Found >= spec.Limit {
			res.More = true
			break
		}
	}
	res.ApplyBudget(budget, tokenCounterForModel(model))
	return res, nil
}

// ---------------------------------------------------------------------------
// Context
// ---------------------------------------------------------------------------

// logContextWindow bounds the id range examined around a hit for context
// lines — a real row-count bound: the neighbour statement (logNeighborSQL)
// walks the rowid range and stops at its LIMIT, so one hit's context never
// reads more than logContextWindow rows on a side, whatever else the file
// holds.
//
// DESIGN NOTE — position, not timestamp. The store's created_at text mixes
// UTC offsets (local clock, DST, server-time replay) and values come back
// from the driver in UTC, so a timestamp bound re-bound from a scanned row
// would compare against that text unreliably ("before" could include rows
// from after the hit). Row ids are monotonic insertion order within a period
// file — exactly "the lines before and after" in the log; for everything but
// replayed rows, position order is time order.
const logContextWindow = 2000

// logRowAfter orders rows of ONE period file by log position (id).
func logRowAfter(a, b ircLog) bool {
	return a.ID > b.ID
}

// logNeighborSQL is the ONE statement behind the context fetch — and behind
// the adjacency probe, which is the same fetch asking for one row: the n
// in-scope rows nearest the anchor on one side, inside the window, nearest
// first. The three %s carry the direction (logNeighborQuery).
//
// DESIGN NOTE — NOT INDEXED is load-bearing. dave never ANALYZEs a period
// file, so the planner has no statistics, and without the hint it guesses
// that the (network, channel) equality lookup is the cheaper access and
// produces `USING INDEX idx_irc_logs_channel_time | USE TEMP B-TREE FOR
// ORDER BY`: EVERY index entry of the channel in the whole file is read and
// the window's rows sorted — on every call, LIMIT or no LIMIT. (That was
// also the plan of the single `id BETWEEN hit.id ± 2000` statement this
// replaced: its "row-count bound" bounded what was RETURNED, never what was
// read.) With the hint the rowid walk is chosen instead — `SEARCH irc_logs
// USING INTEGER PRIMARY KEY (rowid>? AND rowid<?)`: it starts at the window's
// edge and stops at LIMIT n, so the fetch is proportional to what is needed
// and the window bounds the read. Measured on a 200,000-row file, anchor in
// the middle, one context fetch: 0.31 ms with the hint, 88 ms for the same
// statements without it, 106 ms for the old statement — and only the
// hinted form's cost is independent of the file's size.
// (TestLogNeighborQueryWalksTheRowidWindow)
const logNeighborSQL = `SELECT * FROM irc_logs NOT INDEXED
WHERE id %s ? AND id %s ? AND network = ? AND channel = ? AND command IN ?
ORDER BY id%s
LIMIT ?`

// logNeighborQuery builds one side's statement and bound values. In scope =
// same network, the anchor's own channel spelling, the event filter. The
// nick filter is deliberately absent: the lines around a hit are the
// conversation, whoever spoke.
//
// after=false: the n rows BEFORE the anchor — the ids from anchor.id minus
// logContextWindow (inclusive) up to anchor.id (EXCLUSIVE — the bound is the
// anchor's own id under a strict `<`; binding anchor.id − 1 there instead
// silently drops the hit's immediate neighbour) — nearest first (by id
// descending), so reversing them gives log order. after=true: the n rows
// AFTER it — the ids above anchor.id (exclusive, likewise) up to anchor.id
// plus logContextWindow (inclusive), ascending.
func logNeighborQuery(anchor ircLog, events []string, n int, after bool) (string, []any) {
	var lo, hi int64
	var lower, upper, order string
	if after {
		lo, hi, lower, upper, order = anchor.ID, anchor.ID+logContextWindow, ">", "<=", ""
	} else {
		lo = anchor.ID - logContextWindow
		if lo < 1 {
			lo = 1
		}
		hi, lower, upper, order = anchor.ID, ">=", "<", " DESC"
	}
	sql := fmt.Sprintf(logNeighborSQL, lower, upper, order)
	return sql, []any{lo, hi, anchor.Network, anchor.Channel, events, n}
}

// logNeighborRows returns the in-scope rows nearest the anchor on each side
// inside the logContextWindow window — at most nBefore before it and nAfter
// after it — each side ascending by id (log order). A count of zero skips
// that side with no query: the adjacency probe asks for one row on the after
// side only. Each side is exactly the rows requested — the LIMIT does the
// trimming a caller would otherwise do on a whole window's worth of rows.
func logNeighborRows(db *gorm.DB, anchor ircLog, events []string, nBefore, nAfter int) (before, after []ircLog, err error) {
	if nBefore > 0 {
		sql, args := logNeighborQuery(anchor, events, nBefore, false)
		if err = db.Raw(sql, args...).Scan(&before).Error; err != nil {
			return nil, nil, fmt.Errorf("fetching context: %w", err)
		}
		slices.Reverse(before) // nearest first from the database; log order here
	}
	if nAfter > 0 {
		sql, args := logNeighborQuery(anchor, events, nAfter, true)
		if err = db.Raw(sql, args...).Scan(&after).Error; err != nil {
			return nil, nil, fmt.Errorf("fetching context: %w", err)
		}
	}
	return before, after, nil
}

// collectContext wraps each hit with up to spec.Context in-scope rows on
// either side and folds overlapping or adjacent windows into blocks. Hits
// arrive newest first; a new block can only touch the block built just
// before it (the nearest hit's), so folding only ever looks at the last
// block.
func collectContext(db *gorm.DB, hits []ircLog, spec LogSearchSpec) ([]LogSearchBlock, error) {
	// nextAfter is the one-row adjacency probe: the first in-scope row after
	// last, on last's own channel. Its error travels in its return value — a
	// failed probe is never read as "no row".
	nextAfter := func(last ircLog) (ircLog, bool, error) {
		_, after, err := logNeighborRows(db, last, spec.Events, 0, 1)
		if err != nil {
			return ircLog{}, false, fmt.Errorf("probing block adjacency: %w", err)
		}
		if len(after) == 0 {
			return ircLog{}, false, nil
		}
		return after[0], true, nil
	}
	var blocks []LogSearchBlock
	for _, h := range hits {
		blk := LogSearchBlock{{row: h, hit: true}}
		if spec.Context > 0 && h.Channel != "" {
			before, after, err := logNeighborRows(db, h, spec.Events, spec.Context, spec.Context)
			if err != nil {
				return nil, err
			}
			rows := make([]searchRow, 0, len(before)+1+len(after))
			for _, r := range before {
				rows = append(rows, searchRow{row: r})
			}
			rows = append(rows, blk[0])
			for _, r := range after {
				rows = append(rows, searchRow{row: r})
			}
			blk = rows
		}
		var err error
		if blocks, err = mergeSearchBlock(blocks, blk, nextAfter); err != nil {
			return nil, err
		}
	}
	return blocks, nil
}

// mergeSearchBlock appends blk — the block of the next hit — to blocks,
// folding it into the last block when both describe the same stretch of
// transcript: their row ranges intersect, or nothing in scope lies between
// them — the next in-scope row after the OLDER block's last row is the NEWER
// block's first row (nextAfter is the one-row probe that decides adjacency;
// its error is returned, never read as "not adjacent"). Overlapping rows are
// kept once; a row that was context in one block and a hit in the other is
// promoted to a hit. Both sequences are ordered by log position. The merged
// block REPLACES the last block, so the list stays newest-hit first.
//
// Blocks from DIFFERENT scopes never merge. Every row of a block carries its
// hit's channel spelling (context follows the hit's own spelling), and a
// network-scoped hit — QUIT/NICK, no channel — is a singleton with no
// position in any channel's transcript. The channel block's rows skip that
// row, but its SPAN can straddle the id, and the range test looks only at a
// block's ends: without this rule a QUIT at id 5 folds into a channel block
// of ids 1, 2, 3, 4, 6 and gains exactly the positional context the spec
// forbids. Two spellings of one channel are different scopes as well.
func mergeSearchBlock(blocks []LogSearchBlock, blk LogSearchBlock, nextAfter func(ircLog) (ircLog, bool, error)) ([]LogSearchBlock, error) {
	if len(blk) == 0 {
		return blocks, nil
	}
	if n := len(blocks); n > 0 && blocks[n-1][0].row.Channel != blk[0].row.Channel {
		return append(blocks, blk), nil // a different scope: the block stays its own
	}
	if n := len(blocks); n > 0 {
		last := blocks[n-1]
		low, high := last, blk
		if logRowAfter(last[0].row, blk[0].row) {
			low, high = blk, last
		}
		lowTail := low[len(low)-1].row
		highHead := high[0].row
		merge := false
		if !logRowAfter(highHead, lowTail) {
			merge = true // the ranges intersect
		} else {
			next, ok, err := nextAfter(lowTail)
			if err != nil {
				return nil, err
			}
			merge = ok && next.ID == highHead.ID // adjacent: nothing in scope lies between them
		}
		if merge {
			out := make(LogSearchBlock, 0, len(low)+len(high))
			i, j := 0, 0
			for i < len(low) || j < len(high) {
				switch {
				case j == len(high):
					out = append(out, low[i])
					i++
				case i == len(low):
					out = append(out, high[j])
					j++
				case logRowAfter(high[j].row, low[i].row):
					out = append(out, low[i])
					i++
				case logRowAfter(low[i].row, high[j].row):
					out = append(out, high[j])
					j++
				default: // the same row: keep it once, a hit if either says so
					out = append(out, searchRow{row: low[i].row, hit: low[i].hit || high[j].hit})
					i++
					j++
				}
			}
			blocks[n-1] = out
			return blocks, nil
		}
	}
	return append(blocks, blk), nil
}

// ---------------------------------------------------------------------------
// Rendering and the token budget
// ---------------------------------------------------------------------------

// renderSearchBlock renders one block: a day separator whenever the day
// changes, hit lines prefixed "> ". Lines use renderLogLine unchanged.
func renderSearchBlock(blk LogSearchBlock) []string {
	var lines []string
	day := ""
	for _, sr := range blk {
		d := sr.row.CreatedAt.Format("2006-01-02")
		if d != day {
			lines = append(lines, "--- "+d+" ---")
			day = d
		}
		line := renderLogLine(sr.row)
		if sr.hit {
			line = "> " + line
		}
		lines = append(lines, line)
	}
	return lines
}

// renderedBlock is one block as ApplyBudget accounts for it: its rendered
// lines, what each line costs, the total, and the hits it carries.
type renderedBlock struct {
	lines      []string
	lineTokens []int // count() of each line, in order
	tokens     int
	hits       int
}

// renderBlockForBudget renders blk once and counts every line once.
func renderBlockForBudget(blk LogSearchBlock, count func(string) int) renderedBlock {
	lines := renderSearchBlock(blk)
	b := renderedBlock{lines: lines, lineTokens: make([]int, len(lines))}
	for i, l := range lines {
		b.lineTokens[i] = count(l)
		b.tokens += b.lineTokens[i]
	}
	for _, sr := range blk {
		if sr.hit {
			b.hits++
		}
	}
	return b
}

// ApplyBudget keeps whole blocks, newest first, while they fit budget
// (counting the "---" separator placed between blocks). The floor is the
// newest block's NEWEST ROWS THAT FIT: a block that ALONE exceeds the budget
// is trimmed from its oldest rows until the re-rendered remainder fits —
// never below one row (trimSearchBlock). It fills Lines (rendered, with
// separators), Tokens, Shown (hits delivered), Dropped (hits in the omitted
// blocks and in the trimmed-away rows) and Trimmed (whether the newest block
// lost rows).
//
// DESIGN NOTE — why the floor is not the whole newest block. The owner's
// constraint is that no result may flood a small local model's context, and
// chat-turn results PERSIST in session history (logtools.go). A dense
// cluster merges into ONE block — measured with the offline tokenizer: 51
// hits eleven lines apart, context 10, fold into a single 560-line block of
// 15,180 tokens (by arithmetic, not measurement: 1,071 rows if 51 such
// 21-row windows merely touched) — and a whole-block floor delivered all of
// it against a 4,000-token budget: the per-call budget and the per-turn cap
// it feeds both capped nothing in exactly the case they exist for. A row is
// the unit nothing smaller makes sense of (as a line is for the transcript,
// applyTokenBudget); one row may still bust the budget, and that absolute
// floor is disclosed in the result header.
func (r *LogSearchResult) ApplyBudget(budget int, count func(string) int) {
	r.Lines, r.Tokens, r.Shown, r.Dropped, r.Trimmed = nil, 0, 0, 0, false
	blocks := make([]renderedBlock, 0, len(r.Blocks))
	totalHits := 0
	for _, blk := range r.Blocks {
		b := renderBlockForBudget(blk, count)
		totalHits += b.hits
		blocks = append(blocks, b)
	}
	if len(blocks) > 0 && blocks[0].tokens > budget {
		blocks[0], r.Trimmed = trimSearchBlock(r.Blocks[0], blocks[0], budget, count)
	}
	for i, b := range blocks {
		sep := 0
		if i > 0 {
			sep = count("---")
			if r.Tokens+b.tokens+sep > budget {
				break
			}
			r.Lines = append(r.Lines, "---")
		}
		r.Tokens += b.tokens + sep
		r.Lines = append(r.Lines, b.lines...)
		r.Shown += b.hits
	}
	r.Dropped = totalHits - r.Shown
}

// trimSearchBlock cuts blk — the newest block, whose full render alone
// exceeds budget — down to its NEWEST ROWS THAT FIT and returns them
// rendered. At least one row is kept: the absolute floor, a single row,
// kept even when it alone busts the budget. trimmed reports whether any row
// was cut away.
//
// DESIGN NOTE — the block is tokenized ONCE. The full render's lines belong
// to rows — a day separator belongs to the row that follows it — so each
// row's share of the full render is known from full.lineTokens, which the
// caller already counted: rowCost[i] is the row's own line plus the
// separator the full render put before it when the row opened a day.
// Backward suffix sums of rowCost then give the cost of EVERY suffix that
// starts on a row which opened a day in the full render. A suffix starting
// MID-DAY — its first row had no separator, because the previous row shares
// its day — re-renders with a separator of its own, so it costs that suffix
// plus one separator: one extra count per DAY, memoized. The OLDEST start
// that fits wins. The kept suffix is then rendered by renderSearchBlock,
// the one renderer, so its lines — day separators included — are exactly
// those of a block holding just those rows (a mid-day start opens with its
// own `--- YYYY-MM-DD ---`; a start on a day boundary opens with the one the
// full render already had, never two). After the first pass only the kept
// suffix is counted again — bounded by the budget — plus one separator per
// distinct day; nothing is proportional to anything but the block itself,
// and the block is counted once: a 1,000-row block trims in milliseconds.
func trimSearchBlock(blk LogSearchBlock, full renderedBlock, budget int, count func(string) int) (renderedBlock, bool) {
	n := len(blk)
	if n <= 1 {
		return full, false // already the absolute floor: one row, nothing to cut
	}
	days := make([]string, n)
	for i := range blk {
		days[i] = blk[i].row.CreatedAt.Format("2006-01-02")
	}
	// Row costs in the full render, walking its lines once (the same
	// day-change rule renderSearchBlock applies).
	rowCost := make([]int, n)
	li := 0
	for i := range blk {
		if i == 0 || days[i] != days[i-1] {
			rowCost[i] += full.lineTokens[li] // the separator before this row
			li++
		}
		rowCost[i] += full.lineTokens[li]
		li++
	}
	// Backward suffix sums: suffix[i] is what rows i..n-1 cost when the kept
	// suffix starts on a row that carries its own separator.
	suffix := make([]int, n+1)
	for i := n - 1; i >= 0; i-- {
		suffix[i] = suffix[i+1] + rowCost[i]
	}
	sepCost := map[string]int{} // the separator a mid-day start renders with, per day
	start := n - 1              // nothing fits: the newest row alone (the absolute floor)
	for i := 0; i < n; i++ {
		c := suffix[i]
		if i > 0 && days[i] == days[i-1] {
			sc, ok := sepCost[days[i]]
			if !ok {
				sc = count("--- " + days[i] + " ---")
				sepCost[days[i]] = sc
			}
			c += sc
		}
		if c <= budget {
			start = i // the oldest start that fits
			break
		}
	}
	return renderBlockForBudget(blk[start:], count), true
}
