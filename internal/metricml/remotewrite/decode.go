// Package remotewrite reads Prometheus's remote_write 1.0 requests: snappy-compressed protobuf, decoded with protowire
// and a snappy decoder of its own, so it needs no generated code and no new dependency. It reads the series' labels
// and samples, and counts what the learned models don't take: native histograms, exemplars and metadata.
package remotewrite

import (
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
)

// Request is one remote_write request: its series that carry samples, and what it carried that isn't read, counted:
// native histogram samples, exemplars, metadata entries, and series without samples, which aren't kept.
type Request struct {
	Series     []Series
	Histograms int
	Exemplars  int
	Metadata   int
	Empty      int
}

// Series is one series of a request: its labels, and its samples in the order sent.
type Series struct {
	Labels  []Label
	Samples []Sample
}

// The most one request may hold, past which Decode refuses it with ErrTooLarge: far more than Prometheus sends
// (max_samples_per_send is 2,000 by default), and little enough memory once decoded. The byte limit alone doesn't
// bound that, as a message of a few bytes decodes to a struct of tens.
const (
	MaxSeries  = 100_000
	MaxSamples = 500_000
	// MaxLabels is a series' labels.
	MaxLabels = 256
)

// Label is a label of a series.
type Label struct{ Name, Value string }

// Sample is a value at a time in milliseconds since the epoch.
type Sample struct {
	Value     float64
	Timestamp int64
}

// StaleNaN is the value Prometheus marks a series gone with: a NaN of its own bits.
const StaleNaN uint64 = 0x7ff0000000000002

// IsStale reports whether v is the stale marker.
func IsStale(v float64) bool { return math.Float64bits(v) == StaleNaN }

// Decode reads a request's body: a snappy block of a WriteRequest, refusing one that decodes to more than limit bytes
// with ErrTooLarge, and anything else it can't read with ErrCorrupt.
func Decode(body []byte, limit int) (Request, int, error) {
	raw, err := unsnappy(body, limit)
	if err != nil {
		return Request{}, 0, err
	}
	req, err := decodeRequest(raw)
	return req, len(raw), err
}

// Fields of the messages read, as prometheus/prompb numbers them.
const (
	fieldTimeseries = 1
	fieldMetadata   = 3

	fieldLabels     = 1
	fieldSamples    = 2
	fieldExemplars  = 3
	fieldHistograms = 4

	fieldName  = 1
	fieldValue = 2

	fieldSampleValue     = 1
	fieldSampleTimestamp = 2
)

// fields calls f for each field of a message, with its number, wire type and value: the bytes of a length-delimited
// field, the number of a varint or fixed one.
func fields(b []byte, f func(num protowire.Number, typ protowire.Type, v []byte, n uint64) error) error {
	for len(b) > 0 {
		num, typ, k := protowire.ConsumeTag(b)
		if k < 0 {
			return fmt.Errorf("%w: %w", ErrCorrupt, protowire.ParseError(k))
		}
		b = b[k:]
		var v []byte
		var n uint64
		switch typ {
		case protowire.BytesType:
			v, k = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			n, k = protowire.ConsumeVarint(b)
		case protowire.Fixed64Type:
			n, k = protowire.ConsumeFixed64(b)
		case protowire.Fixed32Type:
			var n32 uint32
			n32, k = protowire.ConsumeFixed32(b)
			n = uint64(n32)
		default:
			k = protowire.ConsumeFieldValue(num, typ, b)
		}
		if k < 0 {
			return fmt.Errorf("%w: %w", ErrCorrupt, protowire.ParseError(k))
		}
		b = b[k:]
		if err := f(num, typ, v, n); err != nil {
			return err
		}
	}
	return nil
}

// decodeRequest reads a WriteRequest. Each series is counted first, which allocates nothing, so one without samples
// costs no memory and one past the limits is refused before it's built.
func decodeRequest(b []byte) (Request, error) {
	var req Request
	samples := 0
	err := fields(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) error {
		switch {
		case num == fieldTimeseries && typ == protowire.BytesType:
			n, err := countSeries(v)
			if err != nil {
				return err
			}
			req.Histograms += n.histograms
			req.Exemplars += n.exemplars
			switch {
			case n.samples == 0:
				req.Empty++
				return nil
			case n.labels > MaxLabels:
				return fmt.Errorf("%w: a series with %d labels, more than %d", ErrTooLarge, n.labels, MaxLabels)
			case len(req.Series) == MaxSeries:
				return fmt.Errorf("%w: more than %d series with samples in one request", ErrTooLarge, MaxSeries)
			case samples+n.samples > MaxSamples:
				return fmt.Errorf("%w: more than %d samples in one request", ErrTooLarge, MaxSamples)
			}
			samples += n.samples
			s, err := decodeSeries(v, n)
			if err != nil {
				return err
			}
			req.Series = append(req.Series, s)
		case num == fieldMetadata && typ == protowire.BytesType:
			req.Metadata++
		}
		return nil
	})
	return req, err
}

// counts are how many of each field a series holds.
type counts struct{ labels, samples, histograms, exemplars int }

func countSeries(b []byte) (counts, error) {
	var n counts
	err := fields(b, func(num protowire.Number, typ protowire.Type, _ []byte, _ uint64) error {
		if typ != protowire.BytesType {
			return nil
		}
		switch num {
		case fieldLabels:
			n.labels++
		case fieldSamples:
			n.samples++
		case fieldExemplars:
			n.exemplars++
		case fieldHistograms:
			n.histograms++
		}
		return nil
	})
	return n, err
}

// decodeSeries reads a series' labels and samples, n counting them.
func decodeSeries(b []byte, n counts) (Series, error) {
	s := Series{Labels: make([]Label, 0, n.labels), Samples: make([]Sample, 0, n.samples)}
	err := fields(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) error {
		if typ != protowire.BytesType {
			return nil
		}
		switch num {
		case fieldLabels:
			l, err := decodeLabel(v)
			if err != nil {
				return err
			}
			s.Labels = append(s.Labels, l)
		case fieldSamples:
			x, err := decodeSample(v)
			if err != nil {
				return err
			}
			s.Samples = append(s.Samples, x)
		}
		return nil
	})
	return s, err
}

func decodeLabel(b []byte) (Label, error) {
	var l Label
	err := fields(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) error {
		switch {
		case num == fieldName && typ == protowire.BytesType:
			l.Name = string(v)
		case num == fieldValue && typ == protowire.BytesType:
			l.Value = string(v)
		}
		return nil
	})
	return l, err
}

func decodeSample(b []byte) (Sample, error) {
	var x Sample
	err := fields(b, func(num protowire.Number, typ protowire.Type, _ []byte, n uint64) error {
		switch {
		case num == fieldSampleValue && typ == protowire.Fixed64Type:
			x.Value = math.Float64frombits(n)
		case num == fieldSampleTimestamp && typ == protowire.VarintType:
			x.Timestamp = int64(n) //nolint:gosec // protobuf's int64 is a varint of its two's complement
		}
		return nil
	})
	return x, err
}

// Encode writes a request as Prometheus sends it, the snappy block uncompressed: for tests and tools.
func Encode(req Request) []byte {
	var b []byte
	for _, s := range req.Series {
		var sb []byte
		for _, l := range s.Labels {
			var lb []byte
			lb = protowire.AppendTag(lb, fieldName, protowire.BytesType)
			lb = protowire.AppendString(lb, l.Name)
			lb = protowire.AppendTag(lb, fieldValue, protowire.BytesType)
			lb = protowire.AppendString(lb, l.Value)
			sb = protowire.AppendTag(sb, fieldLabels, protowire.BytesType)
			sb = protowire.AppendBytes(sb, lb)
		}
		for _, x := range s.Samples {
			var xb []byte
			xb = protowire.AppendTag(xb, fieldSampleValue, protowire.Fixed64Type)
			xb = protowire.AppendFixed64(xb, math.Float64bits(x.Value))
			xb = protowire.AppendTag(xb, fieldSampleTimestamp, protowire.VarintType)
			xb = protowire.AppendVarint(xb, uint64(x.Timestamp)) //nolint:gosec // two's complement, as protobuf has it
			sb = protowire.AppendTag(sb, fieldSamples, protowire.BytesType)
			sb = protowire.AppendBytes(sb, xb)
		}
		b = protowire.AppendTag(b, fieldTimeseries, protowire.BytesType)
		b = protowire.AppendBytes(b, sb)
	}
	return snappy(b)
}
