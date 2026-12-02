package server

import "time"

// SetBodyTimes sets how long a body may take to come and a push may wait for its turn, for a test, until it ends.
func SetBodyTimes(t interface{ Cleanup(func()) }, body, wait time.Duration) {
	oldBody, oldWait := bodyFor, pushBodyWait
	bodyFor, pushBodyWait = body, wait
	t.Cleanup(func() { bodyFor, pushBodyWait = oldBody, oldWait })
}
