package metricml

import "time"

// instant is a time as nanoseconds since the epoch, 8 bytes where a time.Time takes 24, for the times every series
// keeps: its last sample's, its trainings', its anomalous runs'. 0 is no time.
type instant int64

// instantOf is t as an instant; the zero time is 0.
func instantOf(t time.Time) instant {
	if t.IsZero() {
		return 0
	}
	return instant(t.UnixNano())
}

// asTime is the instant as a time in UTC; 0 is the zero time.
func (i instant) asTime() time.Time {
	if i == 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(i)).UTC()
}
