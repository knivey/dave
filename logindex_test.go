package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logxi "github.com/mgutz/logxi/v1"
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

// schemaObjectCount reports how many sqlite_master rows of typ (e.g. "table",
// "trigger") carry name — 1 or 0 for the index's unique names.
func schemaObjectCount(t *testing.T, db *gorm.DB, typ, name string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type = ? AND name = ?", typ, name).Scan(&n).Error)
	return n
}

// noWaitConn hands out the handle's own connection with the busy handler
// disabled, so a write that needs the write lock fails at once with
// SQLITE_BUSY instead of waiting out busy_timeout. Raw database/sql, so an
// expected BUSY never reaches gorm's error logger. Caller closes the conn.
func noWaitConn(t *testing.T, db *gorm.DB) *sql.Conn {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(context.Background())
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "PRAGMA busy_timeout = 0")
	require.NoError(t, err)
	return conn
}

// writeLockHeld reports, without waiting, whether another connection holds
// the database's write lock: BEGIN IMMEDIATE fails at once with SQLITE_BUSY
// when the lock is taken.
func writeLockHeld(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	conn := noWaitConn(t, db)
	defer conn.Close()
	_, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE")
	if err != nil {
		require.ErrorContains(t, err, "locked", "the only way BEGIN IMMEDIATE can fail here is the lock being held")
		return true
	}
	_, err = conn.ExecContext(context.Background(), "ROLLBACK")
	require.NoError(t, err)
	return false
}

// rawLogRowInsert is a writer-style row inserted straight through
// database/sql / Exec — exactly what a second connection racing the backfill
// would write. Its message carries the test needle so the index answers for
// it.
const rawLogRowInsert = "INSERT INTO irc_logs (network, channel, command, message, created_at) VALUES ('testnet', '#chan', 'PRIVMSG', 'needle in flight', ?)"

// writerInsertBlocked attempts a writer-style INSERT into irc_logs from a
// SECOND connection without waiting. It reports whether the insert could not
// proceed (SQLITE_BUSY: another connection holds the write lock). False
// means the row WAS inserted.
func writerInsertBlocked(t *testing.T, db *gorm.DB, at time.Time) bool {
	t.Helper()
	conn := noWaitConn(t, db)
	defer conn.Close()
	_, err := conn.ExecContext(context.Background(), rawLogRowInsert, at)
	if err != nil {
		require.ErrorContains(t, err, "locked", "the only way this insert can fail here is the write lock being held")
		return true
	}
	return false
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

	born := needleRows(2, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, db.Create(&born).Error)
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
	fresh := needleRows(1, time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	require.NoError(t, db.Create(&fresh).Error)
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
	before := needleRows(1, ts.Add(10*time.Minute))
	require.NoError(t, writer.Create(&before).Error) // id 3, before the snapshot

	midInserts := 0
	logIndexBackfillChunkHook = func() { // ids 4 and 5, between chunks
		midInserts++
		between := needleRows(1, ts.Add(time.Duration(10+midInserts)*time.Minute))
		require.NoError(t, writer.Create(&between).Error)
	}
	t.Cleanup(func() { logIndexBackfillChunkHook = nil })
	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2))
	assert.Equal(t, 2, midInserts, "two chunks committed -> two between-chunk inserts")

	after := needleRows(1, ts.Add(30*time.Minute))
	require.NoError(t, writer.Create(&after).Error) // id 6, after the backfill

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

// TestBackfillCleanSlateIsAtomic pins the property that closed a log-loss
// window: the clean slate's drop-and-recreate is ONE transaction. A second
// connection — the live writer's point of view — runs at the clean slate's
// deepest point (after the drops, before the recreate) and must find the old
// state fully intact and the write lock held: the change is in progress AND
// invisible. As separate autocommit statements the observer found no table
// and no trigger there, and the lock was free: the writer's openDB
// (ensureLogSearchIndex) landing between the two drops would re-create the
// trigger, the next DROP TABLE then pulled the table out from under it, and
// a writer INSERT in the gap failed with "no such table" — writeBatch
// discards a failed batch, so the backfill cost log entries.
func TestBackfillCleanSlateIsAtomic(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(3, ts))
	path := filepath.Join(dir, "2026-10.db")

	// The live writer has already opened this period file: its table and
	// trigger exist and index its rows; the file is still unmarked.
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}
	writer, err := lw.openDB("2026-10")
	require.NoError(t, err)
	defer closeLogDB(writer)
	live := needleRows(1, ts.Add(time.Hour)) // id 4, indexed by the writer's trigger
	require.NoError(t, writer.Create(&live).Error)

	var (
		observed   int
		midTable   int64
		midTrigger int64
		lockHeld   bool
		midOpenErr error
	)
	logIndexCleanSlateHook = func() {
		observed++
		obs, err := openLogReadHandle(path)
		if err != nil {
			midOpenErr = err
			return
		}
		defer closeLogDB(obs)
		midTable = schemaObjectCount(t, obs, "table", logFTSTable)
		midTrigger = schemaObjectCount(t, obs, "trigger", logFTSInsertTrig)
		lockHeld = writeLockHeld(t, obs)
		// What the writer's openDB does at this instant. It must neither
		// fail nor block: on the old sequence this was the step that
		// re-created a trigger whose table was about to be dropped.
		_, midOpenErr = ensureLogSearchIndex(obs)
	}
	t.Cleanup(func() { logIndexCleanSlateHook = nil })

	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2))

	require.Equal(t, 1, observed, "one clean slate, observed once")
	assert.Equal(t, int64(1), midTable, "mid-clean-slate a second connection still sees the table: nothing is committed yet")
	assert.Equal(t, int64(1), midTrigger, "...and the trigger: the drop and the recreate commit together, never trigger-without-table")
	assert.True(t, lockHeld, "the clean slate holds the write lock at that point: the drops have run, uncommitted")
	assert.NoError(t, midOpenErr, "the writer's openDB step is harmless mid-clean-slate")

	after := needleRows(1, ts.Add(2*time.Hour)) // id 5: the writer keeps writing
	require.NoError(t, writer.Create(&after).Error)

	db := openTestLogHandle(t, path)
	assert.True(t, logSearchIndexed(db))
	requireFTSIntegrity(t, db)
	assert.Equal(t, []int64{1, 2, 3, 4, 5}, ftsMatchIDs(t, db, "needle"), "id 4 lost its old index entry with the drop; the backfill covered it")
}

// TestBackfillSnapshotHoldsWriteLock pins the exactly-once invariant of the
// clean slate: MAX(id) is read INSIDE the clean-slate transaction, which
// holds the write lock from its first statement, so no writer insert can
// land between the snapshot and the trigger going live. Every id <= maxID is
// the backfill's alone, every id above it the trigger's alone — nothing is
// indexed twice (a snapshot read after the commit) or never (a snapshot read
// while the lock was free). A second connection tries a writer-style insert
// right after the snapshot: it cannot proceed while the clean slate is open,
// and once the backfill has finished the row is indexed exactly once.
//
// The second case is why the backfill's handle begins its transactions
// IMMEDIATE: with no index objects in the file yet, both DROPs are no-ops
// that take no lock by themselves, and a deferred transaction would read its
// snapshot with the lock free.
func TestBackfillSnapshotHoldsWriteLock(t *testing.T) {
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		open bool // the writer already opened this file: table + trigger exist
	}{
		{"writer already opened the file", true},
		{"no index objects yet", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			makePreUpgradeLog(t, dir, "2026-10", needleRows(3, ts))
			path := filepath.Join(dir, "2026-10.db")
			if tc.open {
				lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}
				writer, err := lw.openDB("2026-10")
				require.NoError(t, err)
				closeLogDB(writer)
			}

			var (
				hookRuns  int
				hookErr   error
				blocked   bool
				insertErr error
			)
			inserted := make(chan struct{})
			logIndexCleanSlateHook = func() {
				hookRuns++
				obs, err := openLogReadHandle(path)
				if err != nil {
					hookErr = err
					return
				}
				blocked = writerInsertBlocked(t, obs, ts.Add(time.Hour))
				closeLogDB(obs)
				// The real thing: a second connection's insert with the
				// writer's own busy_timeout. The clean slate cannot commit
				// until this hook returns, so the insert can only complete
				// after the commit — it must wait for exactly that.
				go func() {
					defer close(inserted)
					w, err := openLogReadHandle(path)
					if err != nil {
						insertErr = err
						return
					}
					defer closeLogDB(w)
					insertErr = w.Exec(rawLogRowInsert, ts.Add(2*time.Hour)).Error
				}()
			}
			t.Cleanup(func() { logIndexCleanSlateHook = nil })

			require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2))
			select {
			case <-inserted:
			case <-time.After(5 * time.Second):
				t.Fatal("the second connection's insert never completed")
			}
			require.NoError(t, hookErr)
			assert.Equal(t, 1, hookRuns, "one clean slate, observed once")
			assert.True(t, blocked, "a writer insert cannot land while the clean slate is open: the transaction holds the write lock")
			require.NoError(t, insertErr)

			db := openTestLogHandle(t, path)
			assert.True(t, logSearchIndexed(db))
			assert.Equal(t, []int64{1, 2, 3, 4}, ftsMatchIDs(t, db, "needle"),
				"the in-flight row (id 4, above the snapshot) is indexed exactly once — by the trigger")
			requireFTSIntegrity(t, db)
		})
	}
}

// TestBackfillLogsElapsedFormatted pins the backfill's two INFO lines to the
// codebase's formatted durations (fmtDuration): a raw time.Duration reaches
// logxi as an int64 and prints as bare nanoseconds — "elapsed":7000000.
func TestBackfillLogsElapsedFormatted(t *testing.T) {
	dir := t.TempDir()
	makePreUpgradeLog(t, dir, "2026-10", needleRows(1, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))

	var buf bytes.Buffer
	prevLogger, prevCancel := logIndexLogger, logIndexBackfillCancel
	logIndexLogger = logxi.NewLogger3(&buf, "irclog.index", logxi.NewJSONFormatter("irclog.index"))
	logIndexLogger.SetLevel(logxi.LevelAll)
	t.Cleanup(func() { logIndexLogger, logIndexBackfillCancel = prevLogger, prevCancel })

	startLogSearchBackfill(LoggingConfig{Dir: dir})
	wg.Wait() // the goroutine logs the per-file "built" line and "finished"

	var elapsed []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "line: %s", line)
		if v, ok := entry["elapsed"]; ok {
			s, ok := v.(string)
			require.True(t, ok, "elapsed must be a formatted string, got %v (%T)", v, v)
			elapsed = append(elapsed, s)
		}
	}
	require.Len(t, elapsed, 2, "the per-file 'built' line and the 'finished' line both carry elapsed")
	for _, e := range elapsed {
		assert.Regexp(t, `^\d+(\.\d+)?\p{L}+$`, e, "a number with a unit suffix, as fmtDuration renders")
	}
}

// The index DDL as the backfill's clean slate issues it — used to stage
// "someone else created the index first".
const (
	testCreateFTS  = "CREATE VIRTUAL TABLE " + logFTSTable + " USING fts5(message, content='irc_logs', content_rowid='id', tokenize='trigram')"
	testCreateTrig = "CREATE TRIGGER " + logFTSInsertTrig + " AFTER INSERT ON irc_logs BEGIN INSERT INTO " + logFTSTable + " (rowid, message) VALUES (new.id, new.message); END"
)

// TestLogWriterFirstBatchWaitsForTheLock pins why the writer's connection
// begins its transactions IMMEDIATE (LogWriter.openDB). The search index is
// an FTS5 virtual table, connected lazily per connection by a statement that
// runs its own setup queries — a read transaction. When the backfill's clean
// slate created the index first, the writer's openDB merely finds it: its
// connection has NOT connected the virtual table, so its first batch is a
// deferred transaction whose first write connects it — a read-to-write
// UPGRADE, which SQLite's busy handler does not cover. With a backfill chunk
// holding the write lock, that batch failed at once with SQLITE_BUSY (and
// with SQLITE_BUSY_SNAPSHOT whenever the other side had committed since);
// writeBatch discards a failed batch, i.e. log entries were lost. With the
// lock taken at BEGIN, the connect happens under the lock and the batch
// waits like any other.
func TestLogWriterFirstBatchWaitsForTheLock(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local) // mid-month: any local zone maps to the same period key
	makePreUpgradeLog(t, dir, "2026-10", needleRows(2, ts))
	path := filepath.Join(dir, "2026-10.db")

	// The clean slate got here first: the index objects exist, committed,
	// before the writer ever opens the file.
	first, err := (&LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}).openDB("2026-10")
	require.NoError(t, err)
	closeLogDB(first)

	var buf bytes.Buffer
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: logxi.NewLogger3(&buf, "test", logxi.NewJSONFormatter("test"))}
	lw.log.SetLevel(logxi.LevelAll)
	writer, err := lw.openDB("2026-10")
	require.NoError(t, err)
	defer closeLogDB(writer)

	// A backfill chunk: another connection holds the write lock.
	ctx := context.Background()
	other, err := openLogHandle(path, "_pragma=busy_timeout(5000)&_txlock=immediate")
	require.NoError(t, err)
	defer closeLogDB(other)
	otherSQL, err := other.DB()
	require.NoError(t, err)
	holder, err := otherSQL.Conn(ctx)
	require.NoError(t, err)
	defer holder.Close()
	_, err = holder.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)

	batch := make([]LogEntry, 0, 3)
	for i := 0; i < 3; i++ {
		batch = append(batch, LogEntry{Network: "testnet", Channel: "#chan", Command: "PRIVMSG", Nick: "u",
			Target: "#chan", Message: "needle from the writer", CreatedAt: ts.Add(time.Duration(i) * time.Minute)})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		lw.writeBatch(batch)
	}()
	select {
	case <-done:
		_, _ = holder.ExecContext(ctx, "ROLLBACK")
		t.Fatalf("the writer's first batch returned while another connection held the write lock — it did not wait. Log: %s", strings.TrimSpace(buf.String()))
	case <-time.After(150 * time.Millisecond):
	}
	_, err = holder.ExecContext(ctx, "COMMIT")
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the batch never completed after the lock was released")
	}

	assert.NotContains(t, buf.String(), "failed to write log batch", "a refused batch is a LOST batch")
	db := openTestLogHandle(t, path)
	var rows int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM irc_logs").Scan(&rows).Error)
	assert.Equal(t, int64(5), rows, "the batch landed")
	assert.Equal(t, []int64{3, 4, 5}, ftsMatchIDs(t, db, "needle"), "and rode the trigger (the two pre-upgrade rows are the backfill's, not indexed here)")
}

// TestEnsureLogSearchIndexCreateRaceIsNoop: the writer's openDB and the
// backfill's clean slate can both arrive at the CREATE for one file (the
// boot coincidence). The loser's CREATE waits out the winner's lock and then
// finds the table there — a no-op, not the "already exists" error that used
// to surface as a spurious "search index unavailable" WARN from the writer
// (358 of 400 races in a tight loop).
func TestEnsureLogSearchIndexCreateRaceIsNoop(t *testing.T) {
	dir := t.TempDir()
	makePreUpgradeLog(t, dir, "2026-10", needleRows(2, time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)))
	path := filepath.Join(dir, "2026-10.db")
	w := openTestLogHandle(t, path) // the writer's stand-in: a plain handle

	ctx := context.Background()
	other, err := openLogHandle(path, "_pragma=busy_timeout(5000)&_txlock=immediate")
	require.NoError(t, err)
	defer closeLogDB(other)
	otherSQL, err := other.DB()
	require.NoError(t, err)
	holder, err := otherSQL.Conn(ctx)
	require.NoError(t, err)
	defer holder.Close()
	// The clean slate's transaction: the lock is held, the index objects
	// exist inside it but are not committed.
	_, err = holder.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	_, err = holder.ExecContext(ctx, testCreateFTS)
	require.NoError(t, err)
	_, err = holder.ExecContext(ctx, testCreateTrig)
	require.NoError(t, err)

	type result struct {
		created bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		c, e := ensureLogSearchIndex(w)
		done <- result{created: c, err: e}
	}()
	// The writer's catalog read saw no table; its CREATE is now blocked on
	// the lock. 120ms is orders of magnitude above the microseconds the
	// goroutine needs to get there, and under the gorm logger's 200ms
	// slow-query threshold, so the deliberate wait stays silent.
	time.Sleep(120 * time.Millisecond)
	_, err = holder.ExecContext(ctx, "COMMIT")
	require.NoError(t, err)

	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ensureLogSearchIndex never returned")
	}
	assert.NoError(t, r.err, "the losing CREATE is a no-op")
	assert.True(t, r.created, "created is advisory: this call found no table and issued the CREATE")
	assert.Equal(t, int64(1), schemaObjectCount(t, w, "table", logFTSTable))
	assert.Equal(t, int64(1), schemaObjectCount(t, w, "trigger", logFTSInsertTrig))
	assert.False(t, logSearchIndexed(w), "a non-empty file stays unmarked: the backfill owns its history")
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
