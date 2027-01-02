package unraiduserscripts

import (
	"io"
	"log/slog"
	"os"
	"time"
)

// defaultZoneFile is where the host's zone is read from, as Go does at
// start-up when TZ is unset.
const defaultZoneFile = "/etc/localtime"

// zoneFileMaxBytes bounds the read of the zone file: a TZif file is a few
// kilobytes.
const zoneFileMaxBytes = 256 << 10

// zoneSource is the host's time zone, the zone the plugin writes its markers
// in and the cron schedules are evaluated in (ADR-0034, fact of
// 2026-12-31). Go reads /etc/localtime once per process, so an owner who
// changes the zone in Unraid's settings would shift every marker until the
// agent restarts; zoneSource stats the file every cycle (one stat, cheap) and
// reads it again only when its size, modification time or link target
// changed. With the file missing or unreadable the zone is UTC, exactly what
// Go does, and it is logged once per episode instead of silently. With TZ
// set, Go's local zone already follows it and the file is not read.
type zoneSource struct {
	path string

	loaded   bool
	sig      zoneSig
	loc      *time.Location
	failing  bool
	warnings int
}

type zoneSig struct {
	size   int64
	mtime  time.Time
	target string
}

// current returns the zone to use this cycle and whether it differs from
// the one returned before.
func (z *zoneSource) current() (*time.Location, bool) {
	if _, set := os.LookupEnv("TZ"); set {
		return z.settle(time.Local, false)
	}
	fi, err := os.Stat(z.path)
	if err != nil {
		return z.settle(time.UTC, true)
	}
	target, _ := os.Readlink(z.path)
	sig := zoneSig{size: fi.Size(), mtime: fi.ModTime(), target: target}
	if z.loaded && !z.failing && sig == z.sig {
		return z.loc, false
	}
	f, err := os.Open(z.path)
	if err != nil {
		return z.settle(time.UTC, true)
	}
	data, err := io.ReadAll(io.LimitReader(f, zoneFileMaxBytes))
	f.Close()
	if err != nil {
		return z.settle(time.UTC, true)
	}
	loc, err := time.LoadLocationFromTZData("Local", data)
	if err != nil {
		return z.settle(time.UTC, true)
	}
	z.sig = sig
	return z.settle(loc, false)
}

func (z *zoneSource) settle(loc *time.Location, failing bool) (*time.Location, bool) {
	if failing && !z.failing {
		z.warnings++
		slog.Warn("unraid_user_scripts: the host time zone file is missing or unreadable; reading the plugin's markers in UTC", "path", z.path)
	}
	z.failing = failing
	changed := !z.loaded || !sameZone(z.loc, loc)
	z.loaded, z.loc = true, loc
	return loc, changed
}

// sameZone compares two zones by their transitions around now and a year
// either side, which is what matters for the markers and schedules read.
func sameZone(a, b *time.Location) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	now := time.Now()
	for _, t := range []time.Time{now.AddDate(-1, 0, 0), now.AddDate(0, -6, 0), now, now.AddDate(0, 6, 0), now.AddDate(1, 0, 0)} {
		an, ao := t.In(a).Zone()
		bn, bo := t.In(b).Zone()
		if an != bn || ao != bo {
			return false
		}
	}
	return true
}
