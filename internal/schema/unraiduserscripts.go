// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// InventoryUnraidUserScript lists the scripts of the Unraid "User Scripts"
// plugin (ADR-0034). It has its own kind, like systemd_timer, because an
// inventory replaces the whole previous snapshot of the same (host, kind):
// sharing scheduled_job with the operator's declarations would make each
// collector erase the other's items.
//
// Item ID is the sanitised folder name and Name the sanitised visible name;
// the attributes are exactly UserScriptItemAttrs (ADR-0034 section 3, the
// closed list of what leaves the host). Adding one requires amending the
// ADR.
const InventoryUnraidUserScript InventoryKind = "unraid_user_script"

// SourceUnraidUserScripts is the discovery source of ADR-0034, the value of
// the item attribute "source" and of the hub's scheduled-job evaluation.
const SourceUnraidUserScripts = "unraid_user_scripts"

// Item attributes of an unraid_user_script item (ADR-0034 section 3).
// Instants are RFC 3339 in UTC; booleans are "true" and absent otherwise;
// an attribute with nothing to say is absent, never empty.
const (
	UserScriptAttrDescription          = "description"
	UserScriptAttrSource               = "source"
	UserScriptAttrScheduleKind         = "schedule_kind"
	UserScriptAttrUnreadable           = "unreadable"
	UserScriptAttrScheduleUnreadable   = "schedule_unreadable"
	UserScriptAttrSchedule             = "schedule"
	UserScriptAttrNextExpected         = "next_expected"
	UserScriptAttrRequiresArrayStarted = "requires_array_started"
	UserScriptAttrSkipsDuringParity    = "skips_during_parity"
	UserScriptAttrForegroundOnly       = "foreground_only"
	UserScriptAttrRunningSince         = "running_since"
	UserScriptAttrRunningUnverified    = "running_unverified"
	UserScriptAttrLastStartedAt        = "last_started_at"
	UserScriptAttrLastFinishedAt       = "last_finished_at"
	UserScriptAttrLastStatus           = "last_status"
)

// UserScriptItemAttrs is the closed list of item attributes. Nothing else
// may leave the host in an unraid_user_script item.
var UserScriptItemAttrs = map[string]bool{
	UserScriptAttrDescription:          true,
	UserScriptAttrSource:               true,
	UserScriptAttrScheduleKind:         true,
	UserScriptAttrUnreadable:           true,
	UserScriptAttrScheduleUnreadable:   true,
	UserScriptAttrSchedule:             true,
	UserScriptAttrNextExpected:         true,
	UserScriptAttrRequiresArrayStarted: true,
	UserScriptAttrSkipsDuringParity:    true,
	UserScriptAttrForegroundOnly:       true,
	UserScriptAttrRunningSince:         true,
	UserScriptAttrRunningUnverified:    true,
	UserScriptAttrLastStartedAt:        true,
	UserScriptAttrLastFinishedAt:       true,
	UserScriptAttrLastStatus:           true,
}

// Limits of the closed list, in runes (ADR-0034 section 3) except the
// schedule, in bytes.
const (
	UserScriptMaxIDRunes          = 128
	UserScriptMaxNameRunes        = 128
	UserScriptMaxDescriptionRunes = 256
	UserScriptMaxScheduleBytes    = 64
	// UserScriptsMaxItems is the 200-script cap of ADR-0034 section 1.
	UserScriptsMaxItems = 200
)

// UserScriptMaxStartAhead is how far ahead of the clock that judges it a
// run start from this source may be: the agent drops a log marker later than
// its own clock plus this skew, and the hub rejects such a Job at ingest and
// ignores such a start as the anchor of a script's lateness. Past it, a
// forged or wrong marker ("Script Starting Dec 31, 2099 ...") would anchor
// next_expected years ahead and the script would never be judged late
// again. Five minutes absorbs a lagging NTP sync between host and hub and
// the collector's 60 s cadence.
const UserScriptMaxStartAhead = 5 * time.Minute

// Values of schedule_kind (ADR-0034 section 2), a closed enumeration.
const (
	UserScriptScheduleCron            = "cron"
	UserScriptScheduleHourly          = "hourly"
	UserScriptScheduleDaily           = "daily"
	UserScriptScheduleWeekly          = "weekly"
	UserScriptScheduleMonthly         = "monthly"
	UserScriptScheduleArrayStart      = "array_start"
	UserScriptScheduleArrayStop       = "array_stop"
	UserScriptScheduleFirstArrayStart = "first_array_start"
	UserScriptScheduleDisabled        = "disabled"
	UserScriptScheduleManualOnly      = "manual_only"
)

// UserScriptsHeaderDegraded is the one snapshot header attribute of an
// unraid_user_script inventory: a comma-separated, sorted set of the
// degradations that coexist with a published snapshot (ADR-0034 sections 3
// and 4 ask for the capability to be reported degraded in those cases). It
// carries only these enumerated values, never host data.
const UserScriptsHeaderDegraded = "degraded"

// Values of UserScriptsHeaderDegraded.
const (
	// UserScriptsDegradedIDCollision: two folders produced the same id after
	// sanitising and truncating; the later one (by folder name) was left out.
	UserScriptsDegradedIDCollision = "id_collision"
	// UserScriptsDegradedInvalidID: a folder name sanitised to nothing.
	UserScriptsDegradedInvalidID = "invalid_id"
	// UserScriptsDegradedTooManyScripts: more than the ADR's 200 script
	// folders; the ones beyond it (by folder name) were left out.
	UserScriptsDegradedTooManyScripts = "too_many_scripts"
)

// UserScriptsReadFailedEventType is the event the agent emits when it cannot
// read the plugin's scripts directory (ADR-0034 section 2, "una lectura
// fallida"): no new snapshot is published, and the hub shows the capability
// degraded with the previous snapshot marked stale. Its only attribute is
// "reason", one of the UserScriptsReadFailed* values.
const UserScriptsReadFailedEventType = "unraid_user_scripts.read_failed"

// Values of the "reason" attribute of UserScriptsReadFailedEventType.
const (
	UserScriptsReadFailedMissing    = "scripts_dir_missing"
	UserScriptsReadFailedUnreadable = "scripts_dir_unreadable"
)

// ErrUserScriptsOutOfBounds is wrapped by ValidateForIngest when an
// unraid_user_script snapshot breaks a bound of ADR-0034 section 3.
var ErrUserScriptsOutOfBounds = errors.New("unraid_user_script snapshot out of bounds")

// userScriptScheduleChars is ADR-0034 section 3's character set for a
// custom expression; the agent applies the same one.
var userScriptScheduleChars = regexp.MustCompile(`^[0-9A-Za-z*,/ -]+$`)

var userScriptScheduleKinds = map[string]bool{
	UserScriptScheduleCron: true, UserScriptScheduleHourly: true, UserScriptScheduleDaily: true,
	UserScriptScheduleWeekly: true, UserScriptScheduleMonthly: true, UserScriptScheduleArrayStart: true,
	UserScriptScheduleArrayStop: true, UserScriptScheduleFirstArrayStart: true,
	UserScriptScheduleDisabled: true, UserScriptScheduleManualOnly: true,
}

// ValidUserScriptScheduleKind reports whether k is one of the closed
// schedule_kind values of ADR-0034 section 2.
func ValidUserScriptScheduleKind(k string) bool { return userScriptScheduleKinds[k] }

// ValidUserScriptLastStatus reports whether s is a status this source
// produces (ADR-0034 section 2): running, unknown or killed. The plugin
// stores no result, so success, failed, timeout and warning never come
// from it.
func ValidUserScriptLastStatus(s string) bool {
	switch JobStatus(s) {
	case JobRunning, JobUnknown, JobKilled:
		return true
	}
	return false
}

var userScriptsDegradedWords = map[string]bool{
	UserScriptsDegradedIDCollision:    true,
	UserScriptsDegradedInvalidID:      true,
	UserScriptsDegradedTooManyScripts: true,
}

var userScriptBoolAttrs = []string{
	UserScriptAttrUnreadable, UserScriptAttrScheduleUnreadable, UserScriptAttrRequiresArrayStarted,
	UserScriptAttrSkipsDuringParity, UserScriptAttrForegroundOnly, UserScriptAttrRunningUnverified,
}

var userScriptInstantAttrs = []string{
	UserScriptAttrNextExpected, UserScriptAttrRunningSince, UserScriptAttrLastStartedAt, UserScriptAttrLastFinishedAt,
}

// UserScriptTextSafe reports whether s is text the agent's sanitising can
// produce (ADR-0034 section 3, the cleanDescription rule of
// internal/textsafe): valid UTF-8 with no control character, no line or
// paragraph separator and no bidirectional formatting character, and at
// most maxRunes runes.
func UserScriptTextSafe(s string, maxRunes int) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxRunes {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			return false
		}
	}
	return true
}

// UserScriptClampText returns s as text UserScriptTextSafe accepts: invalid
// UTF-8 becomes U+FFFD, control, line and paragraph separator and
// bidirectional formatting characters are dropped, and the rest is cut to
// maxRunes runes. The hub applies it to what it serves, whatever was
// stored.
func UserScriptClampText(s string, maxRunes int) string {
	if UserScriptTextSafe(s, maxRunes) {
		return s
	}
	out := make([]rune, 0, min(len(s), maxRunes))
	for _, r := range strings.ToValidUTF8(s, "\uFFFD") {
		if len(out) == maxRunes {
			break
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			continue
		}
		out = append(out, r)
	}
	return string(out)
}

// ValidUserScriptSchedule reports whether s may leave the host as a
// schedule (ADR-0034 section 3): non-empty, at most 64 bytes, only
// [0-9A-Za-z*,/ -].
func ValidUserScriptSchedule(s string) bool {
	return s != "" && len(s) <= UserScriptMaxScheduleBytes && userScriptScheduleChars.MatchString(s)
}

// validateUnraidUserScripts enforces ADR-0034 section 3 on a snapshot from
// an untrusted agent: at most 200 items with unique ids; id and name at
// most 128 runes and description at most 256, all sanitised text; the
// schedule only for schedule_kind cron, within its bytes and characters;
// only the closed attribute keys, with enumerated or well-formed values;
// and a header with no key but "degraded", restricted to its three known
// words. A value is never echoed in the error: the rejection is stored as
// an event.
func (inv Inventory) validateUnraidUserScripts() error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrUserScriptsOutOfBounds, fmt.Sprintf(format, args...))
	}
	for key, value := range inv.Attrs {
		if key != UserScriptsHeaderDegraded {
			return fail("header has a key outside the closed list")
		}
		for _, w := range strings.Split(value, ",") {
			if !userScriptsDegradedWords[w] {
				return fail("header degraded has a value outside the closed list")
			}
		}
	}
	if len(inv.Items) > UserScriptsMaxItems {
		return fail("%d items, more than %d", len(inv.Items), UserScriptsMaxItems)
	}
	seen := make(map[string]bool, len(inv.Items))
	for i, it := range inv.Items {
		if !UserScriptTextSafe(it.ID, UserScriptMaxIDRunes) {
			return fail("item %d: id is not sanitised text of at most %d runes", i, UserScriptMaxIDRunes)
		}
		if seen[it.ID] {
			return fail("item %d: id repeats an earlier item's", i)
		}
		seen[it.ID] = true
		if !UserScriptTextSafe(it.Name, UserScriptMaxNameRunes) {
			return fail("item %d: name is not sanitised text of at most %d runes", i, UserScriptMaxNameRunes)
		}
		if err := validateUserScriptAttrs(it.Attrs); err != nil {
			return fail("item %d: %s", i, err)
		}
	}
	return nil
}

func validateUserScriptAttrs(a Labels) error {
	for key := range a {
		if !UserScriptItemAttrs[key] {
			return errors.New("attribute outside the closed list")
		}
	}
	if a[UserScriptAttrSource] != SourceUnraidUserScripts {
		return errors.New("source is not " + SourceUnraidUserScripts)
	}
	if d, ok := a[UserScriptAttrDescription]; ok && (d == "" || !UserScriptTextSafe(d, UserScriptMaxDescriptionRunes)) {
		return fmt.Errorf("description is not sanitised text of 1 to %d runes", UserScriptMaxDescriptionRunes)
	}
	kind, hasKind := a[UserScriptAttrScheduleKind]
	if hasKind && !ValidUserScriptScheduleKind(kind) {
		return errors.New("schedule_kind outside the closed list")
	}
	if sched, ok := a[UserScriptAttrSchedule]; ok {
		if kind != UserScriptScheduleCron {
			return errors.New("schedule without schedule_kind cron")
		}
		if !ValidUserScriptSchedule(sched) {
			return fmt.Errorf("schedule is not 1 to %d bytes of [0-9A-Za-z*,/ -]", UserScriptMaxScheduleBytes)
		}
	}
	if s, ok := a[UserScriptAttrLastStatus]; ok && !ValidUserScriptLastStatus(s) {
		return errors.New("last_status outside the closed list")
	}
	for _, key := range userScriptBoolAttrs {
		if v, ok := a[key]; ok && v != "true" {
			return fmt.Errorf("%s is not \"true\"", key)
		}
	}
	for _, key := range userScriptInstantAttrs {
		if v, ok := a[key]; ok {
			if _, err := time.Parse(time.RFC3339, v); err != nil || len(v) > len(time.RFC3339Nano)+6 {
				return fmt.Errorf("%s is not an RFC 3339 instant", key)
			}
		}
	}
	return nil
}
