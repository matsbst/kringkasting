package video

import (
	"context"
	"net/http"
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

// Cancelling the video worker context during blocked NRK requests must not
// persist retry:video:* or retry:video-backfill:* backoff into SQLite.
func TestShutdownSkipsVideoBackoff(t *testing.T) {
	t.Run("clip_lookup_cancelled", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		kind := store.KindPodcast
		clip := "clip1"
		s.WriteSeries(&store.Series{
			ID: "show", Title: "Show", Link: "l", LastFetchedAt: clock.Now(), CatalogKind: &kind,
			Episodes: []store.Episode{{
				ID: "e1", Title: "E1", URL: "https://x/e1.mp3", ShareLink: "s",
				Date: clock.Now(), DurationInSeconds: 600, ClipID: &clip,
			}},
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
		w := New(ctx, s, client, r)

		w.Enqueue("show")
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("clip lookup did not start")
		}

		cancel()
		client.Stop()

		waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer waitCancel()
		if err := w.WaitIdle(waitCtx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		if got := r.At("video:" + clip); got != 0 {
			t.Errorf("retry:video:%s persisted on shutdown (deadline %d), want 0", clip, got)
		}
		if !r.Can("video:" + clip) {
			t.Error("video retry must remain clear after clean shutdown")
		}
	})

	t.Run("backfill_cancelled", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		kind := store.KindPodcast
		clip := "clip1"
		s.WriteSeries(&store.Series{
			ID: "show", Title: "Show", Link: "l", LastFetchedAt: clock.Now(), CatalogKind: &kind,
			Episodes: []store.Episode{{
				ID: "e1", Title: "E1", URL: "https://x/e1.mp3", ShareLink: "s",
				Date: clock.Now(), DurationInSeconds: 600, ClipID: &clip,
			}},
		})
		s.SetBacklogState("show", nil, true)
		videoURL := "https://x/e1.m3u8"
		// Mark the only clip as already checked far in the future so checkDue
		// has no work and backfillClipIDs runs immediately.
		s.SetVideo("show", "e1", &videoURL, clock.Now().Add(24*time.Hour))

		started := make(chan struct{})
		var once sync.Once
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			once.Do(func() { close(started) })
			<-req.Context().Done()
			return nil, req.Context().Err()
		})

		client := nrk.New(tr, r, stats.New())
		ctx, cancel := context.WithCancel(context.Background())
		w := New(ctx, s, client, r)

		w.Enqueue("show")
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("video backfill listing request did not start")
		}

		cancel()
		client.Stop()

		waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer waitCancel()
		if err := w.WaitIdle(waitCtx); err != nil {
			t.Fatalf("WaitIdle: %v", err)
		}

		if got := r.At("video-backfill:show"); got != 0 {
			t.Errorf("retry:video-backfill:show persisted on shutdown (deadline %d), want 0", got)
		}
		if !r.Can("video-backfill:show") {
			t.Error("video-backfill retry must remain clear after clean shutdown")
		}
	})
}
