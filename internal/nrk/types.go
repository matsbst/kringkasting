package nrk

import (
	"time"

	"github.com/matsbst/kringkasting/internal/feedid"
)

// NRK API response shapes, covering only the fields Kringkasting reads.
// Checked against the recorded responses in testdata/nrk and the opt-in
// live tests (go test -tags live ./internal/nrk).

type link struct {
	Href string `json:"href"`
}

type namedLink struct {
	Name string `json:"name"`
	Href string `json:"href"`
}

type image struct {
	URL   string `json:"url"`
	Width int    `json:"width"`
}

type titles struct {
	Title    string  `json:"title"`
	Subtitle *string `json:"subtitle"`
}

// Episode is an episode as listed in a catalog page.
type Episode struct {
	ID        string `json:"id"`
	EpisodeID string `json:"episodeId"`
	// ClipID may reference a video version of the episode
	ClipID            string `json:"clipId"`
	Titles            titles `json:"titles"`
	Date              string `json:"date"`
	DurationInSeconds int64  `json:"durationInSeconds"`
	// UsageRights.From is when the episode becomes playable: NRK lists
	// daily shows hours before their rights start
	UsageRights *struct {
		From *struct {
			Date string `json:"date"`
		} `json:"from"`
	} `json:"usageRights"`
	Links struct {
		Share *link `json:"share"`
	} `json:"_links"`
}

// notYetAvailable reports whether the episode's rights start after now.
// Its manifest would be 200 with playable=null (ProgramRightsHasNotStarted),
// which would otherwise be recorded as a failure and hidden for a day.
func (e Episode) notYetAvailable(now time.Time) bool {
	if e.UsageRights == nil || e.UsageRights.From == nil || e.UsageRights.From.Date == "" {
		return false
	}
	from, err := time.Parse(time.RFC3339, e.UsageRights.From.Date)
	return err == nil && from.After(now)
}

// episodeWithMedia is an episode with its resolved download link.
type episodeWithMedia struct {
	Episode
	URL   string
	Bytes *int64
}

// episodesPage is /radio/catalog/{kind}/{id}/episodes[?page=…].
type episodesPage struct {
	SeriesType string `json:"seriesType"`
	Embedded   struct {
		Episodes []Episode `json:"episodes"`
	} `json:"_embedded"`
	Links struct {
		Self *link `json:"self"`
		Next *link `json:"next"`
	} `json:"_links"`
}

// seriesResponse is /radio/catalog/{kind}/{id}.
type seriesResponse struct {
	SeriesType string `json:"seriesType"`
	Type       string `json:"type"`
	Series     *struct {
		ID          string  `json:"id"`
		Titles      titles  `json:"titles"`
		SquareImage []image `json:"squareImage"`
		Image       []image `json:"image"`
	} `json:"series"`
	Links struct {
		Seasons []link `json:"seasons"`
		Share   *link  `json:"share"`
	} `json:"_links"`
}

// seasonResponse is /radio/catalog/{kind}/{id}/seasons/{seasonId}.
type seasonResponse struct {
	Name        string  `json:"name"`
	Titles      titles  `json:"titles"`
	SquareImage []image `json:"squareImage"`
	Image       []image `json:"image"`
	Links       struct {
		Share   *link      `json:"share"`
		Podcast *namedLink `json:"podcast"`
		Series  *namedLink `json:"series"`
	} `json:"_links"`
	Embedded struct {
		Episodes *struct {
			Embedded struct {
				Episodes []Episode `json:"episodes"`
			} `json:"_embedded"`
			Links struct {
				Next *link `json:"next"`
			} `json:"_links"`
		} `json:"episodes"`
	} `json:"_embedded"`
}

// canonicalIDs returns NRK's canonical (seriesID, seasonID) from a season
// response, falling back to the lowercased requested ids when omitted.
func (r *seasonResponse) canonicalIDs(seriesID, seasonID string) (string, string) {
	canonicalSeries := feedid.Canonical(seriesID)
	switch {
	case r.Links.Podcast != nil && feedid.ValidResource(r.Links.Podcast.Name):
		canonicalSeries = feedid.Canonical(r.Links.Podcast.Name)
	case r.Links.Series != nil && feedid.ValidResource(r.Links.Series.Name):
		canonicalSeries = feedid.Canonical(r.Links.Series.Name)
	}
	canonicalSeason := feedid.Canonical(seasonID)
	if feedid.ValidResource(r.Name) {
		canonicalSeason = feedid.Canonical(r.Name)
	}
	return canonicalSeries, canonicalSeason
}

// manifest is /playback/manifest/{podcast|program}/{episodeId}.
type manifest struct {
	Playable *struct {
		Assets []*struct {
			URL       string `json:"url"`
			Encrypted bool   `json:"encrypted"`
		} `json:"assets"`
	} `json:"playable"`
}

// clipManifest is /playback/manifest/clip/{clipId}.
type clipManifest struct {
	SourceMedium string `json:"sourceMedium"`
	Playability  string `json:"playability"`
	Playable     *struct {
		Duration string `json:"duration"`
		Assets   []*struct {
			URL       string `json:"url"`
			Format    string `json:"format"`
			Encrypted bool   `json:"encrypted"`
		} `json:"assets"`
	} `json:"playable"`
}

// IndexPoint is a chapter marker on a single episode.
type IndexPoint struct {
	Title      *string `json:"title"`
	StartPoint *string `json:"startPoint"`
}

// EpisodeDetail is /radio/catalog/{kind}/{id}/episodes/{episodeId}.
type EpisodeDetail struct {
	IndexPoints []IndexPoint `json:"indexPoints"`
	Links       struct {
		Season *link `json:"season"`
	} `json:"_links"`
}

// SearchImage is an artwork variant of a search hit.
type SearchImage struct {
	URI   string `json:"uri"`
	Width *int   `json:"width"`
}

// SearchResult is one series hit from /radio/search/search.
type SearchResult struct {
	SeriesID    string        `json:"seriesId"`
	SeasonID    *string       `json:"seasonId"`
	Type        string        `json:"type"`
	Title       string        `json:"title"`
	Description *string       `json:"description"`
	Images      []SearchImage `json:"images"`
	Images1x1   []SearchImage `json:"images_1_1"`
}

type searchResponse struct {
	Results struct {
		Series *struct {
			Results []SearchResult `json:"results"`
		} `json:"series"`
	} `json:"results"`
}
