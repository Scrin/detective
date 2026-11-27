package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/server"
)

// How the live displays' stream paces itself: up to ten sends a second, so each push shows as it lands, and never
// sooner after a send than streamCost times as long as that send took, as reading a frame means reading every series
// under the lock the pushes take: with many series, fewer sends. The jury is looked at every 5 seconds besides, as
// the autopilot's tour moves on with time; a ping every 15, well within the time a reverse proxy lets a quiet
// response wait (nginx's is 60 s), and so the client sees the stream is alive.
var (
	streamEvery     = 100 * time.Millisecond
	streamCost      = 10
	streamJuryEvery = 5 * time.Second
	streamPing      = 15 * time.Second
)

// PixelsEvent is the wall frame's changes since the frame or changes sent before: Changes are pairs, a pixel's index
// and then its new byte; the signals and the ticker are the frame's.
type PixelsEvent struct {
	At      time.Time             `json:"at"`
	Layout  int                   `json:"layout"`
	Changes []int                 `json:"changes"`
	Signals []metricml.WallSignal `json:"signals"`
	Ticker  metricml.WallTicker   `json:"ticker"`
}

// MetricMLStream sends the live displays as the models change; see server.API. Its events: wall, a whole WallView
// (first, at a new layout, or when over a quarter of the pixels changed); pixels, a PixelsEvent; jury, a JuryView
// when it changed; nojury, why there's none; ping. A series pinned by its pixel is followed by its key from the first
// answer on, so it stays before the jury when new series lay the wall out again.
func (a *API) MetricMLStream(ctx context.Context, display server.WallDisplay, version int, pin server.JuryPin, out server.EventWriter) error {
	h := a.metricml.Load()
	if h == nil {
		return errNoMetricML
	}
	st := &stream{v: h.v, out: out, display: metricml.Display(display), version: version, pin: metricml.Pin(pin)}
	changes := h.v.Changes()
	w, err := h.v.Wall(st.display, st.version)
	if err != nil {
		return err // nothing sent yet: the server answers it
	}
	if st.wall(w) != nil || st.jury() != nil {
		return nil // the client went
	}
	sent, gap := time.Now(), streamEvery
	ping := time.NewTicker(streamPing)
	defer ping.Stop()
	jury := time.NewTicker(streamJuryEvery)
	defer jury.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-changes:
			if wait := gap - time.Since(sent); wait > 0 {
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(wait):
				}
			}
			// Taken before reading, so a change while the views are read wakes the next round.
			changes = h.v.Changes()
			sent = time.Now()
			if w, err := h.v.Wall(st.display, st.version); err == nil && st.wall(w) != nil {
				return nil
			}
			if st.jury() != nil {
				return nil
			}
			gap = max(streamEvery, time.Duration(streamCost)*time.Since(sent))
		case <-jury.C:
			if st.jury() != nil {
				return nil
			}
		case <-ping.C:
			if out.Event("ping", nil) != nil {
				return nil
			}
		}
	}
}

// stream is what one client has been sent: the layout it has, the frame as it stands with the changes sent, and the
// jury, or why there's none; and the series it pinned.
type stream struct {
	v        MetricMLViews
	out      server.EventWriter
	version  int
	pin      metricml.Pin
	display  metricml.Display
	pixels   []byte
	signals  []metricml.WallSignal
	ticker   metricml.WallTicker
	juryJSON []byte
	noJury   string
}

// wall sends w as a whole frame, or its changes, or nothing when nothing changed. Errors are the client's.
func (st *stream) wall(w metricml.WallView) error {
	f := w.Frame
	full := w.Layout != nil || st.pixels == nil || len(f.Pixels) != len(st.pixels)
	// Empty rather than nil, so a change to the ticker alone sends an empty list, not null.
	changes := []int{}
	if !full {
		for i, p := range f.Pixels {
			if p != st.pixels[i] {
				changes = append(changes, i, int(p))
			}
		}
		full = len(changes)/2 > len(f.Pixels)/4
	}
	if full {
		st.version, st.pixels, st.signals, st.ticker = f.Layout, slices.Clone(f.Pixels), f.Signals, f.Ticker
		return st.out.Event("wall", w)
	}
	if len(changes) == 0 && slices.Equal(f.Signals, st.signals) && f.Ticker == st.ticker {
		return nil
	}
	for i := 0; i < len(changes); i += 2 {
		st.pixels[changes[i]] = f.Pixels[changes[i]]
	}
	st.signals, st.ticker = f.Signals, f.Ticker
	return st.out.Event("pixels", PixelsEvent{At: f.At, Layout: f.Layout, Changes: changes, Signals: f.Signals, Ticker: f.Ticker})
}

// jury sends the jury when it changed, or why there's none when that changed. Errors are the client's.
func (st *stream) jury() error {
	j, err := st.v.Jury(st.display, st.pin)
	if err != nil {
		if err.Error() == st.noJury {
			return nil
		}
		st.noJury, st.juryJSON = err.Error(), nil
		return st.out.Event("nojury", st.noJury)
	}
	if j.Why == "pinned" && st.pin.Key == "" {
		st.pin.Key = j.Key
	}
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if bytes.Equal(b, st.juryJSON) {
		return nil
	}
	st.juryJSON, st.noJury = b, ""
	return st.out.Event("jury", json.RawMessage(b))
}
