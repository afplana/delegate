package main

import (
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/afplana/delegate/internal/acp"
)

// eventBuffer is how many events may wait for the writer before Emit drops.
const eventBuffer = 256

// eventWriter prints events as JSON lines. A slow or stuck stderr must never
// stall the worker, so Emit only queues: when the queue is full the event is
// dropped and counted.
type eventWriter struct {
	start   time.Time
	ch      chan acp.Event
	w       io.Writer
	dropped atomic.Int64
	done    chan struct{}
	once    sync.Once
}

func newEventWriter(w io.Writer) *eventWriter {
	ew := &eventWriter{
		start: time.Now(),
		ch:    make(chan acp.Event, eventBuffer),
		w:     w,
		done:  make(chan struct{}),
	}
	go ew.loop()
	return ew
}

func (ew *eventWriter) loop() {
	defer close(ew.done)
	enc := json.NewEncoder(ew.w)
	for ev := range ew.ch {
		_ = enc.Encode(ev) // a failing stderr must not fail the run
	}
}

// Emit queues ev with its elapsed time. It never blocks and must not be
// called after Close.
func (ew *eventWriter) Emit(ev acp.Event) {
	elapsed := int64(time.Since(ew.start).Seconds())
	ev.ElapsedS = &elapsed
	select {
	case ew.ch <- ev:
	default:
		ew.dropped.Add(1)
	}
}

// Close writes the queued events, then a "dropped" line when any were lost,
// and waits for the writer goroutine.
func (ew *eventWriter) Close() {
	ew.once.Do(func() {
		close(ew.ch)
		<-ew.done
		if n := ew.dropped.Load(); n > 0 {
			_ = json.NewEncoder(ew.w).Encode(struct {
				Event string `json:"event"`
				Count int64  `json:"count"`
			}{"dropped", n})
		}
	})
}
