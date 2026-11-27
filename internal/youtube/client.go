// Package youtube looks up one YouTube video by ID, through the YouTube Data
// API when an API key is set and through the keyless oEmbed endpoint
// otherwise.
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
	DefaultAPIURL    = "https://www.googleapis.com/youtube/v3/videos"
	DefaultOEmbedURL = "https://www.youtube.com/oembed"
	DefaultThumbURL  = "https://i.ytimg.com/vi/"
)

// ErrNotFound means the video does not exist, is private, or was removed.
var ErrNotFound = errors.New("youtube: video not found")

// ErrUnauthorized means the Data API refused the key or its daily quota is
// used up.
var ErrUnauthorized = errors.New("youtube: API key refused or out of quota")

// Thumbnail is one rendition of a video's thumbnail.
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
	Published   time.Time
	CategoryID  string
	Duration    time.Duration
	// Thumbnail is the largest rendition without letterbox bars that the
	// video has.
	Thumbnail Thumbnail
}

// Client calls YouTube.
type Client struct {
	HTTP      *http.Client
	APIURL    string
	OEmbedURL string
	ThumbURL  string
	APIKey    string
}

// New returns a client for the real YouTube endpoints. An empty key uses
// oEmbed.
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
	if c.APIKey != "" {
		return c.fromAPI(ctx, id)
	}
	return c.fromOEmbed(ctx, id)
}

type apiThumb struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type apiResponse struct {
	Items []struct {
		ID      string `json:"id"`
		Snippet struct {
			Title        string              `json:"title"`
			Description  string              `json:"description"`
			ChannelTitle string              `json:"channelTitle"`
			PublishedAt  string              `json:"publishedAt"`
			CategoryID   string              `json:"categoryId"`
			Thumbnails   map[string]apiThumb `json:"thumbnails"`
		} `json:"snippet"`
		ContentDetails struct {
			Duration string `json:"duration"`
		} `json:"contentDetails"`
	} `json:"items"`
}

func (c *Client) fromAPI(ctx context.Context, id string) (Video, error) {
	q := url.Values{"part": {"snippet,contentDetails"}, "id": {id}, "key": {c.APIKey}}
	var body apiResponse
	status, err := c.getJSON(ctx, c.APIURL+"?"+q.Encode(), &body)
	switch {
	case status == http.StatusBadRequest || status == http.StatusForbidden:
		return Video{}, ErrUnauthorized
	case err != nil:
		return Video{}, err
	case len(body.Items) == 0:
		return Video{}, ErrNotFound
	}
	item := body.Items[0]
	v := Video{
		ID:          item.ID,
		Title:       strings.TrimSpace(item.Snippet.Title),
		Description: strings.TrimSpace(item.Snippet.Description),
		Channel:     strings.TrimSpace(item.Snippet.ChannelTitle),
		CategoryID:  item.Snippet.CategoryID,
		Duration:    ParseDuration(item.ContentDetails.Duration),
	}
	v.Published, _ = time.Parse(time.RFC3339, item.Snippet.PublishedAt)
	// maxres and medium are 16:9; high, standard and default are 4:3 with
	// letterbox bars, so they are used only when nothing wider exists.
	for _, size := range []string{"maxres", "medium", "standard", "high", "default"} {
		if t, ok := item.Snippet.Thumbnails[size]; ok && t.URL != "" {
			v.Thumbnail = Thumbnail(t)
			break
		}
	}
	return v, nil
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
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
