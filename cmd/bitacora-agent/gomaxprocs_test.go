package main

import "testing"

func TestBoundGOMAXPROCS(t *testing.T) {
	cases := []struct {
		name    string
		env     string
		current int
		want    int
		changed bool
	}{
		{name: "many cores are bounded", current: 30, want: agentMaxProcs, changed: true},
		{name: "exactly the bound is left alone", current: agentMaxProcs, want: agentMaxProcs},
		{name: "a lower value, e.g. from a cgroup CPU quota, is never raised", current: 1, want: 1},
		{name: "an operator's GOMAXPROCS wins", env: "16", current: 16, want: 16},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			procs := tc.current
			set := func(n int) int {
				prev := procs
				if n > 0 {
					procs = n
				}
				return prev
			}
			getenv := func(key string) string {
				if key == "GOMAXPROCS" {
					return tc.env
				}
				return ""
			}
			changed := boundGOMAXPROCS(getenv, set)
			if procs != tc.want || changed != tc.changed {
				t.Fatalf("GOMAXPROCS = %d, changed = %v; want %d, %v", procs, changed, tc.want, tc.changed)
			}
		})
	}
}
