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
	return from, to, true, err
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
// channel. Equivalent to `channel IN (raw, norm) OR channel = ”` (rows with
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
//
// The defaults are applied here too (spec is a copy; the function is
// idempotent, so a caller that already applied them is unaffected): the
// statement binds `command IN ?` from spec.Events, and gorm renders an
// empty slice as `(NULL)` — an un-defaulted spec would match NOTHING, a
// silently empty result rather than an error. Same defense as
// fetchChannelLogFrom's applyLogQueryDefaults. limit is a parameter, so
// the Limit default is inert here.
func searchLogFile(db *gorm.DB, network string, channels []string, spec LogSearchSpec, from time.Time, hasStart bool, to time.Time, limit int) ([]ircLog, error) {
	applyLogSearchDefaults(&spec)
	indexed := spec.Query != "" && utf8.RuneCountInString(spec.Query) >= trigramMinRunes && logSearchIndexed(db)
	sql, args := buildLogSearchQuery(network, channels, spec, from, hasStart, to, indexed, limit)
	var rows []ircLog
	if err := db.Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("searching logs: %w", err)
	}
	return rows, nil
}
