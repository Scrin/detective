package webapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/webapi"
)

// streamViews are displays a test changes: a frame of pixels in a layout, and a jury, or why there's none.
type streamViews struct {
	mu      sync.Mutex
	layout  int
	pixels  []byte
	jury    string // the jury's key; "" for none
	scored  int
	pins    []metricml.Pin // the pins the jury was asked for
	changed chan struct{}
}

func (v *streamViews) Wall(_ metricml.Display, version int) (metricml.WallView, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	w := metricml.WallView{Frame: metricml.WallFrame{
		Layout: v.layout, Pixels: append([]byte(nil), v.pixels...), Ticker: metricml.WallTicker{Scored: v.scored},
	}}
	if version != v.layout {
		w.Layout = &metricml.WallLayout{Version: v.layout}
	}
	return w, nil
}

// Jury pins the one series there is by its key, or by any pixel in the current layout; else it tours.
func (v *streamViews) Pixel(metricml.Display, int, int) (metricml.PixelView, error) {
	return metricml.PixelView{}, server.ErrNotFound
}

func (v *streamViews) Jury(_ metricml.Display, pin metricml.Pin) (metricml.JuryView, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pins = append(v.pins, pin)
	if v.jury == "" {
		return metricml.JuryView{}, fmt.Errorf("%w: no series has been scored yet", server.ErrUnavailable)
	}
	why := "tour"
	if pin.Key == v.jury || pin.Key == "" && pin.Layout == v.layout && pin.Pixel >= 0 {
		why = "pinned"
	}
	return metricml.JuryView{Key: v.jury, Layout: v.layout, Why: why}, nil
}

func (v *streamViews) Overview() (metricml.OverviewView, error) { return metricml.OverviewView{}, nil }

func (v *streamViews) SeriesDetail(string) (metricml.SeriesDetailView, error) {
	return metricml.SeriesDetailView{}, nil
}
func (v *streamViews) RemoteWrite(context.Context, []byte) error { return nil }

func (v *streamViews) Changes() <-chan struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.changed
}

// change changes the displays with f and tells the stream.
func (v *streamViews) change(f func()) {
	v.mu.Lock()
	f()
	close(v.changed)
	v.changed = make(chan struct{})
	v.mu.Unlock()
}

type event struct {
	name string
	data string
}

// events records a stream's events.
type events chan event

func (e events) Event(name string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	e <- event{name, string(b)}
	return nil
}

// next returns the next event, failing after a second without one.
func (e events) next(t *testing.T) event {
	t.Helper()
	select {
	case ev := <-e:
		return ev
	case <-time.After(time.Second):
		t.Fatal("no event within a second")
		return event{}
	}
}

// TestMetricMLStream: the stream sends the whole frame first, with its layout when the client's is older, and the jury;
// then only the pixels that changed, or none when only the ticker did, the whole frame again at a new layout or when
// over a quarter changed; the jury when it changed, and why there's none; a ping when quiet. An error before anything
// is sent is returned for the server to answer.
func TestMetricMLStream(t *testing.T) {
	defer webapi.SetStreamPace(10*time.Millisecond, time.Hour, 200*time.Millisecond)()
	api := &webapi.API{}
	if err := api.MetricMLStream(t.Context(), server.WallDisplay{}, -1, noPin, make(events, 1)); !errors.Is(err, server.ErrUnavailable) {
		t.Errorf("without the models: %v", err)
	}
	v := &streamViews{layout: 1, pixels: make([]byte, 100), jury: "a", changed: make(chan struct{})}
	api.SetMetricML(v)
	out := make(events, 16)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- api.MetricMLStream(ctx, server.WallDisplay{}, -1, noPin, out) }()

	if ev := out.next(t); ev.name != "wall" || !strings.Contains(ev.data, `"layout":{"version":1`) {
		t.Fatalf("first: %s %.80s, want the whole frame with its layout", ev.name, ev.data)
	}
	if ev := out.next(t); ev.name != "jury" || !strings.Contains(ev.data, `"key":"a"`) {
		t.Fatalf("then: %s %s, want the jury", ev.name, ev.data)
	}
	v.change(func() { v.pixels[7] = 0x42 })
	if ev := out.next(t); ev.name != "pixels" || !strings.Contains(ev.data, `"changes":[7,66]`) {
		t.Fatalf("one pixel: %s %s, want its change alone", ev.name, ev.data)
	}
	v.change(func() { v.scored = 5 })
	if ev := out.next(t); ev.name != "pixels" || !strings.Contains(ev.data, `"changes":[]`) ||
		!strings.Contains(ev.data, `"scored":5`) {
		t.Fatalf("the ticker alone: %s %s, want no changes, as an empty list, and the ticker", ev.name, ev.data)
	}
	v.change(func() {
		for i := range 30 {
			v.pixels[i] = 3
		}
	})
	if ev := out.next(t); ev.name != "wall" || strings.Contains(ev.data, `"layout":{`) {
		t.Fatalf("30 of 100 pixels: %s %.80s, want the whole frame, the layout as it was", ev.name, ev.data)
	}
	v.change(func() { v.layout, v.jury = 2, "" })
	if ev := out.next(t); ev.name != "wall" || !strings.Contains(ev.data, `"layout":{"version":2`) {
		t.Fatalf("a new layout: %s %.80s", ev.name, ev.data)
	}
	if ev := out.next(t); ev.name != "nojury" || !strings.Contains(ev.data, "no series has been scored yet") {
		t.Fatalf("no jury: %s %s", ev.name, ev.data)
	}
	if ev := out.next(t); ev.name != "ping" {
		t.Fatalf("quiet: %s %s, want a ping", ev.name, ev.data)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("ended: %v", err)
	}
}

var noPin = server.JuryPin{Layout: -1, Pixel: -1}

// TestMetricMLStreamFollowsPin: a series pinned by its pixel stays before the jury when a new series lays the wall out
// again, as the stream follows it by the key the first answer gave.
func TestMetricMLStreamFollowsPin(t *testing.T) {
	defer webapi.SetStreamPace(10*time.Millisecond, time.Hour, time.Hour)()
	v := &streamViews{layout: 1, pixels: make([]byte, 10), jury: "a", changed: make(chan struct{})}
	api := &webapi.API{}
	api.SetMetricML(v)
	out := make(events, 16)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() {
		done <- api.MetricMLStream(ctx, server.WallDisplay{}, 1, server.JuryPin{Layout: 1, Pixel: 3}, out)
	}()
	if ev := out.next(t); ev.name != "wall" {
		t.Fatalf("first: %s, want the wall", ev.name)
	}
	if ev := out.next(t); ev.name != "jury" || !strings.Contains(ev.data, `"why":"pinned"`) {
		t.Fatalf("then: %s %s, want the jury pinned", ev.name, ev.data)
	}
	v.change(func() { v.layout, v.pixels = 2, make([]byte, 11) })
	if ev := out.next(t); ev.name != "wall" || !strings.Contains(ev.data, `"layout":{"version":2`) {
		t.Fatalf("a new layout: %s %.80s", ev.name, ev.data)
	}
	if ev := out.next(t); ev.name != "jury" || !strings.Contains(ev.data, `"why":"pinned"`) ||
		!strings.Contains(ev.data, `"layout":2`) {
		t.Fatalf("after it: %s %s, want the jury still pinned, in the new layout", ev.name, ev.data)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("ended: %v", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if last := v.pins[len(v.pins)-1]; last.Key != "a" {
		t.Errorf("asked last for %+v, want the series by its key", last)
	}
}
