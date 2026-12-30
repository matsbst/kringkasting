package crawl

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/clock"
	"github.com/matsbst/kringkasting/internal/nrk"
	"github.com/matsbst/kringkasting/internal/retry"
	"github.com/matsbst/kringkasting/internal/stats"
	"github.com/matsbst/kringkasting/internal/store"
	"github.com/matsbst/kringkasting/internal/testutil"
)

func crawlEpisode(id string) map[string]any {
	return map[string]any{
		"id": id, "episodeId": "l_" + id, "titles": map[string]any{"title": "T " + id},
		"date": "2026-10-01T06:00:00+02:00", "durationInSeconds": 60,
		"_links": map[string]any{"share": map[string]any{"href": "https://radio.nrk.no/podkast/x/l_" + id}},
	}
}

func crawlJSON(v any) testutil.Reply {
	b, _ := json.Marshal(v)
	return testutil.Reply{Status: 200, Body: string(b)}
}

// A dead saved backlog cursor (404 or 410, e.g. expired pagination or a
// show that moved catalogs) is cleared and the crawl restarts from page 1
// instead of retrying the dead URL forever.
func TestDeadBacklogCursorResetsAndRecovers(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		fake := &testutil.FakeNRK{Handle: func(method, url string) testutil.Reply {
			switch {
			case strings.Contains(url, "page=5"):
				return testutil.Reply{Status: status}
			case strings.Contains(url, "/radio/catalog/series/moved/episodes?page=1"):
				return crawlJSON(map[string]any{"_embedded": map[string]any{"episodes": []any{crawlEpisode("e1"), crawlEpisode("e2")}}})
			case strings.Contains(url, "/playback/manifest/"):
				return crawlJSON(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
			case method == "HEAD":
				return testutil.Reply{Status: 200}
			}
			return testutil.Reply{Status: 404}
		}}

		kind := store.KindPodcast
		s.WriteSeries(&store.Series{ID: "moved", Title: "Moved", Link: "l", LastFetchedAt: clock.Now(), CatalogKind: &kind,
			Episodes: []store.Episode{{ID: "e1", Title: "e1", URL: "https://x/e1.mp3", ShareLink: "s", Date: clock.Now()}}})
		deadCursor := "/radio/catalog/podcast/moved/episodes?page=5&pageSize=50"
		s.SetBacklogState("moved", &deadCursor, false)

		c := New(context.Background(), s, nrk.New(fake, r, stats.New()), r, time.Microsecond)
		c.Enqueue("moved")
		if err := c.WaitIdle(context.Background()); err != nil {
			t.Fatal(err)
		}

		got, err := s.ReadSeries("moved")
		if err != nil || got == nil {
			t.Fatalf("status %d: read series: %v", status, err)
		}
		if !got.BacklogComplete || got.BacklogCursor != nil {
			t.Errorf("status %d: complete=%v cursor=%v, want complete with nil cursor", status, got.BacklogComplete, got.BacklogCursor)
		}
		if len(got.Episodes) != 2 {
			t.Errorf("status %d: %d episodes, want 2 after restarting from page 1", status, len(got.Episodes))
		}
		if !r.Can("backlog:moved") {
			t.Errorf("status %d: retry deadline should be cleared after completing", status)
		}
	}
}

// If NRK's own page-1 next link returns 404 after a cursor reset, the
// crawler pauses instead of looping forever in one run.
func TestBrokenNextLinkDoesNotLoopAfterReset(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	r := retry.New(s)
	fake := &testutil.FakeNRK{Handle: func(method, url string) testutil.Reply {
		switch {
		case strings.Contains(url, "page=1"):
			return crawlJSON(map[string]any{
				"_embedded": map[string]any{"episodes": []any{crawlEpisode("e1")}},
				"_links":    map[string]any{"next": map[string]any{"href": "/radio/catalog/podcast/broken/episodes?page=2&pageSize=50"}},
			})
		case strings.Contains(url, "/playback/manifest/"):
			return crawlJSON(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		}
		return testutil.Reply{Status: 404}
	}}

	kind := store.KindPodcast
	s.WriteSeries(&store.Series{ID: "broken", Title: "Broken", Link: "l", LastFetchedAt: clock.Now(), CatalogKind: &kind,
		Episodes: []store.Episode{{ID: "e1", Title: "e1", URL: "https://x/e1.mp3", ShareLink: "s", Date: clock.Now()}}})
	deadCursor := "/radio/catalog/podcast/broken/episodes?page=9&pageSize=50"
	s.SetBacklogState("broken", &deadCursor, false)

	c := New(context.Background(), s, nrk.New(fake, r, stats.New()), r, time.Microsecond)
	c.Enqueue("broken")
	if err := c.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}

	if fake.Count("page=1") != 1 {
		t.Errorf("page=1 requested %d times, want 1 (must not loop on broken next link)", fake.Count("page=1"))
	}
	if r.Can("backlog:broken") {
		t.Error("crawl should defer after hitting a broken next link")
	}
	got, _ := s.ReadSeries("broken")
	if got.BacklogComplete || got.BacklogCursor != nil {
		t.Errorf("complete=%v cursor=%v, want incomplete with reset cursor", got.BacklogComplete, got.BacklogCursor)
	}
}
