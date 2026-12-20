package main

import (
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var embedMigrations embed.FS

// dbTimeFormat is the storage format for created_at: UTC with
// MILLISECOND precision, generated in Go so uploads never depend on the
// server's clock configuration. Seconds are not enough — the keyset
// ordering is (created_at DESC, id DESC) and ids are random, so two
// images completing inside the same second would order arbitrarily;
// with max_workers > 1 that genuinely happens (Sep 2026 production:
// generations finishing back-to-back). Fixed-width ms strings keep
// lexicographic == chronological among new rows. Legacy rows written
// at second precision sort BEFORE any ms row in the same second
// (string prefix comparison) — at most a one-second inversion for
// pre-migration data, accepted.
const dbTimeFormat = "2006-01-02 15:04:05.000"

// dbTimeFormatLegacy is the pre-millisecond format. parseDBTime
// accepts both so old rows and old-format cursors keep working.
const dbTimeFormatLegacy = "2006-01-02 15:04:05"

// parseDBTime parses a stored created_at in either precision.
func parseDBTime(s string) (time.Time, bool) {
	if t, err := time.Parse(dbTimeFormat, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(dbTimeFormatLegacy, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

const (
	thumbStatusPending = "pending"
	thumbStatusReady   = "ready"
	thumbStatusFailed  = "failed"
	// meta_source values recording which side contributed metadata:
	// "exif" (EXIF/workflow only), "upload" (form meta only),
	// "upload+exif" (both).
	metaSourceEXIF          = "exif"
	metaSourceUpload        = "upload"
	metaSourceUploadAndEXIF = "upload+exif"

	// images.safety values (migration 003). 'unknown' is default-deny:
	// the safe site shows only allowed-network origins ∪ (safety='safe'
	// AND NOT edited), so rows without a verdict stay invisible there
	// until one lands (upload meta, EXIF-note re-extract backfill, or
	// the -safety admin CLI's manual marking). A verdict, once stored,
	// is only ever changed by an explicit write — merges and re-extracts
	// preserve it. The verdict arm is closed to edited rows
	// (images.edited, migration 008): the vet is text-only and never
	// sees an edit's input image, so an edit crosses only via the
	// network arm.
	safetyUnknown = "unknown"
	safetySafe    = "safe"
	safetyUnsafe  = "unsafe"
)

// dbImage mirrors the images table. Graph-derived columns are populated by
// the extraction milestone; until then they ride along as zero values.
type dbImage struct {
	ID          string `db:"id"`
	SHA256      string `db:"sha256"`
	Filename    string `db:"filename"`
	MimeType    string `db:"mime_type"`
	SizeBytes   int64  `db:"size_bytes"`
	Width       *int   `db:"width"`
	Height      *int   `db:"height"`
	CreatedAt   string `db:"created_at"`
	ThumbStatus string `db:"thumb_status"`
	Hidden      bool   `db:"hidden"`

	OriginalPrompt string  `db:"original_prompt"`
	EnhancedPrompt string  `db:"enhanced_prompt"`
	NegativePrompt string  `db:"negative_prompt"`
	Reasoning      string  `db:"reasoning"`
	JobID          *string `db:"job_id"`
	LLMGenerated   bool    `db:"llm_generated"`
	Network        *string `db:"network"`
	Channel        *string `db:"channel"`
	Nick           *string `db:"nick"`
	WorkflowName   *string `db:"workflow_name"`
	// Safety is one of safetyUnknown | safetySafe | safetyUnsafe —
	// never "" and never NULL after insert (dbInsertImage normalizes a
	// zero value to 'unknown'; migration 003 backfilled all
	// pre-existing rows the same way).
	Safety string `db:"safety"`
	// Edited is true for images produced by an img-mcp edit job (edited_from
	// non-empty in the upload meta / EXIF note). Monotonic: once true it is
	// never cleared (a note that lacks the field cannot un-edit a row).
	Edited bool `db:"edited"`

	Seed      *int64   `db:"seed"`
	Steps     *int     `db:"steps"`
	Cfg       *float64 `db:"cfg"`
	Denoise   *float64 `db:"denoise"`
	Sampler   *string  `db:"sampler"`
	Scheduler *string  `db:"scheduler"`
	ModelUnet *string  `db:"model_unet"`
	ModelClip *string  `db:"model_clip"`
	ModelVae  *string  `db:"model_vae"`
	Loras     *string  `db:"loras"`

	WorkflowJSON string `db:"workflow_json"`
	MetaSource   string `db:"meta_source"`

	// LikeCount/DislikeCount are NOT columns on images: they are
	// hydrated onto rows by the likes layer (hydrateVoteCounts) after
	// the base fetch. SELECT i.* scans leave them zero — sqlx only
	// errors on result columns with no struct field, never the
	// reverse — and no INSERT or UPDATE ever names them.
	LikeCount    int `db:"like_count"`
	DislikeCount int `db:"dislike_count"`

	// Reactions is the emoji → count tally, hydrated by the reactions
	// layer (hydrateReactionCounts). Nil = no reactions; every
	// consumer treats nil and empty identically. No db tag: it is
	// never scanned from a result set.
	Reactions map[string]int `db:"-"`
}

func initDB(dbPath string) (*sqlx.DB, error) {
	dir := filepath.Dir(dbPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("creating database directory %s: %w", dir, err)
		}
	}

	sqldb, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("opening database %s: %w", dbPath, err)
	}

	sqldb.SetMaxOpenConns(1)

	if err := goose.SetDialect("sqlite3"); err != nil {
		sqldb.Close()
		return nil, fmt.Errorf("setting goose dialect: %w", err)
	}

	goose.SetBaseFS(embedMigrations)

	if err := goose.Up(sqldb, "migrations"); err != nil {
		sqldb.Close()
		return nil, fmt.Errorf("running migrations: %w", err)
	}

	db := sqlx.NewDb(sqldb, "sqlite")

	loggerDB.Info("Database initialized", "path", dbPath)
	return db, nil
}

func closeDB(db *sqlx.DB) {
	if db != nil {
		db.Close()
	}
}

func dbInsertImage(db *sqlx.DB, img *dbImage) error {
	// safety normalization at the write boundary: a zero-value ("")
	// Safety — any hand-built dbImage, e.g. the import path or test
	// fixtures — lands as the column's semantic default 'unknown', so
	// the DB invariant (values are exactly unknown|safe|unsafe) holds
	// for every writer without each caller remembering to set it.
	_, err := db.NamedExec(
		`INSERT INTO images (
			id, sha256, filename, mime_type, size_bytes, width, height,
			created_at, thumb_status, hidden,
			original_prompt, enhanced_prompt, negative_prompt, reasoning,
			job_id, llm_generated, network, channel, nick, workflow_name,
			safety, edited,
			seed, steps, cfg, denoise, sampler, scheduler,
			model_unet, model_clip, model_vae, loras,
			workflow_json, meta_source
		) VALUES (
			:id, :sha256, :filename, :mime_type, :size_bytes, :width, :height,
			:created_at, :thumb_status, :hidden,
			:original_prompt, :enhanced_prompt, :negative_prompt, :reasoning,
			:job_id, :llm_generated, :network, :channel, :nick, :workflow_name,
			COALESCE(NULLIF(:safety, ''), 'unknown'), :edited,
			:seed, :steps, :cfg, :denoise, :sampler, :scheduler,
			:model_unet, :model_clip, :model_vae, :loras,
			:workflow_json, :meta_source
		)`, img)
	return err
}

// dbGetImageByID fetches one row including hidden ones (callers distinguish
// 404 from 410). Returns sql.ErrNoRows when the id is unknown.
func dbGetImageByID(db *sqlx.DB, id string) (*dbImage, error) {
	var img dbImage
	err := db.Get(&img, `SELECT * FROM images WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	return &img, nil
}

// dbGetImageSiteVisibility fetches exactly the three columns the
// safe-site visibility flag consults — network, safety, and edited;
// siteCanSee reads nothing else. The thumb-ready publish path re-reads
// its row through this (one indexed SELECT per thumbnail completion)
// instead of dbGetImageByID's SELECT *, which drags workflow_json —
// potentially tens of KB per row — along for three scalars' worth of
// answer. The returned dbImage is PARTIAL by design: only Network,
// Safety, and Edited are populated, and callers must not reach for
// other fields. The edited column is LOAD-BEARING in the projection:
// a missing column leaves Edited at its false zero value and every
// thumb-ready event for an edited image would fail OPEN on the safe
// site. Returns sql.ErrNoRows when the id is unknown (publishThumbReady
// maps that to fail-closed: the event is withheld from the safe site).
func dbGetImageSiteVisibility(db *sqlx.DB, id string) (*dbImage, error) {
	var img dbImage
	err := db.Get(&img, `SELECT network, safety, edited FROM images WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	return &img, nil
}

func dbImageIDExists(db *sqlx.DB, id string) (bool, error) {
	var exists bool
	err := db.Get(&exists, `SELECT EXISTS(SELECT 1 FROM images WHERE id = ?)`, id)
	return exists, err
}

// dbImageSHAExists reports whether any row already stores this hash.
// Hidden rows count as present: their bytes are in the store, and import
// dedupe must not resurrect a soft-deleted gallery entry. Used by import
// mode — the upload path deliberately does NOT call this (uploads mint a
// fresh row per generation even for known hashes; imports must be
// idempotent instead).
func dbImageSHAExists(db *sqlx.DB, sha string) (bool, error) {
	var exists bool
	err := db.Get(&exists, `SELECT EXISTS(SELECT 1 FROM images WHERE sha256 = ?)`, sha)
	return exists, err
}

// dbGetNewerImage returns the image immediately NEWER than the keyset
// cursor (created_at DESC, id DESC ordering — "newer" sorts before the
// cursor), filtering hidden rows and rows invisible on the requesting
// site. It is the details page's prev link and half of the neighbors
// API. sql.ErrNoRows maps to (nil, nil): no newer visible image exists,
// which is the normal end-of-gallery case.
//
// The row-value form `(created_at, id) > (?, ?)` lets SQLite range-seek
// idx_images_created directly; the equivalent OR-shaped predicate plans
// as MULTI-INDEX OR + temp b-tree (guarded by TestKeysetQueriesUseIndex-
// Seek in db_test.go). The site visibility fragment (when sc is a safe
// site) appends as one more AND conjunct on the images row, so the walk
// steps over site-invisible rows exactly like it steps over hidden ones.
func dbGetNewerImage(db *sqlx.DB, createdAt, id string, sc siteCtx) (*dbImage, error) {
	frag, fargs := siteVisibilityFilter(sc)
	var img dbImage
	err := db.Get(&img, `
		SELECT i.* FROM images i
		WHERE i.hidden = 0
		  AND (i.created_at, i.id) > (?, ?)`+frag+`
		ORDER BY i.created_at ASC, i.id ASC
		LIMIT 1`, append([]any{createdAt, id}, fargs...)...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &img, nil
}

// dbGetOlderImage is dbGetNewerImage's mirror: the image immediately
// OLDER than the cursor (the next link / gallery paging direction),
// hidden- and site-filtered the same way.
func dbGetOlderImage(db *sqlx.DB, createdAt, id string, sc siteCtx) (*dbImage, error) {
	frag, fargs := siteVisibilityFilter(sc)
	var img dbImage
	err := db.Get(&img, `
		SELECT i.* FROM images i
		WHERE i.hidden = 0
		  AND (i.created_at, i.id) < (?, ?)`+frag+`
		ORDER BY i.created_at DESC, i.id DESC
		LIMIT 1`, append([]any{createdAt, id}, fargs...)...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &img, nil
}

// dbGetLatestImage returns the single newest visible image on the
// requesting site — the /latest page's row source. It is the keyset
// gallery walk collapsed to one row: same hidden filter, same site
// visibility fragment, same (created_at DESC, id DESC) order, so the
// /latest page can never serve a row its own details route would
// 404 (site-invisible) or 410 (hidden) on the same host. sql.ErrNoRows
// maps to (nil, nil): the empty-site case is a normal render, not an
// error.
func dbGetLatestImage(db *sqlx.DB, sc siteCtx) (*dbImage, error) {
	frag, fargs := siteVisibilityFilter(sc)
	var img dbImage
	err := db.Get(&img,
		`SELECT i.* FROM images i
		WHERE i.hidden = 0`+frag+`
		ORDER BY i.created_at DESC, i.id DESC
		LIMIT 1`, fargs...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &img, nil
}

// dbGetPendingThumbIDs returns every row still awaiting thumbnails; the
// worker's startup re-scan enqueues them so a crash between INSERT and
// generation never strands placeholders forever.
func dbGetPendingThumbIDs(db *sqlx.DB) ([]string, error) {
	var ids []string
	err := db.Select(&ids, `SELECT id FROM images WHERE thumb_status = ? ORDER BY created_at DESC, id DESC`, thumbStatusPending)
	return ids, err
}

// dbUpdateThumbStatus flips thumb_status (terminal 'failed' today; a
// future admin action may reset to 'pending' for a retry).
func dbUpdateThumbStatus(db *sqlx.DB, id, status string) error {
	_, err := db.Exec(`UPDATE images SET thumb_status = ? WHERE id = ?`, status, id)
	return err
}

// dbUpdateThumbReady marks the row ready and backfills the decoded bounds
// ONLY where the columns are NULL — extraction owns them when the graph
// had a latent node; decoding is the fallback, not an overwrite.
func dbUpdateThumbReady(db *sqlx.DB, id string, width, height int) error {
	_, err := db.Exec(
		`UPDATE images SET thumb_status = ?, width = COALESCE(width, ?), height = COALESCE(height, ?) WHERE id = ?`,
		thumbStatusReady, width, height, id)
	return err
}

// dbGetGalleryPage returns one keyset page (created_at DESC, id DESC),
// hidden-filtered and site-filtered: the safe site's visibility
// fragment rides the same WHERE as one more AND conjunct on the images
// row. Empty after* yields the first page. Callers fetch limit+1 rows
// to detect has-more. Rows come back with LikeCount/DislikeCount
// hydrated (one extra grouped query — card rendering needs both
// counts on every row).
func dbGetGalleryPage(db *sqlx.DB, afterCreatedAt, afterID string, limit int, sc siteCtx) ([]dbImage, error) {
	frag, fargs := siteVisibilityFilter(sc)
	var rows []dbImage
	var err error
	if afterCreatedAt == "" {
		err = db.Select(&rows,
			`SELECT i.* FROM images i WHERE i.hidden = 0`+frag+
				` ORDER BY i.created_at DESC, i.id DESC LIMIT ?`,
			append(append([]any{}, fargs...), limit)...)
	} else {
		err = db.Select(&rows,
			`SELECT i.* FROM images i WHERE i.hidden = 0 AND (i.created_at, i.id) < (?, ?)`+frag+
				` ORDER BY i.created_at DESC, i.id DESC LIMIT ?`,
			append(append([]any{afterCreatedAt, afterID}, fargs...), limit)...)
	}
	if err != nil {
		return nil, err
	}
	if err := hydrateVoteCounts(db, imagePtrs(rows)); err != nil {
		return nil, err
	}
	if err := hydrateReactionCounts(db, imagePtrs(rows)); err != nil {
		return nil, err
	}
	return rows, nil
}

// imagePtrs borrows pointers to each row's embedded dbImage for the
// batch hydrator (Go range-copy safety: &rows[i], not &loopvar).
func imagePtrs(rows []dbImage) []*dbImage {
	ptrs := make([]*dbImage, len(rows))
	for i := range rows {
		ptrs[i] = &rows[i]
	}
	return ptrs
}

// dbGetGalleryPageLiked returns one keyset page of the liked sort
// (score DESC, created_at DESC, id DESC), hidden- and site-filtered,
// with LikeCount/DislikeCount hydrated. Empty after* yields the first
// page; callers fetch limit+1 to detect has-more.
//
// The score is the NET vote — likes minus dislikes (owner choice, Oct
// 2026: dislikes demote) — computed as COALESCE(SUM(vote), 0) over
// the image's vote rows (vote is +1/-1, so the sum IS likes −
// dislikes and the empty-set COALESCE pins unrated rows at 0). The
// same correlated subselect text appears in the row-value cursor
// predicate and the ORDER BY, while the DISPLAYED counts hydrate via
// the separate grouped IN query (hydrateVoteCounts, same as the
// default sort) — so the row-value form `(<score>, created_at, id) <
// (?, ?, ?)` range-seeks exactly like the default mode's created/id
// keyset (the mutable sort column rules out an index anyway; gallery
// scale is hundreds-to-low-thousands of rows, a full scan + top-N
// sort).
//
// DESIGN NOTE (mutable sort column): scores change between page
// fetches, so a row whose score rose mid-scroll can reappear on the
// next page (or be skipped if it fell). This is inherent to keyset
// paging on a mutable column at this scale; the client's append-dedupe
// (gallery.js loadMore skips a card whose data-id is already attached)
// absorbs the reappearance case, and a skip self-heals on the next
// full page load. Trading strict snapshot consistency for zero extra
// machinery is the right call for a casual gallery.
func dbGetGalleryPageLiked(db *sqlx.DB, afterCount int, afterCreatedAt, afterID string, limit int, sc siteCtx) ([]dbImage, error) {
	frag, fargs := siteVisibilityFilter(sc)
	scoreExpr := `(SELECT COALESCE(SUM(l.vote), 0) FROM likes l WHERE l.image_id = i.id)`
	var rows []dbImage
	var err error
	if afterCreatedAt == "" {
		err = db.Select(&rows,
			`SELECT i.* FROM images i WHERE i.hidden = 0`+frag+
				` ORDER BY `+scoreExpr+` DESC, i.created_at DESC, i.id DESC LIMIT ?`,
			append(append([]any{}, fargs...), limit)...)
	} else {
		args := append([]any{afterCount, afterCreatedAt, afterID}, fargs...)
		args = append(args, limit)
		err = db.Select(&rows,
			`SELECT i.* FROM images i WHERE i.hidden = 0 AND (`+scoreExpr+`, i.created_at, i.id) < (?, ?, ?)`+frag+
				` ORDER BY `+scoreExpr+` DESC, i.created_at DESC, i.id DESC LIMIT ?`,
			args...)
	}
	if err != nil {
		return nil, err
	}
	if err := hydrateVoteCounts(db, imagePtrs(rows)); err != nil {
		return nil, err
	}
	if err := hydrateReactionCounts(db, imagePtrs(rows)); err != nil {
		return nil, err
	}
	return rows, nil
}

// dbHideImage soft-deletes a row: hidden=1, nothing else. DESIGN NOTE
// — soft delete only, never byte deletion: the store is content
// addressed and dedupe means N rows can share one stored file, so
// removing bytes from disk would pull the ground out from under sibling
// rows; and hidden routes answer 410 forever, which is the honest
// response for a URL that was already pasted into IRC. The UPDATE is
// guarded with `hidden = 0` and reports rows-affected so two racing
// DELETEs elect exactly one winner — the loser sees false (→ HTTP
// 410 from the handler) instead of re-publishing the image-hidden
// event for a row that is already gone.
//
// FTS note: the images_fts_au trigger only fires for UPDATEs of the
// prompt columns, so hiding deliberately leaves the row's tokens in the
// index — every search path joins back to images and filters
// hidden = 0 (covered in search_test.go).
func dbHideImage(db *sqlx.DB, id string) (bool, error) {
	res, err := db.Exec(`UPDATE images SET hidden = 1 WHERE id = ? AND hidden = 0`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// dbSetSafety writes an explicit admin safety verdict:
// `SET safety = ? WHERE id = ?`, nothing else. DESIGN NOTE — this
// UPDATE is deliberately NOT guarded on the current value, unlike
// dbHideImage's `AND hidden = 0`. The hide guard exists so two racing
// DELETEs elect exactly one winner and the loser can answer 410
// instead of re-publishing the image-hidden SSE event; here there is
// no event to suppress (the -safety CLI is offline) and last-write-
// wins IS the semantics — an explicit admin set must apply over ANY
// prior value, because overriding is the tool's entire purpose
// (clearing the accumulated 'unknown' pile, correcting a mis-vetted
// 'unsafe', resetting a wrong 'safe' back to 'unknown'). The column
// invariant stays intact without a guard: every caller value is
// pre-validated to exactly unknown|safe|unsafe (parseSafetyValue
// before any DB call). rows-affected is still reported — zero after a
// successful lookup means the row vanished between the two statements
// (no hard delete exists, so that path is a tripwire, surfaced by the
// CLI as a not-found line, not an expected outcome).
//
// FTS note: like dbHideImage, this touches none of the prompt columns
// the images_fts_au trigger watches, so no index dance is needed —
// the searchable text is unchanged; the verdict is visibility state,
// not content. Re-extract and dbUpdateImageMetadata preserve the
// stored verdict (their safety writes are fill-only / explicit-only),
// so nothing but this function or a fresh upload verdict moves it.
func dbSetSafety(db *sqlx.DB, id, safety string) (bool, error) {
	res, err := db.Exec(`UPDATE images SET safety = ? WHERE id = ?`, safety, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// nullStr maps "" to SQL NULL for the display-only provenance columns, so
// later queries can distinguish "not provided" from "empty".
func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// dbGetImagesWithWorkflow returns every row carrying an embedded workflow
// graph (hidden rows included — re-extraction is metadata-only and must not
// resurrect or alter visibility state).
func dbGetImagesWithWorkflow(db *sqlx.DB) ([]dbImage, error) {
	var rows []dbImage
	err := db.Select(&rows,
		`SELECT * FROM images WHERE workflow_json IS NOT NULL AND workflow_json != '' ORDER BY id ASC`)
	return rows, err
}

// dbUpdateImageMetadata rewrites exactly the metadata columns the upload
// INSERT writes — never thumb_status, hidden, sha256, filename, mime_type,
// size_bytes, or created_at. Updating original_prompt/enhanced_prompt fires
// the FTS 'delete' dance via the images_fts_au trigger, so search stays in
// sync with the rewritten prompts. width/height use COALESCE — fresh graph
// dims win when present, but a graph with no recognizable latent source
// must not NULL out dimensions the thumb worker backfilled from the decoded
// image (that ownership rule mirrors dbUpdateThumbReady's own
// fill-only-when-NULL COALESCE). safety uses the same guarded shape for
// strings: an empty payload value ("") keeps the stored verdict — a
// hand-built update struct can never clobber a classification — while an
// explicit verdict (the re-extract backfill writes one that way) lands.
// edited is monotonic: `edited OR :edited` — once true it is never
// cleared (a note lacking edited_from cannot un-edit a row).
func dbUpdateImageMetadata(db *sqlx.DB, img *dbImage) error {
	_, err := db.NamedExec(
		`UPDATE images SET
			original_prompt = :original_prompt,
			enhanced_prompt = :enhanced_prompt,
			negative_prompt = :negative_prompt,
			reasoning = :reasoning,
			job_id = :job_id,
			llm_generated = :llm_generated,
			network = :network,
			channel = :channel,
			nick = :nick,
			workflow_name = :workflow_name,
			safety = COALESCE(NULLIF(:safety, ''), safety),
			edited = (edited OR :edited),
			seed = :seed,
			steps = :steps,
			cfg = :cfg,
			denoise = :denoise,
			sampler = :sampler,
			scheduler = :scheduler,
			model_unet = :model_unet,
			model_clip = :model_clip,
			model_vae = :model_vae,
			loras = :loras,
			workflow_json = :workflow_json,
			width = COALESCE(:width, width),
			height = COALESCE(:height, height),
			meta_source = :meta_source
		 WHERE id = :id`, img)
	return err
}

func ptrValue[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
