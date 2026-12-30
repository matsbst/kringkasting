package store_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/clock"
	"github.com/matsbst/kringkasting/internal/store"
	"github.com/matsbst/kringkasting/internal/testutil"
)

func ptr[T any](v T) *T { return &v }

func episode(id string, date time.Time) store.Episode {
	return store.Episode{ID: id, Title: "Episode " + id, Subtitle: ptr("Om " + id), URL: "https://podkast.nrk.no/" + id + ".mp3",
		ShareLink: "https://radio.nrk.no/podkast/test/l_" + id, Date: date, DurationInSeconds: 60}
}

func series(id string, episodes ...store.Episode) *store.Series {
	kind := store.KindPodcast
	return &store.Series{ID: id, Title: "Serie " + id, Link: "https://radio.nrk.no/podkast/" + id,
		ImageURL: "https://gfx.nrk.no/x", LastFetchedAt: clock.Now(), CatalogKind: &kind, Episodes: episodes}
}

var day = 24 * time.Hour

func TestSeriesRoundTripNewestFirst(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	now := time.Now().Truncate(time.Millisecond).UTC()
	in := series("rt", episode("old", now.Add(-2*day)), episode("new", now), episode("mid", now.Add(-day)))
	if !s.WriteSeries(in) {
		t.Fatal("write failed")
	}
	got, err := s.ReadSeries("rt")
	if err != nil || got == nil {
		t.Fatalf("read: %v %v", got, err)
	}
	if got.Title != in.Title || *got.CatalogKind != store.KindPodcast || got.MetadataRefreshedAt == nil {
		t.Errorf("metadata not round-tripped: %+v", got)
	}
	var ids []string
	for _, e := range got.Episodes {
		ids = append(ids, e.ID)
	}
	if fmt.Sprint(ids) != "[new mid old]" {
		t.Errorf("order %v, want newest first", ids)
	}
	if !got.Episodes[0].Date.Equal(now) || *got.Episodes[0].Subtitle != "Om new" {
		t.Errorf("episode fields: %+v", got.Episodes[0])
	}
	if missing, _ := s.ReadSeries("finnes-ikke"); missing != nil {
		t.Error("unknown series should read as nil")
	}
}

// Writing a series again keeps episodes missing from the update: that is
// how the archive accumulates beyond NRK's page size. Known byte sizes
// survive an update without them.
func TestArchiveAccumulatesAndKeepsBytes(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	now := time.Now()
	first := episode("a", now)
	first.Bytes = ptr(int64(1234))
	s.WriteSeries(series("acc", first))
	s.WriteSeries(series("acc", episode("a", now), episode("b", now.Add(time.Hour))))
	got, _ := s.ReadSeries("acc")
	if len(got.Episodes) != 2 {
		t.Fatalf("%d episodes, want 2", len(got.Episodes))
	}
	for _, e := range got.Episodes {
		if e.ID == "a" && (e.Bytes == nil || *e.Bytes != 1234) {
			t.Errorf("byte size lost: %v", e.Bytes)
		}
	}
}

func TestWriteSeriesRenewsLastFetched(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	stale := series("renew")
	stale.LastFetchedAt = time.Now().Add(-10 * day)
	s.WriteSeries(stale)
	fresh := series("renew")
	s.WriteSeries(fresh)
	got, _ := s.ReadSeries("renew")
	if time.Since(got.LastFetchedAt) > time.Minute {
		t.Errorf("lastFetchedAt not renewed: %v", got.LastFetchedAt)
	}
}

func TestBacklogStateAndEpisodeIDs(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	s.WriteSeries(series("bl"))
	s.SetBacklogState("bl", ptr("/radio/catalog/podcast/bl/episodes?page=2"), false)
	got, _ := s.ReadSeries("bl")
	if got.BacklogComplete || got.BacklogCursor == nil || *got.BacklogCursor != "/radio/catalog/podcast/bl/episodes?page=2" {
		t.Errorf("cursor not saved: %+v", got)
	}
	s.SetBacklogState("bl", nil, true)
	got, _ = s.ReadSeries("bl")
	if !got.BacklogComplete || got.BacklogCursor != nil {
		t.Errorf("completion not saved: %+v", got)
	}
	s.AddEpisodes("bl", []store.Episode{episode("x", time.Now()), episode("y", time.Now())})
	ids, _ := s.ReadEpisodeIDs("bl")
	if !ids["x"] || !ids["y"] || len(ids) != 2 {
		t.Errorf("ids %v", ids)
	}
}

func TestDataVersionBumpsOnContentWritesOnly(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	v0 := s.DataVersion("dv")
	s.WriteSeries(series("dv"))
	v1 := s.DataVersion("dv")
	s.SetBacklogState("dv", nil, true)
	s.TouchLastFetched("dv")
	if s.DataVersion("dv") != v1 || v1 == v0 {
		t.Errorf("versions %d → %d → %d", v0, v1, s.DataVersion("dv"))
	}
	s.AddEpisodes("dv", []store.Episode{episode("z", time.Now())})
	if s.DataVersion("dv") == v1 {
		t.Error("adding episodes must bump the version")
	}
	// versions start at 1: 0 marks a series that wasn't read from the store
	if v0 == 0 {
		t.Error("an unwritten feed must not have version 0")
	}
	read, _ := s.ReadSeries("dv")
	if read.Version != s.DataVersion("dv") {
		t.Errorf("ReadSeries saw version %d, current is %d", read.Version, s.DataVersion("dv"))
	}
}

// Failed episodes back off 1, 2, 4 … days, capped at 30, and are blocked
// until their window passes.
func TestFailedEpisodeBackoff(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	defer clock.Unpin()
	start := time.Now()
	for attempt, wantDays := range []int{1, 2, 4, 8, 16, 30, 30} {
		clock.Pin(start)
		s.RecordEpisodeFailure("fe", "ep")
		failed, _ := s.ListFailedEpisodes(10)
		if len(failed) != 1 || failed[0].Attempts != attempt+1 {
			t.Fatalf("attempt %d: %+v", attempt+1, failed)
		}
		if got := failed[0].NextRetryAt.Sub(start).Round(time.Hour); got != time.Duration(wantDays)*day {
			t.Errorf("attempt %d: backoff %v, want %d days", attempt+1, got, wantDays)
		}
	}
	clock.Pin(start)
	if blocked, _ := s.ReadBlockedEpisodeIDs("fe"); !blocked["ep"] {
		t.Error("episode should be blocked inside its window")
	}
	clock.Pin(start.Add(31 * day))
	if blocked, _ := s.ReadBlockedEpisodeIDs("fe"); blocked["ep"] {
		t.Error("episode should be retried after its window")
	}
}

func TestStreamOnlySeries(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	hls := func(id string) store.Episode {
		e := episode(id, time.Now())
		e.URL = "https://nrk-od.akamaized.net/" + id + "/master.m3u8"
		return e
	}
	s.WriteSeries(series("hls", hls("a"), hls("b")))
	s.WriteSeries(series("mixed", hls("c"), episode("d", time.Now())))
	s.WriteSeries(series("mp3", episode("e", time.Now())))
	got := s.StreamOnlySeriesIDs([]string{"hls", "mixed", "mp3", "unknown"})
	if !got["hls"] || got["mixed"] || got["mp3"] || got["unknown"] || len(got) != 1 {
		t.Errorf("stream-only %v", got)
	}
}

// Feeds link chapters by NRK's hash id; the chapters endpoint needs NRK's
// episodeId, which every stored share link ends with (season episodes are
// stored under the season feed id).
func TestReadNrkEpisodeID(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	s.WriteSeries(series("show", episode("hash1", time.Now())))
	s.WriteSeries(series("show/sesong/s1", episode("hash2", time.Now())))
	s.WriteSeries(series("showx", episode("hash3", time.Now())))
	s.WriteSeries(series("showx/sesong/s1", episode("hash4", time.Now())))
	s.WriteSeries(series("show/sesongx", episode("hash5", time.Now())))
	for id, want := range map[string]string{"hash1": "l_hash1", "hash2": "l_hash2", "hash3": "", "hash4": "", "hash5": "", "nope": ""} {
		if got := s.ReadNrkEpisodeID("show", id); got != want {
			t.Errorf("ReadNrkEpisodeID(show, %s) = %q, want %q", id, got, want)
		}
	}
	// "_" is an ordinary character in a series id, not a wildcard
	s.WriteSeries(series("a_b/sesong/s1", episode("hash6", time.Now())))
	if got := s.ReadNrkEpisodeID("axb", "hash6"); got != "" {
		t.Errorf("ReadNrkEpisodeID(axb, hash6) = %q, want no match", got)
	}
}

// Durable state survives reopening the database (a process restart).
func TestStateSurvivesReopen(t *testing.T) {
	s, path := testutil.OpenStore(t)
	s.WriteState("retry:x", map[string]int64{"attempts": 2, "nextRetryAt": 99})
	s.Close()
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var got map[string]int64
	if !reopened.ReadState("retry:x", &got) || got["attempts"] != 2 || got["nextRetryAt"] != 99 {
		t.Errorf("state after reopen: %v", got)
	}
}

func TestDeleteExpiredState(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	now := clock.NowMs()
	type result struct {
		Status  int   `json:"status"`
		Expires int64 `json:"expiresAt"`
	}
	s.WriteState("chapters:a:expired404", result{404, now - 1})
	s.WriteState("chapters:a:fresh404", result{404, now + 60_000})
	s.WriteState("chapters:a:expired200", result{200, now - 1})
	s.WriteState("chaptersX:expired404", result{404, now - 1})
	if deleted := s.DeleteExpiredState("chapters:", 404); deleted != 1 {
		t.Errorf("deleted %d rows, want 1", deleted)
	}
	if s.HasState("chapters:a:expired404") {
		t.Error("expired 404 must be deleted")
	}
	for _, kept := range []string{"chapters:a:fresh404", "chapters:a:expired200", "chaptersX:expired404"} {
		if !s.HasState(kept) {
			t.Errorf("%s must be kept", kept)
		}
	}
}

// Clips waiting out a retry deadline don't take the video round's places.
func TestVideosDueSkipsWaitingClips(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	now := time.Now()
	s.WriteSeries(series("v", episode("new", now), episode("old", now.Add(-day))))
	s.SetClipIDs("v", map[string]string{"new": "clip-new", "old": "clip-old"})
	s.WriteState("retry:video:clip-new", map[string]int64{"attempts": 1, "nextRetryAt": now.Add(time.Hour).UnixMilli()})
	s.WriteState("retry:video:clip-old", map[string]int64{"attempts": 1, "nextRetryAt": now.Add(-time.Hour).UnixMilli()})
	due, err := s.VideosDue("v", 1)
	if err != nil || len(due) != 1 || due[0].EpisodeID != "old" {
		t.Errorf("due %+v, %v; want only the episode whose clip isn't waiting", due, err)
	}
}

// Deleting a feed takes its cached chapters and backfill state along, and
// a crawl racing the delete can't leave episodes behind without a series.
func TestDeleteSeriesLeavesNothingBehind(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	s.WriteSeries(series("show", episode("a", time.Now())))
	s.WriteState("chapters:show:l_a", map[string]int{"status": 200})
	s.WriteState("retry:chapters:show:l_a", map[string]int{"attempts": 1})
	s.WriteState("chapters:showx:l_a", map[string]int{"status": 200})
	s.WriteState("video-backfill:show", map[string]any{"cursor": "/p2", "done": false})
	s.WriteState("retry:video-backfill:show", map[string]int{"attempts": 1})
	s.WriteState("video-backfill:showx", map[string]any{"cursor": "/p2", "done": false})
	s.WriteState("retry:video-backfill:showx", map[string]int{"attempts": 1})
	s.DeleteSeriesByID("show")
	for _, gone := range []string{
		"chapters:show:l_a", "retry:chapters:show:l_a",
		"video-backfill:show", "retry:video-backfill:show",
	} {
		if s.HasState(gone) {
			t.Errorf("%s must be deleted with the feed", gone)
		}
	}
	for _, kept := range []string{
		"chapters:showx:l_a", "video-backfill:showx", "retry:video-backfill:showx",
	} {
		if !s.HasState(kept) {
			t.Errorf("another feed's state %s was deleted", kept)
		}
	}
	if s.AddEpisodes("show", []store.Episode{episode("late", time.Now())}) {
		t.Error("episodes added to a deleted series")
	}
	if ids, _ := s.ReadEpisodeIDs("show"); len(ids) != 0 {
		t.Errorf("orphan episodes: %v", ids)
	}
}

// Changing an episode's clip_id resets video_next_check_at so the video
// worker re-resolves the new clip promptly, while unchanged or absent
// clip_ids leave the schedule alone.
func TestClipIDChangeResetsVideoNextCheckAt(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	now := time.Now()
	ep := episode("e1", now)
	ep.ClipID = ptr("clip-1")
	s.WriteSeries(series("v", ep))

	future := now.Add(30 * day)
	s.SetVideo("v", "e1", ptr("https://x/old.m3u8"), future)
	if due, err := s.VideosDue("v", 10); err != nil || len(due) != 0 {
		t.Fatalf("after SetVideo: due=%+v err=%v, want none", due, err)
	}

	// SetClipIDs with the same clip_id keeps the future check time
	s.SetClipIDs("v", map[string]string{"e1": "clip-1"})
	if due, err := s.VideosDue("v", 10); err != nil || len(due) != 0 {
		t.Fatalf("unchanged SetClipIDs: due=%+v err=%v, want none", due, err)
	}

	// SetClipIDs with a new clip_id clears video_next_check_at so it is due now
	s.SetClipIDs("v", map[string]string{"e1": "clip-2"})
	due, err := s.VideosDue("v", 10)
	if err != nil || len(due) != 1 || due[0].ClipID != "clip-2" {
		t.Fatalf("changed SetClipIDs: due=%+v err=%v, want e1 with clip-2", due, err)
	}
	if due[0].VideoURL == nil || *due[0].VideoURL != "https://x/old.m3u8" {
		t.Errorf("existing video_url should remain until re-resolved: %v", due[0].VideoURL)
	}

	// re-schedule in the future, then test upsert path (insertEpisodes)
	s.SetVideo("v", "e1", ptr("https://x/v2.m3u8"), future)
	// nil clip_id in upsert keeps existing clip_id and future check
	s.AddEpisodes("v", []store.Episode{episode("e1", now)})
	if due, err := s.VideosDue("v", 10); err != nil || len(due) != 0 {
		t.Fatalf("upsert with nil clip_id: due=%+v err=%v, want none", due, err)
	}
	// unchanged clip_id in upsert keeps future check
	epSame := episode("e1", now)
	epSame.ClipID = ptr("clip-2")
	s.AddEpisodes("v", []store.Episode{epSame})
	if due, err := s.VideosDue("v", 10); err != nil || len(due) != 0 {
		t.Fatalf("upsert with unchanged clip_id: due=%+v err=%v, want none", due, err)
	}
	// changed clip_id in upsert clears video_next_check_at
	epNew := episode("e1", now)
	epNew.ClipID = ptr("clip-3")
	s.AddEpisodes("v", []store.Episode{epNew})
	due, err = s.VideosDue("v", 10)
	if err != nil || len(due) != 1 || due[0].ClipID != "clip-3" {
		t.Fatalf("upsert with changed clip_id: due=%+v err=%v, want e1 with clip-3", due, err)
	}
}
