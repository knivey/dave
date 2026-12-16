# IRC Log Search & Chat-Turn Log Tools — Design

Date: 2026-12-14
Status: approved approach, spec stage

## Problem

Channel logs are stored (`irclog.go`: per-period SQLite files, written by
`LogWriter`) and retrieved by exactly one model-facing tool — the
`query_channel_logs` builtin in `generators.go` over the `logquery.go` core —
which is offered ONLY on ephemeral generator turns and can do one thing: return
the chronological transcript of a time range.

Three things are missing:

1. **Finding something.** "When did knivey mention the trigram index?" has no
   path: the model can only pull whole windows and hope the line is inside.
2. **Event-type questions.** "When did X quit?" and "What were the last
   topics?" are filtered listings, not transcripts. `QUIT`/`NICK` rows are
   network-scoped (empty `channel`) and today's channel predicate can never
   return them (documented as a limitation in `generators.toml`).
3. **Use from general chat commands.** Chat turns get no log tool at all, and
   none of the existing budget machinery is sized for them: a generator's
   `[name.log] max_tokens` defaults to 60000, which is fine for an ephemeral
   turn and far too much for a local model whose tool results are persisted
   into session history.

## Goals

- Substring search over logged message text with N lines of context before and
  after each match.
- Filtered listings by event type and nick, newest first, across all retained
  period files.
- Both log tools available on ordinary chat commands, opt-in per command.
- A layered guard so no single call — and no turn — can put a huge amount of
  log text in front of a local model: bounded rows fetched, bounded tokens per
  call, bounded tokens per turn, truncation always disclosed in the result.
- Fast unbounded ("all time") searches via an FTS5 trigram index maintained by
  the writer, with correct (scan-based) results at every moment, including
  before a pre-existing file has been indexed.

## Owner decisions (locked)

| Question | Decision |
|---|---|
| Where it lives | dave builtins over the same period files and `logquery.go` core — no MCP server process |
| Scope | Current channel plus network-scoped rows (`QUIT`/`NICK`); no cross-channel search |
| Index | FTS5 trigram, committed to without a benchmark (owner call) |
| Exposure on chat turns | Opt-in per chat command (`logtools = true`) |
| Tool surface | Two tools: transcript + search. `context` is a tool argument under a configured hard cap, with a configured default (10) since the Dec 16 2026 amendment |

## Non-goals

- Cross-channel or cross-network search; relevance ranking (results are
  newest-first, never scored).
- Offering `search_channel_logs` to generator turns.
- A normalized (formatting-stripped) search column — see Known limitations.
- Row deletion (and therefore delete/update triggers on the index).
- Snapshotting the new knobs into `session_settings` (provenance only).
- Any change to postgres support: IRC logs are SQLite-only period files.

## Background the design relies on

- `LogWriter.openDB` is the only place a period file's schema is created
  (`AutoMigrate` + two `CREATE INDEX IF NOT EXISTS`). The writer opens only the
  CURRENT period file; older files are never opened for writing.
- Readers use their own short-lived handles (`openLogReadHandle`, WAL,
  `busy_timeout(5000)`); the writer's single connection also uses
  `busy_timeout(5000)` and drops a batch (error log) when an insert transaction
  cannot get the lock in time. `busy_timeout` covers lock WAITS only — it is
  never consulted for a stranded read-to-write upgrade (`SQLITE_BUSY_SNAPSHOT`),
  which is why every period-file writer begins its transactions `IMMEDIATE`
  (§3).
- `irc_logs.id` is `INTEGER PRIMARY KEY AUTOINCREMENT`: monotonic per file, and
  usable as the FTS5 `content_rowid`.
- `schema_meta (key, value)` exists in every period file ("for future
  migrations").
- The bundled driver (modernc.org/sqlite v1.49.1 via glebarez/sqlite v1.11.0)
  includes FTS5 and the trigram tokenizer: `imgsite` runs exactly this pattern
  in production (`images_substring_fts`, migration 002), pinned by
  `TestBundledSQLiteTrigramSupport`, `TestTier3TrigramPrefilterPlan` and
  `TestTier3TrigramCaseFolding`.
- FTS5 trigram contract (sqlite.org/fts5.html §4.3.4): a quoted string in a
  MATCH expression is a phrase of 3-code-point windows — i.e. a substring test;
  strings shorter than 3 code points match nothing; matching is case-insensitive
  by default (`case_sensitive=0`), with no diacritic folding by default.
  Inside a quoted FTS5 string every byte except `"` is literal; `"` is escaped
  by doubling.
- `toolDefsForConfig(cfg)` is the single assembly point for a non-ephemeral
  turn's tool list and is also what `/tokencount` and the compaction trigger
  log count.
- Logs are never deleted automatically; retention is the admin deleting files.

## Design

### 1. Log scope (both tools)

A row is in scope for a turn when:

```sql
network = ? AND channel IN (<scope set>)
```

The scope set is the channel's raw spelling (as relayed in the triggering
event, `e.Params[0]`) and its casemapped form — the pair `fetchChannelLogFrom`
already matches — plus the empty string whenever the event filter includes
`QUIT` or `NICK`. Empty-channel rows exist only for those two commands, so this
is equivalent to `channel IN (raw, norm) OR channel = ''` while giving the
planner a single `IN` constraint: network-scoped rows appear exactly when the
event filter asks for those commands and never otherwise. The predicate is
uniform across the transcript and search paths; for every existing generator
config whose `events` exclude QUIT/NICK (the default set does) the result set
is unchanged, and a config that lists QUIT/NICK now gets those rows instead of
the documented nothing.

When the raw spelling is unknown (empty), or equals the normalized one, only
the normalized value is in the set.

### 2. Search index — per period file

Created by the writer in `LogWriter.openDB`, after the existing indexes:

```sql
CREATE VIRTUAL TABLE IF NOT EXISTS irc_logs_fts USING fts5(
    message, content='irc_logs', content_rowid='id', tokenize='trigram');
CREATE TRIGGER IF NOT EXISTS irc_logs_fts_ai AFTER INSERT ON irc_logs BEGIN
    INSERT INTO irc_logs_fts(rowid, message) VALUES (new.id, new.message);
END;
```

- External-content table: only the index is stored; the text stays in
  `irc_logs`. Options are the trigram defaults, identical to imgsite.
- Insert trigger only. Logs are append-only. A comment at the trigger states
  that any future row-delete feature must add the external-content delete
  trigger (and an update trigger) BEFORE shipping, or the index goes stale.
- **Completion marker.** A `schema_meta` row `search_index = trigram-v1` means
  "every row in this file with `id <= MAX(id) at marker time` is indexed, and
  the trigger covers the rest" — i.e. the file's index is complete. The marker
  is the ONLY thing that lets the search path use the index.
- `ensureLogSearchIndex(db) (created bool, err error)` runs the two statements
  above (`CREATE VIRTUAL TABLE IF NOT EXISTS`: the writer's `openDB` and the
  backfill's clean slate both touch the live period file on the first boot
  after the upgrade, and a concurrent create by the other must be a no-op,
  not an error). When it created the table and `irc_logs` is empty (a
  brand-new period file), it writes the marker immediately: the file is born
  indexed. When it created the table and rows exist (a pre-existing file), it
  writes nothing — the backfill owns that file. `created` is advisory: it
  gates only that born-marked write, which is right in every interleaving
  (an empty file gets the marker, a non-empty one does not).

Readers never write. An unmarked file is searched without the index (§4).

### 3. Boot backfill

`initLogWriter` starts one background goroutine (registered with `wg`,
cancelled by `stopLogWriter()` — which `shutdown()` calls before `wg.Wait()`).
The worker function is also callable synchronously; tests never depend on the
goroutine.

For each file in the log directory named `<YYYY>.db` or `<YYYY-MM>.db`, oldest
key first — the live period file LAST (see "Oldest file first" below):

1. Open with its own handle (same WAL + `busy_timeout` pragmas as the writer,
   plus `_txlock=immediate` — see "One transaction" below). A file without an
   `irc_logs` table is skipped with a WARN.
2. Marker present → close, next.
3. Otherwise: **clean slate — ONE transaction, begun `IMMEDIATE`**: drop the
   trigger and the table if present, take the snapshot `maxID = MAX(id)`, then
   `ensureLogSearchIndex` to create both, and commit. No other connection can
   observe an intermediate state, and because the write lock is held from
   `BEGIN` to commit, no writer insert can land between the snapshot and the
   trigger going live. An interrupted earlier attempt may have left a partial
   index; recreating guarantees the file is indexed exactly once without
   needing to trust anything about the partial state.
4. Copy rows in chunks of 2000 ids (`WHERE id > last AND id <= maxID ORDER BY
   id LIMIT 2000`), each chunk one transaction with a multi-row `INSERT` into
   `irc_logs_fts(rowid, message)`. Check the cancel context between chunks; on
   cancellation close the handle and leave the file unmarked.
5. Write the marker. Close.

Why this shape:

- **Serialized in-process: a per-file write mutex.** The first implementation
  relied on SQLite's `busy_timeout` to arbitrate between the writer and the
  backfill, on the claim that chunks keep each lock hold short. Long
  saturated runs disproved the claim: FTS5 segment merges execute INSIDE the
  chunk transaction and can hold the write lock for seconds (measured cycles
  of 5–18s; one 2000-row chunk INSERT at 26.3s at about a million rows), so
  the writer's `BEGIN IMMEDIATE` timed out at exactly 5s and its batch was
  lost — about one batch per 3,000–4,000 — and a 2-second flush is always
  pending in production. A longer backfill timeout (60s) only prolonged the
  exposure (it let the backfill finish instead of starving, at the writer's
  expense). The fix is structural: the only two writers to a period file are
  `LogWriter` and the backfill, both in this process, so they never contend
  for SQLite's lock at all — a mutex per file (keyed by path, so the writer
  never waits on an OLDER file's merges) is held by `writeBatch` around its
  batch transaction and by the backfill around each of its transactions (the
  clean slate, every chunk, the marker write). A merge of any length now
  pauses the writer's goroutine — its channel buffer absorbs the pause —
  instead of killing a batch. Measured: 0 of 791 batches lost, worst writer
  stall 1.48s, under the same saturated writer and a full 1.1M-row backfill.
  `_txlock=immediate` stays on both handles for any foreign or future writer,
  and both keep `busy_timeout(5000)`.
- **Chunked, never a whole-file `'rebuild'`** — for the reasons that survive.
  A whole-file rebuild would do all of its merging in one transaction, so the
  writer's stall would be the entire rebuild; chunks bound the writer's stall
  to one chunk plus its merge, and give cancellation its granularity (a
  cancelled run loses at most the current chunk's work). Chunking does NOT
  bound the lock hold — see the previous bullet.
- **Oldest file first, the live period file last.** Same total work. The live
  file is the only one that contends with the writer, and at boot the writer
  is busiest (connect and replay bursts — a soju bouncer's backlog is logged
  on connect), so the uncontended older files go first and let that burst
  drain. `logPeriodFiles` itself stays newest-first (the search walk depends
  on that order); only the backfill iterates the other way.
- **One transaction, begun `IMMEDIATE` — on both writers.** The clean slate
  was first built as two autocommit `DROP`s and a recreate, with the writer's
  transactions left deferred. Both were wrong, and the first implementation
  MEASURED it: 120 of 400 writer batches lost in a boot race between the
  writer's first `openDB` + first batch and the backfill's clean slate (88×
  `SQLITE_BUSY_SNAPSHOT`, 32× `SQLITE_BUSY`). Two mechanisms. (a) Between the
  two DROPs the writer's `openDB` could recreate the trigger; the next DROP
  then removed its table, and the writer's next INSERT fired a trigger with no
  table. (b) A deferred transaction is no protection: leading no-op DROPs take
  no lock, and FTS5 virtual tables connect lazily — the first statement that
  fires the trigger opens a read transaction, so a deferred first write that
  fires it is a read-to-write upgrade, and SQLite returns `SQLITE_BUSY_SNAPSHOT`
  for a stranded upgrade WITHOUT consulting the busy handler. So both
  period-file writers — the backfill's handle and `LogWriter.openDB` — begin
  every transaction `IMMEDIATE` (`_txlock=immediate`): the write lock is taken
  at `BEGIN`, where the busy handler does apply, and everything a transaction
  does afterwards happens under it. The writer's transactions are pure writes,
  so nothing changes for them but the moment the lock is taken. Readers never
  write, so they are untouched. After the fix: 0 of 1000.
- **Exactly once, by construction.** Rows at or below `maxID` are indexed by
  the backfill; rows above it by the trigger. The snapshot is taken inside the
  clean-slate transaction BEFORE the trigger is recreated, under the write
  lock, so no row can be both trigger-indexed and backfilled (taking it after
  the recreate left exactly that hole: a row inserted in between had
  `id <= maxID` and was indexed twice), and ids are monotonic, so the two
  populations cannot overlap. Pinned with FTS5's `'integrity-check'` command
  in the presence of a concurrent writer.
- **Crash-safe.** A restart mid-backfill finds no marker and redoes that file
  from a clean slate.
- **Correctness never waits.** Until a file is marked, searches on it use the
  plain scan: slower, same rows. Nothing returns "no results" because an index
  is still being built.

The backfill runs once per file, ever. After the first boot following the
upgrade, every period file is marked, new period files are born marked, and
the worker finds nothing to do.

### 4. Matching semantics (query → SQL)

`searchChannelLog(ctx, dir, network, channelRaw, channelNorm, spec, model, now)`
walks period files **newest first**, checking `ctx` before the walk and again
before each file (a cancelled walk returns no partial result), and, per file,
runs one of two statement shapes. The FILTER shape — ranged searches, and every unmarked/short-term scan:

```sql
SELECT * FROM irc_logs
WHERE network = ?
  AND channel IN ?                          -- the scope set (§1)
  AND command IN ?
  AND created_at <= ?                      -- always
  AND created_at >= ?                      -- only when the range has a start
  AND nick = ? COLLATE NOCASE              -- only when nick is given
  AND message LIKE ? ESCAPE '\'            -- only when query is given
  AND id IN (SELECT rowid FROM irc_logs_fts
             WHERE irc_logs_fts MATCH ?)   -- only when indexed AND len(query) >= 3
ORDER BY created_at DESC, id DESC
LIMIT ?
```

The DRIVEN shape — an ALL-TIME search on a marked file (the one search with no
other bound; `logSearchDrivenQuery`):

```sql
WITH hits AS MATERIALIZED (
    SELECT rowid FROM irc_logs_fts WHERE irc_logs_fts MATCH ?
)
SELECT l.* FROM hits CROSS JOIN irc_logs l ON l.id = hits.rowid
WHERE l.network = ? AND l.channel IN ? AND l.command IN ? AND l.created_at <= ?
  AND l.nick = ? COLLATE NOCASE            -- only when nick is given
  AND l.message LIKE ? ESCAPE '\'
ORDER BY l.created_at DESC, l.id DESC
LIMIT ?
```

- **Why two shapes (measured, final whole-branch review).** dave never runs
  `ANALYZE` on a period file, so the planner has no statistics — and for the
  filter shape it drives from `idx_irc_logs_channel_time`, using the FTS result
  only as a passive filter (`CREATE BLOOM FILTER` in the plan): it still reads
  every index entry of the channel in the file. Measured on a 300k-row
  one-channel file, rare all-time term, best of 5: a 357 ms LIKE scan, 71 ms
  with the conjunct — the 5× its filter spared the LIKE, a fraction of what
  the index can do — and **2.1 ms** once the all-time case DROVE from the
  index. `CROSS JOIN` fixes the join order (SQLite never reorders one), so
  the plan no longer depends on statistics; `AS MATERIALIZED` computes the
  hit set once. The driven plan is pinned by its JOIN ORDER (`SEARCH l USING
  INTEGER PRIMARY KEY (rowid=?)` — `irc_logs` reached by ONE primary-key
  lookup per hit, a line only the hit set driving can produce; no bloom
  filter, no channel-index line), because a plan that merely consults the
  index cannot say which side drives. The trade: the driven form costs its
  hit count (3.2–4.4 µs per hit — 132 ms at 30k hits, 957 ms at 300k on
  that file) where a scan stops at its first `limit` hits, so a COMMON term
  searched all-time is slower than before (bounded by one file per call —
  the walk stops once `limit` hits are collected). Ranged searches keep the
  filter shape: the range bounds the walk.

- **LIKE is the semantic definition** (imgsite's rule): ASCII case-insensitive
  substring, with `\`, `%` and `_` in the term escaped. The trigram conjunct is
  an accelerator that narrows the candidate ids; it never widens or changes the
  result. The same rows come back from an indexed file, an unmarked file, and a
  scan.
- **MATCH expression**: the term wrapped as one quoted FTS5 string with
  embedded `"` doubled — `"` + replace(query, `"`, `""`) + `"`. Quoting is what
  keeps URLs, `a:b`, `NEAR(`, `AND` and stray operators literal.
- **Terms under 3 code points cannot use the index** and an unbounded scan for
  a 2-character term across every retained file is exactly the slow path the
  index exists to avoid. They are accepted only with an explicit range
  (`window`, or `from`/`to`); otherwise the tool errors (§5).
- A term containing a NUL byte is rejected before any SQL.
- `nick` uses `COLLATE NOCASE` (ASCII case-insensitive) against the stored raw
  nick.
- `events` names are validated against `knownLogEvents`; an unknown name is an
  error listing the valid ones.
- The walk stops as soon as `limit` hits are collected, which is what makes an
  all-time search cheap: it usually ends in the newest file. Each file's
  `LIMIT` is `limit` minus the hits already collected, so a search never
  fetches more than `limit` rows in total. The walk takes the turn's context,
  checks it before it starts and before each file, and returns no partial
  result once it is cancelled — `^stop` interrupts a search between files.

**Context lines.** For each channel-scoped hit (a row with a non-empty
channel), up to `context` rows before and after it **in log position** are
fetched from the same file:

```sql
-- the nearest n in-scope rows BEFORE the hit (the "after" side is the mirror image)
SELECT * FROM irc_logs NOT INDEXED
WHERE id > ? AND id < ? AND network = ? AND channel = ? AND command IN ?
ORDER BY id DESC LIMIT ?
```

- Two directional walks over the rowid window `hit.id ± 2000`, each `LIMIT`ed
  to the rows actually requested: the `context` nearest before and the
  `context` nearest after the hit.
- `NOT INDEXED` is load-bearing. Without statistics (dave never runs `ANALYZE`
  on a period file) the planner prefers `idx_irc_logs_channel_time` plus a
  temp-B-tree sort for this shape — reading every index entry of that channel
  in the whole file — so the window bounds what is RETURNED but not what is
  READ. (The first implementation's `id BETWEEN … ` statement had that plan
  too: its "row-count bound" bounded nothing the storage engine did.) With
  the hint the plan is `SEARCH irc_logs USING INTEGER PRIMARY KEY
  (rowid>? AND rowid<?)`; measured on a 200k-row file, 0.31 ms per context
  fetch against 88 ms for the same statements unhinted (106 ms was the first
  implementation's single `id BETWEEN` statement). Pinned by an `EXPLAIN
  QUERY PLAN` test.
- The same statement serves the adjacency probe between blocks (`n = 1`, after
  side only). A probe failure is an error that fails the search — never a
  silent "not adjacent".
- **Position, not timestamp**, for two reasons. The store's `created_at` text
  mixes UTC offsets (local clock, DST, server-time replay) and values come
  back from the driver in UTC, so a timestamp bound re-bound from a scanned
  row would compare against that text unreliably — "before" could include
  rows from after the hit. And row ids are monotonic insertion order within a
  period file, which is exactly "the lines before and after" in the log; for
  everything but replayed rows, position order is time order.
- In a quiet channel the window may hold fewer than `context` in-scope rows on
  a side; the result then simply carries fewer lines ("up to `context`").
- Context uses the hit row's own channel spelling and the search's event
  filter (the transcript default when `events` was omitted). It does NOT apply
  the `nick` filter: the lines around a hit are the conversation, whoever
  spoke.
- Network-scoped hits (`QUIT`/`NICK`, empty channel) get no context: they have
  no position in any channel's transcript, and the rows around them in the log
  are other channels' traffic and unrelated events.
- Overlapping and adjacent context windows are merged into contiguous blocks:
  two blocks merge when their row ranges intersect, or when nothing in scope
  lies between them — the next in-scope row after the OLDER block's last row
  is the NEWER block's first row. Blocks from DIFFERENT scopes never merge: a
  network-scoped singleton block stays its own block even when its id falls
  inside a channel block's span, so a QUIT gets no positional context — not
  even by merging.

### 5. `search_channel_logs` (new)

| Argument | Meaning |
|---|---|
| `query` | Optional. Case-insensitive substring of the message text. ≥3 characters (Unicode code points) uses the index; under 3 requires `window` or `from`/`to`. Whitespace-only counts as omitted. |
| `nick` | Optional. Only lines from this nick. |
| `events` | Optional array. Default `PRIVMSG, NOTICE, TOPIC, KICK`. |
| `window` | Optional duration string (`<n><unit>`, units s/m/h/d, compound allowed). Mutually exclusive with `from`/`to`. |
| `from`, `to` | Optional date-times `"2006-01-02 15:04"`, server-local, inclusive; `from` required if `to` is given; `to` defaults to now. |
| `limit` | Optional. Max matching lines. Default 20. Clamped to `logtools_max_results`. |
| `context` | Optional. Lines before and after each match. Default `logtools_default_context` (built-in 10; was 0 before the Dec 16 2026 amendment). Absent or negative → the default; an explicit `0` is a VALUE (matching lines only). Never above `logtools_max_context`. |

**Default range: all time.** With no `window` and no `from`/`to` the search
covers every retained period file, newest first.

**Ordering and shape.** Hit blocks are listed newest block first; lines inside a
block are chronological. Hit lines are prefixed `> `. A `--- YYYY-MM-DD ---`
line opens each block and appears whenever the day changes inside a block.
Non-adjacent blocks are separated by a bare `---` line. Lines use the existing
`renderLogLine`, unchanged.

```
Found 20 matching lines in #chan on libera (all time; events: PRIVMSG, NOTICE, TOPIC, KICK), newest first, 2 lines of context, showing the newest 17:
--- 2026-12-13 ---
[14:01] <alice> anyway
> [14:02] <alice> did you see the trigram index thing
[14:03] <bob> yeah the trigram tokenizer
---
--- 2026-11-30 ---
> [09:15] <bob> trigram indexes are big
[... 3 older matches not shown to fit the 4000-token budget — narrow with window/from/to, nick, or events ...]
```

Two counts drive the wording: **found** is the number of hits collected (at
most `limit`); **shown** is the number delivered after the token budget.

- The header states the resolved range (`all time`, `last 12h`, or
  `from … to …`), the event list, the nick when given, the ordering and the
  effective context size.
- When a clamp changed a requested value the header says so (`limit 500
  clamped to 50`).
- When the newest block ALONE exceeds the budget it is TRIMMED from its
  oldest rows until the re-rendered remainder fits (never below one row), and
  the header says so: `, newest block trimmed to fit the {budget}-token budget`.
- The ABSOLUTE floor: when one row remains (a one-row block, or a block trimmed
  down to its newest row) and even that busts the budget, it is kept anyway,
  and the header says so instead of the trim clause: `{tokens} tokens — the
  newest block alone exceeds the {budget}-token budget`.
- When the budget dropped blocks, the header says `, showing the newest
  {shown}` and the footer counts the rest: `[... {found − shown} older matches
  not shown to fit the {budget}-token budget — narrow with … ...]`.
- The "narrow with …" guidance is ONE clause, always the header's LAST, and
  appears at most once. When the walk stopped at `limit` (`More`) the
  more-matches clause carries it — `; more matches may exist — narrow with
  {guidance}`; otherwise a standalone `; narrow with {guidance}` clause does,
  exactly when the result was cut by SIZE: the newest block was trimmed, or
  is over the budget even at its one-row floor (`Trimmed || tokens > budget`;
  a one-row block that was never trimmed included). With neither, the header
  ends after its comma-separated list. `{guidance}` names the DIRECT lever
  for a size cut, `a smaller context, window/from/to, nick, or events` (a
  block is at most hits × (2·context + 1) rows, so `context` is what shrinks
  a trimmed or over-budget block); a result that is only `More` keeps the
  plain `window/from/to, nick, or events`. The footer keeps the plain
  wording.
- No hits: `No matching lines found in #chan on libera (<range>; events: …).`

**Errors** are tool results the model can act on, never user-facing notices:
`provide either window or from/to, not both`; the existing window/from/to
wording from `rangeBounds`; `events: "FOO" is not a loggable IRC command
(valid: …)`; `query "ab" is shorter than 3 characters and cannot use the search
index — add a time range (window, or from/to) to scan a bounded period`;
`query contains a NUL byte`; the per-turn budget message (§7); and
`search_channel_logs is not available on this command` for a hallucinated call.

**Clamping, not erroring**, for `limit` and `context`: a model that asks for
more than the cap gets the cap and is told.

### 6. `query_channel_logs` on chat turns

The transcript tool is unchanged for generators. On chat turns (`logtools`
on):

- Offered with the same arguments plus the two new optional filters `nick` and
  `events` (available to generators too; tool arguments override `[name.log]`).
- Defaults come from config instead of `[name.log]`: window `logtools_window`,
  events = transcript default set, budget `logtools_max_tokens`.
- **Fetch cap.** The SQL pulls at most `clamp(budget / 5, 200, 20000)` newest
  rows — files newest first, stopping when the cap is reached — then the rows
  are reversed into chronological order and budgeted as today. No rendered line
  counts under ~8 tokens against the offline counter, so a line that would have
  fit the budget cannot be lost to the cap. Without it a wide window would drag
  a month of rows into memory and tokenize all of them only to discard every
  line but the newest few hundred — on every call, up to the tool-iteration
  limit. When the cap was reached the header says so:
  `(only the newest 800 lines of this range were read — use a narrower window
  for older lines)`. The lossless property holds while `budget/8` stays under
  the 20,000 ceiling (budget ≤ 160,000) — true for every budget in play (the
  4,000 chat default; generators do not use the cap).
- Generators keep today's behavior: full ascending walk, row cap only.

### 7. Result guard (chat turns)

Layered, outermost first:

1. **Clamps.** `limit` ≤ `logtools_max_results`, `context` ≤
   `logtools_max_context`. These bound rows fetched and context queries — a
   latency bound the token budget cannot provide.
2. **Fetch caps** bound rows pulled and queries run: the transcript fetch cap
   (§6), `limit` for a search (never more than `limit` rows in total), and
   the context window (±2000 ids, two `LIMIT`ed rowid walks) per hit. The
   existing `logQueryRowCap` keeps
   bounding the generator transcript, which has no fetch cap.
3. **Per-call token budget** `logtools_max_tokens` (default 4000) on the whole
   result, counted with the existing offline tokenizer. Transcript: keep-newest
   with the existing disclosed marker. Search: hit blocks are included newest →
   oldest while they fit; the floor is the newest block's NEWEST ROWS THAT FIT
   — a block that alone busts the budget is trimmed from its oldest rows
   (`trimSearchBlock`: tokenized once, per-row costs from the full render,
   backward suffix sums pick the oldest start that fits, the kept suffix
   re-rendered so a mid-day cut opens with its own day separator; ~2.6 ms for a
   1,000-row block). This amends the original "the newest block is the floor",
   which could deliver one block far above the budget: measured, 51 hits
   eleven lines apart (`context = 10`) merge into ONE 560-line, 15k-token block
   against the 4,000-token budget — the trim brings it to 13 hits / 3,991
   tokens. Hits in trimmed-away rows count as dropped; `Trimmed` names it in
   the header. Blocks dropped whole are counted in the footer.
4. **Per-turn cumulative cap** of 3× the per-call budget. A chat turn's tool
   results persist in session history across its iterations, so a per-call cap
   alone still lets ten calls put 40000 tokens in front of a local model. The
   runner tracks delivered log-tool tokens for the turn; the effective per-call
   budget is `min(logtools_max_tokens, cap − used)`, and once that is ≤ 0
   further calls return `error: log tool budget for this turn is exhausted
   (used N of M tokens) — answer with what you already have`. The counter lives
   on the `chatRunner` (one command dispatch); async-delivery continuation
   turns run on their own runner and their own budget.
5. **Generators are exempt from (4)** — ephemeral, nothing persisted — and use
   `[name.log] max_tokens` per call as today.

Every truncation is stated in the result itself; the model is never left
believing it saw everything.

### 8. Config

Six flat fields on `AIConfig` and `Service`, materialized by `ApplyDefaults`
with the codebase's standard cascade — command > service > built-in default
(the `bbcode` / `load_notice` pattern; most of these knobs have no root-level
entry — the two context knobs are the exception, `[logging]` in config.toml;
see the Dec 16 2026 amendment below):

| Knob | Type | Default | Purpose |
|---|---|---|---|
| `logtools` | bool | `false` | Offer `query_channel_logs` and `search_channel_logs` on this command's chat turns. |
| `logtools_max_tokens` | `int` | `4000` | Per-call result budget on chat turns. |
| `logtools_max_results` | `int` | `50` | Hard cap on the search `limit` argument. |
| `logtools_max_context` | `int` | `50` | Hard cap on the search `context` argument. Also settable at the root: `[logging]` in config.toml. |
| `logtools_default_context` | `int` (pointer) | `10` | Context lines when the model omits `context`; `0` = off. Same three homes as the cap; never above it. |
| `logtools_window` | duration string | `"1h"` | Transcript default window on chat turns. |

- A zero int means unset (takes the cascade/default); a negative int, or a
  `logtools_window` that does not parse with `parseWindowDuration`'s grammar,
  is a load error naming the command, the service or — for the two context knobs
  at the root — `[logging]:` (the `validateLogQuerySpec` precedent).
- **Amendment — Dec 16 2026 (owner request: context lines by default).** The
  two context knobs gained a ROOT level, and a sixth knob joined them:
  - `logtools_max_context`'s built-in is `50` (was `10`) and it is also settable
    under `[logging]` in `config.toml`; cascade command > service >
    `[logging]` > built-in. 0 = inherit.
  - `logtools_default_context` (new, built-in `10`): the lines returned when
    the model omits `context`. Same three homes and cascade. A pointer in Go
    because 0 must be expressible: absent = inherit, `0` = OFF, never more
    than `logtools_max_context` (the tool definition states the effective
    default). A negative is a load error at every level.
  - The model's `context` argument: absent or negative → the default; an
    explicit `0` is a VALUE (matching lines only — the opt-out); above the
    cap → clamped and told; a default above the cap is capped silently.
  - The root arm is resolved at use time by `logToolsSettingsFor` (one
    `readConfig`), not materialized at load: `ApplyDefaults` runs inside
    `loadConfigDir` before the loaded config is installed, and under the
    config write lock on `/reload`, so it leaves both knobs unset when
    command and service have no value.
- The tools are offered iff `logtools` is true AND `[logging] enabled` is true
  — there is nothing to search otherwise. A chat command with `logtools = true`
  while logging is disabled loads with a WARN and offers nothing.
- Like the generator tools and unlike the regular builtins, the log tools are
  NOT gated on MCP tools existing: `logtools` is an explicit opt-in to tool
  calling, and a command may well have no MCP servers.
- `search_channel_logs` joins the default `hidden_tools` list (alongside
  `query_channel_logs`), so neither tool's calls produce IRC notices unless an
  admin removes them from the list. `disabled_builtin_tools` applies to both as
  to every builtin.
- `[logging]` stays non-reloadable; a `logtools` change applies to existing
  sessions on their next turn, like every other live-config knob.

### 9. Wiring

- **Definitions.** `toolDefsForConfig(cfg)` appends the two log tool
  definitions when the tools are available under `cfg`. `getTools`'s
  non-ephemeral branch already returns `toolDefsForConfig`, and `/tokencount`
  and the compaction trigger log consume the same function, so the counted set
  cannot drift from the sent set. Chat-turn definitions state the caps and
  defaults in effect for the command.
  **Amendment — Dec 16 2026:** neither definition embeds the current time any
  more (nor does the generator definition). The definitions are rebuilt on
  every turn and lead the cached prompt prefix, so the embedded clock — to
  the minute — changed the prefix whenever the minute did: a prompt-cache
  miss on every turn crossing a minute boundary, and a guaranteed miss for
  the prefix-cache compaction summarizer, which must match the session's
  last request. The model gets the time by calling the `get_current_time`
  builtin (`logClockPointer` in the descriptions says so; a relative
  `window` needs no clock). Guarded by `TestToolDefsCarryNoClock`.
- **Descriptions teach behavior, not just syntax**: the scope (this channel
  plus network-wide join/part/quit/nick events), newest-first ordering, the
  all-time default, the 3-character rule, the caps, and how to narrow.
- **Dispatch.** A `logTools` registry (`name → handler`) is checked by
  `executeToolCalls` before `builtinTools`, on either turn kind;
  `getToolServerName` labels its entries `builtin`. `generatorTools` keeps only
  `respond`. Handlers take scope and defaults from the runner:
  `cr.logQuery` on generator turns, `cr.cfg` plus the runner's channel on chat
  turns. The current `cr.logQuery == nil || !cr.ephemeral` refusal becomes an
  availability check (offered-this-turn-or-not), so a hallucinated call from any
  other turn still gets an error result, never a panic.
- **Raw channel.** `chatRunner.channelRaw` (new) is set in `chat()` from
  `e.Params[0]`. Async-delivery and other runners that only know the normalized
  channel leave it empty and match that alone (§1).
- **Test seams.** `searchChannelLogFn` beside the existing `fetchChannelLogFn`;
  the backfill worker is directly callable.
- **Shutdown.** `stopLogWriter()` cancels the backfill context before waiting on
  the writer; the worker exits between chunks, well inside `shutdown()`'s
  5-second `wg.Wait()`.

### 10. Observability

One INFO line per search call: tool, query (log-truncated), filters, resolved
range, files walked, hits found/shown/dropped, tokens, budget, elapsed. The
result preview rides the same line through `truncateForLog`, like MCP tool
results. The backfill logs per file at INFO (rows indexed, elapsed) and warns
on skips; its start and completion are logged once each.

### 11. Files

| File | Change |
|---|---|
| `logindex.go` (new) | `ensureLogSearchIndex`, the marker, the per-file write-mutex registry, the backfill worker (oldest file first); called from `LogWriter.openDB` and `initLogWriter`. |
| `logsearch.go` (new) | `LogSearchSpec` / `LogSearchResult`, scope predicate, search statement, newest-first file walk, context fetch and block merge, search budgeting; the fetch cap for chat-turn transcripts. |
| `logtools.go` (new) | Both tool definitions and handlers and the `logTools` registry, moved out of `generators.go` (which keeps `respond` and `generator()`). |
| `logquery.go` | Uniform scope predicate; `FetchCap` on `LogQuerySpec`; `FetchCapped` on `LogWindowResult`; the shared period-file opener (`openLogHandle`) that the read handles and the backfill's `IMMEDIATE` handle both use. |
| `irclog.go` | `ensureLogSearchIndex` call in `openDB`; the writer's connection begins transactions `IMMEDIATE` (`_txlock=immediate`); `writeBatch` holds the file's write mutex around its batch transaction; backfill start/stop. |
| `aiCmds.go` | `toolDefsForConfig`, `executeToolCalls` dispatch, `channelRaw`, the per-turn counter. |
| `config.go` | Six knobs (five in the original design; `logtools_default_context` and the root `[logging]` level for the two context knobs joined on Dec 16 2026), defaults, validation, WARN when logging is off, `hidden_tools` default. |
| `config/chats.toml`, `config/services.toml` | Reference entries + commented examples; deferral note in services. |
| `config/config.toml` | `[logging]` note: the search index, its disk cost, the one-time backfill; since Dec 16 2026 also the reference entries and commented example for the two context knobs' root level. |
| `config/generators.toml` | QUIT/NICK note updated to the new scope rule. |
| `AGENTS.md` | Subsystem bullet. |

## Testing

All new behavior is test-first, in the codebase's table-driven + testify style.

**Index and backfill (`logindex_test.go`)**

- A fresh period file is marked the moment the writer creates it.
- A pre-existing file with rows is left unmarked by `openDB`.
- The worker indexes every row of a pre-existing file exactly once and then
  marks it; verified with `INSERT INTO irc_logs_fts(irc_logs_fts)
  VALUES('integrity-check')` and by MATCH returning each expected row once.
- Rows inserted by a live writer while the worker runs — before the snapshot,
  between chunks, and after the snapshot — are all indexed exactly once
  (same two checks).
- Interruption: cancellation mid-file leaves no marker and searches still
  return correct rows via the scan; the next run rebuilds from a clean slate
  (a deliberately corrupted partial index is gone afterwards).
- Files without an `irc_logs` table, and non-period filenames, are skipped.
- The worker is a no-op on an already-marked directory.
- Atomicity and locking (the measured boot-race regressions): the clean slate
  is one transaction — a writer insert attempted from inside it blocks until
  it commits and the row ends up indexed exactly once; the `MAX(id)` snapshot
  is read under that lock (moving it back outside the transaction fails the
  test); the writer's first batch WAITS for the backfill's lock instead of
  failing with `SQLITE_BUSY_SNAPSHOT`; a concurrent create by the writer's
  `openDB` against the backfill's clean slate is a no-op (no WARN).
- The clean slate on a large stale index (a cancelled backfill of the live
  file): end state marked, exactly once, integrity clean, no lost writer batch
  — non-timing; the measured hold is recorded in the code comment.
- The per-file write mutex: while a test goroutine holds file A's mutex, a
  `writeBatch` on A and a backfill transaction on A both block until it is
  released, and the same operations on file B do not; both production call
  sites resolve to the SAME mutex for the same file (a mutation that unshares
  them fails the guarantee test); both period-file handles carry the same
  `busy_timeout`; the guarantee itself — production `writeBatch` against a
  live backfill on the same file: zero failed batches, every row present,
  exactly once.
- The backfill processes an old unmarked file before the live one.

**Query (`logsearch_test.go`)**

- `EXPLAIN QUERY PLAN` on the exact production statement: the trigram table is
  consulted for a marked file with a ≥3-character term; absent for an unmarked
  file or a shorter term (imgsite's `TestTier3TrigramPrefilterPlan` pattern).
- Scope: current-channel rows and network-scoped rows are returned, another
  channel on the same network and the same channel name on another network are
  not; the transcript path obeys the same predicate.
- LIKE and trigram paths return identical rows on ASCII fixtures; `%`, `_ and
  `\` in the term are literal; a term with embedded quotes, a URL, `AND`, and
  `NEAR(` each match literally and inject no syntax.
- Under-3-character terms are rejected without a range and work with one; NUL
  is rejected.
- `nick` matches case-insensitively; unknown `events` error with the valid
  list; `events` containing QUIT returns network-scoped rows.
- Ordering is newest-first across file boundaries; the walk stops at `limit`
  (asserted by counting files opened through a seam).
- Context: before/after counts, merging of overlapping and adjacent windows,
  `---` between non-adjacent blocks, day separators, `> ` on hit lines only,
  none for network-scoped hits, and context following the search's event filter.
- The all-time indexed statement's plan DRIVES from the FTS table (the hit
  set is its outer loop and `irc_logs` is reached by ONE primary-key lookup
  per hit, by alias; no bloom filter, no channel-index line — a plan that
  merely consults the index cannot pass); the ranged statement keeps the
  filter shape; the index is a superset of LIKE and LIKE decides (a
  non-ASCII case variant the trigram folds is not a match).
- `ApplyBudget` trims a block that alone exceeds the budget to its newest rows
  that fit (cut mid-day opens with its own day separator; a day-boundary cut
  never duplicates one; hits trimmed away count as dropped; a one-row block is
  the absolute floor and keeps the over-budget clause).
- The context statement's plan is the primary-key rowid walk (`EXPLAIN QUERY
  PLAN` pin for `NOT INDEXED`); a failed adjacency probe fails the search
  instead of silently producing two blocks; an empty scope (both channel
  spellings empty) returns an empty result without opening a file; a
  network-scoped hit never merges into a channel block.
- The result discloses it when the newest block alone exceeds the token
  budget.

**Budgeting and rendering**

- Keep-newest blocks with the newest block as floor; footer counts dropped
  matches; header/footers for each disclosure (clamps, limit stop, budget,
  fetch cap, empty).
- Clamps apply to out-of-range `limit`/`context`. A negative argument means the
  default (`limit` 20; `context` = `logtools_default_context`), and an explicit
  `context` of 0 is a VALUE — matching lines only.
- The two context knobs' cascade (command > service > `[logging]` root >
  built-in), an explicit default of 0 surviving every level, and negatives
  rejected at all three sites (`TestLogToolsSettingsForContextCascade`,
  `TestLoadConfigDirLogToolsContextKnobs`, `TestLoadConfigDirLoggingContextKnobs`);
  the handler's context rule and the definition's effective default
  (`TestHandleSearchChannelLogsDefaultContext`,
  `TestSearchChannelLogsToolDefStatesEffectiveDefaultContext`,
  `TestToolDefsForConfigCarriesRootContextDefault`).
- The transcript fetch cap pulls at most the cap's rows and reports it.

**Tools and wiring (`logtools_test.go`)**

- Definitions are offered iff `logtools` and logging are enabled, with or
  without MCP tools; `/tokencount`'s request token count includes them.
- Dispatch works on a chat turn with a registered session and on a generator
  turn; a hallucinated call on a turn without the tools errors.
- The per-turn cap: effective budget shrinks with use; the exhausted message;
  the counter is per runner.
- `channelRaw` is set by `chat()` and empty elsewhere (normalized-only match).
- Generators: `query_channel_logs` still offered from `[name.log]` with
  unchanged defaults; `search_channel_logs` never offered.
- `disabled_builtin_tools` and `hidden_tools` behave as for other builtins.

**Config**

- `ApplyDefaults` table cases for the knobs (command, service, default); since the
  Dec 16 2026 amendment also the root `[logging]` level, and a service-level
  default of 0 staying OFF down the cascade.
- Load errors for negative ints and an unparseable window at command and
  service level; the WARN when logging is disabled.
- The `hidden_tools` default contains `search_channel_logs`.
- The shipped `chats.toml` / `services.toml` reference blocks parse (existing
  config-loading tests extended).

## Documentation changes

Per the repo convention: reference entries and commented example blocks in
`chats.toml`; one-phrase deferral entries in `services.toml`; the `[logging]`
section in `config.toml` gains a note on the index (what it is, roughly 3–5×
the indexed text on disk — imgsite's measured note — and the one-time boot
backfill), and — since the Dec 16 2026 amendment — reference entries and a
commented example for the two context knobs; `generators.toml`'s QUIT/NICK
note describes the new scope rule.

## Known limitations & accepted trade-offs

- **Raw text is what's indexed.** IRC formatting codes inside a phrase break a
  multi-word match across a formatting boundary (a colored word, a bold run).
  A stripped-text index needs a stored normalized column and a backfill of its
  own — future work, not free.
- **`created_at` mixes UTC offsets** (DST changes, server-time replay), so
  lexicographic ordering can mis-place rows around such a boundary by the
  offset difference. A pre-existing property of the log store; hit and
  transcript ordering use it unchanged, while context selection deliberately
  does not (§4 — position-based). Around replayed rows, context "before" and
  "after" therefore mean log order, not clock order.
- **Context follows the hit's channel spelling**, so in the theoretical case of
  one channel logged under two spellings, context may miss lines stored under
  the other spelling.
- **Trigram disk cost** is roughly 3–5× the indexed text.
- **A common term searched all-time is slower than a scan.** The driven
  statement computes every hit of the term in the file before limiting
  (3.2–4.4 µs per hit: 132 ms at 30k hits, 957 ms at 300k), where the LIKE
  scan stops at its first `limit` hits. Rare terms — the "find that thing"
  use the index exists for — go from 357 ms to 2.1 ms on the same file. An
  early-stopped newest-hits window would need disclosure when it truncates;
  not built.
- **Period files are assigned by each flush batch's first entry**, so a few
  rows around a period boundary can sit in the neighboring file. Newest-first
  file ordering can therefore be off by those rows at a boundary (the existing
  transcript path sorts globally after collecting; the search path stops early
  and does not).
- **Unindexed scans are bounded only by time.** A search on an unmarked file
  (the one-time backfill window) scans the file for the given range; a
  sub-3-character term always scans its (mandatory) range.
- **LIKE's ASCII-only case folding defines matching**, on indexed and
  unindexed files alike, so non-ASCII case variants never match.
