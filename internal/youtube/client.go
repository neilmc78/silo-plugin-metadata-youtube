// Package youtube looks up YouTube videos and channels, through the YouTube
// Data API when an API key is set and, for single videos only, through the
// keyless oEmbed endpoint otherwise.
package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Default endpoints.
const (
	DefaultAPIURL    = "https://www.googleapis.com/youtube/v3/"
	DefaultOEmbedURL = "https://www.youtube.com/oembed"
	DefaultThumbURL  = "https://i.ytimg.com/vi/"
)

// MaxBatch is the most IDs one Data API request takes, and the largest page
// it returns.
const MaxBatch = 50

// ErrNotFound means the video or channel does not exist, is private, or was
// removed.
var ErrNotFound = errors.New("youtube: not found")

// ErrUnauthorized means the Data API refused the key or its daily quota is
// used up.
var ErrUnauthorized = errors.New("youtube: API key refused or out of quota")

// ErrKeyRequired means the lookup needs a Data API key.
var ErrKeyRequired = errors.New("youtube: this lookup needs a YouTube Data API key")

// Thumbnail is one image rendition.
type Thumbnail struct {
	URL    string
	Width  int
	Height int
}

// Video is what the plugin knows about one video. Without an API key only
// ID, Title, Channel and Thumbnail are filled.
type Video struct {
	ID          string
	Title       string
	Description string
	Channel     string
	ChannelID   string
	Published   time.Time
	CategoryID  string
	Duration    time.Duration
	// MadeForKids is the uploader's declaration that the video is made for
	// children.
	MadeForKids bool
	// AgeRestricted means YouTube shows the video only to signed-in adults.
	AgeRestricted bool
	// Thumbnail is the largest rendition without letterbox bars that the
	// video has.
	Thumbnail Thumbnail
}

// Channel is what the plugin knows about one channel.
type Channel struct {
	ID          string
	Title       string
	Description string
	Published   time.Time
	MadeForKids bool
	// Avatar is the channel's square profile picture.
	Avatar Thumbnail
	// Banner is the channel's wide header image.
	Banner string
	// Uploads is the playlist that holds every public upload.
	Uploads string
}

// Client calls YouTube.
type Client struct {
	HTTP      *http.Client
	APIURL    string
	OEmbedURL string
	ThumbURL  string
	APIKey    string
}

// New returns a client for the real YouTube endpoints. An empty key limits it
// to single videos through oEmbed.
func New(apiKey string) *Client {
	return &Client{
		HTTP:      &http.Client{Timeout: 15 * time.Second},
		APIURL:    DefaultAPIURL,
		OEmbedURL: DefaultOEmbedURL,
		ThumbURL:  DefaultThumbURL,
		APIKey:    apiKey,
	}
}

// Video looks one video up by its 11-character ID.
func (c *Client) Video(ctx context.Context, id string) (Video, error) {
	if c.APIKey == "" {
		return c.fromOEmbed(ctx, id)
	}
	videos, err := c.Videos(ctx, []string{id})
	if err != nil {
		return Video{}, err
	}
	if len(videos) == 0 {
		return Video{}, ErrNotFound
	}
	return videos[0], nil
}

type apiThumb struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type videosResponse struct {
	Items []struct {
		ID      string `json:"id"`
		Snippet struct {
			Title        string              `json:"title"`
			Description  string              `json:"description"`
			ChannelID    string              `json:"channelId"`
			ChannelTitle string              `json:"channelTitle"`
			PublishedAt  string              `json:"publishedAt"`
			CategoryID   string              `json:"categoryId"`
			Thumbnails   map[string]apiThumb `json:"thumbnails"`
		} `json:"snippet"`
		ContentDetails struct {
			Duration      string `json:"duration"`
			ContentRating struct {
				YTRating string `json:"ytRating"`
			} `json:"contentRating"`
		} `json:"contentDetails"`
		Status struct {
			MadeForKids bool `json:"madeForKids"`
		} `json:"status"`
	} `json:"items"`
}

// Videos looks up to MaxBatch videos up in one request, in no set order. IDs
// YouTube does not know are left out.
func (c *Client) Videos(ctx context.Context, ids []string) ([]Video, error) {
	if c.APIKey == "" {
		return nil, ErrKeyRequired
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > MaxBatch {
		return nil, fmt.Errorf("youtube: %d video IDs in one request; at most %d", len(ids), MaxBatch)
	}
	var body videosResponse
	if err := c.api(ctx, "videos", url.Values{"part": {"snippet,contentDetails,status"}, "id": {strings.Join(ids, ",")}}, &body); err != nil {
		return nil, err
	}
	videos := make([]Video, 0, len(body.Items))
	for _, item := range body.Items {
		v := Video{
			ID:            item.ID,
			Title:         strings.TrimSpace(item.Snippet.Title),
			Description:   strings.TrimSpace(item.Snippet.Description),
			Channel:       strings.TrimSpace(item.Snippet.ChannelTitle),
			ChannelID:     item.Snippet.ChannelID,
			CategoryID:    item.Snippet.CategoryID,
			Duration:      ParseDuration(item.ContentDetails.Duration),
			MadeForKids:   item.Status.MadeForKids,
			AgeRestricted: item.ContentDetails.ContentRating.YTRating == "ytAgeRestricted",
		}
		v.Published, _ = time.Parse(time.RFC3339, item.Snippet.PublishedAt)
		// maxres and medium are 16:9; high, standard and default are 4:3 with
		// letterbox bars, so they are used only when nothing wider exists.
		v.Thumbnail = pickThumb(item.Snippet.Thumbnails, "maxres", "medium", "standard", "high", "default")
		videos = append(videos, v)
	}
	return videos, nil
}

type channelsResponse struct {
	Items []struct {
		ID      string `json:"id"`
		Snippet struct {
			Title       string              `json:"title"`
			Description string              `json:"description"`
			PublishedAt string              `json:"publishedAt"`
			Thumbnails  map[string]apiThumb `json:"thumbnails"`
		} `json:"snippet"`
		BrandingSettings struct {
			Image struct {
				BannerExternalURL string `json:"bannerExternalUrl"`
			} `json:"image"`
		} `json:"brandingSettings"`
		ContentDetails struct {
			RelatedPlaylists struct {
				Uploads string `json:"uploads"`
			} `json:"relatedPlaylists"`
		} `json:"contentDetails"`
		Status struct {
			MadeForKids bool `json:"madeForKids"`
		} `json:"status"`
	} `json:"items"`
}

// Channel looks a channel up by its "UC…" ID.
func (c *Client) Channel(ctx context.Context, id string) (Channel, error) {
	return c.channel(ctx, url.Values{"id": {id}})
}

// ChannelByHandle looks a channel up by its handle, with or without the "@".
func (c *Client) ChannelByHandle(ctx context.Context, handle string) (Channel, error) {
	return c.channel(ctx, url.Values{"forHandle": {"@" + strings.TrimPrefix(handle, "@")}})
}

func (c *Client) channel(ctx context.Context, q url.Values) (Channel, error) {
	if c.APIKey == "" {
		return Channel{}, ErrKeyRequired
	}
	q.Set("part", "snippet,brandingSettings,contentDetails,status")
	var body channelsResponse
	if err := c.api(ctx, "channels", q, &body); err != nil {
		return Channel{}, err
	}
	if len(body.Items) == 0 {
		return Channel{}, ErrNotFound
	}
	item := body.Items[0]
	ch := Channel{
		ID:          item.ID,
		Title:       strings.TrimSpace(item.Snippet.Title),
		Description: strings.TrimSpace(item.Snippet.Description),
		MadeForKids: item.Status.MadeForKids,
		Avatar:      pickThumb(item.Snippet.Thumbnails, "high", "medium", "default"),
		Banner:      strings.TrimSpace(item.BrandingSettings.Image.BannerExternalURL),
		Uploads:     item.ContentDetails.RelatedPlaylists.Uploads,
	}
	ch.Published, _ = time.Parse(time.RFC3339, item.Snippet.PublishedAt)
	return ch, nil
}

type playlistResponse struct {
	NextPageToken string `json:"nextPageToken"`
	Items         []struct {
		ContentDetails struct {
			VideoID string `json:"videoId"`
		} `json:"contentDetails"`
	} `json:"items"`
}

// PlaylistPage returns one page of a playlist's video IDs and the token for
// the next page, which is empty after the last.
func (c *Client) PlaylistPage(ctx context.Context, playlistID, pageToken string) ([]string, string, error) {
	if c.APIKey == "" {
		return nil, "", ErrKeyRequired
	}
	q := url.Values{"part": {"contentDetails"}, "playlistId": {playlistID}, "maxResults": {fmt.Sprint(MaxBatch)}}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var body playlistResponse
	if err := c.api(ctx, "playlistItems", q, &body); err != nil {
		return nil, "", err
	}
	ids := make([]string, 0, len(body.Items))
	for _, item := range body.Items {
		if item.ContentDetails.VideoID != "" {
			ids = append(ids, item.ContentDetails.VideoID)
		}
	}
	return ids, body.NextPageToken, nil
}

func pickThumb(thumbs map[string]apiThumb, sizes ...string) Thumbnail {
	for _, size := range sizes {
		if t, ok := thumbs[size]; ok && t.URL != "" {
			return Thumbnail(t)
		}
	}
	return Thumbnail{}
}

// api calls one Data API resource.
func (c *Client) api(ctx context.Context, resource string, q url.Values, out any) error {
	q.Set("key", c.APIKey)
	status, err := c.getJSON(ctx, c.APIURL+resource+"?"+q.Encode(), out)
	switch {
	case status == http.StatusBadRequest || status == http.StatusForbidden:
		return ErrUnauthorized
	case status == http.StatusNotFound:
		return ErrNotFound
	}
	return err
}

type oembedResponse struct {
	Title      string `json:"title"`
	AuthorName string `json:"author_name"`
}

func (c *Client) fromOEmbed(ctx context.Context, id string) (Video, error) {
	q := url.Values{"url": {"https://www.youtube.com/watch?v=" + id}, "format": {"json"}}
	var body oembedResponse
	status, err := c.getJSON(ctx, c.OEmbedURL+"?"+q.Encode(), &body)
	switch {
	// oEmbed answers 400 for an unknown ID, 404 for a removed video and 401
	// for a private one.
	case status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusUnauthorized:
		return Video{}, ErrNotFound
	case err != nil:
		return Video{}, err
	}
	v := Video{ID: id, Title: strings.TrimSpace(body.Title), Channel: strings.TrimSpace(body.AuthorName)}
	v.Thumbnail = c.bestThumbnail(ctx, id)
	return v, nil
}

// bestThumbnail picks the 1280x720 thumbnail when the video has one, and the
// 320x180 one otherwise; both are 16:9. Checking costs no API quota.
func (c *Client) bestThumbnail(ctx context.Context, id string) Thumbnail {
	maxres := c.ThumbURL + id + "/maxresdefault.jpg"
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, maxres, nil)
	if err == nil {
		if resp, err := c.HTTP.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return Thumbnail{URL: maxres, Width: 1280, Height: 720}
			}
		}
	}
	return Thumbnail{URL: c.ThumbURL + id + "/mqdefault.jpg", Width: 320, Height: 180}
}

// getJSON returns the status and decodes a 200 answer into out.
func (c *Client) getJSON(ctx context.Context, address string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// The error carries the address, which carries the key.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return 0, fmt.Errorf("youtube request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return resp.StatusCode, fmt.Errorf("youtube: HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out); err != nil {
		return resp.StatusCode, fmt.Errorf("youtube: decoding answer: %w", err)
	}
	return resp.StatusCode, nil
}

// ParseDuration reads an ISO 8601 duration such as "PT1H2M3S" or "P1DT2H".
// It returns 0 for anything else.
func ParseDuration(s string) time.Duration {
	s, ok := strings.CutPrefix(strings.ToUpper(strings.TrimSpace(s)), "P")
	if !ok {
		return 0
	}
	var total time.Duration
	inTime := false
	n := 0
	digits := false
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			n = n*10 + int(r-'0')
			digits = true
			continue
		case r == 'T':
			inTime = true
			continue
		}
		if !digits {
			return 0
		}
		switch {
		case r == 'D' && !inTime:
			total += time.Duration(n) * 24 * time.Hour
		case r == 'H' && inTime:
			total += time.Duration(n) * time.Hour
		case r == 'M' && inTime:
			total += time.Duration(n) * time.Minute
		case r == 'S' && inTime:
			total += time.Duration(n) * time.Second
		default:
			return 0
		}
		n, digits = 0, false
	}
	return total
}

// Categories names YouTube's video categories. Silo shows the name as the
// video's genre.
var Categories = map[string]string{
	"1":  "Film & Animation",
	"2":  "Autos & Vehicles",
	"10": "Music",
	"15": "Pets & Animals",
	"17": "Sports",
	"19": "Travel & Events",
	"20": "Gaming",
	"22": "People & Blogs",
	"23": "Comedy",
	"24": "Entertainment",
	"25": "News & Politics",
	"26": "Howto & Style",
	"27": "Education",
	"28": "Science & Technology",
	"29": "Nonprofits & Activism",
}
