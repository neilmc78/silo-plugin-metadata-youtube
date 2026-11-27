package provider

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/neilmc78/silo-plugin-metadata-youtube/internal/youtube"
)

const (
	video    = "dQw4w9WgXcQ"
	oldVideo = "oHg5SJYRHA0" // has no maxres thumbnail
)

// fakeYouTube serves the Data API, oEmbed and thumbnail HEADs, and counts
// Data API requests.
type fakeYouTube struct {
	apiCalls atomic.Int32
	key      string
}

func (f *fakeYouTube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api":
		f.apiCalls.Add(1)
		if r.URL.Query().Get("key") != f.key {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("id") != video {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{
			"id": video,
			"snippet": map[string]any{
				"title": "Never Gonna Give You Up", "description": "The official video.",
				"channelTitle": "Rick Astley", "publishedAt": "2009-10-25T06:57:33Z", "categoryId": "10",
				"thumbnails": map[string]any{
					"high":   map[string]any{"url": "https://i.ytimg.com/vi/" + video + "/hqdefault.jpg", "width": 480, "height": 360},
					"maxres": map[string]any{"url": "https://i.ytimg.com/vi/" + video + "/maxresdefault.jpg", "width": 1280, "height": 720},
				},
			},
			"contentDetails": map[string]any{"duration": "PT3M33S"},
		}}})
	case r.URL.Path == "/oembed":
		switch {
		case strings.HasSuffix(r.URL.Query().Get("url"), video):
			_ = json.NewEncoder(w).Encode(map[string]string{"title": "Never Gonna Give You Up", "author_name": "Rick Astley"})
		case strings.HasSuffix(r.URL.Query().Get("url"), oldVideo):
			_ = json.NewEncoder(w).Encode(map[string]string{"title": "Old video", "author_name": "Someone"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	case r.URL.Path == "/vi/"+video+"/maxresdefault.jpg":
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestProvider(t *testing.T, key string) (*Provider, *fakeYouTube, string) {
	t.Helper()
	fake := &fakeYouTube{key: "good-key"}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.newClient = func(apiKey string) *youtube.Client {
		c := youtube.New(apiKey)
		c.HTTP = srv.Client()
		c.APIURL = srv.URL + "/api"
		c.OEmbedURL = srv.URL + "/oembed"
		c.ThumbURL = srv.URL + "/vi/"
		return c
	}
	if key != "" {
		value, _ := structpb.NewStruct(map[string]any{fieldAPIKey: key})
		if err := p.Configure(context.Background(), []*pluginv1.ConfigEntry{{Key: keyYouTube, Value: value}}); err != nil {
			t.Fatal(err)
		}
	}
	return p, fake, srv.URL
}

func TestVideoID(t *testing.T) {
	cases := map[string]string{
		"Never Gonna Give You Up [dQw4w9WgXcQ]":            video,
		"Never Gonna Give You Up {yt-dQw4w9WgXcQ}":         video,
		"Never Gonna Give You Up (youtube=dQw4w9WgXcQ)":    video,
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ":      video,
		"https://www.youtube.com/watch?t=42&v=dQw4w9WgXcQ": video,
		"https://youtu.be/dQw4w9WgXcQ?si=x":                video,
		"https://www.youtube.com/shorts/dQw4w9WgXcQ":       video,
		"dQw4w9WgXcQ":             video,
		"Ghostbuster":             "",
		"The Matrix":              "",
		"Some Film [x265-GROUP]":  "",
		"Never Gonna Give You Up": "",
	}
	for query, want := range cases {
		if got := VideoID(query); got != want {
			t.Errorf("VideoID(%q) = %q, want %q", query, got, want)
		}
	}
}

func TestParseDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"PT3M33S": 3*time.Minute + 33*time.Second,
		"PT1H":    time.Hour,
		"P1DT2H":  26 * time.Hour,
		"PT45S":   45 * time.Second,
		"P0D":     0,
		"":        0,
		"3M":      0,
		"PTM":     0,
	}
	for in, want := range cases {
		if got := youtube.ParseDuration(in); got != want {
			t.Errorf("ParseDuration(%q) = %v, want %v", in, got, want)
		}
	}
}

func search(t *testing.T, p *Provider, query string) []*pluginv1.ProviderSearchResult {
	t.Helper()
	resp, err := p.Search(context.Background(), &pluginv1.SearchMetadataRequest{Query: query, ItemType: itemTypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetResults()
}

func TestSearchWithAPIKey(t *testing.T) {
	p, fake, _ := newTestProvider(t, "good-key")
	results := search(t, p, "Never Gonna Give You Up [dQw4w9WgXcQ]")
	if len(results) != 1 {
		t.Fatalf("got %d results", len(results))
	}
	r := results[0]
	if r.GetProviderId() != video || r.GetTitle() != "Never Gonna Give You Up" || r.GetYear() != 2009 {
		t.Fatalf("result = %v", r)
	}
	if r.GetImageUrl() != "youtube://i.ytimg.com/vi/"+video+"/maxresdefault.jpg" {
		t.Fatalf("image = %q", r.GetImageUrl())
	}
	// A second search is answered from the cache.
	search(t, p, "Never Gonna Give You Up [dQw4w9WgXcQ]")
	if n := fake.apiCalls.Load(); n != 1 {
		t.Fatalf("API calls = %d, want 1", n)
	}
}

func TestSearchWithoutIDSpendsNothingOnceKeyChecked(t *testing.T) {
	p, fake, _ := newTestProvider(t, "good-key")
	for range 3 {
		if got := search(t, p, "The Matrix"); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	}
	// The first title search proves the key; the rest spend nothing.
	if n := fake.apiCalls.Load(); n != 1 {
		t.Fatalf("API calls = %d, want 1", n)
	}
}

func TestBadKeyFailsConnectionCheck(t *testing.T) {
	p, _, _ := newTestProvider(t, "wrong-key")
	if _, err := p.Search(context.Background(), &pluginv1.SearchMetadataRequest{Query: "The Matrix", ItemType: itemTypeMovie}); err == nil {
		t.Fatal("want an error for a refused key")
	}
}

func TestSearchWithoutKeyUsesOEmbed(t *testing.T) {
	p, fake, _ := newTestProvider(t, "")
	results := search(t, p, "Rick {yt-dQw4w9WgXcQ}")
	if len(results) != 1 || results[0].GetTitle() != "Never Gonna Give You Up" {
		t.Fatalf("results = %v", results)
	}
	if results[0].GetImageUrl() != "" {
		// The fake serves thumbnails from its own host, which is not a
		// YouTube host, so no image path is stored.
		t.Fatalf("image = %q", results[0].GetImageUrl())
	}
	if n := fake.apiCalls.Load(); n != 0 {
		t.Fatalf("API calls = %d, want 0", n)
	}
	if got := search(t, p, "Gone [aaaaaaaaaa1]"); len(got) != 0 {
		t.Fatalf("unknown video gave %v", got)
	}
}

func TestOEmbedThumbnailFallsBack(t *testing.T) {
	_, _, base := newTestProvider(t, "")
	c := youtube.New("")
	c.OEmbedURL, c.ThumbURL = base+"/oembed", base+"/vi/"
	v, err := c.Video(context.Background(), oldVideo)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(v.Thumbnail.URL, "/mqdefault.jpg") {
		t.Fatalf("thumbnail = %q", v.Thumbnail.URL)
	}
	v, err = c.Video(context.Background(), video)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(v.Thumbnail.URL, "/maxresdefault.jpg") {
		t.Fatalf("thumbnail = %q", v.Thumbnail.URL)
	}
}

func TestGetMetadata(t *testing.T) {
	p, _, _ := newTestProvider(t, "good-key")
	resp, err := p.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{ProviderId: video, ItemType: itemTypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	item := resp.GetItem()
	if item.GetTitle() != "Never Gonna Give You Up" || item.GetOverview() != "The official video." ||
		item.GetReleaseDate() != "2009-10-25" || item.GetRuntime() != 4 ||
		len(item.GetGenres()) != 1 || item.GetGenres()[0] != "Music" ||
		len(item.GetStudios()) != 1 || item.GetStudios()[0] != "Rick Astley" ||
		item.GetPosterPath() == "" || item.GetBackdropPath() != item.GetPosterPath() {
		t.Fatalf("item = %v", item)
	}
	if got := item.GetProviderIds().AsMap()[CapabilityID]; got != video {
		t.Fatalf("provider ids = %v", item.GetProviderIds())
	}
}

func TestGetImages(t *testing.T) {
	p, _, _ := newTestProvider(t, "good-key")
	resp, err := p.GetImages(context.Background(), &pluginv1.GetImagesRequest{ProviderId: video, ItemType: itemTypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetImages()) != 2 || resp.GetImages()[0].GetKind() != "poster" || resp.GetImages()[1].GetKind() != "backdrop" {
		t.Fatalf("images = %v", resp.GetImages())
	}
}

func TestResolveImage(t *testing.T) {
	cases := map[string]string{
		"youtube://i.ytimg.com/vi/" + video + "/maxresdefault.jpg": "https://i.ytimg.com/vi/" + video + "/maxresdefault.jpg",
		"youtube://img.youtube.com/vi/" + video + "/0.jpg":         "https://img.youtube.com/vi/" + video + "/0.jpg",
		"youtube://evil.example.com/x.jpg":                         "",
		"youtube://i.ytimg.com":                                    "",
	}
	for path, want := range cases {
		if got := resolveImage(path); got != want {
			t.Errorf("resolveImage(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestIgnoresNonMovies(t *testing.T) {
	p, fake, _ := newTestProvider(t, "good-key")
	resp, err := p.Search(context.Background(), &pluginv1.SearchMetadataRequest{Query: "x [dQw4w9WgXcQ]", ItemType: "series"})
	if err != nil || len(resp.GetResults()) != 0 || fake.apiCalls.Load() != 0 {
		t.Fatalf("resp=%v err=%v calls=%d", resp, err, fake.apiCalls.Load())
	}
}
