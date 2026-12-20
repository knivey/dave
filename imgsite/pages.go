package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Milestone-2 details page. All output goes through html/template
// auto-escaping — prompts, reasoning, and workflow JSON are LLM/user text
// and must never hit the page raw. Since the Sep 2026 owner requests the
// main image serves the ORIGINAL bytes (the display thumb remains an
// og:image derivative) in a container-owned aspect box, with click-to-
// zoom opening a fullscreen overlay — see the viewer/overlay markup and
// image.js. Milestone 7 added the OpenGraph block (see headExtrasSrc).

// headExtrasSrc defines the <head> additions shared by EVERY full-page
// template set: the favicon link and the two universal OpenGraph tags.
// Parsed into the image, gallery, and search sets so all three render
// identical head markup; og:title/og:description come from view fields
// (every view struct carries OGTitle/OGDescription), which keeps this
// one partial the single place og tags live. The details page layers
// og:image / og:url / twitter:card on top inline — only it has them.
// All values flow through html/template attribute-context escaping
// (quotes → &#34;), so prompts with quotes can never break out of the
// content attributes.
const headExtrasSrc = `{{define "head-extras"}}<link rel="icon" href="/favicon.ico" type="image/svg+xml">
<meta property="og:title" content="{{.OGTitle}}">
<meta property="og:description" content="{{.OGDescription}}">
{{end}}`

var imageTemplate = template.Must(template.New("image").Parse(headExtrasSrc + `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
{{template "head-extras" .}}<meta property="og:image" content="{{.OGImageURL}}">
<meta property="og:url" content="{{.OGPageURL}}">
<meta name="twitter:card" content="summary_large_image">
<script type="module" src="/static/app.js"></script>
<style>
:root { color-scheme: dark; }
body { margin: 0; font-family: system-ui, sans-serif; background: #141416; color: #ddd; line-height: 1.5; }
a { color: #7ab0ff; text-decoration: none; }
a:hover { text-decoration: underline; }
button { background: #2a2a30; color: #ddd; border: 1px solid #3c3c44; border-radius: 6px; padding: 0.25rem 0.7rem; cursor: pointer; font: inherit; }
button:hover { background: #35353d; }
/* Touch feedback (mobile audit #6): every interactive surface gets a
   pressed state — touch taps otherwise read as unregistered, and the
   only other affordance (title tooltips) is desktop-only. */
button:active { background: #3d3d46; border-color: #4a6fb5; }
.topnav a:active { color: #a8c8ff; }
/* Topnav wraps on phones (mobile audit #1): unwrapped, the nav's
   content needs ~555px of inline axis, which Chromium honors by
   EXPANDING the 390px layout viewport — the whole details page then
   renders as a zoomed-out 555px canvas that must be touch-panned
   sideways to read any wrapped line, and the rightmost nav actions
   sit fully off-screen. Wrapping keeps the layout viewport at the
   window width; row-gap tightens the wrapped rows. */
.topnav { display: flex; flex-wrap: wrap; gap: 0.5rem 1rem; align-items: center; padding: 0.6rem 1rem; background: #1d1d21; border-bottom: 1px solid #2c2c31; }
.topnav .spacer { flex: 1; }
.topnav input[type="search"] { background: #141416; color: #ddd; border: 1px solid #3c3c44; border-radius: 6px; padding: 0.25rem 0.7rem; font: inherit; min-width: min(14rem, 40vw); }
@media (max-width: 560px) {
	/* Audit #9: at phone widths the search input gets a full flexible
	   row of its own instead of the cramped 40vw sliver, and the nav
	   actions wrap together onto the row above it. */
	.topnav form { flex: 1 1 auto; min-width: 0; }
	.topnav input[type="search"] { width: 100%; min-width: 0; }
}
/* Viewer row: chevrons flank the image OUTSIDE it (flex items, never
   overlapping the image — the 2fedc24 design absolutely positioned
   18%-wide strips over the image, which put the chevrons' hit area on
   the same pixels as the zoom button and made the hover affordance
   invisible over image content). Slim rails: clamp() shrinks them on
   narrow viewports instead of ever covering the image; align-self:
   stretch keeps them the full row height with the glyph centered. */
.viewer { display: flex; align-items: center; background: #0d0d0f; }
.chevron { flex: none; width: clamp(2.25rem, 5vw, 3.5rem); align-self: stretch; display: flex; align-items: center; justify-content: center; font-size: 3rem; color: rgba(255,255,255,0.4); text-decoration: none; }
.chevron:hover { background: rgba(255,255,255,0.08); color: rgba(255,255,255,0.85); text-decoration: none; }
.chevron:active { background: rgba(255,255,255,0.18); color: rgba(255,255,255,0.95); }
.stage { flex: 1 1 auto; min-width: 0; display: flex; justify-content: center; }
/* Fit state — the bulletproof aspect pattern (owner redesign, Sep
   2026). The BUTTON is the sized box: it carries the image's
   aspect-ratio (inline style from the DB dims, rendered only when
   BOTH dims are known) and a SINGLE width cap —
   max-width: min(100%, <natural px>, calc(85vh * W / H)) — and the
   img fills it at 100%/100% with object-fit: contain.
   Why the box cannot lose its ratio: the cap expression itself
   already encodes the aspect ratio — the calc() term is the width at
   which the ratio-derived height reaches exactly 85vh — so the used
   width is always the ratio-correct minimum of the three constraints
   and aspect-ratio derives the height; max-height never binds on this
   path. (Browser review of the first cut caught the subtle version of
   the 2fedc24 bug surviving here: a definite width: 100% plus a
   separate max-height: 85vh does NOT preserve the box ratio — engines
   do not transfer a cross-axis max-height violation back into a
   definite main-axis width — which left a correctly PAINTED image
   (contain letterboxes) inside a misshapen box: wide invisible
   click/cursor dead zones beside the letterbox and chevron rails
   pushed outward.) The original 2fedc24 bug was the same class one
   level down: width/height ATTRIBUTES on the img — presentational
   hints, definite sizes — under dual max-* caps that clamped the axes
   independently and squashed the PAINTED image itself. The attrs are
   therefore deliberately gone; the dims pair now feeds the container
   style. contain stays as the second line of defense: if the stored
   dims drift from the actual bytes (stale row, post-latent upscale),
   the img letterboxes instead of stretching. Small images cap at
   natural px so the fit state keeps rendering them 1:1 — scaling up
   is the overlay's job, not the layout's. There is deliberately NO
   max-height on the button: the dims path bounds height via the
   width-cap calc above, and the .nodims img caps its own height. */
.zoom-toggle { display: block; width: 100%; max-width: 100%; padding: 0; border: 0; background: none; cursor: zoom-in; }
.zoom-toggle img { display: block; width: 100%; height: 100%; object-fit: contain; }
/* Dims unknown (columns NULL until graph extraction or the thumb
   worker's decode backfill): no ratio to reserve, so fall back to the
   classic auto-dimension dual-cap — safe ONLY because this img ships
   no width/height attributes (both sizes auto → the layout engine
   preserves the intrinsic ratio; see the comment above for why the
   definite-size variant distorts). Small images render at natural
   size, larger ones shrink to fit. */
.zoom-toggle.nodims { width: auto; }
.zoom-toggle.nodims img { width: auto; height: auto; max-width: 100%; max-height: 85vh; }
/* Natural brightness always (owner request, Sep 2026): no :hover
   brightness filter on the image — the zoom-in cursor and the
   :focus-visible outline below carry the affordance alone. */
.zoom-toggle:focus-visible { outline: 2px solid #7ab0ff; outline-offset: 2px; }
/* Fullscreen zoom overlay (image.js owns the class flips; see the
   markup comment near the overlay element). [hidden] must come FIRST:
   the author display: flex below otherwise overrides the UA's
   [hidden] { display: none } and the no-JS page would ship a visible
   overlay. Visibility is CSS-owned (not display juggling) so both
   fades run without rAF/timeout bookkeeping — with the crucial
   asymmetry that visibility transitions 0s (instant) when OPENING and
   0s-with-0.15s-delay when CLOSING: an animated visibility (0.15s on
   the way in) keeps computing hidden at progress 0, which silently
   no-ops closeBtn.focus() even one rAF after the class flip — browser
   review caught exactly that — so open flips visibility at the style
   recalc (focusable immediately) while close holds visibility:visible
   until the opacity fade-out finishes, then hides (inert, out of the
   a11y tree and tab order). The img reuses the main image's src
   (browser cache — no second fetch) and its sizing is pure CSS:
   width/height 100% + object-fit contain means larger-than-screen
   images shrink, smaller-than-screen images scale UP, both letterbox —
   zero JS dimension math (the 2fedc24 scale-up measured the viewer
   box, so small images only ever grew to box size, not screen size).
   body.zoom-open locks page scroll behind the fixed backdrop. */
.zoom-overlay[hidden] { display: none; }
.zoom-overlay { position: fixed; inset: 0; z-index: 100; display: flex; align-items: center; justify-content: center; padding: 1rem; background: rgba(8,8,10,0.94); cursor: zoom-out; opacity: 0; visibility: hidden; touch-action: none; }
.zoom-overlay.open { opacity: 1; visibility: visible; }
@media (prefers-reduced-motion: no-preference) {
	.zoom-overlay { transition: opacity 0.15s ease, visibility 0s linear 0.15s; }
	.zoom-overlay.open { transition: opacity 0.15s ease, visibility 0s; }
}
.zoom-overlay img { width: 100%; height: 100%; object-fit: contain; touch-action: none; user-select: none; -webkit-user-select: none; }
/* Gesture-zoomed overlay (mobile audit #5): the img's transform is
   JS-driven (translate+scale, transform-origin 0 0 — see image.js).
   touch-action: none (here and on the overlay itself) is what keeps
   pointermove flowing to that gesture layer instead of being claimed
   by browser panning/zooming. */
.zoom-overlay.zoomed img { cursor: grab; }
.zoom-overlay.zoomed.dragging img { cursor: grabbing; }
/* 48px square (mobile audit #3/#7 tap-target floor): the button was
   2.4rem (38px) — reachable once the viewport stopped expanding, but
   under the touch-guideline minimum. z-index is LOAD-BEARING while
   gesture-zoomed: a transform promotes the img into the positioned
   painting tier, where DOM order (img after button) would otherwise
   paint the magnified image OVER the ✕ — hiding the one visible exit
   from inside the zoom state. */
.zoom-close { position: absolute; top: 0.75rem; right: 0.75rem; width: 3rem; height: 3rem; z-index: 1; display: flex; align-items: center; justify-content: center; font-size: 1.2rem; cursor: pointer; }
.zoom-close:active { background: rgba(255,255,255,0.15); }
.zoom-close:focus-visible { outline: 2px solid #7ab0ff; outline-offset: 2px; }
body.zoom-open { overflow: hidden; }
main { max-width: 60rem; margin: 0 auto; padding: 1rem; }
h1 { font-size: 1.15rem; margin: 1rem 0 0.25rem; }
details { background: #1d1d21; border: 1px solid #2c2c31; border-radius: 8px; padding: 0.5rem 0.9rem; margin: 0.5rem 0; }
summary { cursor: pointer; font-weight: 600; }
.original { font-size: 1.05rem; background: #1d1d21; border: 1px solid #2c2c31; border-radius: 8px; padding: 0.6rem 0.9rem; white-space: pre-wrap; }
pre { white-space: pre-wrap; word-break: break-word; font-size: 0.875rem; }
/* Unbreakable tokens (mobile audit #2): long model filenames, URLs,
   and single-token prompts set these containers' min-content WIDER
   than the phone viewport (measured: 492px table, 489px .original,
   1560px+ pages), and nothing above them can shrink min-content — the
   whole layout viewport expanded and every text block panned
   sideways. overflow-wrap: anywhere (unlike word-break: break-word)
   lets min-content collapse to the container; the gallery card
   .prompt has carried it since day one, which is why the gallery
   itself never overflowed. Applies to the prompt blocks, params
   cells (the model-filename offenders), the workflow JSON pre, and
   the filename h1 for good measure. */
.original, main p, main pre, main h1, table.params td { overflow-wrap: anywhere; }
table.params { border-collapse: collapse; width: 100%; }
table.params td { border: 1px solid #2c2c31; padding: 0.35rem 0.6rem; vertical-align: top; }
table.params td:first-child { width: 9rem; color: #999; white-space: nowrap; }
.mono { font-family: ui-monospace, monospace; }
.provenance { color: #999; font-size: 0.9rem; }
/* Vote toggles: BOTH glyphs are color emoji — ❤️ (U+2764+VS16) and 💔
   (U+1F494), a matched pair from the emoji heart family. The pairing
   is load-bearing: emoji bitmaps ignore CSS color (the old ♥ U+2665
   text glyph obeyed it — which is exactly why the unclicked pair used
   to read white heart vs red broken heart: two different Unicode
   sets, two different rendering rules, and no text-presentation
   broken heart exists to pair the ♥ with). The one lever that reaches
   emoji bitmaps is filter: each glyph sits in a .vglyph span,
   desaturated to neutral gray while its stance is unpressed, filter
   dropped when pressed so the native red shows. Pressed accents still
   tint count + border per stance so the two read apart at a glance
   (like keeps the warm pink, dislike a cool slate). */
.like-form { margin: 0.25rem 0 0.5rem; display: flex; gap: 0.5rem; }
.like-btn .vglyph, .dislike-btn .vglyph { filter: grayscale(1); transition: filter 0.15s ease; }
.like-btn.liked .vglyph, .dislike-btn.disliked .vglyph { filter: none; }
.like-btn.liked { color: #ff6b81; border-color: #7a3d4a; }
.like-btn:active { border-color: #b5566c; }
.dislike-btn.disliked { color: #7f96ad; border-color: #3d4a58; }
.dislike-btn:active { border-color: #5a7290; }
/* Reactions: the row lists only EXISTING reactions as chips (pressed
   = warm amber); the "＋ React" button ALWAYS renders and opens the
   vendored full-catalog PicMo picker (image.js). #picmo-pop is the
   container image.js renders PicMo into — absolutely positioned off
   the form, above everything except the zoom overlay. */
.react-form { margin: 0 0 0.5rem; display: flex; flex-wrap: wrap; gap: 0.4rem; align-items: center; position: relative; }
.react-chip.reacted { color: #ffd27f; border-color: #7a6a3d; }
.react-chip:active { border-color: #b5994d; }
.react-overflow { color: #999; font-size: 0.8125rem; align-self: center; white-space: nowrap; }
.react-open { color: #999; }
.react-open:hover { color: #ddd; }
#picmo-pop { position: absolute; top: calc(100% + 0.45rem); left: 0; z-index: 30; }
#picmo-pop[hidden] { display: none; }
/* /latest fullscreen display mode (?fs=1): the viewer IS the page.
   The fixed viewer escapes main's width cap entirely; the stage
   stretches to the full row height (align-self: stretch, the chevron
   rail pattern) so the img's 100%/100% + object-fit: contain fills
   the screen with correct letterboxing. body overflow hidden: there
   is nothing to scroll to. Chevrons stay (history browsing is part of
   the mode — same rails, same keyboard nav). */
body.fs { overflow: hidden; }
body.fs .viewer { position: fixed; inset: 0; z-index: 40; }
body.fs .stage { align-self: stretch; }
body.fs .fs-img { display: block; width: 100%; height: 100%; object-fit: contain; }
/* The no-reload toggle (image.js setFullscreen) hides the normal
   chrome with the hidden ATTRIBUTE; the author display rules
   (topnav's flex above, .fs-exit's flex below, and the zoom
   overlay's boot removes its hidden attr to unlock the class-based
   state machine) would beat the UA's [hidden] rule, so these
   re-assert it — the same pattern as .zoom-overlay[hidden] above.
   body.fs .zoom-overlay display:none is what neutralizes the overlay
   in the toggled state (it is inert while visibility:hidden, but
   display:none takes it out of painting entirely and makes the
   invariant explicit). */
.topnav[hidden] { display: none; }
main[hidden] { display: none; }
.zoom-toggle[hidden] { display: none; }
.fs-img[hidden] { display: none; }
.fs-exit[hidden] { display: none; }
body.fs .zoom-overlay { display: none; }
/* fs-exit mirrors the zoom overlay's close affordance: 48px square
   (tap-target floor), above the fixed viewer. */
.fs-exit { position: fixed; top: 0.75rem; right: 0.75rem; z-index: 50; width: 3rem; height: 3rem; display: flex; align-items: center; justify-content: center; font-size: 1.2rem; background: rgba(42,42,48,0.7); border: 1px solid #3c3c44; border-radius: 6px; }
.fs-exit:active { background: rgba(61,61,70,0.9); }
.fs-exit:focus-visible { outline: 2px solid #7ab0ff; outline-offset: 2px; }
</style>
</head>
<body data-page="image" data-image-id="{{.ID}}"{{if .AtEnd}} data-at-end="true"{{end}}{{if .LiveLatest}} data-live-latest="true"{{end}}{{if .LastEvent}} data-last-event="{{.LastEvent}}"{{end}}{{if .Fullscreen}} class="fs"{{end}}>
{{/* Fullscreen display mode (/latest?fs=1): the viewer IS the page —
      topnav, details chrome, and the zoom overlay are not shipped at
      all (template conditionals, not CSS hiding: the prompt sections
      and the workflow JSON pre never even hit the wire), the stage
      renders a plain filling img (no zoom semantics to suppress —
      clicking it toggles NATIVE browser fullscreen from image.js,
      where a user gesture is available), and the exit affordance is a
      plain link back to /latest so no-JS exit works. Ordinary details
      pages never set Fullscreen and render functionally identical
      markup to the pre-mode templates (the inert fs CSS block and
      conditional whitespace are the only diff). */}}
{{if not .Fullscreen}}<nav class="topnav">
{{/* Back link target follows the sort context ({{.SortQS}} is "" on
      default entry, "?sort=liked" when the page was entered from the
      top-rated gallery — see likedSortQS): a top-rated visitor
      returns to top rated, everyone else to newest. */}}
<a href="/{{.SortQS}}">&larr; gallery</a>
<span class="spacer"></span>
{{/* Plain GET form: Enter navigates to the server-rendered /search
     page. No JS module boots a search layer on the image page, so this
     stays a pure form submit — the keyboard nav in image.js ignores
     keystrokes originating from inputs. */}}
<form action="/search" method="get" role="search">
<input type="search" name="q" placeholder="search prompts…" autocomplete="off" aria-label="Search prompts">
</form>
<button data-copy="{{.AbsOrigURL}}" title="copy direct link">copy link</button>
<a href="{{.OrigURL}}" download>download</a>
{{/* Open-file keeps the raw file one click away now that the main image
     no longer links to it (click zooms instead); sits beside download,
     same destination without the download attribute so it opens in the
     browser. */}}
<a href="{{.OrigURL}}">open file</a>
{{/* Fullscreen display entry (/latest only): a plain link so no-JS
      visitors get the mode too; image.js upgrades it to a no-reload
      toggle (replaceState + class flip + native fullscreen request).
      Ordinary details pages never render it. */}}
{{if .LiveLatest}}<a href="/latest?fs=1" id="fs-enter" title="fullscreen display">&#9974; fullscreen</a>{{end}}
</nav>{{end}}
<div class="viewer">
{{if .HasPrev}}<a class="chevron left" id="nav-prev" href="/{{.PrevID}}{{.SortQS}}" title="newer (← / p)">&#8249;</a>{{end}}
<div class="stage">
{{/* Main image = ORIGINAL bytes (owner request, Sep 2026): uploads are
     already webp and small enough that the display thumb buys nothing
     here — it stays an og:image derivative. Click-to-zoom opens the
     fullscreen overlay below (pure enhancement: without JS the button
     renders the fit-state image and does nothing, while "open file"
     above keeps the direct link a real anchor). The button is the
     fit-state box: the inline style renders as a pair from the DB
     dims only when BOTH are known (a lone dim would bake a wrong ratio
     into the reserved space), and the width cap is a three-way min —
     available width, natural px, and calc(85vh * W / H) (the width at
     which the ratio-derived height hits 85vh) so the height cap can
     never bind and misshape the box (see the CSS comment). NULL dims
     take the .nodims auto-sizing fallback. Chevrons are flex siblings
     of the stage — outside the image, never over it. */}}
{{if .Fullscreen}}<img class="fs-img" src="{{.OrigURL}}" alt="{{.OriginalPrompt}}"{{if .ImgWidth}} width="{{.ImgWidth}}" height="{{.ImgHeight}}"{{end}}>{{else}}<button type="button" class="zoom-toggle{{if not .ImgWidth}} nodims{{end}}" id="zoom-toggle" aria-haspopup="dialog" aria-expanded="false" title="zoom in"{{if .ImgWidth}} style="aspect-ratio: {{.ImgWidth}} / {{.ImgHeight}}; max-width: min(100%, {{.ImgWidth}}px, calc(85vh * {{.ImgWidth}} / {{.ImgHeight}}))"{{end}}>
<img src="{{.OrigURL}}" alt="{{.OriginalPrompt}}"{{if .ImgWidth}} width="{{.ImgWidth}}" height="{{.ImgHeight}}"{{end}}>
</button>
{{/* The no-reload fullscreen toggle's display img, pre-rendered
      HIDDEN on the normal /latest page (the fs server render ships
      its own visible copy above): image.js's setFullscreen flips the
      body class AND this element's hidden attribute — the class alone
      cannot promote the zoom-toggle button (its inline 85vh cap and
      aspect-ratio survive any class-scoped rule), so the toggle swaps
      to this uncapped filling img instead. Same src as the main image:
      one fetch, browser cache. Ordinary details pages (no LiveLatest)
      render nothing here. */}}
{{if .LiveLatest}}<img class="fs-img" src="{{.OrigURL}}" alt="{{.OriginalPrompt}}"{{if .ImgWidth}} width="{{.ImgWidth}}" height="{{.ImgHeight}}"{{end}} hidden>{{end}}{{end}}
</div>
{{if .HasNext}}<a class="chevron right" id="nav-next" href="/{{.NextID}}{{.SortQS}}" title="older (→ / n)">&#8250;</a>{{end}}
</div>
{{/* fs-mode exit: a plain link back to the normal /latest page (the
      URL drops ?fs=1), so no-JS visitors can leave the mode. Rendered
      on /latest in BOTH variants: visible on the server-rendered fs
      page (its DOM has no normal chrome to restore — image.js's exit
      from there is a NAVIGATION) and pre-rendered hidden on the
      normal page, where the toggle reveals it (a touch-only browser
      has no Esc, so an in-page exit must exist in the toggled state).
      Sits above the fixed viewer (z-index) in the corner, mirroring
      the zoom overlay's close affordance. */}}
{{if or .Fullscreen .LiveLatest}}<a class="fs-exit" id="fs-exit" href="/latest" title="exit fullscreen (Esc)" aria-label="exit fullscreen display"{{if not .Fullscreen}} hidden{{end}}>&#10005;</a>{{end}}
{{if not .Fullscreen}}<main>
<h1>{{.Filename}}</h1>
<p class="provenance">{{.CreatedAt}} UTC
{{if .JobID}} &middot; job <span class="mono">{{.JobID}}</span>{{end}}
{{if .WorkflowName}} &middot; {{.WorkflowName}}{{end}}
{{if .ProvenanceChannel}} &middot; {{.ProvenanceChannel}}{{end}}
</p>
{{/* Vote toggles (anonymous, cookie-token identity — see likes.go).
     Like and dislike are mutually exclusive per visitor: one POST
     form with two submit buttons, each carrying its own formaction,
     so the no-JS path is a full round trip (toggle → 303 back here →
     re-rendered state) and Enter submits the FIRST button (implicit
     submission = like, matching the form's action). image.js
     intercepts the submit and swaps in the fetch()-based JSON path
     against the clicked button's formaction. Counts live in their
     own spans so SSE-driven count updates (other people voting)
     never touch the buttons' own state classes. Glyphs are the emoji
     heart pair in .vglyph spans — see the vote CSS comment above for
     why filter (not color) drives their unpressed gray. */}}
<form class="like-form" method="post" action="/{{.ID}}/like{{.SortQS}}">
<button type="submit" class="like-btn{{if .LikedByYou}} liked{{end}}" id="like-btn" formaction="/{{.ID}}/like{{.SortQS}}" aria-pressed="{{if .LikedByYou}}true{{else}}false{{end}}" title="{{if .LikedByYou}}unlike{{else}}like{{end}}"><span class="vglyph">&#10084;&#65039;</span> <span id="like-count">{{.LikeCount}}</span></button>
<button type="submit" class="dislike-btn{{if .DislikedByYou}} disliked{{end}}" id="dislike-btn" formaction="/{{.ID}}/dislike{{.SortQS}}" aria-pressed="{{if .DislikedByYou}}true{{else}}false{{end}}" title="{{if .DislikedByYou}}remove dislike{{else}}dislike{{end}}"><span class="vglyph">&#128148;</span> <span id="dislike-count">{{.DislikeCount}}</span></button>
</form>
{{/* Reactions (anonymous, cookie-token identity — see reactions.go).
      ANY emoji is reactable; the row lists only EXISTING reactions
      (count > 0) as clickable chips, and the "＋ React" button after
      them ALWAYS renders (owner request, Oct 2026 — no hidden JS-only
      reveal) and opens the vendored full-catalog PicMo picker. The
      button is type=button, so it needs JS; no-JS visitors can still
      toggle via the chips (plain POSTs, 303 back) and Enter
      implicit-submits the first chip while one exists. image.js
      intercepts submits (e.submitter tells it which emoji), rebuilds
      the row from the response's full tally + mine map, and closes
      the picker on pick; image-reacted SSE keeps the row fresh while
      pressed states stay local. The reaction key IS the emoji:
      formaction URLs carry it percent-encoded (html/template
      attribute escaping handles that). */}}
{{if .ReactionsEnabled}}
<form class="react-form" method="post">
{{range .ReactionButtons}}<button type="submit" class="react-chip{{if .Mine}} reacted{{end}}" data-emoji="{{.Emoji}}" formaction="/{{$.ID}}/react/{{.Emoji}}{{$.SortQS}}" aria-pressed="{{if .Mine}}true{{else}}false{{end}}">{{.Emoji}} <span class="react-count" data-emoji="{{.Emoji}}">{{.Count}}</span></button>
{{end}}{{if .OverflowChips}}<span class="react-overflow" title="more reactions">+{{.OverflowChips}}</span>
{{end}}<button type="button" class="react-open" id="react-open" title="add a reaction">&#65291; React</button>
</form>
{{end}}

<h2>Original prompt</h2>
{{if .OriginalPrompt}}<p class="original">{{.OriginalPrompt}}</p>{{else}}<p class="provenance"><em>(no prompt recorded)</em></p>{{end}}

{{if .EnhancedPrompt}}
<details{{if .EnhancedDiffers}} open{{end}}>
<summary>Enhanced prompt</summary>
<p>{{.EnhancedPrompt}}</p>
</details>
{{end}}

{{if .Reasoning}}
{{/* Default-expanded per owner preference (still a native collapsible
     toggle — the open attribute only sets the initial state). */}}
<details open>
<summary>Enhancement reasoning</summary>
<pre>{{.Reasoning}}</pre>
</details>
{{end}}

{{if .NegativePrompt}}
<details open>
<summary>Negative prompt</summary>
<p>{{.NegativePrompt}}</p>
</details>
{{end}}

{{if .ParamRows}}
<details open>
<summary>Parameters</summary>
<table class="params">
{{range .ParamRows}}
<tr><td>{{.Label}}</td><td{{if .Mono}} class="mono"{{end}}>{{.Value}}{{if .Copy}} <button data-copy="{{.Value}}" title="copy">&#9112;</button>{{end}}</td></tr>
{{end}}
</table>
</details>
{{end}}

{{if .WorkflowJSON}}
<details>
<summary>Workflow JSON</summary>
<pre>{{.WorkflowJSON}}</pre>
</details>
{{end}}
</main>
{{/* Fullscreen zoom overlay (owner redesign, Sep 2026). Server-rendered
     hidden — chosen over JS-creating it because this codebase's
     progressive-enhancement contract keeps every interactive surface in
     the template (markup logic in JS would duplicate src/alt wiring and
     ship the design twice); no-JS UAs get display: none via the
     [hidden] attribute (works even if CSS somehow fails), JS unlocks
     the class-based visibility at boot. role=dialog + aria-modal mark
     it as modal while open (it is a11y-excluded entirely while
     visibility: hidden). The img reuses the main image's src — same
     URL, browser cache, no refetch. Dismissal: the ✕ button (a
     visible affordance next to the zoom-out cursor), Esc, any mouse
     click inside, and any touch tap — plus, on touch, double-tap /
     pinch magnification with drag-to-pan (image.js's gesture layer;
     mobile audit #5). There is no focus trap, but
     focus moves to the close button on open and returns to the toggle
     on close (see image.js). */}}
<div class="zoom-overlay" id="zoom-overlay" hidden role="dialog" aria-modal="true" aria-label="zoomed image">
<button type="button" class="zoom-close" id="zoom-close" title="close (Esc)" aria-label="close zoomed image">&#10005;</button>
<img src="{{.OrigURL}}" alt="{{.OriginalPrompt}}"{{if .ImgWidth}} width="{{.ImgWidth}}" height="{{.ImgHeight}}"{{end}}>
</div>
<script>
(function () {
	"use strict";
	// Keyboard nav (←/→/n/p, modifier-guarded) moved to image.js: it
	// looks the chevron elements up at keypress time so a live-revealed
	// chevron's href (SSE image-new) is picked up — the closed-over
	// vars here could never see an element created after parse. The
	// copy-link buttons stay: they need no live element references.
	document.querySelectorAll("[data-copy]").forEach(function (btn) {
		btn.addEventListener("click", function () {
			var v = btn.getAttribute("data-copy");
			if (navigator.clipboard && v) {
				navigator.clipboard.writeText(v).then(function () {
					var old = btn.textContent;
					btn.textContent = "copied";
					setTimeout(function () { btn.textContent = old; }, 1200);
				});
			}
		});
	});
})();
</script>{{end}}
</body>
</html>
`))

// cardsPartialSrc is the shared card-grid partial. Parsed into every
// template set that needs it (gallery page/fragment, search
// page/fragment) so page 1, fetched pages, and search results all
// render identical markup.
//
// Snippet rendering: search hits carry SnippetParts (marker-split
// pieces of FTS5 snippet() output). Every piece is rendered through
// html/template auto-escaping ({{.Text}}); only the literal <mark> tags
// come from the template itself — there is no template.HTML anywhere,
// so untrusted prompt text can never inject markup no matter what the
// snippet markers split around (see search.go's marker design note).
const cardsPartialSrc = `{{define "cards"}}{{range .Cards}}<article class="card" data-id="{{.ID}}">
{{/* Card links carry the top-rated context ($.SortLiked — $ because
      the range rebinds dot to the card): the details page's back
      link and chevrons depend on it (see likedSortQS). Search views
      never set SortLiked, so their cards stay bare; the gallery's
      fragment path sets it exactly like the page path, so fetched
      pages are never the ones that drop it. */}}
<a class="card-link" href="/{{.ID}}{{if $.SortLiked}}?sort=liked{{end}}">
{{if .ThumbFailed}}<img loading="lazy" src="{{.OrigURL}}" alt="{{.PromptSnippet}}">{{else if .ThumbPending}}<img class="pending" loading="lazy" src="{{.ThumbURL}}" data-orig="{{.OrigURL}}" alt="{{.PromptSnippet}}">{{else}}<img loading="lazy" src="{{.ThumbURL}}" alt="{{.PromptSnippet}}">{{end}}
</a>
{{if .SnippetParts}}<p class="prompt">{{range .SnippetParts}}{{if .Hit}}<mark>{{.Text}}</mark>{{else}}{{.Text}}{{end}}{{end}}</p>{{else}}<p class="prompt">{{.PromptSnippet}}</p>{{end}}
{{/* Meta row: timestamp left, vote counts + reaction badges
     right-justified on the same line (owner request, Oct 2026). The
     .counts wrapper owns the right side as ONE flex child (likes,
     dislikes, and the .reacts badges inside), so the meta row's
     space-between stays two-sided however many spans exist. Each
     vote span renders ONLY for its non-zero count — zero spans on
     every card are noise; the SSE image-liked handler manages the
     spans (and the wrapper) client-side when a count moves 0→1. The
     reaction badges are the top 4 keys by count (any emoji — no
     whitelist), with a "…" marker when more did not fit
     (topCardReactions); the SSE image-reacted handler rebuilds
     them. */}}
<div class="meta"><time datetime="{{.CreatedRFC3339}}" data-ts="{{.CreatedRFC3339}}">{{.Timestamp}}</time>{{if or .LikeCount .DislikeCount .TopReactions}}<span class="counts">{{if .LikeCount}}<span class="likes" data-count="{{.LikeCount}}">&#10084;&#65039; {{.LikeCount}}</span>{{end}}{{if .DislikeCount}}<span class="dislikes" data-count="{{.DislikeCount}}">&#128148; {{.DislikeCount}}</span>{{end}}{{if .TopReactions}}<span class="reacts">{{range .TopReactions}}<span class="react" data-emoji="{{.Emoji}}">{{.Emoji}} {{.Count}}</span>{{end}}{{if .MoreReactions}}<span class="react more" title="more reactions">&#8230;</span>{{end}}</span>{{end}}</span>{{end}}</div>
</article>
{{end}}{{if .NoResults}}<p class="no-results">no results for {{.Query}}</p>{{end}}{{if .NothingSearched}}<p class="no-results">nothing searched yet — type a query</p>{{end}}{{if .EmptyGallery}}<p class="no-results">nothing here yet — images appear here as they are generated</p>{{end}}{{if .HasMore}}<div class="sentinel" data-next-cursor="{{.NextCursor}}"></div>{{end}}{{end}}`

// galleryPageSrc is the full gallery page (the root template of the
// gallery set). The header carries the search box: a plain GET form to
// /search so searching works with no JS at all (search.js only adds
// debounced fragment-swapping on top). body[data-last-event] (rendered
// whenever a hub exists — see handleGalleryPage) is the page's SSE
// cursor: the client's FIRST /events connect replays from it, closing
// the render→subscribe gap.
const galleryPageSrc = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<meta name="description" content="{{.Description}}">
{{template "head-extras" .}}<link rel="stylesheet" href="/static/style.css">
<script type="module" src="/static/app.js"></script>
</head>
<body data-page="gallery" data-gallery-title="{{.Title}}"{{if .SortLiked}} data-sort="liked"{{end}}{{if .LastEvent}} data-last-event="{{.LastEvent}}"{{end}}>
<header class="site">
<div class="head-row">
<div>
<h1>{{.Title}}</h1>
<p>{{.Description}}</p>
</div>
<form id="search-form" action="/search" method="get" role="search">
<input id="search-box" type="search" name="q" value="{{.Query}}" placeholder="search prompts…" autocomplete="off" aria-label="Search prompts">
</form>
</div>
{{/* Sort mode (gallery only — search keeps relevance order): plain
     links, so no-JS visitors get a full page load per switch.
     aria-current marks the active mode; body[data-sort] above is what
     the JS fragment fetcher reads to keep &sort=liked on fetched
     pages. Search pages don't render this nav at all. */}}
<nav class="sort-nav" aria-label="sort order">
sort: <a href="/"{{if not .SortLiked}} aria-current="page"{{end}}>newest</a> · <a href="/?sort=liked"{{if .SortLiked}} aria-current="page"{{end}}>top rated</a>
</nav>
</header>
<main>
<div id="grid">
{{template "cards" .}}
</div>
</main>
</body>
</html>
`

// searchPageSrc is the full search results page (the root template of
// the search set): the same chrome and grid as the gallery, with the
// query prefilled into the search box and the URL shareable as
// /search?q=…. data-page stays "gallery" deliberately — the search
// page IS the gallery in results mode as far as the JS modules are
// concerned (infinite scroll, SSE pill, thumb swap all run here). It
// carries body[data-last-event] for the same reason as the gallery
// page: arrivals in the render→subscribe gap must reach the "+N new"
// pill, not vanish until a manual refresh.
const searchPageSrc = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<meta name="description" content="{{.Description}}">
{{template "head-extras" .}}<link rel="stylesheet" href="/static/style.css">
<script type="module" src="/static/app.js"></script>
</head>
<body data-page="gallery" data-gallery-title="{{.SiteTitle}}"{{if .LastEvent}} data-last-event="{{.LastEvent}}"{{end}}>
<header class="site">
<div class="head-row">
<div>
<h1>{{.SiteTitle}}</h1>
<p>{{.Description}}</p>
</div>
<form id="search-form" action="/search" method="get" role="search">
<input id="search-box" type="search" name="q" value="{{.Query}}" placeholder="search prompts…" autocomplete="off" aria-label="Search prompts">
</form>
</div>
</header>
<main>
<div id="grid">
{{template "cards" .}}
</div>
</main>
</body>
</html>
`

// galleryTemplates holds the gallery page set; searchTemplates the
// search page set. Both parse the shared head extras and cards partial
// so the fragment endpoints render byte-identical cards and every full
// page carries the same favicon + basic og block.
var galleryTemplates = template.Must(template.New("gallery").Parse(headExtrasSrc + cardsPartialSrc + galleryPageSrc))
var searchTemplates = template.Must(template.New("search").Parse(headExtrasSrc + cardsPartialSrc + searchPageSrc))

// latestEmptyPageSrc is the /latest page's empty state: the site
// header, the gallery's "nothing here yet" wording, and the SSE cursor
// (body[data-last-event] + data-page="latest-empty") so app.js's
// empty-page branch can swap the page into the first arrival the
// moment it is published. No details chrome — there is no image to
// hang it on; the gallery link is the one escape hatch.
const latestEmptyPageSrc = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<meta name="description" content="{{.Description}}">
{{template "head-extras" .}}<link rel="stylesheet" href="/static/style.css">
<script type="module" src="/static/app.js"></script>
</head>
<body data-page="latest-empty"{{if .LastEvent}} data-last-event="{{.LastEvent}}"{{end}}>
<header class="site">
<div class="head-row">
<div>
<h1>{{.Title}}</h1>
<p>{{.Description}} — <a href="/">gallery</a></p>
</div>
</div>
</header>
<main>
<p class="no-results">nothing here yet — images appear here as they are generated</p>
</main>
</body>
</html>
`

var latestEmptyTemplate = template.Must(template.New("latest-empty").Parse(headExtrasSrc + latestEmptyPageSrc))

type galleryCard struct {
	ID             string
	ThumbURL       string
	OrigURL        string
	PromptSnippet  string
	Timestamp      string
	CreatedRFC3339 string
	ThumbPending   bool
	ThumbFailed    bool
	// LikeCount/DislikeCount are the hydrated row tallies; zero
	// renders no span for that count (see the cards partial).
	LikeCount    int
	DislikeCount int
	// TopReactions is the card's badge slice: reaction keys with
	// non-zero counts, top N by count with codepoint-lexicographic
	// ties (topCardReactions — any emoji, no whitelist).
	// MoreReactions says additional keys have non-zero counts that
	// did not fit — the template renders a "…" overflow marker. Nil
	// renders nothing.
	TopReactions  []reactionBadge
	MoreReactions bool
	// SnippetParts, when non-nil, replaces the plain prompt preview
	// with a highlighted match snippet (search results only).
	SnippetParts []snippetPart
}

type galleryView struct {
	Title       string
	SiteTitle   string // gallery/search h1 + data-gallery-title (search pages: the SITE title, not the page title)
	Description string
	Query       string // current search query ("" = live gallery mode)
	NoResults   bool   // query present, zero hits — renders the empty-state note
	// NothingSearched marks an empty-query search page with zero hits
	// (runSearch short-circuits unsanitizable input) — the friendly
	// "nothing searched yet" note instead of a bare grid. Search pages
	// only; the gallery uses EmptyGallery.
	NothingSearched bool
	// EmptyGallery marks a query-less gallery with zero rows — the
	// friendly "nothing here yet" state (set by the page handler only;
	// an empty beyond-the-end fragment is a normal end of scroll, not
	// an empty gallery).
	EmptyGallery bool
	Cards        []galleryCard
	HasMore      bool
	NextCursor   string

	// LastEvent is the SSE stream position captured at render time —
	// the page's replay cursor (body[data-last-event]). nil = no hub
	// attached; a non-nil pointer to 0 is meaningful (replay everything
	// published since the render). Set ONLY by the full-page handlers;
	// fragment renders leave it nil (fragments are swapped into a page
	// whose SSE stream already exists — the cursor belongs to the page,
	// not the fragment).
	LastEvent *uint64

	// OGTitle/OGDescription feed the shared head-extras partial
	// (favicon + basic og tags): the site title/description on the
	// gallery, "search: q — site" + site description on search pages.
	OGTitle       string
	OGDescription string

	// SortLiked marks the liked sort mode: it drives the sort-nav's
	// aria-current, the body data-sort attribute (the JS fragment
	// fetcher appends &sort=liked from it), and the NextCursor format.
	SortLiked bool
}

// reactionBadge is one gallery-card reaction badge: the emoji key
// (rendered as its own glyph) + its count.
type reactionBadge struct {
	Emoji string
	Count int
}

// reactionButton is one chip's state on the details page: the emoji
// key (rendered as its own glyph), the image's count for it, and
// whether the rendering visitor's token holds it (pressed state).
type reactionButton struct {
	Emoji string
	Count int
	Mine  bool
}

// galleryPageSize is the number of cards per keyset page; handlers fetch
// one extra row to detect has-more.
const galleryPageSize = 48

// handleGalleryPage renders GET / — the full gallery page (first page of
// cards, no-JS complete; infinite scroll is progressive enhancement).
func (a *App) handleGalleryPage(w http.ResponseWriter, r *http.Request) {
	// Site resolution first: the gallery query below belongs to the
	// site this request's Host selects.
	sc := a.resolveSite(r)
	// SSE cursor capture — MUST happen BEFORE the gallery query below.
	// Ordering rationale: the page HTML is a DB snapshot and the
	// embedded cursor is an event-stream snapshot; an event published
	// between capture and query lands in BOTH the page and the replay
	// window (harmless — the client's prependCard dedups by data-id
	// against the live DOM and the detached set), while an event
	// published between query and capture would land in NEITHER — the
	// exact render→subscribe race this cursor exists to close.
	// Overlap-safe, gap-unsafe: capture first.
	lastEvent, hasHub := a.renderEventCursor()
	cfg := a.getConfig()
	sortLiked := gallerySortLiked(r)
	var rows []dbImage
	var err error
	if sortLiked {
		rows, err = dbGetGalleryPageLiked(a.db, 0, "", "", galleryPageSize+1, sc)
	} else {
		rows, err = dbGetGalleryPage(a.db, "", "", galleryPageSize+1, sc)
	}
	if err != nil {
		logger.Error("gallery page query failed", "error", err)
		http.Error(w, "lookup failure", http.StatusInternalServerError)
		return
	}
	view := buildGalleryView(cfg, rows, sortLiked)
	if hasHub {
		view.LastEvent = &lastEvent
	}
	// Server-rendered empty state (M7): a fresh site with no uploads
	// still gets a friendly page. Set here, not in buildGalleryView,
	// because the same builder serves the /gallery fragment — an empty
	// fragment past the last row is the normal end of infinite scroll,
	// not "nothing here yet".
	view.EmptyGallery = len(view.Cards) == 0

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// no-cache: live content, SSE prepend arrives in milestone 4.
	w.Header().Set("Cache-Control", "no-cache")
	if err := galleryTemplates.Execute(w, view); err != nil {
		logger.Error("rendering gallery page", "error", err)
	}
}

// handleGalleryFragment renders GET /gallery?after=<cursor> — the next
// page as an HTML fragment (the same "cards" partial), consumed by
// gallery.js's infinite scroll. Fragment-only by design: the page is
// fully functional without JS and a JSON shape would duplicate the card
// markup contract for no consumer.
func (a *App) handleGalleryFragment(w http.ResponseWriter, r *http.Request) {
	sc := a.resolveSite(r)
	sortLiked := gallerySortLiked(r)
	afterCount := 0
	var afterCreatedAt, afterID string
	if after := r.URL.Query().Get("after"); after != "" {
		if sortLiked {
			var ok bool
			afterCount, afterCreatedAt, afterID, ok = parseLikedKeysetCursor(after)
			if !ok {
				http.Error(w, "malformed cursor", http.StatusBadRequest)
				return
			}
		} else {
			var ok bool
			afterCreatedAt, afterID, ok = parseKeysetCursor(after)
			if !ok {
				http.Error(w, "malformed cursor", http.StatusBadRequest)
				return
			}
		}
	}
	cfg := a.getConfig()
	var rows []dbImage
	var err error
	if sortLiked {
		rows, err = dbGetGalleryPageLiked(a.db, afterCount, afterCreatedAt, afterID, galleryPageSize+1, sc)
	} else {
		rows, err = dbGetGalleryPage(a.db, afterCreatedAt, afterID, galleryPageSize+1, sc)
	}
	if err != nil {
		logger.Error("gallery fragment query failed", "error", err)
		http.Error(w, "lookup failure", http.StatusInternalServerError)
		return
	}
	view := buildGalleryView(cfg, rows, sortLiked)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	if err := galleryTemplates.ExecuteTemplate(w, "cards", view); err != nil {
		logger.Error("rendering gallery fragment", "error", err)
	}
}

func buildGalleryView(cfg Config, rows []dbImage, sortLiked bool) galleryView {
	v := galleryView{
		Title:         cfg.Site.Title,
		SiteTitle:     cfg.Site.Title,
		Description:   cfg.Site.Description,
		OGTitle:       cfg.Site.Title,
		OGDescription: cfg.Site.Description,
		SortLiked:     sortLiked,
	}
	if len(rows) > galleryPageSize {
		v.HasMore = true
		rows = rows[:galleryPageSize]
	}
	for i := range rows {
		v.Cards = append(v.Cards, galleryCardFromImage(cfg, &rows[i]))
	}
	if v.HasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		if sortLiked {
			// The row's net score (likes − dislikes, matching the
			// SQL sort key) is the cursor's first component — the
			// hydrator ran inside the query functions precisely so
			// this computes from the row's own tallies.
			v.NextCursor = formatLikedKeysetCursor(last.LikeCount-last.DislikeCount, last.CreatedAt, last.ID)
		} else {
			v.NextCursor = formatKeysetCursor(last.CreatedAt, last.ID)
		}
	}
	return v
}

// galleryCardFromImage builds the shared card shape from one row.
// Callers layer search-specific presentation (snippet parts, the
// enhanced-column prompt preview for enhanced-matched hits) on top.
func galleryCardFromImage(cfg Config, img *dbImage) galleryCard {
	created := img.CreatedAt
	rfc3339 := created
	if t, ok := parseDBTime(created); ok {
		rfc3339 = t.UTC().Format(time.RFC3339)
	}
	card := galleryCard{
		ID:             img.ID,
		ThumbURL:       "/" + img.ID + "/t/small",
		OrigURL:        "/" + img.ID + "/orig/" + url.PathEscape(img.Filename),
		PromptSnippet:  clampSnippet(img.OriginalPrompt, cfg.Search.SnippetChars),
		Timestamp:      created + " UTC",
		CreatedRFC3339: rfc3339,
		ThumbPending:   img.ThumbStatus == thumbStatusPending,
		ThumbFailed:    img.ThumbStatus == thumbStatusFailed,
		LikeCount:      img.LikeCount,
		DislikeCount:   img.DislikeCount,
	}
	card.TopReactions, card.MoreReactions = topCardReactions(cfg, img.Reactions)
	return card
}

// formatKeysetCursor builds the plan's cursor wire format:
// "YYYY-MM-DD HH:MM:SS~<id>" (URL-encoded as one component by callers).
func formatKeysetCursor(createdAt, id string) string {
	return createdAt + "~" + id
}

// parseKeysetCursor validates and splits a cursor; LastIndex guards
// against ids ever containing '~' (they cannot today: [0-9A-Za-z]{7}).
func parseKeysetCursor(s string) (createdAt, id string, ok bool) {
	i := strings.LastIndexByte(s, '~')
	if i <= 0 || i >= len(s)-1 {
		return "", "", false
	}
	createdAt, id = s[:i], s[i+1:]
	if _, ok := parseDBTime(createdAt); !ok {
		return "", "", false
	}
	if !validImageID(id) {
		return "", "", false
	}
	return createdAt, id, true
}

// formatLikedKeysetCursor builds the liked-sort cursor wire format:
// "<score>~YYYY-MM-DD HH:MM:SS[.mmm]~<id>". The score is the mutable
// first component of the (score, created_at, id) keyset — see
// dbGetGalleryPageLiked's mutable-column note. It can be NEGATIVE
// (likes − dislikes), which strconv.Itoa/Atoi both round-trip fine.
func formatLikedKeysetCursor(count int, createdAt, id string) string {
	return strconv.Itoa(count) + "~" + createdAt + "~" + id
}

// parseLikedKeysetCursor validates and splits a liked-sort cursor.
// Exactly three '~'-free parts: an optionally-negative score (net
// likes − dislikes — negative totals are legal in this sort),
// parseable timestamp, valid id. A default-mode cursor (2 parts) is
// rejected — the modes must never silently cross-read each other's
// cursors.
func parseLikedKeysetCursor(s string) (count int, createdAt, id string, ok bool) {
	parts := strings.Split(s, "~")
	if len(parts) != 3 {
		return 0, "", "", false
	}
	n, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, "", "", false
	}
	if _, ok := parseDBTime(parts[1]); !ok {
		return 0, "", "", false
	}
	if !validImageID(parts[2]) {
		return 0, "", "", false
	}
	return n, parts[1], parts[2], true
}

// gallerySortLiked reads the gallery's sort param: exactly "liked"
// selects the liked sort; anything else (absent, unknown) is the
// default newest sort. Strict matching keeps the URL contract small
// and typo-proof rather than aliasing prefixes.
func gallerySortLiked(r *http.Request) bool {
	return r.URL.Query().Get("sort") == "liked"
}

// fullscreenParam reads the /latest page's fullscreen mode param:
// exactly fs=1 selects the mode — the same strict one-spelling
// discipline as gallerySortLiked (a typo or fs=true can never
// half-enter the mode, and the mode survives the swap reload verbatim
// because the URL carries it).
func fullscreenParam(r *http.Request) bool {
	return r.URL.Query().Get("fs") == "1"
}

// likedSortQS is the details-page spelling of the gallery's sort
// context: "" (default mode) or "?sort=liked" (entered from the
// top-rated gallery). The SAME strict vocabulary as gallerySortLiked,
// one source of truth.
//
// DESIGN NOTE (top-rated navigation context, Nov 2026 — user request
// via .tell: the "<- gallery" back link must return to the top-rated
// page when the image was entered from there). The context rides the
// details URL itself as ?sort=liked: top-rated cards set it, and the
// details page then renders it into every same-page navigation (back
// link, chevrons, vote/reaction form actions) so browsing, no-JS
// toggles, reloads, and shared URLs all preserve it. It is
// navigation state, NOT image identity: og:url, copy-link, download,
// and open-file never carry it, and default-mode or search-entry
// pages render exactly the bare markup they always did. Client-built
// details URLs (image.js's live chevron reveal, rebuilt reaction
// chips) derive the same suffix from location.search.
func likedSortQS(r *http.Request) string {
	if gallerySortLiked(r) {
		return "?sort=liked"
	}
	return ""
}

// clampSnippet truncates to maxRunes (including the ellipsis) so gallery
// cards stay one-liner-ish regardless of prompt length.
func clampSnippet(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

// detailsTitleMaxRunes caps the details page's browser <title> (owner
// request, Sep 2026: the title is the image's prompt, not the site
// name + id). clampSnippet counts the ellipsis inside the cap, so a
// truncated title is exactly 60 runes.
const detailsTitleMaxRunes = 60

// buildDetailsTitle composes the details page's browser <title>:
// the original prompt, falling back to the enhanced prompt, falling
// back to the public id (imported/legacy rows can carry neither — a
// browser tab must never get an empty title). Each candidate is
// whitespace-COLLAPSED BEFORE the emptiness comparison
// (collapse-then-compare): a whitespace-only original must not shadow
// a real enhanced prompt, so the chain is collapsed-original non-empty
// → use it; else collapsed-enhanced non-empty → use it; else id.
// Collapsing (newlines and whitespace runs to single spaces —
// strings.Fields also drops leading/trailing whitespace) happens
// before the clamp too, so a multi-line prompt can't wedge the
// one-line <title> element; the clamp is rune-counted (via
// clampSnippet), so a cut never lands mid-rune. No id suffix, no site
// name, no separator — the prompt text alone. HTML-safety is left to
// html/template's auto-escaping; this returns raw text by design.
func buildDetailsTitle(img *dbImage) string {
	original := strings.Join(strings.Fields(img.OriginalPrompt), " ")
	if original != "" {
		return clampSnippet(original, detailsTitleMaxRunes)
	}
	enhanced := strings.Join(strings.Fields(img.EnhancedPrompt), " ")
	if enhanced != "" {
		return clampSnippet(enhanced, detailsTitleMaxRunes)
	}
	return img.ID
}

// workflowJSONMaxRunes bounds the workflow JSON rendered into the
// details page's <pre> viewer. Real ComfyUI graphs are a few KB; the
// bound exists only so a pathological row (or a hand-crafted upload)
// can't ship a multi-megabyte HTML page. Generous (128 KiB of runes)
// so no legitimate graph ever trips it. The raw bytes are not lost:
// the full graph stays embedded in the orig file's EXIF, downloadable
// via /<id>/orig/<filename>.
const workflowJSONMaxRunes = 128 << 10

// workflowJSONTruncationMarker mirrors img-mcp's prompt-note marker
// style: visually distinct, greppable.
const workflowJSONTruncationMarker = "\n…[truncated]"

// clampWorkflowJSON caps the rendered workflow JSON at
// workflowJSONMaxRunes runes, appending the truncation marker when it
// had to cut. Rune-counted so the cut always lands on a rune boundary.
func clampWorkflowJSON(s string) string {
	if len(s) <= workflowJSONMaxRunes {
		// Fast path: rune count is always <= byte count, so a
		// short-enough byte length needs no rune walk.
		return s
	}
	r := []rune(s)
	if len(r) <= workflowJSONMaxRunes {
		return s
	}
	return string(r[:workflowJSONMaxRunes]) + workflowJSONTruncationMarker
}

type paramRow struct {
	Label string
	Value string
	Copy  bool
	Mono  bool
}

type loraView struct {
	Name     string
	Strength string
}

type imageView struct {
	// Title is the browser <title>: the whitespace-collapsed,
	// rune-clamped prompt (original → enhanced → public id fallback).
	// Owner request (Sep 2026): no id suffix, no site name, no
	// separator — just the prompt text ("get rid of the id in the
	// title entirely nobody uses it"). Built by buildDetailsTitle.
	Title string
	ID    string

	Filename       string
	CreatedAt      string
	OriginalPrompt string
	OrigURL        string
	// AbsOrigURL is the absolute direct link handed to the copy-link
	// button (the page URL's scheme+host + orig path).
	AbsOrigURL string

	EnhancedPrompt  string
	EnhancedDiffers bool
	Reasoning       string
	NegativePrompt  string

	ParamRows []paramRow

	JobID             string
	WorkflowName      string
	ProvenanceChannel string

	WorkflowJSON string

	// ImgWidth/ImgHeight carry the row's stored dims for the fit-state
	// box's inline style (aspect-ratio + max-width pair — layout-shift
	// guard before the original bytes finish loading). Zero = dims
	// unknown (columns NULL until graph extraction at upload or the
	// thumb worker's decode backfill fills them) — the template then
	// renders the .nodims auto-sizing fallback instead.
	ImgWidth  int
	ImgHeight int

	HasPrev bool
	PrevID  string
	HasNext bool
	NextID  string

	// LikeCount/DislikeCount are the image's total tallies;
	// LikedByYou/DislikedByYou are the rendering visitor's stance
	// (server-rendered from the liker cookie so the buttons paint
	// correctly with JS disabled — exactly one can be set, the votes
	// are mutually exclusive). The JS enhancement keeps them fresh
	// after toggles and image-liked SSE.
	LikeCount     int
	DislikeCount  int
	LikedByYou    bool
	DislikedByYou bool

	// ReactionButtons is the details-page chip data: one entry per
	// tally key with a non-zero count, in the ONE true chip order
	// (count desc, emojiLess ties — the image.js rebuild produces the
	// same order). ReactionsEnabled says the feature is on (the open
	// button renders even with zero reactions); OverflowChips counts
	// keys elided by the maxDetailChips abuse bound ("+N" note).
	ReactionButtons  []reactionButton
	ReactionsEnabled bool
	OverflowChips    int

	// LastEvent is the SSE stream position captured at render time —
	// same replay-cursor contract as galleryView.LastEvent (nil = no
	// hub). Matters on this page for the live next-button: an image-new
	// published in the render→subscribe gap would otherwise never
	// reveal the chevron (image.js only reacts to events it receives).
	LastEvent *uint64

	// OpenGraph (M7): og:title is the clamped original prompt (filename
	// fallback), og:description the params summary, og:image an
	// ABSOLUTE display-thumb URL (orig URL when the thumb isn't ready —
	// pending serves only placeholder bytes and failed 404s, so orig is
	// the richer unfurl either way), og:url the absolute page URL.
	// Absolute because unfurlers (Discord, etc.) resolve og:image
	// against og:url at best and drop relative URLs at worst.
	OGTitle       string
	OGDescription string
	OGImageURL    string
	OGPageURL     string

	// AtEnd marks "viewing the newest image" — no prev (newer)
	// neighbor exists, so live arrivals can only ever extend this
	// page's navigation; image.js keys its SSE subscription off
	// data-at-end. Naming note: this is the end in ARRIVAL order,
	// which the plan's prose calls "next is null"; in this
	// codebase's keyset naming the arrival direction is prev
	// (newer) — see handleNeighbors.
	AtEnd bool

	// LiveLatest marks the /latest page: image.js's swap wiring keys
	// on the rendered data-live-latest attribute — on image-new the
	// page reloads into the new newest image (debounced) instead of
	// revealing the prev chevron, and on image-hidden of THIS image it
	// advances. Only handleLatestPage sets it; ordinary details pages
	// render nothing (functionally identical markup — the inert fs CSS
	// block and conditional whitespace are the only diff).
	LiveLatest bool

	// Fullscreen marks the /latest page's display mode (?fs=1): the
	// viewer becomes the whole page (body class "fs" + the fs CSS
	// block), the details chrome, zoom overlay, and inline script are
	// not shipped, and a plain-link exit replaces them. The state
	// lives in the URL so it survives the live-swap reload and is
	// bookmarkable for an always-on display. Only handleLatestPage
	// sets it; ordinary details pages render nothing (functionally
	// identical markup — the inert fs CSS block and conditional
	// whitespace are the only diff).
	Fullscreen bool

	// SortQS is the top-rated navigation context ("" or
	// "?sort=liked" — see likedSortQS): set by handleImagePage from
	// the request, rendered into the back link, both chevrons, and
	// every form action so navigation out of a top-rated-entered
	// page stays in mode. Bare entry renders "" and the markup is
	// byte-identical to the pre-context templates.
	SortQS string
}

// buildImageView assembles the template view from a row plus its keyset
// neighbors (prev = newer, next = older). Display formatting (humanized
// sizes, lora strings, param rows) happens here so the template stays
// logic-free and everything untrusted flows through auto-escaping only.
// The browser title comes from the row's prompt, so no Config is needed
// here (og fields clamp from the row too; the site title no longer
// appears anywhere on this page).
func buildImageView(img *dbImage, prev, next *dbImage, absBase string) imageView {
	v := imageView{
		Title:          buildDetailsTitle(img),
		ID:             img.ID,
		Filename:       img.Filename,
		CreatedAt:      img.CreatedAt,
		OriginalPrompt: img.OriginalPrompt,
		OrigURL:        "/" + img.ID + "/orig/" + url.PathEscape(img.Filename),
		AbsOrigURL:     absBase + "/" + img.ID + "/orig/" + url.PathEscape(img.Filename),
		EnhancedPrompt: img.EnhancedPrompt,
		Reasoning:      img.Reasoning,
		NegativePrompt: img.NegativePrompt,
		JobID:          ptrValue(img.JobID),
		WorkflowName:   ptrValue(img.WorkflowName),
		WorkflowJSON:   clampWorkflowJSON(img.WorkflowJSON),
	}
	// Main-image dims: positive only when the row carries BOTH — the
	// template renders the aspect-ratio/max-width pair on the fit-state
	// box or not at all (a lone dim would bake a wrong aspect ratio
	// into the reserved space).
	if img.Width != nil && img.Height != nil && *img.Width > 0 && *img.Height > 0 {
		v.ImgWidth, v.ImgHeight = *img.Width, *img.Height
	}
	v.EnhancedDiffers = v.EnhancedPrompt != "" && v.EnhancedPrompt != v.OriginalPrompt

	if n := ptrValue(img.Network); n != "" {
		v.ProvenanceChannel = n
	}
	if c := ptrValue(img.Channel); c != "" {
		if v.ProvenanceChannel != "" {
			v.ProvenanceChannel += " "
		}
		v.ProvenanceChannel += c
	}
	if nk := ptrValue(img.Nick); nk != "" {
		if v.ProvenanceChannel != "" {
			v.ProvenanceChannel += " "
		}
		v.ProvenanceChannel += "by " + nk
	}

	v.ParamRows = buildParamRows(img)

	// OpenGraph fields (M7). absBase is the site-aware base (the safe
	// site's base_url on the safe host; otherwise configured
	// server.base_url, else request-derived — the exact rules the
	// upload response uses), so all absolute URLs on the page —
	// copy-link included — agree on the host.
	v.OGTitle = clampSnippet(img.OriginalPrompt, ogTitleMaxChars)
	if v.OGTitle == "" {
		v.OGTitle = clampSnippet(img.Filename, ogTitleMaxChars)
	}
	v.OGDescription = buildOGDescription(img)
	v.OGPageURL = absBase + "/" + img.ID
	if img.ThumbStatus == thumbStatusReady {
		v.OGImageURL = absBase + "/" + img.ID + "/t/display"
	} else {
		// pending/failed: /t/display serves only a tiny placeholder
		// (pending) or 404s (failed) — a poor unfurl either way, so
		// the original bytes always serve.
		v.OGImageURL = v.AbsOrigURL
	}

	if prev != nil {
		v.HasPrev, v.PrevID = true, prev.ID
	}
	if next != nil {
		v.HasNext, v.NextID = true, next.ID
	}
	v.AtEnd = prev == nil
	return v
}

func buildParamRows(img *dbImage) []paramRow {
	var rows []paramRow
	add := func(label, value string, copy, mono bool) {
		if value != "" {
			rows = append(rows, paramRow{Label: label, Value: value, Copy: copy, Mono: mono})
		}
	}
	if img.Seed != nil {
		add("seed", strconv.FormatInt(*img.Seed, 10), true, true)
	}
	if img.Steps != nil {
		add("steps", strconv.Itoa(*img.Steps), false, true)
	}
	if img.Cfg != nil {
		add("cfg", trimFloat(*img.Cfg), false, true)
	}
	if img.Denoise != nil {
		add("denoise", trimFloat(*img.Denoise), false, true)
	}
	add("sampler", joinNonEmpty(ptrValue(img.Sampler), ptrValue(img.Scheduler), "/"), false, true)
	if img.Width != nil && img.Height != nil {
		add("dimensions", strconv.Itoa(*img.Width)+"\u00d7"+strconv.Itoa(*img.Height)+" px", false, true)
	}
	add("file size", humanizeBytes(img.SizeBytes), false, false)
	add("format", img.MimeType, false, true)
	add("model (unet)", ptrValue(img.ModelUnet), false, true)
	add("model (clip)", ptrValue(img.ModelClip), false, true)
	add("model (vae)", ptrValue(img.ModelVae), false, true)
	for _, l := range parseLoras(img.Loras) {
		row := l.Name
		if l.Strength != "" {
			row += " (" + l.Strength + ")"
		}
		add("lora", row, false, true)
	}
	return rows
}

// OpenGraph clamp sizes. og:title at ~80 chars keeps link previews
// one-or-two-line; og:description is a params summary, not prose, so
// the clamp only guards against absurd model-name strings.
const (
	ogTitleMaxChars       = 80
	ogDescriptionMaxChars = 200
)

// buildOGDescription composes the details page's og:description params
// summary — "<workflow> · <WxH> · <unet model>" — from whatever the row
// carries, dropping missing pieces and clamping the join. Empty pieces
// can't happen (each guard checks the field), and a fully-empty row
// yields "" (unfurlers fall back to page text on their own).
func buildOGDescription(img *dbImage) string {
	var parts []string
	if wf := ptrValue(img.WorkflowName); wf != "" {
		parts = append(parts, wf)
	}
	if img.Width != nil && img.Height != nil {
		parts = append(parts, strconv.Itoa(*img.Width)+"\u00d7"+strconv.Itoa(*img.Height))
	}
	if m := ptrValue(img.ModelUnet); m != "" {
		parts = append(parts, m)
	}
	return clampSnippet(strings.Join(parts, " \u00b7 "), ogDescriptionMaxChars)
}

func joinNonEmpty(a, b, sep string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + sep + b
	}
}

func trimFloat(f float64) string {
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func humanizeBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func parseLoras(lorasJSON *string) []loraView {
	if lorasJSON == nil || *lorasJSON == "" {
		return nil
	}
	var entries []struct {
		Name     string   `json:"name"`
		Strength *float64 `json:"strength"`
	}
	if err := json.Unmarshal([]byte(*lorasJSON), &entries); err != nil {
		return nil
	}
	out := make([]loraView, 0, len(entries))
	for _, e := range entries {
		v := loraView{Name: e.Name}
		if e.Strength != nil {
			v.Strength = trimFloat(*e.Strength)
		}
		out = append(out, v)
	}
	return out
}

func (a *App) handleImagePage(w http.ResponseWriter, r *http.Request, id string) {
	if !validImageID(id) {
		http.NotFound(w, r)
		return
	}
	// Site resolution first: the row lookup, the visibility 404 below,
	// and both neighbor queries all belong to the site this request's
	// Host selects.
	sc := a.resolveSite(r)
	// SSE cursor capture — BEFORE every DB read (row lookup and the
	// neighbor queries below), same overlap-safe/gap-unsafe ordering as
	// handleGalleryPage: an event between capture and query can double
	// up (page + replay, deduped or simply re-revealing the chevron),
	// one between query and capture would be lost to both.
	lastEvent, hasHub := a.renderEventCursor()
	img, ok := a.lookupImage(w, r, id)
	if !ok {
		return
	}
	if img.Hidden {
		http.Error(w, "gone", http.StatusGone)
		return
	}
	if !siteCanSee(sc, img) {
		// Invisible on this site's host = indistinguishable from an
		// unknown id on the wire: plain 404, no existence hint. The
		// same id serves normally on the default host.
		http.NotFound(w, r)
		return
	}

	// Server-rendered keyset neighbors: prev = newer, next = older,
	// both hidden- and site-filtered (a safe-host chevron must never
	// navigate into an image invisible there). Failures degrade to
	// missing links (page still renders); NoRows is the normal
	// end-of-gallery case.
	prev, err := dbGetNewerImageFn(a.db, img.CreatedAt, img.ID, sc)
	if err != nil {
		logger.Error("neighbor lookup failed", "id", id, "dir", "prev", "error", err)
		prev = nil
	}
	next, err := dbGetOlderImageFn(a.db, img.CreatedAt, img.ID, sc)
	if err != nil {
		logger.Error("neighbor lookup failed", "id", id, "dir", "next", "error", err)
		next = nil
	}

	view := buildImageView(img, prev, next, a.absBaseForSite(sc, r))
	// Top-rated navigation context: set BEFORE the template renders
	// (back link, chevrons, form actions all read it — see SortQS).
	view.SortQS = likedSortQS(r)
	a.attachVoteAndReactionState(r, img, &view)
	if hasHub {
		view.LastEvent = &lastEvent
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// HTML stays no-cache for liveness (the live next-button arrives with
	// the SSE milestone).
	w.Header().Set("Cache-Control", "no-cache")
	if err := imageTemplate.Execute(w, view); err != nil {
		logger.Error("rendering image page", "id", id, "error", err)
	}
}

// attachVoteAndReactionState loads the interactive-vote state onto an
// imageView: like/dislike tallies plus the rendering visitor's stance
// (from the liker cookie — page GETs never mint one), and the reaction
// chips in the one true chip order with the abuse cap. Shared by
// handleImagePage and handleLatestPage so both renderings paint the
// buttons identically. Failures DEGRADE (counts zero, no chips): the
// row was just fetched by the caller, so an error is drift, not a
// miss, and a page with the image but stale vote chrome beats no page.
func (a *App) attachVoteAndReactionState(r *http.Request, img *dbImage, view *imageView) {
	id := img.ID
	// Vote state: counts always, the visitor's own stance when they
	// carry a liker cookie. ErrNoRows is benign drift (the row
	// vanished between the caller's lookup and this query — no hard
	// deletes exist, so a tripwire log would only add noise); anything
	// else is real.
	token, _ := likeTokenFromRequest(r)
	likes, dislikes, myVote, err := dbGetVoteState(a.db, img.ID, token)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			logger.Error("vote state lookup failed", "id", id, "error", err)
		}
	} else {
		view.LikeCount, view.DislikeCount = likes, dislikes
		view.LikedByYou, view.DislikedByYou = myVote == voteLike, myVote == voteDislike
	}
	// Reaction state. The CHIPS render every tally key with count>0
	// in the same order the JS rebuild uses (count desc, emojiLess
	// codepoint ties), so a live update never reshuffles what the
	// server painted. The picker-open button renders whenever the
	// feature is on (even with zero reactions). Errors degrade to "no
	// reactions", same as the vote block.
	view.ReactionsEnabled = a.getConfig().Reactions.reactionsEnabled()
	if !view.ReactionsEnabled {
		return
	}
	tally, mine, err := dbGetReactionState(a.db, img.ID, token)
	if err != nil {
		logger.Error("reaction state lookup failed", "id", id, "error", err)
		return
	}
	view.ReactionButtons = make([]reactionButton, 0, len(tally))
	for emoji, n := range tally {
		if n > 0 {
			view.ReactionButtons = append(view.ReactionButtons,
				reactionButton{Emoji: emoji, Count: n, Mine: mine[emoji]})
		}
	}
	// The one true chip order: count desc, codepoint ties — exactly
	// what image.js's rebuild produces from a tally.
	sort.Slice(view.ReactionButtons, func(i, j int) bool {
		bi, bj := view.ReactionButtons[i], view.ReactionButtons[j]
		if bi.Count != bj.Count {
			return bi.Count > bj.Count
		}
		return emojiLess(bi.Emoji, bj.Emoji)
	})
	// Abuse bound: cap the rendered row (any-emoji keys have no
	// configured set to bound them). Elided keys stay removable via a
	// PicMo re-pick; see maxDetailChips.
	if len(view.ReactionButtons) > maxDetailChips {
		view.OverflowChips = len(view.ReactionButtons) - maxDetailChips
		view.ReactionButtons = view.ReactionButtons[:maxDetailChips]
	}
}

// handleLatestPage renders GET /latest — the details-page rendering of
// the single newest VISIBLE image on the requesting site, with live
// swap wiring: body[data-live-latest] tells image.js that on
// image-new the page reloads into the new newest image (a reload, not
// a DOM morph — every binding in image.js is boot-time, and a fresh
// server render re-establishes votes, reactions, zoom, and keyboard
// nav with zero re-init code; arrivals are minutes apart, so the
// reload cost is irrelevant) and that image-hidden of the CURRENT
// image advances the page instead of stranding it on a gone row.
//
// Cursor ordering (capture BEFORE the DB query) is the same
// overlap-safe/gap-unsafe discipline as handleGalleryPage: an event
// between capture and query lands in both the rendered page and the
// replay window (harmless — the swap's reload is idempotent against
// what's already rendered), while one between query and capture would
// be lost to both. An event racing the query only means the page
// renders the PREVIOUS newest image for the ~1.5s debounce window —
// the replayed image-new event then swaps it.
//
// prev (newer) is deliberately NOT queried: the row IS the newest, so
// prev is nil by definition; a row inserted between the query and the
// render is covered by the replayed event, not a chevron. The
// older-direction chevron (next) renders like the details page's.
func (a *App) handleLatestPage(w http.ResponseWriter, r *http.Request) {
	sc := a.resolveSite(r)
	lastEvent, hasHub := a.renderEventCursor()
	img, err := dbGetLatestImage(a.db, sc)
	if err != nil {
		logger.Error("latest page query failed", "error", err)
		http.Error(w, "lookup failure", http.StatusInternalServerError)
		return
	}
	if img == nil {
		// No visible rows on this site (fresh site, or everything
		// hidden): the friendly empty state, still live — the cursor
		// embeds so the first image-new reaches the page and the
		// client reloads into it.
		a.renderLatestEmpty(w, hasHub, lastEvent)
		return
	}

	next, err := dbGetOlderImageFn(a.db, img.CreatedAt, img.ID, sc)
	if err != nil {
		logger.Error("neighbor lookup failed", "id", img.ID, "dir", "next", "error", err)
		next = nil
	}

	view := buildImageView(img, nil, next, a.absBaseForSite(sc, r))
	view.LiveLatest = true
	// Fullscreen display mode: the URL carries it, so the swap reload
	// re-renders in-mode and a bookmarked /latest?fs=1 opens directly.
	view.Fullscreen = fullscreenParam(r)
	if !view.Fullscreen {
		// The fs variant renders no vote/reaction chrome — skip the
		// two state queries whose data it would never display.
		a.attachVoteAndReactionState(r, img, &view)
	}
	if hasHub {
		view.LastEvent = &lastEvent
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// no-cache: live content — the page's whole purpose is to be the
	// current newest image.
	w.Header().Set("Cache-Control", "no-cache")
	if err := imageTemplate.Execute(w, view); err != nil {
		logger.Error("rendering latest page", "id", img.ID, "error", err)
	}
}

// latestEmptyView is the /latest empty-state view: the site identity
// lines (display + OpenGraph pairs, galleryView's shape) plus the SSE
// replay cursor (nil = no hub attached). Deliberately its own tiny
// type (not galleryView) so the empty template's contract stays
// obvious and free of dead fields.
type latestEmptyView struct {
	Title         string
	Description   string
	OGTitle       string
	OGDescription string
	LastEvent     *uint64
}

// renderLatestEmpty writes the /latest empty-state page.
func (a *App) renderLatestEmpty(w http.ResponseWriter, hasHub bool, lastEvent uint64) {
	cfg := a.getConfig()
	var cursor *uint64
	if hasHub {
		cursor = &lastEvent
	}
	view := latestEmptyView{
		Title:         cfg.Site.Title,
		Description:   cfg.Site.Description,
		OGTitle:       cfg.Site.Title,
		OGDescription: cfg.Site.Description,
		LastEvent:     cursor,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	if err := latestEmptyTemplate.Execute(w, view); err != nil {
		logger.Error("rendering latest empty page", "error", err)
	}
}

// absBaseForSite builds the absolute base for the page-embedded
// absolute links (copy-link button, og:image, og:url): the safe
// site's base_url on the safe host, otherwise the same rules the
// upload response uses — configured server.base_url, else derived
// from the request — so every absolute URL a details page ships
// agrees on the host (and a link copied on the safe host stays a
// safe-host link).
func (a *App) absBaseForSite(sc siteCtx, r *http.Request) string {
	cfg := a.getConfig()
	if sc.Safe && cfg.SafeSite != nil {
		if base := strings.TrimRight(cfg.SafeSite.BaseURL, "/"); base != "" {
			return base
		}
		// Unreachable in production: config validation requires
		// safe_site.base_url whenever [safe_site] exists, and
		// resolveSite only sets Safe=true upon seeing that section. A
		// hot-reload that drops [safe_site] between resolution and
		// here degrades to the default-site base instead of
		// dereferencing a nil section.
	}
	if cfgBase := strings.TrimRight(cfg.Server.BaseURL, "/"); cfgBase != "" {
		return cfgBase
	}
	return deriveBaseURL(r)
}
