package feed_test

import (
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/clock"
	"github.com/matsbst/kringkasting/internal/feed"
	"github.com/matsbst/kringkasting/internal/nrk"
	"github.com/matsbst/kringkasting/internal/retry"
	"github.com/matsbst/kringkasting/internal/stats"
	"github.com/matsbst/kringkasting/internal/store"
	"github.com/matsbst/kringkasting/internal/testutil"
)

func marshalChaptersJSON(t *testing.T, chapters []feed.Chapter) string {
	t.Helper()
	encoded, err := store.MarshalJSON(struct {
		Version  string         `json:"version"`
		Chapters []feed.Chapter `json:"chapters"`
	}{Version: "1.2.0", Chapters: chapters})
	if err != nil {
		t.Fatalf("marshal chapters: %v", err)
	}
	return encoded
}

func TestChaptersEmptyAndOmittedIndexPoints(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{name: "omitted", body: map[string]any{}},
		{name: "null", body: map[string]any{"indexPoints": nil}},
		{name: "empty", body: map[string]any{"indexPoints": []any{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := testutil.OpenStore(t)
			fake := &testutil.FakeNRK{Handle: func(string, string) testutil.Reply {
				return reply(tc.body)
			}}
			r := retry.New(s)
			chapters := feed.NewChapters(s, nrk.New(fake, r, stats.New()), r)

			got := chapters.Get("serie", "l_ep")
			if got.Status != 200 {
				t.Fatalf("status = %d, want 200", got.Status)
			}
			if got.Chapters == nil {
				t.Fatal("Chapters must be non-nil empty slice")
			}
			want := `{"version":"1.2.0","chapters":[]}`
			if encoded := marshalChaptersJSON(t, got.Chapters); encoded != want {
				t.Errorf("JSON = %s, want %s", encoded, want)
			}
		})
	}
}

func TestChaptersPartialAndNullFields(t *testing.T) {
	s, _ := testutil.OpenStore(t)
	fake := &testutil.FakeNRK{Handle: func(string, string) testutil.Reply {
		return reply(map[string]any{
			"indexPoints": []any{
				map[string]any{"title": "Start", "startPoint": "PT0S"},
				map[string]any{"title": "Missing startPoint"},
				map[string]any{"title": "Empty startPoint", "startPoint": ""},
				map[string]any{"title": "Null startPoint", "startPoint": nil},
				map[string]any{"title": "Invalid startPoint", "startPoint": "not-iso"},
				map[string]any{"title": nil, "startPoint": "PT10S"},
				map[string]any{"title": "", "startPoint": "PT20S"},
				map[string]any{"startPoint": "PT30S"},
				map[string]any{"title": "Main", "startPoint": "PT4M9S"},
			},
		})
	}}
	r := retry.New(s)
	chapters := feed.NewChapters(s, nrk.New(fake, r, stats.New()), r)

	got := chapters.Get("serie", "l_ep")
	if got.Status != 200 {
		t.Fatalf("status = %d, want 200", got.Status)
	}
	want := `{"version":"1.2.0","chapters":[{"title":"Start","startTime":0},{"startTime":10},{"startTime":20},{"startTime":30},{"title":"Main","startTime":249}]}`
	if encoded := marshalChaptersJSON(t, got.Chapters); encoded != want {
		t.Errorf("JSON =\n got: %s\nwant: %s", encoded, want)
	}
}

func TestChaptersPreCachedLegacyRowsAreNormalized(t *testing.T) {
	defer clock.Unpin()
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	clock.Pin(now)

	t.Run("fresh cache with null chapters", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		s.WriteState("chapters:serie:l_ep", map[string]any{
			"status":    200,
			"chapters":  nil,
			"expiresAt": now.Add(time.Hour).UnixMilli(),
		})
		fake := &testutil.FakeNRK{Handle: func(string, string) testutil.Reply {
			t.Fatal("fresh cache should not hit NRK")
			return testutil.Reply{Status: 500}
		}}
		r := retry.New(s)
		chapters := feed.NewChapters(s, nrk.New(fake, r, stats.New()), r)

		got := chapters.Get("serie", "l_ep")
		if got.Status != 200 || got.Chapters == nil {
			t.Fatalf("got %+v, want status 200 with non-nil chapters", got)
		}
		want := `{"version":"1.2.0","chapters":[]}`
		if encoded := marshalChaptersJSON(t, got.Chapters); encoded != want {
			t.Errorf("JSON = %s, want %s", encoded, want)
		}
	})

	t.Run("fresh cache with null title and missing startTime", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		s.WriteState("chapters:serie:l_ep", map[string]any{
			"status": 200,
			"chapters": []any{
				map[string]any{"title": "Missing start"},
				map[string]any{"title": nil, "startTime": 10},
				map[string]any{"title": "Zero", "startTime": 0},
				map[string]any{"title": "Valid", "startTime": 42},
			},
			"expiresAt": now.Add(time.Hour).UnixMilli(),
		})
		fake := &testutil.FakeNRK{Handle: func(string, string) testutil.Reply {
			t.Fatal("fresh cache should not hit NRK")
			return testutil.Reply{Status: 500}
		}}
		r := retry.New(s)
		chapters := feed.NewChapters(s, nrk.New(fake, r, stats.New()), r)

		got := chapters.Get("serie", "l_ep")
		want := `{"version":"1.2.0","chapters":[{"startTime":10},{"title":"Zero","startTime":0},{"title":"Valid","startTime":42}]}`
		if encoded := marshalChaptersJSON(t, got.Chapters); encoded != want {
			t.Errorf("JSON =\n got: %s\nwant: %s", encoded, want)
		}
	})

	t.Run("stale cache fallback on NRK outage and retry defer", func(t *testing.T) {
		s, _ := testutil.OpenStore(t)
		s.WriteState("chapters:serie:l_ep", map[string]any{
			"status":    200,
			"chapters":  nil,
			"expiresAt": now.Add(-time.Hour).UnixMilli(),
		})
		fake := &testutil.FakeNRK{Handle: func(string, string) testutil.Reply {
			return testutil.Reply{Status: 503}
		}}
		r := retry.New(s)
		chapters := feed.NewChapters(s, nrk.New(fake, r, stats.New()), r)

		// First call hits NRK (503), falls back to stale cache, and defers retries.
		first := chapters.Get("serie", "l_ep")
		// Second call hits !retry.Can(key) and returns stale cache directly.
		second := chapters.Get("serie", "l_ep")

		want := `{"version":"1.2.0","chapters":[]}`
		for i, got := range []feed.ChaptersResult{first, second} {
			if got.Status != 200 || got.Chapters == nil {
				t.Fatalf("call %d: got %+v, want status 200 with non-nil chapters", i+1, got)
			}
			if encoded := marshalChaptersJSON(t, got.Chapters); encoded != want {
				t.Errorf("call %d: JSON = %s, want %s", i+1, encoded, want)
			}
		}
	})
}
