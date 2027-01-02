// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var usNow = time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

func validUserScriptItem(id string) InventoryItem {
	return InventoryItem{ID: id, Name: "Copia de fotos " + id, Attrs: Labels{
		UserScriptAttrSource:               SourceUnraidUserScripts,
		UserScriptAttrScheduleKind:         UserScriptScheduleCron,
		UserScriptAttrSchedule:             "0 15,21 * * 1-5",
		UserScriptAttrNextExpected:         "2027-01-02T15:00:00Z",
		UserScriptAttrDescription:          "Copia /mnt/user/fotos al disco externo",
		UserScriptAttrRequiresArrayStarted: "true",
		UserScriptAttrLastStartedAt:        "2027-01-01T21:00:01Z",
		UserScriptAttrLastFinishedAt:       "2027-01-01T21:04:00Z",
		UserScriptAttrLastStatus:           string(JobUnknown),
	}}
}

func validUserScriptsInventory(items ...InventoryItem) Inventory {
	if items == nil {
		items = []InventoryItem{validUserScriptItem("copia-fotos-nocturna")}
	}
	return Inventory{HostID: "01J8X0000000000000000000", Kind: InventoryUnraidUserScript, ReportedAt: usNow, Schema: 1, Items: items}
}

func TestValidateForIngest_UnraidUserScriptsAcceptsWhatTheAgentSends(t *testing.T) {
	inv := validUserScriptsInventory(
		validUserScriptItem("copia-fotos-nocturna"),
		InventoryItem{ID: "parar-contenedores", Name: "parar-contenedores", Attrs: Labels{
			UserScriptAttrSource: SourceUnraidUserScripts, UserScriptAttrScheduleKind: UserScriptScheduleArrayStop,
			UserScriptAttrRunningSince: "2027-01-02T11:59:00Z", UserScriptAttrLastStatus: string(JobRunning),
			UserScriptAttrLastStartedAt: "2027-01-02T11:59:00Z",
		}},
		InventoryItem{ID: "ilegible", Name: "ilegible", Attrs: Labels{
			UserScriptAttrSource: SourceUnraidUserScripts, UserScriptAttrUnreadable: "true", UserScriptAttrScheduleUnreadable: "true",
		}},
		InventoryItem{ID: "abortada", Name: "Ñandú — 日本語 <b>x</b>", Attrs: Labels{
			UserScriptAttrSource: SourceUnraidUserScripts, UserScriptAttrScheduleKind: UserScriptScheduleDaily,
			UserScriptAttrLastStatus: string(JobKilled), UserScriptAttrRunningUnverified: "true",
		}},
	)
	inv.Attrs = Labels{UserScriptsHeaderDegraded: "id_collision,too_many_scripts"}
	if err := inv.ValidateForIngest(usNow); err != nil {
		t.Fatalf("a snapshot the agent can send was rejected: %v", err)
	}
	// Exactly the bounds are accepted.
	edge := validUserScriptItem(strings.Repeat("é", UserScriptMaxIDRunes))
	edge.Name = strings.Repeat("ñ", UserScriptMaxNameRunes)
	edge.Attrs[UserScriptAttrDescription] = strings.Repeat("ü", UserScriptMaxDescriptionRunes)
	edge.Attrs[UserScriptAttrSchedule] = "0 10 * * " + strings.Repeat("1,", 27) + "1"
	if len(edge.Attrs[UserScriptAttrSchedule]) != UserScriptMaxScheduleBytes {
		t.Fatalf("fixture schedule is %d bytes", len(edge.Attrs[UserScriptAttrSchedule]))
	}
	items := make([]InventoryItem, 0, UserScriptsMaxItems)
	items = append(items, edge)
	for i := 1; i < UserScriptsMaxItems; i++ {
		items = append(items, validUserScriptItem("script-"+strings.Repeat("x", i%50)+string(rune('a'+i%26))+time.Duration(i).String()))
	}
	if err := validUserScriptsInventory(items...).ValidateForIngest(usNow); err != nil {
		t.Fatalf("a snapshot at every bound was rejected: %v", err)
	}
	if err := validUserScriptsInventory([]InventoryItem{}...).ValidateForIngest(usNow); err != nil {
		t.Fatalf("an empty snapshot (no scripts) was rejected: %v", err)
	}
}

// Every bound of ADR-0034 section 3 is enforced at ingest, and a snapshot
// that breaks one is rejected whole (review of PR #206, M1).
func TestValidateForIngest_UnraidUserScriptsRejectsHostileSnapshots(t *testing.T) {
	big := strings.Repeat("A", 100_000)
	cases := map[string]func(*Inventory){
		"too many items": func(inv *Inventory) {
			inv.Items = nil
			for i := 0; i <= UserScriptsMaxItems; i++ {
				inv.Items = append(inv.Items, validUserScriptItem("s"+time.Duration(i).String()))
			}
		},
		"id too long":          func(inv *Inventory) { inv.Items[0].ID = strings.Repeat("a", UserScriptMaxIDRunes+1) },
		"name too long":        func(inv *Inventory) { inv.Items[0].Name = big },
		"name one rune over":   func(inv *Inventory) { inv.Items[0].Name = strings.Repeat("ñ", UserScriptMaxNameRunes+1) },
		"description too long": func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrDescription] = big },
		"description one over": func(inv *Inventory) {
			inv.Items[0].Attrs[UserScriptAttrDescription] = strings.Repeat("x", UserScriptMaxDescriptionRunes+1)
		},
		"control in name":       func(inv *Inventory) { inv.Items[0].Name = "copia\x1b[31m" },
		"newline in desc":       func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrDescription] = "a\nb" },
		"bidi in id":            func(inv *Inventory) { inv.Items[0].ID = "copia\u202etxt" },
		"line separator":        func(inv *Inventory) { inv.Items[0].Name = "a\u2028b" },
		"invalid utf8":          func(inv *Inventory) { inv.Items[0].Name = "a\xffb" },
		"schedule too long":     func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrSchedule] = big },
		"schedule bad chars":    func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrSchedule] = "0 1 * * 1; rm" },
		"schedule empty":        func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrSchedule] = "" },
		"schedule not cron":     func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrScheduleKind] = UserScriptScheduleDaily },
		"unknown attr":          func(inv *Inventory) { inv.Items[0].Attrs["argumentDefault"] = "--secret" },
		"unknown schedule_kind": func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrScheduleKind] = "every_full_moon" },
		"unknown last_status":   func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrLastStatus] = big },
		"success last_status":   func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrLastStatus] = string(JobSuccess) },
		"wrong source":          func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrSource] = "declared" },
		"missing source":        func(inv *Inventory) { delete(inv.Items[0].Attrs, UserScriptAttrSource) },
		"boolean not true":      func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrUnreadable] = big },
		"instant not rfc3339":   func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrLastStartedAt] = big },
		"next_expected bogus":   func(inv *Inventory) { inv.Items[0].Attrs[UserScriptAttrNextExpected] = "tomorrow" },
		"bogus degraded word":   func(inv *Inventory) { inv.Attrs = Labels{UserScriptsHeaderDegraded: "id_collision," + big} },
		"empty degraded":        func(inv *Inventory) { inv.Attrs = Labels{UserScriptsHeaderDegraded: ""} },
		"unknown header key":    func(inv *Inventory) { inv.Attrs = Labels{"hostname": big} },
		"duplicate id": func(inv *Inventory) {
			inv.Items = append(inv.Items, validUserScriptItem(inv.Items[0].ID))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			inv := validUserScriptsInventory()
			mutate(&inv)
			err := inv.ValidateForIngest(usNow)
			if err == nil {
				t.Fatal("hostile snapshot accepted")
			}
			if !errors.Is(err, ErrUserScriptsOutOfBounds) {
				t.Fatalf("error %v does not wrap ErrUserScriptsOutOfBounds", err)
			}
			if len(err.Error()) > 512 {
				t.Fatalf("the rejection echoes the hostile value (%d bytes): it is stored as an event", len(err.Error()))
			}
		})
	}
}

// Only the one known header key is stored, whatever reached the store
// (review of PR #206, M1).
func TestStoredHeader_UnraidUserScriptsKeepsOnlyDegraded(t *testing.T) {
	inv := validUserScriptsInventory()
	inv.Attrs = Labels{UserScriptsHeaderDegraded: UserScriptsDegradedInvalidID, "hostname": "nas-ejemplo"}
	got := inv.StoredHeader()
	if len(got) != 1 || got[UserScriptsHeaderDegraded] != UserScriptsDegradedInvalidID {
		t.Fatalf("StoredHeader = %v, want only degraded", got)
	}
	inv.Attrs = Labels{"hostname": "nas-ejemplo"}
	if got := inv.StoredHeader(); len(got) != 0 {
		t.Fatalf("StoredHeader = %v, want nothing", got)
	}
	cpu := Inventory{Kind: InventoryCPUConsumers, Attrs: Labels{AttrWindowStart: "a", "online_cpus": "4"}}
	if got := cpu.StoredHeader(); len(got) != 2 {
		t.Fatalf("a measurement header must be kept whole, got %v", got)
	}
	if got := (Inventory{Kind: InventoryScheduledJob, Attrs: Labels{"x": "y"}}).StoredHeader(); got != nil {
		t.Fatalf("a declarative header is not stored, got %v", got)
	}
}

// A run start far ahead of the hub clock from this source is rejected at
// ingest: anchored on it, a script would never be judged late again
// (review of PR #206, S2). Other sources keep their rules.
func TestJobValidateForIngest_RejectsUserScriptStartAhead(t *testing.T) {
	job := Job{ID: "unraid-us-1", JobName: "copia-fotos-nocturna", HostID: "01J8X0000000000000000000", Status: JobUnknown,
		Trigger: TriggerUnraidUserScripts, Schema: 1, StartedAt: usNow.Add(UserScriptMaxStartAhead)}
	if err := job.ValidateForIngest(usNow); err != nil {
		t.Fatalf("a start within the skew was rejected: %v", err)
	}
	job.StartedAt = time.Date(2099, 12, 31, 23, 59, 1, 0, time.UTC)
	if err := job.ValidateForIngest(usNow); err == nil {
		t.Fatal("a start in 2099 from the User Scripts source was accepted")
	}
	job.StartedAt = usNow.Add(UserScriptMaxStartAhead + time.Second)
	if err := job.ValidateForIngest(usNow); err == nil {
		t.Fatal("a start one second past the skew was accepted")
	}
	other := job
	other.Trigger = "timer"
	if err := other.ValidateForIngest(usNow); err != nil {
		t.Fatalf("another source's job changed behaviour: %v", err)
	}
	bad := job
	bad.ID = ""
	if err := bad.ValidateForIngest(usNow); err == nil {
		t.Fatal("ValidateForIngest must include Validate")
	}
}

func TestUserScriptEnumerations(t *testing.T) {
	for _, k := range []string{"cron", "hourly", "daily", "weekly", "monthly", "array_start", "array_stop", "first_array_start", "disabled", "manual_only"} {
		if !ValidUserScriptScheduleKind(k) {
			t.Errorf("%q should be a schedule_kind", k)
		}
	}
	for _, k := range []string{"", "custom", "CRON"} {
		if ValidUserScriptScheduleKind(k) {
			t.Errorf("%q should not be a schedule_kind", k)
		}
	}
	for _, s := range []JobStatus{JobRunning, JobUnknown, JobKilled} {
		if !ValidUserScriptLastStatus(string(s)) {
			t.Errorf("%q should be a last_status of this source", s)
		}
	}
	for _, s := range []string{"", "success", "failed", "timeout", "warning", "x"} {
		if ValidUserScriptLastStatus(s) {
			t.Errorf("%q is not a status this source produces", s)
		}
	}
}
