// SPDX-License-Identifier: Apache-2.0

package schema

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
)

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
