# IRC Log Search Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give the model substring search (with context lines) and event-type listings over the stored IRC logs, offer both log tools on opt-in chat commands, and guard every result so no call — and no turn — can flood a local model's context.

**Architecture:** `LogWriter` adds an FTS5 trigram external-content table plus an insert trigger to every period file; a one-time chunked boot backfill indexes pre-upgrade files; a `schema_meta` marker is the only thing that lets a search use the index (unmarked files scan — same rows, slower). A new `logsearch.go` core walks period files newest-first with an early stop, builds context blocks by log position, and budgets the result in tokens. A new `logtools.go` holds both tool definitions and handlers (the existing `query_channel_logs` moves there and gains `nick`/`events`), wired into `toolDefsForConfig` and `executeToolCalls` so chat turns get them when the new `logtools` knob is on.

**Tech Stack:** Go 1.25, gorm + glebarez/sqlite (modernc.org/sqlite v1.49.1 — FTS5 and the trigram tokenizer are compiled in; `imgsite` already depends on it), testify, logxi. No new dependencies.

**Spec:** `docs/superpowers/specs/2026-12-14-irc-log-search-design.md`

## Global Constraints

- All root `.go` files are `package main`. Every new `logxi.New()` logger calls `SetLevel(logxi.LevelAll)` (package-level loggers do it in `init()`).
- Shutdown is single-source: the ONLY new cleanup is cancelling the backfill inside `stopLogWriter()` (already called by `shutdown()` before `wg.Wait()`). Nothing is added to `shutdown()`.
- Never a whole-file FTS `'rebuild'` on a period file — it can hold the write lock past the writer's 5s `busy_timeout` and drop a log batch. The backfill is chunked.
- Readers never write to period files: the search path creates nothing; only `LogWriter.openDB` and the backfill do.
- Config keys are never normalized at load; the five knobs cascade command > service > built-in default through `AIConfig.ApplyDefaults`, like `bbcode`.
- Every new TOML field gets a reference entry AND a commented example line in the file that documents it.
- Tool failures are model-facing tool-result text (`error: …`), never IRC notices.
- Exact values from the spec: `logtools` default false; `logtools_max_tokens` 4000; `logtools_max_results` 50; `logtools_max_context` 10; `logtools_window` "1h"; search `limit` default 20; `context` default 0; backfill chunk 2000 rows; context window ±2000 ids; transcript fetch cap `clamp(budget/5, 200, 20000)`; per-turn cap 3× the per-call budget; marker `schema_meta.search_index = "trigram-v1"`.
- After every task: `go fmt ./... && go vet ./... && go test ./...` passes, and BOTH a spec-compliance review and a code-quality review happen before the next task (AGENTS.md mandate — no exceptions). Review subagents use the `zai-coding-plan` provider only.
- Never `git add -f`. Work on branch `irc-log-search`.
- Root-package tests run with `go test -run '<Regex>' .` (they live in the root package).

## Review Focus

Five inputs the spec implies but a first-draft implementation would most likely get wrong. Each has its pinning test in the task that owns the code.

1. **`events` sent as a plain string** (`"events": "QUIT"` — small models do this constantly) is treated as a one-element list, not a parse error. → Task 6, `TestHandleSearchChannelLogsAcceptsEventsAsString`.
2. **`limit`/`context` of 0, negative, or absent, and an explicit empty `events: []`** all mean "default" — never an empty result or an error. → Task 6, `TestHandleSearchChannelLogsDefaultsForZeroAndNegativeArgs`.
3. **A hit at the very start or end of its period file with `context` set** returns fewer context lines, never repeats the hit line, never errors. → Task 3, `TestSearchContextAtFileEdges`.
4. **Raw channel spelling equal to the normalized one, or unknown (empty)** yields a single-entry scope with no duplicates, and network-scoped rows appear only when the event filter names QUIT/NICK. → Task 2 `TestLogScopeChannels`, Task 4 `TestFetchChannelLogIncludesNetworkScopedEvents`.
5. **A missing/empty log directory, or a period-named file that is not a log database** yields an empty result (or a skipped file), never an error. → Task 3 `TestSearchChannelLogToleratesMissingDirAndStrayFile`, Task 1 `TestBackfillSkipsNonLogAndForeignFiles`.

---

### Task 1: Search index, completion marker, and boot backfill

> **Amended during execution.** The code blocks below are the ORIGINAL plan text. The committed implementation differs in these verified ways (controller rulings, recorded in the SDD ledger; the spec §2–3 carries the binding text):
> (1) the backfill's clean slate is ONE `BEGIN IMMEDIATE` transaction — `DROP TRIGGER`, `DROP TABLE`, the `MAX(id)` snapshot, then `ensureLogSearchIndex` — so neither a live trigger without its table nor a row that is both trigger-indexed and backfilled can exist;
> (2) the writer's `LogWriter.openDB` connection ALSO uses `_txlock=immediate` — FTS5 virtual tables connect lazily (a read transaction), so a deferred first write that fires the trigger is an upgrade SQLite fails with `SQLITE_BUSY_SNAPSHOT` WITHOUT consulting the busy handler (measured: 120 of 400 writer batches lost in a boot race on the first implementation, 0 of 1000 after the fix);
> (3) `CREATE VIRTUAL TABLE IF NOT EXISTS`, `created` advisory, and the failure-path `DROP TABLE` removed;
> (4) the period-file opener is shared (`openLogHandle` in logquery.go) between the read handles and the backfill's immediate handle;
> (5) `elapsed` log fields use `fmtDuration`;
> (6) the test calls below use the `createRows` helper — Go cannot take the address of a call result;
> (7) **a per-FILE write mutex serializes dave's two period-file writers** (fix round 1): the first implementation relied on `busy_timeout` on the claim that chunks keep each lock hold short — false, because FTS5 segment merges run INSIDE the chunk transaction (one 2000-row chunk held the lock 26.3s at ~1M rows), so a live writer's `BEGIN IMMEDIATE` timed out at 5s and its batch was lost (about 1 per 3,000–4,000 under saturation). `writeBatch` and each backfill transaction now hold the file's mutex (keyed by path), so they never contend for SQLite's lock: 0 of 791 batches lost, worst writer stall 1.48s, same load;
> (8) the backfill processes files OLDEST first, the live period file LAST (the live file is the only one that contends with the writer, and boot is when the writer is busiest);
> (9) both period-file handles keep `busy_timeout(5000)` (a 60s backfill timeout was tried and reverted — it only prolonged the writer's exposure).
> The regression tests pin (1)–(3) and (7)–(9); see spec §2–3 for the binding text.
> (10) **the chunk loop checks `ctx.Err()` on BOTH sides of the file's write mutex** (final whole-branch review, minor): before `mu.Lock()` it stops at the batch-read window; immediately after the lock is acquired it covers a cancel that landed while the goroutine was BLOCKED in `Lock()` — without the second check that cancel bought one more chunk (an INSERT plus any FTS5 merge inside it) and `stopLogWriter`'s final flush queued behind it. The marker write takes no cancel check, deliberately: every row up to the snapshot is indexed by then, so the marker is true whenever it is written, and skipping it on a late cancel would make the next boot redo the whole file. Pinned by `TestBackfillCancelBetweenChunksSkipsTheNextChunk` (the pre-lock check — it holds the mutex and requires the return before queueing) and `TestBackfillCancelWhileBlockedOnWriteMutexSkipsTheChunk` (the post-lock check; it waits on a goroutine dump for the backfill to be blocked in `sync.Mutex.Lock`, so it is causal with no timing assertion).


**Files:**
- Create: `logindex.go`
- Create: `logindex_test.go`
- Modify: `irclog.go` — `initLogWriter` (line ~67), `stopLogWriter` (line ~88), `openDB` (line ~238)

**Interfaces:**
- Consumes: `LogWriter.openDB`, `openLogReadHandle`, `closeLogDB` (logquery.go), the `schema_meta` table; test helpers `writeLogRows`, `mkRow` (logquery_test.go), `initTestLogWriter` (irclog_test.go), `newTestLogger`.
- Produces (later tasks rely on these exact names):
  - `const logFTSTable = "irc_logs_fts"`, `const logFTSInsertTrig = "irc_logs_fts_ai"`, `const logSearchIndexMarkerKey = "search_index"`, `const logSearchIndexMarkerValue = "trigram-v1"`
  - `func ftsPhrase(term string) string`
  - `func ensureLogSearchIndex(db *gorm.DB) (created bool, err error)`
  - `func logSearchIndexed(db *gorm.DB) bool`
  - `func logTablePresent(db *gorm.DB) bool`
  - `type logPeriodFile struct { path, key string; start time.Time; months int }`
  - `func logPeriodFiles(dir string) ([]logPeriodFile, error)` — newest period first
  - `func backfillLogSearchIndex(ctx context.Context, dir string, chunk int) error` — oldest file first, the live period file last
  - `var logIndexBackfillChunkHook func()` (test seam)
  - `func logWriteMutex(path string) *sync.Mutex` — the per-file write mutex both period-file writers hold around their transactions
  - `const logWriteBusyTimeoutMs = 5000` — the `busy_timeout` of BOTH period-file writers' handles

- [ ] **Step 1: Write the failing tests** — create `logindex_test.go`:

```go
package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func openTestLogHandle(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := openLogReadHandle(path)
	require.NoError(t, err)
	t.Cleanup(func() { closeLogDB(db) })
	return db
}

// makePreUpgradeLog writes rows into a period file and then strips
// everything the search-index upgrade adds, leaving the file as a dave that
// predates the index would have written it: rows, no FTS table, no marker.
func makePreUpgradeLog(t *testing.T, dir, key string, rows []ircLog) {
	t.Helper()
	writeLogRows(t, dir, key, rows)
	db, err := openLogReadHandle(filepath.Join(dir, key+".db"))
	require.NoError(t, err)
	defer closeLogDB(db)
	require.NoError(t, db.Exec("DROP TRIGGER IF EXISTS "+logFTSInsertTrig).Error)
	require.NoError(t, db.Exec("DROP TABLE IF EXISTS "+logFTSTable).Error)
	require.NoError(t, db.Exec("DELETE FROM schema_meta WHERE key = ?", logSearchIndexMarkerKey).Error)
}

// unmarkLogSearchIndex removes a file's completion marker (the index itself
// is left alone) — the state a search sees while the backfill still runs.
func unmarkLogSearchIndex(t *testing.T, path string) {
	t.Helper()
	db := openTestLogHandle(t, path)
	require.NoError(t, db.Exec("DELETE FROM schema_meta WHERE key = ?", logSearchIndexMarkerKey).Error)
}

func needleRows(n int, start time.Time) []ircLog {
	rows := make([]ircLog, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, mkRow("PRIVMSG", "u", "#chan", "needle message", start.Add(time.Duration(i)*time.Minute)))
	}
	return rows
}

// createRows inserts rows through a gorm handle. (The plan first wrote
// db.Create(&needleRows(...)) — Go cannot take the address of a call result.)
func createRows(t *testing.T, db *gorm.DB, rows []ircLog) {
	t.Helper()
	require.NoError(t, db.Create(&rows).Error)
}

// ftsMatchIDs returns the irc_logs ids the trigram index reports for term —
// the raw evidence of exactly-once indexing.
func ftsMatchIDs(t *testing.T, db *gorm.DB, term string) []int64 {
	t.Helper()
	var ids []int64
	require.NoError(t, db.Raw("SELECT rowid FROM "+logFTSTable+" WHERE "+logFTSTable+" MATCH ? ORDER BY rowid", ftsPhrase(term)).Scan(&ids).Error)
	return ids
}

func requireFTSIntegrity(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec("INSERT INTO "+logFTSTable+"("+logFTSTable+") VALUES('integrity-check')").Error,
		"FTS5 integrity-check: the index must describe each row exactly once")
}

func TestFtsPhrase(t *testing.T) {
	assert.Equal(t, `"needle"`, ftsPhrase("needle"))
	assert.Equal(t, `"he said ""hi"""`, ftsPhrase(`he said "hi"`), "embedded quotes are doubled")
	assert.Equal(t, `"a:b"`, ftsPhrase("a:b"), "operator punctuation stays literal inside the quotes")
}

func TestOpenDBFreshFileIsBornIndexed(t *testing.T) {
	dir := t.TempDir()
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}
	db, err := lw.openDB("2026-10")
	require.NoError(t, err)
	defer closeLogDB(db)

	assert.True(t, logSearchIndexed(db), "a brand-new period file is marked immediately")
	var n int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE name IN (?, ?)", logFTSTable, logFTSInsertTrig).Scan(&n).Error)
	assert.Equal(t, int64(2), n, "FTS table and insert trigger both exist")

	createRows(t, db, needleRows(2, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))
	assert.Equal(t, []int64{1, 2}, ftsMatchIDs(t, db, "needle"), "rows written after birth ride the trigger")
}

func TestOpenDBLeavesPreExistingFileUnmarked(t *testing.T) {
	dir := t.TempDir()
	makePreUpgradeLog(t, dir, "2026-10", needleRows(3, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}
	db, err := lw.openDB("2026-10")
	require.NoError(t, err)
	defer closeLogDB(db)

	assert.False(t, logSearchIndexed(db), "rows predate the table: the backfill owns this file")
	assert.Empty(t, ftsMatchIDs(t, db, "needle"), "the writer never indexes history itself")
	createRows(t, db, needleRows(1, time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)))
	assert.Equal(t, []int64{4}, ftsMatchIDs(t, db, "needle"), "new rows ride the trigger")
}

func TestBackfillIndexesExactlyOnce(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(5, ts))
	path := filepath.Join(dir, "2026-10.db")

	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2)) // three chunks: 2, 2, 1

	db := openTestLogHandle(t, path)
	assert.True(t, logSearchIndexed(db))
	requireFTSIntegrity(t, db)
	assert.Equal(t, []int64{1, 2, 3, 4, 5}, ftsMatchIDs(t, db, "needle"))

	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2)) // a second run is a no-op
	requireFTSIntegrity(t, db)
	assert.Equal(t, []int64{1, 2, 3, 4, 5}, ftsMatchIDs(t, db, "needle"))
}

// TestBackfillConcurrentWriterIsExactlyOnce pins the two populations the
// design relies on: rows at or below the backfill's snapshot (written by the
// live writer BEFORE it) are indexed by the backfill; rows above it (written
// between chunks and after) by the trigger — never both, never neither.
func TestBackfillConcurrentWriterIsExactlyOnce(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(2, ts))
	path := filepath.Join(dir, "2026-10.db")

	// The writer's own handle: openDB creates table + trigger; the file
	// stays unmarked because rows predate the table.
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}
	writer, err := lw.openDB("2026-10")
	require.NoError(t, err)
	defer closeLogDB(writer)
	createRows(t, writer, needleRows(1, ts.Add(10*time.Minute))) // id 3, before the snapshot

	midInserts := 0
	logIndexBackfillChunkHook = func() { // ids 4 and 5, between chunks
		midInserts++
		createRows(t, writer, needleRows(1, ts.Add(time.Duration(10+midInserts)*time.Minute)))
	}
	t.Cleanup(func() { logIndexBackfillChunkHook = nil })
	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2))
	assert.Equal(t, 2, midInserts, "two chunks committed -> two between-chunk inserts")

	createRows(t, writer, needleRows(1, ts.Add(30*time.Minute))) // id 6, after the backfill

	db := openTestLogHandle(t, path)
	assert.True(t, logSearchIndexed(db))
	requireFTSIntegrity(t, db)
	assert.Equal(t, []int64{1, 2, 3, 4, 5, 6}, ftsMatchIDs(t, db, "needle"))
}

func TestBackfillCancellationLeavesFileUnmarkedAndResumable(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(6, ts))
	path := filepath.Join(dir, "2026-10.db")

	ctx, cancel := context.WithCancel(context.Background())
	logIndexBackfillChunkHook = cancel // stop after the first chunk
	t.Cleanup(func() { logIndexBackfillChunkHook = nil })
	require.ErrorIs(t, backfillLogSearchIndex(ctx, dir, 2), context.Canceled)

	db := openTestLogHandle(t, path)
	assert.False(t, logSearchIndexed(db), "no marker until the whole file is done")

	logIndexBackfillChunkHook = nil // the next boot redoes the file and finishes
	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2))
	assert.True(t, logSearchIndexed(db))
	requireFTSIntegrity(t, db)
	assert.Equal(t, []int64{1, 2, 3, 4, 5, 6}, ftsMatchIDs(t, db, "needle"))
}

// TestBackfillDiscardsAPartialIndex: a half-built index (an interrupted
// earlier attempt) is dropped before indexing — never trusted, never doubled.
func TestBackfillDiscardsAPartialIndex(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(4, ts))
	db := openTestLogHandle(t, filepath.Join(dir, "2026-10.db"))
	_, err := ensureLogSearchIndex(db)
	require.NoError(t, err)
	require.NoError(t, db.Exec("INSERT INTO "+logFTSTable+" (rowid, message) VALUES (1, 'needle message'), (2, 'stale text that is not the row')").Error)

	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2))
	assert.True(t, logSearchIndexed(db))
	requireFTSIntegrity(t, db)
	assert.Equal(t, []int64{1, 2, 3, 4}, ftsMatchIDs(t, db, "needle"), "row 2's stale entry was replaced")
}

func TestBackfillSkipsNonLogAndForeignFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "backup.db"), []byte("not sqlite"), 0o644))
	stray, err := openLogReadHandle(filepath.Join(dir, "2026-09.db")) // real SQLite, no irc_logs table
	require.NoError(t, err)
	closeLogDB(stray)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(1, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))

	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2000))
	db := openTestLogHandle(t, filepath.Join(dir, "2026-10.db"))
	assert.True(t, logSearchIndexed(db), "the real log file is done; the others were skipped without aborting the walk")
}

func TestLogPeriodFilesNewestFirst(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"2026-08.db", "2026-10.db", "2026.db", "2026-13.db", "2026-1.db", "notes.txt", "2026-09.db-wal"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644))
	}
	files, err := logPeriodFiles(dir)
	require.NoError(t, err)
	keys := make([]string, len(files))
	for i, f := range files {
		keys[i] = f.key
	}
	assert.Equal(t, []string{"2026-10", "2026-08", "2026"}, keys,
		"newest period first; a yearly file sorts by its January start; invalid months and foreign names are ignored")
	assert.Equal(t, 1, files[0].months)
	assert.Equal(t, 12, files[2].months)
	assert.Equal(t, time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local), files[0].start)

	none, err := logPeriodFiles(filepath.Join(dir, "missing"))
	require.NoError(t, err)
	assert.Empty(t, none, "a missing log directory is an empty list, not an error")
}

func TestStartLogSearchBackfillRunsWithWriterAndStops(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "2026-10.db")
	makePreUpgradeLog(t, dir, "2026-10", needleRows(3, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))

	initTestLogWriter(t, LoggingConfig{Dir: dir, FlushInterval: time.Hour})

	assert.Eventually(t, func() bool {
		db, err := openLogReadHandle(path)
		if err != nil {
			return false
		}
		defer closeLogDB(db)
		return logSearchIndexed(db)
	}, 5*time.Second, 20*time.Millisecond, "the boot backfill indexes pre-upgrade files")

	stopLogWriter()
	wg.Wait() // returns: stopLogWriter cancelled the backfill goroutine
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test -run 'TestOpenDB|TestBackfill|TestLogPeriodFiles|TestStartLogSearchBackfill|TestFtsPhrase' . 2>&1 | tail -20`
Expected: FAIL — build errors `undefined: logFTSTable`, `undefined: ensureLogSearchIndex`, `undefined: backfillLogSearchIndex`.

- [ ] **Step 3: Write `logindex.go`**

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	logxi "github.com/mgutz/logxi/v1"
	"gorm.io/gorm"
)

// The IRC log search index. DESIGN NOTE — read with spec
// docs/superpowers/specs/2026-12-14-irc-log-search-design.md §2–3.
//
// Every period file carries an FTS5 trigram index over irc_logs.message as an
// EXTERNAL-CONTENT table (the text stays in irc_logs; only the inverted index
// is stored), kept current by an AFTER INSERT trigger. Logs are append-only,
// so there are deliberately no delete/update triggers: any future feature
// that deletes or updates irc_logs rows MUST add the external-content delete
// (and update) trigger first, or the index goes stale — MATCH would return
// rows whose text is gone and miss rows whose text changed.
//
// "Indexed" is a per-file FACT recorded in schema_meta: the marker row below
// means "every row with id <= MAX(id) at marker time is indexed, and the
// trigger covers the rest". The search path (logsearch.go) consults the index
// only on marked files; an unmarked file takes the plain LIKE scan — the same
// rows, slower — so results are correct at every moment, including while the
// boot backfill below is still running.

const (
	logFTSTable      = "irc_logs_fts"
	logFTSInsertTrig = "irc_logs_fts_ai"

	// logSearchIndexMarkerKey/Value are the schema_meta row marking a period
	// file's search index complete.
	logSearchIndexMarkerKey   = "search_index"
	logSearchIndexMarkerValue = "trigram-v1"

	// logIndexBackfillChunk is the rows per backfill transaction — small
	// enough that one transaction's write-lock hold stays far below the
	// writer's 5s busy_timeout. A whole-file 'rebuild' holds the lock for its
	// whole duration; on the live period file the writer's batch would then
	// FAIL past that timeout and those log entries would be lost.
	logIndexBackfillChunk = 2000
)

var (
	logIndexLogger logxi.Logger
	// logIndexBackfillCancel stops the boot-time backfill; stopLogWriter
	// calls it (the goroutine is registered with wg).
	logIndexBackfillCancel context.CancelFunc
	// logIndexBackfillChunkHook, when set, runs on the backfill goroutine
	// after each committed chunk. Test seam only.
	logIndexBackfillChunkHook func()
	// errNotALogDB marks a period-named file that has no irc_logs table.
	errNotALogDB = errors.New("not an IRC log database")
)

func init() {
	logIndexLogger = logxi.New("irclog.index")
	logIndexLogger.SetLevel(logxi.LevelAll)
}

// ftsPhrase wraps term as ONE quoted FTS5 string — under the trigram
// tokenizer a phrase of 3-code-point windows, i.e. a substring test.
// Embedded double quotes are escaped by doubling; every other byte is
// literal inside an FTS5 string, so URLs, "a:b", "NEAR(" and bare AND/OR/NOT
// can never inject query syntax.
func ftsPhrase(term string) string {
	return `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
}

// ensureLogSearchIndex creates the FTS table and its insert trigger where
// they do not exist yet. created reports whether THIS call created the table.
// A brand-new period file (table just created, no rows) is marked immediately
// — it is born indexed. A pre-existing file with rows is left unmarked: the
// boot backfill owns indexing its history exactly once.
func ensureLogSearchIndex(db *gorm.DB) (created bool, err error) {
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, logFTSTable).Scan(&n).Error; err != nil {
		return false, fmt.Errorf("checking for %s: %w", logFTSTable, err)
	}
	if n == 0 {
		if err := db.Exec(`CREATE VIRTUAL TABLE ` + logFTSTable + ` USING fts5(message, content='irc_logs', content_rowid='id', tokenize='trigram')`).Error; err != nil {
			return false, fmt.Errorf("creating %s: %w", logFTSTable, err)
		}
		created = true
	}
	// IF NOT EXISTS also self-heals a table whose trigger went missing.
	if err := db.Exec(`CREATE TRIGGER IF NOT EXISTS ` + logFTSInsertTrig + ` AFTER INSERT ON irc_logs BEGIN
    INSERT INTO ` + logFTSTable + ` (rowid, message) VALUES (new.id, new.message);
END`).Error; err != nil {
		if created {
			// Leave nothing half-built: drop the table so the next open
			// retries instead of finding it and doing nothing.
			db.Exec(`DROP TABLE IF EXISTS ` + logFTSTable)
		}
		return created, fmt.Errorf("creating trigger %s: %w", logFTSInsertTrig, err)
	}
	if !created {
		return false, nil
	}
	var rows int64
	if err := db.Table("irc_logs").Count(&rows).Error; err != nil {
		return true, fmt.Errorf("counting irc_logs: %w", err)
	}
	if rows == 0 {
		if err := writeLogSearchIndexMarker(db); err != nil {
			return true, err
		}
	}
	return true, nil
}

// logTablePresent reports whether the database has an irc_logs table.
func logTablePresent(db *gorm.DB) bool {
	var n int64
	err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'irc_logs'`).Scan(&n).Error
	return err == nil && n > 0
}

// logSearchIndexed reports whether a period file's index is complete (marker
// present). An unreadable marker reads as NOT indexed: the caller falls back
// to the scan, which is always correct.
func logSearchIndexed(db *gorm.DB) bool {
	var value string
	err := db.Raw(`SELECT value FROM schema_meta WHERE key = ?`, logSearchIndexMarkerKey).Scan(&value).Error
	return err == nil && value == logSearchIndexMarkerValue
}

func writeLogSearchIndexMarker(db *gorm.DB) error {
	return db.Exec(`INSERT INTO schema_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, logSearchIndexMarkerKey, logSearchIndexMarkerValue).Error
}

// logPeriodFile is one period file under the log directory.
type logPeriodFile struct {
	path   string
	key    string    // "2026-10" (monthly) or "2026" (yearly)
	start  time.Time // first instant of the period, server-local
	months int       // period length: 1 (monthly) or 12 (yearly)
}

// periodFileRe matches the writer's period-file names for both rotations.
var periodFileRe = regexp.MustCompile(`^(\d{4})(?:-(\d{2}))?\.db$`)

// logPeriodFiles lists the period files under dir, NEWEST period first.
// A missing directory is an empty list.
func logPeriodFiles(dir string) ([]logPeriodFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing log directory %s: %w", dir, err)
	}
	var files []logPeriodFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := periodFileRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		year, _ := strconv.Atoi(m[1]) // the regex guarantees four digits
		month, months := 1, 12
		if m[2] != "" {
			if month, _ = strconv.Atoi(m[2]); month < 1 || month > 12 {
				continue // "2026-13.db" is not a period file
			}
			months = 1
		}
		files = append(files, logPeriodFile{
			path:   filepath.Join(dir, e.Name()),
			key:    strings.TrimSuffix(e.Name(), ".db"),
			start:  time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.Local),
			months: months,
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].start.After(files[j].start) })
	return files, nil
}

// backfillLogSearchIndex indexes every unmarked period file under dir, newest
// first. It returns early with ctx's error when cancelled; a single bad file
// is logged and skipped so the others are still done.
func backfillLogSearchIndex(ctx context.Context, dir string, chunk int) error {
	if chunk <= 0 {
		chunk = logIndexBackfillChunk
	}
	files, err := logPeriodFiles(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := time.Now()
		rows, err := backfillLogFile(ctx, f.path, chunk)
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return err
		case errors.Is(err, errNotALogDB):
			logIndexLogger.Warn("irclog: search index backfill: not a log database, skipping", "file", f.path)
		case err != nil:
			logIndexLogger.Warn("irclog: search index backfill failed", "file", f.path, "error", err)
		case rows > 0:
			logIndexLogger.Info("irclog: search index built", "file", f.path, "rows", rows, "elapsed", time.Since(started).Round(time.Millisecond))
		}
	}
	return nil
}

// backfillLogFile brings one period file's search index up to date and
// returns the rows it indexed. It reuses the short-lived handle opener: that
// is a normal (writable) connection — just never the writer's own.
func backfillLogFile(ctx context.Context, path string, chunk int) (int, error) {
	db, err := openLogReadHandle(path)
	if err != nil {
		return 0, err
	}
	defer closeLogDB(db)
	if !logTablePresent(db) {
		return 0, errNotALogDB
	}
	if logSearchIndexed(db) {
		return 0, nil
	}
	// Clean slate: an interrupted earlier attempt may have left a partial
	// index. Recreating both objects guarantees the file ends up indexed
	// exactly once without trusting anything about that partial state.
	if err := db.Exec("DROP TRIGGER IF EXISTS " + logFTSInsertTrig).Error; err != nil {
		return 0, fmt.Errorf("dropping trigger: %w", err)
	}
	if err := db.Exec("DROP TABLE IF EXISTS " + logFTSTable).Error; err != nil {
		return 0, fmt.Errorf("dropping %s: %w", logFTSTable, err)
	}
	if _, err := ensureLogSearchIndex(db); err != nil {
		return 0, err
	}
	// Snapshot AFTER the trigger exists: rows at or below maxID are the
	// backfill's, rows above it are the trigger's, and ids are monotonic so
	// the two populations cannot overlap. (A row the live writer inserts in
	// the instant between the trigger drop and its recreate lands at or below
	// maxID — covered here.)
	var maxID int64
	if err := db.Raw("SELECT COALESCE(MAX(id), 0) FROM irc_logs").Scan(&maxID).Error; err != nil {
		return 0, fmt.Errorf("snapshotting %s: %w", path, err)
	}
	var last int64
	total := 0
	for {
		var batch []ircLog
		if err := db.Raw("SELECT id, message FROM irc_logs WHERE id > ? AND id <= ? ORDER BY id LIMIT ?", last, maxID, chunk).Scan(&batch).Error; err != nil {
			return total, fmt.Errorf("reading %s: %w", path, err)
		}
		if len(batch) == 0 {
			break
		}
		err := db.Transaction(func(tx *gorm.DB) error {
			var sb strings.Builder
			args := make([]any, 0, len(batch)*2)
			sb.WriteString("INSERT INTO " + logFTSTable + " (rowid, message) VALUES ")
			for i, r := range batch {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString("(?, ?)")
				args = append(args, r.ID, r.Message)
			}
			return tx.Exec(sb.String(), args...).Error
		})
		if err != nil {
			return total, fmt.Errorf("indexing %s: %w", path, err)
		}
		last = batch[len(batch)-1].ID
		total += len(batch)
		if logIndexBackfillChunkHook != nil {
			logIndexBackfillChunkHook()
		}
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		if len(batch) < chunk {
			break
		}
	}
	if err := writeLogSearchIndexMarker(db); err != nil {
		return total, err
	}
	return total, nil
}

// startLogSearchBackfill launches the one-time indexing of period files that
// predate the search index (spec §3). The goroutine is registered with wg and
// cancelled by stopLogWriter, which shutdown() calls before wg.Wait().
func startLogSearchBackfill(cfg LoggingConfig) {
	ctx, cancel := context.WithCancel(context.Background())
	logIndexBackfillCancel = cancel
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		started := time.Now()
		logIndexLogger.Info("irclog: search index backfill starting", "dir", cfg.Dir)
		if err := backfillLogSearchIndex(ctx, cfg.Dir, logIndexBackfillChunk); err != nil && !errors.Is(err, context.Canceled) {
			logIndexLogger.Error("irclog: search index backfill failed", "error", err)
		}
		logIndexLogger.Info("irclog: search index backfill finished", "elapsed", time.Since(started).Round(time.Millisecond))
	}()
}
```

- [ ] **Step 4: Wire the writer** — three edits in `irclog.go`.

In `openDB`, after the `idx_irc_logs_nick_time` line and before `return db, nil`:

```go
	// Search index (logindex.go): the trigram table + insert trigger. A
	// brand-new file is born marked; a pre-existing one is left for the boot
	// backfill. Failure is not fatal for the writer — without the index the
	// log still writes and searches fall back to the scan — but it is loud.
	if _, err := ensureLogSearchIndex(db); err != nil {
		logIndexLogger.Warn("irclog: search index unavailable for period file", "path", path, "error", err)
	}
```

In `initLogWriter`, after `go lw.run()`:

```go
	startLogSearchBackfill(cfg)
```

In `stopLogWriter`, right after the `if logWriter == nil { return }` guard:

```go
	// Stop the search-index backfill first: it is registered with wg, and
	// shutdown()'s wg.Wait follows this call.
	if logIndexBackfillCancel != nil {
		logIndexBackfillCancel()
		logIndexBackfillCancel = nil
	}
```

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go test -run 'TestOpenDB|TestBackfill|TestLogPeriodFiles|TestStartLogSearchBackfill|TestFtsPhrase' -v . 2>&1 | tail -40`
Expected: PASS, all new tests.

- [ ] **Step 6: Whole suite and static checks**

Run: `go fmt ./... && go vet ./... && go test ./... 2>&1 | tail -15`
Expected: every package `ok`. The existing `logquery_test.go` tests are unaffected: `writeLogRows` now also creates the trigger, which indexes their rows, and nothing searches yet.

- [ ] **Step 7: Commit**

```bash
git add logindex.go logindex_test.go irclog.go
git commit -m "feat(irclog): FTS5 trigram search index per period file — insert trigger, completion marker, chunked boot backfill"
```

- [ ] **Step 8: Review** — spec-compliance review and code-quality review against spec §2–3; fix every finding and re-run Step 6.

---

### Task 2: The search statement — scope, matching, index use

> **Amended during execution.** The code below is the original plan text with two corrections applied: `searchLogFile` defaults its spec (`applyLogSearchDefaults`) — the original never defaulted `Events`, and gorm binds an empty slice as `IN (NULL)`, so three of the brief's own tests returned nothing and the parity test passed vacuously; and the parity test now carries absolute expected ids per query plus a multi-word and a non-UTF-8-adjacent row (the original compared index-vs-scan equality only, which cannot tell if the index is never used). The committed tests additionally record the query path through a gorm logger (`searchOneFileUsesIndex`) and run the wildcard cases on both paths. `searchLogFile` no longer adds its own `searching logs:` prefix — the walk's error names the file once.
>
> **Final fix wave (the whole-branch review's one Important finding):** the trigram index did not accelerate the search. On an un-`ANALYZE`d period file (dave never runs `ANALYZE`) the planner drove the statement below from `idx_irc_logs_channel_time` and used the FTS result only as a passive filter (`CREATE BLOOM FILTER` in the plan) — measured on a 300k-row one-channel file, rare all-time term: 71 ms on a marked file against a 357 ms LIKE scan, while an FTS-driven form of the same query took 2.1 ms for identical rows. `buildLogSearchQuery` now emits TWO shapes: the FILTER shape below (ranged searches, and every unmarked or short-term scan), and — for an ALL-TIME search on a marked file with a query of at least 3 code points, the one search with no other bound — the DRIVEN shape (`logSearchDrivenQuery`: `WITH hits AS MATERIALIZED (SELECT rowid … MATCH ?)` then `SELECT l.* FROM hits CROSS JOIN irc_logs l ON l.id = hits.rowid WHERE …`; `CROSS JOIN` fixes the join order because SQLite never reorders one, so the plan no longer depends on statistics). LIKE stays the semantic definition and every other filter is unchanged. The plan test pins the JOIN ORDER (`SEARCH l USING INTEGER PRIMARY KEY (rowid=?)` — `irc_logs` reached by one primary-key lookup per hit, which only the hit set driving can produce — no bloom filter, no channel-index line): a plan that merely consults the index cannot say which side drives, which is why the original "consults" pin passed while the index bought nothing. Trade-off, accepted and recorded in the spec's known limitations: the driven form costs its hit count (3.2–4.4 µs per hit — 132 ms at 30k hits, 957 ms at 300k) where the LIKE scan stops at its first `limit` hits, so a COMMON term searched all-time is slower than a scan; ranged searches keep the filter shape because the range bounds the walk.
>
> **Polish pass** (owner-requested, after the final re-review; the twelve deferred minors closed in one pass): the index decision is ONE pure predicate, `logSearchUsesIndex(query string, marked func() bool)` — `marked()` is evaluated LAST, so the index marker is read only for a query that already qualifies (the first shape of this refactor took a plain `bool` and read the marker on every listing and short query; the implementer caught it, the controller ruled it lazy); `searchLogFile` guards an empty channel set itself (`nil, nil`, no statement); the five helpers that had only indirect coverage have direct table tests (`TestValidateLogSearchSpec`, `TestValidateLogEvents`, `TestApplyLogSearchDefaults`, `TestLogSearchSpecSearchRange`, `TestLogSearchSpecRangeLabel`).


**Files:**
- Create: `logsearch.go`
- Create: `logsearch_test.go`

**Interfaces:**
- Consumes: Task 1's `logFTSTable`, `logSearchIndexed`, `ftsPhrase`; `knownLogEvents`, `defaultLogEvents`, `LogQuerySpec.queryBounds`, `logRangeLayout` (logquery.go), `formatDuration` (bans.go); test helpers `writeLogRows`, `mkRow`, `openTestLogHandle`, `unmarkLogSearchIndex`, `needleRows`.
- Produces:
  - `type LogSearchSpec struct { Query, Nick string; Events []string; Window, From, To string; Limit, Context int }`
  - `const trigramMinRunes = 3`, `const defaultLogSearchLimit = 20`, `var knownLogEventNames []string`
  - `func applyLogSearchDefaults(spec *LogSearchSpec)`
  - `func validateLogEvents(events []string) error` and `func validateLogSearchSpec(spec *LogSearchSpec) error`
  - `func (s LogSearchSpec) searchRange(now time.Time) (from, to time.Time, hasStart bool, err error)`
  - `func (s LogSearchSpec) rangeLabel(from, to time.Time, hasStart bool) string`
  - `func logScopeChannels(channelRaw, channelNorm string, events []string) []string`
  - `func escapeLike(s string) string`
  - `func buildLogSearchQuery(network string, channels []string, spec LogSearchSpec, from time.Time, hasStart bool, to time.Time, indexed bool, limit int) (string, []any)`
  - `func searchLogFile(db *gorm.DB, network string, channels []string, spec LogSearchSpec, from time.Time, hasStart bool, to time.Time, limit int) ([]ircLog, error)`

- [ ] **Step 1: Write the failing tests** — create `logsearch_test.go`:

```go
package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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
	msgs := []string{"100% sure", "under_score here", "underXscore there", "a NEAR( b", "AND OR NOT", `he said "hi" there`, "http://x/y?a:b", "plain"}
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
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			assert.Equal(t, tc.want, searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query}), tc.why)
		})
	}
}

func TestSearchIndexedAndScannedPathsAgree(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "needle one", ts),                         // 1
		mkRow("PRIVMSG", "b", "#chan", "NEEDLE two", ts.Add(time.Minute)),        // 2
		mkRow("PRIVMSG", "c", "#chan", "nothing here", ts.Add(2*time.Minute)),    // 3
		mkRow("PRIVMSG", "d", "#chan", "find a needle in a haystack", ts.Add(3*time.Minute)), // 4
		mkRow("PRIVMSG", "e", "#chan", "caf\xe9 needle latine-1", ts.Add(4*time.Minute)),     // 5
	})
	scope := []string{"#chan"}
	cases := []struct {
		query string
		want  []int64
	}{
		{"needle", []int64{5, 4, 2, 1}},
		{"NEEDLE", []int64{5, 4, 2, 1}},
		{"one", []int64{1}},
		{"needle in a", []int64{4}}, // a multi-word term
		{"\xe9 needle", []int64{5}}, // a non-UTF-8 byte adjacent to the hit
		{"zzz", nil},
	}
	for _, tc := range cases {
		indexed := searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query})
		assert.Equal(t, tc.want, indexed, "query %q on the indexed path", tc.query)
		unmarkLogSearchIndex(t, dir+"/2026-10.db") // scan path: LIKE decides, the index is ignored
		scanned := searchOneFileIDs(t, dir, "2026-10", scope, LogSearchSpec{Query: tc.query})
		assert.Equal(t, tc.want, scanned, "query %q on the scan path", tc.query)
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
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test -run 'TestLogScopeChannels|TestEscapeLike|TestBuildLogSearchQueryShape|TestSearch' . 2>&1 | tail -20`
Expected: FAIL — build errors `undefined: LogSearchSpec`, `undefined: buildLogSearchQuery`, `undefined: searchLogFile`.

- [ ] **Step 3: Write `logsearch.go`**

```go
package main

import (
	"errors"
	"fmt"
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
// substring, `\`/`%`/`_` escaped. The FTS5 trigram index is an ACCELERATOR:
// on a marked file (logindex.go) and a query of at least trigramMinRunes code
// points, an `id IN (… MATCH …)` conjunct narrows the candidate ids through
// the index before the LIKE decides. The same rows come back from an indexed
// file, an unmarked file, and a scan.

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
// applies verbatim through LogQuerySpec.queryBounds.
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
// channel. Equivalent to `channel IN (raw, norm) OR channel = ''` (rows with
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
// args. indexed selects the trigram prefilter conjunct (a marked file AND a
// query of at least trigramMinRunes code points); the caller decides that.
func buildLogSearchQuery(network string, channels []string, spec LogSearchSpec, from time.Time, hasStart bool, to time.Time, indexed bool, limit int) (string, []any) {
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

// searchLogFile runs the search against one period file and returns its
// hits, newest first, at most limit.
func searchLogFile(db *gorm.DB, network string, channels []string, spec LogSearchSpec, from time.Time, hasStart bool, to time.Time, limit int) ([]ircLog, error) {
	// Defense in depth, mirroring fetchChannelLogFrom: a spec that reached
	// us undefaulted would bind an EMPTY event list, which SQL renders as
	// IN (NULL) — a silent empty result, not an error.
	applyLogSearchDefaults(&spec)
	indexed := spec.Query != "" && utf8.RuneCountInString(spec.Query) >= trigramMinRunes && logSearchIndexed(db)
	sql, args := buildLogSearchQuery(network, channels, spec, from, hasStart, to, indexed, limit)
	var rows []ircLog
	if err := db.Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("searching logs: %w", err)
	}
	return rows, nil
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -run 'TestLogScopeChannels|TestEscapeLike|TestBuildLogSearchQueryShape|TestSearch' -v . 2>&1 | tail -45`
Expected: PASS. `TestSearchStatementQueryPlan` logs both plans — read them. If the indexed plan does not mention `irc_logs_fts VIRTUAL TABLE INDEX`, or the scan plan shows `SCAN irc_logs` with no index, stop: that is a defect in the statement, not a test to loosen. Check that `channels` is a non-empty slice and that the fixture rows carry the statement's `network`.

- [ ] **Step 5: Static checks, full suite, commit**

Run: `go fmt ./... && go vet ./... && go test ./... 2>&1 | tail -15` — Expected: every package `ok`.

```bash
git add logsearch.go logsearch_test.go
git commit -m "feat(logsearch): per-file search statement — scope set, LIKE semantics with trigram prefilter, phrase quoting"
```

- [ ] **Step 6: Review** — spec-compliance and code-quality review against spec §1 and §4; fix every finding and re-run Step 5.

---

### Task 3: Walking the files, context blocks, rendering, and the token budget

> **Amended during execution.** The code below is the original plan text except where noted; the committed implementation differs in these verified ways (controller rulings, recorded in the SDD ledger; the spec §4 carries the binding text):
> (1) the empty-scope guard decides on the INPUTS (`channelRaw == "" && channelNorm == ""`) — `len(channels) == 0` was unreachable, because `logScopeChannels("", "", …)` returns `[""]` (it always adds the normalized spelling), which matched every network-scoped QUIT/NICK row in the file;
> (2) `logNeighborRows` is SUPERSEDED as written: context is fetched by two directional `LIMIT`ed rowid-walk statements over the same ±2000 window (`logNeighborRows(db, anchor, events, nBefore, nAfter)`), carrying `NOT INDEXED` — without statistics the planner read every index entry of the channel in the whole file (106 ms vs 0.31 ms per fetch on a 200k-row file), so the original "row-count bound" bounded what was returned, never what was read; the adjacency probe asks for 1 row and its errors propagate (a failed probe fails the search);
> (3) a doc-comment quote that the review asked to restore to `''` is written `""` instead — gofmt canonically rewrites `''` in doc comments;
> (4) six further tests pin mutation-survived constraints (per-file LIMIT remainder, network-scoped context, the ±2000 window, the 24h slack, hit-vs-block counting) plus the query-plan pin and the probe error path.
> (5) **`ApplyBudget`'s floor is the newest block's NEWEST ROWS THAT FIT, not the whole block** (final fix wave; the controller's ruling on a spec-level consideration the whole-branch review raised — it amends the spec's original "the newest block is the floor", which could deliver ONE block far above `logtools_max_tokens`: measured, 51 hits eleven lines apart with `context = 10` merge into ONE 560-line, 15k-token block against the 4,000-token budget). A block that alone exceeds the budget is trimmed from its OLDEST rows by `trimSearchBlock` — tokenized once, per-row costs taken from the full render (a day separator belongs to the row after it), backward suffix sums pick the oldest start that fits (about 2.6 ms for a 1,000-row block), and the kept suffix is re-rendered so a mid-day cut opens with its own day separator; that block becomes 13 hits / 3,991 tokens. Hits in trimmed-away rows count as dropped, `LogSearchResult.Trimmed` names it in the header, and the over-budget clause survives only for the ABSOLUTE floor — one row that still busts the budget. The one-row case in `TestApplyBudgetKeepsNewestBlocks` below is unchanged.
> (6) the 106 ms in (2) is the first implementation's single `id BETWEEN` statement; the same two directional statements unhinted measured 88 ms (the hinted figure is unchanged).
>
> **Polish pass** (owner-requested, after the final re-review; the twelve deferred minors closed in one pass): the walk takes the turn's `context.Context` — the first parameter of `searchChannelLog`/`searchChannelLogFrom` and of the `searchChannelLogFn` seam, with no context-less entry point; checked before the walk and before each file; a cancel returns `nil` and an error wrapping the context's sentinel, never a partial result. The per-file statements are deliberately NOT run under `db.WithContext`: the linked driver (`github.com/glebarez/go-sqlite`) does not interrupt a running query (measured — a cancel at 5/33/75 % of an 8.6 s statement each returned at 8.55 s), so a cancel costs at most the current file's statement plus its context fetches.


**Files:**
- Modify: `logsearch.go` (append)
- Modify: `logsearch_test.go` (append; add `"fmt"` to its imports)

**Interfaces:**
- Consumes: Task 1 (`logPeriodFiles`, `logTablePresent`, `openLogReadHandle`, `closeLogDB`, `unmarkLogSearchIndex`), Task 2 (everything it produced), `tokenCounterForModel` and `renderLogLine` (logquery.go), `readConfig`/`config` (main.go).
- Produces:
  - `type searchRow struct { row ircLog; hit bool }`
  - `type LogSearchBlock []searchRow`
  - `type LogSearchResult struct { Blocks []LogSearchBlock; Found, FilesWalked int; Range string; More bool; Lines []string; Tokens, Shown, Dropped int }`
  - `const logContextWindow = 2000`, `const logPeriodSlack = 24 * time.Hour`
  - `func (f logPeriodFile) overlapsRange(from time.Time, hasStart bool, to time.Time) bool`
  - `func logRowAfter(a, b ircLog) bool`
  - `func logNeighborRows(db *gorm.DB, anchor ircLog, events []string) (before, after []ircLog, err error)`
  - `func collectContext(db *gorm.DB, hits []ircLog, spec LogSearchSpec) ([]LogSearchBlock, error)`
  - `func mergeSearchBlock(blocks []LogSearchBlock, blk LogSearchBlock, nextAfter func(ircLog) (ircLog, bool)) []LogSearchBlock`
  - `func renderSearchBlock(blk LogSearchBlock) []string`
  - `func (r *LogSearchResult) ApplyBudget(budget int, count func(string) int)`
  - `var searchChannelLogFn = searchChannelLog` (the handler test seam)
  - `func searchChannelLog(spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error)`
  - `func searchChannelLogFrom(dir string, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error)`

- [ ] **Step 1: Write the failing tests** — add `"fmt"` to `logsearch_test.go`'s imports and append:

```go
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

// searchTest runs a search over dir with a roomy budget.
func searchTest(t *testing.T, dir string, spec LogSearchSpec) *LogSearchResult {
	t.Helper()
	res, err := searchChannelLogFrom(dir, spec, "testnet", "#chan", "#chan", "qwen3", 1_000_000, searchNow)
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
			Message: fmt.Sprintf("m%d", i+1), CreatedAt: start.Add(time.Duration(i)*time.Minute),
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

func TestSearchChannelLogNetworkScopedListingHasNoContext(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	rows := []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "chat before", ts),
		mkRow("QUIT", "quitter", "", "gone fishing", ts.Add(time.Minute)),
		mkRow("PRIVMSG", "a", "#chan", "chat after", ts.Add(2*time.Minute)),
	}
	rows[1].Channel = "" // QUIT rows are network-scoped
	writeLogRows(t, dir, "2026-10", rows)

	res := searchTest(t, dir, LogSearchSpec{Events: []string{"QUIT"}, Context: 3})
	require.Len(t, res.Blocks, 1)
	assert.Equal(t, []int64{2}, blockIDs(res.Blocks[0]), "a network-scoped hit gets no context")
	assert.Equal(t, "gone fishing", res.Blocks[0][0].row.Message)

	res = searchTest(t, dir, LogSearchSpec{Events: []string{"QUIT"}, Nick: "QuiTter", Context: 3})
	assert.Equal(t, []int64{2}, hitIDs(res.Blocks), "the nick filter is case-insensitive")

	res = searchTest(t, dir, LogSearchSpec{Events: []string{"PRIVMSG"}})
	assert.Equal(t, []int64{1, 3}, hitIDs(res.Blocks), "without QUIT/NICK in the event set the network row is out of scope")
}

func TestSearchContextMergesWindows(t *testing.T) {
	cases := []struct {
		name string
		hits map[int]bool
		want [][]int64 // blocks, newest first
	}{
		{"overlapping windows merge", map[int]bool{2: true, 4: true}, [][]int64{{1, 2, 3, 4, 5}}},
		{"adjacent windows merge", map[int]bool{2: true, 5: true}, [][]int64{{1, 2, 3, 4, 5, 6}}},
		{"a gap keeps blocks apart", map[int]bool{2: true, 6: true}, [][]int64{{5, 6, 7}, {1, 2, 3}}},
		{"far-apart hits never fuse", map[int]bool{2: true, 8: true}, [][]int64{{7, 8}, {1, 2, 3}}},
		{"a hit inside another hit's context is promoted", map[int]bool{3: true, 4: true}, [][]int64{{2, 3, 4, 5}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeLogRows(t, dir, "2026-10", ctxRows(8, tc.hits))
			res := searchTest(t, dir, LogSearchSpec{Query: "needle", Context: 1})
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

func TestSearchContextIgnoresNickAndOtherChannels(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	rows := []ircLog{
		mkRow("PRIVMSG", "alice", "#chan", "one", ts),                           // 1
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
	_, err := searchChannelLogFrom(dir, LogSearchSpec{Query: "ab"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	require.ErrorContains(t, err, `query "ab" is shorter than 3 characters and cannot use the search index — add a time range (window, or from/to) to scan a bounded period`)

	res := searchTest(t, dir, LogSearchSpec{Query: "pl", Window: "2000h"}) // a short query WITH a range scans
	assert.ElementsMatch(t, []int64{1, 2, 4, 5, 6, 7, 8}, hitIDs(res.Blocks), "every 'plain' row")

	res = searchTest(t, dir, LogSearchSpec{Query: "   "})
	assert.Equal(t, 8, res.Found, "a whitespace-only query counts as omitted: defaults run before validation, so it is a listing and every in-scope row is a hit")

	noScope, err := searchChannelLogFrom(dir, LogSearchSpec{Query: "needle"}, "testnet", "", "", "qwen3", 1000, searchNow)
	require.NoError(t, err)
	assert.Equal(t, 0, noScope.Found, "an empty scope set matches nothing — explicitly, not through an IN (NULL) accident")
	assert.Equal(t, 0, noScope.FilesWalked, "and opens no file")

	_, err = searchChannelLogFrom(dir, LogSearchSpec{Query: "x", Window: "1h", From: "2026-10-01 00:00"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	assert.ErrorContains(t, err, "provide either window or from/to, not both")

	_, err = searchChannelLogFrom(dir, LogSearchSpec{Events: []string{"FOO"}}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	require.ErrorContains(t, err, `"FOO" is not a loggable IRC command`)
	assert.Contains(t, err.Error(), "QUIT", "the valid list is in the message")

	_, err = searchChannelLogFrom(dir, LogSearchSpec{Query: "a\x00b"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	assert.ErrorContains(t, err, "NUL")

	_, err = searchChannelLogFrom(dir, LogSearchSpec{Window: "12x"}, "testnet", "#chan", "#chan", "qwen3", 1000, searchNow)
	assert.ErrorContains(t, err, "invalid window duration")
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
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test -run 'TestSearchChannelLog|TestSearchContext|TestRenderSearchBlock|TestApplyBudget' . 2>&1 | tail -20`
Expected: FAIL — build errors `undefined: searchChannelLogFrom`, `undefined: LogSearchBlock`, `undefined: renderSearchBlock`.

- [ ] **Step 3: Implement** — append to `logsearch.go` (no import changes):

```go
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
}

// searchChannelLogFn is the injection point for handler tests (the
// fetchChannelLogFn pattern).
var searchChannelLogFn = searchChannelLog

// searchChannelLog resolves the log directory from the live config and
// delegates to searchChannelLogFrom.
func searchChannelLog(spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
	var dir string
	readConfig(func() { dir = config.Logging.Dir })
	return searchChannelLogFrom(dir, spec, network, channelRaw, channelNorm, model, budget, now)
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
func searchChannelLogFrom(dir string, spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
	applyLogSearchDefaults(&spec)
	if err := validateLogSearchSpec(&spec); err != nil {
		return nil, err
	}
	from, to, hasStart, err := spec.searchRange(now)
	if err != nil {
		return nil, err
	}
	if channelRaw == "" && channelNorm == "" {
		// No scope: both channel spellings are empty, so nothing can match.
		// Decided on the INPUTS — logScopeChannels("", "", …) is [""] (it
		// always adds the normalized spelling, empty or not), which would
		// match every network-scoped QUIT/NICK row in the file.
		return &LogSearchResult{Range: spec.rangeLabel(from, to, hasStart)}, nil
	}
	channels := logScopeChannels(channelRaw, channelNorm, spec.Events)
	files, err := logPeriodFiles(dir)
	if err != nil {
		return nil, err
	}
	res := &LogSearchResult{Range: spec.rangeLabel(from, to, hasStart)}
	for _, f := range files {
		if !f.overlapsRange(from, hasStart, to) {
			continue
		}
		db, err := openLogReadHandle(f.path)
		if err != nil {
			return nil, err
		}
		if !logTablePresent(db) {
			// A period-named file that is not a log database (someone
			// dropped one in, or a half-created file): skip it, count nothing.
			closeLogDB(db)
			continue
		}
		res.FilesWalked++
		hits, err := searchLogFile(db, network, channels, spec, from, hasStart, to, spec.Limit-res.Found)
		if err == nil {
			var blocks []LogSearchBlock
			blocks, err = collectContext(db, hits, spec)
			if err == nil {
				res.Blocks = append(res.Blocks, blocks...)
			}
		}
		closeLogDB(db)
		if err != nil {
			return nil, fmt.Errorf("searching %s: %w", f.path, err)
		}
		res.Found += len(hits)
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
// lines — a row-count bound, so one hit's context never examines more than
// 2×logContextWindow rows.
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

// logNeighborRows returns the in-scope rows within logContextWindow ids of
// anchor, split into those before and after it by id, each ascending by id.
// In scope = same network, the anchor's own channel spelling, the event
// filter. The nick filter is deliberately absent: the lines around a hit are
// the conversation, whoever spoke.
func logNeighborRows(db *gorm.DB, anchor ircLog, events []string) (before, after []ircLog, err error) {
	lo := anchor.ID - logContextWindow
	if lo < 1 {
		lo = 1
	}
	var rows []ircLog
	err = db.Raw(`SELECT * FROM irc_logs
WHERE id BETWEEN ? AND ? AND network = ? AND channel = ? AND command IN ?
ORDER BY id`, lo, anchor.ID+logContextWindow, anchor.Network, anchor.Channel, events).Scan(&rows).Error
	if err != nil {
		return nil, nil, fmt.Errorf("fetching context: %w", err)
	}
	for _, r := range rows {
		switch {
		case r.ID < anchor.ID:
			before = append(before, r)
		case r.ID > anchor.ID:
			after = append(after, r)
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
	nextAfter := func(last ircLog) (ircLog, bool) {
		_, after, err := logNeighborRows(db, last, spec.Events)
		if err != nil || len(after) == 0 {
			return ircLog{}, false
		}
		return after[0], true
	}
	var blocks []LogSearchBlock
	for _, h := range hits {
		blk := LogSearchBlock{{row: h, hit: true}}
		if spec.Context > 0 && h.Channel != "" {
			before, after, err := logNeighborRows(db, h, spec.Events)
			if err != nil {
				return nil, err
			}
			if len(before) > spec.Context {
				before = before[len(before)-spec.Context:] // the nearest ones
			}
			if len(after) > spec.Context {
				after = after[:spec.Context]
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
		blocks = mergeSearchBlock(blocks, blk, nextAfter)
	}
	return blocks, nil
}

// mergeSearchBlock appends blk — the block of the next hit — to blocks,
// folding it into the last block when both describe the same stretch of
// transcript: their row ranges intersect, or nothing in scope lies between
// them (nextAfter is the one-row probe that decides adjacency). Overlapping
// rows are kept once; a row that was context in one block and a hit in the
// other is promoted to a hit. Both sequences are ordered by log position.
// The merged block REPLACES the last block, so the list stays newest-hit
// first.
func mergeSearchBlock(blocks []LogSearchBlock, blk LogSearchBlock, nextAfter func(ircLog) (ircLog, bool)) []LogSearchBlock {
	if len(blk) == 0 {
		return blocks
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
		} else if next, ok := nextAfter(lowTail); ok && next.ID == highHead.ID {
			merge = true // adjacent: nothing in scope lies between them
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
			return blocks
		}
	}
	return append(blocks, blk)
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

// ApplyBudget keeps whole blocks, newest first, while they fit budget
// (counting the "---" separator placed between blocks); the newest block is
// the floor. It fills Lines (rendered, with separators), Tokens, Shown (hits
// delivered) and Dropped (hits in the omitted blocks).
func (r *LogSearchResult) ApplyBudget(budget int, count func(string) int) {
	r.Lines, r.Tokens, r.Shown, r.Dropped = nil, 0, 0, 0
	type rendered struct {
		lines  []string
		tokens int
		hits   int
	}
	blocks := make([]rendered, 0, len(r.Blocks))
	totalHits := 0
	for _, blk := range r.Blocks {
		lines := renderSearchBlock(blk)
		tokens := 0
		for _, l := range lines {
			tokens += count(l)
		}
		hits := 0
		for _, sr := range blk {
			if sr.hit {
				hits++
			}
		}
		totalHits += hits
		blocks = append(blocks, rendered{lines, tokens, hits})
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
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -run 'TestSearchChannelLog|TestSearchContext|TestRenderSearchBlock|TestApplyBudget' -v . 2>&1 | tail -60`
Expected: PASS. If a block expectation fails, re-read `mergeSearchBlock`'s two merge conditions before touching the test — the expectations above were derived from them case by case.

- [ ] **Step 5: Static checks, full suite, commit**

Run: `go fmt ./... && go vet ./... && go test ./... 2>&1 | tail -15` — Expected: every package `ok`.

```bash
git add logsearch.go logsearch_test.go
git commit -m "feat(logsearch): newest-first file walk with early stop, position-based context blocks, token budget"
```

- [ ] **Step 6: Review** — spec-compliance and code-quality review against spec §4 ("walk stops", "Context lines") and §5 ("Ordering and shape"); fix every finding and re-run Step 5.

---

### Task 4: Transcript tool core — uniform scope, nick filter, fetch cap

> **Amended during execution.** Three deviations from the text below, each ruled on by the controller during the task: (1) `transcriptFetchCap` is declared ABOVE `fetchChannelLogFrom`'s doc comment — the placement written below would orphan the comment; (2) that doc comment was updated (comment-only — the old text became false under a cap and the network arm); (3) `TestFetchChannelLogFetchCapAcrossFiles` was added beyond the tests below — mutation testing showed the single-file fixture could not catch two real defects (files walked oldest-first under a cap; the next file never probed). Final fix wave (comments only): the sort's comment says the sort is LOAD-BEARING in capped mode (files are walked newest-first), not "defensive"; `LogWindowResult.Files` is documented as newest-first when `FetchCap > 0` and ascending otherwise, and may include a file opened only for the one-row probe; `nick = ? COLLATE NOCASE` notes that SQLite's NOCASE is ASCII-only by design; the function's doc mentions the Nick filter.
>
> **Polish pass** (owner-requested, after the final re-review; the twelve deferred minors closed in one pass): coverage rows added (`TestTranscriptFetchCap` at its clamp boundaries and for a non-positive budget, `TestFetchChannelLogNickFilterWithFetchCap`, `TestFetchChannelLogCappedAndTruncated`, the `NICK` arm of `TestFetchChannelLogIncludesNetworkScopedEvents`); `TestLogQuerySpecToolArgumentFields` pins that `From`/`To` carry real TOML tags so a config that sets them is REJECTED at load, and that only `Nick` is `toml:"-"`; the reader handle uses `logWriteBusyTimeoutMs` instead of a literal.

**Files:**
- Modify: `logquery.go` — `LogQuerySpec` (line ~22), `LogWindowResult` (line ~276), `fetchChannelLogFrom` (line ~358)
- Modify: `logquery_test.go` (append; add `"fmt"` to its imports)

**Interfaces:**
- Consumes: Task 2's `logScopeChannels`.
- Produces:
  - `LogQuerySpec.Nick string` (`toml:"-"`), `LogQuerySpec.FetchCap int` (`toml:"-"`)
  - `LogWindowResult.FetchCapped bool`
  - `func transcriptFetchCap(budget int) int`

- [ ] **Step 1: Write the failing tests** — add `"fmt"` to `logquery_test.go`'s imports and append:

```go
func TestTranscriptFetchCap(t *testing.T) {
	assert.Equal(t, 200, transcriptFetchCap(500), "floor")
	assert.Equal(t, 800, transcriptFetchCap(4000), "budget/5")
	assert.Equal(t, 20000, transcriptFetchCap(999999), "ceiling")
}

func TestFetchChannelLogIncludesNetworkScopedEvents(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	quit := mkRow("QUIT", "quitter", "", "gone", now.Add(-time.Hour))
	quit.Channel = "" // QUIT rows are network-scoped
	writeLogRows(t, dir, "2026-10", []ircLog{
		mkRow("PRIVMSG", "a", "#chan", "hello", now.Add(-2*time.Hour)),
		quit,
	})

	res, err := fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h"}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{"--- 2026-10-08 ---", "[10:00] <a> hello"}, res.Lines,
		"the default event set keeps QUIT rows out of scope — unchanged behavior")

	res, err = fetchChannelLogFrom(dir, "monthly", LogQuerySpec{Window: "24h", Events: []string{"PRIVMSG", "QUIT"}}, "testnet", "#chan", "#chan", "qwen3", now)
	require.NoError(t, err)
	assert.Equal(t, []string{"--- 2026-10-08 ---", "[10:00] <a> hello", "[11:00] *** quitter quit (gone)"}, res.Lines,
		"naming QUIT brings the network-scoped row in")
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
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test -run 'TestTranscriptFetchCap|TestFetchChannelLogIncludesNetworkScopedEvents|TestFetchChannelLogNickFilter|TestFetchChannelLogFetchCapKeepsNewest' . 2>&1 | tail -20`
Expected: FAIL — build errors `undefined: transcriptFetchCap`, `unknown field FetchCapped`, `unknown field Nick in struct literal`.

- [ ] **Step 3: Implement** — four edits in `logquery.go`.

(a) In `LogQuerySpec`, after the `To` field:

```go
	// Nick filters to one nick (ASCII case-insensitive). A query_channel_logs
	// TOOL ARGUMENT, never a config field.
	Nick string `toml:"-"`
	// FetchCap > 0 bounds the transcript to the newest FetchCap rows: files
	// are walked newest first and the walk stops at the cap. Chat turns set
	// it (logtools.go) so a wide window cannot drag a month of rows into
	// memory only to discard all but the newest few hundred; generators
	// leave it 0 (full walk, row cap only).
	FetchCap int `toml:"-"`
```

(b) In `LogWindowResult`, after `Files []string`:

```go
	FetchCapped bool // the fetch cap was reached: older rows in range were not read
```

(c) After `fetchChannelLogFrom`'s doc comment and before its body, add:

```go
// transcriptFetchCap is the newest-rows bound for a chat-turn transcript
// under the given token budget: budget/5 clamped to [200, 20000]. No
// rendered line counts under ~8 tokens against the offline counter, so a
// line that would have fit the budget cannot be lost to the cap.
func transcriptFetchCap(budget int) int {
	n := budget / 5
	if n < 200 {
		n = 200
	}
	if n > 20000 {
		n = 20000
	}
	return n
}
```

(d) In `fetchChannelLogFrom`, replace the block from `var rows []ircLog` through the closing `}` of the `for _, key := range logPeriodKeys(...)` loop with:

```go
	var rows []ircLog
	var files []string
	var fetchCapped bool
	keys := logPeriodKeys(rotation, from, to)
	if spec.FetchCap > 0 {
		// Newest file first so the walk can stop at the cap.
		for i, j := 0, len(keys)-1; i < j; i, j = i+1, j-1 {
			keys[i], keys[j] = keys[j], keys[i]
		}
	}
	for _, key := range keys {
		path := filepath.Join(dir, key+".db")
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				continue // no logs that period
			}
			return nil, err
		}
		db, err := openLogReadHandle(path)
		if err != nil {
			return nil, err
		}
		var batch []ircLog
		q := db.Where("network = ? AND channel IN ? AND command IN ? AND created_at >= ? AND created_at <= ?",
			network, logScopeChannels(channelRaw, channelNorm, spec.Events), spec.Events, from, to)
		if spec.Nick != "" {
			q = q.Where("nick = ? COLLATE NOCASE", spec.Nick)
		}
		if spec.FetchCap > 0 {
			// One row past the cap proves truncation without a second query.
			q = q.Order("created_at desc, id desc").Limit(spec.FetchCap - len(rows) + 1)
		} else {
			q = q.Order("created_at asc, id asc")
		}
		err = q.Find(&batch).Error
		closeLogDB(db)
		if err != nil {
			return nil, fmt.Errorf("querying %s: %w", path, err)
		}
		rows = append(rows, batch...)
		files = append(files, path)
		if spec.FetchCap > 0 && len(rows) > spec.FetchCap {
			break
		}
	}
	// A capped walk collected newest first; the sort below restores
	// chronological order.
	if spec.FetchCap > 0 && len(rows) > spec.FetchCap {
		rows = rows[:spec.FetchCap]
		fetchCapped = true
	}
```

and add `FetchCapped: fetchCapped,` to the `&LogWindowResult{...}` literal.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test -run 'TestTranscriptFetchCap|TestFetchChannelLog' -v . 2>&1 | tail -40`
Expected: PASS — the new tests and every pre-existing `TestFetchChannelLog*`.

- [ ] **Step 5: Static checks, full suite, commit**

Run: `go fmt ./... && go vet ./... && go test ./... 2>&1 | tail -15` — Expected: every package `ok`.

```bash
git add logquery.go logquery_test.go
git commit -m "feat(logquery): uniform scope set with the network arm, nick filter, capped newest-first transcript walk"
```

- [ ] **Step 6: Review** — spec-compliance and code-quality review against spec §1 and §6 ("Fetch cap"); fix every finding and re-run Step 5.

---

### Task 5: The five `logtools` config knobs

> **Amended during execution.** The brief's edit (f) had two real defects, each proven RED before the fix: (1) the WARN ran BEFORE `cfg.ApplyDefaults(service)`, so it was blind to the cascade — a command inheriting `logtools = true` from its service never warned; it now runs AFTER the defaults are materialized (the spec's WARN is about the effective value). (2) `validateAIConfig` reads `[logging]` from the `*Config` it is handed, and `loadReloadableDir` hands it an empty temp config, so logging always read as disabled and EVERY `/reload` warned; `loadReloadableDir` now copies `[logging]` into the temp config before validating. The plan's tests had no case for the WARN's emission — deleting the `loggerCfg.Warn` call was invisible to all of them; three tests beyond the plan pin the WARN (cascade and reload paths) and the resolver's hand-built-config guard.
>
> **Final fix wave:** two test pins beyond the plan: `logtools_max_tokens = 0` loads and takes the default (a zero int means unset), and `TestLoadConfigDirLogTools` asserts that the WARN commands are exactly the two opted-in commands.
>
> **Polish pass** (owner-requested, after the final re-review; the twelve deferred minors closed in one pass): the `<= 0 → default` fallbacks in `ApplyDefaults` and `logToolsSettingsFor` are deliberately duplicated (the defensive contract for hand-built configs) and now carry cross-referencing comments.


**Files:**
- Modify: `config.go` — `AIConfig` (line ~378), `Service` (line ~457), `ApplyDefaults` (line ~533, ends ~666), `loadServicesFile` (line ~976), the `hidden_tools` default (line ~851), `validateAIConfig` (line ~1443)
- Modify: `config_test.go` (append; line ~1734 expectation)
- Modify: `config/chats.toml`, `config/services.toml`, `config/config.toml`, `config/generators.toml` (documentation)

**Interfaces:**
- Consumes: `parseWindowDuration` (logquery.go), `readConfig`/`config`/`configMu` (main.go), `loggerCfg`.
- Produces:
  - `AIConfig`/`Service` fields `LogTools *bool` (`toml:"logtools"`), `LogToolsMaxTokens int` (`logtools_max_tokens`), `LogToolsMaxResults int` (`logtools_max_results`), `LogToolsMaxContext int` (`logtools_max_context`), `LogToolsWindow string` (`logtools_window`)
  - `const defaultLogToolsMaxTokens = 4000`, `defaultLogToolsMaxResults = 50`, `defaultLogToolsMaxContext = 10`, `defaultLogToolsWindow = "1h"`
  - `func logToolsEnabled(cfg AIConfig) bool`, `func logToolsAvailable(cfg AIConfig) bool`
  - `type logToolsSettings struct { MaxTokens, MaxResults, MaxContext int; Window string }`, `func logToolsSettingsFor(cfg AIConfig) logToolsSettings`
  - `func logToolsLoggingMismatch(cfg AIConfig, loggingEnabled bool) bool`
  - `func validateLogToolsKnobs(maxTokens, maxResults, maxContext int, window, where string) error`

- [ ] **Step 1: Write the failing tests** — append to `config_test.go`, and change the expected list on its `TestLoadConfigDirHiddenToolsDefault` assertion (line ~1734) to `[]string{"register_background_job", "check_ban_history", "query_channel_logs", "search_channel_logs", "respond"}`:

```go
func TestAIConfigApplyDefaults_LogTools(t *testing.T) {
	svcAll := Service{LogTools: boolPtr(true), LogToolsMaxTokens: 2000, LogToolsMaxResults: 5, LogToolsMaxContext: 2, LogToolsWindow: "30m"}
	tests := []struct {
		name string
		cfg  AIConfig
		svc  Service
		logTools bool
		tokens, results, context int
		window string
	}{
		{"unset everywhere takes the defaults", AIConfig{}, Service{}, false, 4000, 50, 10, "1h"},
		{"service values inherited", AIConfig{}, svcAll, true, 2000, 5, 2, "30m"},
		{"command beats service", AIConfig{LogTools: boolPtr(false), LogToolsMaxTokens: 9000, LogToolsMaxResults: 9, LogToolsMaxContext: 3, LogToolsWindow: "2h"}, svcAll, false, 9000, 9, 3, "2h"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.ApplyDefaults(tt.svc)
			require.NotNil(t, cfg.LogTools, "ApplyDefaults materializes the default")
			assert.Equal(t, tt.logTools, *cfg.LogTools)
			assert.Equal(t, tt.logTools, logToolsEnabled(cfg), "the resolver reads the materialized value")
			assert.Equal(t, tt.tokens, cfg.LogToolsMaxTokens, "LogToolsMaxTokens")
			assert.Equal(t, tt.results, cfg.LogToolsMaxResults, "LogToolsMaxResults")
			assert.Equal(t, tt.context, cfg.LogToolsMaxContext, "LogToolsMaxContext")
			assert.Equal(t, tt.window, cfg.LogToolsWindow, "LogToolsWindow")
		})
	}
}

func TestLogToolsSettingsForHandBuiltConfigs(t *testing.T) {
	assert.Equal(t, logToolsSettings{MaxTokens: 4000, MaxResults: 50, MaxContext: 10, Window: "1h"}, logToolsSettingsFor(AIConfig{LogTools: boolPtr(true)}))
}

func TestLogToolsLoggingMismatch(t *testing.T) {
	assert.True(t, logToolsLoggingMismatch(AIConfig{LogTools: boolPtr(true)}, false))
	assert.False(t, logToolsLoggingMismatch(AIConfig{LogTools: boolPtr(true)}, true))
	assert.False(t, logToolsLoggingMismatch(AIConfig{}, false), "nil (hand-built) reads as off")
}

func TestLogToolsAvailableRequiresLoggingEnabled(t *testing.T) {
	withLoggingEnabled(t, false)
	assert.False(t, logToolsAvailable(AIConfig{LogTools: boolPtr(true)}))
	withLoggingEnabled(t, true)
	assert.True(t, logToolsAvailable(AIConfig{LogTools: boolPtr(true)}))
	assert.False(t, logToolsAvailable(AIConfig{LogTools: boolPtr(false)}))
}

// withLoggingEnabled swaps [logging] enabled for the test, restoring after.
func withLoggingEnabled(t *testing.T, enabled bool) {
	t.Helper()
	configMu.Lock()
	old := config.Logging.Enabled
	config.Logging.Enabled = enabled
	configMu.Unlock()
	t.Cleanup(func() {
		configMu.Lock()
		config.Logging.Enabled = old
		configMu.Unlock()
	})
}

func TestLoadConfigDirLogTools(t *testing.T) {
	dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{
		"services.toml": `
[svc]
baseurl = "http://localhost:1"
[logsvc]
baseurl = "http://localhost:2"
logtools = true
logtools_max_tokens = 2500
logtools_window = "2h"
`,
		"chats.toml": `
[plain]
service = "svc"
model = "m"
[own]
service = "svc"
model = "m"
logtools = true
logtools_max_results = 25
[inherit]
service = "logsvc"
model = "m"
`,
	})
	defer os.RemoveAll(dir)

	cfg, err := loadConfigDir(dir)
	require.NoError(t, err)
	assert.False(t, logToolsEnabled(cfg.Commands.Chats["plain"]), "unset command on a plain service stays off")
	own := logToolsSettingsFor(cfg.Commands.Chats["own"])
	assert.True(t, logToolsEnabled(cfg.Commands.Chats["own"]))
	assert.Equal(t, 25, own.MaxResults, "command-level cap")
	assert.Equal(t, 4000, own.MaxTokens, "unset at command and service -> default")
	inherited := logToolsSettingsFor(cfg.Commands.Chats["inherit"])
	assert.True(t, logToolsEnabled(cfg.Commands.Chats["inherit"]), "service-level logtools inherited")
	assert.Equal(t, 2500, inherited.MaxTokens)
	assert.Equal(t, "2h", inherited.Window)
}

func TestLoadConfigDirRejectsBadLogToolsKnobs(t *testing.T) {
	svc := func(extra string) string {
		return "[svc]\nbaseurl = \"http://localhost:1\"\n" + extra
	}
	chat := func(extra string) string {
		return "[c]\nservice = \"svc\"\nmodel = \"m\"\n" + extra
	}
	cases := []struct {
		name, service, chats, wantErr string
	}{
		{"negative tokens at command", svc(""), chat("logtools_max_tokens = -5\n"), "commands.chats.c logtools_max_tokens must be positive"},
		{"negative results at service", svc("logtools_max_results = -1\n"), chat(""), "services.svc logtools_max_results must be positive"},
		{"negative context at command", svc(""), chat("logtools_max_context = -2\n"), "commands.chats.c logtools_max_context must be positive"},
		{"bad window at command", svc(""), chat("logtools_window = \"soon\"\n"), `commands.chats.c logtools_window "soon" is not a duration`},
		{"bad window at service", svc("logtools_window = \"12x\"\n"), chat(""), `services.svc logtools_window "12x" is not a duration`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := createTestConfigDir(t, `
[networks.testnet]
nick = "bot"
[[networks.testnet.servers]]
host = "irc.example.com"
`, map[string]string{"services.toml": tc.service, "chats.toml": tc.chats})
			defer os.RemoveAll(dir)
			_, err := loadConfigDir(dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test -run 'TestAIConfigApplyDefaults_LogTools|TestLogTools|TestLoadConfigDirLogTools|TestLoadConfigDirRejectsBadLogToolsKnobs|TestLoadConfigDirHiddenToolsDefault' . 2>&1 | tail -20`
Expected: FAIL — build errors `unknown field LogTools in struct literal`, `undefined: logToolsEnabled`.

- [ ] **Step 3: Implement in `config.go`**

(a) In `AIConfig`, after the `BBCode *bool` field:

```go
	// LogTools offers the IRC-log tools (query_channel_logs,
	// search_channel_logs) on this command's non-generator turns. Opt-in:
	// cascade command > service > false, materialized in ApplyDefaults like
	// BBCode. Effective only while [logging] is enabled (logToolsAvailable).
	LogTools *bool `toml:"logtools"`
	// Chat-turn log-tool limits (spec 2026-12-14-irc-log-search-design.md
	// §8): the per-call result budget (tokens), the hard caps on the search
	// tool's limit/context arguments, and the transcript tool's default
	// window. Cascade command > service > default; negatives and an
	// unparseable window are load errors (validateLogToolsKnobs).
	LogToolsMaxTokens  int    `toml:"logtools_max_tokens"`
	LogToolsMaxResults int    `toml:"logtools_max_results"`
	LogToolsMaxContext int    `toml:"logtools_max_context"`
	LogToolsWindow     string `toml:"logtools_window"`
```

(b) In `Service`, after its `BBCode *bool` field, add the same five fields (identical tags; comment `// IRC log tools on chat turns — see the AIConfig fields`).

(c) At the end of `ApplyDefaults` (before its closing brace):

```go
	// IRC log tools on chat turns (spec 2026-12-14-irc-log-search-design.md
	// §8): command > service > defaults, materialized like bbcode.
	if cfg.LogTools == nil {
		cfg.LogTools = service.LogTools
	}
	if cfg.LogTools == nil {
		v := false
		cfg.LogTools = &v
	}
	if cfg.LogToolsMaxTokens == 0 {
		cfg.LogToolsMaxTokens = service.LogToolsMaxTokens
	}
	if cfg.LogToolsMaxTokens <= 0 {
		cfg.LogToolsMaxTokens = defaultLogToolsMaxTokens
	}
	if cfg.LogToolsMaxResults == 0 {
		cfg.LogToolsMaxResults = service.LogToolsMaxResults
	}
	if cfg.LogToolsMaxResults <= 0 {
		cfg.LogToolsMaxResults = defaultLogToolsMaxResults
	}
	if cfg.LogToolsMaxContext == 0 {
		cfg.LogToolsMaxContext = service.LogToolsMaxContext
	}
	if cfg.LogToolsMaxContext <= 0 {
		cfg.LogToolsMaxContext = defaultLogToolsMaxContext
	}
	if cfg.LogToolsWindow == "" {
		cfg.LogToolsWindow = service.LogToolsWindow
	}
	if cfg.LogToolsWindow == "" {
		cfg.LogToolsWindow = defaultLogToolsWindow
	}
```

(d) After `resolveHiddenMCPToolsFrom`, add the resolvers and validator:

```go
// IRC log tools on chat turns (spec 2026-12-14-irc-log-search-design.md §8).

const (
	defaultLogToolsMaxTokens  = 4000
	defaultLogToolsMaxResults = 50
	defaultLogToolsMaxContext = 10
	defaultLogToolsWindow     = "1h"
)

// logToolsEnabled reads the materialized opt-in (false for hand-built
// configs whose ApplyDefaults never ran).
func logToolsEnabled(cfg AIConfig) bool {
	return cfg.LogTools != nil && *cfg.LogTools
}

// logToolsAvailable reports whether the log tools are offered for cfg:
// opted in AND [logging] enabled — there is nothing to search otherwise.
func logToolsAvailable(cfg AIConfig) bool {
	if !logToolsEnabled(cfg) {
		return false
	}
	enabled := false
	readConfig(func() { enabled = config.Logging.Enabled })
	return enabled
}

// logToolsSettings is the effective chat-turn configuration of the log tools.
type logToolsSettings struct {
	MaxTokens, MaxResults, MaxContext int
	Window                            string
}

// logToolsSettingsFor resolves cfg's settings, defaulting unset values
// (hand-built configs that skipped ApplyDefaults).
func logToolsSettingsFor(cfg AIConfig) logToolsSettings {
	s := logToolsSettings{
		MaxTokens:  cfg.LogToolsMaxTokens,
		MaxResults: cfg.LogToolsMaxResults,
		MaxContext: cfg.LogToolsMaxContext,
		Window:     cfg.LogToolsWindow,
	}
	if s.MaxTokens <= 0 {
		s.MaxTokens = defaultLogToolsMaxTokens
	}
	if s.MaxResults <= 0 {
		s.MaxResults = defaultLogToolsMaxResults
	}
	if s.MaxContext <= 0 {
		s.MaxContext = defaultLogToolsMaxContext
	}
	if s.Window == "" {
		s.Window = defaultLogToolsWindow
	}
	return s
}

// logToolsLoggingMismatch reports a command that opts into the log tools
// while [logging] is disabled — load-time WARN material (the tools stay
// configured but are never offered).
func logToolsLoggingMismatch(cfg AIConfig, loggingEnabled bool) bool {
	return logToolsEnabled(cfg) && !loggingEnabled
}

// validateLogToolsKnobs rejects negative caps and an unparseable window; a
// zero int or empty window means unset (takes the cascade/default). where
// names the config location for the error message.
func validateLogToolsKnobs(maxTokens, maxResults, maxContext int, window, where string) error {
	if maxTokens < 0 {
		return fmt.Errorf("%s logtools_max_tokens must be positive (got %d)", where, maxTokens)
	}
	if maxResults < 0 {
		return fmt.Errorf("%s logtools_max_results must be positive (got %d)", where, maxResults)
	}
	if maxContext < 0 {
		return fmt.Errorf("%s logtools_max_context must be positive (got %d)", where, maxContext)
	}
	if window != "" {
		if _, ok := parseWindowDuration(window); !ok {
			return fmt.Errorf("%s logtools_window %q is not a duration (expected e.g. \"1h\", \"30m\", \"2d\")", where, window)
		}
	}
	return nil
}
```

(e) In `loadServicesFile`, after the `validateReasoningReplayFormat` call:

```go
		if err := validateLogToolsKnobs(service.LogToolsMaxTokens, service.LogToolsMaxResults, service.LogToolsMaxContext, service.LogToolsWindow, fmt.Sprintf("services.%s", name)); err != nil {
			return err
		}
```

(f) In `validateAIConfig`: the knobs are validated just BEFORE `cfg.ApplyDefaults(service)` (as the code block below shows), and the WARN runs just AFTER it — the defaults must be materialized first or the WARN is blind to the cascade:

```go
		if err := validateLogToolsKnobs(cfg.LogToolsMaxTokens, cfg.LogToolsMaxResults, cfg.LogToolsMaxContext, cfg.LogToolsWindow, fmt.Sprintf("commands.%s.%s", section, name)); err != nil {
			return cfg, err
		}
		cfg.ApplyDefaults(service)
		if logToolsLoggingMismatch(cfg, config.Logging.Enabled) {
			loggerCfg.Warn("logtools is set but [logging] is disabled — the log tools will not be offered", "command", fmt.Sprintf("commands.%s.%s", section, name))
		}
```

and in `loadReloadableDir`, the temp config that validation runs against must carry the live `[logging]` section (`tmpConfig.Logging = config.Logging`), or every `/reload` warns spuriously.

(g) The `hidden_tools` default (line ~851) becomes:

```go
		config.HiddenTools = []string{"register_background_job", "check_ban_history", "query_channel_logs", "search_channel_logs", "respond"}
```

- [ ] **Step 4: Document the knobs** (the repo's config-doc convention):

In `config/chats.toml`, after the `hidden_mcp_tool_sets` reference line:

```
#   logtools             (bool, default: false)     Offer the IRC-log tools on this command's chat turns: query_channel_logs (chronological transcript of a time range) and search_channel_logs (substring search with context lines, or a listing by event type and nick — "when did X quit", "the last topics"). Scope is the current channel plus network-wide quit/nick events; never other channels. Requires [logging] enabled in config.toml (a logtools command loads with a WARN and offers nothing while logging is off). Not gated on mcps — it is an explicit opt-in to tool calling. Cascade: command > service > false.
#   logtools_max_tokens  (int, default: 4000)      Chat turns: per-call token budget for log-tool results (keep-newest; truncation is disclosed in the result). A turn's log-tool results are capped at 3x this in total — further calls answer with a budget-exhausted error. Generators use [section.log] max_tokens instead. Cascade: command > service > 4000.
#   logtools_max_results (int, default: 50)        Hard cap on search_channel_logs' limit argument (values above it are clamped and the result says so). Cascade: command > service > 50.
#   logtools_max_context (int, default: 10)        Hard cap on search_channel_logs' context argument (lines before/after each match). Cascade: command > service > 10.
#   logtools_window      (duration string, default: "1h") Chat turns: query_channel_logs' default window when the model omits it. Units s/m/h/d. Cascade: command > service > "1h".
```

After the `view_image` paragraph (which ends `…disabled_builtin_tools = ["view_image"]`.):

```
#
# Builtin tools: IRC log — offered when logtools = true (and [logging] is
#   enabled): query_channel_logs (chronological transcript; defaults to
#   logtools_window) and search_channel_logs (newest-first hits with up to
#   `context` lines around each, or a listing by events/nick over all
#   history). Results fit logtools_max_tokens per call and 3x that per turn.
#   Both are hidden by default (root hidden_tools), so no 🔧 notice fires
#   unless an admin unhides them; disable per command/service via
#   disabled_builtin_tools.
```

In its example block, after `# hidden_mcp_tool_sets = ["img-async-management"]`:

```
# logtools = true
# logtools_max_tokens = 4000
# logtools_max_results = 50
# logtools_max_context = 10
# logtools_window = "1h"
```

In `config/services.toml`, after the `hidden_mcp_tool_sets` reference line (one-phrase deferral, the owner convention):

```
#   logtools             (bool, default: false)     (cascades to commands) Offer the IRC-log tools on chat turns. See chats.toml logtools entry for the full description.
#   logtools_max_tokens  (int, default: 4000)      (cascades to commands) Per-call token budget for log-tool results. See chats.toml logtools_max_tokens.
#   logtools_max_results (int, default: 50)        (cascades to commands) Hard cap on search_channel_logs' limit. See chats.toml logtools_max_results.
#   logtools_max_context (int, default: 10)        (cascades to commands) Hard cap on search_channel_logs' context. See chats.toml logtools_max_context.
#   logtools_window      (duration string, default: "1h") (cascades to commands) Transcript default window on chat turns. See chats.toml logtools_window.
```

and in its example block, after `# hidden_mcp_tool_sets = ["img-async-management"]`:

```
# logtools = true
# logtools_max_tokens = 4000
# logtools_max_results = 50
# logtools_max_context = 10
# logtools_window = "1h"
```

In `config/config.toml`, in the `[logging] options` list after the `flush_interval` line:

```
#   Search index: every period file also carries an FTS5 trigram index over message text (created by the
#   writer, kept current by an insert trigger; roughly 3-5x the indexed text on disk). On the first boot
#   after upgrading, pre-existing period files are indexed once in the background in small chunks; until a
#   file is indexed, searches on it scan instead (same results, slower).
```

In BOTH `config/config.toml` and `config/generators.toml`, replace every occurrence of the exact text `"query_channel_logs", "respond"]` with `"query_channel_logs", "search_channel_logs", "respond"]` (the `hidden_tools` default restated: twice in config.toml, once in generators.toml).

In `config/generators.toml`, replace the two-line NOTE:

```
#                                               NOTE: QUIT and NICK are network-scoped in the logs (no channel) and never match
#                                               a channel query — including them has no effect.
```

with:

```
#                                               NOTE: QUIT and NICK are network-scoped in the logs (no channel). Naming them
#                                               adds the NETWORK's quit/nick-change rows to the transcript (they carry no
#                                               channel); otherwise they stay out of scope.
```

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go test -run 'TestAIConfigApplyDefaults|TestLogTools|TestLoadConfigDir|TestHiddenTools' . 2>&1 | tail -20`
Expected: PASS.

- [ ] **Step 6: Whole-struct expectations, static checks, full suite, commit**

Run: `go fmt ./... && go vet ./... && go test ./... 2>&1 | tail -30`
Expected: every package `ok`. If a test elsewhere compares a whole `AIConfig`/`Service` literal against a loaded command and now differs by exactly the five new defaulted fields, add those fields to its expected literal — that is the cascade working, not a regression; anything else that fails is a real defect.

```bash
git add config.go config_test.go config/chats.toml config/services.toml config/config.toml config/generators.toml
git commit -m "feat(config): logtools knobs — opt-in log tools on chat turns with per-call, per-turn and argument caps"
```

- [ ] **Step 7: Review** — spec-compliance and code-quality review against spec §8 and the repo's config-doc convention; fix every finding and re-run Step 6.

---

### Task 6: The tools — definitions, handlers, dispatch, chat-turn wiring

> **Amended during execution.** Four defects in the code below, each fixed with RED-first evidence in the implementer's report: (1) the search handler RESOLVES the range grammar (`spec.searchRange(now)`) before the budget check and the search — the handler below only validated the spec, so a bad `window` or a `to` without `from` reached the search instead of erroring first (the plan's own `TestHandleSearchChannelLogsValidationBeforeSearch` failed on the plan's code); (2) `logToolContext`'s ephemeral (generator) branch defaults a COPY of the generator's spec — a hand-built spec with a zero `max_tokens` otherwise got the chat-turn "budget exhausted" error on a generator turn; (3) the search INFO line truncates the query (`truncateForLog`), per spec §10; (4) the `TestHandleSearchChannelLogsPerTurnBudget` stub sets `Range: "all time"` (the stub below leaves it empty while its expected header names a range). (5) the DEFAULT `limit` (20) is clamped to `logtools_max_results` too — silently, with no header note; the clamp below ran only on an explicitly supplied argument, so a cap below 20 let the search run with `Limit = 20`. Nine tests beyond the plan pin mutation-survived constraints. Carried from Task 5's review: `logtools` added to generators.toml's "Not useful for generators (stateless)" list.
>
> **Final fix wave (whole-branch review):** (a) the footer below read "older matchs" — a user-facing typo in the plan's own wording, surfaced by the wave's new tests; it now reads "older match" / "older matches"; (b) the header gains a TRIM clause (`, newest block trimmed to fit the {budget}-token budget; narrow with window/from/to, nick, or events`) when `res.Trimmed`, and the over-budget clause below is kept only for the one-row absolute floor — when both hold, the over-budget clause wins; (c) the two ERROR lines (`channel log query failed`, `channel log search failed`) carry `tool`; (d) `handleSearchChannelLogs` checks `cr.ephemeral` BEFORE calling `logToolContext`, so a generator turn no longer pays the defaulting work before being refused; (e) a comment notes that the per-turn count (`logTokensUsed`) covers rendered lines only — the header and footer ride uncounted.
>
> **Polish pass** (owner-requested, after the final re-review; the twelve deferred minors closed in one pass): (a) SUPERSEDES (b) above — the header's "narrow with …" guidance is ONE clause, always the LAST, at most once: the more-matches clause carries it when `More`; otherwise a standalone `;` clause does, exactly when the result was cut by SIZE (`Trimmed || Tokens > budget`); a size-cut result's guidance is `a smaller context, window/from/to, nick, or events`, while a `More`-only result's and the footer's is the plain list (`TestRenderLogSearchResultAdvisoryClause`); (b) the handler passes `chatRunner.ctx`; a cancelled or timed-out search logs NO ERROR line and returns the tool result `error: search canceled` (`TestHandleSearchChannelLogsCanceledTurn`).


**Files:**
- Create: `logtools.go`
- Create: `logtools_test.go`
- Modify: `generators.go` (the log tool code moves out), `aiCmds.go` — `chatRunner` struct (line ~257), `getTools` (line ~586), `toolDefsForConfig` (line ~630), `executeToolCalls` (line ~1539), `getToolServerName` (line ~2669), `chat()` (line ~2323)

**Interfaces:**
- Consumes: Task 3's `searchChannelLogFn`, `LogSearchSpec`, `LogSearchResult`, `applyLogSearchDefaults`, `validateLogSearchSpec`; Task 2's `validateLogEvents`, `defaultLogSearchLimit`; Task 4's `fetchChannelLog`/`LogQuerySpec.Nick`/`FetchCap`/`LogWindowResult.FetchCapped`/`transcriptFetchCap`; Task 5's `logToolsAvailable`, `logToolsSettings`, `logToolsSettingsFor`; existing `applyLogQueryDefaults`, `errLogWindowTooLarge`, `logQueryRowCap`, `formatDuration`, `pluralize` (reload_report.go), `truncateForLog`, `toolResultLogLimit`, `isToolDisabled`, `isToolHidden`; test helpers `newGeneratorToolTestRunner`, `generatorLogToolCall`, `lastToolResultText` (generators_test.go), `withLoggingEnabled` (config_test.go, Task 5), `chatGate*`/`setChatGateServices` (sessionGate_test.go), `setupTestDB`, `createTestSession`, `insertTestMessage`, `ensureTestUser`, `makeTestAIConfig`.
- Produces:
  - `const searchChannelLogsToolName = "search_channel_logs"` (`queryChannelLogsToolName` moves here from generators.go)
  - `var logTools map[string]func(cr *chatRunner, turn *turnContext, call ToolCall)`
  - `const logToolsTurnBudgetMult = 3`
  - `func channelLogQueryToolDef(defaultWindow string, now time.Time, chat bool) Tool`, `func searchChannelLogsToolDef(now time.Time, s logToolsSettings) Tool`
  - `type eventList []string`, `type logToolArgs struct{…}`, `type searchToolArgs struct{…}`
  - `type logToolContext struct{…}`, `func (cr *chatRunner) logToolContext() (*logToolContext, bool)`
  - `func (cr *chatRunner) remainingLogBudget(tc *logToolContext) (remain, used, capTotal int)`
  - `func handleChannelLogQuery(...)`, `func handleSearchChannelLogs(...)`, `func renderLogSearchResult(...)`
  - `chatRunner.channelRaw string`, `chatRunner.logTokensUsed int`

- [ ] **Step 1: Write the failing tests** — create `logtools_test.go`:

```go
package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lrstanley/girc"
	"github.com/stretchr/testify/assert"
)

// newChatLogToolTestRunner builds a NON-ephemeral runner whose command opted
// into the log tools, with [logging] enabled for the test.
func newChatLogToolTestRunner(t *testing.T) *chatRunner {
	t.Helper()
	withLoggingEnabled(t, true)
	cr := newGeneratorToolTestRunner(false, nil)
	cr.cfg = AIConfig{
		Name: "chat", Model: "m", ToolVerbose: boolPtr(false),
		LogTools: boolPtr(true), LogToolsMaxTokens: 4000, LogToolsMaxResults: 50, LogToolsMaxContext: 10, LogToolsWindow: "1h",
	}
	cr.channel, cr.channelRaw = "#st", "#St"
	return cr
}

// runLogToolForTest executes one log-tool call and returns the tool result.
func runLogToolForTest(t *testing.T, cr *chatRunner, call ToolCall) string {
	t.Helper()
	turn := newEphemeralTurnContext(nil)
	turn.Add(ChatMessage{Role: RoleUser, Content: "go"})
	cr.executeToolCalls(turn, []ToolCall{call})
	return lastToolResultText(t, turn)
}

func namedToolCall(name, id, argsJSON string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: argsJSON}}
}

func logToolNames(tools []Tool) []string {
	names := make([]string, len(tools))
	for i, tl := range tools {
		names[i] = tl.Function.Name
	}
	return names
}

func TestToolDefsForConfigLogToolsGated(t *testing.T) {
	on := AIConfig{LogTools: boolPtr(true), LogToolsWindow: "2h", LogToolsMaxResults: 30, LogToolsMaxContext: 4}
	withLoggingEnabled(t, true)
	assert.Equal(t, []string{queryChannelLogsToolName, searchChannelLogsToolName}, logToolNames(toolDefsForConfig(on)),
		"no MCP servers configured: the log tools stand alone (not gated on MCP tools)")

	withLoggingEnabled(t, false)
	assert.Empty(t, toolDefsForConfig(on), "logging disabled: nothing to search, nothing offered")

	withLoggingEnabled(t, true)
	assert.Empty(t, toolDefsForConfig(AIConfig{LogTools: boolPtr(false)}), "the opt-in is off")
	assert.Empty(t, toolDefsForConfig(AIConfig{}), "nil (hand-built) reads as off")

	on.DisabledBuiltinTools = []string{searchChannelLogsToolName}
	assert.Equal(t, []string{queryChannelLogsToolName}, logToolNames(toolDefsForConfig(on)), "a disabled tool is left out of the definitions")
}

func TestSearchChannelLogsToolDefTeachesBehavior(t *testing.T) {
	def := searchChannelLogsToolDef(time.Date(2026, 12, 14, 19, 4, 0, 0, time.UTC), logToolsSettings{MaxResults: 30, MaxContext: 4})
	f := def.Function
	assert.Equal(t, searchChannelLogsToolName, f.Name)
	assert.Regexp(t, `The current time is Monday 2026-12-14 19:04`, f.Description)
	assert.Contains(t, f.Description, "newest first")
	assert.Contains(t, f.Description, "scope is this channel, plus network-wide quit/nick-change events")
	assert.Contains(t, f.Description, "shorter than 3 characters")
	params := f.Parameters.(map[string]any)
	props := params["properties"].(map[string]any)
	for _, p := range []string{"query", "nick", "events", "window", "from", "to", "limit", "context"} {
		assert.Contains(t, props, p, "parameter %q", p)
	}
	assert.Equal(t, []string{}, params["required"], "every argument is optional")
	assert.Contains(t, props["limit"].(map[string]any)["description"], "at most 30")
	assert.Contains(t, props["context"].(map[string]any)["description"], "at most 4")
}

func TestChannelLogQueryToolDefKeepsGeneratorContract(t *testing.T) {
	gen := channelLogQueryToolDef("24h", time.Date(2026, 12, 14, 19, 4, 0, 0, time.UTC), false)
	assert.Contains(t, gen.Function.Description, "default 24h)")
	assert.Regexp(t, `The current time is \w+day 20\d\d-\d\d-\d\d \d\d:\d\d`, gen.Function.Description)
	props := gen.Function.Parameters.(map[string]any)["properties"].(map[string]any)
	assert.Contains(t, props, "nick")
	assert.Contains(t, props, "events")

	chat := channelLogQueryToolDef("1h", time.Now(), true)
	assert.Contains(t, chat.Function.Description, "default 1h)")
	assert.Contains(t, chat.Function.Description, "search_channel_logs")
}

func TestHandleSearchChannelLogsChatTurn(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var gotSpec LogSearchSpec
	var gotNetwork, gotRaw, gotNorm, gotModel string
	var gotBudget int
	searchChannelLogFn = func(spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
		gotSpec, gotNetwork, gotRaw, gotNorm, gotModel, gotBudget = spec, network, channelRaw, channelNorm, model, budget
		res := &LogSearchResult{Found: 3, Range: "all time", More: true, Blocks: []LogSearchBlock{
			{{row: ircLog{ID: 9, Channel: "#chan", Command: "PRIVMSG", Nick: "bob", Message: "needle nine", CreatedAt: time.Date(2026, 12, 13, 14, 2, 0, 0, time.UTC)}, hit: true}},
			{{row: ircLog{ID: 5, Channel: "#chan", Command: "PRIVMSG", Nick: "bob", Message: "needle five", CreatedAt: time.Date(2026, 11, 30, 9, 15, 0, 0, time.UTC)}, hit: true}},
			{{row: ircLog{ID: 1, Channel: "#chan", Command: "PRIVMSG", Nick: "bob", Message: "needle one", CreatedAt: time.Date(2026, 11, 1, 9, 15, 0, 0, time.UTC)}, hit: true}},
		}}
		res.ApplyBudget(60, func(string) int { return 10 }) // three 2-line blocks: only two fit
		return res, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle","nick":"Bob","limit":500,"context":40}`))

	assert.Equal(t, "testnet", gotNetwork)
	assert.Equal(t, "#St", gotRaw, "the raw channel spelling rides to the search")
	assert.Equal(t, "#st", gotNorm)
	assert.Equal(t, "m", gotModel)
	assert.Equal(t, 50, gotSpec.Limit, "limit clamped to logtools_max_results")
	assert.Equal(t, 10, gotSpec.Context, "context clamped to logtools_max_context")
	assert.Equal(t, "needle", gotSpec.Query)
	assert.Equal(t, "Bob", gotSpec.Nick)
	assert.Equal(t, 4000, gotBudget, "a fresh turn has the whole per-call budget")
	assert.Equal(t, 50, cr.logTokensUsed, "two blocks (40 tokens) plus the separator (10)")

	assert.Contains(t, result, "Found 3 matching lines in #st on testnet (all time; events: PRIVMSG, NOTICE, TOPIC, KICK; nick: Bob), newest first, 10 lines of context, limit 500 clamped to 50, context 40 clamped to 10, showing the newest 2; more matches may exist — narrow with window/from/to, nick, or events:")
	assert.Contains(t, result, "--- 2026-12-13 ---\n> [14:02] <bob> needle nine\n---\n--- 2026-11-30 ---\n> [09:15] <bob> needle five")
	assert.Contains(t, result, "[... 1 older match not shown to fit the 4000-token budget — narrow with window/from/to, nick, or events ...]")
}

func TestHandleSearchChannelLogsDisclosesOverBudgetFloor(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	searchChannelLogFn = func(spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		// ApplyBudget's floor in miniature: one block that alone busts the budget.
		return &LogSearchResult{Found: 1, Shown: 1, Tokens: 9000, Range: "all time", Lines: []string{"--- 2026-12-13 ---", "> [14:02] <bob> one very long line"}}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Contains(t, result, ", 9000 tokens — the newest block alone exceeds the 4000-token budget:")
	assert.Equal(t, 9000, cr.logTokensUsed, "the over-budget result still counts against the turn")
}

func TestHandleSearchChannelLogsPerTurnBudget(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var gotBudgets []int
	searchChannelLogFn = func(spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
		gotBudgets = append(gotBudgets, budget)
		return &LogSearchResult{}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	cr.logTokensUsed = 10000 // of the 12000-token per-turn cap (3 × 4000)
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Equal(t, []int{2000}, gotBudgets, "the per-call budget shrinks to what the turn has left")
	assert.Contains(t, result, "No matching lines found in #st on testnet (all time; events: PRIVMSG, NOTICE, TOPIC, KICK).")

	cr.logTokensUsed = 12000
	result = runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c2", `{"query":"needle"}`))
	assert.Len(t, gotBudgets, 1, "an exhausted turn never reaches the search")
	assert.Equal(t, "error: log tool budget for this turn is exhausted (used 12000 of 12000 tokens) — answer with what you already have", result)
}

func TestHandleSearchChannelLogsNotOfferedToGenerators(t *testing.T) {
	setupNoticesDefaults(t)
	lq := &generatorLogQuery{spec: LogQuerySpec{Window: "24h", MaxTokens: 60000, Events: defaultLogEvents}, channelRaw: "#St", channel: "#st", name: "summary"}
	cr := newGeneratorToolTestRunner(true, lq)
	assert.Equal(t, []string{queryChannelLogsToolName}, logToolNames(cr.getTools()), "generators keep exactly the transcript tool")
	result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"query":"needle"}`))
	assert.Equal(t, "error: search_channel_logs is not available on this command", result)
}

func TestHandleSearchChannelLogsValidationBeforeSearch(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	searchChannelLogFn = func(spec LogSearchSpec, network, channelRaw, channelNorm, model string, budget int, now time.Time) (*LogSearchResult, error) {
		t.Fatal("the search must not run for invalid arguments")
		return nil, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)

	cases := []struct{ id, args, wantErr string }{
		{"short", `{"query":"ab"}`, "shorter than 3 characters"},
		{"both", `{"window":"1h","from":"2026-10-06 18:00"}`, "provide either window or from/to, not both"},
		{"event", `{"events":["FOO"]}`, `"FOO" is not a loggable IRC command`},
		{"nul", `{"query":"a\u0000b"}`, "NUL"},
		{"window", `{"window":"12x"}`, "invalid window duration"},
		{"to", `{"query":"x","to":"2026-10-06 18:00"}`, `"from"`},
		{"json", `{not json`, "failed to parse tool arguments"},
	}
	for _, tc := range cases {
		result := runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c_"+tc.id, tc.args))
		assert.Contains(t, result, "error: ", tc.id)
		assert.Contains(t, result, tc.wantErr, "args %s", tc.args)
	}
}

func TestHandleSearchChannelLogsAcceptsEventsAsString(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var got LogSearchSpec
	searchChannelLogFn = func(spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		got = spec
		return &LogSearchResult{}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)

	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{"events":"QUIT","nick":"bob"}`))
	assert.Equal(t, []string{"QUIT"}, got.Events, `"events": "QUIT" is one event, not a parse error`)
	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c2", `{"events":["QUIT","NICK"]}`))
	assert.Equal(t, []string{"QUIT", "NICK"}, got.Events)
	runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c3", `{"events":[]}`))
	assert.Equal(t, defaultLogEvents, got.Events, "an explicit empty list means the default")
}

func TestHandleSearchChannelLogsDefaultsForZeroAndNegativeArgs(t *testing.T) {
	setupNoticesDefaults(t)
	orig := searchChannelLogFn
	var got LogSearchSpec
	searchChannelLogFn = func(spec LogSearchSpec, _ string, _, _, _ string, _ int, _ time.Time) (*LogSearchResult, error) {
		got = spec
		return &LogSearchResult{}, nil
	}
	t.Cleanup(func() { searchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)

	for i, args := range []string{`{"query":"needle","limit":0,"context":0}`, `{"query":"needle","limit":-5,"context":-3}`, `{"query":"needle"}`} {
		runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c"+string(rune('0'+i)), args))
		assert.Equal(t, 20, got.Limit, "args %s", args)
		assert.Equal(t, 0, got.Context, "args %s", args)
	}
}

func TestHandleChannelLogQueryChatTurn(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	var gotSpec LogQuerySpec
	var gotRaw string
	fetchChannelLogFn = func(spec LogQuerySpec, network, channelRaw, channelNorm, model string, now time.Time) (*LogWindowResult, error) {
		gotSpec, gotRaw = spec, channelRaw
		return &LogWindowResult{Lines: []string{"[09:00] <a> hello"}, Tokens: 5, TotalLines: 1, FetchCapped: true}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{"nick":"Bob","events":["QUIT"]}`))
	assert.Equal(t, "1h", gotSpec.Window, "chat turns default to logtools_window")
	assert.Equal(t, 800, gotSpec.FetchCap, "the fetch cap is budget/5")
	assert.Equal(t, 4000, gotSpec.MaxTokens)
	assert.Equal(t, "Bob", gotSpec.Nick)
	assert.Equal(t, []string{"QUIT"}, gotSpec.Events, "the tool argument overrides the default event set")
	assert.Equal(t, "#St", gotRaw, "the raw channel spelling rides to the fetch")
	assert.Equal(t, 5, cr.logTokensUsed)
	assert.Contains(t, result, "Channel activity for #st on testnet, last 1h0m (1 lines, 5 tokens) (only the newest 800 lines of this range were read — use a narrower window for older lines):")
	assert.Contains(t, result, "[09:00] <a> hello")
}

func TestHandleChannelLogQueryUnknownEvent(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	fetchChannelLogFn = func(spec LogQuerySpec, network, channelRaw, channelNorm, model string, now time.Time) (*LogWindowResult, error) {
		t.Fatal("the fetch must not run for an unknown event")
		return nil, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })
	cr := newChatLogToolTestRunner(t)
	result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{"events":["NOPE"]}`))
	assert.Contains(t, result, `error: events: "NOPE" is not a loggable IRC command`)
}

func TestHandleChannelLogQueryEmptyChannelRawMatchesNormalizedOnly(t *testing.T) {
	setupNoticesDefaults(t)
	orig := fetchChannelLogFn
	var gotRaw string
	fetchChannelLogFn = func(spec LogQuerySpec, network, channelRaw, channelNorm, model string, now time.Time) (*LogWindowResult, error) {
		gotRaw = channelRaw
		return &LogWindowResult{}, nil
	}
	t.Cleanup(func() { fetchChannelLogFn = orig })

	cr := newChatLogToolTestRunner(t)
	cr.channelRaw = "" // an async-delivery runner knows only the normalized channel
	result := runLogToolForTest(t, cr, generatorLogToolCall("c1", `{}`))
	assert.Empty(t, gotRaw)
	assert.Equal(t, []string{"#st"}, logScopeChannels(gotRaw, "#st", defaultLogEvents), "a single-entry scope, no duplicates")
	assert.Contains(t, result, "No channel activity found in the last 1h0m.")
}

func TestLogToolsHonorDisabledBuiltinTools(t *testing.T) {
	setupNoticesDefaults(t)
	cr := newChatLogToolTestRunner(t)
	cr.cfg.DisabledBuiltinTools = []string{searchChannelLogsToolName, queryChannelLogsToolName}
	assert.Contains(t, runLogToolForTest(t, cr, namedToolCall(searchChannelLogsToolName, "c1", `{}`)), "is disabled for this command")
	assert.Contains(t, runLogToolForTest(t, cr, generatorLogToolCall("c2", `{}`)), "is disabled for this command")
}

func TestGetToolServerNameLabelsLogToolsBuiltin(t *testing.T) {
	assert.Equal(t, "builtin", getToolServerName(queryChannelLogsToolName))
	assert.Equal(t, "builtin", getToolServerName(searchChannelLogsToolName))
}

func TestCountRequestTokensIncludesLogToolDefs(t *testing.T) {
	withLoggingEnabled(t, true)
	msgs := []ChatMessage{{Role: RoleUser, Content: "hi"}}
	off := countRequestTokens("gpt-4o", msgs, toolDefsForConfig(AIConfig{}))
	on := countRequestTokens("gpt-4o", msgs, toolDefsForConfig(AIConfig{LogTools: boolPtr(true)}))
	assert.Equal(t, 0, off.Tools)
	assert.Equal(t, 2, on.Tools, "/tokencount sees the same definitions the request will carry")
	assert.Greater(t, on.ToolTokens, off.ToolTokens)
}

func TestChatSetsRunnerChannelRaw(t *testing.T) {
	setupTestDB(t)
	setupNoticesDefaults(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatGateCompletion(w, "ok")
	}))
	t.Cleanup(server.Close)
	setChatGateServices(t, server.URL+"/v1")

	runnerCh := make(chan *chatRunner, 1)
	orig := newChatRunnerFn
	newChatRunnerFn = func(network Network, client *girc.Client, cfg AIConfig, ctx context.Context, out chan<- string) chatRunnerInterface {
		cr := newChatRunner(network, client, cfg)
		runnerCh <- cr
		cr.ctx = ctx
		cr.outputCh = out
		return cr
	}
	t.Cleanup(func() { newChatRunnerFn = orig })

	userID := ensureTestUser(t, "testnet", "valveuser")
	sid := createTestSession(t, "testnet", "#valve", "valveuser", "testchat", "", "")
	insertTestMessage(t, sid, "system", "sys")

	out := make(chan string, 50)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		chat(Network{Name: "testnet"}, chatGateClient(), chatGateEvent("valveuser", "#Valve"), makeTestAIConfig(), context.Background(), out, chatGateUser(userID, "valveuser"), "hi")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("chat() never returned")
	}
	runner := <-runnerCh
	assert.Equal(t, "#Valve", runner.channelRaw, "the relayed spelling is what the log store matches")
	assert.Equal(t, normalizeIRC("#Valve", getCasemapping("testnet")), runner.channel, "the normalized channel is unchanged")
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test -run 'TestToolDefsForConfigLogToolsGated|TestSearchChannelLogsToolDef|TestChannelLogQueryToolDef|TestHandleSearchChannelLogs|TestHandleChannelLogQuery|TestLogToolsHonor|TestGetToolServerNameLabelsLogTools|TestCountRequestTokensIncludesLogToolDefs|TestChatSetsRunnerChannelRaw' . 2>&1 | tail -20`
Expected: FAIL — build errors `undefined: searchChannelLogsToolName`, `undefined: channelLogQueryToolDef`, `undefined: cr.channelRaw`.

- [ ] **Step 3: Write `logtools.go`**

```go
package main

import (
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
// (the per-run definition carries the configured default window and the
// current time). Chat turns offer both when the command opts in with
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
// builtinTools: the definitions are per-turn (current time, caps, default
// window) and the handlers read the runner's turn kind for scope + defaults.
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
			"description": "Range start, inclusive (date-time \"2006-01-02 15:04\", server-local, e.g. \"2026-10-06 18:00\"). Resolve day names from the current time in the tool description.",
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

func objectSchema(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": []string{}}
}

// logRangeGrammar is the window/from/to sentence shared by the generator and
// chat descriptions (one %s: the default window). One copy, so the two
// descriptions cannot drift apart on the argument grammar.
const logRangeGrammar = "Retrieve a recent span with window (a duration string of <number><unit> groups with units s, m, h, d, e.g. \"90m\", \"12h\", \"7d\"; default %s), or retrieve an explicit range with from and to (date-times \"2006-01-02 15:04\", server-local, inclusive; from is required, to defaults to now; provide either window or from/to, not both)."

// channelLogQueryToolDef builds query_channel_logs for either turn kind: the
// current time is embedded so the model can resolve "yesterday" into
// from/to, and chat turns (chat = true) get a description that points
// finding-specific-lines at search_channel_logs. The generator text is the
// pre-logtools description plus the trailing "Optional filters" sentence.
func channelLogQueryToolDef(defaultWindow string, now time.Time, chat bool) Tool {
	props := logRangeProperties()
	for k, v := range logToolFiltersProperties() {
		props[k] = v
	}
	clock := now.Format("Monday 2006-01-02 15:04")
	var desc string
	if chat {
		desc = fmt.Sprintf("Retrieve the transcript of this IRC channel's activity as timestamped lines in chronological order (newest last), with a header giving the covered time range and line/token counts; a keep-newest token budget is applied and any truncation is disclosed in the result. Use it to catch up on a span of channel activity; to find specific lines use search_channel_logs instead. The current time is %s. "+logRangeGrammar+" Resolve any time range the user names into whichever form fits, computing the dates from the current time. Optional filters: nick, events.", clock, defaultWindow)
	} else {
		desc = fmt.Sprintf("Retrieve the transcript of this IRC channel's activity. Returns timestamped lines (newest last) with a header giving the covered time range and line/token counts; a keep-newest token budget is applied and any truncation is disclosed in the result. Call this before summarizing or referencing channel history. The current time is %s. "+logRangeGrammar+" Resolve any time range the user names — \"yesterday\", \"last Tuesday evening\", \"since this morning\", \"the 3rd\" — into whichever form fits, computing the dates from the current time. Optional filters: nick, events.", clock, defaultWindow)
	}
	return Tool{Type: "function", Function: &FunctionDefinition{Name: queryChannelLogsToolName, Description: desc, Parameters: objectSchema(props)}}
}

// searchChannelLogsToolDef builds search_channel_logs; the caps in the
// argument descriptions are the command's effective ones.
func searchChannelLogsToolDef(now time.Time, s logToolsSettings) Tool {
	props := map[string]any{
		"query": map[string]any{
			"type":        "string",
			"description": "Text to find in the message text — a case-insensitive substring (a word or phrase, not an expression). Omit to list lines by events and nick instead.",
		},
		"limit": map[string]any{
			"type":        "integer",
			"description": fmt.Sprintf("Max matching lines to return. Default 20, at most %d.", s.MaxResults),
		},
		"context": map[string]any{
			"type":        "integer",
			"description": fmt.Sprintf("Lines of conversation before and after each match. Default 0, at most %d.", s.MaxContext),
		},
	}
	for k, v := range logRangeProperties() {
		props[k] = v
	}
	for k, v := range logToolFiltersProperties() {
		props[k] = v
	}
	desc := fmt.Sprintf("Search this IRC channel's logged history and return the matching lines, newest first. The scope is this channel, plus network-wide quit/nick-change events. Omit query to list lines by events and nick: events [\"QUIT\"] with a nick answers \"when did X quit\"; events [\"TOPIC\"] lists the last channel topics. Results are hit lines (marked \"> \") with up to `context` lines of surrounding conversation before and after. With no window and no from/to the whole retained history is searched, newest first, stopping at limit — narrow with window/from/to (date-times \"2006-01-02 15:04\", server-local), nick, or events when the result reports more matches. A query shorter than 3 characters cannot use the search index and needs a time range. Results fit a token budget; anything omitted is stated in the result. The current time is %s.", now.Format("Monday 2006-01-02 15:04"))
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
		return &logToolContext{
			network:    cr.network.Name,
			channel:    cr.logQuery.channel,
			channelRaw: cr.logQuery.channelRaw,
			name:       cr.logQuery.name,
			transcript: cr.logQuery.spec,
			settings:   logToolsSettings{MaxTokens: cr.logQuery.spec.MaxTokens, MaxResults: defaultLogToolsMaxResults, MaxContext: defaultLogToolsMaxContext},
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
			Window:   s.Window,
			Events:   append([]string(nil), defaultLogEvents...),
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
	spec := tc.transcript
	// Defense in depth: production specs are defaulted at config load and by
	// logToolContext; hand-built contexts (tests) may not be.
	applyLogQueryDefaults(&spec)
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
		cr.logger.Error("channel log query failed", "trigger", tc.name, "error", err)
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
		"trigger", tc.name, "window", spec.Window, "from", spec.From, "to", spec.To, "nick", spec.Nick, "events", spec.Events,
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
	tc, ok := cr.logToolContext()
	if !ok || cr.ephemeral { // search is a chat-turn tool; generators get the transcript only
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
	// the cap and is told. Absent, zero and negative all mean "default".
	var clampNotes []string
	if args.Limit != nil && *args.Limit > 0 {
		spec.Limit = *args.Limit
		if spec.Limit > tc.settings.MaxResults {
			clampNotes = append(clampNotes, fmt.Sprintf("limit %d clamped to %d", *args.Limit, tc.settings.MaxResults))
			spec.Limit = tc.settings.MaxResults
		}
	}
	if args.Context != nil && *args.Context > 0 {
		spec.Context = *args.Context
		if spec.Context > tc.settings.MaxContext {
			clampNotes = append(clampNotes, fmt.Sprintf("context %d clamped to %d", *args.Context, tc.settings.MaxContext))
			spec.Context = tc.settings.MaxContext
		}
	}
	applyLogSearchDefaults(&spec)
	if err := validateLogSearchSpec(&spec); err != nil {
		turn.Add(toolResultMsg(call.ID, "error: "+err.Error()))
		return
	}
	budget, used, capTotal := cr.remainingLogBudget(tc)
	if budget <= 0 {
		turn.Add(toolResultMsg(call.ID, logBudgetExhausted(used, capTotal)))
		return
	}
	started := time.Now()
	res, err := searchChannelLogFn(spec, tc.network, tc.channelRaw, tc.channel, cr.cfg.Model, budget, time.Now())
	if err != nil {
		cr.logger.Error("channel log search failed", "trigger", tc.name, "error", err)
		turn.Add(toolResultMsg(call.ID, "error: "+err.Error()))
		return
	}
	cr.logTokensUsed += res.Tokens
	cr.logger.Info("channel log search",
		"trigger", tc.name, "query", spec.Query, "nick", spec.Nick, "events", spec.Events, "range", res.Range,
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
	if res.Tokens > budget {
		// ApplyBudget's floor kept the newest block even though it alone
		// busts the budget — the model must know the result is over.
		fmt.Fprintf(&b, ", %d tokens — the newest block alone exceeds the %d-token budget", res.Tokens, budget)
	}
	if res.Dropped > 0 {
		fmt.Fprintf(&b, ", showing the newest %d", res.Shown)
	}
	if res.More {
		b.WriteString("; more matches may exist — narrow with window/from/to, nick, or events")
	}
	b.WriteString(":\n")
	b.WriteString(strings.Join(res.Lines, "\n"))
	if res.Dropped > 0 {
		fmt.Fprintf(&b, "\n[... %d %s not shown to fit the %d-token budget — narrow with window/from/to, nick, or events ...]",
			res.Dropped, pluralize(res.Dropped, "older match"), budget)
	}
	return b.String()
}
```

- [ ] **Step 4: Move the old code out of `generators.go`**

Delete from `generators.go`: the `fetchChannelLogFn` var and its comment, the `queryChannelLogsToolName` const, `generatorLogToolDef`, the `queryChannelLogsToolName` entry of `generatorTools`, `logCoverageRange`, and `handleGeneratorLogQuery`. `generatorLogQuery`, `generatorToolEntry`, `generatorRespondToolDef`, `handleGeneratorRespond` and `generator()` stay. Replace the `generatorTools` comment and map with:

```go
// generatorTools are the ephemeral-turn-only tools generators offer besides
// the log tools (respond for respond_tool generators — query_channel_logs
// lives in the logTools registry in logtools.go). Deliberately separate from
// the global builtinTools map: definitions are per-run and handlers need the
// runner's generator context. Both honor disabled_builtin_tools and
// hidden_tools exactly like builtins.
var generatorTools = map[string]generatorToolEntry{
	respondToolName: {handler: handleGeneratorRespond},
}
```

`generators.go`'s import block becomes exactly (the compiler confirms — `go build ./...` must pass):

```go
import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lrstanley/girc"
)
```

- [ ] **Step 5: Wire `aiCmds.go`** — six edits.

(a) In the `chatRunner` struct, after the `channel string` field:

```go
	// channelRaw is the channel as relayed in the triggering event — the
	// spelling the IRC log store matches. Empty on runners that only know
	// the normalized channel (async delivery): log queries then match that
	// alone (logtools.go).
	channelRaw string
```

and after the `responded bool` field:

```go
	// logTokensUsed is this turn's running total of log-tool result tokens
	// on chat turns — the per-turn cap's counter (logtools.go).
	logTokensUsed int
```

(b) In `getTools`, replace `tools = append(tools, generatorLogToolDef(cr.logQuery))` with:

```go
			tools = append(tools, channelLogQueryToolDef(cr.logQuery.spec.Window, time.Now(), false))
```

(c) Replace `toolDefsForConfig`'s body (keep its doc comment, and add one sentence: "The log tools are appended when the command opted in — see logtools.go."):

```go
func toolDefsForConfig(cfg AIConfig) []Tool {
	mcpTools := mcpToolDefsForConfig(cfg)
	if len(mcpTools) > 0 {
		mcpTools = append(mcpTools, getBuiltinToolDefs(cfg, cfg.DisabledBuiltinTools)...)
	}
	// The IRC log tools ride the explicit logtools opt-in and, like the
	// generator tools, are NOT gated on MCP tools existing (a command may
	// have no MCP servers at all). A disabled one is left out here exactly
	// as getBuiltinToolDefs leaves out a disabled builtin.
	if logToolsAvailable(cfg) {
		now := time.Now()
		s := logToolsSettingsFor(cfg)
		if !isToolDisabled(queryChannelLogsToolName, cfg.DisabledBuiltinTools) {
			mcpTools = append(mcpTools, channelLogQueryToolDef(s.Window, now, true))
		}
		if !isToolDisabled(searchChannelLogsToolName, cfg.DisabledBuiltinTools) {
			mcpTools = append(mcpTools, searchChannelLogsToolDef(now, s))
		}
	}
	return mcpTools
}
```

(d) In `executeToolCalls`, REPLACE the whole `if entry, ok := generatorTools[tc.Function.Name]; ok { … }` branch (from that line through its closing `continue` and `}`) with one merged lookup over both registries — the two kinds share the disabled check, the optional call notice, the INFO line and the handler call, so there is exactly one copy of that path:

```go
		// Non-MCP tools — the log tools (either turn kind) and the
		// generator-only tools — share one dispatch path: disabled check,
		// optional call notice, INFO line, handler.
		handler, kind := logTools[tc.Function.Name], "log tool"
		if handler == nil {
			if entry, ok := generatorTools[tc.Function.Name]; ok {
				handler, kind = entry.handler, "generator tool"
			}
		}
		if handler != nil {
			if isToolDisabled(tc.Function.Name, cr.cfg.DisabledBuiltinTools) {
				turn.Add(toolResultMsg(tc.ID, fmt.Sprintf("error: tool %q is disabled for this command", tc.Function.Name)))
				continue
			}
			if verbose && !isToolHidden(tc.Function.Name, hiddenTools) && len(visibleTools) <= 1 {
				cr.sendIRC(expandNotice(getNotices().Tools.Call, map[string]string{"server": "builtin", "tool": tc.Function.Name}))
			}
			cr.logger.Info(kind+" call", "tool", tc.Function.Name)
			handler(cr, turn, tc)
			continue
		}
```

(The INFO text stays `generator tool call` for generators — `kind+" call"`.)

(e) In `getToolServerName`, add as the FIRST statement:

```go
	if _, ok := logTools[toolName]; ok {
		return "builtin"
	}
```

(f) In `chat()`, directly after `runner.setChannel(channel, nick, userID)`:

```go
	runner.channelRaw = e.Params[0] // the relayed spelling — what the log store matches
```

- [ ] **Step 6: Run the tests to verify they pass**

Run: `go build ./... && go test -run 'TestToolDefsForConfigLogToolsGated|TestSearchChannelLogsToolDef|TestChannelLogQueryToolDef|TestHandle|TestLogToolsHonor|TestGetToolServerName|TestCountRequestTokensIncludesLogToolDefs|TestChatSetsRunnerChannelRaw|TestGetTools' -v . 2>&1 | tail -80`
Expected: PASS — the new tests AND every pre-existing `TestHandleGeneratorLogQuery*` / `TestGetTools*` test in `generators_test.go` (the generator path must be behavior-identical; they pin its headers).

- [ ] **Step 7: Static checks, full suite, commit**

Run: `go fmt ./... && go vet ./... && go test ./... 2>&1 | tail -15` — Expected: every package `ok`.

```bash
git add logtools.go logtools_test.go generators.go aiCmds.go
git commit -m "feat(logtools): search_channel_logs + query_channel_logs on opt-in chat turns — clamps, per-call budget, per-turn cap"
```

- [ ] **Step 8: Review** — spec-compliance and code-quality review against spec §5, §6, §7 and §9; fix every finding and re-run Step 7.

---

### Task 7: AGENTS.md and final verification

> **Amended during execution.** The bullet in Step 5 below is the ORIGINAL draft, written before implementation. The committed bullet (AGENTS.md, "IRC log search & chat-turn log tools") was rewritten FROM THE CODE and differs from the draft in many verified places — the backfill order (oldest first, live file last), the per-file write mutex and `IMMEDIATE` transactions, the context fetch by log position, the two statement shapes, the over-budget block trim, the measured figures — and its "Guarded by" list was rebuilt from `grep '^func Test'` because the plan's pre-written list predates the tests added during execution. AGENTS.md is the verified text; do not paste the draft.
>
> **Polish pass** (owner-requested, after the final re-review; the twelve deferred minors closed in one pass): the committed bullet was corrected again by the final whole-branch review's fix wave and by this pass (the two statement shapes, the trim rule, the header guidance, the context parameter, the lazy index predicate); AGENTS.md remains the verified text.

**Files:**
- Modify: `AGENTS.md` (subsystem bullets; three restatements of the `hidden_tools` default)

**Interfaces:** none — documentation only. Consumes the final shape of Tasks 1–6.

- [ ] **Step 1: Update the existing text** — five targeted edits in `AGENTS.md` (the repo's rule is "update only verified facts"; every name below exists after Task 6):

1. In the **Generators** bullet, replace the exact phrase

   `` (`generatorLogToolDef` — deliberately NOT a static `builtinTools` entry, and NOT gated on MCP tools existing, unlike the regular builtins) ``

   with

   `` (`channelLogQueryToolDef` in logtools.go — deliberately NOT a static `builtinTools` entry, and NOT gated on MCP tools existing, unlike the regular builtins) ``.
2. Same bullet, replace

   `` Dispatch rides the `generatorTools` registry branch in `executeToolCalls` (handler `handleGeneratorLogQuery`; visible-call notices label the server `builtin`) ``

   with

   `` Dispatch rides the `logTools` registry branch in `executeToolCalls` (handler `handleChannelLogQuery` in logtools.go; visible-call notices label the server `builtin`) ``.
3. Same bullet, replace

   `` Both generator tools are offered ONLY on ephemeral (generator) turns and are NEVER visible to chat commands or any other turn kind ``

   with

   `` Both generator tools are offered ONLY on ephemeral (generator) turns and are NEVER visible to chat commands or any other turn kind through the generator path (query_channel_logs itself now also rides opt-in chat turns via `logtools` — see the IRC log search bullet) ``.
4. Replace EVERY occurrence of the exact text `"query_channel_logs", "respond"]` with `"query_channel_logs", "search_channel_logs", "respond"]` (the `hidden_tools` default restated twice: the Generators bullet and the Builtin LLM tools bullet).
5. Insert the following bullet immediately BEFORE the line that begins `- **Streaming usage trailer**`:

```markdown
- **IRC log search & chat-turn log tools** (`logindex.go`, `logsearch.go`, `logtools.go`, Dec 2026; spec `docs/superpowers/specs/2026-12-14-irc-log-search-design.md`): FTS5 trigram search over the period files plus two model-facing tools on opt-in chat commands. INDEX: `LogWriter.openDB` calls `ensureLogSearchIndex` — an external-content FTS5 table `irc_logs_fts(message, content='irc_logs', content_rowid='id', tokenize='trigram')` plus an AFTER INSERT trigger (insert-only: logs are append-only; any future row-delete/update feature MUST add the external-content delete/update triggers first or MATCH goes stale). A `schema_meta` marker (`search_index = trigram-v1`) is the ONLY thing that lets a search use the index: a brand-new period file is born marked, a pre-existing one is left unmarked for the boot backfill (`startLogSearchBackfill`, started by `initLogWriter`, cancelled by `stopLogWriter`, registered with `wg`) — newest file first, per file a CLEAN SLATE (drop + recreate; never trust a partial index), rows copied in chunks of 2000 ids in separate transactions up to a `MAX(id)` snapshot, then the marker. Chunked because a whole-file `'rebuild'` holds the write lock for its whole duration and past the writer's 5s `busy_timeout` the writer's batch FAILS and those log entries are lost; exactly-once holds by construction (rows ≤ the snapshot are the backfill's, rows above are the trigger's, ids are monotonic — pinned with FTS5 `'integrity-check'` under a concurrent writer); a restart mid-backfill redoes that file from a clean slate. Until a file is marked, searches on it SCAN (LIKE decides — the same rows, slower), so correctness never waits on the backfill. MATCHING (`logsearch.go`): LIKE is the semantic definition (ASCII case-insensitive substring; `\` `%` `_` escaped by `escapeLike`); the trigram conjunct `id IN (SELECT rowid FROM irc_logs_fts WHERE irc_logs_fts MATCH ?)` is a pure ACCELERATOR, used only on marked files for queries of ≥3 code points, with the term wrapped by `ftsPhrase` (ONE quoted FTS5 string, embedded `"` doubled — URLs, `NEAR(`, bare `AND` stay literal); shorter terms cannot use the index and REQUIRE a time range (error otherwise). SCOPE SET (`logScopeChannels`): the channel's raw + normalized spellings, plus `''` when the event filter names QUIT/NICK (network-scoped rows) — equivalent to `channel IN (…) OR channel = ''` as a single IN constraint; the transcript path uses it too, so a generator `events` list naming QUIT/NICK now returns those rows. WALK: `searchChannelLogFrom` lists period files newest first (`logPeriodFiles`: `YYYY-MM.db`/`YYYY.db`, invalid months and foreign names ignored, a missing dir is empty), skips files outside the range (±24h slack — a flush batch is filed under its FIRST entry's period) and period-named files that are not log databases, and STOPS once `limit` hits are collected (never fetches more than `limit` rows) — what makes the all-time default cheap. CONTEXT IS BY LOG POSITION, NOT TIMESTAMP: `logNeighborRows` walks the rowid window `hit.id ± 2000` with two directional `LIMIT`ed statements and takes the `context` nearest in-scope rows on each side (the adjacency probe between blocks asks for 1 row, and its errors propagate — a failed probe fails the search) — `NOT INDEXED` on that statement is load-bearing: without statistics the planner picked `idx_irc_logs_channel_time` + a temp-B-tree sort over the channel's every index entry in the file (106 ms vs 0.31 ms per fetch on a 200k-row file; pinned by `EXPLAIN QUERY PLAN`) — the store's `created_at` text mixes UTC offsets and comes back in UTC, so a re-bound timestamp bound would mis-place "before"/"after"; context follows the hit's own channel spelling and the event filter but NOT the nick filter (the conversation, whoever spoke), and network-scoped hits get none. `mergeSearchBlock` folds a hit's block into the previous one — within ONE scope: blocks whose first rows carry different `Channel` values never merge, so a network-scoped singleton (QUIT/NICK) stays its own block even inside a channel block's span — when the ranges INTERSECT or are ADJACENT (one-row probe: the next in-scope row after the OLDER block's last row IS the NEWER block's first row; the probe returns its error through its signature and a failed probe fails the search) — a hit landing inside another hit's context is promoted; blocks are newest-hit first, chronological inside. `ApplyBudget` keeps whole blocks newest-first under the per-call budget (counting the `---` between blocks), newest block the floor, and fills `Lines/Tokens/Shown/Dropped`. TOOLS (`logtools.go`; registry `logTools` checked by `executeToolCalls` before the other registries, labelled `builtin` by `getToolServerName`): `query_channel_logs` (the former generator tool, moved; gained `nick`/`events` args) and `search_channel_logs` (`query`, `nick`, `events`, `window`|`from`/`to`, `limit` default 20, `context` default 0; default range ALL TIME; `events` also accepts a bare string — small models send `"events": "QUIT"`; zero/negative `limit`/`context` mean default, values above the caps are CLAMPED and the header says so). Result shape: header (`Found N matching lines in #chan on net (range; events: …; nick: …), newest first, N lines of context[, clamps][, showing the newest K][; more matches may exist — narrow with …]:`), blocks (`--- YYYY-MM-DD ---` day separators, hits prefixed `> `, a bare `---` between blocks), footer (`[... N older matches not shown to fit the B-token budget — narrow with … ...]`). Generator turns offer only `query_channel_logs` (per-run def, `[name.log]` defaults — unchanged); chat turns offer both iff `logtools` is on AND `[logging] enabled` (`logToolsAvailable`; NOT gated on MCP tools existing — the explicit opt-in is the signal, as for the generator tools), through `toolDefsForConfig` so `/tokencount` and the compaction trigger log count exactly what is sent. GUARD on chat turns (results PERSIST in session history): argument clamps (`logtools_max_results`, `logtools_max_context`), the transcript FETCH CAP (`transcriptFetchCap` = budget/5 clamped to [200, 20000]: files newest-first, `LIMIT cap+1` proves truncation, chronological order restored before budgeting, disclosed in the header — generators keep the full walk), the per-call budget `logtools_max_tokens`, and the PER-TURN CAP of 3× it (`chatRunner.logTokensUsed`, `remainingLogBudget` — the effective per-call budget shrinks with use; an exhausted turn gets `log tool budget for this turn is exhausted`), because a per-call cap alone still lets ten calls flood a local model. CONFIG (cascade command > service > default, materialized in `ApplyDefaults`, validated by `validateLogToolsKnobs` — negatives and an unparseable window are load errors; a `logtools` command with logging disabled loads with a WARN and offers nothing): `logtools` (false), `logtools_max_tokens` (4000), `logtools_max_results` (50), `logtools_max_context` (10), `logtools_window` ("1h"). `search_channel_logs` joined the default `hidden_tools`. Known limitations (spec): the RAW text is indexed (IRC formatting codes inside a phrase break a multi-word match across a formatting boundary); hit/transcript ordering still rides the mixed-offset `created_at` text (pre-existing); context is "up to N" when the ±2000-id window holds fewer in-scope rows. Guarded by `TestFtsPhrase` + `TestOpenDBFreshFileIsBornIndexed` + `TestOpenDBLeavesPreExistingFileUnmarked` + `TestBackfillIndexesExactlyOnce` + `TestBackfillConcurrentWriterIsExactlyOnce` + `TestBackfillCancellationLeavesFileUnmarkedAndResumable` + `TestBackfillDiscardsAPartialIndex` + `TestBackfillSkipsNonLogAndForeignFiles` + `TestLogPeriodFilesNewestFirst` + `TestStartLogSearchBackfillRunsWithWriterAndStops` (logindex_test.go); `TestLogScopeChannels` + `TestEscapeLike` + `TestBuildLogSearchQueryShape` + `TestSearchLogFileScopeAndFilters` + `TestSearchMatchesLiterally` + `TestSearchIndexedAndScannedPathsAgree` + `TestSearchMultibyteQueryUsesIndexAtThreeCodePoints` + `TestSearchStatementQueryPlan` (EXPLAIN pins) + `TestSearchChannelLog*` + `TestSearchContext*` + `TestRenderSearchBlock` + `TestApplyBudgetKeepsNewestBlocks` (logsearch_test.go); `TestTranscriptFetchCap` + `TestFetchChannelLogIncludesNetworkScopedEvents` + `TestFetchChannelLogNickFilter` + `TestFetchChannelLogFetchCapKeepsNewest` (logquery_test.go); `TestAIConfigApplyDefaults_LogTools` + `TestLogToolsSettingsForHandBuiltConfigs` + `TestLogToolsLoggingMismatch` + `TestLogToolsAvailableRequiresLoggingEnabled` + `TestLoadConfigDirLogTools` + `TestLoadConfigDirRejectsBadLogToolsKnobs` + the updated `TestLoadConfigDirHiddenToolsDefault` (config_test.go); `TestToolDefsForConfigLogToolsGated` + `TestSearchChannelLogsToolDefTeachesBehavior` + `TestChannelLogQueryToolDefKeepsGeneratorContract` + `TestHandleSearchChannelLogs*` + `TestHandleChannelLogQueryChatTurn` + `TestHandleChannelLogQueryUnknownEvent` + `TestHandleChannelLogQueryEmptyChannelRawMatchesNormalizedOnly` + `TestLogToolsHonorDisabledBuiltinTools` + `TestGetToolServerNameLabelsLogToolsBuiltin` + `TestCountRequestTokensIncludesLogToolDefs` + `TestChatSetsRunnerChannelRaw` (logtools_test.go).
```

- [ ] **Step 1a: Close the documentation gaps Task 6 flagged.** (1) `config/generators.toml`, in the "query_channel_logs range mode (TOOL arguments …)" block (around lines 91–101): document the two optional filters `nick` (only lines from that nick, ASCII case-insensitive) and `events` (which loggable IRC commands the transcript includes; naming QUIT/NICK adds the network's rows). Keep the block's existing content; add, do not rewrite. (2) In the existing AGENTS.md **Generators** bullet, the phrase saying the ephemeral branch offers "MCP + builtins only" (or words to that effect) is stale now that `query_channel_logs` is dispatched through the shared log-tool registry — correct that phrase in place; do not otherwise rewrite the bullet. (3) In the new log-search bullet (Step 1 below), make sure it names `chatRunner.channelRaw`, the over-budget header clause (`{tokens} tokens — the newest block alone exceeds the {budget}-token budget`), that the handler resolves the range grammar BEFORE calling the search, and that the `limit`/`context` clamp applies to the DEFAULT `limit` too (silently — the header notes only an explicit over-cap argument).

- [ ] **Step 1b: Complete the bullet against what actually shipped.** The bullet above was written before execution and is missing later pins. (1) Add to the FETCH CAP parenthetical: "the lossless property holds while budget/8 stays under the 20,000 ceiling (budget ≤ 160,000) — true for every budget in play". (2) Rebuild the "Guarded by" list from the tests that exist: `grep -n '^func Test' logindex_test.go logsearch_test.go logtools_test.go` plus the `Test*LogTools*`/`TestTranscriptFetchCap`/`TestFetchChannelLog*` additions in `config_test.go` and `logquery_test.go`; list EVERY one by its real name (the pre-written list names only the plan's original tests). Keep the existing grouping by file.

- [ ] **Step 2: Verify every test name in the new bullet exists**

Run: `for t in TestFtsPhrase TestOpenDBFreshFileIsBornIndexed TestBackfillConcurrentWriterIsExactlyOnce TestLogScopeChannels TestSearchStatementQueryPlan TestSearchContextMergesWindows TestApplyBudgetKeepsNewestBlocks TestFetchChannelLogFetchCapKeepsNewest TestAIConfigApplyDefaults_LogTools TestLoadConfigDirRejectsBadLogToolsKnobs TestToolDefsForConfigLogToolsGated TestHandleSearchChannelLogsAcceptsEventsAsString TestChatSetsRunnerChannelRaw; do grep -q "^func $t(" *_test.go || echo "MISSING: $t"; done`
Expected: no output (every named test exists).

- [ ] **Step 3: Final verification of the whole branch**

Run: `go build ./... && go fmt ./... && go vet ./... && go test ./... 2>&1 | tail -20`
Expected: every package `ok`, no formatting diff after the `go fmt` in the task steps (a diff here means a step was skipped — commit it).

Run the concurrency-sensitive tests under the race detector: `go test -race -run 'TestBackfill|TestStartLogSearchBackfill|TestOpenDB' . 2>&1 | tail -10`
Expected: `ok`.

- [ ] **Step 4: Commit**

```bash
git add AGENTS.md
git commit -m "docs: AGENTS.md — IRC log search & chat-turn log tools subsystem bullet"
```

- [ ] **Step 5: Whole-branch review** — one final spec-compliance pass against every section of the spec with the finished branch in front of you (not task by task), plus the code-quality review of the branch as a whole. Fix every finding, re-run Step 3.

