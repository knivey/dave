package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	logxi "github.com/mgutz/logxi/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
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
// expected BUSY never reaches gorm's error logger. The connection is a
// POOLED one that outlives the probe, so the returned release puts back the
// timeout it found before returning the connection — defer it.
func noWaitConn(t *testing.T, db *gorm.DB) (conn *sql.Conn, release func()) {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	ctx := context.Background()
	conn, err = sqlDB.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() }) // safety net for a failed probe; a second Close is a no-op error
	var prev int
	require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&prev))
	_, err = conn.ExecContext(ctx, "PRAGMA busy_timeout = 0")
	require.NoError(t, err)
	var once sync.Once
	return conn, func() {
		once.Do(func() {
			_, _ = conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", prev))
			_ = conn.Close()
		})
	}
}

// writeLockHeld reports, without waiting, whether another connection holds
// the database's write lock: BEGIN IMMEDIATE fails at once with SQLITE_BUSY
// when the lock is taken.
func writeLockHeld(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	conn, release := noWaitConn(t, db)
	defer release()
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
	conn, release := noWaitConn(t, db)
	defer release()
	_, err := conn.ExecContext(context.Background(), rawLogRowInsert, at)
	if err != nil {
		require.ErrorContains(t, err, "locked", "the only way this insert can fail here is the write lock being held")
		return true
	}
	return false
}

// createRows inserts rows through db — what the writer does, and what a
// test standing in for it does. A helper because Go cannot take the address
// of a call result: no db.Create(&needleRows(...)).
func createRows(t *testing.T, db *gorm.DB, rows []ircLog) {
	t.Helper()
	require.NoError(t, db.Create(&rows).Error)
}

// quietSlowQueries raises the gorm slow-query threshold out of the way for
// a handle used by a test that holds the write lock on purpose for longer
// than the production 200ms: the waits it causes are the point of the test,
// not something to WARN about.
func quietSlowQueries(db *gorm.DB) {
	db.Config.Logger = &gormLogxiLogger{logger: logQueryLogger, level: gormlogger.Info, slowThreshold: time.Hour}
}

// pragmaBusyTimeout reads a handle's effective busy timeout in ms.
func pragmaBusyTimeout(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var v int
	require.NoError(t, db.Raw("PRAGMA busy_timeout").Scan(&v).Error)
	return v
}

// logEntryAt is one writer-style PRIVMSG for the period of ts.
func logEntryAt(message string, ts time.Time) LogEntry {
	return LogEntry{Network: "testnet", Channel: "#chan", Command: "PRIVMSG", Nick: "u", Target: "#chan", Message: message, CreatedAt: ts}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// capturingLogWriter returns a LogWriter whose log output is captured — and
// safe to read while the writer goroutine is running — so a test can assert
// that no batch was discarded ("failed to write log batch").
func capturingLogWriter(dir string) (*LogWriter, func() string) {
	var mu sync.Mutex
	var buf bytes.Buffer
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: logxi.NewLogger3(&lockedWriter{mu: &mu, b: &buf}, "test", logxi.NewJSONFormatter("test"))}
	lw.log.SetLevel(logxi.LevelAll)
	return lw, func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

// makeLargePreUpgradeLog is makePreUpgradeLog for fixtures of thousands of
// rows. It strips the index objects BEFORE inserting, so the rows do not pay
// the insert trigger, and inserts in statements small enough for SQLite's
// variable limit — makePreUpgradeLog goes through writeLogRows, which issues
// ONE multi-row INSERT. Fixture building is setup, not behaviour under test,
// so its logger stays at error level: no slow-query WARNs from bulk inserts.
func makeLargePreUpgradeLog(t *testing.T, dir, key string, rows []ircLog) {
	t.Helper()
	quiet := newTestLogger()
	quiet.SetLevel(logxi.LevelError)
	lw := &LogWriter{cfg: LoggingConfig{Dir: dir}, log: quiet}
	db, err := lw.openDB(key)
	require.NoError(t, err)
	defer closeLogDB(db)
	require.NoError(t, db.Exec("DROP TRIGGER IF EXISTS "+logFTSInsertTrig).Error)
	require.NoError(t, db.Exec("DROP TABLE IF EXISTS "+logFTSTable).Error)
	require.NoError(t, db.Exec("DELETE FROM schema_meta WHERE key = ?", logSearchIndexMarkerKey).Error)
	for i := 0; i < len(rows); i += 2000 {
		batch := rows[i:min(i+2000, len(rows))]
		require.NoError(t, db.Create(&batch).Error)
	}
}

// waitFor fails the test if done does not close within a generous guard — a
// hang guard, never a timing assertion: what is being waited for is either
// causally certain to finish or genuinely stuck.
func waitFor(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("%s did not finish", what)
	}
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

	// A second run is a no-op — and that is more than "same end state": a
	// full clean-slate redo would leave the two assertions below just as
	// true. An already-marked file must see neither a clean slate nor a
	// single chunk copy.
	var cleanSlates, copies int
	logIndexCleanSlateHook = func() { cleanSlates++ }
	logIndexBackfillChunkHook = func() { copies++ }
	t.Cleanup(func() { logIndexCleanSlateHook, logIndexBackfillChunkHook = nil, nil })
	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2))
	assert.Equal(t, 0, cleanSlates, "no clean slate on an already-marked file")
	assert.Equal(t, 0, copies, "no chunk copy on an already-marked file")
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

// cancelOnNthErrAfterArm is a context whose Err() reports Canceled from its
// n-th call after Arm() — and nil before. It makes "a cancel that lands
// between two particular ctx checks" deterministic: a real context cannot be
// cancelled from inside a window that has no hook of its own.
type cancelOnNthErrAfterArm struct {
	context.Context
	armed bool
	calls int
	n     int
}

func (c *cancelOnNthErrAfterArm) Arm() { c.armed = true }

func (c *cancelOnNthErrAfterArm) Err() error {
	if c.armed {
		c.calls++
		if c.calls >= c.n {
			return context.Canceled
		}
	}
	return nil
}

// goroutineDump returns the COMPLETE goroutine dump of this process.
//
// DESIGN NOTE — the buffer grows until the dump fits. runtime.Stack writes
// as much as fits and returns the size the FULL dump needed, so a caller
// that stops at a fixed size silently reads a truncated dump whenever the
// process has enough goroutines — and goroutines are listed in creation
// order, so a truncated dump has lost its NEWEST: exactly the ones a test
// launched last and is looking for (backfillParkedOnWriteMutex reads the
// backfill goroutine that way). Doubling from 1 MiB is ample — a dump is
// bytes per printed frame, ~15 KB per goroutine, not per goroutine stack.
// The 64 MiB cap exists so an absurd case fails loudly HERE, with a
// message, instead of allocating forever; nothing in this test binary comes
// near it (TestGoroutineDumpGrowsUntilItFits).
func goroutineDump() []byte {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return buf[:n]
		}
		if len(buf) >= 64<<20 {
			panic(fmt.Sprintf("goroutine dump needs more than %d MiB: refusing to grow the buffer further", len(buf)>>20))
		}
		buf = make([]byte, 2*len(buf))
	}
}

// backfillParkedOnWriteMutex reports whether a goroutine is parked in
// sync.(*Mutex).Lock inside backfillLogFile — read from a goroutine dump, so
// a test can WAIT for "the backfill is blocked on the file's write mutex" as
// a causal condition (a hang guard, never a timing assertion) instead of
// sleeping. The state is the runtime's own wait reason ("[sync.Mutex.Lock]"),
// spelled the same with and without -race; should a future runtime rename
// it, a test waiting on it fails at its guard rather than passing vacuously.
func backfillParkedOnWriteMutex() bool {
	for _, g := range strings.Split(string(goroutineDump()), "\n\n") {
		if strings.Contains(g, "backfillLogFile(") && strings.Contains(g, "[sync.Mutex.Lock]") {
			return true
		}
	}
	return false
}

// dumpFiller parks its goroutine on a stack of depth frames of itself, so
// each parked goroutine takes up that many frames of a goroutine dump.
func dumpFiller(depth int, parked *sync.WaitGroup, hold <-chan struct{}) {
	if depth > 0 {
		dumpFiller(depth-1, parked, hold)
		return
	}
	parked.Done()
	<-hold
}

// dumpMarkerNewest is the frame a marker goroutine parks in; a test looks
// for its name in the dump.
func dumpMarkerNewest(parked *sync.WaitGroup, hold <-chan struct{}) {
	parked.Done()
	<-hold
}

// dumpGoroutinesInFrame counts the goroutines of dump whose stack contains
// frame — one goroutine per "\n\n"-separated section of the dump.
func dumpGoroutinesInFrame(dump []byte, frame string) int {
	n := 0
	for _, g := range strings.Split(string(dump), "\n\n") {
		if strings.Contains(g, frame+"(") {
			n++
		}
	}
	return n
}

// TestGoroutineDumpGrowsUntilItFits pins why goroutineDump grows its buffer
// instead of using one fixed size. runtime.Stack writes as much as fits and
// returns the size the FULL dump needed, so a caller that ignores
// truncation silently reads a partial dump — and goroutines are listed in
// creation order, so a truncated dump has lost its NEWEST: exactly the ones
// a test launched last and is looking for (backfillParkedOnWriteMutex reads
// the backfill goroutine that way). The fixture overflows the 1 MiB a fixed
// buffer allowed and then parks a last batch of markers whose frames must
// ALL still be in the dump. Counted per goroutine rather than "the last one
// is present", so the assertion holds whatever order the runtime lists them
// in. It is goroutines, not stack depth, that make a dump big: a
// goroutine's traceback prints at most 100 frames at the default
// GOTRACEBACK level (≈15 KB each here), so the fillers recurse just past
// that cap and there are many of them.
func TestGoroutineDumpGrowsUntilItFits(t *testing.T) {
	const fillers, depth, markers = 200, 120, 16
	hold := make(chan struct{})
	var live sync.WaitGroup
	parked := &sync.WaitGroup{}
	t.Cleanup(func() { close(hold); live.Wait() })
	parked.Add(fillers)
	for i := 0; i < fillers; i++ {
		live.Add(1)
		go func() { defer live.Done(); dumpFiller(depth, parked, hold) }()
	}
	parked.Wait() // every filler is parked at the bottom of its stack
	parked.Add(markers)
	for i := 0; i < markers; i++ {
		live.Add(1)
		go func() { defer live.Done(); dumpMarkerNewest(parked, hold) }()
	}
	parked.Wait()

	dump := goroutineDump()
	assert.Greater(t, len(dump), 1<<20, "the fixture overflows the 1 MiB a fixed buffer allowed")
	assert.Equal(t, fillers, dumpGoroutinesInFrame(dump, "dumpFiller"), "every filler goroutine is in the dump")
	assert.Equal(t, markers, dumpGoroutinesInFrame(dump, "dumpMarkerNewest"), "and so is every marker — the newest goroutines, the first a truncated dump loses")
}

// TestBackfillCancelBetweenChunksSkipsTheNextChunk pins the ctx check
// between the chunk loop's batch read and its write-mutex lock: a cancel
// that lands AFTER one chunk's own end-of-iteration check and BEFORE the
// next chunk takes the mutex — the window is the batch read — stops the
// loop there, and the point of the check is WHERE it stops: before the loop
// queues for the file's write mutex at all. (The check after the Lock,
// TestBackfillCancelWhileBlockedOnWriteMutexSkipsTheChunk, would catch the
// same cancel one wait later — behind whatever holds the file, a writer
// batch or a shutdown's final flush — so only this test can tell that the
// check before the Lock is still there.)
//
// Deterministic by construction, no timing:
//
//  1. The chunk hook, once chunk 1 has committed, arms the test context and
//     hands the file's write mutex to the test goroutine, not returning
//     until that goroutine holds it.
//  2. The context reports Canceled on its SECOND Err() call after arming.
//     The first is the check that ends chunk 1's iteration (nil: the loop
//     goes on), the second the one before the Lock. The hook and every
//     check run on the backfill goroutine, so nothing races.
//  3. The backfill must therefore return while the test goroutine STILL
//     holds the mutex — it never waited for it. With the check before the
//     Lock gone, the goroutine parks in Lock() instead, and the wait below
//     ends at its guard.
func TestBackfillCancelBetweenChunksSkipsTheNextChunk(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(4, ts)) // two chunks of two
	path := filepath.Join(dir, "2026-10.db")
	mu := logWriteMutex(path)

	ctx := &cancelOnNthErrAfterArm{Context: context.Background(), n: 2}
	chunkDone := make(chan struct{})
	mutexHeld := make(chan struct{})
	var afterChunk1, signalHeld sync.Once
	chunks := 0
	logIndexBackfillChunkHook = func() {
		chunks++
		afterChunk1.Do(func() { // after chunk 1 only
			ctx.Arm()
			close(chunkDone)
			<-mutexHeld // do not go on until the test goroutine holds the mutex
		})
	}
	t.Cleanup(func() { logIndexBackfillChunkHook = nil })

	type result struct {
		rows int
		err  error
	}
	done := make(chan result, 1)
	go func() { // backfillLogSearchIndex's per-file body; it returns the rows indexed
		rows, err := backfillLogFile(ctx, path, 2)
		done <- result{rows, err}
	}()

	waitFor(t, chunkDone, "the first chunk")
	held := false
	// A failed assertion must not leave the backfill parked forever: give
	// the mutex back BEFORE letting the hook return, in that order.
	t.Cleanup(func() {
		if held {
			mu.Unlock()
		}
		signalHeld.Do(func() { close(mutexHeld) })
	})
	mu.Lock() // THIS goroutine now holds the file's write mutex
	held = true
	signalHeld.Do(func() { close(mutexHeld) })

	select {
	case r := <-done:
		assert.ErrorIs(t, r.err, context.Canceled)
		assert.Equal(t, 2, r.rows, "exactly the first chunk was indexed")
	case <-time.After(15 * time.Second):
		t.Fatalf("the cancelled backfill did not return while the test goroutine held the file's write mutex — "+
			"the check before the Lock is gone and the loop queued for the mutex instead (parked in Lock: %v)", backfillParkedOnWriteMutex())
	}
	mu.Unlock()
	held = false
	assert.Equal(t, 1, chunks, "the loop stopped before the second chunk took the mutex")
	db := openTestLogHandle(t, path)
	assert.False(t, logSearchIndexed(db), "no marker: the cancelled run never finished")
	assert.Equal(t, []int64{1, 2}, ftsMatchIDs(t, db, "needle"), "and only chunk one is in the index")
}

// TestBackfillCancelWhileBlockedOnWriteMutexSkipsTheChunk pins the ctx
// check immediately AFTER the chunk loop takes the file's write mutex. The
// check before the Lock cannot see a cancel that lands while the goroutine
// is BLOCKED in Lock() — behind a writer batch, or behind a shutdown's
// final flush — because it ran before the wait began; without the second
// check that cancel bought one more chunk (an INSERT plus whatever FTS5
// merge runs inside it) before the loop noticed, and the flush queued
// behind that chunk. With it, the backfill hands the mutex straight back
// and returns the cancellation, and the file is exactly as the last
// committed chunk left it.
//
// Deterministic by construction — no sleeps, no timing assertions:
//
//  1. The chunk hook, once chunk 1 has committed, hands the file's write
//     mutex to the test goroutine and does not return until that goroutine
//     holds it — so the backfill's very next Lock() is guaranteed to block.
//  2. The test waits until the backfill IS parked in that Lock() — the
//     goroutine dump says so (backfillParkedOnWriteMutex) — and cancels
//     only then. Nothing between the hook and the Lock can still see the
//     cancel: the goroutine is at the Lock.
//  3. The mutex is released; the backfill must return context.Canceled
//     having committed no chunk past the cancellation, must have freed the
//     mutex on its way out, and must leave the file unmarked.
//
// Without the post-lock check the same sequence runs chunk 2 as soon as the
// mutex is released (the loop's next check is the one after that chunk):
// two chunks, four rows indexed — which is what the assertions catch.
func TestBackfillCancelWhileBlockedOnWriteMutexSkipsTheChunk(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	makePreUpgradeLog(t, dir, "2026-10", needleRows(4, ts)) // two chunks of two
	path := filepath.Join(dir, "2026-10.db")
	mu := logWriteMutex(path)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	chunkDone := make(chan struct{})
	mutexHeld := make(chan struct{})
	var afterChunk1, signalHeld sync.Once
	chunks := 0
	logIndexBackfillChunkHook = func() {
		chunks++
		afterChunk1.Do(func() { // after chunk 1 only
			close(chunkDone)
			<-mutexHeld // do not go on until the test goroutine holds the mutex
		})
	}
	t.Cleanup(func() { logIndexBackfillChunkHook = nil })

	type result struct {
		rows int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		rows, err := backfillLogFile(ctx, path, 2)
		done <- result{rows, err}
	}()

	waitFor(t, chunkDone, "the first chunk")
	held := false
	// A failed assertion must not leave the backfill parked forever: give
	// the mutex back BEFORE letting the hook return, in that order.
	t.Cleanup(func() {
		if held {
			mu.Unlock()
		}
		signalHeld.Do(func() { close(mutexHeld) })
	})
	mu.Lock() // THIS goroutine now holds the file's write mutex
	held = true
	signalHeld.Do(func() { close(mutexHeld) })

	// The backfill runs its end-of-chunk check, reads the next batch, and
	// parks in Lock() behind this goroutine: wait for exactly that state.
	require.Eventually(t, backfillParkedOnWriteMutex, 15*time.Second, time.Millisecond,
		"the backfill parks on the file's write mutex once the test goroutine holds it")
	cancel() // lands while the backfill is parked in Lock()
	mu.Unlock()
	held = false

	var r result
	select {
	case r = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the backfill never returned after the mutex was released")
	}
	assert.ErrorIs(t, r.err, context.Canceled)
	assert.Equal(t, 1, chunks, "no chunk ran after the cancellation: the one behind the blocked Lock was skipped")
	assert.Equal(t, 2, r.rows, "exactly the first chunk was indexed")
	assert.True(t, mu.TryLock(), "the backfill released the file's write mutex on its way out")
	mu.Unlock()
	db := openTestLogHandle(t, path)
	assert.False(t, logSearchIndexed(db), "no marker: the cancelled run never finished")
	assert.Equal(t, []int64{1, 2}, ftsMatchIDs(t, db, "needle"), "and only chunk one is in the index")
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
	createRows(t, writer, needleRows(1, ts.Add(time.Hour))) // id 4, indexed by the writer's trigger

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

	createRows(t, writer, needleRows(1, ts.Add(2*time.Hour))) // id 5: the writer keeps writing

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
				// And the end state for a row that arrives DURING the clean
				// slate: a second connection's insert with the writer's own
				// busy_timeout, launched from here. The clean slate cannot
				// commit until this hook returns, so the insert can only
				// complete after the commit. Whether it actually had to wait
				// is not observable from here — it may simply be scheduled
				// after the commit — so this is not the pin; the synchronous
				// probe above is. This part checks that such a row ends up
				// indexed exactly once.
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

	lw, logged := capturingLogWriter(dir)
	writer, err := lw.openDB("2026-10")
	require.NoError(t, err)
	defer closeLogDB(writer)
	quietSlowQueries(writer) // the batch's wait below is the point of the test

	// Another writer on this file holds its SQLite write lock — one from
	// OUTSIDE the pair the per-file mutex serializes (dave's own backfill
	// could not get here: it holds that mutex around its transactions). The
	// backfill's handle stands in for it.
	ctx := context.Background()
	other, err := openLogBackfillHandle(path)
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
		batch = append(batch, logEntryAt("needle from the writer", ts.Add(time.Duration(i)*time.Minute)))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		lw.writeBatch(batch)
	}()
	select {
	case <-done:
		_, _ = holder.ExecContext(ctx, "ROLLBACK")
		t.Fatalf("the writer's first batch returned while another connection held the write lock — it did not wait. Log: %s", strings.TrimSpace(logged()))
	case <-time.After(300 * time.Millisecond):
	}
	_, err = holder.ExecContext(ctx, "COMMIT")
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the batch never completed after the lock was released")
	}

	assert.NotContains(t, logged(), "failed to write log batch", "a refused batch is a LOST batch")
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
	quietSlowQueries(w)             // its CREATE's wait below is the point of the test

	// The backfill's clean slate, on the backfill's own handle: the index
	// objects are made inside the transaction and held uncommitted.
	other, err := openLogBackfillHandle(path)
	require.NoError(t, err)
	defer closeLogDB(other)
	held := make(chan struct{})
	release := make(chan struct{})
	slateDone := make(chan error, 1)
	go func() {
		slateDone <- other.Transaction(func(tx *gorm.DB) error {
			if _, err := ensureLogSearchIndex(tx); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-slateDone:
		t.Fatalf("the clean slate's transaction ended before it could hold the lock: %v", err)
	}

	type result struct {
		created bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		c, e := ensureLogSearchIndex(w)
		done <- result{created: c, err: e}
	}()
	// The writer's catalog read saw no table (the slate's is uncommitted);
	// its CREATE is now blocked on the lock.
	time.Sleep(300 * time.Millisecond)
	close(release)
	require.NoError(t, <-slateDone)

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

// TestLogWriterTriggerSurvivesHostileMessageBytes: the search index's insert
// trigger now sits under EVERY log write, and a trigger that fails fails its
// INSERT — writeBatch would discard the whole batch. IRC carries arbitrary
// bytes, so each hostile message goes through the production openDB +
// writeBatch and must land byte-for-byte AND be findable through the index.
func TestLogWriterTriggerSurvivesHostileMessageBytes(t *testing.T) {
	ts := time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)
	cases := []struct {
		name    string
		message string
		term    string // >= 3 code points: the trigram floor
	}{
		{"invalid UTF-8 (latin-1 bytes)", "caf\xe9 \xff\xfe needle", "needle"},
		{"control codes: bold, colour, CTCP", "\x02\x03bold\x0F \x0301,02needle\x0F \x01ACTION\x01", "needle"},
		{"a 100 KB line", "needle " + strings.Repeat("x", 100_000), "needle"},
		{"multibyte text", "needle in \u65e5\u672c\u8a9e caf\u00e9 na\u00efve", "\u65e5\u672c\u8a9e"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lw, logged := capturingLogWriter(dir)
			lw.writeBatch([]LogEntry{logEntryAt(tc.message, ts)})

			assert.NotContains(t, logged(), "failed to write log batch", "a trigger failure costs the whole batch")
			db := openTestLogHandle(t, filepath.Join(dir, "2026-10.db"))
			var stored string
			require.NoError(t, db.Raw("SELECT message FROM irc_logs WHERE id = 1").Scan(&stored).Error)
			assert.Equal(t, tc.message, stored, "the row lands byte-for-byte")
			assert.Equal(t, []int64{1}, ftsMatchIDs(t, db, tc.term), "and the trigger indexed it")
		})
	}
}

// TestBackfillDropsStaleIndexFromCancelledRun exercises the clean slate's
// expensive case without timing it. A backfill cancelled partway leaves a
// partial index behind; the next boot must DROP it (O(index pages) — see
// backfillLogFile) while the writer is live. The end state is what matters:
// marked, exactly once, integrity clean, and not one writer batch lost —
// including the row the writer added against the stale index before the
// drop: the OLD trigger indexed it, that index dies with the drop, and since
// it is <= maxID the backfill covers it.
func TestBackfillDropsStaleIndexFromCancelledRun(t *testing.T) {
	dir := t.TempDir()
	ts := time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)
	const stale = 4000 // two full chunks of the cancelled run
	makeLargePreUpgradeLog(t, dir, "2026-10", needleRows(stale+2000, ts))
	path := filepath.Join(dir, "2026-10.db")

	// The cancelled run: two chunks committed, then ^stop or shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	chunks := 0
	logIndexBackfillChunkHook = func() {
		chunks++
		if chunks == 2 {
			cancel()
		}
	}
	require.ErrorIs(t, backfillLogSearchIndex(ctx, dir, 2000), context.Canceled)
	logIndexBackfillChunkHook = nil
	db := openTestLogHandle(t, path)
	assert.False(t, logSearchIndexed(db), "no marker: the cancelled run never finished")
	assert.Len(t, ftsMatchIDs(t, db, "needle"), stale, "and a stale index of exactly the two committed chunks is left behind")

	// The live writer, through the production path.
	lw, logged := capturingLogWriter(dir)
	write := func(minute int) {
		lw.writeBatch([]LogEntry{logEntryAt(fmt.Sprintf("needle from the writer %d", minute), ts.Add(time.Duration(minute)*time.Minute))})
	}
	write(1) // id 6001, indexed by the OLD trigger

	// Next boot. The writer keeps writing between chunks — three full chunks
	// and a remainder, so four between-chunk inserts.
	mid := 0
	logIndexBackfillChunkHook = func() {
		mid++
		write(10 + mid) // ids 6002..6005
	}
	t.Cleanup(func() { logIndexBackfillChunkHook = nil })
	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2000))
	assert.Equal(t, 4, mid)
	write(30) // id 6006, after the backfill

	assert.NotContains(t, logged(), "failed to write log batch")
	assert.True(t, logSearchIndexed(db))
	requireFTSIntegrity(t, db)
	want := make([]int64, 0, stale+2006)
	for i := int64(1); i <= stale+2006; i++ {
		want = append(want, i)
	}
	assert.Equal(t, want, ftsMatchIDs(t, db, "needle"), "every row indexed exactly once")
}

// TestPeriodFileWriteMutex pins the mechanism that keeps dave's two
// period-file writers from ever contending for SQLite's lock: one write
// mutex per file, held by writeBatch around its batch and by the backfill
// around each of its transactions. While a goroutine holds the live file's
// mutex, nothing can write that file — a batch for it and a backfill of it
// both wait for the release — while the older file is untouched by any of
// it: a batch for it goes straight through, and so does the backfill's pass
// over it. The checks are causal, not timed: while the mutex is held the
// live file cannot have changed, whatever the scheduling, and everything
// completes once it is released.
func TestPeriodFileWriteMutex(t *testing.T) {
	dir := t.TempDir()
	older, live := "2026-08", "2026-10"
	aug := time.Date(2026, 8, 15, 12, 0, 0, 0, time.Local)
	oct := time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)
	makePreUpgradeLog(t, dir, older, needleRows(2, aug))
	makePreUpgradeLog(t, dir, live, needleRows(2, oct))
	olderPath, livePath := filepath.Join(dir, older+".db"), filepath.Join(dir, live+".db")
	lw, logged := capturingLogWriter(dir)

	// Held by this goroutine, as a backfill transaction on the live file
	// would hold it. A failed assertion must not leave the writers below
	// blocked on it, so the cleanup lets them finish first.
	mu := logWriteMutex(livePath)
	mu.Lock()
	held := true
	var pending []<-chan struct{}
	t.Cleanup(func() {
		if held {
			mu.Unlock()
			for _, done := range pending {
				waitFor(t, done, "a writer left waiting by a failed assertion")
			}
		}
	})

	type op struct {
		name string
		done <-chan struct{}
	}
	start := func(name string, fn func()) op {
		done := make(chan struct{})
		pending = append(pending, done)
		go func() {
			defer close(done)
			fn()
		}()
		return op{name, done}
	}
	var backfillErr error
	batchLive := start("a batch for the live file", func() {
		lw.writeBatch([]LogEntry{logEntryAt("needle from the writer", oct.Add(time.Hour))})
	})
	backfill := start("the backfill (older file, then the live one)", func() {
		backfillErr = backfillLogSearchIndex(context.Background(), dir, 2000)
	})
	batchOlder := start("a batch for the older file", func() {
		lw.writeBatch([]LogEntry{logEntryAt("needle from the writer", aug.Add(time.Hour))})
	})

	// The older file shares nothing with the live one.
	waitFor(t, batchOlder.done, batchOlder.name)

	// Nothing has been able to touch the live file meanwhile.
	select {
	case <-batchLive.done:
		t.Fatal("a batch for the live file ran while its write mutex was held")
	default:
	}
	select {
	case <-backfill.done:
		t.Fatal("the backfill finished the live file while its write mutex was held")
	default:
	}
	db := openTestLogHandle(t, livePath)
	var rows int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM irc_logs").Scan(&rows).Error)
	assert.Equal(t, int64(2), rows, "the live file is untouched while its write mutex is held")
	assert.False(t, logSearchIndexed(db))
	assert.Equal(t, int64(0), schemaObjectCount(t, db, "table", logFTSTable), "the backfill has not even begun on it")

	mu.Unlock()
	held = false
	waitFor(t, batchLive.done, batchLive.name)
	waitFor(t, backfill.done, backfill.name)

	require.NoError(t, backfillErr)
	assert.NotContains(t, logged(), "failed to write log batch")
	for _, path := range []string{olderPath, livePath} {
		d := openTestLogHandle(t, path)
		assert.True(t, logSearchIndexed(d), "%s: indexed", path)
		requireFTSIntegrity(t, d)
		assert.Equal(t, []int64{1, 2, 3}, ftsMatchIDs(t, d, "needle"), "%s: every row exactly once", path)
	}
}

// TestPeriodFileWritersShareBusyTimeout: with the per-file write mutex
// neither of dave's period-file writers ever waits on the other, so their
// handles keep the same, short busy_timeout — the last line against a writer
// outside this process only. A longer one on the backfill's side was tried
// and reverted: it did not fix the writer's stalls, it prolonged them.
func TestPeriodFileWritersShareBusyTimeout(t *testing.T) {
	dir := t.TempDir()
	makePreUpgradeLog(t, dir, "2026-10", needleRows(1, time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)))
	path := filepath.Join(dir, "2026-10.db")
	writer, err := (&LogWriter{cfg: LoggingConfig{Dir: dir}, log: newTestLogger()}).openDB("2026-10")
	require.NoError(t, err)
	defer closeLogDB(writer)
	backfill, err := openLogBackfillHandle(path)
	require.NoError(t, err)
	defer closeLogDB(backfill)
	assert.Equal(t, logWriteBusyTimeoutMs, pragmaBusyTimeout(t, writer), "the writer's handle")
	assert.Equal(t, logWriteBusyTimeoutMs, pragmaBusyTimeout(t, backfill), "the backfill's handle — the same")
}

// TestLogReadHandleSharesTheBusyTimeoutConstant: the readers' handle (the
// transcript, the search walk, every test handle) opens with the SAME
// busy_timeout as the two writers' — the one constant above, so the three
// cannot drift. A reader never takes the write lock; its timeout only
// bounds the wait for a writer's commit, and it should be no shorter than
// the writers' own.
func TestLogReadHandleSharesTheBusyTimeoutConstant(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "2026-10.db")
	writeLogRows(t, dir, "2026-10", needleRows(1, time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)))
	reader, err := openLogReadHandle(path)
	require.NoError(t, err)
	defer closeLogDB(reader)
	assert.Equal(t, logWriteBusyTimeoutMs, pragmaBusyTimeout(t, reader), "the reader's handle")
}

// TestWriterNeverLosesABatchToTheBackfill is the guarantee at a modest scale,
// through the production paths: a live backfill of a 12,000-row file while
// the writer feeds batches into the same file as fast as it can. Nothing is
// timed; the end state is asserted — not one failed batch, every row
// present, every row indexed exactly once, integrity clean. Before the
// per-file write mutex the writer's BEGIN IMMEDIATE could wait out its 5s
// busy_timeout behind a backfill transaction (FTS5 merges run inside them):
// under saturation that was one lost batch per ~3000–4000.
func TestWriterNeverLosesABatchToTheBackfill(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "2026-10.db")
	ts := time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)
	const base, batch = 12000, 100
	makeLargePreUpgradeLog(t, dir, "2026-10", needleRows(base, ts))
	lw, logged := capturingLogWriter(dir)

	var (
		wmu     sync.Mutex
		written int
		batches int
	)
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			entries := make([]LogEntry, 0, batch)
			for j := 0; j < batch; j++ {
				entries = append(entries, logEntryAt(fmt.Sprintf("needle from the writer %d/%d", i, j), ts.Add(time.Hour)))
			}
			lw.writeBatch(entries)
			wmu.Lock()
			written += batch
			batches++
			wmu.Unlock()
		}
	}()
	// Give the writer a head start, so it is mid-stream when the clean
	// slate wants the file's mutex.
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2000))
	close(stop)
	waitFor(t, stopped, "the writer")

	wmu.Lock()
	defer wmu.Unlock()
	assert.NotContains(t, logged(), "failed to write log batch", "a failed batch is a LOST batch")
	assert.Positive(t, batches, "the writer was running against the backfill")
	db := openTestLogHandle(t, path)
	assert.True(t, logSearchIndexed(db))
	var rows, matched int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM irc_logs").Scan(&rows).Error)
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM "+logFTSTable+" WHERE "+logFTSTable+" MATCH ?", ftsPhrase("needle")).Scan(&matched).Error)
	assert.Equal(t, int64(base+written), rows, "every row present")
	assert.Equal(t, rows, matched, "and every one of them indexed")
	requireFTSIntegrity(t, db)
}

// TestBackfillProcessesLiveFileLast: the backfill walks the period files
// oldest first and leaves the live one (the newest) for last — it is the
// only file the writer also writes to, so the only one where the two take
// turns on the file's write mutex, and at boot the writer is busiest. The
// chunk hook records, after every chunk, which files have index content yet:
// the order in which a file first appears is the order it was processed.
func TestBackfillProcessesLiveFileLast(t *testing.T) {
	dir := t.TempDir()
	older, live := "2026-08", "2026-10"
	makePreUpgradeLog(t, dir, older, needleRows(2, time.Date(2026, 8, 15, 12, 0, 0, 0, time.Local)))
	makePreUpgradeLog(t, dir, live, needleRows(2, time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)))
	files := []struct{ key, path string }{
		{older, filepath.Join(dir, older+".db")},
		{live, filepath.Join(dir, live+".db")},
	}

	var order []string
	seen := map[string]bool{}
	logIndexBackfillChunkHook = func() {
		for _, f := range files {
			db, err := openLogReadHandle(f.path)
			require.NoError(t, err)
			// A file the backfill has not reached yet has no index at all.
			matched := int64(0)
			if schemaObjectCount(t, db, "table", logFTSTable) > 0 {
				require.NoError(t, db.Raw("SELECT COUNT(*) FROM "+logFTSTable+" WHERE "+logFTSTable+" MATCH ?", ftsPhrase("needle")).Scan(&matched).Error)
			}
			closeLogDB(db)
			if matched > 0 && !seen[f.key] {
				seen[f.key] = true
				order = append(order, f.key)
			}
		}
	}
	t.Cleanup(func() { logIndexBackfillChunkHook = nil })

	require.NoError(t, backfillLogSearchIndex(context.Background(), dir, 2000))
	assert.Equal(t, []string{older, live}, order, "oldest first, the live period file last")
	for _, f := range files {
		db := openTestLogHandle(t, f.path)
		assert.True(t, logSearchIndexed(db), "%s: indexed", f.key)
	}
	// ...while the listing the search walk relies on stays newest-first.
	listed, err := logPeriodFiles(dir)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, live, listed[0].key)
	assert.Equal(t, older, listed[1].key)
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
