package remotewrite

import (
	"errors"
	"math"
	"reflect"
	"testing"
)

func request() Request {
	return Request{Series: []Series{
		{
			Labels:  []Label{{"__name__", "node_cpu_seconds_total"}, {"host", "web1.example.com"}, {"__replica__", "prom-a"}},
			Samples: []Sample{{Value: 12.5, Timestamp: 1_795_550_007_123}, {Value: 13, Timestamp: 1_795_550_067_123}},
		},
		{
			Labels:  []Label{{"__name__", "up"}, {"job", "node"}},
			Samples: []Sample{{Value: math.Float64frombits(StaleNaN), Timestamp: -1}},
		},
	}}
}

// TestRoundTrip: a request Encode writes decodes to the same series, stale markers and negative times included.
func TestRoundTrip(t *testing.T) {
	want := request()
	got, n, err := Decode(Encode(want), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 || len(got.Series) != 2 || !reflect.DeepEqual(got.Series[0], want.Series[0]) || !reflect.DeepEqual(got.Series[1].Labels, want.Series[1].Labels) ||
		!IsStale(got.Series[1].Samples[0].Value) || got.Series[1].Samples[0].Timestamp != -1 {
		t.Errorf("decoded %+v, want %+v", got, want)
	}
}

// TestUnsnappy: each kind of element snappy writes, literals of every length form and copies that overlap what they
// write; and what's broken or too large, refused before allocating.
func TestUnsnappy(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []byte
		want string
		err  error
	}{
		{"a short literal", []byte{3, 2 << 2, 'a', 'b', 'c'}, "abc", nil},
		{"a literal with a one-byte length", append([]byte{61, 60 << 2, 60}, []byte("0123456789012345678901234567890123456789012345678901234567890")...), "0123456789012345678901234567890123456789012345678901234567890", nil},
		{"a one-byte-offset copy, overlapping", []byte{12, 3 << 2, 'a', 'b', 'c', 'd', 4<<2 | 1, 4}, "abcdabcdabcd", nil},
		{"a two-byte-offset copy", []byte{8, 3 << 2, 'w', 'x', 'y', 'z', 3<<2 | 2, 4, 0}, "wxyzwxyz", nil},
		{"a four-byte-offset copy", []byte{6, 2 << 2, 'p', 'q', 'r', 2<<2 | 3, 3, 0, 0, 0}, "pqrpqr", nil},
		{"no length", nil, "", ErrCorrupt},
		{"too large for the limit", []byte{0xff, 0xff, 0xff, 0x7f}, "", ErrTooLarge},
		{"a literal past its end", []byte{3, 4 << 2, 'a'}, "", ErrCorrupt},
		{"a copy before the start", []byte{4, 0 << 2, 'a', 4<<2 | 1, 9}, "", ErrCorrupt},
		{"shorter than it says", []byte{9, 2 << 2, 'a', 'b', 'c'}, "", ErrCorrupt},
	} {
		got, err := unsnappy(tc.in, 1<<16)
		if !errors.Is(err, tc.err) || err == nil && string(got) != tc.want {
			t.Errorf("%s: %q, %v; want %q, %v", tc.name, got, err, tc.want, tc.err)
		}
	}
}

// TestDecodeRefuses: a body that isn't snappy, a snappy body that isn't a WriteRequest, and one over the limit.
func TestDecodeRefuses(t *testing.T) {
	if _, _, err := Decode([]byte("not snappy at all"), 1<<20); !errors.Is(err, ErrCorrupt) {
		t.Errorf("not snappy: %v", err)
	}
	if _, _, err := Decode(snappy([]byte{0x0a, 0xff, 0x01}), 1<<20); !errors.Is(err, ErrCorrupt) {
		t.Errorf("a series cut short: %v", err)
	}
	if _, _, err := Decode(Encode(request()), 16); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over the limit: %v", err)
	}
}

// TestDecodeEmptyAndLimits: series without samples are counted, with the histograms and exemplars a request carried,
// and cost no memory: once, 1.5 MB of them decoded to 2 GB. A request past the series, sample or label limits is
// refused as too large.
func TestDecodeEmptyAndLimits(t *testing.T) {
	req := Request{Series: []Series{{Labels: []Label{{"__name__", "up"}}, Samples: []Sample{{Value: 1, Timestamp: 1}}}}}
	for range 200_000 {
		req.Series = append(req.Series, Series{})
	}
	body := Encode(req)
	var got Request
	allocs := testing.AllocsPerRun(1, func() {
		var err error
		if got, _, err = Decode(body, 64<<20); err != nil {
			t.Fatal(err)
		}
	})
	if len(got.Series) != 1 || got.Empty != 200_000 || allocs > 100 {
		t.Errorf("%d series kept, %d empty, %v allocations; want the one with a sample, 200,000 empty, and few allocations", len(got.Series), got.Empty, allocs)
	}

	one := func(labels, samples int) Series {
		s := Series{}
		for i := range labels {
			s.Labels = append(s.Labels, Label{Name: "l" + string(rune('a'+i%26)) + string(rune('a'+i/26%26)), Value: "v"})
		}
		for i := range samples {
			s.Samples = append(s.Samples, Sample{Value: 1, Timestamp: int64(i)})
		}
		return s
	}
	many := Request{}
	for range MaxSeries + 1 {
		many.Series = append(many.Series, one(1, 1))
	}
	for name, r := range map[string]Request{
		"too many series":  many,
		"too many samples": {Series: []Series{one(1, MaxSamples+1)}},
		"too many labels":  {Series: []Series{one(MaxLabels+1, 1)}},
	} {
		if _, _, err := Decode(Encode(r), 64<<20); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: %v, want too large", name, err)
		}
	}
	if _, _, err := Decode(Encode(Request{Series: []Series{one(MaxLabels, 1000)}}), 64<<20); err != nil {
		t.Errorf("at the limits: %v", err)
	}
}

// FuzzDecode: whatever arrives, Decode returns a request or one of its errors, never panics, and never decodes past
// its limit.
func FuzzDecode(f *testing.F) {
	f.Add(Encode(request()))
	f.Add([]byte{12, 3 << 2, 'a', 'b', 'c', 'd', 4<<2 | 1, 4})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0x0f})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, n, err := Decode(b, 1<<16)
		if err != nil && !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrTooLarge) {
			t.Fatalf("an error of no kind: %v", err)
		}
		if n > 1<<16 {
			t.Fatalf("decoded %d bytes past the limit", n)
		}
	})
}
