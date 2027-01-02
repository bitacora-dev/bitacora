package capabilities

import (
	"testing"
	"time"
)

// ADR-0034 section 4: jobs.unraid_user_scripts is available on Unraid with
// the plugin installed; "not Unraid" and "Unraid without the plugin" are told
// apart by their reason (and, on the hub, by storage.unraid_array).
func TestDetect_JobsUnraidUserScripts(t *testing.T) {
	cases := []struct {
		name      string
		files     map[string]string
		dirs      []string
		available bool
		reason    string
	}{
		{name: "not Unraid", dirs: []string{"/usr/local/emhttp/plugins/user.scripts"}, reason: "not running on Unraid"},
		{name: "Unraid without the plugin", files: map[string]string{"/proc/mdcmd": ""}, reason: "User Scripts plugin not installed"},
		{name: "plugin path is a file, not the plugin", files: map[string]string{"/proc/mdcmd": "", "/usr/local/emhttp/plugins/user.scripts": ""}, reason: "User Scripts plugin not installed"},
		{name: "Unraid with the plugin", files: map[string]string{"/proc/mdcmd": ""}, dirs: []string{"/usr/local/emhttp/plugins/user.scripts"}, available: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := Detect(fakeRoot(t, tc.files, tc.dirs), "01HOST", "nas-ejemplo", "0.1.0", time.Unix(0, 0).UTC())
			got, ok := m.Capabilities[JobsUnraidUserScripts]
			if !ok || got.Available != tc.available || got.Reason != tc.reason {
				t.Fatalf("jobs.unraid_user_scripts = %+v (present %v), want available=%v reason=%q", got, ok, tc.available, tc.reason)
			}
			for _, d := range m.Degraded {
				if d.Capability == string(JobsUnraidUserScripts) {
					t.Fatalf("listed as degraded on a host where it simply does not apply: %+v", d)
				}
			}
		})
	}
}
