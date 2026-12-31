// Package nrk is the client for NRK's public podcast/radio API
// (psapi.nrk.no): catalog listings, playback manifests, single episodes
// and search. A port of lib/nrk/nrk.ts and lib/http.ts.
package nrk

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/matsbst/kringkasting/internal/clock"
	"github.com/matsbst/kringkasting/internal/feedid"
	"github.com/matsbst/kringkasting/internal/retry"
	"github.com/matsbst/kringkasting/internal/stats"
	"github.com/matsbst/kringkasting/internal/store"
)

const (
	// API is NRK's API origin.
	API = "https://psapi.nrk.no"
	// fetchConcurrency bounds manifest lookups per interactive request,
	// so a large series doesn't fire hundreds of requests at once.
	fetchConcurrency = 6
	// backlogConcurrency: the background crawl is gentler.
	backlogConcurrency = 3

	searchCacheTTL        = 5 * time.Minute
	searchCacheMaxEntries = 200
	// MaxSearchQueryLength clamps queries here so no entry point can forget it.
	MaxSearchQueryLength = 100
)

// Client talks to NRK. Construct with New.
type Client struct {
	up *upstream

	searchMu    sync.Mutex
	searchCache map[string]searchEntry
	searchOrder []string // insertion order, for oldest-first eviction
	// searchInFlight coalesces identical searches made at the same time
	searchInFlight map[string]*searchCall

	resolved resolveCache

	// manifest lookups that failed transiently, per episode, so one
	// episode NRK never answers for can't hold a page back forever
	manifestMu       sync.Mutex
	manifestFailures map[string]int
}

// maxManifestFailures: after this many transient failures in a row
// (requests that reached NRK), an episode counts as failed and gets the
// failed-episode backoff (a day, then longer) instead of blocking its page.
const maxManifestFailures = 5

type searchEntry struct {
	expires time.Time
	result  []SearchResult
}

// New returns a client; transport may be nil (http.DefaultTransport).
func New(transport http.RoundTripper, r *retry.Retry, s *stats.Stats) *Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Client{
		up:          &upstream{client: &http.Client{Transport: transport}, retry: r, stats: s, ctx: ctx, stop: stop},
		searchCache: map[string]searchEntry{},

		searchInFlight: map[string]*searchCall{},

		manifestFailures: map[string]int{},
	}
}

// Stop cancels NRK requests in flight and fails new ones at once: called
// on shutdown, so background work ends before the database closes.
func (c *Client) Stop() { c.up.stop() }

// manifestFailed counts a transient manifest failure and reports whether
// the episode has now failed too often.
func (c *Client) manifestFailed(episodeID string) bool {
	c.manifestMu.Lock()
	defer c.manifestMu.Unlock()
	if len(c.manifestFailures) >= 10_000 {
		c.manifestFailures = map[string]int{}
	}
	c.manifestFailures[episodeID]++
	if c.manifestFailures[episodeID] >= maxManifestFailures {
		delete(c.manifestFailures, episodeID)
		return true
	}
	return false
}

func (c *Client) manifestSucceeded(episodeID string) {
	c.manifestMu.Lock()
	defer c.manifestMu.Unlock()
	delete(c.manifestFailures, episodeID)
}

// GetJSON fetches any NRK API URL (the catalog loader uses it).
func (c *Client) GetJSON(rawURL string, dst any) (status int, ok bool) {
	return c.up.getJSON(rawURL, dst)
}

// OnEpisodeFailure is told when an episode is definitively unavailable
// (for retry backoff).
type OnEpisodeFailure func(episodeID string)

// FetchOptions mirror the Deno version's options object.
type FetchOptions struct {
	MetadataOnly bool
	// SkipEpisodeIDs are episodes not to resolve (already stored, or under
	// failure backoff).
	SkipEpisodeIDs map[string]bool
	// StopEpisodeIDs end a newest-first walk (nil = use SkipEpisodeIDs).
	// Ignored if NRK still returns an oldest-first (sort=asc) listing.
	StopEpisodeIDs   map[string]bool
	CursorHref       *string
	OnEpisodeFailure OnEpisodeFailure
	// CatalogKind is the stored kind: try that endpoint family first.
	CatalogKind *store.CatalogKind
	// OnClipIDs is told the NRK clip reference of every listed episode,
	// including ones skipped as already stored (episode id → clip id).
	OnClipIDs func(map[string]string)
	// OnIncomplete is told when part of the listing (an umbrella show's
	// season) or some episode manifests failed transiently, so the caller
	// can retry soon.
	OnIncomplete func()
}

// reportClipIDs passes listed episodes' clip references to the callback.
func reportClipIDs(onClipIDs func(map[string]string), candidates []Episode) {
	if onClipIDs == nil {
		return
	}
	if ids := clipIDs(candidates); len(ids) > 0 {
		onClipIDs(ids)
	}
}

func clipIDs(candidates []Episode) map[string]string {
	ids := map[string]string{}
	for _, e := range candidates {
		if e.ClipID != "" {
			ids[e.ID] = e.ClipID
		}
	}
	return ids
}

// Outcome distinguishes "not found" from an upstream failure.
type Outcome int

const (
	Found Outcome = iota
	NotFound
	Unavailable // 5xx/timeouts/429: retry later, don't treat as gone
)

func catalogOrder(preferred *store.CatalogKind) []store.CatalogKind {
	if preferred != nil && *preferred == store.KindSeries {
		return []store.CatalogKind{store.KindSeries, store.KindPodcast}
	}
	return []store.CatalogKind{store.KindPodcast, store.KindSeries}
}

func isTransient(status int) bool { return status == 0 || status == 429 || status >= 500 }

// IsHLS detects HLS stream URLs. NRK serves some radio programs only as
// HLS (.m3u8), which most podcast apps can't play as an enclosure.
func IsHLS(url string) bool { return strings.Contains(url, ".m3u8") }

// mapConcurrent runs fn over items with at most limit in flight,
// preserving order.
func mapConcurrent[T, R any](items []T, limit int, fn func(T) R) []R {
	results := make([]R, len(items))
	if len(items) == 0 {
		return results
	}
	var (
		mu   sync.Mutex
		next int
		wg   sync.WaitGroup
	)
	for range min(limit, len(items)) {
		wg.Go(func() {
			for {
				mu.Lock()
				index := next
				next++
				mu.Unlock()
				if index >= len(items) {
					return
				}
				results[index] = fn(items[index])
			}
		})
	}
	wg.Wait()
	return results
}

// ParseDate parses NRK's dates the way JavaScript's Date constructor did.
func ParseDate(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC()
		}
	}
	return time.UnixMilli(0).UTC()
}

// ParseEpisode turns a resolved NRK episode into a stored episode.
func ParseEpisode(e episodeWithMedia) store.Episode {
	share := ""
	if e.Links.Share != nil {
		share = e.Links.Share.Href
	}
	episode := store.Episode{
		ID: e.ID, Title: e.Titles.Title, Subtitle: e.Titles.Subtitle, URL: e.URL, ShareLink: share,
		Date: ParseDate(e.Date), DurationInSeconds: e.DurationInSeconds, Bytes: e.Bytes,
	}
	if e.ClipID != "" {
		clip := e.ClipID
		episode.ClipID = &clip
	}
	return episode
}

func parseEpisodes(episodes []episodeWithMedia) []store.Episode {
	out := make([]store.Episode, len(episodes))
	for i, e := range episodes {
		out[i] = ParseEpisode(e)
	}
	return out
}

func lastImage(images []image) string {
	if len(images) == 0 {
		return ""
	}
	return images[len(images)-1].URL
}

// preferredImage picks the largest square artwork variant, falling back to
// the standard image array when NRK provides no squareImage (common for
// radio series).
func preferredImage(square, wide []image) string {
	if url := lastImage(square); url != "" {
		return url
	}
	return lastImage(wide)
}

// seriesLink returns NRK's share link when it is an HTTPS URL on nrk.no,
// falling back to the canonical radio.nrk.no path for the catalog kind.
func seriesLink(share *link, kind store.CatalogKind, path string) string {
	if share != nil {
		if u, err := url.Parse(share.Href); err == nil && u.Scheme == "https" && u.User == nil {
			host := strings.ToLower(u.Hostname())
			if host == "nrk.no" || (strings.HasSuffix(host, ".nrk.no") && !strings.HasPrefix(host, ".")) {
				return share.Href
			}
		}
	}
	segment := "podkast"
	if kind == store.KindSeries {
		segment = "serie"
	}
	return "https://radio.nrk.no/" + segment + "/" + path
}

type mediaResult int

const (
	mediaOK mediaResult = iota
	mediaGone
	mediaTransient
)

// episodeWithDownloadLink resolves the episode's download link. Gone when
// NRK definitively has no playable manifest (200 with playable=null:
// geo-blocked, expired, removed; or a 4xx other than 408 and 429),
// transient on timeouts, 5xx and rate limits, until the same episode has
// failed transiently too often.
func (c *Client) episodeWithDownloadLink(e Episode, kind string) (episodeWithMedia, mediaResult) {
	endpoint := "podcast"
	if kind == "series" {
		endpoint = "program"
	}
	manifestURL := API + "/playback/manifest/" + endpoint + "/" + e.EpisodeID
	var m manifest
	status, ok, attempted := c.up.getJSONAttempt(manifestURL, &m)
	if !attempted {
		// local deferral (retry deadline, saturated queue, or shutdown)
		// isn't a failure of this episode
		return episodeWithMedia{}, mediaTransient
	}

	// prefer an unencrypted progressive download (MP3) over an HLS stream:
	// some radio programs offer both, and only the file works as a podcast
	// enclosure; encrypted (DRM) assets can't be played by podcast apps
	url := ""
	if m.Playable != nil {
		for _, asset := range m.Playable.Assets {
			if asset == nil || asset.URL == "" || asset.Encrypted {
				continue
			}
			if !IsHLS(asset.URL) {
				url = asset.URL
				break
			}
			if url == "" {
				url = asset.URL
			}
		}
	}
	if status == http.StatusOK && ok && url != "" {
		var bytes *int64
		// HLS playlists have no meaningful file size; only HEAD real files
		if !IsHLS(url) {
			_, bytes = c.up.head(url)
		}
		c.manifestSucceeded(e.ID)
		return episodeWithMedia{Episode: e, URL: url, Bytes: bytes}, mediaOK
	}

	log.Printf("No playable manifest for episode %s (status %d)", e.EpisodeID, status)
	definitive := status == http.StatusOK ||
		(status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests)
	if definitive || c.manifestFailed(e.ID) {
		c.manifestSucceeded(e.ID)
		return episodeWithMedia{}, mediaGone
	}
	return episodeWithMedia{}, mediaTransient
}

type resolved struct {
	media  episodeWithMedia
	result mediaResult
}

func (c *Client) resolveAll(candidates []Episode, limit int, kind string) []resolved {
	return mapConcurrent(candidates, limit, func(e Episode) resolved {
		media, result := c.episodeWithDownloadLink(e, kind)
		return resolved{media, result}
	})
}

// collect separates playable episodes from failures: definitive ones are
// reported for backoff, transient ones counted so the caller can retry.
func collect(candidates []Episode, results []resolved, onFailure OnEpisodeFailure) (episodes []episodeWithMedia, transient int) {
	episodes = []episodeWithMedia{}
	for i, r := range results {
		switch r.result {
		case mediaGone:
			if onFailure != nil {
				onFailure(candidates[i].ID)
			}
		case mediaTransient:
			transient++
		default:
			episodes = append(episodes, r.media)
		}
	}
	return episodes, transient
}

// filterSkipped drops episodes in skip and episodes whose rights haven't
// started yet: those aren't stored, so a later refresh picks them up as new.
func filterSkipped(candidates []Episode, skip map[string]bool) []Episode {
	now := clock.Now()
	out := []Episode{}
	for _, e := range candidates {
		if !skip[e.ID] && !e.notYetAvailable(now) {
			out = append(out, e)
		}
	}
	return out
}

// GetSeries fetches a series with episode download links. With
// SkipEpisodeIDs the result holds only episodes NOT in that set (an
// incremental update the caller merges with what it has).
func (c *Client) GetSeries(seriesID string, opts FetchOptions) (*store.Series, Outcome) {
	seriesID = feedid.Canonical(seriesID)
	var (
		episodeStatus, seriesStatus int
		episodesBody                episodesPage
		seriesBody                  seriesResponse
		usedKind                    = store.KindPodcast
		transient                   bool
	)

	// the stored catalog kind goes first, so wrong-family requests are only
	// spent on brand-new series (or ones NRK has recatalogued)
	for _, kind := range catalogOrder(opts.CatalogKind) {
		episodesBody, seriesBody = episodesPage{}, seriesResponse{}
		var wg sync.WaitGroup
		if opts.MetadataOnly {
			episodeStatus = http.StatusOK
		} else {
			wg.Go(func() {
				episodeStatus, _ = c.up.getJSON(API+"/radio/catalog/"+string(kind)+"/"+seriesID+"/episodes", &episodesBody)
			})
		}
		wg.Go(func() {
			seriesStatus, _ = c.up.getJSON(API+"/radio/catalog/"+string(kind)+"/"+seriesID, &seriesBody)
		})
		wg.Wait()
		transient = transient || isTransient(episodeStatus) || isTransient(seriesStatus)
		usedKind = kind
		if episodeStatus == http.StatusOK && seriesStatus == http.StatusOK {
			break
		}
	}

	if episodeStatus == http.StatusOK && seriesStatus == http.StatusOK && seriesBody.Series != nil &&
		(opts.MetadataOnly || len(episodesBody.Embedded.Episodes) > 0) {
		episodes := []episodeWithMedia{}
		if !opts.MetadataOnly {
			episodes = c.extractEpisodes(&seriesBody, &episodesBody, opts)
		}
		kind := usedKind
		s := seriesBody.Series
		canonicalID := feedid.Canonical(s.ID)
		if canonicalID == "" {
			canonicalID = seriesID
		}
		return &store.Series{
			ID: canonicalID, Title: s.Titles.Title, Subtitle: s.Titles.Subtitle,
			Link:          seriesLink(seriesBody.Links.Share, kind, canonicalID),
			ImageURL:      preferredImage(s.SquareImage, s.Image),
			LastFetchedAt: clock.Now(),
			CatalogKind:   &kind,
			IsUmbrella:    seriesBody.SeriesType == "umbrella",
			Episodes:      parseEpisodes(episodes),
		}, Found
	}
	log.Printf("Error getting episodes for %s: EpisodeStatus: %d. SerieStatus: %d", seriesID, episodeStatus, seriesStatus)
	// 5xx/timeouts are outages, not proof the series doesn't exist
	if transient {
		return nil, Unavailable
	}
	return nil, NotFound
}

const maxSeasonPages = 30

// seasonEpisodes collects the embedded first page of a season and follows
// pagination so seasons with more than 20 episodes aren't silently truncated.
// complete is false if a subsequent page failed to fetch.
func (c *Client) seasonEpisodes(body *seasonResponse) (episodes []Episode, complete bool) {
	if body.Embedded.Episodes == nil {
		return nil, true
	}
	episodes = append(episodes, body.Embedded.Episodes.Embedded.Episodes...)
	next := ""
	if body.Embedded.Episodes.Links.Next != nil {
		next = body.Embedded.Episodes.Links.Next.Href
	}
	for p := 0; p < maxSeasonPages && next != ""; p++ {
		href := next
		if !strings.HasPrefix(href, "/") {
			href = "/" + href
		}
		var nextPage episodesPage
		if status, ok := c.up.getJSON(API+href, &nextPage); status != http.StatusOK || !ok {
			return episodes, false
		}
		episodes = append(episodes, nextPage.Embedded.Episodes...)
		next = ""
		if nextPage.Links.Next != nil {
			next = nextPage.Links.Next.Href
		}
	}
	return episodes, true
}

// extractEpisodes resolves download links for a series' episodes. Umbrella
// shows list their episodes per season (following season pagination).
// Non-playable episodes are dropped and reported, not fatal.
func (c *Client) extractEpisodes(series *seriesResponse, page *episodesPage, opts FetchOptions) []episodeWithMedia {
	var candidates []Episode
	incomplete := false
	if series.SeriesType == "umbrella" {
		type seasonResult struct {
			episodes []Episode
			failed   bool
		}
		seasons := mapConcurrent(series.Links.Seasons, fetchConcurrency, func(season link) seasonResult {
			var body seasonResponse
			status, ok := c.up.getJSON(API+season.Href, &body)
			if !ok || body.Embedded.Episodes == nil {
				// a season that is gone (404) is nothing to retry
				return seasonResult{failed: status != http.StatusNotFound}
			}
			eps, complete := c.seasonEpisodes(&body)
			return seasonResult{episodes: eps, failed: !complete}
		})
		for _, s := range seasons {
			candidates = append(candidates, s.episodes...)
			incomplete = incomplete || s.failed
		}
	} else {
		candidates = page.Embedded.Episodes
	}
	reportClipIDs(opts.OnClipIDs, candidates)
	fresh := filterSkipped(candidates, opts.SkipEpisodeIDs)
	episodes, transient := collect(fresh, c.resolveAll(fresh, fetchConcurrency, series.Type), opts.OnEpisodeFailure)
	if (incomplete || transient > 0) && opts.OnIncomplete != nil {
		opts.OnIncomplete()
	}
	return episodes
}

// GetSeason fetches one customSeason of an umbrella podcast as its own
// feed (NRK publishes standalone shows this way). The result has the
// composite "{seriesId}/sesong/{seasonId}" id. Seasons are small, so
// every refresh walks the whole season.
func (c *Client) GetSeason(seriesID, seasonID string, opts FetchOptions) (*store.Series, Outcome) {
	seriesID = feedid.Canonical(seriesID)
	seasonID = feedid.Canonical(seasonID)
	transient := false
	for _, kind := range catalogOrder(opts.CatalogKind) {
		var body seasonResponse
		status, ok := c.up.getJSON(API+"/radio/catalog/"+string(kind)+"/"+seriesID+"/seasons/"+seasonID, &body)
		transient = transient || isTransient(status)
		if status != http.StatusOK || !ok {
			continue
		}

		// the embedded list is the first page; follow pagination so long
		// seasons aren't silently truncated
		candidates, complete := c.seasonEpisodes(&body)
		if !complete {
			// a partial listing would silently lose the tail; retry later
			return nil, Unavailable
		}

		episodes := []episodeWithMedia{}
		if !opts.MetadataOnly {
			reportClipIDs(opts.OnClipIDs, candidates)
			fresh := filterSkipped(candidates, opts.SkipEpisodeIDs)
			var transientManifests int
			episodes, transientManifests = collect(fresh, c.resolveAll(fresh, fetchConcurrency, string(kind)), opts.OnEpisodeFailure)
			if transientManifests > 0 && opts.OnIncomplete != nil {
				opts.OnIncomplete()
			}
		}
		canonicalSeries, canonicalSeason := body.canonicalIDs(seriesID, seasonID)
		feedID := feedid.Season(canonicalSeries, canonicalSeason)
		k := kind
		return &store.Series{
			ID: feedID, Title: body.Titles.Title, Subtitle: body.Titles.Subtitle,
			Link:          seriesLink(body.Links.Share, kind, feedID),
			ImageURL:      preferredImage(body.SquareImage, body.Image),
			LastFetchedAt: clock.Now(),
			CatalogKind:   &k,
			Episodes:      parseEpisodes(episodes),
		}, Found
	}
	if transient {
		return nil, Unavailable
	}
	return nil, NotFound
}

// NewEpisodesResult is the outcome of a cheap, listing-only refresh.
type NewEpisodesResult struct {
	Episodes []store.Episode
	// SawAllPages is false when pagination stopped early (a page failed,
	// or the page cap was hit before reaching known episodes); the caller
	// must resume, or episodes beyond the break would be lost.
	SawAllPages bool
	// ResumeHref is the last safe page to revisit (one page of overlap).
	ResumeHref *string
	// Gone: NRK answered 404 or 410 for the first page. The saved cursor
	// is dead, or the series moved to the other catalog.
	Gone bool
}

// listingSort returns the "sort" query parameter from href (e.g. "asc" or
// "desc"), or "" when absent or unparseable.
func listingSort(href string) string {
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Query().Get("sort"))
}

func linkHref(l *link) string {
	if l == nil {
		return ""
	}
	return l.Href
}

// isAscendingListing reports whether an episodes page is ordered oldest-first.
// Sequential podcasts default to sort=asc on NRK's catalog endpoint, so known
// episodes appear on earlier pages and newly published ones at the end.
func isAscendingListing(href string, page *episodesPage) bool {
	for _, candidate := range []string{linkHref(page.Links.Self), linkHref(page.Links.Next), href} {
		if sort := listingSort(candidate); sort != "" {
			return sort == "asc"
		}
	}
	return page.SeriesType == "sequential"
}

// GetNewEpisodes is the cheap refresh for non-umbrella series with fresh
// metadata: it walks the listing until a page contains a known episode,
// resolving manifests only for new ones. If a fresh walk starts on an
// oldest-first (sort=asc / sequential) listing with more pages, it switches
// to sort=desc so newest episodes appear on page 1 and early-stop still works
// (falling back to walking forward if NRK still returns an ascending page).
// nil means the first page failed transiently.
func (c *Client) GetNewEpisodes(seriesID string, kind store.CatalogKind, opts FetchOptions) *NewEpisodesResult {
	seriesID = feedid.Canonical(seriesID)
	episodes := []episodeWithMedia{}
	href := "/radio/catalog/" + string(kind) + "/" + seriesID + "/episodes?page=1&pageSize=50"
	if opts.CursorHref != nil {
		href = *opts.CursorHref
	}
	if !strings.HasPrefix(href, "/") {
		href = "/" + href
	}
	previous := href
	stop := opts.StopEpisodeIDs
	if stop == nil {
		stop = opts.SkipEpisodeIDs
	}
	ascending := false
	switchedDesc := false

	for p := 0; p < 10 && href != ""; p++ {
		var body episodesPage
		status, ok := c.up.getJSON(API+href, &body)
		if status != http.StatusOK || !ok {
			if p == 0 && (status == http.StatusNotFound || status == http.StatusGone) {
				return &NewEpisodesResult{Gone: true}
			}
			if p == 0 {
				return nil
			}
			prev := previous
			return &NewEpisodesResult{Episodes: parseEpisodes(episodes), ResumeHref: &prev}
		}
		// Multi-page sequential shows default to sort=asc (oldest first).
		// Switch page 1 to sort=desc before resolving manifests so we inspect
		// newest episodes first and stop at StopEpisodeIDs instead of walking
		// the full archive; single-page shows need no extra request.
		if p == 0 && opts.CursorHref == nil && !switchedDesc && body.Links.Next != nil && isAscendingListing(href, &body) {
			switchedDesc = true
			href += "&sort=desc"
			previous = href
			p--
			continue
		}
		candidates := body.Embedded.Episodes
		reportClipIDs(opts.OnClipIDs, candidates)
		fresh := filterSkipped(candidates, opts.SkipEpisodeIDs)
		collected, transient := collect(fresh, c.resolveAll(fresh, fetchConcurrency, string(kind)), opts.OnEpisodeFailure)
		episodes = append(episodes, collected...)
		if transient > 0 {
			prev := previous
			return &NewEpisodesResult{Episodes: parseEpisodes(episodes), ResumeHref: &prev}
		}
		if isAscendingListing(href, &body) {
			ascending = true
		}
		sawKnown := false
		if !ascending {
			for _, e := range candidates {
				if stop[e.ID] {
					sawKnown = true
					break
				}
			}
		}
		previous = href
		href = ""
		if !sawKnown && body.Links.Next != nil {
			href = body.Links.Next.Href
			if href != "" && !strings.HasPrefix(href, "/") {
				href = "/" + href
			}
		}
	}
	result := &NewEpisodesResult{Episodes: parseEpisodes(episodes), SawAllPages: href == ""}
	if href != "" {
		prev := previous
		result.ResumeHref = &prev
	}
	return result
}

// GetEpisodeResult fetches one episode (for its chapters) by NRK's
// episodeId. Status is 200, 404 (not in either catalog) or 503.
// The stored catalog kind, when known, is tried first.
func (c *Client) GetEpisodeResult(seriesID, episodeID string, kind *store.CatalogKind) (*EpisodeDetail, int) {
	seriesID = feedid.Canonical(seriesID)
	failed := false
	for _, kind := range catalogOrder(kind) {
		var detail EpisodeDetail
		status, ok := c.up.getJSON(API+"/radio/catalog/"+string(kind)+"/"+seriesID+"/episodes/"+episodeID, &detail)
		if status == http.StatusOK && ok {
			return &detail, status
		}
		if status != http.StatusNotFound {
			failed = true
		}
	}
	if failed {
		return nil, 503
	}
	return nil, 404
}

// EpisodePage is one page of a series' archive.
type EpisodePage struct {
	Episodes []store.Episode
	// NextHref is the NRK API href of the next page, "" on the last page.
	NextHref string
	// TransientFailures are manifests that failed transiently; the page
	// should be retried before advancing.
	TransientFailures int
	// ClipIDs are the clip references of every listed episode (episode id →
	// clip id), skipped ones included.
	ClipIDs map[string]string
	// Gone: NRK answered 404 or 410 for a saved cursor. The cursor is dead
	// (or the series moved to the other catalog) and must be reset.
	Gone bool
}

// GetEpisodePage fetches one page of a feed's archive, resolving download
// links only for episodes not in skip. cursorHref "" starts from the
// first page (trying both catalogs); afterwards pass NextHref. nil means
// the page could not be fetched; retry later from the same cursor.
func (c *Client) GetEpisodePage(feedID, cursorHref string, skip map[string]bool, onFailure OnEpisodeFailure,
	kind *store.CatalogKind) *EpisodePage {
	body, href, status, ok := c.listPage(feedID, cursorHref, kind)
	if !ok {
		if cursorHref != "" && (status == http.StatusNotFound || status == http.StatusGone) {
			return &EpisodePage{Gone: true}
		}
		return nil
	}
	// a later page that is empty and ends the listing is more likely a
	// hiccup than the true end: completing on it would stop the archive
	// crawl for good
	if cursorHref != "" && len(body.Embedded.Episodes) == 0 && body.Links.Next == nil {
		log.Printf("Empty archive page for %s at %s", feedID, cursorHref)
		return nil
	}

	// the catalog kind in the href decides which playback endpoint to use
	playbackKind := "podcast"
	if strings.Contains(href, "/catalog/series/") {
		playbackKind = "series"
	}
	fresh := filterSkipped(body.Embedded.Episodes, skip)
	collected, transient := collect(fresh, c.resolveAll(fresh, backlogConcurrency, playbackKind), onFailure)
	next := ""
	if body.Links.Next != nil {
		next = body.Links.Next.Href
	}
	return &EpisodePage{Episodes: parseEpisodes(collected), NextHref: next, TransientFailures: transient,
		ClipIDs: clipIDs(body.Embedded.Episodes)}
}

// ListClipIDs fetches one listing page of a feed's archive and returns the
// clip references on it, with no playback lookups (one request). ok is
// false when the page could not be fetched.
func (c *Client) ListClipIDs(feedID, cursorHref string, kind *store.CatalogKind) (clipIDsByEpisode map[string]string, next string, ok bool) {
	body, _, _, ok := c.listPage(feedID, cursorHref, kind)
	if !ok {
		return nil, "", false
	}
	// an empty listing page with no next link is more likely a hiccup than
	// the true end: completing on it would stop clip backfill for good
	if len(body.Embedded.Episodes) == 0 && body.Links.Next == nil {
		log.Printf("Empty archive page for %s at %s", feedID, cursorHref)
		return nil, "", false
	}
	if body.Links.Next != nil {
		next = body.Links.Next.Href
	}
	return clipIDs(body.Embedded.Episodes), next, true
}

// listPage fetches one archive listing page. An empty cursor starts from
// the first page, trying both catalogs; href is the page actually used.
func (c *Client) listPage(feedID, cursorHref string, kind *store.CatalogKind) (body episodesPage, href string, status int, ok bool) {
	ref := feedid.Parse(feedid.Canonical(feedID))
	href = cursorHref
	if href != "" {
		if !strings.HasPrefix(href, "/") {
			href = "/" + href
		}
		status, ok = c.up.getJSON(API+href, &body)
		return body, cursorHref, status, ok
	}
	for _, k := range catalogOrder(kind) {
		// season feeds have their own paged listing under the parent series
		if ref.SeasonID != "" {
			href = "/radio/catalog/" + string(k) + "/" + ref.SeriesID + "/seasons/" + ref.SeasonID + "/episodes?page=1&pageSize=50"
		} else {
			href = "/radio/catalog/" + string(k) + "/" + ref.SeriesID + "/episodes?page=1&pageSize=50"
		}
		body = episodesPage{}
		if status, ok = c.up.getJSON(API+href, &body); ok {
			return body, href, status, true
		}
	}
	return body, href, status, false
}

// Search searches NRK's series. An empty slice is a confirmed "no
// matches"; nil is reserved for failures. Successful results are cached
// for five minutes (the homepage suggestion chips repeat queries a lot).
func (c *Client) Search(query string) []SearchResult {
	trimmed := []rune(strings.TrimSpace(query))
	if len(trimmed) > MaxSearchQueryLength {
		trimmed = trimmed[:MaxSearchQueryLength]
	}
	q := string(trimmed)
	if q == "" {
		log.Print("Empty search query.")
		return nil
	}

	key := strings.ToLower(q)
	c.searchMu.Lock()
	if cached, ok := c.searchCache[key]; ok && cached.expires.After(clock.Now()) {
		c.searchMu.Unlock()
		return cached.result
	}
	// the same search arriving at once (a link shared widely) costs NRK
	// one request
	if call := c.searchInFlight[key]; call != nil {
		c.searchMu.Unlock()
		<-call.done
		return call.result
	}
	call := &searchCall{done: make(chan struct{})}
	c.searchInFlight[key] = call
	c.searchMu.Unlock()
	defer func() {
		c.searchMu.Lock()
		delete(c.searchInFlight, key)
		c.searchMu.Unlock()
		close(call.done)
	}()
	call.result = c.fetchSearch(key, q)
	return call.result
}

type searchCall struct {
	done   chan struct{}
	result []SearchResult
}

// fetchSearch asks NRK and caches the answer under key.
func (c *Client) fetchSearch(key, q string) []SearchResult {
	var body searchResponse
	status, ok := c.up.getJSON(API+"/radio/search/search?q="+EncodeURIComponent(q), &body)
	if status != http.StatusOK || !ok {
		log.Printf("Something went wrong with %s - got status %d", q, status)
		return nil
	}
	result := []SearchResult{}
	if body.Results.Series != nil && body.Results.Series.Results != nil {
		result = body.Results.Series.Results
	}

	c.searchMu.Lock()
	defer c.searchMu.Unlock()
	if len(c.searchCache) >= searchCacheMaxEntries {
		now := clock.Now()
		kept := c.searchOrder[:0]
		for _, k := range c.searchOrder {
			if c.searchCache[k].expires.After(now) {
				kept = append(kept, k)
			} else {
				delete(c.searchCache, k)
			}
		}
		c.searchOrder = kept
		// still full of fresh entries: drop the oldest
		if len(c.searchCache) >= searchCacheMaxEntries && len(c.searchOrder) > 0 {
			delete(c.searchCache, c.searchOrder[0])
			c.searchOrder = c.searchOrder[1:]
		}
	}
	if _, exists := c.searchCache[key]; !exists {
		c.searchOrder = append(c.searchOrder, key)
	}
	c.searchCache[key] = searchEntry{expires: clock.Now().Add(searchCacheTTL), result: result}
	return result
}

// EncodeURIComponent escapes like JavaScript's encodeURIComponent, so
// request URLs (and recorded fixtures) match the Deno version's exactly.
func EncodeURIComponent(s string) string {
	const unreserved = "-_.!~*'()"
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(unreserved, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
