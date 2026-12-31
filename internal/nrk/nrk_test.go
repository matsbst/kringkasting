package nrk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/clock"
	"github.com/matsbst/kringkasting/internal/nrklink"
	"github.com/matsbst/kringkasting/internal/retry"
	"github.com/matsbst/kringkasting/internal/stats"
	"github.com/matsbst/kringkasting/internal/store"
	"github.com/matsbst/kringkasting/internal/testutil"
)

func jsonReply(v any) testutil.Reply {
	b, _ := json.Marshal(v)
	return testutil.Reply{Status: 200, Body: string(b)}
}

func nrkEpisode(id string) map[string]any {
	return map[string]any{
		"id": id, "episodeId": "l_" + id, "titles": map[string]any{"title": "T " + id, "subtitle": "S " + id},
		"date": "2026-10-01T06:00:00+02:00", "durationInSeconds": 60,
		"_links": map[string]any{"share": map[string]any{"href": "https://radio.nrk.no/podkast/x/l_" + id}},
	}
}

func newClient(t *testing.T, handle func(method, url string) testutil.Reply) (*Client, *testutil.FakeNRK) {
	t.Helper()
	s, _ := testutil.OpenStore(t)
	fake := &testutil.FakeNRK{Handle: handle}
	return New(fake, retry.New(s), stats.New()), fake
}

// a podcast with episodes a (MP3), b (no manifest: gone) and c (playable=null: gone)
func podcastHandler(method, url string) testutil.Reply {
	switch {
	case method == "HEAD":
		return testutil.Reply{Status: 200, Headers: map[string]string{"content-length": "4321"}}
	case strings.HasSuffix(url, "/radio/catalog/podcast/pod/episodes"):
		return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("a"), nrkEpisode("b"), nrkEpisode("c")}}})
	case strings.HasSuffix(url, "/radio/catalog/podcast/pod"):
		return jsonReply(map[string]any{"seriesType": "standard", "type": "podcast",
			"series": map[string]any{"id": "pod", "titles": map[string]any{"title": "Pod"},
				"squareImage": []any{map[string]any{"url": "small"}, map[string]any{"url": "large"}}}})
	case strings.HasSuffix(url, "/playback/manifest/podcast/l_a"):
		return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{
			map[string]any{"url": "https://x/a.m3u8"}, map[string]any{"url": "https://podkast.nrk.no/a.mp3"}}}})
	case strings.HasSuffix(url, "/playback/manifest/podcast/l_c"):
		return jsonReply(map[string]any{"playable": nil})
	}
	return testutil.Reply{Status: 404, Body: `"not found"`}
}

func TestGetSeriesParsesAndDropsUnavailable(t *testing.T) {
	c, fake := newClient(t, podcastHandler)
	var failed []string
	series, outcome := c.GetSeries("pod", FetchOptions{OnEpisodeFailure: func(id string) { failed = append(failed, id) }})
	if outcome != Found || series.Title != "Pod" || series.ImageURL != "large" || *series.CatalogKind != "podcast" {
		t.Fatalf("series %+v, outcome %v", series, outcome)
	}
	if len(series.Episodes) != 1 || series.Episodes[0].URL != "https://podkast.nrk.no/a.mp3" || *series.Episodes[0].Bytes != 4321 {
		t.Errorf("episodes %+v (progressive MP3 preferred, size from HEAD)", series.Episodes)
	}
	if fmt.Sprint(failed) != "[b c]" {
		t.Errorf("failures %v", failed)
	}
	if fake.Count("/catalog/series/") != 0 {
		t.Error("the podcast family answered; the series family must not be tried")
	}

	// the skip set spares manifest lookups for known episodes
	c2, fake2 := newClient(t, podcastHandler)
	c2.GetSeries("pod", FetchOptions{SkipEpisodeIDs: map[string]bool{"a": true, "b": true, "c": true}})
	if fake2.Count("/playback/manifest/") != 0 {
		t.Error("skipped episodes were looked up")
	}
}

// NRK lists daily shows hours before their rights start; until then the
// manifest is 200 with playable=null. Such an episode must not be looked up
// or recorded as a failure (which would hide it for a day), and must be
// picked up by the first refresh after it goes live.
func TestComingEpisodeIsSkippedUntilAvailable(t *testing.T) {
	defer clock.Unpin()
	now := time.Date(2026, 12, 31, 9, 54, 0, 0, time.UTC)
	clock.Pin(now)
	coming := nrkEpisode("new")
	coming["usageRights"] = map[string]any{"from": map[string]any{"date": "2026-12-31T12:03:00+01:00"}}
	live := nrkEpisode("old")
	live["usageRights"] = map[string]any{"from": map[string]any{"date": "2026-12-30T12:03:00+01:00"}}
	handler := func(method, url string) testutil.Reply {
		switch {
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		case strings.Contains(url, "/radio/catalog/podcast/pod/episodes"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{coming, live}}})
		case strings.HasSuffix(url, "/radio/catalog/podcast/pod"):
			return jsonReply(map[string]any{"seriesType": "standard", "series": map[string]any{"id": "pod", "titles": map[string]any{"title": "Pod"}}})
		case strings.Contains(url, "/playback/manifest/podcast/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://podkast.nrk.no/x.mp3"}}}})
		}
		return testutil.Reply{Status: 404}
	}
	c, fake := newClient(t, handler)
	var failed []string
	onFailure := func(id string) { failed = append(failed, id) }
	series, _ := c.GetSeries("pod", FetchOptions{OnEpisodeFailure: onFailure})
	if len(series.Episodes) != 1 || series.Episodes[0].ID != "old" || len(failed) != 0 {
		t.Fatalf("before release: episodes %+v, failures %v", series.Episodes, failed)
	}
	if fake.Count("/playback/manifest/podcast/l_new") != 0 {
		t.Error("an episode whose rights haven't started was looked up")
	}

	clock.Pin(now.Add(3 * time.Hour))
	result := c.GetNewEpisodes("pod", store.KindPodcast, FetchOptions{SkipEpisodeIDs: map[string]bool{"old": true}, OnEpisodeFailure: onFailure})
	if result == nil || len(result.Episodes) != 1 || result.Episodes[0].ID != "new" || len(failed) != 0 {
		t.Fatalf("after release: %+v, failures %v", result, failed)
	}
}

func TestNotYetAvailable(t *testing.T) {
	now := time.Date(2026, 12, 31, 11, 3, 0, 0, time.UTC)
	withFrom := func(date string) Episode {
		var e Episode
		_ = json.Unmarshal([]byte(`{"usageRights":{"from":{"date":"`+date+`"}}}`), &e)
		return e
	}
	for _, tc := range []struct {
		name string
		e    Episode
		want bool
	}{
		{"missing usageRights", Episode{}, false},
		{"empty date", withFrom(""), false},
		{"malformed date fails open", withFrom("1. januar 2027"), false},
		{"starts exactly now", withFrom("2026-12-31T12:03:00+01:00"), false},
		{"already started", withFrom("2026-12-30T12:03:00+01:00"), false},
		{"starts later", withFrom("2026-12-31T12:04:00+01:00"), true},
	} {
		if got := tc.e.notYetAvailable(now); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// the backlog crawl must not look up or record a failure for a coming episode
func TestEpisodePageSkipsComingEpisode(t *testing.T) {
	defer clock.Unpin()
	clock.Pin(time.Date(2026, 12, 31, 9, 54, 0, 0, time.UTC))
	coming := nrkEpisode("new")
	coming["usageRights"] = map[string]any{"from": map[string]any{"date": "2026-12-31T12:03:00+01:00"}}
	c, fake := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		case strings.Contains(url, "/radio/catalog/podcast/pod/episodes"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{coming, nrkEpisode("old")}}})
		case strings.Contains(url, "/playback/manifest/podcast/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://podkast.nrk.no/x.mp3"}}}})
		}
		return testutil.Reply{Status: 404}
	})
	kind := store.KindPodcast
	var failed []string
	page := c.GetEpisodePage("pod", "", nil, func(id string) { failed = append(failed, id) }, &kind)
	if page == nil || len(page.Episodes) != 1 || page.Episodes[0].ID != "old" || len(failed) != 0 {
		t.Fatalf("page %+v, failures %v", page, failed)
	}
	if fake.Count("/playback/manifest/podcast/l_new") != 0 {
		t.Error("an episode whose rights haven't started was looked up")
	}
}

func TestNotFoundVersusOutage(t *testing.T) {
	c, _ := newClient(t, func(string, string) testutil.Reply { return testutil.Reply{Status: 404} })
	if _, outcome := c.GetSeries("nope", FetchOptions{}); outcome != NotFound {
		t.Errorf("404 everywhere: %v, want NotFound", outcome)
	}
	if _, outcome := c.GetSeason("nope", "s", FetchOptions{}); outcome != NotFound {
		t.Errorf("season 404: %v, want NotFound", outcome)
	}
	c, _ = newClient(t, func(string, string) testutil.Reply { return testutil.Reply{Status: 503} })
	if _, outcome := c.GetSeries("down", FetchOptions{}); outcome != Unavailable {
		t.Errorf("503: %v, want Unavailable", outcome)
	}
}

func TestEpisodePagePaginationAndTransientFailures(t *testing.T) {
	c, _ := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case strings.Contains(url, "/radio/catalog/podcast/arkiv/episodes?page=1"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("p1")}},
				"_links": map[string]any{"next": map[string]any{"href": "/radio/catalog/podcast/arkiv/episodes?page=2&pageSize=50"}}})
		case strings.Contains(url, "/radio/catalog/podcast/arkiv/episodes?page=2"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("p2"), nrkEpisode("flaky")}}})
		case strings.HasSuffix(url, "/l_flaky"):
			return testutil.Reply{Status: 503}
		case strings.Contains(url, "/playback/manifest/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		}
		return testutil.Reply{Status: 404}
	})
	first := c.GetEpisodePage("arkiv", "", map[string]bool{}, nil, nil)
	if first == nil || len(first.Episodes) != 1 || first.NextHref != "/radio/catalog/podcast/arkiv/episodes?page=2&pageSize=50" {
		t.Fatalf("first page %+v", first)
	}
	second := c.GetEpisodePage("arkiv", first.NextHref, map[string]bool{}, nil, nil)
	if second == nil || len(second.Episodes) != 1 || second.TransientFailures != 1 || second.NextHref != "" {
		t.Errorf("second page %+v", second)
	}
}

// A manifest NRK refuses (4xx) fails at once; one that keeps failing
// transiently fails after five real attempts, so its page can move on.
// Waiting for a retry deadline doesn't count as an attempt.
func TestManifestFailuresGiveUp(t *testing.T) {
	defer clock.Unpin()
	now := time.Now()
	clock.Pin(now)
	c, fake := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case strings.HasSuffix(url, "/l_forbidden"):
			return testutil.Reply{Status: 403}
		case strings.HasSuffix(url, "/l_flaky"):
			return testutil.Reply{Status: 500}
		}
		return testutil.Reply{Status: 404}
	})
	resolve := func(id string) mediaResult {
		_, result := c.episodeWithDownloadLink(Episode{ID: id, EpisodeID: "l_" + id}, "podcast")
		return result
	}
	if resolve("forbidden") != mediaGone {
		t.Error("a 403 manifest must count as gone")
	}
	for attempt := 1; attempt < maxManifestFailures; attempt++ {
		if resolve("flaky") != mediaTransient {
			t.Fatalf("attempt %d: want transient", attempt)
		}
		// inside the URL's retry deadline: no request, no attempt counted
		before := len(fake.Requests)
		if resolve("flaky") != mediaTransient || len(fake.Requests) != before {
			t.Fatal("a pending deadline must not cost a request or an attempt")
		}
		now = now.Add(25 * time.Hour)
		clock.Pin(now)
	}
	if resolve("flaky") != mediaGone {
		t.Errorf("attempt %d: want gone", maxManifestFailures)
	}
}

// The first page of a cheap refresh answering 404 is reported as gone
// (dead cursor or moved series), unlike an outage.
func TestNewEpisodesFirstPageGone(t *testing.T) {
	status := 404
	c, _ := newClient(t, func(string, string) testutil.Reply { return testutil.Reply{Status: status} })
	if r := c.GetNewEpisodes("show", store.KindPodcast, FetchOptions{}); r == nil || !r.Gone {
		t.Errorf("404: %+v, want gone", r)
	}
	status = 503
	if r := c.GetNewEpisodes("other", store.KindPodcast, FetchOptions{}); r != nil {
		t.Errorf("503: %+v, want nil", r)
	}
}

// An empty page that ends the listing mid-crawl is retried, not taken as
// the end of the archive.
func TestEmptyArchivePageIsNotTheEnd(t *testing.T) {
	c, _ := newClient(t, func(method, url string) testutil.Reply {
		if strings.Contains(url, "/episodes?page=7") {
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{}}})
		}
		return testutil.Reply{Status: 404}
	})
	if page := c.GetEpisodePage("arkiv", "/radio/catalog/podcast/arkiv/episodes?page=7&pageSize=50", map[string]bool{}, nil, nil); page != nil {
		t.Errorf("empty mid-crawl page: %+v, want nil", page)
	}
}

func TestSeasonPagination(t *testing.T) {
	c, _ := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case strings.HasSuffix(url, "/radio/catalog/podcast/paraply/seasons/s1"):
			return jsonReply(map[string]any{"titles": map[string]any{"title": "Sesong"}, "_embedded": map[string]any{
				"episodes": map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("e1")}},
					"_links": map[string]any{"next": map[string]any{"href": "/radio/catalog/podcast/paraply/seasons/s1/episodes?page=2"}}}}})
		case strings.Contains(url, "/seasons/s1/episodes?page=2"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("e2")}}})
		case strings.Contains(url, "/playback/manifest/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		}
		return testutil.Reply{Status: 404}
	})
	season, outcome := c.GetSeason("paraply", "s1", FetchOptions{})
	if outcome != Found || season.ID != "paraply/sesong/s1" || season.Link != "https://radio.nrk.no/podkast/paraply/sesong/s1" ||
		len(season.Episodes) != 2 {
		t.Errorf("season %+v %v", season, outcome)
	}
}

// Mixed-case series and season ids are canonicalized before talking to NRK
// and when constructing stored ids, while episode ids preserve case.
func TestCanonicalSeriesAndSeasonIDs(t *testing.T) {
	c, fake := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case strings.HasSuffix(url, "/radio/catalog/podcast/musikkhistorier/episodes"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("e1")}}})
		case strings.HasSuffix(url, "/radio/catalog/podcast/musikkhistorier"):
			return jsonReply(map[string]any{"seriesType": "umbrella", "type": "podcast",
				"series": map[string]any{"id": "musikkhistorier", "titles": map[string]any{"title": "Musikkhistorier"}}})
		case strings.HasSuffix(url, "/radio/catalog/podcast/musikkhistorier/seasons/miles-davis"):
			return jsonReply(map[string]any{
				"name":   "miles-davis",
				"titles": map[string]any{"title": "Miles Davis"},
				"_links": map[string]any{"podcast": map[string]any{"name": "musikkhistorier"}},
				"_embedded": map[string]any{"episodes": map[string]any{
					"_embedded": map[string]any{"episodes": []any{nrkEpisode("e1")}}}},
			})
		case strings.HasSuffix(url, "/radio/catalog/series/radioteatret/episodes/DMPO39000514"):
			return jsonReply(map[string]any{"indexPoints": []any{}})
		case strings.Contains(url, "/playback/manifest/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		}
		return testutil.Reply{Status: 404}
	})

	series, outcome := c.GetSeries("Musikkhistorier", FetchOptions{})
	if outcome != Found || series.ID != "musikkhistorier" || series.Link != "https://radio.nrk.no/podkast/musikkhistorier" {
		t.Fatalf("GetSeries mixed-case: %+v %v", series, outcome)
	}
	season, outcome := c.GetSeason("Musikkhistorier", "Miles-Davis", FetchOptions{})
	if outcome != Found || season.ID != "musikkhistorier/sesong/miles-davis" ||
		season.Link != "https://radio.nrk.no/podkast/musikkhistorier/sesong/miles-davis" {
		t.Fatalf("GetSeason mixed-case: %+v %v", season, outcome)
	}
	kind := store.KindSeries
	if _, status := c.GetEpisodeResult("Radioteatret", "DMPO39000514", &kind); status != 200 {
		t.Fatalf("GetEpisodeResult mixed-case series + uppercase episode: status %d", status)
	}
	for _, req := range fake.Requests {
		if strings.Contains(req, "Musikkhistorier") || strings.Contains(req, "Miles-Davis") || strings.Contains(req, "Radioteatret") {
			t.Errorf("non-canonical slug reached NRK: %s", req)
		}
	}
	if fake.Count("/radio/catalog/series/radioteatret/episodes/DMPO39000514") != 1 {
		t.Errorf("episode id case was not preserved: %v", fake.Requests)
	}
}

func TestSearch(t *testing.T) {
	var queries []string
	c, fake := newClient(t, func(method, url string) testutil.Reply {
		queries = append(queries, url)
		switch {
		case strings.Contains(url, "q=down"):
			return testutil.Reply{Status: 500}
		case strings.Contains(url, "q=ingenting"):
			return jsonReply(map[string]any{"results": map[string]any{}})
		}
		return jsonReply(map[string]any{"results": map[string]any{"series": map[string]any{"results": []any{
			map[string]any{"seriesId": "abels_taarn", "type": "podcast", "title": "Abels tårn"}}}}})
	})
	if got := c.Search(" Abels tårn & co "); len(got) != 1 || got[0].SeriesID != "abels_taarn" {
		t.Errorf("results %+v", got)
	}
	if !strings.HasSuffix(queries[0], "?q=Abels%20t%C3%A5rn%20%26%20co") {
		t.Errorf("query not encoded like encodeURIComponent: %s", queries[0])
	}
	c.Search("abels TÅRN & co")
	if fake.Count("search?q=") != 1 {
		t.Error("repeated queries are served from the micro-cache (case-insensitive)")
	}
	if got := c.Search("ingenting"); got == nil || len(got) != 0 {
		t.Errorf("no matches must be an empty slice, got %v", got)
	}
	if c.Search("down") != nil || c.Search("   ") != nil {
		t.Error("outages and empty queries must be nil")
	}
	c.Search(strings.Repeat("ø", 150))
	if last := queries[len(queries)-1]; strings.Count(last, "%C3%B8") != 100 {
		t.Errorf("query must be clamped to 100 characters, got %d", strings.Count(last, "%C3%B8"))
	}
}

// 429/5xx with Retry-After defer the URL and its whole origin.
func TestRetryAfterBlocksOrigin(t *testing.T) {
	c, fake := newClient(t, func(string, string) testutil.Reply {
		return testutil.Reply{Status: 429, Headers: map[string]string{"retry-after": "120"}}
	})
	var v any
	if status, _ := c.GetJSON(API+"/a", &v); status != 429 {
		t.Fatalf("status %d", status)
	}
	if status, _ := c.GetJSON(API+"/other", &v); status != 503 || len(fake.Requests) != 1 {
		t.Errorf("origin not blocked: status %d after %d requests", status, len(fake.Requests))
	}
}

// A burst of 429s pauses the origin only as long as NRK asked: the
// escalating backoff applies to each URL, not to all of NRK.
func TestRetryAfterBurstDoesNotEscalateOrigin(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	r := retry.New(s)
	gate := make(chan struct{})
	fake := &testutil.FakeNRK{Gate: gate, Handle: func(string, string) testutil.Reply {
		return testutil.Reply{Status: 429, Headers: map[string]string{"retry-after": "30"}}
	}}
	c := New(fake, r, stats.New())
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			var v any
			c.GetJSON(fmt.Sprintf("%s/burst%d", API, i), &v)
		})
	}
	time.Sleep(200 * time.Millisecond)
	close(gate)
	wg.Wait()
	if len(fake.Requests) != 10 {
		t.Fatalf("%d requests, want 10 in flight together", len(fake.Requests))
	}
	wait := time.Duration(r.At("origin:"+originOf(API))-time.Now().UnixMilli()) * time.Millisecond
	if wait <= 0 || wait > 31*time.Second {
		t.Errorf("origin paused for %v, want about 30s", wait)
	}
}

// At most 12 NRK requests run at once across all operations, and the
// queue behind them is capped at 64.
func TestGlobalConcurrencyCap(t *testing.T) {
	gate := make(chan struct{})
	c, fake := newClient(t, func(string, string) testutil.Reply { return testutil.Reply{Status: 200, Body: "{}"} })
	fake.Gate = gate
	var wg sync.WaitGroup
	var failed atomic.Int32
	for i := range 12 + 64 + 5 {
		wg.Go(func() {
			var v any
			if status, _ := c.GetJSON(fmt.Sprintf("%s/r%d", API, i), &v); status == 0 {
				failed.Add(1)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	close(gate)
	wg.Wait()
	if max := fake.MaxInFlight.Load(); max != maxConcurrentUpstream {
		t.Errorf("max in flight %d, want %d", max, maxConcurrentUpstream)
	}
	if failed.Load() != 5 {
		t.Errorf("%d requests failed fast, want 5 beyond the queue cap", failed.Load())
	}
}

func TestMapConcurrent(t *testing.T) {
	var inFlight, peak atomic.Int32
	items := []int{5, 3, 8, 1, 9, 2, 7}
	got := mapConcurrent(items, 3, func(n int) int {
		current := inFlight.Add(1)
		for {
			p := peak.Load()
			if current <= p || peak.CompareAndSwap(p, current) {
				break
			}
		}
		time.Sleep(time.Duration(n) * time.Millisecond)
		inFlight.Add(-1)
		return n * 10
	})
	if fmt.Sprint(got) != "[50 30 80 10 90 20 70]" || peak.Load() > 3 {
		t.Errorf("results %v, peak %d", got, peak.Load())
	}
}

func TestEncodeURIComponent(t *testing.T) {
	for in, want := range map[string]string{
		"a b": "a%20b", "æøå": "%C3%A6%C3%B8%C3%A5", "-_.!~*'()": "-_.!~*'()", "a/b?c=d&e": "a%2Fb%3Fc%3Dd%26e",
	} {
		if got := EncodeURIComponent(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// NRK load limits must keep their values (docs/nrk-api-usage.md).
func TestLoadLimits(t *testing.T) {
	if maxConcurrentUpstream != 12 || maxQueuedUpstream != 64 || fetchConcurrency != 6 || backlogConcurrency != 3 ||
		requestTimeout != 15*time.Second || searchCacheTTL != 5*time.Minute {
		t.Error("NRK load limits changed")
	}
}

// An undecodable 200 counts once, as a failure; an error page's length is
// never taken as a file size.
func TestUpstreamCountsAndSizes(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	counters := stats.New()
	fake := &testutil.FakeNRK{Handle: func(method, url string) testutil.Reply {
		if method == "HEAD" {
			return testutil.Reply{Status: 404, Headers: map[string]string{"content-length": "512"}}
		}
		return testutil.Reply{Status: 200, Body: "<html>not json"}
	}}
	c := New(fake, retry.New(s), counters)
	var v any
	if status, ok := c.GetJSON(API+"/broken", &v); status != 0 || ok {
		t.Errorf("undecodable body: %d %v", status, ok)
	}
	if snap := counters.Snapshot(); snap.UpstreamTotal != 1 || snap.UpstreamErrors != 1 {
		t.Errorf("counted %d requests, %d errors; want 1 and 1", snap.UpstreamTotal, snap.UpstreamErrors)
	}
	if status, size := c.up.head("https://podkast.nrk.no/missing.mp3"); status != 404 || size != nil {
		t.Errorf("HEAD 404: status %d, size %v; want no size", status, size)
	}
}

// Stop cancels requests in flight without recording NRK failures or
// backoff, and fails later ones at once.
func TestStopCancelsRequests(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	r := retry.New(s)
	counters := stats.New()
	gate := make(chan struct{})
	fake := &testutil.FakeNRK{Gate: gate, Handle: func(string, string) testutil.Reply { return jsonReply(map[string]any{}) }}
	c := New(&cancellable{fake}, r, counters)
	done := make(chan int, 1)
	go func() {
		var v any
		status, _ := c.GetJSON(API+"/slow", &v)
		done <- status
	}()
	time.Sleep(100 * time.Millisecond)
	c.Stop()
	select {
	case status := <-done:
		if status != 0 {
			t.Errorf("cancelled request: status %d", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop didn't cancel the request in flight")
	}
	close(gate)
	if !r.Can("GET:"+API+"/slow") || counters.Snapshot().UpstreamTotal != 0 {
		t.Error("a cancelled request must not count as an NRK failure")
	}
}

// A response body read cut off by Stop mid-JSON-decode must not record
// upstream error stats, persist retry backoff, or burn manifest failures.
func TestStopMidBodyDecodeSkipsStatsAndBackoff(t *testing.T) {
	newStreamingTransport := func(buf int) (http.RoundTripper, chan struct{}) {
		reading := make(chan struct{}, buf)
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err
			}
			body := &cutOffBody{
				chunk:   []byte(`{"series":`),
				ctx:     req.Context(),
				reading: reading,
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       body,
			}, nil
		})
		return rt, reading
	}

	t.Run("GetJSON", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		counters := stats.New()
		rt, reading := newStreamingTransport(1)
		c := New(rt, r, counters)

		url := API + "/mid-body"
		type result struct {
			status    int
			ok        bool
			attempted bool
		}
		done := make(chan result, 1)
		go func() {
			var v map[string]any
			status, ok, attempted := c.up.getJSONAttempt(url, &v)
			done <- result{status, ok, attempted}
		}()

		select {
		case <-reading:
		case <-time.After(5 * time.Second):
			t.Fatal("request never started reading response body")
		}
		c.Stop()

		select {
		case res := <-done:
			if res.status != 0 || res.ok || res.attempted {
				t.Errorf("got (%d, %v, %v), want (0, false, false)", res.status, res.ok, res.attempted)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not interrupt JSON decode")
		}
		snap := counters.Snapshot()
		if snap.UpstreamTotal != 0 || snap.UpstreamErrors != 0 {
			t.Errorf("stats = %d total, %d errors; want 0 and 0", snap.UpstreamTotal, snap.UpstreamErrors)
		}
		if !r.Can("GET:" + url) {
			t.Error("mid-decode shutdown must not persist retry backoff")
		}
	})

	t.Run("GetSeries", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		counters := stats.New()
		rt, reading := newStreamingTransport(2)
		c := New(rt, r, counters)

		done := make(chan Outcome, 1)
		go func() {
			_, outcome := c.GetSeries("pod", FetchOptions{})
			done <- outcome
		}()

		for range 2 {
			select {
			case <-reading:
			case <-time.After(5 * time.Second):
				t.Fatal("GetSeries never started reading response bodies")
			}
		}
		c.Stop()

		select {
		case outcome := <-done:
			if outcome != Unavailable {
				t.Errorf("GetSeries outcome = %v, want Unavailable", outcome)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not interrupt GetSeries")
		}
		snap := counters.Snapshot()
		if snap.UpstreamTotal != 0 || snap.UpstreamErrors != 0 {
			t.Errorf("stats = %d total, %d errors; want 0 and 0", snap.UpstreamTotal, snap.UpstreamErrors)
		}
		for _, url := range []string{
			API + "/radio/catalog/podcast/pod",
			API + "/radio/catalog/podcast/pod/episodes",
			API + "/radio/catalog/series/pod",
			API + "/radio/catalog/series/pod/episodes",
		} {
			if !r.Can("GET:" + url) {
				t.Errorf("mid-decode shutdown persisted retry backoff for %s", url)
			}
		}
	})

	t.Run("Manifest", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		r := retry.New(s)
		counters := stats.New()
		rt, reading := newStreamingTransport(1)
		c := New(rt, r, counters)

		done := make(chan mediaResult, 1)
		go func() {
			_, res := c.episodeWithDownloadLink(Episode{ID: "ep1", EpisodeID: "l_ep1"}, "podcast")
			done <- res
		}()

		select {
		case <-reading:
		case <-time.After(5 * time.Second):
			t.Fatal("manifest fetch never started reading response body")
		}
		c.Stop()

		select {
		case res := <-done:
			if res != mediaTransient {
				t.Errorf("manifest result = %v, want mediaTransient", res)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not interrupt manifest decode")
		}
		snap := counters.Snapshot()
		if snap.UpstreamTotal != 0 || snap.UpstreamErrors != 0 {
			t.Errorf("stats = %d total, %d errors; want 0 and 0", snap.UpstreamTotal, snap.UpstreamErrors)
		}
		if !r.Can("GET:" + API + "/playback/manifest/podcast/l_ep1") {
			t.Error("mid-decode shutdown must not persist manifest retry backoff")
		}
		c.manifestMu.Lock()
		failures := c.manifestFailures["ep1"]
		c.manifestMu.Unlock()
		if failures != 0 {
			t.Errorf("manifestFailures = %d, want 0", failures)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// cutOffBody delivers a partial JSON prefix, signals reading, then blocks
// until the request context is cancelled.
type cutOffBody struct {
	chunk   []byte
	ctx     context.Context
	reading chan struct{}
	sent    bool
}

func (b *cutOffBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		n := copy(p, b.chunk)
		select {
		case b.reading <- struct{}{}:
		default:
		}
		return n, nil
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *cutOffBody) Close() error { return nil }

// cancellable makes a gated fake give up when the request's context ends,
// as a real transport does.
type cancellable struct{ fake *testutil.FakeNRK }

func (c *cancellable) RoundTrip(req *http.Request) (*http.Response, error) {
	type result struct {
		resp *http.Response
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		resp, err := c.fake.RoundTrip(req)
		ch <- result{resp, err}
	}()
	select {
	case r := <-ch:
		return r.resp, r.err
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

// Identical searches arriving together share one NRK request.
func TestConcurrentSearchesShareOneRequest(t *testing.T) {
	gate := make(chan struct{})
	c, fake := newClient(t, func(string, string) testutil.Reply {
		return jsonReply(map[string]any{"results": map[string]any{"series": map[string]any{"results": []any{}}}})
	})
	fake.Gate = gate
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { c.Search("Dagsnytt") })
	}
	time.Sleep(100 * time.Millisecond)
	close(gate)
	wg.Wait()
	if len(fake.Requests) != 1 {
		t.Errorf("%d NRK requests for 10 identical searches, want 1", len(fake.Requests))
	}
}

// A saved archive cursor returning 404 or 410 is reported as Gone so the
// crawler can reset it, unlike a 503 outage or a 404 with no saved cursor.
func TestEpisodePageDeadCursorIsGone(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		c, _ := newClient(t, func(string, string) testutil.Reply { return testutil.Reply{Status: status} })
		page := c.GetEpisodePage("arkiv", "/radio/catalog/podcast/arkiv/episodes?page=5&pageSize=50", map[string]bool{}, nil, nil)
		if page == nil || !page.Gone {
			t.Errorf("status %d with cursor: %+v, want Gone", status, page)
		}
		if page := c.GetEpisodePage("arkiv", "", map[string]bool{}, nil, nil); page != nil {
			t.Errorf("status %d without cursor: %+v, want nil", status, page)
		}
	}
	c, _ := newClient(t, func(string, string) testutil.Reply { return testutil.Reply{Status: http.StatusServiceUnavailable} })
	if page := c.GetEpisodePage("arkiv", "/radio/catalog/podcast/arkiv/episodes?page=5&pageSize=50", map[string]bool{}, nil, nil); page != nil {
		t.Errorf("503 with cursor: %+v, want nil", page)
	}
}

// An empty listing page with no next link must be treated as transient so
// video backfill doesn't mark Done permanently on an NRK hiccup.
func TestListClipIDsEmptyPageIsTransient(t *testing.T) {
	c, _ := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case strings.Contains(url, "empty-end"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{}}})
		case strings.Contains(url, "empty-with-next"):
			return jsonReply(map[string]any{
				"_embedded": map[string]any{"episodes": []any{}},
				"_links":    map[string]any{"next": map[string]any{"href": "/radio/catalog/podcast/show/episodes?page=2&pageSize=50"}},
			})
		case strings.Contains(url, "last-page"):
			ep := nrkEpisode("e1")
			ep["clipId"] = "clip-1"
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{ep}}})
		}
		return testutil.Reply{Status: 404}
	})
	if _, _, ok := c.ListClipIDs("empty-end", "", nil); ok {
		t.Error("empty first page with no next link must be transient")
	}
	if _, _, ok := c.ListClipIDs("show", "/radio/catalog/podcast/empty-end/episodes?page=3&pageSize=50", nil); ok {
		t.Error("empty later page with no next link must be transient")
	}
	if _, next, ok := c.ListClipIDs("empty-with-next", "", nil); !ok || next == "" {
		t.Errorf("empty page with next link: ok=%v next=%q, want ok and next", ok, next)
	}
	ids, next, ok := c.ListClipIDs("last-page", "", nil)
	if !ok || next != "" || ids["e1"] != "clip-1" {
		t.Errorf("non-empty last page: ids=%v next=%q ok=%v", ids, next, ok)
	}
}

// Umbrella shows follow season pagination beyond the embedded first page,
// skipping known episodes only after listing all pages, and call
// OnIncomplete when a subsequent season page fails.
func TestUmbrellaFollowsSeasonPagination(t *testing.T) {
	page2Fails := false
	c, fake := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case strings.HasSuffix(url, "/radio/catalog/podcast/paraply/episodes"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("e1")}}})
		case strings.HasSuffix(url, "/radio/catalog/podcast/paraply"):
			return jsonReply(map[string]any{
				"seriesType": "umbrella", "type": "podcast",
				"series": map[string]any{"id": "paraply", "titles": map[string]any{"title": "Paraply"}},
				"_links": map[string]any{"seasons": []any{map[string]any{"href": "/radio/catalog/podcast/paraply/seasons/s1"}}},
			})
		case strings.HasSuffix(url, "/radio/catalog/podcast/paraply/seasons/s1"):
			return jsonReply(map[string]any{"titles": map[string]any{"title": "S1"}, "_embedded": map[string]any{
				"episodes": map[string]any{
					"_embedded": map[string]any{"episodes": []any{nrkEpisode("e1")}},
					"_links":    map[string]any{"next": map[string]any{"href": "/radio/catalog/podcast/paraply/seasons/s1/episodes?page=2"}},
				},
			}})
		case strings.Contains(url, "/seasons/s1/episodes?page=2"):
			if page2Fails {
				return testutil.Reply{Status: 503}
			}
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("e2")}}})
		case strings.Contains(url, "/playback/manifest/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		}
		return testutil.Reply{Status: 404}
	})

	// skipping page 1's episode still discovers and resolves page 2's episode
	incomplete := false
	series, outcome := c.GetSeries("paraply", FetchOptions{
		SkipEpisodeIDs: map[string]bool{"e1": true},
		OnIncomplete:   func() { incomplete = true },
	})
	if outcome != Found || incomplete || len(series.Episodes) != 1 || series.Episodes[0].ID != "e2" {
		t.Fatalf("umbrella page 2: outcome=%v incomplete=%v episodes=%+v", outcome, incomplete, series.Episodes)
	}
	if fake.Count("/playback/manifest/podcast/l_e1") != 0 {
		t.Error("skipped episode on page 1 must not trigger a manifest lookup")
	}

	// if page 2 fails, page 1 is kept and OnIncomplete is called
	page2Fails = true
	c2, _ := newClient(t, fake.Handle)
	incomplete = false
	series, outcome = c2.GetSeries("paraply", FetchOptions{OnIncomplete: func() { incomplete = true }})
	if outcome != Found || !incomplete || len(series.Episodes) != 1 || series.Episodes[0].ID != "e1" {
		t.Errorf("failed season page 2: outcome=%v incomplete=%v episodes=%+v", outcome, incomplete, series.Episodes)
	}
}

// Transient manifest failures in GetSeries and GetSeason trigger OnIncomplete
// so the feed retries soon, while definitive manifest failures do not.
func TestTransientManifestCallsOnIncomplete(t *testing.T) {
	manifestStatus := http.StatusServiceUnavailable
	handle := func(method, url string) testutil.Reply {
		switch {
		case strings.HasSuffix(url, "/radio/catalog/podcast/show/episodes"):
			return jsonReply(map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("ok"), nrkEpisode("bad")}}})
		case strings.HasSuffix(url, "/radio/catalog/podcast/show"):
			return jsonReply(map[string]any{"seriesType": "standard", "type": "podcast",
				"series": map[string]any{"id": "show", "titles": map[string]any{"title": "Show"}}})
		case strings.HasSuffix(url, "/radio/catalog/podcast/paraply/seasons/s1"):
			return jsonReply(map[string]any{"titles": map[string]any{"title": "S1"}, "_embedded": map[string]any{
				"episodes": map[string]any{"_embedded": map[string]any{"episodes": []any{nrkEpisode("ok"), nrkEpisode("bad")}}},
			}})
		case strings.HasSuffix(url, "/l_bad"):
			return testutil.Reply{Status: manifestStatus}
		case strings.Contains(url, "/playback/manifest/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		}
		return testutil.Reply{Status: 404}
	}

	c, _ := newClient(t, handle)
	incomplete := false
	series, outcome := c.GetSeries("show", FetchOptions{OnIncomplete: func() { incomplete = true }})
	if outcome != Found || !incomplete || len(series.Episodes) != 1 {
		t.Errorf("GetSeries transient manifest: outcome=%v incomplete=%v eps=%d", outcome, incomplete, len(series.Episodes))
	}

	c2, _ := newClient(t, handle)
	incomplete = false
	season, outcome := c2.GetSeason("paraply", "s1", FetchOptions{OnIncomplete: func() { incomplete = true }})
	if outcome != Found || !incomplete || len(season.Episodes) != 1 {
		t.Errorf("GetSeason transient manifest: outcome=%v incomplete=%v eps=%d", outcome, incomplete, len(season.Episodes))
	}

	// definitive 404 manifest is not incomplete
	manifestStatus = http.StatusNotFound
	c3, _ := newClient(t, handle)
	incomplete = false
	if _, outcome := c3.GetSeries("show", FetchOptions{OnIncomplete: func() { incomplete = true }}); outcome != Found || incomplete {
		t.Errorf("GetSeries definitive 404: outcome=%v incomplete=%v, want incomplete=false", outcome, incomplete)
	}
	incomplete = false
	if _, outcome := c3.GetSeason("paraply", "s1", FetchOptions{OnIncomplete: func() { incomplete = true }}); outcome != Found || incomplete {
		t.Errorf("GetSeason definitive 404: outcome=%v incomplete=%v, want incomplete=false", outcome, incomplete)
	}
}

// Local queue saturation and post-queue origin deadlines must not count
// toward maxManifestFailures or mark healthy episodes as mediaGone.
func TestLocalDeferralDoesNotBurnManifestFailures(t *testing.T) {
	// Part 1: local queue saturation
	gate := make(chan struct{})
	c, fake := newClient(t, func(string, string) testutil.Reply { return testutil.Reply{Status: 200, Body: "{}"} })
	fake.Gate = gate
	var wg sync.WaitGroup
	for i := range maxConcurrentUpstream + maxQueuedUpstream {
		wg.Go(func() {
			var v any
			c.GetJSON(fmt.Sprintf("%s/fill-%d", API, i), &v)
		})
	}
	// wait until all slots and queue entries are occupied
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.up.mu.Lock()
		full := c.up.inFlight == maxConcurrentUpstream && len(c.up.waiters) == maxQueuedUpstream
		c.up.mu.Unlock()
		if full {
			break
		}
		if time.Now().After(deadline) {
			close(gate)
			t.Fatal("upstream queue did not saturate")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for i := range maxManifestFailures + 2 {
		_, res := c.episodeWithDownloadLink(Episode{ID: "sat", EpisodeID: "l_sat"}, "podcast")
		if res != mediaTransient {
			close(gate)
			t.Fatalf("saturation call %d: got %v, want mediaTransient", i+1, res)
		}
	}
	close(gate)
	wg.Wait()
	c.manifestMu.Lock()
	satFailures := c.manifestFailures["sat"]
	c.manifestMu.Unlock()
	if satFailures != 0 {
		t.Errorf("saturation recorded %d manifest failures, want 0", satFailures)
	}

	// Part 2: post-queue origin retry deadline set while queued.
	// Every in-flight request returns 429 Retry-After: 60, so recordOutcome
	// always sets the origin deadline before defer u.release() wakes any waiter.
	gate2 := make(chan struct{})
	c2, fake2 := newClient(t, func(method, url string) testutil.Reply {
		if strings.Contains(url, "/busy-") {
			return testutil.Reply{Status: 429, Headers: map[string]string{"retry-after": "60"}}
		}
		return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.mp3"}}}})
	})
	fake2.Gate = gate2
	var wg2 sync.WaitGroup
	for i := range maxConcurrentUpstream {
		path := fmt.Sprintf("%s/busy-%d", API, i)
		wg2.Go(func() {
			var v any
			c2.GetJSON(path, &v)
		})
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		c2.up.mu.Lock()
		busy := c2.up.inFlight == maxConcurrentUpstream
		c2.up.mu.Unlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			close(gate2)
			t.Fatal("in-flight slots did not fill")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// queue manifest lookups behind the in-flight requests so they pass the
	// pre-queue allowed check and hit the post-queue origin deadline
	results := make(chan mediaResult, maxManifestFailures+1)
	for range maxManifestFailures + 1 {
		wg2.Go(func() {
			_, res := c2.episodeWithDownloadLink(Episode{ID: "queued", EpisodeID: "l_queued"}, "podcast")
			results <- res
		})
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		c2.up.mu.Lock()
		queued := len(c2.up.waiters) == maxManifestFailures+1
		c2.up.mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			close(gate2)
			t.Fatal("manifest lookups did not enter queue")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(gate2)
	wg2.Wait()
	close(results)
	for res := range results {
		if res != mediaTransient {
			t.Errorf("post-queue origin deadline: got %v, want mediaTransient", res)
		}
	}
	if got := fake2.Count("/playback/manifest/"); got != 0 {
		t.Errorf("%d manifest requests reached NRK despite post-queue origin deadline", got)
	}
	c2.manifestMu.Lock()
	queuedFailures := c2.manifestFailures["queued"]
	c2.manifestMu.Unlock()
	if queuedFailures != 0 {
		t.Errorf("post-queue deadline recorded %d manifest failures, want 0", queuedFailures)
	}
}

// Audio manifest selection skips DRM-encrypted assets for both progressive
// MP3 and HLS fallback.
func TestAudioManifestSkipsEncryptedAssets(t *testing.T) {
	c, _ := newClient(t, func(method, url string) testutil.Reply {
		if method == "HEAD" {
			return testutil.Reply{Status: 200}
		}
		switch {
		case strings.HasSuffix(url, "/l_enc_mp3_clear_mp3"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{
				map[string]any{"url": "https://x/drm.mp3", "encrypted": true},
				map[string]any{"url": "https://x/clear.mp3", "encrypted": false},
			}}})
		case strings.HasSuffix(url, "/l_enc_mp3_clear_hls"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{
				map[string]any{"url": "https://x/drm.mp3", "encrypted": true},
				map[string]any{"url": "https://x/clear.m3u8", "encrypted": false},
			}}})
		case strings.HasSuffix(url, "/l_enc_hls_clear_hls"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{
				map[string]any{"url": "https://x/drm.m3u8", "encrypted": true},
				map[string]any{"url": "https://x/clear.m3u8", "encrypted": false},
			}}})
		case strings.HasSuffix(url, "/l_all_enc"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{
				map[string]any{"url": "https://x/drm.mp3", "encrypted": true},
				map[string]any{"url": "https://x/drm.m3u8", "encrypted": true},
			}}})
		}
		return testutil.Reply{Status: 404}
	})

	for id, wantURL := range map[string]string{
		"enc_mp3_clear_mp3": "https://x/clear.mp3",
		"enc_mp3_clear_hls": "https://x/clear.m3u8",
		"enc_hls_clear_hls": "https://x/clear.m3u8",
	} {
		ep, res := c.episodeWithDownloadLink(Episode{ID: id, EpisodeID: "l_" + id}, "podcast")
		if res != mediaOK || ep.URL != wantURL {
			t.Errorf("%s: res=%v url=%q, want mediaOK %q", id, res, ep.URL, wantURL)
		}
	}
	if _, res := c.episodeWithDownloadLink(Episode{ID: "all_enc", EpisodeID: "l_all_enc"}, "podcast"); res != mediaGone {
		t.Errorf("all encrypted assets: got %v, want mediaGone", res)
	}
}

// Radio series (KindSeries) and seasons without squareImage fall back to the
// standard image array for artwork and use NRK's share link (or /serie/…)
// instead of a broken /podkast/ link.
func TestRadioSeriesArtworkAndLinks(t *testing.T) {
	c, _ := newClient(t, func(method, url string) testutil.Reply {
		switch {
		case strings.HasSuffix(url, "/radio/catalog/series/with-share"):
			return jsonReply(map[string]any{
				"seriesType": "standard", "type": "series",
				"_links": map[string]any{"share": map[string]any{"href": "https://radio.nrk.no/serie/custom-share"}},
				"series": map[string]any{
					"id":     "with-share",
					"titles": map[string]any{"title": "Radioteatret"},
					"image": []any{
						map[string]any{"url": "https://gfx.nrk.no/wide-300", "width": 300},
						map[string]any{"url": "https://gfx.nrk.no/wide-1920", "width": 1920},
					},
				},
			})
		case strings.HasSuffix(url, "/radio/catalog/series/no-share"):
			return jsonReply(map[string]any{
				"seriesType": "standard", "type": "series",
				"series": map[string]any{
					"id":     "no-share",
					"titles": map[string]any{"title": "Uten delelenke"},
					"image":  []any{map[string]any{"url": "https://gfx.nrk.no/fallback-wide", "width": 1280}},
				},
			})
		case strings.HasSuffix(url, "/radio/catalog/series/with-share/seasons/2026"):
			return jsonReply(map[string]any{
				"titles": map[string]any{"title": "2026"},
				"_links": map[string]any{"share": map[string]any{"href": "https://radio.nrk.no/serie/custom-share/sesong/2026"}},
				"image": []any{
					map[string]any{"url": "https://gfx.nrk.no/s-300", "width": 300},
					map[string]any{"url": "https://gfx.nrk.no/s-1920", "width": 1920},
				},
			})
		case strings.HasSuffix(url, "/radio/catalog/series/no-share/seasons/2026"):
			return jsonReply(map[string]any{
				"titles": map[string]any{"title": "2026"},
				"image":  []any{map[string]any{"url": "https://gfx.nrk.no/s-fallback", "width": 960}},
			})
		case strings.HasSuffix(url, "/radio/catalog/podcast/both-images"):
			return jsonReply(map[string]any{
				"seriesType": "standard", "type": "podcast",
				"_links": map[string]any{"share": map[string]any{"href": "https://radio.nrk.no/podkast/both-images"}},
				"series": map[string]any{
					"id":          "both-images",
					"titles":      map[string]any{"title": "Both"},
					"squareImage": []any{map[string]any{"url": "https://gfx.nrk.no/square-1000", "width": 1000}},
					"image":       []any{map[string]any{"url": "https://gfx.nrk.no/wide-1920", "width": 1920}},
				},
			})
		}
		return testutil.Reply{Status: 404}
	})

	s, outcome := c.GetSeries("with-share", FetchOptions{MetadataOnly: true})
	if outcome != Found || s.CatalogKind == nil || *s.CatalogKind != store.KindSeries ||
		s.ImageURL != "https://gfx.nrk.no/wide-1920" || s.Link != "https://radio.nrk.no/serie/custom-share" {
		t.Errorf("GetSeries(with-share): got %+v (%v)", s, outcome)
	}

	s, outcome = c.GetSeries("no-share", FetchOptions{MetadataOnly: true})
	if outcome != Found || s.ImageURL != "https://gfx.nrk.no/fallback-wide" || s.Link != "https://radio.nrk.no/serie/no-share" {
		t.Errorf("GetSeries(no-share): got %+v (%v)", s, outcome)
	}

	s, outcome = c.GetSeries("both-images", FetchOptions{MetadataOnly: true})
	if outcome != Found || s.ImageURL != "https://gfx.nrk.no/square-1000" || s.Link != "https://radio.nrk.no/podkast/both-images" {
		t.Errorf("GetSeries(both-images): got %+v (%v)", s, outcome)
	}

	season, outcome := c.GetSeason("with-share", "2026", FetchOptions{MetadataOnly: true})
	if outcome != Found || season.CatalogKind == nil || *season.CatalogKind != store.KindSeries ||
		season.ImageURL != "https://gfx.nrk.no/s-1920" || season.Link != "https://radio.nrk.no/serie/custom-share/sesong/2026" {
		t.Errorf("GetSeason(with-share/2026): got %+v (%v)", season, outcome)
	}

	season, outcome = c.GetSeason("no-share", "2026", FetchOptions{MetadataOnly: true})
	if outcome != Found || season.ImageURL != "https://gfx.nrk.no/s-fallback" ||
		season.Link != "https://radio.nrk.no/serie/no-share/sesong/2026" {
		t.Errorf("GetSeason(no-share/2026): got %+v (%v)", season, outcome)
	}

	res, outcome := c.Resolve(nrklink.Link{Kind: nrklink.Series, SeriesID: "with-share", SeasonID: "2026"})
	if outcome != Found || len(res.Shows) != 2 ||
		res.Shows[0].Link != "https://radio.nrk.no/serie/custom-share/sesong/2026" ||
		res.Shows[1].Link != "https://radio.nrk.no/serie/custom-share" {
		t.Errorf("Resolve(with-share/2026): got %+v (%v)", res, outcome)
	}
}

// seriesLink only accepts HTTPS share links on nrk.no or *.nrk.no; http://,
// untrusted hosts, userinfo URLs, and malformed values fall back to the
// canonical radio.nrk.no path for the catalog kind.
func TestSeriesLinkValidation(t *testing.T) {
	cases := []struct {
		name  string
		share *link
		kind  store.CatalogKind
		path  string
		want  string
	}{
		{"https radio.nrk.no", &link{Href: "https://radio.nrk.no/serie/custom"}, store.KindSeries, "id", "https://radio.nrk.no/serie/custom"},
		{"https nrk.no", &link{Href: "https://nrk.no/program/id"}, store.KindSeries, "id", "https://nrk.no/program/id"},
		{"https uppercase host", &link{Href: "https://RADIO.NRK.NO/serie/custom"}, store.KindSeries, "id", "https://RADIO.NRK.NO/serie/custom"},
		{"http scheme rejected", &link{Href: "http://radio.nrk.no/serie/custom"}, store.KindSeries, "id", "https://radio.nrk.no/serie/id"},
		{"untrusted host rejected", &link{Href: "https://evil.example/serie/custom"}, store.KindSeries, "id", "https://radio.nrk.no/serie/id"},
		{"suffix spoofing rejected", &link{Href: "https://evilnrk.no/serie/custom"}, store.KindPodcast, "pod", "https://radio.nrk.no/podkast/pod"},
		{"leading dot host rejected", &link{Href: "https://.nrk.no/serie/custom"}, store.KindSeries, "id", "https://radio.nrk.no/serie/id"},
		{"userinfo rejected", &link{Href: "https://nrk.no@evil.example/x"}, store.KindSeries, "id", "https://radio.nrk.no/serie/id"},
		{"userinfo on nrk host rejected", &link{Href: "https://user@radio.nrk.no/serie/custom"}, store.KindSeries, "id", "https://radio.nrk.no/serie/id"},
		{"javascript scheme rejected", &link{Href: "javascript:alert(1)"}, store.KindPodcast, "pod", "https://radio.nrk.no/podkast/pod"},
		{"nil share series fallback", nil, store.KindSeries, "id/sesong/2026", "https://radio.nrk.no/serie/id/sesong/2026"},
		{"nil share podcast fallback", nil, store.KindPodcast, "pod/sesong/s1", "https://radio.nrk.no/podkast/pod/sesong/s1"},
	}
	for _, tc := range cases {
		if got := seriesLink(tc.share, tc.kind, tc.path); got != tc.want {
			t.Errorf("%s: seriesLink(%+v, %q, %q) = %q, want %q", tc.name, tc.share, tc.kind, tc.path, got, tc.want)
		}
	}
}

func sequentialEpisodesHandler(seriesID string, total int, honorDesc, omitSort bool, failPage int) func(method, rawURL string) testutil.Reply {
	return func(method, rawURL string) testutil.Reply {
		switch {
		case method == "HEAD":
			return testutil.Reply{Status: 200, Headers: map[string]string{"content-length": "1024"}}
		case strings.Contains(rawURL, "/playback/manifest/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{
				map[string]any{"url": "https://podkast.nrk.no/ep.mp3"}}}})
		case strings.Contains(rawURL, "/radio/catalog/podcast/"+seriesID+"/episodes"):
			u, _ := url.Parse(rawURL)
			page, _ := strconv.Atoi(u.Query().Get("page"))
			if page < 1 {
				page = 1
			}
			if failPage > 0 && page == failPage {
				return testutil.Reply{Status: http.StatusServiceUnavailable}
			}
			sortParam := "asc"
			if honorDesc && strings.EqualFold(u.Query().Get("sort"), "desc") {
				sortParam = "desc"
			}
			start := (page - 1) * 50
			end := min(start+50, total)
			eps := make([]any, 0, max(0, end-start))
			if sortParam == "desc" {
				for i := total - start; i > total-end; i-- {
					eps = append(eps, nrkEpisode(fmt.Sprintf("ep%03d", i)))
				}
			} else {
				for i := start + 1; i <= end; i++ {
					eps = append(eps, nrkEpisode(fmt.Sprintf("ep%03d", i)))
				}
			}
			links := map[string]any{}
			if !omitSort {
				links["self"] = map[string]any{"href": fmt.Sprintf("/radio/catalog/podcast/%s/episodes?page=%d&pageSize=50&sort=%s", seriesID, page, sortParam)}
			}
			if end < total {
				nextHref := fmt.Sprintf("/radio/catalog/podcast/%s/episodes?page=%d&pageSize=50", seriesID, page+1)
				if !omitSort {
					nextHref += "&sort=" + sortParam
				}
				links["next"] = map[string]any{"href": nextHref}
			}
			return jsonReply(map[string]any{
				"seriesType": "sequential",
				"_links":     links,
				"_embedded":  map[string]any{"episodes": eps},
			})
		}
		return testutil.Reply{Status: 404}
	}
}

// Multi-page sequential podcasts default to sort=asc on NRK; GetNewEpisodes
// switches page 1 to sort=desc so it fetches only the newest page(s), stops at
// StopEpisodeIDs without walking the full archive, and skips manifests for
// discarded/known episodes.
func TestNewEpisodesSequentialSwitchesToDesc(t *testing.T) {
	cases := []struct {
		name      string
		stored    int
		published int
		omitSort  bool
		wantNew   []string
	}{
		{name: "60 stored + 1 new", stored: 60, published: 61, wantNew: []string{"ep061"}},
		{name: "550 stored + 2 new (stops on page 1)", stored: 550, published: 552, wantNew: []string{"ep552", "ep551"}},
		{name: "seriesType sequential without sort param", stored: 60, published: 61, omitSort: true, wantNew: []string{"ep061"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := newClient(t, sequentialEpisodesHandler("seq", tc.published, true, tc.omitSort, 0))
			skip := map[string]bool{}
			stop := map[string]bool{}
			for i := 1; i <= tc.stored; i++ {
				id := fmt.Sprintf("ep%03d", i)
				skip[id] = true
				// mimic updateFetch: newest 50 stored episodes form the stop boundary
				if i > tc.stored-50 {
					stop[id] = true
				}
			}

			res := c.GetNewEpisodes("seq", store.KindPodcast, FetchOptions{
				SkipEpisodeIDs: skip,
				StopEpisodeIDs: stop,
			})
			if res == nil || !res.SawAllPages || res.ResumeHref != nil {
				t.Fatalf("unexpected result: %+v", res)
			}
			var gotIDs []string
			for _, e := range res.Episodes {
				gotIDs = append(gotIDs, e.ID)
			}
			if fmt.Sprint(gotIDs) != fmt.Sprint(tc.wantNew) {
				t.Errorf("new episodes = %v, want %v", gotIDs, tc.wantNew)
			}
			// 1 initial page-1 probe + 1 sort=desc page 1 (never walks page 2+)
			if got := fake.Count("/radio/catalog/podcast/seq/episodes"); got != 2 {
				t.Errorf("listing requests = %d, want 2 (%v)", got, fake.Requests)
			}
			if got := fake.Count("sort=desc"); got != 1 {
				t.Errorf("sort=desc requests = %d, want 1", got)
			}
			if got := fake.Count("page=2"); got != 0 {
				t.Errorf("page=2 requests = %d, want 0", got)
			}
			if got := fake.Count("/playback/manifest/"); got != len(tc.wantNew) {
				t.Errorf("manifest requests = %d, want %d (known episodes must be skipped)", got, len(tc.wantNew))
			}
		})
	}

	// If page 2 of the sort=desc walk fails transiently, ResumeHref must point
	// to the sort=desc page 1 cursor rather than the original default URL.
	t.Run("sort=desc checkpoint tracks desc cursor on page 2 failure", func(t *testing.T) {
		c, fake := newClient(t, sequentialEpisodesHandler("seq", 115, true, false, 2))
		skip := map[string]bool{}
		stop := map[string]bool{}
		for i := 1; i <= 60; i++ {
			id := fmt.Sprintf("ep%03d", i)
			skip[id] = true
			if i > 10 {
				stop[id] = true
			}
		}
		res := c.GetNewEpisodes("seq", store.KindPodcast, FetchOptions{
			SkipEpisodeIDs: skip,
			StopEpisodeIDs: stop,
		})
		wantResume := "/radio/catalog/podcast/seq/episodes?page=1&pageSize=50&sort=desc"
		if res == nil || res.SawAllPages || res.ResumeHref == nil || *res.ResumeHref != wantResume {
			t.Fatalf("unexpected result: %+v (want ResumeHref %q)", res, wantResume)
		}
		if len(res.Episodes) != 50 {
			t.Errorf("page 1 episodes = %d, want 50", len(res.Episodes))
		}
		if got := fake.Count("/radio/catalog/podcast/seq/episodes"); got != 3 {
			t.Errorf("listing requests = %d, want 3 (probe + desc p1 + failed desc p2)", got)
		}
	})
}

// Defensive fallback: if the server ignores sort=desc and keeps returning
// sort=asc, GetNewEpisodes disables StopEpisodeIDs early-stopping and walks
// forward once without looping, still discovering new episodes on later pages.
func TestNewEpisodesSequentialFallbackWhenSortDescIgnored(t *testing.T) {
	c, fake := newClient(t, sequentialEpisodesHandler("seq", 122, false, false, 0))
	skip := map[string]bool{}
	stop := map[string]bool{}
	for i := 1; i <= 120; i++ {
		id := fmt.Sprintf("ep%03d", i)
		skip[id] = true
		if i > 70 {
			stop[id] = true
		}
	}

	res := c.GetNewEpisodes("seq", store.KindPodcast, FetchOptions{
		SkipEpisodeIDs: skip,
		StopEpisodeIDs: stop,
	})
	if res == nil || !res.SawAllPages || res.ResumeHref != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	var gotIDs []string
	for _, e := range res.Episodes {
		gotIDs = append(gotIDs, e.ID)
	}
	if fmt.Sprint(gotIDs) != "[ep121 ep122]" {
		t.Errorf("new episodes = %v, want [ep121 ep122]", gotIDs)
	}
	// initial page 1 + single sort=desc attempt + page 2 + page 3
	if got := fake.Count("/radio/catalog/podcast/seq/episodes"); got != 4 {
		t.Errorf("listing requests = %d, want 4 (%v)", got, fake.Requests)
	}
	if got := fake.Count("sort=desc"); got != 1 {
		t.Errorf("sort=desc requests = %d, want 1 (must only retry once)", got)
	}
	if got := fake.Count("/playback/manifest/"); got != 2 {
		t.Errorf("manifest requests = %d, want 2", got)
	}
}

// Single-page sequential shows (doemt-style, no next link) must NOT make a
// second sort=desc request.
func TestNewEpisodesSequentialSinglePageNoExtraRequest(t *testing.T) {
	c, fake := newClient(t, sequentialEpisodesHandler("doemt", 8, true, false, 0))
	skip := map[string]bool{}
	for i := 1; i <= 7; i++ {
		skip[fmt.Sprintf("ep%03d", i)] = true
	}

	res := c.GetNewEpisodes("doemt", store.KindPodcast, FetchOptions{
		SkipEpisodeIDs: skip,
		StopEpisodeIDs: skip,
	})
	if res == nil || !res.SawAllPages || res.ResumeHref != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(res.Episodes) != 1 || res.Episodes[0].ID != "ep008" {
		t.Fatalf("episodes = %+v, want [ep008]", res.Episodes)
	}
	if got := fake.Count("/radio/catalog/podcast/doemt/episodes"); got != 1 {
		t.Errorf("listing requests = %d, want 1 (%v)", got, fake.Requests)
	}
	if got := fake.Count("sort=desc"); got != 0 {
		t.Errorf("sort=desc requests = %d, want 0 for single-page show", got)
	}
	if got := fake.Count("/playback/manifest/"); got != 1 {
		t.Errorf("manifest requests = %d, want 1", got)
	}
}

// Standard (sort=desc) listings still stop early as soon as a page hits
// StopEpisodeIDs, without fetching subsequent archive pages.
func TestNewEpisodesStandardStopsEarly(t *testing.T) {
	c, fake := newClient(t, func(method, rawURL string) testutil.Reply {
		switch {
		case method == "HEAD":
			return testutil.Reply{Status: 200}
		case strings.Contains(rawURL, "/playback/manifest/"):
			return jsonReply(map[string]any{"playable": map[string]any{"assets": []any{
				map[string]any{"url": "https://podkast.nrk.no/ep.mp3"}}}})
		case strings.Contains(rawURL, "/episodes?page=1"):
			return jsonReply(map[string]any{
				"seriesType": "standard",
				"_links": map[string]any{
					"self": map[string]any{"href": "/radio/catalog/podcast/std/episodes?page=1&pageSize=50&sort=desc"},
					"next": map[string]any{"href": "/radio/catalog/podcast/std/episodes?page=2&pageSize=50&sort=desc"},
				},
				"_embedded": map[string]any{"episodes": []any{nrkEpisode("newest"), nrkEpisode("known")}},
			})
		case strings.Contains(rawURL, "/episodes?page=2"):
			t.Error("standard sort=desc listing must not fetch page 2 after seeing a known episode")
			return testutil.Reply{Status: 500}
		}
		return testutil.Reply{Status: 404}
	})

	res := c.GetNewEpisodes("std", store.KindPodcast, FetchOptions{
		SkipEpisodeIDs: map[string]bool{"known": true},
		StopEpisodeIDs: map[string]bool{"known": true},
	})
	if res == nil || !res.SawAllPages || len(res.Episodes) != 1 || res.Episodes[0].ID != "newest" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if fake.Count("/episodes?page=") != 1 {
		t.Errorf("listing requests = %d, want 1", fake.Count("/episodes?page="))
	}
}
