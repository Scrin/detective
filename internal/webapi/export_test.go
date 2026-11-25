package webapi

import "time"

// SetStreamPace sets the stream's pacing for a test, and returns what puts it back.
func SetStreamPace(every, jury, ping time.Duration) func() {
	e, j, p := streamEvery, streamJuryEvery, streamPing
	streamEvery, streamJuryEvery, streamPing = every, jury, ping
	return func() { streamEvery, streamJuryEvery, streamPing = e, j, p }
}
