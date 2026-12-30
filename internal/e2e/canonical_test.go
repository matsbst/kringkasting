package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matsbst/kringkasting/internal/testutil"
)

// TestLinkCanonicalFeedIDs verifies that mixed-case feed and season URLs
// redirect permanently to canonical lowercase URLs without triggering
// uncached NRK fetch storms or creating duplicate SQLite series rows, while
// chapters and QR codes canonicalize feed/series slugs and keep episode IDs
// case-sensitive.
func TestLinkCanonicalFeedIDs(t *testing.T) {
	reply := func(v any) testutil.Reply {
		b, _ := json.Marshal(v)
		return testutil.Reply{Status: 200, Body: string(b)}
	}
	ep := func(id, epID string) map[string]any {
		return map[string]any{
			"id": id, "episodeId": epID,
			"titles": map[string]any{"title": "T " + id},
			"date":   "2026-10-01T06:00:00Z", "durationInSeconds": 60,
			"_links": map[string]any{"share": map[string]any{"href": "https://radio.nrk.no/podkast/musikkhistorier/" + epID}},
		}
	}
	fake := &testutil.FakeNRK{Handle: func(method, rawURL string) testutil.Reply {
		path := strings.TrimPrefix(rawURL, "https://psapi.nrk.no")
		switch {
		case strings.Contains(rawURL, "/playback/manifest/"):
			return reply(map[string]any{"playable": map[string]any{"assets": []any{map[string]any{"url": "https://x/e.m3u8"}}}})
		case path == "/radio/catalog/podcast/musikkhistorier":
			return reply(map[string]any{"seriesType": "standard", "type": "podcast",
				"series": map[string]any{"id": "musikkhistorier", "titles": map[string]any{"title": "Musikkhistorier"}}})
		case path == "/radio/catalog/podcast/musikkhistorier/episodes" ||
			strings.HasPrefix(path, "/radio/catalog/podcast/musikkhistorier/episodes?page=1"):
			return reply(map[string]any{"_embedded": map[string]any{"episodes": []any{ep("e1", "DMPO39000514")}}})
		case path == "/radio/catalog/podcast/musikkhistorier/seasons/miles-davis--bak-mytene":
			return reply(map[string]any{
				"name":   "miles-davis--bak-mytene",
				"titles": map[string]any{"title": "Miles Davis – bak mytene"},
				"_links": map[string]any{"podcast": map[string]any{"name": "musikkhistorier"}},
				"_embedded": map[string]any{"episodes": map[string]any{
					"_embedded": map[string]any{"episodes": []any{ep("m1", "DMPO39000514")}}}},
			})
		case strings.HasPrefix(path, "/radio/catalog/podcast/musikkhistorier/seasons/miles-davis--bak-mytene/episodes?page=1"):
			return reply(map[string]any{"_embedded": map[string]any{"episodes": []any{ep("m1", "DMPO39000514")}}})
		case path == "/radio/catalog/podcast/musikkhistorier/episodes/DMPO39000514":
			return reply(map[string]any{"indexPoints": []any{map[string]any{"title": "Intro", "startPoint": "PT10S"}}})
		}
		return testutil.Reply{Status: 404}
	}}

	a, cancel := startWith(t, filepath.Join(t.TempDir(), "db.sqlite3"), fake, time.Millisecond)
	defer closeApp(t, a, cancel)

	doReq := func(method, path string) (*http.Response, string) {
		req := httptest.NewRequest(method, path, nil)
		req.RequestURI = path
		req.RemoteAddr = "192.0.2.50:1234"
		rec := httptest.NewRecorder()
		a.Handler.ServeHTTP(rec, req)
		return rec.Result(), rec.Body.String()
	}

	// 1. Mixed-case feed and season URLs return 301 without touching NRK or SQLite.
	for _, tc := range []struct {
		method, path, wantLoc string
	}{
		{http.MethodGet, "/api/feeds/Musikkhistorier", "/api/feeds/musikkhistorier"},
		{http.MethodHead, "/api/feeds/Musikkhistorier", "/api/feeds/musikkhistorier"},
		{http.MethodGet, "/api/feeds/Musikkhistorier/sesong/Miles-Davis--Bak-Mytene", "/api/feeds/musikkhistorier/sesong/miles-davis--bak-mytene"},
		{http.MethodGet, "/api/feeds/musikkhistorier/sesong/Miles-Davis--Bak-Mytene", "/api/feeds/musikkhistorier/sesong/miles-davis--bak-mytene"},
	} {
		resp, _ := doReq(tc.method, tc.path)
		if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != tc.wantLoc {
			t.Errorf("%s %s: status %d Location=%q, want 301 %q", tc.method, tc.path, resp.StatusCode, resp.Header.Get("Location"), tc.wantLoc)
		}
		if !strings.Contains(resp.Header.Get("Cache-Control"), "max-age=86400") {
			t.Errorf("%s %s: Cache-Control=%q", tc.method, tc.path, resp.Header.Get("Cache-Control"))
		}
	}
	if len(fake.Requests) != 0 {
		t.Fatalf("mixed-case redirects must not reach NRK: %v", fake.Requests)
	}

	// 2. Invalid mixed-case ids still return 400 Bad Request, never 301.
	if resp, _ := doReq(http.MethodGet, "/api/feeds/..%2FBad"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid mixed-case id: status %d, want 400", resp.StatusCode)
	}

	// 3. Follow redirects for canonical + mixed-case series and season feeds;
	// repeated polls hit the cache with zero extra NRK requests and produce
	// only one canonical SQLite row per feed.
	follow := func(path string) (*http.Response, string) {
		resp, body := doReq(http.MethodGet, path)
		if resp.StatusCode == http.StatusMovedPermanently {
			resp, body = doReq(http.MethodGet, resp.Header.Get("Location"))
		}
		return resp, body
	}

	resp, xml := follow("/api/feeds/Musikkhistorier")
	if resp.StatusCode != http.StatusOK || !strings.Contains(xml, `/api/feeds/musikkhistorier" rel="self"`) {
		t.Fatalf("followed series feed: status %d", resp.StatusCode)
	}
	resp, xml = follow("/api/feeds/Musikkhistorier/sesong/Miles-Davis--Bak-Mytene")
	if resp.StatusCode != http.StatusOK || !strings.Contains(xml, `/api/feeds/musikkhistorier/sesong/miles-davis--bak-mytene" rel="self"`) {
		t.Fatalf("followed season feed: status %d", resp.StatusCode)
	}
	wait, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	if err := a.Crawler.WaitIdle(wait); err != nil {
		t.Fatal(err)
	}

	afterWarm := len(fake.Requests)
	for _, p := range []string{
		"/api/feeds/Musikkhistorier",
		"/api/feeds/MUSIKKHISTORIER",
		"/api/feeds/musikkhistorier",
		"/api/feeds/Musikkhistorier/sesong/Miles-Davis--Bak-Mytene",
		"/api/feeds/musikkhistorier/sesong/MILES-DAVIS--BAK-MYTENE",
	} {
		if r, _ := follow(p); r.StatusCode != http.StatusOK {
			t.Errorf("repeat %s: status %d", p, r.StatusCode)
		}
	}
	if len(fake.Requests) != afterWarm {
		t.Errorf("mixed-case polls triggered %d extra NRK requests", len(fake.Requests)-afterWarm)
	}

	overview, err := a.Store.ListSeriesOverview()
	if err != nil {
		t.Fatal(err)
	}
	if len(overview) != 2 {
		t.Fatalf("expected 2 canonical SQLite series rows, got %d: %+v", len(overview), overview)
	}

	// 4. Chapters canonicalize the series id and preserve uppercase episode id.
	chapResp, chapBody := doReq(http.MethodGet, "/api/feeds/Musikkhistorier/DMPO39000514/chapters")
	if chapResp.StatusCode != http.StatusOK || !strings.Contains(chapBody, `"Intro"`) {
		t.Fatalf("mixed-case chapters: status %d body=%s", chapResp.StatusCode, chapBody)
	}
	chapCalls := fake.Count("/episodes/DMPO39000514")
	if chapResp2, _ := doReq(http.MethodGet, "/api/feeds/musikkhistorier/DMPO39000514/chapters"); chapResp2.StatusCode != http.StatusOK {
		t.Fatalf("canonical chapters: status %d", chapResp2.StatusCode)
	}
	if fake.Count("/episodes/DMPO39000514") != chapCalls {
		t.Error("chapters cache missed between mixed-case and canonical series id")
	}

	// 5. QR codes for mixed-case and canonical feed ids encode the exact same SVG.
	_, qrMixed := doReq(http.MethodGet, "/api/qr?feed="+url.QueryEscape("Musikkhistorier/sesong/Miles-Davis--Bak-Mytene"))
	_, qrCanon := doReq(http.MethodGet, "/api/qr?feed="+url.QueryEscape("musikkhistorier/sesong/miles-davis--bak-mytene"))
	if qrMixed != qrCanon || !strings.HasPrefix(qrMixed, "<svg") {
		t.Error("QR code must canonicalize mixed-case feed ids")
	}
}
