// Package respond writes responses to the client with lazy header commit and keepalive heartbeats.
//
// Headers are not sent until there is something to send. If the upstream is slow, the heartbeat
// goroutine commits a 200 after HeartbeatDelay and then writes keepalive bytes every interval of
// silence, so proxies / load balancers with idle timeouts (e.g. 60–100s) don't cut the connection:
//   - stream mode:  SSE comment lines ": keepalive\n\n" (ignored by SSE clients)
//   - json mode:    a single "\n" (leading whitespace is valid JSON)
//
// Errors before commit get a proper HTTP status; after commit they are written in-band.
package respond

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"corelink/internal/apierr"
)

type Mode int

const (
	JSON Mode = iota
	Stream
)

var ErrClientGone = errors.New("client write failed")

type Writer struct {
	w            http.ResponseWriter
	rc           *http.ResponseController
	mode         Mode
	writeTimeout time.Duration

	mu        sync.Mutex
	committed bool
	early     bool // committed by heartbeat before real data
	broken    bool
	lastWrite time.Time
	stop      chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
	beats     int
}

func New(w http.ResponseWriter, mode Mode, writeTimeout time.Duration) *Writer {
	return &Writer{w: w, rc: http.NewResponseController(w), mode: mode, writeTimeout: writeTimeout, stop: make(chan struct{})}
}

func (x *Writer) contentType() string {
	if x.mode == Stream {
		return "text/event-stream; charset=utf-8"
	}
	return "application/json; charset=utf-8"
}

func (x *Writer) commitLocked(status int, early bool) {
	if x.committed {
		return
	}
	h := x.w.Header()
	h.Set("Content-Type", x.contentType())
	if x.mode == Stream {
		h.Set("Cache-Control", "no-cache, no-transform")
		h.Set("Connection", "keep-alive")
	} else {
		h.Set("Cache-Control", "no-store")
	}
	h.Set("X-Accel-Buffering", "no")
	if early {
		h.Set("X-Keepalive", "1")
	}
	h.Del("Content-Length")
	x.w.WriteHeader(status)
	x.committed, x.early = true, early
	_ = x.rc.Flush()
}

func (x *Writer) writeLocked(b []byte) error {
	if x.broken {
		return ErrClientGone
	}
	if x.writeTimeout > 0 {
		_ = x.rc.SetWriteDeadline(time.Now().Add(x.writeTimeout))
	}
	if _, err := x.w.Write(b); err != nil {
		x.broken = true
		return ErrClientGone
	}
	if err := x.rc.Flush(); err != nil {
		x.broken = true
		return ErrClientGone
	}
	x.lastWrite = time.Now()
	return nil
}

// Committed reports whether headers were already sent.
func (x *Writer) Committed() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.committed
}

// Heartbeats returns the number of keepalive frames written.
func (x *Writer) Heartbeats() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.beats
}

// Write commits 200 (if needed) and writes b.
func (x *Writer) Write(b []byte) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.commitLocked(http.StatusOK, false)
	return x.writeLocked(b)
}

// Final writes a complete non-stream body with the given status (status ignored if already committed).
func (x *Writer) Final(status int, b []byte) error {
	x.StopHeartbeat()
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.committed {
		x.w.Header().Set("Content-Length", itoa(len(b)))
		x.commitLocked(status, false)
	}
	return x.writeLocked(b)
}

// Error reports an error: proper status before commit, in-band after.
func (x *Writer) Error(e *apierr.Error) {
	x.StopHeartbeat()
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.committed {
		h := x.w.Header()
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		x.w.WriteHeader(e.Status)
		x.committed = true
		_ = x.writeLocked(e.Body())
		return
	}
	if x.mode == Stream {
		_ = x.writeLocked(append(append([]byte("data: "), e.Body()...), "\n\n"...))
		_ = x.writeLocked([]byte("data: [DONE]\n\n"))
		return
	}
	_ = x.writeLocked(e.Body())
}

// StartHeartbeat begins keepalive: commit after delay, then ping every interval of silence.
func (x *Writer) StartHeartbeat(delay, interval time.Duration) {
	if interval <= 0 {
		return
	}
	x.wg.Add(1)
	go func() {
		defer x.wg.Done()
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-x.stop:
				t.Stop()
				return
			case <-t.C:
			}
		}
		x.mu.Lock()
		if !x.committed {
			x.commitLocked(http.StatusOK, true)
			x.beatLocked()
		}
		x.mu.Unlock()

		tick := time.NewTicker(interval / 3)
		defer tick.Stop()
		for {
			select {
			case <-x.stop:
				return
			case <-tick.C:
				x.mu.Lock()
				if x.broken {
					x.mu.Unlock()
					return
				}
				if time.Since(x.lastWrite) >= interval {
					x.beatLocked()
				}
				x.mu.Unlock()
			}
		}
	}()
}

func (x *Writer) beatLocked() {
	b := []byte("\n")
	if x.mode == Stream {
		b = []byte(": keepalive\n\n")
	}
	if x.writeLocked(b) == nil {
		x.beats++
	}
}

// StopHeartbeat stops the keepalive goroutine and waits for it to exit.
func (x *Writer) StopHeartbeat() {
	x.stopOnce.Do(func() { close(x.stop) })
	x.wg.Wait()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
