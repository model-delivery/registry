// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/model-delivery/registry/internal/kit"
	"github.com/model-delivery/registry/internal/registry"
)

// stallHub is an upstream with one repository of one file, a.bin, whose
// download sends a chunk of chunkSize bytes each time the test asks.
type stallHub struct {
	url     string
	content string
	asked   chan struct{} // a download reached the hub
	send    chan struct{} // send the next chunk
	gone    chan struct{} // a download ended before the whole file was sent
}

const chunkSize = 100

func newStallHub(t *testing.T) *stallHub {
	t.Helper()
	const sha = "0123456789abcdef0123456789abcdef01234567"
	h := &stallHub{content: strings.Repeat("x", 10*chunkSize),
		asked: make(chan struct{}, 1), send: make(chan struct{}), gone: make(chan struct{}, 1)}
	oid, err := kit.GitBlobID(strings.NewReader(h.content), int64(len(h.content)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/revision/"):
			_, _ = fmt.Fprintf(w, `{"id":"acme/tiny","sha":%q}`, sha)
		case strings.Contains(r.URL.Path, "/tree/"):
			_, _ = fmt.Fprintf(w, `[{"type":"file","path":"a.bin","size":%d,"oid":%q}]`, len(h.content), oid)
		case strings.HasSuffix(r.URL.Path, "/refs"):
			_, _ = fmt.Fprintf(w, `{"branches":[{"name":"main","targetCommit":%q}],"tags":[]}`, sha)
		case strings.Contains(r.URL.Path, "/resolve/"):
			h.asked <- struct{}{}
			w.Header().Set("Content-Length", strconv.Itoa(len(h.content)))
			for sent := 0; sent < len(h.content); sent += chunkSize {
				select {
				case <-h.send:
				case <-r.Context().Done():
					h.gone <- struct{}{}
					return
				}
				_, _ = io.WriteString(w, h.content[sent:sent+chunkSize])
				_ = http.NewResponseController(w).Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

// A fetch that holds a slot for nobody is stopped: no request is waiting
// for it, and its upstream has sent nothing for pullStallTimeout. One that
// someone waits for, or whose upstream is still sending, is left alone. The
// clock and the ticks of the check are the test's.
func TestFetchesThatStallWithNoOneWaitingAreStopped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// stay keeps the client that asked for the file waiting.
		stay bool
		// trickle sends a chunk before each check.
		trickle bool
		stopped bool
	}{
		{name: "no one waiting, nothing sent", stopped: true},
		{name: "a client waiting, nothing sent", stay: true},
		{name: "no one waiting, the upstream still sending", trickle: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			hub := newStallHub(t)
			var clock atomic.Int64
			clock.Store(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).UnixNano())
			ticks := make(chan time.Time)
			reg, err := registry.Open(ctx, t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			s := New(reg, Config{AnonymousRead: true, Upstream: hub.url, PullThrough: true, PullThroughTicks: ticks,
				Now: func() time.Time { return time.Unix(0, clock.Load()).UTC() }})
			srv := httptest.NewServer(s)
			t.Cleanup(func() {
				srv.Close()
				stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				if err := s.Shutdown(stopCtx); err != nil {
					t.Error(err)
				}
				_ = reg.Close()
			})
			p := s.puller
			// check runs the stall check once it has a minute more than
			// pullStallTimeout to judge by, and returns once it has run: the
			// second tick is taken only after the first check is over.
			check := func() {
				clock.Add(int64(pullStallTimeout + time.Minute))
				ticks <- time.Time{}
				ticks <- time.Time{}
			}

			reqCtx, leave := context.WithCancel(ctx)
			defer leave()
			answered := make(chan *http.Response, 1)
			go func() {
				req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, srv.URL+"/acme/tiny/resolve/main/a.bin", nil)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					answered <- nil
					return
				}
				answered <- resp
			}()
			<-hub.asked
			var job *pullJob[struct{}]
			waitFor(t, p, "the fetch running", func() bool {
				for _, j := range p.fileJobs {
					job = j
				}
				return job != nil && job.stop != nil
			})
			if !tc.stay {
				leave()
				waitFor(t, p, "the client counted as gone", func() bool { return job.attending == 0 })
			}

			for range 3 {
				if tc.trickle {
					before := job.progress.Read()
					hub.send <- struct{}{}
					waitFor(t, p, "the chunk read", func() bool { return job.progress.Read() > before })
				}
				check()
				p.mu.Lock()
				stopped := job.stop == nil
				p.mu.Unlock()
				if stopped {
					break
				}
			}

			p.mu.Lock()
			stopped := job.stop == nil
			p.mu.Unlock()
			if stopped != tc.stopped {
				t.Fatalf("stopped = %v, want %v", stopped, tc.stopped)
			}
			if tc.stopped {
				<-job.done
				if !errors.Is(job.err, errFetchStalled) || classify(job.err) != causeUpstream {
					t.Fatalf("the fetch ended with %v (cause %d); want the upstream's failure, a stall", job.err, classify(job.err))
				}
				<-hub.gone // the upstream request was ended, and the slot given back
				if held, _ := p.slots.inUse(); held != 0 || s.m.pull.stalled.Value() != 1 {
					t.Fatalf("%d slots held, %d stalls counted", held, s.m.pull.stalled.Value())
				}
				return
			}
			// Left alone, it finishes.
			for range 10 - map[bool]int{true: 3, false: 0}[tc.trickle] {
				hub.send <- struct{}{}
			}
			<-job.done
			if job.err != nil || s.m.pull.stalled.Value() != 0 {
				t.Fatalf("the fetch ended with %v, %d stalls counted", job.err, s.m.pull.stalled.Value())
			}
			if tc.stay {
				resp := <-answered
				if resp == nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("the waiting client: %+v", resp)
				}
				_ = resp.Body.Close()
			}
		})
	}
}

// Anonymous requests may start fetches in every slot but one. The last is
// for syncs and for requests with a token, which also let a fetch already
// waiting for a slot take it.
func TestTheLastFetchSlotIsKeptForWorkThatIsVouchedFor(t *testing.T) {
	t.Parallel()
	ended, cancel := context.WithCancel(context.Background())
	cancel() // take with this only succeeds if a slot is free at once
	anonymous := func() bool { return false }

	for _, tc := range []struct{ size int }{{1}, {2}, {4}} {
		t.Run(fmt.Sprintf("%d slots", tc.size), func(t *testing.T) {
			t.Parallel()
			pool := newSlotPool(tc.size)
			var releases []func()
			// Anonymous work takes all it may: every slot but one, or the
			// only one.
			for i := range max(1, tc.size-1) {
				release, err := pool.take(ended, anonymous)
				if err != nil {
					t.Fatalf("anonymous take %d of %d: %v", i+1, tc.size, err)
				}
				releases = append(releases, release)
			}
			if _, err := pool.take(ended, anonymous); err == nil {
				t.Fatal("anonymous work took the slot kept back")
			}
			if tc.size == 1 {
				// No slot kept back: a sync waits for the one there is.
				if _, err := pool.vouchedSlot()(ended); err == nil {
					t.Fatal("a sync took a slot that was taken")
				}
				return
			}
			release, err := pool.vouchedSlot()(ended)
			if err != nil {
				t.Fatalf("a sync found no slot: %v", err)
			}
			if held, open := pool.inUse(); held != tc.size || open != tc.size-1 {
				t.Fatalf("held %d, open %d", held, open)
			}
			release()
			release() // a second release gives nothing back
			if held, _ := pool.inUse(); held != tc.size-1 {
				t.Fatalf("held %d after the sync gave its slot back", held)
			}

			// Anonymous work waiting for a slot takes the last one once a
			// request with a token vouches for it.
			var vouchedNow atomic.Bool
			got := make(chan error, 1)
			waiting, stopWaiting := context.WithTimeout(context.Background(), 30*time.Second)
			defer stopWaiting()
			go func() {
				release, err := pool.take(waiting, vouchedNow.Load)
				if err == nil {
					release() // before the answer, which is when the count is read
				}
				got <- err
			}()
			vouchedNow.Store(true)
			pool.nudge()
			if err := <-got; err != nil {
				t.Fatalf("the fetch vouched for while it waited: %v", err)
			}
			for _, r := range releases {
				r()
			}
			if held, open := pool.inUse(); held != 0 || open != 0 {
				t.Fatalf("held %d, open %d after every slot was given back", held, open)
			}
		})
	}
}

// The same, through the coordinator: anonymous requests fill all but the
// last slot, and a request with a token for a fetch that is waiting lets
// that fetch take it.
func TestAnonymousFetchesLeaveASlotForTokens(t *testing.T) {
	t.Parallel()
	p := newPuller(nil, nil, nil, 0, slog.New(slog.DiscardHandler))
	hold := make(chan struct{})
	var started atomic.Int64
	held := func(context.Context) error { started.Add(1); <-hold; return nil }
	results := make(chan error, defaultPullConcurrency+1)
	for i := range defaultPullConcurrency {
		go func() { results <- p.share(context.Background(), fmt.Sprintf("file-%d", i), held) }()
	}
	waitFor(t, p, "all but one slot taken, and one fetch waiting", func() bool {
		held, open := p.slots.inUse()
		running := 0
		for _, job := range p.fileJobs {
			if job.stop != nil {
				running++
			}
		}
		return held == defaultPullConcurrency-1 && open == held && p.waiting == 1 && running == held &&
			started.Load() == int64(held)
	})

	// Which fetch is waiting is up to the scheduler; a request with a token
	// joins it.
	var waiting string
	p.mu.Lock()
	for key, job := range p.fileJobs {
		if job.stop == nil {
			waiting = key
		}
	}
	p.mu.Unlock()
	joined, leave := context.WithCancel(withToken(context.Background()))
	defer leave()
	go func() { results <- p.share(joined, waiting, held) }()
	waitFor(t, p, "the vouched-for fetch running", func() bool {
		held, open := p.slots.inUse()
		return held == defaultPullConcurrency && open == defaultPullConcurrency-1 && p.waiting == 0
	})
	close(hold)
	for range defaultPullConcurrency + 1 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}
