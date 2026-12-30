package catalog_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/catalog"
	"github.com/matsbst/kringkasting/internal/nrk"
	"github.com/matsbst/kringkasting/internal/retry"
	"github.com/matsbst/kringkasting/internal/stats"
	"github.com/matsbst/kringkasting/internal/testutil"
)

// Concurrent requests start one background catalog load, not one each;
// a failed load keeps no partial catalog and backs off.
func TestCatalogLoadsOnce(t *testing.T) {
	for _, status := range []int{200, 503} {
		s, _ := testutil.OpenStore(t)
		gate := make(chan struct{})
		fake := &testutil.FakeNRK{Gate: gate, Handle: func(string, string) testutil.Reply {
			if status != 200 {
				return testutil.Reply{Status: status}
			}
			return testutil.Reply{Status: 200, Body: `{"series":[{"seriesId":"a","title":"Abels tårn","type":"podcast"}]}`}
		}}
		r := retry.New(s)
		c := catalog.New(context.Background(), s, nrk.New(fake, r, stats.New()), r)
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { c.RandomTitles(6) })
		}
		wg.Wait()
		close(gate)
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := c.WaitIdle(waitCtx); err != nil {
			cancel()
			t.Fatalf("status %d: WaitIdle: %v", status, err)
		}
		cancel()
		if got := len(fake.Requests); got != 1 {
			t.Errorf("status %d: %d catalog requests for 20 callers, want 1", status, got)
		}
		if status == 200 && c.Size() != 1 {
			t.Errorf("catalog not loaded: size %d", c.Size())
		}
		if status != 200 && (c.Size() != -1 || r.Can("catalog")) {
			t.Error("a failed load must keep no catalog and back off")
		}
	}
}

type blockingTransport struct {
	started  chan struct{}
	once     sync.Once
	requests atomic.Int32
}

func (b *blockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	b.requests.Add(1)
	b.once.Do(func() { close(b.started) })
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// WaitIdle waits for an in-flight catalog load to stop on shutdown before the
// database closes, and cancellation never persists retry:catalog backoff.
func TestCatalogShutdownWaitsAndSkipsBackoff(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	r := retry.New(s)
	tr := &blockingTransport{started: make(chan struct{})}
	client := nrk.New(tr, r, stats.New())
	ctx, cancel := context.WithCancel(context.Background())
	c := catalog.New(ctx, s, client, r)

	c.RandomTitles(6)
	select {
	case <-tr.started:
	case <-time.After(5 * time.Second):
		t.Fatal("catalog load did not start")
	}

	// WaitIdle must block while the background loader is still running.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	if err := c.WaitIdle(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitIdle while blocked: got %v, want context.DeadlineExceeded", err)
	}

	cancel()
	client.Stop()

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := c.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle after shutdown: %v", err)
	}

	if got := r.At("catalog"); got != 0 {
		t.Errorf("retry:catalog persisted on shutdown (deadline %d), want 0", got)
	}
	if !r.Can("catalog") {
		t.Error("catalog retry must remain clear after clean shutdown")
	}

	// Subsequent reads after ctx cancellation must not spawn another load.
	_ = c.Size()
	_ = c.RandomTitles(6)
	if got := tr.requests.Load(); got != 1 {
		t.Errorf("%d requests after shutdown, want 1", got)
	}
}
