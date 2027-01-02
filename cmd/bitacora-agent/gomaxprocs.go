package main

// agentMaxProcs bounds how many OS threads the agent runs Go code on at once.
//
// The Go runtime defaults GOMAXPROCS to the number of CPUs the process may
// use (the cgroup CPU limit, when there is one). On a many-core host with no
// limit that is dozens of Ps for a daemon whose steady work is one 1 Hz
// sampler and a few collectors every 5–30 s, all of them waiting on /proc,
// /sys, the system bus or a socket far more than computing. Every extra P
// costs CPU without doing work for it: idle Ps spin looking for goroutines
// to steal, and the garbage collector starts an idle mark worker on each of
// them. On a 30-core host that overhead was a fifth of the agent's steady
// CPU (ADR-0024 investigation), while collection latency did not improve
// with more Ps: with every collector of a 30 s tick firing at once beside
// the black box, the slowest Collect took 46 ms with 30 Ps and 45 ms with 2,
// against hard timeouts of 2 s and more.
const agentMaxProcs = 2

// boundGOMAXPROCS lowers GOMAXPROCS to agentMaxProcs and reports whether it
// did. It never raises it, so a cgroup CPU limit below the bound keeps
// applying, and it leaves an explicit GOMAXPROCS from the operator alone.
// set is runtime.GOMAXPROCS; getenv is os.Getenv.
//
// Setting GOMAXPROCS stops the runtime from following later changes of the
// cgroup CPU limit. A limit lowered below agentMaxProcs while the agent runs
// is therefore applied at the next restart.
func boundGOMAXPROCS(getenv func(string) string, set func(int) int) bool {
	if getenv("GOMAXPROCS") != "" {
		return false
	}
	if set(0) <= agentMaxProcs {
		return false
	}
	set(agentMaxProcs)
	return true
}
