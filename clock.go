package main

import (
	"fmt"
	"strings"
	"time"
)

// currentTimeToolName is the builtin that tells the model what time it is.
//
// DESIGN NOTE — the clock is a RESULT, never a definition. The tools block
// leads the cached prompt prefix (on OpenAI; llama.cpp's chat templates
// render it in array order) and the definitions are rebuilt on every turn,
// so any clock inside a definition changes the prefix whenever the minute
// does: a prompt-cache miss on every turn that crosses a minute boundary,
// and a miss for the prefix-cache compaction summarizer, which must match
// the session's last request. Until Dec 2026 the two log tools embedded
// "The current time is <weekday> <date> <HH:MM>" (so the model could turn
// "yesterday" into a from/to range). The model calls this tool instead, and
// the result lands at the END of the prompt, where it invalidates nothing.
// clock_test.go's clockPattern pins the property over the log tools too.
const currentTimeToolName = "get_current_time"

// currentTimeNow is the clock tool's time source — a package var so tests
// can freeze it.
var currentTimeNow = time.Now

// clockLayout is the model-facing clock format: weekday, date and minute.
// It is BUILT from the log tools' own date-time layout (logRangeLayout,
// logquery.go): the model copies the date-time part of an answer straight
// into a from/to argument, and a shared layout is what keeps the two from
// drifting apart (TestCurrentClockText round-trips an answer through it).
const clockLayout = "Monday " + logRangeLayout

// currentClockText is the tool's whole result: the server-local time in
// clockLayout, plus the zone (abbreviation and UTC offset) so the model
// knows what "server-local" means and can convert when a user names
// another zone.
func currentClockText(now time.Time) string {
	return fmt.Sprintf("The current time is %s (server-local, %s).", now.Format(clockLayout), zoneLabel(now))
}

// zoneLabel names a zone as "<abbreviation>, <UTC offset>" — "PST,
// UTC-08:00". A zone with no abbreviation (possible for a hand-built
// FixedZone; never for the process's own zone) is named by its offset
// alone.
func zoneLabel(now time.Time) string {
	name, offset := now.Zone()
	parts := make([]string, 0, 2)
	if name != "" {
		parts = append(parts, name)
	}
	parts = append(parts, utcOffsetLabel(offset))
	return strings.Join(parts, ", ")
}

// utcOffsetLabel renders a zone offset as "UTC+00:00", "UTC-08:00" or
// "UTC+05:30": the sign is always explicit and hours and minutes are always
// two digits.
func utcOffsetLabel(offset int) string {
	sign := "+"
	if offset < 0 {
		sign, offset = "-", -offset
	}
	return fmt.Sprintf("UTC%s%02d:%02d", sign, offset/3600, (offset%3600)/60)
}

// currentTimeToolDef is the clock tool's definition — a CONSTANT, like
// every other definition: the time is in the result, never here. The
// description names the log tools' from/to arguments because resolving a
// relative time into that range is what the model needs a clock for.
func currentTimeToolDef() Tool {
	return Tool{
		Type: "function",
		Function: &FunctionDefinition{
			Name: currentTimeToolName,
			Description: "Get the current date and time on the bot's server — server-local, to the minute, as \"<weekday> <YYYY-MM-DD> <HH:MM>\" plus the UTC offset. " +
				"Call it before resolving a relative time (\"yesterday\", \"last Tuesday evening\", \"this afternoon\") into explicit dates for the log tools' from/to arguments, " +
				"and whenever an answer depends on the current date or time. Takes no arguments.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
				"required":   []string{},
			},
		},
	}
}
