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
