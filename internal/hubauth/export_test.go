package hubauth

// SetPendingLimitsForTest lowers the in-flight login caps (global backstop and
// per source) so a test does not need thousands of requests.
func (a *Authenticator) SetPendingLimitsForTest(global, perSource int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.maxPending = global
	a.maxPendingPerSource = perSource
}
