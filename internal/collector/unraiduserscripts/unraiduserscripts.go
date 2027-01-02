// Package unraiduserscripts discovers the scripts of the Unraid "User
// Scripts" plugin and publishes them as the unraid_user_script inventory,
// plus one Job per run observed through the plugin's log markers (ADR-0034).
//
// It is read-only by construction (ADR-0012): it only opens files read-only,
// never follows a symbolic link, runs no command and imports no os/exec. What
// leaves the host is exactly ADR-0034 section 3's closed list; the script
// body, its other header keys, the log text, paths and PIDs never do.
package unraiduserscripts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/cronexpr"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/textsafe"
	"github.com/oklog/ulid/v2"
)

const (
	// CursorConfigKey relocates the job cursor (tests, non-standard state
	// directories).
	CursorConfigKey = "unraid_user_scripts_cursor_file"

	// DefaultCursorPath lives under /var/lib/bitacora, the agent's only
	// writable tree (ADR-0012), beside the other collectors' cursors.
	DefaultCursorPath = "/var/lib/bitacora/cursors/unraid-user-scripts.json"

	// Interval and Timeout are the cadence ADR-0034 section 5 fixes.
	Interval = time.Minute
	Timeout  = 10 * time.Second

	// republishInterval is the longest an unchanged snapshot goes unsent, as
	// for systemd (ADR-0034 section 5). The read-failure event is repeated
	// at the same interval while the failure lasts.
	republishInterval = 5 * time.Minute

	// maxScripts bounds the folders listed (ADR-0034 section 1).
	maxScripts = 200
	// maxDirEntries bounds how many names are read from the scripts
	// directory before sorting; plain files and folders without a script
	// count too.
	maxDirEntries = 4 * maxScripts

	// Per-file read limits of ADR-0034 section 1.
	nameMaxBytes        = 1 << 10
	descriptionMaxBytes = 4 << 10
	scheduleMaxBytes    = 256 << 10
	markerMaxBytes      = 32
	cmdlineMaxBytes     = 4 << 10

	// closeAfterCycles is how many consecutive cycles an open run with no
	// live process must be seen before it is closed as unknown: the plugin
	// writes "Script Starting" a moment before it creates the running
	// marker (pkg:startBackground.php:17 and 23).
	closeAfterCycles = 2
)

// Where the plugin keeps things (ADR-0034, "Cómo guarda las cosas el
// plugin"). The anchors are opened normally; everything below them is walked
// one component at a time without following links.
const (
	defaultBootAnchor = "/boot"
	defaultTmpAnchor  = "/tmp"
	defaultProcRoot   = "/proc"
)

var (
	bootParts = []string{"config", "plugins", "user.scripts"}
	tmpParts  = []string{"user.scripts"}
)

// pluginScriptsDir is how schedule.json names a script: by its absolute
// path on the Unraid host (pkg:exec.php:140-157), whatever the anchor this
// collector reads it from.
const pluginScriptsDir = "/boot/config/plugins/user.scripts/scripts"

// scheduleChars is the character set a custom expression may use to leave
// the host (ADR-0034 section 3).
var scheduleChars = regexp.MustCompile(`^[0-9A-Za-z*,/ -]+$`)

// Collector implements collector.Collector.
type Collector struct {
	hostID     string
	cursorPath string
	bootAnchor string
	tmpAnchor  string
	procRoot   string
	// tmpOwner is the owner every directory under /tmp/user.scripts must
	// have: root in production.
	tmpOwner uint32
	// loc is the host zone the markers are read and the schedules are
	// evaluated in; zone refreshes it every cycle (nil in tests that fix
	// loc).
	loc  *time.Location
	zone *zoneSource
	now  func() time.Time

	mu        sync.Mutex
	entries   map[string]*entry // by folder name
	schedule  scheduleCache
	cursor    map[string]cursorEntry
	firstSeen map[string]time.Time
	published publication
	failure   failureState
	logBuf    []byte
	// cursorDirty is set when the cursor changed this cycle.
	cursorDirty bool
	// reads counts file reads (tests check that unchanged files are not
	// read again).
	reads int
}

// entry is what is remembered about one script folder between cycles.
type entry struct {
	nameSig, descSig, scriptSig fileSig
	name, description           string
	hdr                         header
	scriptErr                   bool

	logSig  fileSig
	haveLog bool
	runs    []run
	// openSeen counts consecutive cycles the run that started at openStart
	// was the last one, open, with no live process.
	openSeen  int
	openStart time.Time
}

type scheduleCache struct {
	sig     fileSig
	loaded  bool
	missing bool
	bad     bool
	entries map[string]scheduleEntry
}

type scheduleEntry struct {
	Frequency string `json:"frequency"`
	Custom    string `json:"custom"`
}

type publication struct {
	digest [sha256.Size]byte
	at     time.Time
	sent   bool
}

type failureState struct {
	failing  bool
	reason   string
	reported time.Time
}

// New returns a collector with production defaults.
func New() *Collector {
	return &Collector{
		cursorPath: DefaultCursorPath,
		bootAnchor: defaultBootAnchor,
		tmpAnchor:  defaultTmpAnchor,
		procRoot:   defaultProcRoot,
		zone:       &zoneSource{path: defaultZoneFile},
		now:        time.Now,
	}
}

// Name implements collector.Collector.
func (c *Collector) Name() string { return "unraid_user_scripts" }

// Requires implements collector.Collector: only an Unraid host with the
// plugin installed runs it (ADR-0034 section 4).
func (c *Collector) Requires() []collector.Capability {
	return []collector.Capability{capabilities.JobsUnraidUserScripts}
}

// Init implements collector.Collector.
func (c *Collector) Init(_ context.Context, cfg collector.Config, host *collector.HostInfo) error {
	if host != nil {
		c.hostID = host.ID
	}
	if v, ok := cfg[CursorConfigKey].(string); ok && v != "" {
		c.cursorPath = v
	}
	if c.loc == nil && c.zone == nil {
		c.loc = time.Local
	}
	if c.now == nil {
		c.now = time.Now
	}
	c.entries = map[string]*entry{}
	c.firstSeen = map[string]time.Time{}
	return nil
}

// refreshZone picks up a change of the host zone. The logs already parsed
// are read again at once in the new zone: their markers carry no zone.
func (c *Collector) refreshZone() {
	if c.zone == nil {
		return
	}
	loc, changed := c.zone.current()
	if !changed && c.loc != nil {
		return
	}
	if c.loc != nil {
		for _, e := range c.entries {
			e.haveLog, e.logSig = false, fileSig{}
		}
	}
	c.loc = loc
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

// Collect implements collector.Collector. One cycle stats every file it
// knows and reads a file again only when its size or mtime changed; the
// running marker and its /proc/<pid>/cmdline are read every cycle, because
// a live process is exactly what changes without touching any file.
//
// A failure to read the scripts directory publishes no snapshot at all (the
// hub keeps the previous one and shows it stale) and emits a read-failure
// event; a failure on one folder publishes that entry marked unreadable.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.entries == nil {
		c.entries = map[string]*entry{}
	}
	if c.firstSeen == nil {
		c.firstSeen = map[string]time.Time{}
	}
	if c.cursor == nil {
		c.cursor = loadCursor(c.cursorPath)
	}
	now := c.now()
	c.refreshZone()

	boot := walker{anchor: c.bootAnchor}
	scriptsDir, err := boot.openDir(append(bootParts, "scripts")...)
	if err != nil {
		c.reportFailure(sink, err, now)
		return nil
	}
	folders, truncated, err := listFolders(scriptsDir)
	if err != nil {
		scriptsDir.Close()
		c.reportFailure(sink, err, now)
		return nil
	}
	c.failure = failureState{}

	c.refreshSchedule(boot)
	tmp := c.openTmp()
	if tmp.root != nil {
		defer tmp.close()
	}

	var items []schema.InventoryItem
	degraded := map[string]bool{}
	if truncated {
		degraded[schema.UserScriptsDegradedTooManyScripts] = true
	}
	seenIDs := map[string]bool{}
	live := map[string]bool{}
	var firstErr error
	for _, folder := range folders {
		if err := ctx.Err(); err != nil {
			scriptsDir.Close()
			return err
		}
		if len(items) == maxScripts {
			degraded[schema.UserScriptsDegradedTooManyScripts] = true
			break
		}
		isScript, readable := c.probeFolder(scriptsDir, folder)
		if !isScript {
			continue
		}
		id := textsafe.OneLine(folder, schema.UserScriptMaxIDRunes)
		switch {
		case strings.TrimSpace(id) == "":
			degraded[schema.UserScriptsDegradedInvalidID] = true
			continue
		case seenIDs[id]:
			degraded[schema.UserScriptsDegradedIDCollision] = true
			continue
		}
		seenIDs[id] = true
		live[folder] = true
		if _, ok := c.firstSeen[folder]; !ok {
			c.firstSeen[folder] = now
		}
		item := schema.InventoryItem{ID: id, Name: id, Attrs: schema.Labels{schema.UserScriptAttrSource: schema.SourceUnraidUserScripts}}
		if !readable {
			item.Attrs[schema.UserScriptAttrUnreadable] = "true"
			items = append(items, item)
			continue
		}
		e := c.entries[folder]
		if e == nil {
			e = &entry{}
			c.entries[folder] = e
		}
		c.refreshEntry(scriptsDir, folder, e)
		if err := c.describe(&item, folder, e, tmp, sink, now); err != nil && firstErr == nil {
			firstErr = err
		}
		items = append(items, item)
	}
	scriptsDir.Close()
	for folder := range c.entries {
		if !live[folder] {
			delete(c.entries, folder)
			delete(c.firstSeen, folder)
		}
	}
	c.publish(sink, items, degraded, now)
	if err := c.saveCursor(live); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// listFolders returns the directory's entry names, sorted. truncated is true
// when it holds more than maxDirEntries names.
func listFolders(dir *os.File) ([]string, bool, error) {
	names, err := dir.Readdirnames(maxDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	truncated := len(names) > maxDirEntries
	if truncated {
		names = names[:maxDirEntries]
	}
	sort.Strings(names)
	return names, truncated, nil
}

// probeFolder says whether a directory entry is a script (a folder with a
// script file, pkg:Userscripts.page:22-28) and whether it can be read. A
// symbolic link, or a folder that cannot be opened, is listed as unreadable
// rather than left out (ADR-0034 section 2).
func (c *Collector) probeFolder(scriptsDir *os.File, folder string) (isScript, readable bool) {
	isDir, err := entryIsDir(scriptsDir, folder)
	if err != nil {
		return errors.Is(err, errUnsafe), false
	}
	if !isDir {
		return false, false
	}
	dir, err := walker{}.openDirAt(scriptsDir, folder)
	if err != nil {
		return true, false
	}
	defer dir.Close()
	if _, err := statIn(dir, "script"); err != nil {
		if isNotExist(err) {
			return false, false
		}
		return true, false
	}
	return true, true
}

// refreshEntry re-reads name, description and the script header when their
// size or mtime changed.
func (c *Collector) refreshEntry(scriptsDir *os.File, folder string, e *entry) {
	dir, err := walker{}.openDirAt(scriptsDir, folder)
	if err != nil {
		e.scriptErr = true
		return
	}
	defer dir.Close()
	e.name = c.refreshText(dir, "name", nameMaxBytes, &e.nameSig, e.name)
	e.description = c.refreshText(dir, "description", descriptionMaxBytes, &e.descSig, e.description)

	sig, err := statIn(dir, "script")
	if err != nil {
		e.scriptErr, e.scriptSig, e.hdr = true, fileSig{}, header{}
		return
	}
	if sig == e.scriptSig && !e.scriptErr && e.hdr.ok {
		return
	}
	f, sig, err := openFileIn(dir, "script")
	if err != nil {
		e.scriptErr, e.scriptSig, e.hdr = true, fileSig{}, header{}
		return
	}
	c.reads++
	hdr, err := readHeader(f)
	f.Close()
	e.scriptSig, e.hdr, e.scriptErr = sig, hdr, err != nil || !hdr.ok
}

// refreshText returns the content of an optional small file, re-reading it
// only when it changed. A missing file is "" (the plugin falls back to the
// header); an unreadable one is "" too.
func (c *Collector) refreshText(dir *os.File, name string, limit int, sig *fileSig, prev string) string {
	cur, err := statIn(dir, name)
	if err != nil {
		*sig = fileSig{}
		return ""
	}
	if cur == *sig && cur.size > 0 {
		return prev
	}
	f, cur, err := openFileIn(dir, name)
	if err != nil {
		*sig = fileSig{}
		return ""
	}
	defer f.Close()
	c.reads++
	data, _, err := readBounded(f, limit)
	if err != nil {
		*sig = fileSig{}
		return ""
	}
	*sig = cur
	return trimPartialRune(string(data))
}

// trimPartialRune drops a multi-byte sequence a bounded read cut at the end.
func trimPartialRune(s string) string {
	for i := 1; i < utf8.UTFMax && i <= len(s); i++ {
		tail := s[len(s)-i:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRuneInString(tail) {
				return s[:len(s)-i]
			}
			return s
		}
	}
	return s
}

// refreshSchedule re-reads schedule.json when it changed.
func (c *Collector) refreshSchedule(boot walker) {
	dir, err := boot.openDir(bootParts...)
	if err != nil {
		c.schedule = scheduleCache{loaded: true, bad: true}
		return
	}
	defer dir.Close()
	sig, err := statIn(dir, "schedule.json")
	switch {
	case isNotExist(err):
		c.schedule = scheduleCache{loaded: true, missing: true}
		return
	case err != nil:
		c.schedule = scheduleCache{loaded: true, bad: true}
		return
	case c.schedule.loaded && !c.schedule.missing && sig == c.schedule.sig:
		return
	}
	f, sig, err := openFileIn(dir, "schedule.json")
	if err != nil {
		c.schedule = scheduleCache{loaded: true, bad: true}
		return
	}
	defer f.Close()
	c.reads++
	data, truncated, err := readBounded(f, scheduleMaxBytes)
	if err != nil || truncated {
		c.schedule = scheduleCache{loaded: true, bad: true, sig: sig}
		return
	}
	var raw map[string]scheduleEntry
	if json.Unmarshal(data, &raw) != nil {
		c.schedule = scheduleCache{loaded: true, bad: true, sig: sig}
		return
	}
	entries := make(map[string]scheduleEntry, len(raw))
	for key, v := range raw {
		p := path.Clean(key)
		if path.Base(p) != "script" || path.Dir(path.Dir(p)) != pluginScriptsDir {
			continue
		}
		entries[path.Base(path.Dir(p))] = v
	}
	c.schedule = scheduleCache{loaded: true, sig: sig, entries: entries}
}

// tmpTree holds the /tmp/user.scripts directories open for one cycle. ok is
// false when /tmp/user.scripts exists but failed the ownership or
// no-symlink rule: then no running marker or log can be trusted.
type tmpTree struct {
	root, running, logs *os.File
	ok                  bool
}

func (t tmpTree) close() {
	for _, f := range []*os.File{t.root, t.running, t.logs} {
		if f != nil {
			f.Close()
		}
	}
}

func (c *Collector) tmpWalker() walker {
	return walker{anchor: c.tmpAnchor, checkOwner: true, owner: c.tmpOwner}
}

func (c *Collector) openTmp() tmpTree {
	w := c.tmpWalker()
	root, err := w.openDir(tmpParts...)
	if err != nil {
		// Absent (nothing ran since boot, or the plugin is not installed)
		// is fine; anything else is untrusted.
		return tmpTree{ok: isNotExist(err)}
	}
	t := tmpTree{root: root, ok: true}
	t.running, err = w.openDirAt(root, "running")
	if err != nil && !isNotExist(err) {
		t.ok = false
	}
	t.logs, err = w.openDirAt(root, "tmpScripts")
	if err != nil && !isNotExist(err) {
		t.ok = false
	}
	return t
}

// describe fills the item's attributes for a readable folder and emits the
// Jobs for runs not emitted yet.
func (c *Collector) describe(item *schema.InventoryItem, folder string, e *entry, tmp tmpTree, sink collector.Sink, now time.Time) error {
	a := item.Attrs
	if e.scriptErr {
		a[schema.UserScriptAttrUnreadable] = "true"
	}
	// Visible name: name file, then the header's #name=, then the folder
	// (pkg:Userscripts.page:31-36).
	name := strings.TrimSpace(e.name)
	if name == "" {
		name = strings.TrimSpace(e.hdr.name)
	}
	if n := strings.TrimSpace(textsafe.OneLine(name, schema.UserScriptMaxNameRunes)); n != "" {
		item.Name = n
	}
	desc := e.description
	if strings.TrimSpace(desc) == "" {
		desc = e.hdr.description
	}
	// Line breaks become spaces before sanitising (ADR-0034 section 3).
	desc = lineBreaks.Replace(desc)
	if d := strings.TrimSpace(textsafe.OneLine(desc, schema.UserScriptMaxDescriptionRunes)); d != "" {
		a[schema.UserScriptAttrDescription] = textsafe.Truncate(d, schema.UserScriptMaxDescriptionRunes)
	}
	setTrue(a, schema.UserScriptAttrRequiresArrayStarted, e.hdr.arrayStarted)
	setTrue(a, schema.UserScriptAttrSkipsDuringParity, e.hdr.noParity)
	setTrue(a, schema.UserScriptAttrForegroundOnly, e.hdr.foregroundOnly)

	// Running marker and log, under the /tmp rule.
	var liveSince time.Time
	running := false
	if !tmp.ok {
		a[schema.UserScriptAttrUnreadable] = "true"
	} else {
		var unsafe bool
		running, liveSince, unsafe = c.checkRunning(tmp, folder, a)
		if c.refreshLog(tmp, folder, e) {
			unsafe = true
		}
		if unsafe {
			a[schema.UserScriptAttrUnreadable] = "true"
		}
	}

	err := c.emitRuns(item.ID, folder, e, running, sink)
	last := c.lastRun(folder, e, running)
	if last != nil {
		a[schema.UserScriptAttrLastStartedAt] = rfc3339(last.start)
		if !last.finish.IsZero() {
			a[schema.UserScriptAttrLastFinishedAt] = rfc3339(last.finish)
		}
		if last.status != "" {
			a[schema.UserScriptAttrLastStatus] = string(last.status)
		}
	}
	if running {
		a[schema.UserScriptAttrRunningSince] = rfc3339(liveSince)
	}
	c.describeSchedule(a, folder, e, last)
	return err
}

func setTrue(a schema.Labels, key string, v bool) {
	if v {
		a[key] = "true"
	}
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// describeSchedule maps the plugin's frequency to schedule_kind (ADR-0034
// section 2) and, for a custom expression the evaluator understands, works
// out next_expected in the host's zone from the last observed start (or, with
// none, from when this process first saw the script).
func (c *Collector) describeSchedule(a schema.Labels, folder string, e *entry, last *lastRunInfo) {
	if e.hdr.foregroundOnly {
		// Never launched by a trigger (pkg:startSchedule.php:30-32).
		a[schema.UserScriptAttrScheduleKind] = schema.UserScriptScheduleManualOnly
		return
	}
	if c.schedule.bad {
		a[schema.UserScriptAttrScheduleUnreadable] = "true"
		return
	}
	se, ok := c.schedule.entries[folder]
	if !ok {
		a[schema.UserScriptAttrScheduleKind] = schema.UserScriptScheduleManualOnly
		return
	}
	kind, known := map[string]string{
		"disabled": schema.UserScriptScheduleDisabled,
		"hourly":   schema.UserScriptScheduleHourly,
		"daily":    schema.UserScriptScheduleDaily,
		"weekly":   schema.UserScriptScheduleWeekly,
		"monthly":  schema.UserScriptScheduleMonthly,
		"start":    schema.UserScriptScheduleArrayStart,
		"stop":     schema.UserScriptScheduleArrayStop,
		"boot":     schema.UserScriptScheduleFirstArrayStart,
		"custom":   schema.UserScriptScheduleCron,
	}[se.Frequency]
	if !known {
		a[schema.UserScriptAttrScheduleUnreadable] = "true"
		return
	}
	a[schema.UserScriptAttrScheduleKind] = kind
	if kind != schema.UserScriptScheduleCron {
		return
	}
	expr := strings.TrimSpace(se.Custom)
	if expr == "" || len(expr) > schema.UserScriptMaxScheduleBytes || !scheduleChars.MatchString(expr) {
		a[schema.UserScriptAttrScheduleUnreadable] = "true"
		return
	}
	a[schema.UserScriptAttrSchedule] = expr
	sched, err := cronexpr.Parse(expr)
	if err != nil {
		return // shown as text, no date: "schedule not understood"
	}
	anchor := c.firstSeen[folder]
	if last != nil {
		anchor = last.start
	}
	if next, ok := sched.Next(anchor, c.loc); ok {
		a[schema.UserScriptAttrNextExpected] = rfc3339(next)
	}
}

// checkRunning reads the running marker and verifies its PID is a live
// startBackground.php (ADR-0034 section 2). unsafe reports a marker that
// failed the no-symlink or regular-file rule.
func (c *Collector) checkRunning(tmp tmpTree, folder string, a schema.Labels) (running bool, since time.Time, unsafe bool) {
	if tmp.running == nil {
		return false, time.Time{}, false
	}
	f, sig, err := openFileIn(tmp.running, folder)
	if err != nil {
		return false, time.Time{}, !isNotExist(err)
	}
	c.reads++
	data, _, err := readBounded(f, markerMaxBytes)
	f.Close()
	if err == nil && c.processIsPlugin(strings.TrimSpace(string(data))) {
		return true, sig.mtime, false
	}
	a[schema.UserScriptAttrRunningUnverified] = "true"
	return false, time.Time{}, false
}

// processIsPlugin reads /proc/<pid>/cmdline, compares it and drops it.
func (c *Collector) processIsPlugin(pid string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 || strconv.Itoa(n) != pid {
		return false
	}
	f, err := os.Open(c.procRoot + "/" + pid + "/cmdline")
	if err != nil {
		return false
	}
	defer f.Close()
	c.reads++
	data, _, err := readBounded(f, cmdlineMaxBytes)
	return err == nil && strings.Contains(string(data), "startBackground.php")
}

// refreshLog re-reads the tail of the run log when its size or mtime
// changed, keeping only the runs its marker lines describe. unsafe reports a
// log or log folder that failed the /tmp rule.
func (c *Collector) refreshLog(tmp tmpTree, folder string, e *entry) (unsafe bool) {
	if tmp.logs == nil {
		e.haveLog, e.runs, e.logSig = false, nil, fileSig{}
		return false
	}
	dir, err := c.tmpWalker().openDirAt(tmp.logs, folder)
	if err != nil {
		e.haveLog, e.runs, e.logSig = false, nil, fileSig{}
		return !isNotExist(err)
	}
	defer dir.Close()
	sig, err := statIn(dir, "log.txt")
	if err != nil {
		e.haveLog, e.runs, e.logSig = false, nil, fileSig{}
		return !isNotExist(err)
	}
	if e.haveLog && sig == e.logSig {
		return false
	}
	f, sig, err := openFileIn(dir, "log.txt")
	if err != nil {
		e.haveLog, e.runs, e.logSig = false, nil, fileSig{}
		return !isNotExist(err)
	}
	defer f.Close()
	c.reads++
	if c.logBuf == nil {
		c.logBuf = make([]byte, logTailBytes)
	}
	off := sig.size - logTailBytes
	if off < 0 {
		off = 0
	}
	n, err := f.ReadAt(c.logBuf[:sig.size-off], off)
	if err != nil && n == 0 && sig.size > 0 {
		e.haveLog, e.runs, e.logSig = false, nil, fileSig{}
		return false
	}
	e.runs = dropFutureRuns(parseRuns(c.logBuf[:n], off > 0, sig.mtime, c.loc), c.now().Add(schema.UserScriptMaxStartAhead))
	// Nothing but the parsed markers is kept: clear the buffer so no log
	// text outlives the cycle.
	clear(c.logBuf[:n])
	e.haveLog, e.logSig = true, sig
	return false
}

// lastRunInfo is the most recent run as the inventory reports it.
type lastRunInfo struct {
	start, finish time.Time
	status        schema.JobStatus
}

func (c *Collector) lastRun(folder string, e *entry, running bool) *lastRunInfo {
	cur := c.cursor[folder]
	if len(e.runs) > 0 {
		r := e.runs[len(e.runs)-1]
		status, finish, _ := runOutcome(r, running)
		if !r.closed && !running {
			// Open with no live process: its outcome is only stated once
			// emitRuns confirmed it.
			status = ""
			if cur.Start.Equal(r.start) {
				status = cur.Status
			}
		}
		return &lastRunInfo{start: r.start, finish: finish, status: status}
	}
	if cur.Start.IsZero() {
		return nil
	}
	return &lastRunInfo{start: cur.Start, finish: cur.Finish, status: cur.Status}
}

// runOutcome is the Job status of a run (ADR-0034 section 2): Finished →
// unknown with its end; aborted → killed with an approximate end; open and
// alive → running; open without a live process → unknown with no end
// (only once confirmed, see emitRuns).
func runOutcome(r run, alive bool) (schema.JobStatus, time.Time, bool) {
	switch {
	case r.aborted:
		return schema.JobKilled, r.abortEnd, true
	case r.closed:
		return schema.JobUnknown, r.finish, false
	case alive:
		return schema.JobRunning, time.Time{}, false
	}
	return schema.JobUnknown, time.Time{}, false
}

// emitRuns turns every run newer than the cursor into a Job, and a running
// one into a running Job that is closed with the same ID later. The cursor
// only advances once the sink accepted the Job.
func (c *Collector) emitRuns(id, folder string, e *entry, alive bool, sink collector.Sink) error {
	cur := c.cursor[folder]
	var firstErr error
	for i, r := range e.runs {
		if r.start.Before(cur.Start) || (r.start.Equal(cur.Start) && cur.Terminal) {
			continue
		}
		lastOne := i == len(e.runs)-1
		status, finish, approx := runOutcome(r, alive && lastOne)
		if !r.closed && lastOne && status == schema.JobUnknown {
			// Open with no live process: confirm over consecutive cycles.
			if !e.openStart.Equal(r.start) {
				e.openStart, e.openSeen = r.start, 0
			}
			e.openSeen++
			if e.openSeen < closeAfterCycles {
				continue
			}
		}
		if status == schema.JobRunning {
			e.openSeen = 0
			if r.start.Equal(cur.Start) && cur.Status == schema.JobRunning {
				continue // already reported as running
			}
		}
		job := schema.Job{
			ID:                    jobID(c.hostID, folder, r.start),
			JobName:               id,
			HostID:                c.hostID,
			StartedAt:             r.start,
			FinishedAt:            finish,
			FinishedAtApproximate: approx,
			Status:                status,
			Trigger:               schema.TriggerUnraidUserScripts,
			Schema:                schema.CurrentSchemaVersion,
		}
		if err := appendJob(sink, job); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		cur = cursorEntry{Start: r.start, Terminal: status.Terminal(), Status: status, Finish: finish}
		c.cursor[folder] = cur
		c.cursorDirty = true
	}
	e.runs = dropEmitted(e.runs, cur)
	return firstErr
}

// dropEmitted keeps only the runs later cycles still need: those the cursor
// has not finished with, and always the last one (lastRun reports it). A
// 64 KiB log tail holds hundreds of runs; keeping them all after their Jobs
// reached the sink would cost memory for nothing (ADR-0034 section 5). The
// kept runs get a fresh backing array so the old one can be collected.
func dropEmitted(runs []run, cur cursorEntry) []run {
	i := 0
	for i < len(runs)-1 && (runs[i].start.Before(cur.Start) || (runs[i].start.Equal(cur.Start) && cur.Terminal)) {
		i++
	}
	if i == 0 {
		return runs
	}
	return slices.Clone(runs[i:])
}

// lineBreaks turns a description's line breaks into spaces; built once.
var lineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// jobID is deterministic in the host, the folder and the start, so reading
// the same log again (or after a restart with a lost cursor) produces the
// same ID and the hub's insert-if-absent keeps one run.
func jobID(hostID, folder string, start time.Time) string {
	sum := sha256.Sum256([]byte(hostID + "\x00" + folder + "\x00" + start.UTC().Format(time.RFC3339Nano)))
	return "unraid-us-" + hex.EncodeToString(sum[:16])
}

// appendJob prefers a Sink that reports whether the Job reached the durable
// buffer; a plain Sink is trusted.
func appendJob(sink collector.Sink, job schema.Job) error {
	if a, ok := sink.(interface{ AppendJob(schema.Job) error }); ok {
		return a.AppendJob(job)
	}
	if j, ok := sink.(interface{ Job(schema.Job) }); ok {
		j.Job(job)
	}
	return nil
}

// publish hands the snapshot to the sink when it changed or is
// republishInterval old.
func (c *Collector) publish(sink collector.Sink, items []schema.InventoryItem, degraded map[string]bool, now time.Time) {
	var header schema.Labels
	if len(degraded) > 0 {
		reasons := make([]string, 0, len(degraded))
		for r := range degraded {
			reasons = append(reasons, r)
		}
		sort.Strings(reasons)
		header = schema.Labels{schema.UserScriptsHeaderDegraded: strings.Join(reasons, ",")}
	}
	digest := digestOf(items, header)
	if c.published.sent && c.published.digest == digest && now.Sub(c.published.at) < republishInterval {
		return
	}
	if items == nil {
		items = []schema.InventoryItem{}
	}
	sink.Inventory(schema.Inventory{
		HostID:     c.hostID,
		Kind:       schema.InventoryUnraidUserScript,
		ReportedAt: now.UTC(),
		Schema:     schema.CurrentSchemaVersion,
		Attrs:      header,
		Items:      items,
	})
	c.published = publication{digest: digest, at: now, sent: true}
}

func digestOf(items []schema.InventoryItem, header schema.Labels) [sha256.Size]byte {
	data, _ := json.Marshal(struct {
		H schema.Labels
		I []schema.InventoryItem
	}{header, items})
	return sha256.Sum256(data)
}

// reportFailure emits the read-failure event when the failure starts, when
// its reason changes, and then every republishInterval while it lasts. The
// event carries a closed reason, never the error text (which could hold a
// path).
func (c *Collector) reportFailure(sink collector.Sink, err error, now time.Time) {
	reason := schema.UserScriptsReadFailedUnreadable
	if isNotExist(err) {
		reason = schema.UserScriptsReadFailedMissing
	}
	if c.failure.failing && c.failure.reason == reason && now.Sub(c.failure.reported) < republishInterval {
		return
	}
	sink.Event(schema.Event{
		ID:          ulid.Make().String(),
		TS:          now.UTC(),
		HostID:      c.hostID,
		Source:      c.Name(),
		Type:        schema.UserScriptsReadFailedEventType,
		Severity:    schema.SeverityWarn,
		Title:       "Unraid User Scripts: the scripts directory cannot be read",
		Attrs:       schema.Labels{"reason": reason},
		Fingerprint: schema.UserScriptsReadFailedEventType,
		Schema:      schema.CurrentSchemaVersion,
	})
	c.failure = failureState{failing: true, reason: reason, reported: now}
}
