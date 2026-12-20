// image.js: fullscreen click-to-zoom overlay on the main image, the
// vote + reaction toggle enhancements (fetch-based like/dislike/
// emoji over the server-rendered forms), live like/dislike/reaction
// count updates, live reveal of the arrival-direction chevron, and
// keyboard navigation on the image details page — plus, when the page
// is /latest (body[data-live-latest]), the live swap into each new
// arrival and the fullscreen display-mode toggle.
//
// The server renders a complete page for no-JS users (fit-state main
// image in its aspect box, static chevrons OUTSIDE the image, "open
// file" anchor, and the zoom overlay markup hidden); this module only
// ADDS what render time couldn't know: opening/closing the overlay
// (class flips only — the overlay's contain sizing is pure CSS, no
// dimension math) and, when the page was rendered as the newest image
// (body[data-at-end], i.e. no prev/newer neighbor existed yet), the
// live chevron — on image-new it fetches /api/images/<id>/neighbors
// once and fades in the chevron pointing at the newcomer.
//
// Direction note: new arrivals are always NEWER than the current
// image, and newer is the prev (left) chevron in this site's keyset
// naming (prev=newer, next=older — see the neighbors API). The plan's
// prose calls the revealed affordance "the next button" because the
// newcomer is the next thing to look at in arrival order; the element
// it maps to here is #nav-prev.
"use strict";

import { connect } from "./sse.js";

const NEIGHBORS_DEBOUNCE_MS = 300;

// sortQS is the top-rated navigation context on the details URL
// ("" or "?sort=liked" — set by top-rated gallery cards, server-side
// twin likedSortQS in pages.go). Every client-built URL that targets
// another details page (or posts back to this one) must append it, or
// that one click drops the context the back link depends on: the
// live-revealed chevron, the JS-rebuilt reaction chips' formActions,
// and the PicMo pick POST. Derived from the page URL with the same
// strict "liked" vocabulary — never a referrer (empty on reloads, new
// tabs, and some browsers).
const sortQS = new URLSearchParams(location.search).get("sort") === "liked" ? "?sort=liked" : "";

export function boot() {
	const viewer = document.querySelector(".viewer");
	const currentID = document.body.dataset.imageId;
	if (!viewer || !currentID) return;

	// Keyboard nav (←/→/n/p, modifier- and input-guarded), migrated
	// from the page's M2 inline script: the elements are looked up at
	// KEYSTROKE time, so a live-revealed chevron's href is picked up —
	// inline closed-over vars could never see an element created after
	// parse. While the zoom overlay is open, arrow/p/n nav is
	// suppressed (the overlay covers the page; Esc is its dismissal
	// key) so a stray ← behind the backdrop doesn't navigate away.
	document.addEventListener("keydown", (e) => {
		if (e.ctrlKey || e.metaKey || e.altKey) return;
		const t = e.target;
		if (t && /INPUT|TEXTAREA|SELECT/.test(t.tagName)) return;
		if (t && t.isContentEditable) return;
		const overlay = document.getElementById("zoom-overlay");
		if (overlay && overlay.classList.contains("open")) return;
		if (e.key === "ArrowLeft" || e.key === "p") {
			const prev = document.getElementById("nav-prev");
			if (prev) window.location.href = prev.href;
		} else if (e.key === "ArrowRight" || e.key === "n") {
			const next = document.getElementById("nav-next");
			if (next) window.location.href = next.href;
		}
	});

	// ---- /latest page: live swap + fullscreen display mode ----
	// Everything in this section keys on body[data-live-latest],
	// which only the /latest handler renders; ordinary details pages
	// take the null branches and behave exactly as before.
	const liveLatest = document.body.dataset.liveLatest === "true";
	const LATEST_SWAP_DEBOUNCE_MS = 1500;
	let latestSwapTimer = null;
	let latestSwapPending = false;

	// swapToLatest reloads the page into the new newest image. A
	// RELOAD, not a DOM morph: every binding in this module is
	// boot-time (votes, PicMo, zoom, keyboard nav), and a fresh
	// server render re-establishes them all with zero re-init code —
	// arrivals are minutes apart, so the reload cost is irrelevant.
	// A visitor with the zoom overlay OPEN keeps their image: the
	// swap defers (latestSwapPending) until the overlay closes, whose
	// close paths call maybeFlushLatestSwap. In fs display mode there
	// is no overlay at all, so the swap fires immediately.
	function swapToLatest() {
		latestSwapTimer = null;
		const overlayEl = document.getElementById("zoom-overlay");
		if (overlayEl && overlayEl.classList.contains("open")) {
			latestSwapPending = true;
			return;
		}
		location.reload();
	}

	// Bursts (multi-image jobs) coalesce into one reload; the reload
	// re-queries, so the page lands on the burst's LAST image.
	function scheduleLatestSwap() {
		if (latestSwapTimer) clearTimeout(latestSwapTimer);
		latestSwapTimer = setTimeout(swapToLatest, LATEST_SWAP_DEBOUNCE_MS);
	}

	function maybeFlushLatestSwap() {
		if (!latestSwapPending) return;
		latestSwapPending = false;
		location.reload();
	}

	// Fullscreen display mode: the URL (/latest?fs=1) is the state —
	// it survives the swap reload and is bookmarkable for an
	// always-on display. The server renders both modes' affordances
	// as plain links (#fs-enter / #fs-exit) so no-JS visitors
	// navigate between them. TWO DOM variants exist:
	//   - the normal page: full chrome + zoom-toggle, with the fs
	//     display img and the exit link pre-rendered hidden;
	//   - the server-rendered fs page: lean (no chrome, no
	//     zoom-toggle), both elements visible.
	// setFullscreen flips the NORMAL variant in place — the body class
	// AND the hidden attributes: the class alone cannot promote the
	// zoom-toggle button (its inline 85vh cap and aspect-ratio survive
	// any class-scoped rule), so the toggle hides it and reveals the
	// uncapped .fs-img, and hides nav/main so nothing paints over or
	// tabs into the display. From the LEAN variant there is no normal
	// DOM in the page to restore, so leaving is a navigation. The
	// native Fullscreen API is layered on top where available;
	// entering needs a user gesture — the click IS one; a page-load
	// ?fs=1 cannot auto-request it, which is why the CSS mode is the
	// real fullscreen and native is the bonus layer.
	const navEl = document.querySelector("nav.topnav");
	const mainEl = document.querySelector("main");
	function setFullscreen(on) {
		if (!on && !zoomToggle) {
			// Server-rendered fs variant: no chrome in the page to
			// restore — leave the mode by navigating.
			location.href = "/latest";
			return;
		}
		history.replaceState(null, "", on ? "/latest?fs=1" : "/latest");
		document.body.classList.toggle("fs", on);
		if (on) {
			if (navEl) navEl.hidden = true;
			if (mainEl) mainEl.hidden = true;
			if (zoomToggle) zoomToggle.hidden = true;
			if (fsImg) fsImg.hidden = false;
			if (fsExit) fsExit.hidden = false;
			const root = document.documentElement;
			if (root.requestFullscreen) {
				const p = root.requestFullscreen();
				if (p && p.catch) p.catch(() => {});
			}
		} else {
			if (navEl) navEl.hidden = false;
			if (mainEl) mainEl.hidden = false;
			if (zoomToggle) zoomToggle.hidden = false;
			if (fsImg) fsImg.hidden = true;
			if (fsExit) fsExit.hidden = true;
			if (document.fullscreenElement && document.exitFullscreen) {
				const p = document.exitFullscreen();
				if (p && p.catch) p.catch(() => {});
			}
		}
	}

	const fsToggle = document.getElementById("fs-enter");
	const fsExit = document.getElementById("fs-exit");
	const fsImg = document.querySelector(".fs-img");
	if (fsToggle) fsToggle.addEventListener("click", (e) => {
		e.preventDefault();
		setFullscreen(true);
	});
	if (fsExit) fsExit.addEventListener("click", (e) => {
		e.preventDefault();
		setFullscreen(false);
	});
	// Esc exits the CSS-only mode (native fullscreen exits emit
	// fullscreenchange, handled below — with the browser's own Esc
	// already leaving native). Not routed through the nav listener's
	// input/modifier guards: Esc is an explicit dismissal.
	document.addEventListener("keydown", (e) => {
		if (e.key === "Escape" && document.body.classList.contains("fs")) setFullscreen(false);
	});
	// The browser leaving native fullscreen (its own Esc): on the
	// TOGGLED normal page that leaves the mode too (the class and the
	// native state never disagree); on the server-rendered fs page the
	// display STAYS — the user only left native, and the CSS mode is
	// that page's whole purpose.
	document.addEventListener("fullscreenchange", () => {
		if (document.fullscreenElement) return;
		if (!document.body.classList.contains("fs")) return;
		if (zoomToggle) setFullscreen(false);
	});
	// Clicking the display image toggles native browser fullscreen —
	// the one thing CSS mode cannot give itself. The image is already
	// viewport-filling either way.
	if (fsImg) fsImg.addEventListener("click", () => {
		if (document.fullscreenElement && document.exitFullscreen) {
			const p = document.exitFullscreen();
			if (p && p.catch) p.catch(() => {});
		} else {
			const root = document.documentElement;
			if (root.requestFullscreen) {
				const p = root.requestFullscreen();
				if (p && p.catch) p.catch(() => {});
			}
		}
	});

	// ---- Fullscreen zoom overlay (owner redesign, Sep 2026) ----
	// The overlay element is server-rendered and ships with the hidden
	// attribute (display: none for no-JS UAs — the CSS block's first
	// rule re-asserts [hidden] because the author display: flex would
	// otherwise override the UA rule). JS's entire job is class and
	// attribute flips: .open on the overlay fades it in (opacity does
	// the animating; visibility flips with 0s duration on open and 0s
	// delayed-to-fade-end on close — see the CSS comment for why that
	// asymmetry is load-bearing for the focus below), zoom-open
	// on <body> locks page scroll behind the fixed backdrop, and
	// aria-expanded on the toggle mirrors the state. Sizing inside the	// overlay is pure CSS (width/height 100% + object-fit: contain —
	// large images shrink, small ones scale up, both letterbox); there
	// is deliberately NO measurement math: the 2fedc24 zoom computed
	// scale against the viewer's on-screen box, so small images only
	// ever grew to box size, never screen size, and the whole
	// natural-size classification apparatus (pan branch, inline
	// sizing, load-time re-classification) existed only to feed it.
	const zoomToggle = document.getElementById("zoom-toggle");
	const overlay = document.getElementById("zoom-overlay");
	if (zoomToggle && overlay) {
		const closeBtn = document.getElementById("zoom-close");
		const zimg = overlay.querySelector("img");
		// Unlock the CSS state machine: from here on visibility is
		// class-owned (hidden attr gone), so the fade transition can
		// run in both directions without display juggling.
		overlay.removeAttribute("hidden");

		const isOpen = () => overlay.classList.contains("open");

		function setOpen(on) {
			overlay.classList.toggle("open", on);
			document.body.classList.toggle("zoom-open", on);
			zoomToggle.setAttribute("aria-expanded", on ? "true" : "false");
			if (!on) {
				resetGestureZoom();
				// A deferred /latest swap (image-new arrived while the
				// visitor was zoomed) fires now that they are done.
				maybeFlushLatestSwap();
			}
			// Focus: into the dialog on open (the close button — the
			// one tabbable control inside), back to the toggle on
			// close. The open-path focus waits one rAF because the
			// class flip and a synchronous focus() share a task —
			// focusability is checked against computed style, which
			// has not yet picked up the .open class at that instant.
			// This is only sound because the CSS transitions
			// visibility with 0s duration on OPEN (instant flip at the
			// first recalc): an animated visibility keeps computing
			// hidden at transition progress 0, and browser review
			// showed even a rAF callback can land inside that window,
			// silently dropping the focus under default motion
			// settings. On close the toggle is focused synchronously
			// (it never transitions — always visible), so the return
			// focus lands exactly as designed, and the isOpen() guard
			// keeps a fast open→close from stealing focus back to a
			// mid-fade ✕. No full focus trap: Esc, any click, and the
			// close button all dismiss, which covers keyboard exit.
			if (on) {
				if (closeBtn) {
					requestAnimationFrame(() => {
						if (isOpen()) closeBtn.focus();
					});
				}
			} else {
				zoomToggle.focus();
			}
		}

		// ---- Touch magnification (mobile audit #5) ----
		// The overlay's contain-fit renders the image at ~1× of its
		// fit state on phones, and touch has neither the zoom-out
		// cursor hint nor Esc — the overlay was a same-size picture
		// you could only dismiss. This layer adds the gestures a phone
		// user expects, ALL via pointer events on the overlay:
		//   double-tap → 2× zoom centered on the tap point
		//   drag (zoomed) → pan, clamped so the image never leaves
		//   pinch (two pointers) → continuous 1–8×, anchored under the
		//     fingers; lifting one finger continues as a pan
		//   single tap (zoomed) → reset to 1×
		//   single tap (not zoomed) → close, DELAYED one double-tap
		//     window (~330ms) so the second tap of a double-tap can
		//     cancel it
		// Mouse keeps its old contract (any left press closes; drag
		// while zoomed pans instead), and keyboard ✕ activation still
		// closes through the click listener's e.detail === 0 branch.
		// touch-action: none on the overlay/img (CSS) is what keeps
		// the browser from claiming the moves for page panning.
		//
		// Transform model: the img element (width/height 100% of the
		// overlay content box) carries
		// translate(x,y) scale(s) with transform-origin 0 0, so
		// element point e lands at x + e*s. Panning math therefore
		// works in element coordinates; clamping uses the letterboxed
		// PAINTED rect (contain fit of naturalWidth/Height inside the
		// content box) so the image, not the letterbox, is what stays
		// under the viewport.
		const z = { s: 1, x: 0, y: 0 };
		let gesture = null; // active touch/mouse gesture (see pointerdown)
		const pointers = new Map(); // pointerId -> last client position
		let pendingClose = null; // single-tap close timer (double-tap window)
		let suppressClickUntil = 0; // gesture-produced clicks (expiry-dated)
		let lastTap = { t: 0, x: 0, y: 0 };
		// A tap that reset the zoom consumes the NEXT tap, but only
		// inside the double-tap window (tapAfterResetAt + DBL_TAP_MS —
		// the same duration and performance.now() clock the double-tap
		// detector uses): the classic lightbox contract is that a
		// double-tap while zoomed zooms OUT (first tap resets, second
		// tap is its partner) — without the consumption rule, the
		// partner tap armed the single-tap close timer and a
		// pinch-then-double-tap dismissed the overlay entirely; without
		// the time bound, a tap-to-close made seconds after a zoom-out
		// hit the stale consumed flag and died as a no-op.
		let tapAfterResetAt = 0;
		const MAX_SCALE = 8;
		const TAP_SLOP = 8; // px of movement before a press stops being a tap
		const DBL_TAP_MS = 320;
		const DBL_TAP_RADIUS = 48;

		// baseBox measures the img's UNTRANSFORMED geometry (overlay
		// content box + the contain-fit painted rect inside it),
		// independent of the current transform — the overlay itself is
		// never transformed. x0/y0 are the content box's client-space
		// origin; pointer client coords minus them are element coords.
		function baseBox() {
			const o = overlay.getBoundingClientRect();
			const cs = getComputedStyle(overlay);
			const pl = parseFloat(cs.paddingLeft) || 0;
			const pt = parseFloat(cs.paddingTop) || 0;
			const w = o.width - pl - (parseFloat(cs.paddingRight) || 0);
			const h = o.height - pt - (parseFloat(cs.paddingBottom) || 0);
			const nw = zimg.naturalWidth || w;
			const nh = zimg.naturalHeight || h;
			const fit = Math.min(w / nw, h / nh);
			const dw = nw * fit;
			const dh = nh * fit;
			return { x0: o.left + pl, y0: o.top + pt, w, h, ox: (w - dw) / 2, oy: (h - dh) / 2, dw, dh };
		}

		function applyZoom() {
			zimg.style.transformOrigin = "0 0";
			zimg.style.transform = z.s === 1 ? "" : "translate(" + z.x + "px, " + z.y + "px) scale(" + z.s + ")";
			overlay.classList.toggle("zoomed", z.s > 1);
		}

		// clampT bounds the pan so the scaled PAINTED rect cannot leave
		// the viewport while it is larger than it (an axis where it is
		// smaller centers the element — the painting is centered in the
		// element, so it centers on screen).
		function clampT(b) {
			if (z.s <= 1) {
				z.s = 1;
				z.x = 0;
				z.y = 0;
				return;
			}
			if (b.dw * z.s <= b.w) z.x = (b.w - b.w * z.s) / 2;
			else z.x = Math.min(Math.max(z.x, b.w - z.s * (b.ox + b.dw)), -z.s * b.ox);
			if (b.dh * z.s <= b.h) z.y = (b.h - b.h * z.s) / 2;
			else z.y = Math.min(Math.max(z.y, b.h - z.s * (b.oy + b.dh)), -z.s * b.oy);
		}

		// zoomTo scales to s1 keeping the viewport point (cx, cy)
		// pinned: the element coordinate under it stays under it.
		function zoomTo(cx, cy, s1, b) {
			const ex = (cx - b.x0 - z.x) / z.s;
			const ey = (cy - b.y0 - z.y) / z.s;
			z.s = s1;
			z.x = cx - b.x0 - ex * s1;
			z.y = cy - b.y0 - ey * s1;
			clampT(b);
			applyZoom();
		}

		function resetGestureZoom() {
			z.s = 1;
			z.x = 0;
			z.y = 0;
			gesture = null;
			pointers.clear();
			tapAfterResetAt = 0;
			if (pendingClose) {
				clearTimeout(pendingClose);
				pendingClose = null;
			}
			lastTap = { t: 0, x: 0, y: 0 };
			applyZoom();
		}

		function dist(ax, ay, bx, by) {
			return Math.hypot(ax - bx, ay - by);
		}

		overlay.addEventListener("pointerdown", (e) => {
			if (!isOpen()) return;
			// Capture per pointer so moves/ups keep targeting the
			// overlay even outside it (multi-pointer safe: capture is
			// keyed by pointerId).
			try {
				overlay.setPointerCapture(e.pointerId);
			} catch {
				/* pointer already gone: the subsequent up is a no-op */
			}
			pointers.set(e.pointerId, { x: e.clientX, y: e.clientY });
			if (pointers.size === 1) {
				// A new press cancels any single-tap close still inside
				// the double-tap window — either this press is the
				// double-tap's second tap, or a fresh interaction that
				// should not race the timer.
				if (pendingClose) {
					clearTimeout(pendingClose);
					pendingClose = null;
				}
				gesture = { kind: "tap", startX: e.clientX, startY: e.clientY, base: baseBox() };
			} else if (pointers.size === 2) {
				// Second finger: a pinch, never a delayed close.
				if (pendingClose) {
					clearTimeout(pendingClose);
					pendingClose = null;
				}
				const [p1, p2] = [...pointers.values()];
				const b = (gesture && gesture.base) || baseBox();
				// Anchor: the element coordinate under the initial
				// midpoint stays under the moving midpoint.
				const anchor = {
					x: ((p1.x + p2.x) / 2 - b.x0 - z.x) / z.s,
					y: ((p1.y + p2.y) / 2 - b.y0 - z.y) / z.s,
				};
				gesture = { kind: "pinch", d0: dist(p1.x, p1.y, p2.x, p2.y) || 1, s0: z.s, anchor, base: b };
			}
		});

		overlay.addEventListener("pointermove", (e) => {
			if (!pointers.has(e.pointerId) || !gesture) return;
			pointers.set(e.pointerId, { x: e.clientX, y: e.clientY });
			if (gesture.kind === "tap") {
				if (dist(e.clientX, e.clientY, gesture.startX, gesture.startY) > TAP_SLOP) {
					// Past the slop it is a drag: panning (and cursor
					// feedback) only mean anything while zoomed; an
					// unzoomed drag is a dead gesture (no close on up).
					gesture.kind = z.s > 1 ? "pan" : "drag";
					gesture.panFrom = { x: e.clientX, y: e.clientY };
					if (gesture.kind === "pan") overlay.classList.add("dragging");
				}
				return;
			}
			if (gesture.kind === "pan") {
				z.x += e.clientX - gesture.panFrom.x;
				z.y += e.clientY - gesture.panFrom.y;
				gesture.panFrom = { x: e.clientX, y: e.clientY };
				clampT(gesture.base);
				applyZoom();
				return;
			}
			if (gesture.kind === "pinch" && pointers.size >= 2) {
				const [p1, p2] = [...pointers.values()];
				const d = dist(p1.x, p1.y, p2.x, p2.y) || 1;
				const mx = (p1.x + p2.x) / 2;
				const my = (p1.y + p2.y) / 2;
				z.s = Math.min(MAX_SCALE, Math.max(1, gesture.s0 * (d / gesture.d0)));
				z.x = mx - gesture.base.x0 - gesture.anchor.x * z.s;
				z.y = my - gesture.base.y0 - gesture.anchor.y * z.s;
				clampT(gesture.base);
				applyZoom();
			}
		});

		function onPointerEnd(e, fromUp) {
			if (!pointers.has(e.pointerId)) return;
			const kind = gesture && gesture.kind;
			pointers.delete(e.pointerId);
			overlay.classList.remove("dragging");
			if (pointers.size === 1 && kind === "pinch") {
				// One finger lifted mid-pinch: continue as a pan with
				// the survivor, from its current position.
				const [p] = [...pointers.values()];
				gesture = { kind: "pan", panFrom: { x: p.x, y: p.y }, base: gesture.base };
				return;
			}
			if (pointers.size > 0) return;
			gesture = null;
			if (kind === "pinch" || kind === "pan" || kind === "drag") {
				// Consumed by the gesture layer; the compatibility
				// click the engine may still fire must not close.
				// Expiry-dated (not one-shot) so a click the engine
				// never fires cannot swallow a later real one.
				suppressClickUntil = performance.now() + 500;
				if (z.s <= 1) resetGestureZoom();
				return;
			}
			// pointercancel is the engine reclaiming the pointer (a
			// system gesture) — never reward it with a close.
			if (kind === "tap" && fromUp) handleTap(e);
		}

		overlay.addEventListener("pointerup", (e) => onPointerEnd(e, true));
		overlay.addEventListener("pointercancel", (e) => onPointerEnd(e, false));

		// Viewport geometry can change under an open overlay (phone
		// rotation, desktop window resize): a gesture's base snapshot
		// went stale mid-gesture, and every later clamp/pinch
		// computation bounded the pan against geometry that no longer
		// exists — worst case a zoomed image parked at a clamp extreme
		// before the change hangs off-screen after it. Refresh the
		// snapshot IN PLACE (no gesture restart: the pinch anchor lives
		// in element coordinates, which the box change does not
		// invalidate — only its x0/y0 origin mapping does) and re-clamp
		// the standing transform against the fresh box even when no
		// gesture is active. resize also fires for rotation in
		// Chromium; orientationchange is kept for engines where it
		// fires separately — a double-fire is harmless, clampT is a
		// pure bound.
		function refreshBaseBox() {
			if (!isOpen()) return;
			const b = baseBox();
			if (gesture && gesture.base) gesture.base = b;
			clampT(b);
			applyZoom();
		}
		window.addEventListener("resize", refreshBaseBox);
		window.addEventListener("orientationchange", refreshBaseBox);

		// hitClose: pointer capture retargets pointer events to the
		// overlay, so e.target cannot identify the ✕ — hit-test the
		// release point instead.
		function hitClose(cx, cy) {
			const el = document.elementFromPoint(cx, cy);
			return !!(el && el.closest && el.closest(".zoom-close"));
		}

		function handleTap(e) {
			if (!isOpen()) return;
			// The ✕ always closes, zoomed or not — a tap that only
			// reset the zoom would hide the one visible exit.
			if (hitClose(e.clientX, e.clientY)) {
				setOpen(false);
				lastTap = { t: 0, x: 0, y: 0 };
				return;
			}
			if (e.pointerType !== "touch") {
				// Mouse/pen tap: immediate close, no double-tap game.
				setOpen(false);
				return;
			}
			const now = performance.now();
			if (z.s > 1) {
				// Tap while zoomed: back to 1× (double-tap and ✕ exit
				// fully; pan readers get an easy un-zoom too). The
				// timestamp makes a rapid second tap (the double-tap
				// partner) purely a zoom-out instead of arming the
				// close timer — and expires with the same window, so a
				// much later tap-to-close is not eaten by a stale flag.
				resetGestureZoom();
				tapAfterResetAt = now;
				return;
			}
			if (tapAfterResetAt && now - tapAfterResetAt < DBL_TAP_MS) {
				// Partner tap of a zoom-out double-tap (inside the
				// window): consumed.
				tapAfterResetAt = 0;
				lastTap = { t: 0, x: 0, y: 0 };
				return;
			}
			const isDouble =
				now - lastTap.t < DBL_TAP_MS && dist(e.clientX, e.clientY, lastTap.x, lastTap.y) < DBL_TAP_RADIUS;
			lastTap = { t: now, x: e.clientX, y: e.clientY };
			if (isDouble) {
				lastTap = { t: 0, x: 0, y: 0 };
				zoomTo(e.clientX, e.clientY, 2, baseBox());
				return;
			}
			// Single tap: close after the double-tap window so a quick
			// second tap can cancel it and zoom instead.
			if (pendingClose) clearTimeout(pendingClose);
			pendingClose = setTimeout(() => {
				pendingClose = null;
				if (isOpen()) setOpen(false);
			}, DBL_TAP_MS + 10);
		}

		zoomToggle.addEventListener("click", () => setOpen(!isOpen()));

		// Keyboard activation of the ✕ (Enter/Space while focused)
		// closes here: e.detail === 0 marks non-pointer clicks. Mouse
		// and touch activations are fully owned by the pointer layer
		// above (touch needs the delayed-close window; mouse closes on
		// pointerup), so their compatibility click events are ignored.
		// The gesture suppression above must NEVER swallow the
		// detail === 0 branch: keyboard clicks are never
		// gesture-produced (no pan/pinch/drag dispatches one), and this
		// listener is the keyboard's ONLY close path — a Enter press
		// landing within 500ms after a pan would otherwise die as a
		// no-op.
		overlay.addEventListener("click", (e) => {
			if (e.detail !== 0 && performance.now() < suppressClickUntil) return;
			if (e.detail === 0 && isOpen()) setOpen(false);
		});

		// Esc exits zoom. Deliberately NOT routed through the nav
		// listener's input/modifier guards: Esc is an explicit
		// dismissal, never a typing key, and exiting zoom while focus
		// happens to sit in the search box costs nothing.
		document.addEventListener("keydown", (e) => {
			if (e.key === "Escape" && isOpen()) setOpen(false);
		});
	}

	// ---- Vote + reaction toggles (progressive enhancement over the forms) ----
	// The server renders the vote form (two submit buttons, like /
	// dislike) and the reaction form (one submit button per configured
	// emoji), each button carrying its own formaction; this layer
	// swaps the full round trip for a fetch + in-place update.
	// e.submitter says which button activated the submit (click OR
	// Enter — the browser reports the implicit-submission button, the
	// first one in the form). The Accept header is the ONLY thing
	// selecting the JSON path — the no-JS form POST sends default
	// Accepts and gets the 303 back here instead.
	//
	// ALL toggle buttons across BOTH forms disable during any in-flight
	// toggle: two cookieless POSTs racing would each mint their own
	// token and DOUBLE-vote (the Set-Cookie only lands with the first
	// response), and the orphan could never be retracted — the hazard
	// is shared because the identity is.
	const likeForm = document.querySelector("form.like-form");
	const reactForm = document.querySelector("form.react-form");
	const allToggleButtons = () =>
		Array.from(document.querySelectorAll("form.like-form button, form.react-form button"));
	const setTogglesDisabled = (on) => {
		for (const b of allToggleButtons()) b.disabled = on;
	};

	function enhanceToggleForm(form, applyResponse) {
		if (!form) return;
		form.addEventListener("submit", (e) => {
			e.preventDefault();
			const first = form.querySelector("button[type=submit]");
			const btn = e.submitter || first;
			setTogglesDisabled(true);
			fetch((btn && btn.formAction) || form.action, { method: "POST", headers: { Accept: "application/json" } })
				.then((resp) => {
					if (!resp.ok) throw new Error("HTTP " + resp.status);
					return resp.json();
				})
				.then((data) => applyResponse(data))
				.catch(() => {
					// Network or 5xx: degrade to the no-JS contract — a
					// real form POST navigates back with re-rendered state
					// (and carries the Set-Cookie either way). The
					// programmatic submit() uses the form's action, so point
					// it at the clicked button's endpoint first.
					if (btn && btn.formAction) form.action = btn.formAction;
					form.submit();
				})
				.finally(() => {
					setTogglesDisabled(false);
				});
		});
	}

	enhanceToggleForm(likeForm, (data) => {
		const likeBtn = document.getElementById("like-btn");
		const dislikeBtn = document.getElementById("dislike-btn");
		if (likeBtn) {
			likeBtn.classList.toggle("liked", !!data.liked);
			likeBtn.setAttribute("aria-pressed", data.liked ? "true" : "false");
			likeBtn.title = data.liked ? "unlike" : "like";
		}
		if (dislikeBtn) {
			dislikeBtn.classList.toggle("disliked", !!data.disliked);
			dislikeBtn.setAttribute("aria-pressed", data.disliked ? "true" : "false");
			dislikeBtn.title = data.disliked ? "remove dislike" : "dislike";
		}
		const lc = document.getElementById("like-count");
		if (lc && Number.isFinite(data.likes)) lc.textContent = String(data.likes);
		const dc = document.getElementById("dislike-count");
		if (dc && Number.isFinite(data.dislikes)) dc.textContent = String(data.dislikes);
	});

	// ---- Reaction row + full picker (details page) ----
	// ANY emoji is reactable. The server renders the row as EXISTING
	// reactions only (count>0 chips) plus an always-visible "＋ React"
	// button that opens the vendored full-catalog PicMo picker. A
	// toggle can move ANY emoji across the 0-boundary, so the JS layer
	// REBUILDS the chip row from full tallies instead of patching
	// counts.
	//
	// myReactions is the local visitor's holdings — seeded from the
	// server-rendered pressed chips (a held emoji always has count>=1,
	// so it always HAS a chip), replaced wholesale by the toggle
	// response's authoritative mine map, and used to keep pressed
	// states through SSE rebuilds (events never carry identity).
	//
	// maxDetailChips mirrors the server's constant (reactions.go):
	// the rendered chip row is bounded, with a "+N" note for the
	// elided tail.
	const maxDetailChips = 20;
	let myReactions = new Set(
		Array.from(document.querySelectorAll(".react-chip.reacted")).map((b) => b.dataset.emoji)
	);

	// emojiKeyLess: codepoint-lexicographic compare (matching Go's
	// emojiLess) so rebuild order is identical to the server's chip
	// order — count desc, then this on ties.
	function emojiKeyLess(a, b) {
		const ca = Array.from(a), cb = Array.from(b);
		const n = Math.min(ca.length, cb.length);
		for (let i = 0; i < n; i++) {
			if (ca[i] !== cb[i]) return ca[i] < cb[i];
		}
		return ca.length < cb.length;
	}

	function renderReactionRow(tally) {
		if (!reactForm) return;
		tally = tally || {};
		// Sorted keys: count desc, codepoint ties — server parity.
		const entries = Object.keys(tally)
			.filter((k) => Number.isFinite(tally[k]) && tally[k] > 0)
			.map((k) => [k, tally[k]]);
		entries.sort((a, b) => (b[1] - a[1]) || (emojiKeyLess(a[0], b[0]) ? -1 : 1));
		// Same abuse bound the server renders under (maxDetailChips):
		// elide the tail, note the count. Elided keys stay removable
		// via a PicMo re-pick (the POST toggles regardless of what
		// the UI showed).
		let overflow = 0;
		if (entries.length > maxDetailChips) {
			overflow = entries.length - maxDetailChips;
			entries.length = maxDetailChips;
		}
		// Drop the old chips + overflow note, keep the open button.
		for (const chip of Array.from(reactForm.querySelectorAll(".react-chip, .react-overflow"))) chip.remove();
		const anchor = document.getElementById("react-open");
		for (const [emoji, n] of entries) {
			const chip = document.createElement("button");
			chip.type = "submit";
			chip.className = "react-chip" + (myReactions.has(emoji) ? " reacted" : "");
			chip.dataset.emoji = emoji;
			chip.formAction = "/" + currentID + "/react/" + encodeURIComponent(emoji) + sortQS;
			chip.setAttribute("aria-pressed", myReactions.has(emoji) ? "true" : "false");
			chip.textContent = emoji + " ";
			const cnt = document.createElement("span");
			cnt.className = "react-count";
			cnt.dataset.emoji = emoji;
			cnt.textContent = String(n);
			chip.appendChild(cnt);
			reactForm.insertBefore(chip, anchor);
		}
		if (overflow > 0) {
			const note = document.createElement("span");
			note.className = "react-overflow";
			note.title = "more reactions";
			note.textContent = "+" + overflow;
			reactForm.insertBefore(note, anchor);
		}
	}

	function applyReactionResponse(data) {
		// {emoji, reacted, reactions, mine}: mine is the authoritative
		// full holdings map — replace the local set with it (not a
		// delta), then rebuild the row so 0<->1 boundary moves add/drop
		// chips. A pick closes the picker.
		if (data.mine) {
			myReactions = new Set(Object.keys(data.mine).filter((k) => data.mine[k]));
		} else if (data.emoji) {
			if (data.reacted) myReactions.add(data.emoji);
			else myReactions.delete(data.emoji);
		}
		renderReactionRow(data.reactions);
		hidePicmo();
	}

	enhanceToggleForm(reactForm, applyReactionResponse);

	// toggleReactionEmoji POSTs one emoji toggle (PicMo has no form
	// button to intercept — this is the same wire the forms use,
	// sharing the disable-all guard and the no-JS-equivalent fallback
	// shape).
	async function toggleReactionEmoji(emoji) {
		setTogglesDisabled(true);
		try {
			const resp = await fetch("/" + currentID + "/react/" + encodeURIComponent(emoji) + sortQS, {
				method: "POST",
				headers: { Accept: "application/json" },
			});
			if (!resp.ok) throw new Error("HTTP " + resp.status);
			applyReactionResponse(await resp.json());
		} catch {
			// Network/5xx: degrade toward the no-JS contract — a real
			// navigation back re-renders state (Set-Cookie rides either
			// way). PicMo picks cannot form-submit, so reload instead.
			location.reload();
		} finally {
			setTogglesDisabled(false);
		}
	}

	// Outside-click closes PicMo (the picker itself only closes via
	// its own interactions or a pick).
	document.addEventListener("click", (e) => {
		if (picmoPop && !picmoPop.hidden && !picmoPop.contains(e.target) && !e.target.closest("#react-open")) hidePicmo();
	});

	// ---- PicMo: vendored full-catalog picker (web/vendor/) ----
	// Lazy by construction: the module, its CSS, and the emojibase
	// dataset only load when the "＋ React" button is first clicked
	// (the button itself always renders — server-side, no JS needed
	// to see it). Data is fed via createPicker's emojiData+messages
	// options — the path that bypasses PicMo's internal CDN fetches,
	// so nothing phones home.
	let picmoPop = null;
	let picmoPicker = null;
	// picmoLoading serializes the first-open dataset load: the
	// "＋ React" button lives inside .react-form, so setTogglesDisabled(false)
	// from any OTHER toggle's finally would re-enable it mid-load,
	// and a second click racing the ~700KB fetch could create a
	// duplicate picker div with no close path. The promise — not the
	// disabled state — is the guard.
	let picmoLoading = null;
	function hidePicmo() {
		if (picmoPop) picmoPop.hidden = true;
	}
	const openBtn = document.getElementById("react-open");
	if (openBtn && reactForm) {
		openBtn.addEventListener("click", async () => {
			if (picmoPop && !picmoPop.hidden) {
				hidePicmo();
				return;
			}
			if (!picmoPop) {
				if (picmoLoading) {
					// Another click is already loading: wait for it, then
					// just show the (single) picker it created.
					await picmoLoading;
					if (!picmoPop) return; // that load failed
				} else {
					openBtn.disabled = true; // visual busy state only
					picmoLoading = loadPicmo();
					try {
						await picmoLoading;
					} finally {
						picmoLoading = null;
						openBtn.disabled = false;
					}
					if (!picmoPop) return; // load failed — chips still work
				}
			}
			picmoPop.hidden = false;
		});

		// loadPicmo imports the vendored picker + dataset exactly once
		// and creates the (single) picker instance; callers only toggle
		// its container's visibility.
		async function loadPicmo() {
			try {
				const [{ createPicker, darkTheme }, messages, emojiData] = await Promise.all([
					import("/static/vendor/picmo.js"),
					fetch("/static/vendor/emojibase-data/en/messages.json").then((r) => r.json()),
					fetch("/static/vendor/emojibase-data/en/data.json").then((r) => r.json()),
				]);
				const link = document.createElement("link");
				link.rel = "stylesheet";
				link.href = "/static/vendor/picmo.css";
				document.head.appendChild(link);
				picmoPop = document.createElement("div");
				picmoPop.id = "picmo-pop";
				picmoPop.hidden = true;
				reactForm.appendChild(picmoPop);
				picmoPicker = createPicker({
					rootElement: picmoPop,
					theme: darkTheme,
					messages,
					emojiData,
				});
				// PicMo 5 delivers picks as EVENTS, not a createPicker
				// option — onEmojiSelect does not exist in this
				// version (it is silently ignored), which is exactly
				// how "clicking any emoji does nothing" shipped. The
				// native renderer's payload is {emoji, hexcode, label}.
				picmoPicker.addEventListener("emoji:select", (selection) => {
					if (selection && selection.emoji) toggleReactionEmoji(selection.emoji);
				});
			} catch (err) {
				console.warn("imgsite: full emoji picker failed to load", err);
			}
		}
	}
	// ---- SSE: ONE stream for the whole page ----
	// image-liked keeps THIS image's tallies fresh when anyone votes,
	// image-reacted the same for reaction counts (the pressed states
	// are never touched — only the local visitor's own toggle owns
	// those). image-new drives the live prev-chevron
	// reveal, which only means anything at the newest end
	// (data-at-end); it is subscribed unconditionally anyway so the
	// count handler needs no second stream (each connect() is its
	// own EventSource and its own per-IP server slot). On /latest the
	// same event drives the swap instead (liveLatest wins before the
	// chevron branch: an arrival means "become the new latest", never
	// "reveal a chevron to it"), and image-hidden of the CURRENT
	// image advances the page so it never strands on a gone row.
	let fetchTimer = null;
	let revealed = false;
	connect(
		{
			"image-liked": (ev) => {
				if (!ev || ev.id !== currentID) return;
				const lc = document.getElementById("like-count");
				if (lc && Number.isFinite(ev.likes)) lc.textContent = String(ev.likes);
				const dc = document.getElementById("dislike-count");
				if (dc && Number.isFinite(ev.dislikes)) dc.textContent = String(ev.dislikes);
			},
			"image-reacted": (ev) => {
				// Full absolute tally: rebuild the chip row (counts
				// can cross the 0↔1 boundary for ANY emoji, and the
				// row only lists existing reactions). Pressed states
				// come from the local holdings set — never from the
				// event, which carries no identity.
				if (!ev || ev.id !== currentID || !ev.reactions) return;
				renderReactionRow(ev.reactions);
			},
			"image-new": () => {
				if (liveLatest) { scheduleLatestSwap(); return; }
				if (document.body.dataset.atEnd !== "true") return;
				if (revealed) return;
				// Bursts (multi-image jobs) debounce into one fetch.
				if (fetchTimer) clearTimeout(fetchTimer);
				fetchTimer = setTimeout(fetchNeighbors, NEIGHBORS_DEBOUNCE_MS);
			},
			"image-hidden": (ev) => {
				// /latest: the current image's hiding advances the
				// page to the new newest (unfiltered event — arrives
				// on every site, the reload re-queries under this
				// site's visibility rules).
				if (liveLatest && ev && ev.id === currentID) location.reload();
			},
			// Overflow / replay-gap recovery: full refetch is always correct.
			onReset: () => location.reload(),
		},
		{ since: document.body.dataset.lastEvent }
	);

	async function fetchNeighbors() {
		fetchTimer = null;
		if (revealed) return;
		try {
			const resp = await fetch(
				"/api/images/" + encodeURIComponent(currentID) + "/neighbors"
			);
			if (!resp.ok) return;
			const data = await resp.json();
			if (data && data.prev && data.prev.id) revealPrev(data.prev.id);
		} catch {
			// Transient fetch failure: the next image-new event retries
			// via the debounce above.
		}
	}

	function revealPrev(id) {
		revealed = true;
		if (document.getElementById("nav-prev")) return; // never duplicate
		const a = document.createElement("a");
		a.className = "chevron left";
		a.id = "nav-prev";
		a.href = "/" + id + sortQS;
		a.title = "newer (← / p)";
		a.textContent = "\u2039";
		// Reduced motion: skip the fade entirely and show the chevron
		// immediately (the transition itself is the motion).
		if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
			viewer.insertBefore(a, viewer.firstChild); // template order: prev chevron first
			return;
		}
		// Fade-in: start fully transparent, transition to opaque on the
		// next frame so the freshly-added element animates.
		a.style.opacity = "0";
		a.style.transition = "opacity 0.4s ease";
		viewer.insertBefore(a, viewer.firstChild); // template order: prev chevron first
		requestAnimationFrame(() => {
			a.style.opacity = "1";
		});
	}
}
