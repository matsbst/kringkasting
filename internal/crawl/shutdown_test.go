package crawl

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/clock"
	"github.com/matsbst/kringkasting/internal/nrk"
	"github.com/matsbst/kringkasting/internal/retry"
	"github.com/matsbst/kringkasting/internal/stats"
	"github.com/matsbst/kringkasting/internal/store"
	"github.com/matsbst/kringkasting/internal/testutil"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Cancelling the crawl context during a blocked NRK request must stop cleanly
// without persisting retry:backlog:* backoff into SQLite.
func TestShutdownSkipsBacklogBackoff(t *testing.T) {
	t.Run("listing_cancelled", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		kind := store.KindPodcast
		s.WriteSeries(&store.Series{
			ID: "show", Title: "Show", Link: "l", LastFetchedAt: clock.Now(), CatalogKind: &kind,
			Episodes: []store.Episode{{ID: "e0", Title: "e0", URL: "https://x/e0.mp3", ShareLink: "s", Date: clock.Now()}},
		})

		started := make(chan struct{})
		var once sync.Once
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			once.Do(func() { close(started) })
			<-req.Context().Done()
			return nil, req.Context().Err()
		})

		client := nrk.New(tr, r, stats.New())
		ctx, cancel := context.WithCancel(context.Background())
		c := New(ctx, s, client, r, time.Millisecond)

		c.Enqueue("show")
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("crawl listing request did not start")
		}

		cancel()
		client.Stop()

		waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer waitCancel()
		if err := c.WaitIdle(waitCtx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		if got := r.At("backlog:show"); got != 0 {
			t.Errorf("retry:backlog:show persisted on shutdown (deadline %d), want 0", got)
		}
		if !r.Can("backlog:show") {
			t.Error("backlog retry must remain clear after clean shutdown")
		}
	})

	t.Run("manifest_cancelled", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		kind := store.KindPodcast
		s.WriteSeries(&store.Series{
			ID: "show", Title: "Show", Link: "l", LastFetchedAt: clock.Now(), CatalogKind: &kind,
			Episodes: []store.Episode{{ID: "e0", Title: "e0", URL: "https://x/e0.mp3", ShareLink: "s", Date: clock.Now()}},
		})

		started := make(chan struct{})
		var once sync.Once
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/playback/manifest/") {
				once.Do(func() { close(started) })
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			body := `{"_embedded":{"episodes":[{"id":"e1","episodeId":"l_e1","titles":{"title":"E1"},"date":"2026-01-01T00:00:00Z","durationInSeconds":60}]}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Request:    req,
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})

		client := nrk.New(tr, r, stats.New())
		ctx, cancel := context.WithCancel(context.Background())
		c := New(ctx, s, client, r, time.Millisecond)

		c.Enqueue("show")
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("crawl manifest request did not start")
		}

		cancel()
		client.Stop()

		waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer waitCancel()
		if err := c.WaitIdle(waitCtx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		if got := r.At("backlog:show"); got != 0 {
			t.Errorf("retry:backlog:show persisted on shutdown (deadline %d), want 0", got)
		}
		if series, _ := s.ReadSeries("show"); series.BacklogComplete {
			t.Error("backlog must not be marked complete after cancelled manifest fetch")
		}
	})
}
