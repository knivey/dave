package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	logxi "github.com/mgutz/logxi/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uploadOne uploads a small PNG and returns the decoded response.
func uploadOne(t *testing.T, ts *httptest.Server) uploadResponse {
	t.Helper()
	resp := doUpload(t, ts, testAPIKey, uploadParts{hasFile: true, filename: "test.png", data: pngBytes("route test")})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	return decodeUploadResponse(t, resp)
}

func TestOrigRouteServesDirect(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	data := pngBytes("route test")
	ur := uploadOne(t, ts)

	req, err := http.NewRequest("GET", ur.URL, nil)
	require.NoError(t, err)
	resp := doReq(t, ts, req)

	require.Equal(t, http.StatusOK, resp.StatusCode, "direct 200, no redirect hops")
	assert.Equal(t, "image/png", resp.Header.Get("Content-Type"))
	assert.Equal(t, "public, max-age=31536000, immutable", resp.Header.Get("Cache-Control"))
	assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	assert.NotEmpty(t, resp.Header.Get("Content-Length"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, data, body, "original bytes served verbatim")
}

func TestOrigRouteFilenameMismatch(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	ur := uploadOne(t, ts)

	req, err := http.NewRequest("GET", ts.URL+"/"+ur.ID+"/orig/other.png", nil)
	require.NoError(t, err)
	resp := doReq(t, ts, req)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestOrigRouteUnknownID(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	req, err := http.NewRequest("GET", ts.URL+"/zzzzzzz/orig/test.png", nil)
	require.NoError(t, err)
	resp := doReq(t, ts, req)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestOrigRouteInvalidIDs(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	for _, id := range []string{"short", "eightchar", "abc12 3", "abc-123"} {
		t.Run(id, func(t *testing.T) {
			req, err := http.NewRequest("GET", ts.URL+"/"+id+"/orig/test.png", nil)
			require.NoError(t, err)
			resp := doReq(t, ts, req)
			assert.Equal(t, http.StatusNotFound, resp.StatusCode, "malformed id never reaches the DB")
		})
	}
}

func TestImagePageStub(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	meta := `{"original_prompt":"shrew walkin down main street"}`
	resp := doUpload(t, ts, testAPIKey, uploadParts{hasFile: true, filename: "shrew.webp", data: pngBytes("s"), meta: meta})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	ur := decodeUploadResponse(t, resp)

	req, err := http.NewRequest("GET", ur.Page, nil)
	require.NoError(t, err)
	page := doReq(t, ts, req)

	require.Equal(t, http.StatusOK, page.StatusCode)
	assert.Equal(t, "text/html; charset=utf-8", page.Header.Get("Content-Type"))
	assert.Equal(t, "no-cache", page.Header.Get("Cache-Control"))
	assert.Equal(t, "nosniff", page.Header.Get("X-Content-Type-Options"))

	body, err := io.ReadAll(page.Body)
	require.NoError(t, err)
	html := string(body)
	assert.Contains(t, html, ur.ID)
	assert.Contains(t, html, "shrew.webp")
	assert.Contains(t, html, "shrew walkin down main street")
	assert.Contains(t, html, ur.ID+"/orig/shrew.webp", "links to the original file")
}

func TestImagePageUnknownID(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	req, err := http.NewRequest("GET", ts.URL+"/zzzzzzz", nil)
	require.NoError(t, err)
	resp := doReq(t, ts, req)

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestIndexPage(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	req, err := http.NewRequest("GET", ts.URL+"/", nil)
	require.NoError(t, err)
	resp := doReq(t, ts, req)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "test site")
	assert.Equal(t, "no-cache", resp.Header.Get("Cache-Control"))
}

// TestRouteIsolation pins the routing precedence: exact routes always win
// over the /{id} wildcard, and only well-formed ids reach the page/orig
// handlers. Admin paths, /updo, and junk paths never collide with /{id}.
func TestRouteIsolation(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	tests := []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{"GetUpdoNotAnIdPage", http.MethodGet, "/updo", http.StatusNotFound},
		{"GetAdminNotAnIdPage", http.MethodGet, "/admin", http.StatusNotFound},
		{"GetAdminReloadNotRouted", http.MethodGet, "/admin/reload", http.StatusNotFound},
		// The favicon has its own exact-literal route (M7); the
		// id-shaped catch-all would 404 it since "favicon.ico" is 11
		// chars and contains '.'.
		{"GetFaviconServedByLiteralRoute", http.MethodGet, "/favicon.ico", http.StatusOK},
		// /latest likewise: 6 chars, not id-shaped — the exact-literal
		// route serves it; without one the catch-all would 404 it.
		{"GetLatestServedByLiteralRoute", http.MethodGet, "/latest", http.StatusOK},
		{"IdTooShort", http.MethodGet, "/abc", http.StatusNotFound},
		{"IdTooLong", http.MethodGet, "/abcdefgh", http.StatusNotFound},
		{"NestedJunkPath", http.MethodGet, "/abc1234/junk", http.StatusNotFound},
		{"PostIdNotAllowed", http.MethodPost, "/abc1234", http.StatusMethodNotAllowed},
		{"IndexStillWorks", http.MethodGet, "/", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(tt.method, ts.URL+tt.path, nil)
			require.NoError(t, err)
			resp := doReq(t, ts, req)
			assert.Equal(t, tt.want, resp.StatusCode)
		})
	}

	// /updo must keep its auth behavior (not fall through to /{id}).
	resp := doUpload(t, ts, "", uploadParts{hasFile: true, filename: "x.png", data: pngBytes("x")})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestAdminReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
[auth]
api_key = "`+testAPIKey+`"

[site]
title = "before"

[server]
addr = ":8081"
`), 0644))

	cfg, err := loadConfig(cfgPath)
	require.NoError(t, err)
	app := newTestApp(t, cfg)
	app.configPath = cfgPath
	ts := newTestServer(t, app)

	// Change a reloadable field and a non-reloadable one.
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
[auth]
api_key = "`+testAPIKey+`"

[site]
title = "after"

[server]
addr = ":9999"
`), 0644))

	req, err := http.NewRequest("POST", ts.URL+"/admin/reload", nil)
	require.NoError(t, err)
	req.Header.Set("X-API-Key", testAPIKey)
	resp := doReq(t, ts, req)

	require.Equal(t, http.StatusOK, resp.StatusCode)
	var rr reloadResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&rr))
	assert.Equal(t, "ok", rr.Status)
	assert.Len(t, rr.Warnings, 1)
	assert.Contains(t, rr.Warnings[0], "server.addr")

	got := app.getConfig()
	assert.Equal(t, "after", got.Site.Title, "reloadable field applied")
	assert.Equal(t, ":8081", got.Server.Addr, "non-reloadable field frozen at startup value")
}

// injectLookupFailure swaps the handler's row-lookup seam for one that
// always errors, exercising the 500 branch of App.lookupImage.
func injectLookupFailure(t *testing.T) {
	t.Helper()
	orig := dbGetImageByIDFn
	dbGetImageByIDFn = func(db *sqlx.DB, id string) (*dbImage, error) {
		return nil, fmt.Errorf("injected db failure")
	}
	t.Cleanup(func() { dbGetImageByIDFn = orig })
}

func TestImagePageDBErrorReturns500(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	injectLookupFailure(t)

	req, err := http.NewRequest("GET", ts.URL+"/zzzzzzz", nil)
	require.NoError(t, err)
	resp := doReq(t, ts, req)

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "DB failure on the page route must surface as 500, not 404")
}

func TestOrigRouteDBErrorReturns500(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	injectLookupFailure(t)

	req, err := http.NewRequest("GET", ts.URL+"/zzzzzzz/orig/test.png", nil)
	require.NoError(t, err)
	resp := doReq(t, ts, req)

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "DB failure on the orig route must surface as 500, not 404")
}

func TestThumbRouteMatrix(t *testing.T) {
	// safeSiteTestConfig (not testConfig): behavior-neutral for the
	// default-host requests below — the default site is unchanged by
	// design — and it lets HiddenIs410 assert the 410 through the SAFE
	// host too, where the row is refused twice over.
	app := newTestApp(t, safeSiteTestConfig())
	ts := newTestServer(t, app)
	cfg := testConfig()

	// plain call form: the returned hash is not needed here (the route
	// matrix keys on the image id, not the content hash).
	insertImageWithFile(t, app, "aaaa00a", loadFixture(t, "plain.webp"))
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "aaaa00a"))
	insertImageWithFile(t, app, "bbbb00b", loadFixture(t, "enhanced.webp")) // stays pending (NULL network: invisible on safe)
	insertImageWithFile(t, app, "cccc00c", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Hidden = true
		// Hidden on a DISALLOWED network (efnet), deliberately not the
		// NULL-network shape insertImageWithFile would leave: on the
		// safe host this row is hidden AND site-invisible, so the 410
		// below can only come from the hidden check firing FIRST — a
		// hidden-but-allowed row would 410 under either check order
		// and discriminate nothing. The row also stays PENDING (no
		// processThumbJob): hidden must 410 even when the status
		// branch below would happily serve placeholder bytes.
		img.Network = ptrStr("efnet")
	})
	insertImageWithFile(t, app, "ffff00f", loadFixture(t, "plain.webp"))
	// Terminal failure the way the worker records it — no processThumbJob.
	require.NoError(t, dbUpdateThumbStatus(app.db, "ffff00f", thumbStatusFailed))

	t.Run("ReadyServesImmutableJPEG", func(t *testing.T) {
		for _, size := range []string{"small", "display"} {
			resp := fetchPath(t, ts, "/aaaa00a/t/"+size)
			assert.Equal(t, 200, resp.StatusCode, size)
			assert.Equal(t, "image/jpeg", resp.Header.Get("Content-Type"), size)
			assert.Equal(t, "public, max-age=31536000, immutable", resp.Header.Get("Cache-Control"), size)
			assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"), size)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.True(t, bytes.HasPrefix(body, []byte{0xFF, 0xD8}), size)
		}
	})
	t.Run("PendingServesPlaceholderNoStore", func(t *testing.T) {
		for _, size := range []string{"small", "display"} {
			resp := fetchPath(t, ts, "/bbbb00b/t/"+size)
			assert.Equal(t, 200, resp.StatusCode, size)
			assert.Equal(t, "image/jpeg", resp.Header.Get("Content-Type"), size)
			// no-store (not no-cache): the URL's content swaps from
			// placeholder to real bytes without changing, so no
			// intermediary may ever cache the placeholder.
			assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"), size)
			assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"), size)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.True(t, bytes.HasPrefix(body, []byte{0xFF, 0xD8}), size)
			assert.Equal(t, placeholderThumbJPEG, body, "%s: served bytes are exactly the embedded placeholder", size)
		}
	})
	t.Run("PendingPlaceholderNeverLeaksExistenceOnSafeHost", func(t *testing.T) {
		// bbbb00b is pending with a NULL network: invisible on the
		// safe host. It must 404 there EXACTLY like an unknown id —
		// the placeholder (and its 200) may not become an existence
		// oracle; the siteCanSee check runs before the status branch.
		// (The same row's default-host 200 placeholder is pinned by
		// PendingServesPlaceholderNoStore above.)
		status, _ := getPageHost(t, ts, "safe.example.com", "/bbbb00b/t/small")
		assert.Equal(t, http.StatusNotFound, status)
	})
	t.Run("FailedIs404NoCache", func(t *testing.T) {
		resp := fetchPath(t, ts, "/ffff00f/t/small")
		assert.Equal(t, 404, resp.StatusCode)
		assert.Equal(t, "no-cache", resp.Header.Get("Cache-Control"), "the JS data-orig fallback path depends on this being re-checked")
	})
	t.Run("HiddenIs410", func(t *testing.T) {
		resp := fetchPath(t, ts, "/cccc00c/t/small")
		assert.Equal(t, http.StatusGone, resp.StatusCode)
		// Through the safe host the same row is hidden AND
		// disallowed-origin: still 410, proving the hidden check runs
		// before the site check (a site-check-first order would 404
		// here — the previous hidden+NULL-network row could not tell
		// the two apart on a no-safe-site config).
		status, _ := getPageHost(t, ts, "safe.example.com", "/cccc00c/t/small")
		assert.Equal(t, http.StatusGone, status)
	})
	t.Run("BadSizeTokenIs404", func(t *testing.T) {
		resp := fetchPath(t, ts, "/aaaa00a/t/huge")
		assert.Equal(t, 404, resp.StatusCode)
	})
	t.Run("UnknownIDIs404", func(t *testing.T) {
		resp := fetchPath(t, ts, "/zzzzzzz/t/small")
		assert.Equal(t, 404, resp.StatusCode)
	})
	t.Run("InvalidIDIs404", func(t *testing.T) {
		resp := fetchPath(t, ts, "/short/t/small")
		assert.Equal(t, 404, resp.StatusCode)
	})
}

// TestPlaceholderThumbAsset pins the embedded placeholder's shape: a
// real baseline JPEG, 16:10 (the card img's aspect-ratio — cover never
// crops it), and small enough to be a rounding error on the wire.
func TestPlaceholderThumbAsset(t *testing.T) {
	w, h := mustDecodeDims(t, placeholderThumbJPEG)
	assert.Equal(t, 240, w)
	assert.Equal(t, 150, h)
	assert.Less(t, len(placeholderThumbJPEG), 8<<10, "placeholder must stay tiny (a few KB at most)")
}

func TestStaticRoute(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	t.Run("StyleSheet", func(t *testing.T) {
		resp := fetchPath(t, ts, "/static/style.css")
		require.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "text/css; charset=utf-8", resp.Header.Get("Content-Type"))
		assert.Equal(t, "public, max-age=3600", resp.Header.Get("Cache-Control"))
		assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	})
	t.Run("Module", func(t *testing.T) {
		resp := fetchPath(t, ts, "/static/gallery.js")
		require.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "text/javascript; charset=utf-8", resp.Header.Get("Content-Type"))
	})
	t.Run("MissingIs404", func(t *testing.T) {
		resp := fetchPath(t, ts, "/static/nope.js")
		assert.Equal(t, 404, resp.StatusCode)
	})
	t.Run("NoDirectoryListing", func(t *testing.T) {
		// Both the embedded root and any trailing-slash target must 404
		// instead of rendering http.FileServer's directory index.
		for _, p := range []string{"/static/", "/static/app.js/"} {
			resp := fetchPath(t, ts, p)
			assert.Equal(t, 404, resp.StatusCode, p)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.NotContains(t, string(body), "gallery.js", "no file index in %s", p)
		}
	})
}

// TestGalleryThumbHealInvariant pins the live-card heal contract in the
// SERVED gallery.js (source-level; the behavioral pin is the browser
// harness at ~/dev/imgsite-debug/repro-thumb-race.ts):
//
//  1. onThumbReady must NEVER strip the `pending` class. The class is the
//     error listener's retry-arm flag: stripping it while a retry's 404
//     fetch is still in flight left a dead card (the error listener
//     early-returns on non-pending imgs, so no retries were ever armed
//     and the later 404 owned the element). `pending` may be cleared only
//     by a successful load (capture-phase load listener) or the data-orig
//     terminal fallback — exactly the two sanctioned sites below.
//  2. onThumbReady must force a REAL refetch via a cache-busting query.
//     Assigning an unchanged src is a verified no-op in Chromium (no
//     refetch, no abort), and removeAttribute+re-assign in the same task
//     dedupes to the same no-op; the bust is the only verified restart.
//  3. onThumbReady must target the card's img, NOT img.pending: pending
//     thumbs serve 200 placeholder bytes, and that successful load
//     clears `pending` within milliseconds of the card's arrival — by
//     thumb-ready time the img is virtually never .pending. An img.pending
//     query would early-return and strand the placeholder forever.
//  4. onThumbReady must sweep the detached set: a card trimmed out of
//     the grid keeps stale placeholder bytes until reload otherwise
//     (the placeholder load cleared the shimmer and left src set — the
//     mid-retry shape restore()'s re-arm used to heal is unreachable).
//     The sweep PRE-STAGES that shape (data-thumb refreshed, src
//     removed, shimmer re-presented) because a load fired on a detached
//     img never reaches the grid's capture listeners — mutating only,
//     no .pending querying, per rule 3.
func TestGalleryThumbHealInvariant(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	resp := fetchPath(t, ts, "/static/gallery.js")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	js := string(body)

	// Exactly the two sanctioned pending-clearing statements remain (the
	// error listener's orig fallback + the capture-phase load listener).
	// Scoped to `img.classList.remove` so prose in comments quoting old
	// code cannot skew the count.
	assert.Equal(t, 2, strings.Count(js, `img.classList.remove("pending")`),
		"pending must be cleared only by the load listener and the data-orig fallback")

	// Extract onThumbReady's body (up to the next top-level function).
	start := strings.Index(js, "function onThumbReady(")
	require.NotEqual(t, -1, start, "onThumbReady not found in served gallery.js")
	rest := js[start:]
	next := strings.Index(rest[len("function onThumbReady("):], "\nfunction ")
	end := len(rest)
	if next != -1 {
		end = next + len("function onThumbReady(")
	}
	handler := rest[:end]

	assert.NotContains(t, handler, "classList.remove",
		"onThumbReady must not clear pending — that is the retry-arm flag")
	assert.NotContains(t, handler, `"img.pending"`,
		"onThumbReady must target the card's img by data-id — the placeholder load clears .pending long before thumb-ready fires")
	assert.Contains(t, handler, `"v=" + Date.now()`,
		"onThumbReady must force a refetch with a cache-busting query (same-URL assign is a verified no-op in Chromium)")
	assert.Contains(t, handler, "detached.length",
		"onThumbReady must sweep the detached set — trimmed cards are invisible to the grid query and their load events can't reach the grid listeners")
	assert.Contains(t, handler, `classList.add("pending")`,
		"the detached sweep must pre-stage the shimmer state (mutation is sanctioned; only .pending QUERYING is forbidden)")
	assert.Contains(t, handler, `removeAttribute("src")`,
		"the detached sweep must drop src — restore()'s re-arm only picks imgs with no src attribute")
}

// TestGalleryLoadMoreReArmsSentinel pins the infinite-scroll paging
// repair in the SERVED gallery.js (source-level; the behavioral pin is
// the browser harness at ~/dev/imgsite-mobile-fix/verify.ts):
//
// The "cards" partial (pages.go) emits a FRESH
// <div class="sentinel" data-next-cursor=…> after every page that has
// a successor. loadMore used to append only the fetched article.card
// elements, drop the old sentinel, and then call watchSentinel() —
// which re-arms on grid.querySelector(".sentinel") and so found
// NOTHING: the IntersectionObserver was disarmed for good on the first
// fetched page, attached cards capped at ~96 (initial page + one
// fragment, under DOM_CAP), and trim()/restore() were unreachable
// while the server still had rows. The fix appends the fetched
// fragment's successor sentinel BEFORE removing the exhausted one.
func TestGalleryLoadMoreReArmsSentinel(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	resp := fetchPath(t, ts, "/static/gallery.js")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	js := string(body)

	// Extract loadMore's body (up to the next top-level function).
	start := strings.Index(js, "async function loadMore(")
	require.NotEqual(t, -1, start, "loadMore not found in served gallery.js")
	rest := js[start:]
	next := strings.Index(rest[len("async function loadMore("):], "\n\tfunction ")
	end := len(rest)
	if next != -1 {
		end = next + len("async function loadMore(")
	}
	handler := rest[:end]

	assert.Contains(t, handler, `doc.querySelector(".sentinel")`,
		"loadMore must pick up the fetched fragment's successor sentinel")
	assert.Contains(t, handler, "grid.appendChild(next)",
		"loadMore must append the successor sentinel to the grid — without it the observer is disarmed after the first fetched page")
	// The successor must land in the grid BEFORE the exhausted sentinel
	// is removed, or watchSentinel() finds an empty grid.
	appendIdx := strings.Index(handler, "grid.appendChild(next)")
	removeIdx := strings.Index(handler, "sentinel.remove()")
	require.NotEqual(t, -1, appendIdx)
	require.NotEqual(t, -1, removeIdx)
	assert.Less(t, appendIdx, removeIdx,
		"the successor sentinel must be appended before the old one is removed")
}

// TestGalleryTrimRestoreOrdering pins the trim()/restore() mechanics
// (source-level; behavioral pin is the browser harness at
// ~/dev/imgsite-results-restore/verify.ts):
//
//   - ORDERING: trim slices each successive batch from the TOP of the
//     remaining grid, so every new batch is strictly OLDER than
//     everything already detached, and `detached` must accumulate NEW
//     BATCHES AT THE TAIL — the array then reads in the exact order
//     restore() prepends in. The previous `batch.concat(detached)`
//     built it oldest-batch-first and restore() reattached cards as
//     [B2, B1, rest] — scrambling gallery order after any deep
//     scroll-back (latent only while the sentinel bug kept trim()
//     unreachable; first observed live once paging was repaired).
//   - MODE GATING: restore() must be length-gated ONLY. The mode guard
//     lives in resetPaging at swapGrid's edges (search.js drops the
//     whole detached set when a query takes over the grid AND when the
//     gallery is restored), so whatever is still detached was trimmed
//     from the grid currently attached — results mode and liked sort
//     included. A filterActive gate strands those modes' top-ranked
//     cards: past DOM_CAP they detach and could never be recovered by
//     scrolling back up (the old accepted asymmetry, since closed).
func TestGalleryTrimRestoreOrdering(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	resp := fetchPath(t, ts, "/static/gallery.js")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	js := string(body)

	start := strings.Index(js, "\tfunction trim()")
	require.NotEqual(t, -1, start, "trim not found in served gallery.js")
	rest := js[start:]
	end := strings.Index(rest[len("\tfunction trim()"):], "\n\t}")
	handler := rest[:end+len("\t}")]

	assert.Contains(t, handler, "detached = detached.concat(batch)",
		"trim must append new (older) batches at the tail so restore() prepends newest-first")
	assert.NotContains(t, handler, "batch.concat(detached)",
		"prepending oldest-batch-first scrambles the restored grid order")

	// restore(): length-gated only, never filter-gated.
	rstart := strings.Index(js, "\tfunction restore()")
	require.NotEqual(t, -1, rstart, "restore not found in served gallery.js")
	rrest := js[rstart:]
	rend := strings.Index(rrest[len("\tfunction restore()"):], "\n\t}")
	require.NotEqual(t, -1, rend, "restore body end not found in served gallery.js")
	rhandler := rrest[:rend+len("\n\t}")]

	assert.Contains(t, rhandler, "if (detached.length === 0) return;",
		"restore must stay length-gated (a no-op when nothing is detached)")
	assert.NotContains(t, rhandler, "filterActive",
		"restore must not be filter-gated — resetPaging at swapGrid's edges is the mode guard, so detached cards always belong to the grid currently attached (results and liked modes included)")
}

// TestSearchSwapGridResetPagingBeforeReplace pins the OTHER half of the
// trim/restore mode-agnostic invariant (source-level; behavioral pin is
// the browser harness at ~/dev/imgsite-results-restore/verify.ts):
// search.js's swapGrid must call resetPaging() BEFORE
// grid.replaceChildren(...). That synchronous, back-to-back pair is
// what guarantees everything left in gallery.js's `detached` set was
// trimmed from the grid currently attached — a stale set surviving a
// grid swap is exactly the cross-mode contamination restore() would
// then reintroduce when the user scrolls back up. Deleting the call or
// moving it after the swap must fail here, not just in the browser
// harness.
func TestSearchSwapGridResetPagingBeforeReplace(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	resp := fetchPath(t, ts, "/static/search.js")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	js := string(body)

	start := strings.Index(js, "\tasync function swapGrid(")
	require.NotEqual(t, -1, start, "swapGrid not found in served search.js")
	rest := js[start:]
	end := strings.Index(rest[len("\tasync function swapGrid("):], "\n\t}")
	require.NotEqual(t, -1, end, "swapGrid body end not found in served search.js")
	handler := rest[:end+len("\n\t}")]

	assert.Contains(t, handler, "resetPaging();",
		"swapGrid must drop the detached set on EVERY grid swap (query entered AND gallery restored) — it is the mode guard restore() relies on")
	rIdx := strings.Index(handler, "resetPaging();")
	cIdx := strings.Index(handler, "grid.replaceChildren(")
	require.NotEqual(t, -1, rIdx)
	require.NotEqual(t, -1, cIdx)
	assert.Less(t, rIdx, cIdx,
		"resetPaging must run BEFORE replaceChildren — the pair stays synchronous so no callback can observe a swapped grid with a stale detached set")
}

// TestGalleryMobileCSSPins pins the gallery-layer mobile fixes in the
// SERVED style.css (source-level; behavioral verification is the
// browser harness at ~/dev/imgsite-mobile-fix/verify.ts):
//
//   - grid columns minmax(min(360px, 100%), 1fr): a bare 360px floor
//     overflowed iPhone-SE-class viewports (320px window, 288px
//     content box) and panned the whole gallery sideways (audit #4)
//   - :active pressed states on cards and the pill: touch taps
//     otherwise give zero visual feedback (audit #6)
//   - pill padding ≥48px tall tap target (audit #7)
//   - prompt/time type floor 14px/13px (audit #8)
//   - full-width search row ≤480px (audit #9)
func TestGalleryMobileCSSPins(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	resp := fetchPath(t, ts, "/static/style.css")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	css := string(body)

	assert.Contains(t, css, "minmax(min(360px, 100%), 1fr)",
		"grid floor must collapse to the available width on narrow viewports (mobile audit #4)")
	assert.Contains(t, css, ".card:active",
		"cards need a touch pressed state (mobile audit #6)")
	assert.Contains(t, css, "#new-pill:active",
		"the +N new pill needs a touch pressed state (mobile audit #6)")
	assert.Contains(t, css, "padding: 0.75rem 1.25rem",
		"pill padding must keep the tap target ≥48px tall (mobile audit #7)")
	assert.Contains(t, css, ".card .prompt { margin: 0.5rem 0.75rem 0.25rem; font-size: 0.875rem;",
		"card prompts must sit at the 14px type floor (mobile audit #8)")
	assert.Contains(t, css, "font-size: 0.8125rem", "card timestamps must sit at the 13px floor (mobile audit #8)")
	assert.Contains(t, css, "@media (max-width: 480px)",
		"phone-width search row media query must exist (mobile audit #9)")
	assert.Contains(t, css, "#search-box { width: 100%; }",
		"the search box must go full-width on phones (mobile audit #9)")
}

// insertFiveImages seeds rows with distinct timestamps, newest first
// ordering dddd005 > dddd004 > ... > dddd001, one hidden.
func insertFiveImages(t *testing.T, app *App) {
	t.Helper()
	for i := 5; i >= 1; i-- {
		id := "dddd00" + string(rune('0'+i)) // 7-char base62
		createdAt := time.Date(2026, 9, 24, 0, i, 0, 0, time.UTC).Format(dbTimeFormat)
		insertImage(t, app, id, createdAt, func(img *dbImage) {
			img.OriginalPrompt = "prompt for " + id
			if i == 3 {
				img.Hidden = true
			}
		})
	}
}

func TestGalleryPageRendersCards(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	insertFiveImages(t, app)

	resp := fetchPath(t, ts, "/")
	require.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))
	assert.Equal(t, "no-cache", resp.Header.Get("Cache-Control"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)

	assert.Contains(t, html, `data-page="gallery"`)
	assert.Contains(t, html, `src="/dddd005/t/small"`, "cards use the small thumb")
	assert.Contains(t, html, `href="/dddd004"`)
	assert.NotContains(t, html, "dddd003", "hidden image filtered from the gallery")
	assert.Contains(t, html, "2026-09-24 00:05:00.000 UTC", "server-rendered timestamp fallback (ms-precision fixture)")
	assert.Contains(t, html, `data-ts="2026-09-24T00:05:00Z"`, "RFC3339 hook for JS localization")
	assert.NotContains(t, html, `class="sentinel"`, "no sentinel without a full page")
}

func TestGalleryFragmentKeyset(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	insertFiveImages(t, app)

	fragment := func(t *testing.T, cursor string) string {
		t.Helper()
		path := "/gallery"
		if cursor != "" {
			path += "?after=" + url.QueryEscape(cursor)
		}
		resp := fetchPath(t, ts, path)
		require.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "no-cache", resp.Header.Get("Cache-Control"))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return string(body)
	}

	t.Run("FirstPageIsNewestFirst", func(t *testing.T) {
		html := fragment(t, "")
		assert.Less(t, strings.Index(html, "dddd005"), strings.Index(html, "dddd004"), "newest first")
		assert.Less(t, strings.Index(html, "dddd004"), strings.Index(html, "dddd002"), "keyset order")
		assert.NotContains(t, html, "dddd003", "hidden filtered")
	})

	// Cursor = newest visible row (dddd005 at 00:05): next page must
	// exclude it and the boundary is not duplicated.
	t.Run("AfterBoundaryExcludesCursorRow", func(t *testing.T) {
		html := fragment(t, formatKeysetCursor("2026-09-24 00:05:00", "dddd005"))
		assert.NotContains(t, html, "dddd005", "cursor row never repeated")
		assert.Contains(t, html, "dddd004")
		assert.Contains(t, html, "dddd002")
	})

	t.Run("MiddleCursorSplitsPages", func(t *testing.T) {
		html := fragment(t, formatKeysetCursor("2026-09-24 00:04:00", "dddd004"))
		assert.NotContains(t, html, "dddd005")
		assert.NotContains(t, html, "dddd004")
		assert.Contains(t, html, "dddd002")
	})

	t.Run("MalformedCursorIs400", func(t *testing.T) {
		resp := fetchPath(t, ts, "/gallery?after=garbage")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})
}

func TestGallerySameSecondTiebreak(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	// Same timestamp; id DESC is the tiebreaker: e > m > a ordering.
	insertImage(t, app, "tttt001", "2026-09-24 06:00:00", func(img *dbImage) { img.OriginalPrompt = "oldest" })
	insertImage(t, app, "tttt002", "2026-09-24 06:00:00", func(img *dbImage) { img.OriginalPrompt = "middle" })
	insertImage(t, app, "tttt003", "2026-09-24 06:00:00", func(img *dbImage) { img.OriginalPrompt = "newest" })

	resp := fetchPath(t, ts, "/gallery?after="+url.QueryEscape(formatKeysetCursor("2026-09-24 06:00:00", "tttt003")))
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	html := string(body)
	assert.NotContains(t, html, "tttt003", "cursor row excluded via id tiebreak")
	assert.Contains(t, html, "tttt002")
	assert.Contains(t, html, "tttt001")
	assert.Less(t, strings.Index(html, "tttt002"), strings.Index(html, "tttt001"))
}

func TestAdminReloadBadKey(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	req, err := http.NewRequest("POST", ts.URL+"/admin/reload", nil)
	require.NoError(t, err)
	req.Header.Set("X-API-Key", "wrong")
	resp := doReq(t, ts, req)

	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestAdminReloadInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("[site]\ntitle = \"no key\"\n"), 0644))

	cfg := testConfig() // current config is valid; the file on disk is not
	app := newTestApp(t, cfg)
	app.configPath = cfgPath
	before := app.getConfig()

	resp := app.doReload()

	assert.Equal(t, "error", resp.Status)
	assert.NotEmpty(t, resp.Message)
	assert.Equal(t, before, app.getConfig(), "failed reload leaves running config untouched")
}

// TestThumbWidthReloadStillServes pins the M3 review fix: thumbnail
// widths are reloadable, but derivative files are keyed by
// generation-time width. After a width reload the pre-existing ready
// row must still serve its OLD-width file (glob fallback), while a new
// row generates at the NEW widths.
func TestThumbWidthReloadStillServes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	writeCfg := func(smallWidth, displayWidth int) {
		t.Helper()
		require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf(`
[auth]
api_key = "%s"

[thumbnails]
small_width = %d
display_width = %d
`, testAPIKey, smallWidth, displayWidth)), 0644))
	}

	writeCfg(480, 1280)
	cfg, err := loadConfig(cfgPath)
	require.NoError(t, err)
	app := newTestApp(t, cfg)
	app.configPath = cfgPath
	ts := newTestServer(t, app)

	// Ready row generated at the original widths (640x400 input ->
	// 480x300 small derivative).
	insertImageWithFile(t, app, "aaaa00d", smallPNG(t, 640, 400))
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "aaaa00d"))

	writeCfg(360, 1024)
	resp := app.doReload()
	require.Equal(t, "ok", resp.Status)
	reloaded := app.getConfig()
	require.Equal(t, 360, reloaded.Thumbnails.SmallWidth, "widths are reloadable")

	// Before the fix this 404'd forever: no -360.jpg exists for the old
	// row and the startup re-scan only handles pending rows. Now the
	// fallback serves the stale-width file with immutable caching.
	small := fetchPath(t, ts, "/aaaa00d/t/small")
	require.Equal(t, 200, small.StatusCode)
	assert.Equal(t, "public, max-age=31536000, immutable", small.Header.Get("Cache-Control"))
	body, err := io.ReadAll(small.Body)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(body, []byte{0xFF, 0xD8}), "served bytes are a real JPEG")
	w, h := mustDecodeDims(t, body)
	assert.Equal(t, 480, w, "serves the generation-time width file")
	assert.Equal(t, 300, h)

	// A new row generates at the reloaded widths and serves those.
	newHash := insertImageWithFile(t, app, "bbbb00e", smallPNG(t, 640, 400))
	require.NoError(t, processThumbJob(app.db, app.store, reloaded, "bbbb00e"))
	for _, width := range []int{360, 1024} {
		_, err := os.Stat(app.store.ThumbPath(newHash, width))
		require.NoError(t, err, "new row derivative at reloaded width %d", width)
	}
	small2 := fetchPath(t, ts, "/bbbb00e/t/small")
	require.Equal(t, 200, small2.StatusCode)
	body2, err := io.ReadAll(small2.Body)
	require.NoError(t, err)
	w2, h2 := mustDecodeDims(t, body2)
	assert.Equal(t, 360, w2, "new row serves the reloaded small width")
	assert.Equal(t, 225, h2, "640x400 -> 360x225 at the new width")
}

// TestThumbWidthChangeWarning pins the single-WARN helper used by
// doReload when widths change across a reload.
func TestThumbWidthChangeWarning(t *testing.T) {
	smallChange := testConfig()
	smallChange.Thumbnails.SmallWidth = 360

	displayChange := testConfig()
	displayChange.Thumbnails.DisplayWidth = 1024

	tests := []struct {
		name   string
		oldCfg Config
		newCfg Config
		want   string
	}{
		{"UnchangedIsEmpty", testConfig(), testConfig(), ""},
		{"SmallWidthChanged", testConfig(), smallChange, "small_width 480 -> 360"},
		{"DisplayWidthChanged", testConfig(), displayChange, "display_width 1280 -> 1024"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := thumbWidthChangeWarning(tt.oldCfg, tt.newCfg)
			if tt.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tt.want)
			assert.Contains(t, got, "existing entries keep their generated sizes")
		})
	}
}

// ---------------------------------------------------------------------------
// Milestone 7: favicon + soft delete
// ---------------------------------------------------------------------------

func TestFaviconRoute(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	resp := fetchPath(t, ts, "/favicon.ico")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "image/svg+xml", resp.Header.Get("Content-Type"))
	assert.Equal(t, "public, max-age=86400", resp.Header.Get("Cache-Control"), "short cache: the glyph is code")
	assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(body, []byte("<svg")), "serves an inline SVG")
	assert.Contains(t, string(body), "</svg>")

	// Every full page template links the icon through the shared
	// head-extras partial (gallery, search, and the details page).
	insertImage(t, app, "favc001", "2026-09-24 03:12:00")
	for name, path := range map[string]string{
		"gallery": "/",
		"search":  "/search?q=x",
		"image":   "/favc001",
	} {
		_, page := getPage(t, ts.URL, path)
		assert.Contains(t, page, `<link rel="icon" href="/favicon.ico" type="image/svg+xml">`, name)
	}
}

// doDelete issues DELETE /api/images/<id> with the given API key ("" =
// no header).
func doDelete(t *testing.T, ts *httptest.Server, key, id string) *http.Response {
	t.Helper()
	req, err := http.NewRequest("DELETE", ts.URL+"/api/images/"+id, nil)
	require.NoError(t, err)
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	return doReq(t, ts, req)
}

func TestDeleteImageHandlerMatrix(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	ur := uploadOne(t, ts)

	t.Run("MissingKeyIs401", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, doDelete(t, ts, "", ur.ID).StatusCode)
	})
	t.Run("WrongKeyIs401", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, doDelete(t, ts, "wrong-key", ur.ID).StatusCode)
	})
	t.Run("UnknownIDIs404", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, doDelete(t, ts, testAPIKey, "zzzzzzz").StatusCode)
	})
	t.Run("InvalidIDIs404", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, doDelete(t, ts, testAPIKey, "short").StatusCode)
	})

	t.Run("FirstDeleteIs200Hidden", func(t *testing.T) {
		resp := doDelete(t, ts, testAPIKey, ur.ID)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var body struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		assert.Equal(t, ur.ID, body.ID)
		assert.Equal(t, "hidden", body.Status)

		img, err := dbGetImageByID(app.db, ur.ID)
		require.NoError(t, err)
		assert.True(t, img.Hidden, "row is hidden=1 after the delete")
	})
	t.Run("SecondDeleteIs410", func(t *testing.T) {
		// Documented idempotency contract: a repeat delete does not
		// succeed again — the row is already gone from public view.
		assert.Equal(t, http.StatusGone, doDelete(t, ts, testAPIKey, ur.ID).StatusCode)
	})
	t.Run("FilesStayOnDisk", func(t *testing.T) {
		// Soft delete only: content-addressed storage is shared by
		// dedupe, so the bytes are never removed.
		img, err := dbGetImageByID(app.db, ur.ID)
		require.NoError(t, err)
		_, err = os.Stat(app.store.OriginalPath(img.SHA256))
		assert.NoError(t, err, "original file still on disk after soft delete")
	})
}

func TestDeleteDBErrorReturns500(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	ur := uploadOne(t, ts)

	orig := dbHideImageFn
	dbHideImageFn = func(db *sqlx.DB, id string) (bool, error) {
		return false, fmt.Errorf("injected hide failure")
	}
	t.Cleanup(func() { dbHideImageFn = orig })

	assert.Equal(t, http.StatusInternalServerError, doDelete(t, ts, testAPIKey, ur.ID).StatusCode)
}

// TestDeletePublishesImageHiddenAfterCommit pins the milestone-4/7
// ordering rule: the SSE event fires only after the hidden=1 UPDATE
// committed, so by the time a subscriber sees it, the row is already
// hidden to any re-query.
func TestDeletePublishesImageHiddenAfterCommit(t *testing.T) {
	app := newTestApp(t, testConfig())
	app.setEventHub(newSSEHub())
	ts := newTestServer(t, app)

	frames, _, _ := openEvents(t, ts, nil, "")
	nextSSEFrame(t, frames) // retry hint

	ur := uploadOne(t, ts)
	// The upload publishes image-new first; consume it so the next
	// frame assertion really targets the delete's event.
	up := nextSSEEvent(t, frames)
	require.Equal(t, eventImageNew, up.name)

	resp := doDelete(t, ts, testAPIKey, ur.ID)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	f := nextSSEEvent(t, frames)
	require.Equal(t, eventImageHidden, f.name)
	var p imageHiddenEvent
	require.NoError(t, json.Unmarshal([]byte(f.data), &p))
	assert.Equal(t, ur.ID, p.ID)

	img, err := dbGetImageByID(app.db, ur.ID)
	require.NoError(t, err)
	assert.True(t, img.Hidden, "row already hidden when the event is observable")

	// A repeat delete must not re-publish (the guarded UPDATE lost).
	assert.Equal(t, http.StatusGone, doDelete(t, ts, testAPIKey, ur.ID).StatusCode)
	drainSSEFrames(t, frames)
	// Heartbeat comments may interleave (wire-direct; see
	// nextSSEEvent) — only a second NAMED event would be a bug.
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case f := <-frames:
			if f.name != "" {
				t.Fatalf("no second image-hidden event may arrive, got %+v", f)
			}
		case <-deadline:
			return
		}
	}
}

// TestDeletedImageExcludedEverywhere drives the full soft-delete
// surface through the endpoint: every public read of the row is either
// excluded (gallery, fragment, search) or 410 (page, orig, thumb,
// neighbors).
func TestDeletedImageExcludedEverywhere(t *testing.T) {
	app := newTestApp(t, testConfig())
	app.setEventHub(newSSEHub())
	ts := newTestServer(t, app)

	meta := `{"original_prompt":"needle pending deletion"}`
	resp := doUpload(t, ts, testAPIKey, uploadParts{hasFile: true, filename: "del.webp", data: pngBytes("del"), meta: meta})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	ur := decodeUploadResponse(t, resp)

	// Sanity: visible before the delete.
	status, gallery := getPage(t, ts.URL, "/")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, gallery, ur.ID)
	status, search := getPage(t, ts.URL, "/search?q=needle")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, search, ur.ID)

	require.Equal(t, http.StatusOK, doDelete(t, ts, testAPIKey, ur.ID).StatusCode)

	t.Run("PageIs410", func(t *testing.T) {
		status, _ := getPage(t, ts.URL, "/"+ur.ID)
		assert.Equal(t, http.StatusGone, status)
	})
	t.Run("OrigIs410", func(t *testing.T) {
		req, err := http.NewRequest("GET", ts.URL+"/"+ur.ID+"/orig/"+ur.Filename, nil)
		require.NoError(t, err)
		assert.Equal(t, http.StatusGone, doReq(t, ts, req).StatusCode)
	})
	t.Run("ThumbIs410", func(t *testing.T) {
		assert.Equal(t, http.StatusGone, fetchPath(t, ts, "/"+ur.ID+"/t/small").StatusCode)
	})
	t.Run("NeighborsIs410", func(t *testing.T) {
		assert.Equal(t, http.StatusGone, fetchPath(t, ts, "/api/images/"+ur.ID+"/neighbors").StatusCode)
	})
	t.Run("GalleryExcludes", func(t *testing.T) {
		status, body := getPage(t, ts.URL, "/")
		require.Equal(t, http.StatusOK, status)
		assert.NotContains(t, body, ur.ID)
	})
	t.Run("GalleryFragmentExcludes", func(t *testing.T) {
		status, body := getPage(t, ts.URL, "/gallery")
		require.Equal(t, http.StatusOK, status)
		assert.NotContains(t, body, ur.ID)
	})
	t.Run("SearchExcludes", func(t *testing.T) {
		// The FTS row keeps its tokens (no prompt columns touched), so
		// this exercises the hidden=0 join-back filtering for real.
		status, body := getPage(t, ts.URL, "/search?q=needle")
		require.Equal(t, http.StatusOK, status)
		assert.NotContains(t, body, ur.ID)
		assert.Contains(t, body, "no results for needle", "empty state after the only hit vanished")
	})
}

func TestAdminReextractHealsGGUFRows(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	// A row in the exact state the production bug left behind: the GGUF
	// workflow parsed at upload, but the loader exact-match dropped the
	// unet/clip while VAE (core class) and provenance survived.
	insertImageWithFile(t, app, "gguf0001", pngBytes("gguf"),
		func(img *dbImage) {
			img.WorkflowJSON = ggufGraph()
			// Deliberately WRONG stored prompt: the re-extract must heal
			// it from the note node AND keep FTS in sync through the
			// images_fts_au trigger dance (first prompt UPDATE in the
			// codebase — pinned here).
			img.OriginalPrompt = "wrong prompt stored"
			img.JobID = ptrStr("gguf0001")
			network, channel, nick := "libera", "#dave", "knivey"
			img.Network, img.Channel, img.Nick = &network, &channel, &nick
			img.WorkflowName = ptrStr("qwenHD")
			img.ModelVae = ptrStr("qwen_image_vae.safetensors")
			img.MetaSource = "upload+exif"
			// A stored verdict (e.g. an admin -safety mark) must survive
			// re-extraction: the gguf note carries no safety field, so
			// there is nothing to backfill and nothing may reset it.
			img.Safety = safetyUnsafe
		},
		func(img *dbImage) { img.CreatedAt = "2026-09-24 16:10:00" },
	)
	// A row whose stored workflow_json no longer parses must be skipped
	// with its stored metadata intact.
	insertImageWithFile(t, app, "broken01", pngBytes("broken"),
		func(img *dbImage) {
			img.WorkflowJSON = "{not json"
			img.OriginalPrompt = "keep me"
		},
	)

	// Auth required.
	resp, err := http.Post(ts.URL+"/admin/reextract", "application/json", nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/reextract", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Considered int `json:"considered"`
		Updated    int `json:"updated"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	assert.Equal(t, 2, out.Considered)
	assert.Equal(t, 1, out.Updated, "unparseable row is skipped, not counted")

	healed, err := dbGetImageByID(app.db, "gguf0001")
	require.NoError(t, err)
	assert.Equal(t, "qwen-image-2512-Q8_0.gguf", ptrValue(healed.ModelUnet),
		"re-extract must heal the GGUF unet — the production bug")
	assert.Equal(t, "Qwen2.5-VL-7B-Instruct-UD-Q8_K_XL.gguf", ptrValue(healed.ModelClip))
	assert.Equal(t, "qwen_image_vae.safetensors", ptrValue(healed.ModelVae))
	assert.Equal(t, "libera", ptrValue(healed.Network), "provenance round-trips")
	assert.Equal(t, "#dave", ptrValue(healed.Channel))
	assert.Equal(t, "knivey", ptrValue(healed.Nick))
	assert.Equal(t, "qwenHD", ptrValue(healed.WorkflowName))
	assert.Equal(t, "a shrew on main street", healed.OriginalPrompt, "note-node prompt preserved")
	assert.Equal(t, safetyUnsafe, healed.Safety, "stored verdict preserved by re-extract")
	require.NotNil(t, healed.Width)
	assert.Equal(t, 1920, *healed.Width)
	assert.False(t, healed.Hidden, "visibility untouched")

	skipped, err := dbGetImageByID(app.db, "broken01")
	require.NoError(t, err)
	assert.Equal(t, "keep me", skipped.OriginalPrompt, "unparseable row keeps stored metadata")

	// FTS stayed in sync through the prompt rewrite: the healed prompt
	// matches, the stale one doesn't.
	sresp, err := http.Get(ts.URL + "/search-fragment?q=shrew")
	require.NoError(t, err)
	sbody, err := io.ReadAll(sresp.Body)
	sresp.Body.Close()
	require.NoError(t, err)
	assert.Contains(t, string(sbody), "gguf0001", "healed prompt must be searchable")
	sresp, err = http.Get(ts.URL + "/search-fragment?q=wrong")
	require.NoError(t, err)
	sbody, err = io.ReadAll(sresp.Body)
	sresp.Body.Close()
	require.NoError(t, err)
	assert.NotContains(t, string(sbody), "gguf0001", "stale pre-heal tokens must be gone from the index")
}

func ptrStr(s string) *string { return &s }

// TestRequestLogResolvesClientIP pins the access log's client_ip: the
// SAME resolver the SSE cap and like limiter key on (XFF first value,
// else RemoteAddr host), so the log line can never disagree with what
// the limiters actually keyed on. remote_addr stays the raw TCP peer —
// behind Caddy that's the proxy host, and the pair together is the
// honest picture (who connected to us vs who the deployment says the
// client is).
func TestRequestLogResolvesClientIP(t *testing.T) {
	var buf bytes.Buffer
	old := logger
	logger = logxi.NewLogger(logxi.NewConcurrentWriter(&buf), "imgsite")
	logger.SetLevel(logxi.LevelAll)
	t.Cleanup(func() { logger = old })

	handler := requestLogMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.RemoteAddr = "192.0.2.10:5555"
	req.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTeapot, rec.Code, "wrapper passes the response through")
	assert.Contains(t, buf.String(), `"client_ip":"203.0.113.7"`, "first XFF value wins")
	assert.Contains(t, buf.String(), `"remote_addr":"192.0.2.10:5555"`, "raw peer is preserved")

	// No XFF: client_ip falls back to the RemoteAddr host part.
	req2 := httptest.NewRequest(http.MethodGet, "/x", nil)
	req2.RemoteAddr = "198.51.100.4:9999"
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	assert.Contains(t, buf.String(), `"client_ip":"198.51.100.4"`, "no XFF falls back to the peer host")
}

func TestSafeSiteConfigAllowsNetwork(t *testing.T) {
	ss := &SafeSiteConfig{AllowedNetworks: []string{"libera"}}

	tests := []struct {
		name    string
		network string
		want    bool
	}{
		{"ExactLower", "libera", true},
		{"MixedCase", "Libera", true},
		{"UpperCase", "LIBERA", true},
		{"EmptyNetwork", "", false},
		{"DifferentNetwork", "efnet", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ss.allowsNetwork(tt.network))
		})
	}

	t.Run("ConfiguredSideIsCaseInsensitiveToo", func(t *testing.T) {
		mixed := &SafeSiteConfig{AllowedNetworks: []string{"Libera", "EFnet"}}
		assert.True(t, mixed.allowsNetwork("libera"))
		assert.True(t, mixed.allowsNetwork("efnet"))
		assert.False(t, mixed.allowsNetwork("rizon"))
	})

	t.Run("NilReceiverAllowsNothing", func(t *testing.T) {
		var nilSS *SafeSiteConfig
		assert.False(t, nilSS.allowsNetwork("libera"))
	})
}

func TestResolveSite(t *testing.T) {
	safeCfg := testConfig()
	safeCfg.SafeSite = &SafeSiteConfig{
		Hosts:           []string{"safe.example.com"},
		BaseURL:         "https://safe.example.com",
		AllowedNetworks: []string{"libera"},
	}
	app := newTestApp(t, safeCfg)

	tests := []struct {
		name     string
		host     string
		wantSafe bool
	}{
		{"ExactHost", "safe.example.com", true},
		{"UpperCaseHost", "SAFE.EXAMPLE.COM", true},
		{"MixedCaseHostWithPort", "Safe.Example.com:443", true},
		{"NonStandardPort", "safe.example.com:8443", true},
		{"UnknownHostFallsBackToDefault", "img.example.com", false},
		{"SuffixIsNotAMatch", "notsafe.example.com", false},
		{"EmptyHost", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.Host = tt.host

			sc := app.resolveSite(req)

			assert.Equal(t, tt.wantSafe, sc.Safe)
		})
	}

	t.Run("NoSafeSiteConfigIsAlwaysDefault", func(t *testing.T) {
		plain := newTestApp(t, testConfig())
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "safe.example.com"

		assert.False(t, plain.resolveSite(req).Safe)
	})

	t.Run("ConfiguredHostsAreCaseInsensitive", func(t *testing.T) {
		mixedCfg := testConfig()
		mixedCfg.SafeSite = &SafeSiteConfig{
			Hosts:           []string{"SAFE.Example.Com"},
			BaseURL:         "https://safe.example.com",
			AllowedNetworks: []string{"libera"},
		}
		mixed := newTestApp(t, mixedCfg)
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "safe.example.com"

		assert.True(t, mixed.resolveSite(req).Safe)
	})

	t.Run("ConfigSwapReadPerRequest", func(t *testing.T) {
		// The safe-site config is hot-reloadable, so resolveSite must
		// read it from the App's current config every call, never
		// cache it — mirroring how handlers read getConfig() today.
		swappable := newTestApp(t, testConfig())
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "safe.example.com"
		require.False(t, swappable.resolveSite(req).Safe, "no safe site configured yet")

		reloaded := testConfig()
		reloaded.SafeSite = safeCfg.SafeSite
		swappable.setConfig(reloaded)

		assert.True(t, swappable.resolveSite(req).Safe, "reload takes effect on the next request")
	})
}

func TestSiteVisibilityFilter(t *testing.T) {
	t.Run("DefaultSiteGetsNoFilter", func(t *testing.T) {
		frag, args := siteVisibilityFilter(siteCtx{})

		assert.Equal(t, "", frag)
		assert.Nil(t, args)
	})

	t.Run("OneNetwork", func(t *testing.T) {
		frag, args := siteVisibilityFilter(siteCtx{Safe: true, networks: []string{"libera"}})

		assert.Equal(t, " AND (LOWER(i.network) IN (?) OR (i.safety = 'safe' AND NOT i.edited))", frag)
		assert.Equal(t, []any{"libera"}, args)
	})

	t.Run("TwoNetworks", func(t *testing.T) {
		frag, args := siteVisibilityFilter(siteCtx{Safe: true, networks: []string{"efnet", "libera"}})

		assert.Equal(t, " AND (LOWER(i.network) IN (?, ?) OR (i.safety = 'safe' AND NOT i.edited))", frag)
		assert.Equal(t, []any{"efnet", "libera"}, args)
	})

	t.Run("ResolvedSafeSiteComposes", func(t *testing.T) {
		safeCfg := testConfig()
		safeCfg.SafeSite = &SafeSiteConfig{
			Hosts:           []string{"safe.example.com"},
			BaseURL:         "https://safe.example.com",
			AllowedNetworks: []string{"Libera"},
		}
		app := newTestApp(t, safeCfg)
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "safe.example.com"

		frag, args := siteVisibilityFilter(app.resolveSite(req))

		assert.Equal(t, " AND (LOWER(i.network) IN (?) OR (i.safety = 'safe' AND NOT i.edited))", frag)
		assert.Equal(t, []any{"libera"}, args, "args are lowercased regardless of config casing")
	})

	t.Run("ResolvedDefaultSiteComposes", func(t *testing.T) {
		safeCfg := testConfig()
		safeCfg.SafeSite = &SafeSiteConfig{
			Hosts:           []string{"safe.example.com"},
			BaseURL:         "https://safe.example.com",
			AllowedNetworks: []string{"libera"},
		}
		app := newTestApp(t, safeCfg)
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "img.example.com"

		frag, args := siteVisibilityFilter(app.resolveSite(req))

		assert.Equal(t, "", frag)
		assert.Nil(t, args)
	})
}

// ---------------------------------------------------------------------------
// Safe-site asset gating + og bases (task 4)
// ---------------------------------------------------------------------------

// TestAssetRoutesSiteMatrix pins the per-site gate on the id-keyed
// asset routes (thumb sizes, original file): an id invisible on the
// safe site 404s on the safe host exactly like an unknown id — no
// existence hint — while the same paths serve normally on the default
// host. Rows cover BOTH branches of the visibility rule: ORIGIN
// (libera allowed / efnet disallowed / NULL default-denied) and
// VERDICT (safety='safe' outranking a disallowed origin; an explicit
// 'unsafe' denied exactly like 'unknown'), plus the edited guard on
// the verdict arm (edsafe1: 'safe' verdict + edited never crosses).
// The details page's
// download anchor targets the orig URL (the download attribute is
// client-side only — there is no separate download route), so the
// orig assertions cover the download target too.
func TestAssetRoutesSiteMatrix(t *testing.T) {
	app := newTestApp(t, safeSiteTestConfig())
	ts := newTestServer(t, app)
	cfg := testConfig()

	// Real files + ready thumbs on every row, so a 200 is attributable
	// to visibility alone, never to a missing derivative.
	insertImageWithFile(t, app, "efnet01", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Network = ptrStr("efnet") // disallowed origin, unknown verdict: invisible on safe
	})
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "efnet01"))
	insertImageWithFile(t, app, "nullnet", loadFixture(t, "plain.webp")) // NULL network: default-denied on safe
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "nullnet"))
	insertImageWithFile(t, app, "libera1", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Network = ptrStr("libera") // allowed origin: visible on safe
	})
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "libera1"))
	insertImageWithFile(t, app, "efsafe1", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Network = ptrStr("efnet") // disallowed origin, safe VERDICT: the verdict branch must outrank the origin
		img.Safety = safetySafe
	})
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "efsafe1"))
	insertImageWithFile(t, app, "edsafe1", loadFixture(t, "plain.webp"), func(img *dbImage) {
		// The edited guard on the VERDICT branch: same shape as efsafe1
		// (disallowed origin, 'safe' verdict) plus edited=true — the
		// text-only vet never saw this edit's input image, so the
		// verdict must NOT carry it to the safe site.
		img.Network = ptrStr("efnet")
		img.Safety = safetySafe
		img.Edited = true
	})
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "edsafe1"))
	insertImageWithFile(t, app, "efunsaf", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Network = ptrStr("efnet") // disallowed origin, unsafe VERDICT: denied exactly like unknown
		img.Safety = safetyUnsafe
	})
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "efunsaf"))

	assetPaths := func(id string) []string {
		return []string{
			"/" + id + "/t/small",
			"/" + id + "/t/display",
			"/" + id + "/orig/" + id + ".webp",
		}
	}

	t.Run("InvisibleIDsAre404OnSafeHost", func(t *testing.T) {
		for _, id := range []string{"efnet01", "nullnet"} {
			for _, path := range assetPaths(id) {
				status, _ := getPageHost(t, ts, "safe.example.com", path)
				assert.Equal(t, http.StatusNotFound, status, "%s %s", id, path)
			}
		}
	})
	t.Run("InvisibleIDsServeOnDefaultHost", func(t *testing.T) {
		for _, id := range []string{"efnet01", "nullnet"} {
			for _, path := range assetPaths(id) {
				status, _ := getPage(t, ts.URL, path)
				assert.Equal(t, http.StatusOK, status, "%s %s", id, path)
			}
		}
	})
	t.Run("VisibleIDServesOnSafeHost", func(t *testing.T) {
		for _, path := range assetPaths("libera1") {
			status, _ := getPageHost(t, ts, "safe.example.com", path)
			assert.Equal(t, http.StatusOK, status, path)
		}
	})
	t.Run("VerdictSafeServesOnSafeHost", func(t *testing.T) {
		// The safety branch of the visibility rule on the ASSET routes:
		// safety='safe' outranks a disallowed origin (efnet here), so
		// the verdict row serves on the safe host exactly like an
		// allowed-origin row does.
		for _, path := range assetPaths("efsafe1") {
			status, _ := getPageHost(t, ts, "safe.example.com", path)
			assert.Equal(t, http.StatusOK, status, path)
		}
	})
	t.Run("EditedSafeVerdictIs404OnSafeHostServesOnDefault", func(t *testing.T) {
		// The edited guard: identical to efsafe1 except edited=true.
		// The 'safe' verdict is void for safe-site visibility (the
		// text-only vet cannot see an edit's input image), so the row
		// 404s on the safe host while the default host is unchanged.
		for _, path := range assetPaths("edsafe1") {
			status, _ := getPageHost(t, ts, "safe.example.com", path)
			assert.Equal(t, http.StatusNotFound, status, path)
			status, _ = getPage(t, ts.URL, path)
			assert.Equal(t, http.StatusOK, status, path)
		}
	})
	t.Run("VerdictUnsafeIs404OnSafeHostServesOnDefault", func(t *testing.T) {
		// An explicit 'unsafe' verdict on a disallowed origin is denied
		// exactly like 'unknown' (efnet01 above) — default-deny covers
		// both non-affirmative verdicts — while the default host is
		// unchanged.
		for _, path := range assetPaths("efunsaf") {
			status, _ := getPageHost(t, ts, "safe.example.com", path)
			assert.Equal(t, http.StatusNotFound, status, path)
			status, _ = getPage(t, ts.URL, path)
			assert.Equal(t, http.StatusOK, status, path)
		}
	})
}

// TestAssetRoutesHiddenVsInvisibleStatuses pins, at ROUTE level, that
// the asset routes' two refusal statuses stay distinct and in the
// right order under a safe-site config: a hidden row answers 410 on
// BOTH hosts (the hidden check runs before the site check — a
// soft-deleted URL was already pasted into IRC and must say gone, not
// silently 404), while a merely-invisible row answers 404 on the safe
// host (no existence hint — and never 410, which is the hidden-only
// admission) and serves normally on the default host. The site matrix
// above covers the invisible statuses; TestDeletedImageExcludedEverywhere
// covers hidden 410s only under a NO-safe-site config. This test is
// the discriminating 2x2: the hidden row is deliberately on a
// disallowed network too, so a site-check-first (or hidden-check-
// dropped) bug turns its safe-host 410 into a 404 and fails here.
func TestAssetRoutesHiddenVsInvisibleStatuses(t *testing.T) {
	app := newTestApp(t, safeSiteTestConfig())
	ts := newTestServer(t, app)
	cfg := testConfig()

	// Real files + ready thumbs on both rows so any non-refusal status
	// is attributable to visibility alone.
	insertImageWithFile(t, app, "hidef01", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Hidden = true
		img.Network = ptrStr("efnet") // hidden AND disallowed: 410 must come from the hidden check alone
	})
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "hidef01"))
	insertImageWithFile(t, app, "invef01", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Network = ptrStr("efnet") // invisible on the safe host, served on the default host
	})
	require.NoError(t, processThumbJob(app.db, app.store, cfg, "invef01"))

	assetPaths := func(id string) []string {
		return []string{
			"/" + id + "/t/small",
			"/" + id + "/t/display",
			"/" + id + "/orig/" + id + ".webp",
		}
	}

	t.Run("HiddenIs410OnBothHosts", func(t *testing.T) {
		for _, path := range assetPaths("hidef01") {
			status, _ := getPage(t, ts.URL, path)
			assert.Equal(t, http.StatusGone, status, "default host %s", path)
			status, _ = getPageHost(t, ts, "safe.example.com", path)
			assert.Equal(t, http.StatusGone, status, "safe host %s (hidden fires first despite the disallowed origin)", path)
		}
	})
	t.Run("InvisibleIs404Not410OnSafeHost", func(t *testing.T) {
		for _, path := range assetPaths("invef01") {
			status, _ := getPageHost(t, ts, "safe.example.com", path)
			assert.Equal(t, http.StatusNotFound, status, "safe host %s: no existence hint, and 410 stays reserved for hidden rows", path)
		}
	})
	t.Run("InvisibleServesOnDefaultHost", func(t *testing.T) {
		for _, path := range assetPaths("invef01") {
			status, _ := getPage(t, ts.URL, path)
			assert.Equal(t, http.StatusOK, status, "default host %s", path)
		}
	})
}

// TestDetailsPageOGBaseSiteMatrix pins the per-site og bases: on the
// safe host, og:image/og:url (and the copy-link absolute URL) are
// built from the safe site's base_url; on the default host they keep
// using server.base_url. og:image still points at the DISPLAY thumb
// path for ready rows (only the base changes) and keeps its orig-URL
// fallback shape for pending rows.
func TestDetailsPageOGBaseSiteMatrix(t *testing.T) {
	cfg := safeSiteTestConfig()
	cfg.Server.BaseURL = "https://img.example.com"
	app := newTestApp(t, cfg)
	ts := newTestServer(t, app)
	thumbCfg := testConfig()

	insertImageWithFile(t, app, "libe001", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Network = ptrStr("libera")
	})
	require.NoError(t, processThumbJob(app.db, app.store, thumbCfg, "libe001")) // ready: og:image = /t/display
	insertImageWithFile(t, app, "libe002", loadFixture(t, "plain.webp"), func(img *dbImage) {
		img.Network = ptrStr("libera")
	}) // stays pending: og:image falls back to the orig URL

	t.Run("SafeHostUsesSafeBaseURL", func(t *testing.T) {
		_, body := getPageHost(t, ts, "safe.example.com", "/libe001")
		assert.Contains(t, body, `<meta property="og:image" content="https://safe.example.com/libe001/t/display">`,
			"og:image keeps the display-thumb path; only the base swaps to the safe site's")
		assert.Contains(t, body, `<meta property="og:url" content="https://safe.example.com/libe001">`)
		assert.Contains(t, body, `data-copy="https://safe.example.com/libe001/orig/libe001.webp"`,
			"copy-link absolute URL agrees on the safe host too")
		assert.NotContains(t, body, "https://img.example.com", "the default site's base never leaks onto the safe page")
	})
	t.Run("SafeHostPendingThumbKeepsFallbackShape", func(t *testing.T) {
		_, body := getPageHost(t, ts, "safe.example.com", "/libe002")
		assert.Contains(t, body, `<meta property="og:image" content="https://safe.example.com/libe002/orig/libe002.webp">`,
			"pending thumb: the fallback URL keeps its path, base still the safe site's")
	})
	t.Run("DefaultHostUsesServerBaseURL", func(t *testing.T) {
		_, body := getPage(t, ts.URL, "/libe001")
		assert.Contains(t, body, `<meta property="og:image" content="https://img.example.com/libe001/t/display">`)
		assert.Contains(t, body, `<meta property="og:url" content="https://img.example.com/libe001">`)
		assert.NotContains(t, body, "safe.example.com", "the safe base never leaks onto the default page")
	})
}

// jsFuncBody extracts one tab-indented function's source from a
// served module (source-pin tests use it to scope Contains assertions
// to a function). end is relative to the text AFTER the signature, so
// it must be re-based by the signature length before slicing rest —
// skipping that re-base silently truncates the tail of the body
// (assertions on mid-body lines still pass, which is exactly why the
// bug is worth killing at the source).
func jsFuncBody(t *testing.T, js, signature string) string {
	t.Helper()
	start := strings.Index(js, signature)
	require.NotEqual(t, -1, start, signature+" not found in served module")
	rest := js[start:]
	end := strings.Index(rest[len(signature):], "\n\t}")
	require.NotEqual(t, -1, end, signature+" body end not found in served module")
	return rest[:len(signature)+end+len("\n\t}")]
}

// TestImageJSCarriesLikedSortContext pins the client half of the
// top-rated navigation context (source-level, like the other JS pins
// — the behavioral harness is a browser): image.js must derive the
// SAME strict sort=liked vocabulary the server uses (from the page
// URL, never a referrer) and append it to every client-built details
// URL — the live-revealed chevron's href and the JS-rebuilt reaction
// chips' formActions. Without it, the SSE chevron reveal or any chip
// rebuild would be the one click that silently drops the back link's
// top-rated context.
func TestImageJSCarriesLikedSortContext(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)

	resp := fetchPath(t, ts, "/static/image.js")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	js := string(body)

	// The context is derived from the page URL exactly the way the
	// server derives it (strict "liked" — see gallerySortLiked).
	assert.Contains(t, js, `get("sort") === "liked" ? "?sort=liked" : ""`,
		"sortQS must mirror the server's strict sort=liked vocabulary")

	// revealPrev builds the live chevron's href client-side.
	assert.Contains(t, jsFuncBody(t, js, "\tfunction revealPrev("), `a.href = "/" + id + sortQS`,
		"the live-revealed chevron must propagate the sort context")

	// renderReactionRow rebuilds chips client-side with formActions of
	// their own (the fetch-failure fallback POSTs through them).
	assert.Contains(t, jsFuncBody(t, js, "\tfunction renderReactionRow("), `+ encodeURIComponent(emoji) + sortQS`,
		"JS-rebuilt reaction chips must propagate the sort context")
}

// TestLatestEmptyPageLiveWiring pins the empty /latest page's client
// half (source-level, like the other JS pins — the behavioral harness
// is a browser): app.js boots a minimal SSE connect on
// body[data-page="latest-empty"] whose image-new and reset handlers
// reload the page — the first generation swaps the empty state into
// the populated page, seeded from the page's embedded cursor so the
// render→subscribe gap is bridged exactly like every other live page.
func TestLatestEmptyPageLiveWiring(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	resp := fetchPath(t, ts, "/static/app.js")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	js := string(body)

	assert.Contains(t, js, `page === "latest-empty"`,
		"app.js must boot the empty-latest page branch")
	assert.Contains(t, js, `"image-new": () => location.reload()`,
		"the first arrival reloads the page into the populated state")
	assert.Contains(t, js, `{ since: document.body.dataset.lastEvent }`,
		"the embedded cursor seeds the first connect (render→subscribe gap)")
}

// TestImageJSLatestSwapAndFullscreenWiring pins the populated /latest
// page's client half (source-level): the live-swap (image-new →
// debounced location.reload, deferred while the zoom overlay is open;
// image-hidden of the current image → reload) and the fullscreen-mode
// toggle (URL-carried state flipped without a reload via
// replaceState, native browser fullscreen layered on top, Esc exit,
// display-image click toggling native fullscreen).
func TestImageJSLatestSwapAndFullscreenWiring(t *testing.T) {
	app := newTestApp(t, testConfig())
	ts := newTestServer(t, app)
	resp := fetchPath(t, ts, "/static/image.js")
	require.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	js := string(body)

	// The swap is a RELOAD, not a DOM morph: every binding in this
	// module is boot-time, and a fresh server render re-establishes
	// votes, reactions, zoom, and keyboard nav with zero re-init code.
	assert.Contains(t, js, `const LATEST_SWAP_DEBOUNCE_MS`,
		"swap debounce constant (multi-image job bursts coalesce)")
	swapBody := jsFuncBody(t, js, "\tfunction swapToLatest(")
	assert.Contains(t, swapBody, `location.reload()`,
		"the swap is a reload")
	assert.Contains(t, swapBody, `latestSwapPending = true`,
		"a zoomed visitor keeps their image — the swap defers until the overlay closes")

	// The SSE image-new handler must branch to the swap BEFORE the
	// at-end chevron logic: on /latest an arrival means "become the
	// new latest", never "reveal a chevron to it".
	assert.Contains(t, js, `if (liveLatest) { scheduleLatestSwap(); return; }`,
		"image-new routes to the swap path on /latest, not the chevron reveal")

	// A hidden CURRENT image advances the page instead of stranding it.
	assert.Contains(t, js, `"image-hidden": (ev) =>`,
		"image-hidden is subscribed")
	assert.Contains(t, js, `ev.id === currentID`,
		"only the current image's hiding advances the page")

	// Fullscreen toggle: URL-carried state, no-reload flip, native
	// fullscreen layered where the API exists.
	fsBody := jsFuncBody(t, js, "\tfunction setFullscreen(")
	assert.Contains(t, fsBody, `history.replaceState`,
		"the URL stays truthful without a navigation (fs state survives the swap reload)")
	assert.Contains(t, fsBody, `document.body.classList.toggle("fs", on)`,
		"the layout flip is the body class")
	assert.Contains(t, fsBody, `requestFullscreen()`,
		"entering requests native browser fullscreen (the click is the gesture)")
	assert.Contains(t, fsBody, `document.exitFullscreen()`,
		"leaving exits native browser fullscreen")
	// The no-reload toggle swaps DOM visibility, not just the class:
	// entering hides the normal chrome (nav/main/zoom-toggle) and
	// reveals the pre-rendered fs-img/fs-exit; leaving restores them.
	// A server-rendered fs page has no normal DOM in the page — its
	// exit is a navigation, never a class flip onto a DOM that cannot
	// render the normal mode.
	assert.Contains(t, fsBody, `location.href = "/latest"`,
		"leaving fs from a server-rendered fs page navigates (nothing to restore)")
	assert.Contains(t, fsBody, `navEl.hidden = true`,
		"entering hides the topnav (author display rules are beaten by the [hidden] CSS re-assertions)")
	assert.Contains(t, fsBody, `mainEl.hidden = true`,
		"entering hides main's prompt chrome (out of tab order and the a11y tree behind the display)")
	assert.Contains(t, fsBody, `zoomToggle.hidden = true`,
		"entering hides the zoom-toggle — its inline 85vh cap must not survive the toggle")
	assert.Contains(t, fsBody, `fsImg.hidden = false`,
		"entering reveals the pre-rendered display img (edge-to-edge contain, no size caps)")
	assert.Contains(t, fsBody, `fsExit.hidden = false`,
		"entering reveals the exit affordance (touch-only browsers have no Esc)")
	assert.Contains(t, fsBody, `navEl.hidden = false`,
		"leaving restores the topnav")
	assert.Contains(t, fsBody, `mainEl.hidden = false`,
		"leaving restores main")
	assert.Contains(t, fsBody, `zoomToggle.hidden = false`,
		"leaving restores the zoom-toggle")
	assert.Contains(t, js, `fsToggle.addEventListener("click"`,
		"the enter link is intercepted (no-JS keeps the plain navigation)")
	assert.Contains(t, js, `fsExit.addEventListener("click"`,
		"the exit link is intercepted")
	assert.Contains(t, js, `e.key === "Escape" && document.body.classList.contains("fs")`,
		"Esc exits CSS-only fullscreen mode (native exits emit fullscreenchange)")
	// The fullscreenchange handler's branch shape: a native-fullscreen
	// exit restores the TOGGLED page (zoomToggle present) but leaves a
	// server-rendered display page in display mode — a revert to a bare
	// classList.remove would strand hidden chrome on the toggled page.
	assert.Contains(t, js, `if (zoomToggle) setFullscreen(false)`,
		"native-fullscreen exit: toggled page restores, server-rendered display page stays")
	assert.Contains(t, js, `if (document.fullscreenElement) return;`,
		"fullscreenchange ignores native-fullscreen ENTERS (only exits sync)")

	assert.Contains(t, js, `document.querySelector(".fs-img")`,
		"clicking the display image toggles native fullscreen")
}
