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
	// logIndexCleanSlateHook, when set, runs INSIDE the clean-slate
	// transaction, right after the MAX(id) snapshot is read and before the
	// recreate — the point at which a non-atomic clean slate would be
	// maximally torn, and the one the snapshot invariant is observed from. A
	// second connection may READ there (WAL) but any write of its own waits
	// for the very transaction the hook is inside. Test seam only.
	logIndexCleanSlateHook func()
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
// they do not exist yet. created reports whether THIS call found no table
// and issued the CREATE — advisory only: the writer's openDB and the
// backfill's clean slate can both arrive here for one file (the boot
// coincidence), and the loser's CREATE then waits out the winner's lock and
// finds the table there. That is a no-op, deliberately: as a plain CREATE it
// failed with "already exists" and the writer logged a spurious "search
// index unavailable" WARN for a perfectly indexed file.
//
// created still gates the born-marked write, correctly in every
// interleaving: an empty file gets the marker, a non-empty one does not.
// A brand-new period file is thus born indexed; a pre-existing file with
// rows is left unmarked for the boot backfill, which owns indexing its
// history exactly once.
func ensureLogSearchIndex(db *gorm.DB) (created bool, err error) {
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, logFTSTable).Scan(&n).Error; err != nil {
		return false, fmt.Errorf("checking for %s: %w", logFTSTable, err)
	}
	if n == 0 {
		if err := db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS ` + logFTSTable + ` USING fts5(message, content='irc_logs', content_rowid='id', tokenize='trigram')`).Error; err != nil {
			return false, fmt.Errorf("creating %s: %w", logFTSTable, err)
		}
		created = true
	}
	// IF NOT EXISTS also self-heals a table whose trigger went missing — and
	// completes one whose trigger creation failed here: a table without its
	// trigger is harmless on an unmarked file, so nothing is dropped. With
	// created advisory, a DROP could remove a table the backfill's clean
	// slate had just made, and under a live trigger that is the writer-INSERT
	// failure this file exists to prevent.
	if err := db.Exec(`CREATE TRIGGER IF NOT EXISTS ` + logFTSInsertTrig + ` AFTER INSERT ON irc_logs BEGIN
    INSERT INTO ` + logFTSTable + ` (rowid, message) VALUES (new.id, new.message);
END`).Error; err != nil {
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
			logIndexLogger.Info("irclog: search index built", "file", f.path, "rows", rows, "elapsed", fmtDuration(time.Since(started)))
		}
	}
	return nil
}

// openLogBackfillHandle opens a period file for the backfill — with the
// writer, the only code that writes to one. It is the readers' short-lived
// handle plus _txlock=immediate: every transaction begun on this connection
// starts with BEGIN IMMEDIATE and so takes the write lock up front (waiting
// out busy_timeout for the writer) instead of at its first write statement.
//
// The clean slate's exactly-once argument depends on that — see
// backfillLogFile. It also makes the copy phase robust by construction: a
// chunk's first statement writes the FTS5 VIRTUAL TABLE, and on a connection
// that has not connected it yet such a first write is the read-to-write
// upgrade described at LogWriter.openDB (no busy handler: SQLITE_BUSY at
// once, or SQLITE_BUSY_SNAPSHOT). Here the clean slate's own CREATE has
// already connected it on this connection; BEGIN IMMEDIATE means that is
// not load-bearing.
func openLogBackfillHandle(path string) (*gorm.DB, error) {
	return openLogHandle(path, "_pragma=busy_timeout(5000)&_txlock=immediate")
}

// backfillLogFile brings one period file's search index up to date and
// returns the rows it indexed. It uses its own short-lived handle
// (openLogBackfillHandle — transactions begin IMMEDIATE), never the
// writer's own.
func backfillLogFile(ctx context.Context, path string, chunk int) (int, error) {
	db, err := openLogBackfillHandle(path)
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
	//
	// ONE transaction, and it holds the write lock from its first statement
	// (BEGIN IMMEDIATE — openLogBackfillHandle). Both are load-bearing on
	// the live period file:
	//
	//   - Atomic DDL: no other connection can ever observe the trigger
	//     without its table. As separate autocommit statements that state
	//     was reachable: the writer's openDB (ensureLogSearchIndex) landing
	//     between DROP TRIGGER and DROP TABLE still found the table, so its
	//     CREATE TRIGGER IF NOT EXISTS re-created the trigger — and the
	//     backfill's very next statement dropped that table. A writer INSERT
	//     in the gap until the recreate then fired the trigger against
	//     nothing and failed with "no such table": writeBatch DISCARDS a
	//     failed batch. (TestBackfillCleanSlateIsAtomic)
	//   - The lock is what makes the snapshot exact. maxID is read here,
	//     inside the transaction, so no writer insert can land between the
	//     read and the trigger going live at COMMIT: every id <= maxID is the
	//     backfill's alone, every id above it the trigger's alone, and ids
	//     are monotonic — nothing is indexed twice or never. Read after the
	//     commit instead, a row the writer inserted in between had id <=
	//     maxID AND rode the new trigger: indexed twice. And the lock must
	//     be taken by BEGIN, not left to the first write: on a file with no
	//     index objects yet both DROPs are no-ops, a deferred transaction
	//     would read maxID with the lock free, and a writer commit in the
	//     gap then fails the whole transaction with SQLITE_BUSY_SNAPSHOT.
	//     (TestBackfillSnapshotHoldsWriteLock)
	var maxID int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DROP TRIGGER IF EXISTS " + logFTSInsertTrig).Error; err != nil {
			return fmt.Errorf("dropping trigger: %w", err)
		}
		if err := tx.Exec("DROP TABLE IF EXISTS " + logFTSTable).Error; err != nil {
			return fmt.Errorf("dropping %s: %w", logFTSTable, err)
		}
		if err := tx.Raw("SELECT COALESCE(MAX(id), 0) FROM irc_logs").Scan(&maxID).Error; err != nil {
			return fmt.Errorf("snapshotting %s: %w", path, err)
		}
		if logIndexCleanSlateHook != nil {
			logIndexCleanSlateHook()
		}
		_, err := ensureLogSearchIndex(tx)
		return err
	}); err != nil {
		return 0, err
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
		logIndexLogger.Info("irclog: search index backfill finished", "elapsed", fmtDuration(time.Since(started)))
	}()
}
