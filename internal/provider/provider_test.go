package provider

import (
	"context"
	"encoding/json"
	"fmt"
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
	video     = "dQw4w9WgXcQ"
	oldVideo  = "oHg5SJYRHA0" // has no maxres thumbnail
	channel   = "UCuAXFkgsw1L7xaCfnd5JJOw"
	kidsChan  = "UCkidskidskidskidskidsAA"
	handle    = "@RickAstleyYT"
	kidsVideo = "kidsVideo01"
	adultVid  = "adultVideo1"
)

type fakeVideo struct {
	id, title, published, channelID string
	madeForKids, ageRestricted      bool
}

// channelUploads are the fake channel's 120 uploads, newest first as YouTube
// lists them: 2008-01-01 onward, one a day, plus a second upload on the last
// day.
func channelUploads() []fakeVideo {
	start := time.Date(2008, 12, 1, 12, 0, 0, 0, time.UTC)
	var out []fakeVideo
	for i := range 119 {
		day := start.AddDate(0, 0, i)
		out = append(out, fakeVideo{id: fmt.Sprintf("vid%08d", i), title: fmt.Sprintf("Upload %d", i), published: day.Format(time.RFC3339), channelID: channel})
	}
	last := start.AddDate(0, 0, 118).Add(time.Hour)
	out = append(out, fakeVideo{id: "vidsameday1", title: "Same day", published: last.Format(time.RFC3339), channelID: channel})
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// fakeYouTube serves the Data API, oEmbed and thumbnail HEADs, and counts
// Data API requests.
type fakeYouTube struct {
	apiCalls atomic.Int32
	key      string
	videos   map[string]fakeVideo
	uploads  []fakeVideo
}

func newFake() *fakeYouTube {
	f := &fakeYouTube{key: "good-key", videos: map[string]fakeVideo{}, uploads: channelUploads()}
	for _, v := range []fakeVideo{
		{id: video, title: "Never Gonna Give You Up", published: "2009-10-25T06:57:33Z", channelID: channel},
		{id: kidsVideo, title: "Bluey", published: "2020-01-01T00:00:00Z", channelID: kidsChan, madeForKids: true},
		{id: adultVid, title: "Grim", published: "2020-01-01T00:00:00Z", channelID: kidsChan, madeForKids: true, ageRestricted: true},
	} {
		f.videos[v.id] = v
	}
	for _, v := range f.uploads {
		f.videos[v.id] = v
	}
	return f
}

func (f *fakeYouTube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	if strings.HasPrefix(r.URL.Path, "/api/") {
		f.apiCalls.Add(1)
		if q.Get("key") != f.key {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	switch r.URL.Path {
	case "/api/videos":
		var items []any
		for _, id := range strings.Split(q.Get("id"), ",") {
			v, ok := f.videos[id]
			if !ok {
				continue
			}
			rating := map[string]any{}
			if v.ageRestricted {
				rating["ytRating"] = "ytAgeRestricted"
			}
			items = append(items, map[string]any{
				"id": v.id,
				"snippet": map[string]any{
					"title": v.title, "description": "About " + v.title, "channelId": v.channelID,
					"channelTitle": "Rick Astley", "publishedAt": v.published, "categoryId": "10",
					"thumbnails": map[string]any{
						"high":   map[string]any{"url": "https://i.ytimg.com/vi/" + v.id + "/hqdefault.jpg", "width": 480, "height": 360},
						"maxres": map[string]any{"url": "https://i.ytimg.com/vi/" + v.id + "/maxresdefault.jpg", "width": 1280, "height": 720},
					},
				},
				"contentDetails": map[string]any{"duration": "PT3M33S", "contentRating": rating},
				"status":         map[string]any{"madeForKids": v.madeForKids},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case "/api/channels":
		id := q.Get("id")
		if h := q.Get("forHandle"); h == handle || h == "@Rick.Astley_YT" {
			id = channel
		}
		if id != channel && id != kidsChan {
			_ = json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{
			"id": id,
			"snippet": map[string]any{
				"title": "Rick Astley", "description": "Official channel.", "publishedAt": "2006-01-01T00:00:00Z",
				"thumbnails": map[string]any{"high": map[string]any{"url": "https://yt3.ggpht.com/avatar=s800", "width": 800, "height": 800}},
			},
			"brandingSettings": map[string]any{"image": map[string]any{"bannerExternalUrl": "https://yt3.googleusercontent.com/banner"}},
			"contentDetails":   map[string]any{"relatedPlaylists": map[string]any{"uploads": "UU" + id[2:]}},
			"status":           map[string]any{"madeForKids": id == kidsChan},
		}}})
	case "/api/playlistItems":
		start := 0
		if tok := q.Get("pageToken"); tok != "" {
			_, _ = fmt.Sscan(tok, &start)
		}
		var items []any
		uploads := f.uploads
		if q.Get("playlistId") != "UU"+channel[2:] {
			uploads = nil
		}
		end := min(start+youtube.MaxBatch, len(uploads))
		for _, v := range uploads[start:end] {
			items = append(items, map[string]any{"contentDetails": map[string]any{"videoId": v.id}})
		}
		body := map[string]any{"items": items}
		if end < len(uploads) {
			body["nextPageToken"] = fmt.Sprint(end)
		}
		_ = json.NewEncoder(w).Encode(body)
	case "/oembed":
		switch {
		case strings.HasSuffix(q.Get("url"), video):
			_ = json.NewEncoder(w).Encode(map[string]string{"title": "Never Gonna Give You Up", "author_name": "Rick Astley"})
		case strings.HasSuffix(q.Get("url"), oldVideo):
			_ = json.NewEncoder(w).Encode(map[string]string{"title": "Old video", "author_name": "Someone"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	case "/vi/" + video + "/maxresdefault.jpg":
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestProvider(t *testing.T, settings map[string]any) (*Provider, *fakeYouTube, string) {
	t.Helper()
	fake := newFake()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.newClient = func(apiKey string) *youtube.Client {
		c := youtube.New(apiKey)
		c.HTTP = srv.Client()
		c.APIURL = srv.URL + "/api/"
		c.OEmbedURL = srv.URL + "/oembed"
		c.ThumbURL = srv.URL + "/vi/"
		return c
	}
	if settings != nil {
		value, err := structpb.NewStruct(settings)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Configure(context.Background(), []*pluginv1.ConfigEntry{{Key: keyYouTube, Value: value}}); err != nil {
			t.Fatal(err)
		}
	}
	return p, fake, srv.URL
}

func withKey(extra map[string]any) map[string]any {
	out := map[string]any{fieldAPIKey: "good-key"}
	for k, v := range extra {
		out[k] = v
	}
	return out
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

func TestChannelRef(t *testing.T) {
	cases := map[string]string{
		"Rick Astley [UCuAXFkgsw1L7xaCfnd5JJOw]":                   channel,
		"Rick Astley {yt-UCuAXFkgsw1L7xaCfnd5JJOw}":                channel,
		"Rick Astley [@RickAstleyYT]":                              handle,
		"https://www.youtube.com/channel/UCuAXFkgsw1L7xaCfnd5JJOw": channel,
		"https://www.youtube.com/@RickAstleyYT/videos":             handle,
		"UCuAXFkgsw1L7xaCfnd5JJOw":                                 channel,
		"@RickAstleyYT":                                            handle,
		"Rick Astley":                                              "",
		"Breaking Bad":                                             "",
		"Some Show [UCtooShort]":                                   "",
	}
	for in, want := range cases {
		if got := ChannelRef(in); got != want {
			t.Errorf("ChannelRef(%q) = %q, want %q", in, got, want)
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

func search(t *testing.T, p *Provider, query, itemType string) []*pluginv1.ProviderSearchResult {
	t.Helper()
	resp, err := p.Search(context.Background(), &pluginv1.SearchMetadataRequest{Query: query, ItemType: itemType})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetResults()
}

func TestSearchVideoWithAPIKey(t *testing.T) {
	p, fake, _ := newTestProvider(t, withKey(nil))
	results := search(t, p, "Never Gonna Give You Up [dQw4w9WgXcQ]", itemTypeMovie)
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
	search(t, p, "Never Gonna Give You Up [dQw4w9WgXcQ]", itemTypeMovie)
	if n := fake.apiCalls.Load(); n != 1 {
		t.Fatalf("API calls = %d, want 1", n)
	}
}

func TestSearchWithoutIDSpendsNothingOnceKeyChecked(t *testing.T) {
	p, fake, _ := newTestProvider(t, withKey(nil))
	for range 3 {
		if got := search(t, p, "The Matrix", itemTypeMovie); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
		if got := search(t, p, "Breaking Bad", itemTypeSeries); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	}
	// The first title search proves the key; the rest spend nothing.
	if n := fake.apiCalls.Load(); n != 1 {
		t.Fatalf("API calls = %d, want 1", n)
	}
}

func TestBadKeyFailsConnectionCheck(t *testing.T) {
	p, _, _ := newTestProvider(t, map[string]any{fieldAPIKey: "wrong-key"})
	if _, err := p.Search(context.Background(), &pluginv1.SearchMetadataRequest{Query: "The Matrix", ItemType: itemTypeMovie}); err == nil {
		t.Fatal("want an error for a refused key")
	}
}

func TestSearchVideoWithoutKeyUsesOEmbed(t *testing.T) {
	p, fake, _ := newTestProvider(t, nil)
	results := search(t, p, "Rick {yt-dQw4w9WgXcQ}", itemTypeMovie)
	if len(results) != 1 || results[0].GetTitle() != "Never Gonna Give You Up" {
		t.Fatalf("results = %v", results)
	}
	if n := fake.apiCalls.Load(); n != 0 {
		t.Fatalf("API calls = %d, want 0", n)
	}
	if got := search(t, p, "Gone [aaaaaaaaaa1]", itemTypeMovie); len(got) != 0 {
		t.Fatalf("unknown video gave %v", got)
	}
	// Channels need a key.
	if got := search(t, p, "Rick Astley [UCuAXFkgsw1L7xaCfnd5JJOw]", itemTypeSeries); len(got) != 0 {
		t.Fatalf("keyless channel search gave %v", got)
	}
}

func TestOEmbedThumbnailFallsBack(t *testing.T) {
	_, _, base := newTestProvider(t, nil)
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

func videoMeta(t *testing.T, p *Provider, id string) *pluginv1.MetadataItem {
	t.Helper()
	resp, err := p.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{ProviderId: id, ItemType: itemTypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetItem()
}

func TestGetVideoMetadata(t *testing.T) {
	p, _, _ := newTestProvider(t, withKey(nil))
	item := videoMeta(t, p, video)
	if item.GetTitle() != "Never Gonna Give You Up" || item.GetOverview() != "About Never Gonna Give You Up" ||
		item.GetReleaseDate() != "2009-10-25" || item.GetRuntime() != 4 ||
		len(item.GetGenres()) != 1 || item.GetGenres()[0] != "Music" ||
		len(item.GetStudios()) != 1 || item.GetStudios()[0] != "Rick Astley" ||
		item.GetPosterPath() == "" || item.GetBackdropPath() != item.GetPosterPath() ||
		item.GetContentRating() != "" {
		t.Fatalf("item = %v", item)
	}
	if got := item.GetProviderIds().AsMap()[CapabilityID]; got != video {
		t.Fatalf("provider ids = %v", item.GetProviderIds())
	}
}

func TestVideoRatings(t *testing.T) {
	p, _, _ := newTestProvider(t, withKey(map[string]any{fieldDefaultRating: "TV-14"}))
	cases := map[string]string{
		video:     "TV-14", // neither flag: the default
		kidsVideo: ratingKids,
		adultVid:  ratingAdult, // age restriction wins over made for kids
	}
	for id, want := range cases {
		if got := videoMeta(t, p, id).GetContentRating(); got != want {
			t.Errorf("rating of %s = %q, want %q", id, got, want)
		}
	}

	// A channel on the kids' list rates its videos for everyone, whether
	// listed by ID or by handle.
	for _, ref := range []string{channel, handle, "https://www.youtube.com/@RickAstleyYT"} {
		p, _, _ := newTestProvider(t, withKey(map[string]any{fieldDefaultRating: "TV-14", fieldKidsChannels: "UCsomeoneelseentirely000\n" + ref}))
		if got := videoMeta(t, p, video).GetContentRating(); got != ratingKids {
			t.Errorf("kids' list %q: rating = %q, want %q", ref, got, ratingKids)
		}
	}
}

func TestGetImagesForVideo(t *testing.T) {
	p, _, _ := newTestProvider(t, withKey(nil))
	resp, err := p.GetImages(context.Background(), &pluginv1.GetImagesRequest{ProviderId: video, ItemType: itemTypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetImages()) != 2 || resp.GetImages()[0].GetKind() != "poster" || resp.GetImages()[1].GetKind() != "backdrop" {
		t.Fatalf("images = %v", resp.GetImages())
	}
}

func TestSearchChannel(t *testing.T) {
	p, _, _ := newTestProvider(t, withKey(nil))
	for _, query := range []string{"Rick Astley [UCuAXFkgsw1L7xaCfnd5JJOw]", "Rick Astley [@RickAstleyYT]"} {
		results := search(t, p, query, itemTypeSeries)
		if len(results) != 1 || results[0].GetProviderId() != channel || results[0].GetTitle() != "Rick Astley" ||
			results[0].GetItemType() != itemTypeSeries || results[0].GetImageUrl() != "youtube://yt3.ggpht.com/avatar=s800" {
			t.Fatalf("%q: results = %v", query, results)
		}
	}
	if got := search(t, p, "Nobody [UCnobodynobodynobodynoBO]", itemTypeSeries); len(got) != 0 {
		t.Fatalf("unknown channel gave %v", got)
	}
}

func TestHandleWithSpacesResolves(t *testing.T) {
	p, _, _ := newTestProvider(t, withKey(nil))
	// "@Rick.Astley_YT" as Silo passes it: both '.' and '_' became spaces.
	results := search(t, p, "@Rick Astley YT", itemTypeSeries)
	if len(results) != 1 || results[0].GetProviderId() != channel {
		t.Fatalf("results = %v", results)
	}
}

func TestHandleCandidates(t *testing.T) {
	got := handleCandidates("@a b c")
	want := []string{"@a_b_c", "@a_b.c", "@a.b_c", "@a.b.c"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

func TestChannelSeasonsByYear(t *testing.T) {
	p, fake, _ := newTestProvider(t, withKey(map[string]any{fieldDefaultRating: "TV-PG", fieldSeasonsByYear: true}))
	ctx := context.Background()

	meta, err := p.GetMetadata(ctx, &pluginv1.GetMetadataRequest{ProviderId: channel, ItemType: itemTypeSeries})
	if err != nil {
		t.Fatal(err)
	}
	item := meta.GetItem()
	// 120 uploads from 1 Dec 2008: 31 in 2008, 89 in 2009.
	if item.GetTitle() != "Rick Astley" || item.GetSeasonCount() != 2 || item.GetFirstAirDate() != "2008-12-01" ||
		item.GetLastAirDate() != "2009-03-29" || item.GetYear() != 2008 || item.GetContentRating() != "TV-PG" ||
		item.GetPosterPath() != "youtube://yt3.ggpht.com/avatar=s800" || item.GetBackdropPath() != "youtube://yt3.googleusercontent.com/banner" {
		t.Fatalf("item = %v", item)
	}
	// 1 channel + 3 playlist pages + 3 video batches.
	if n := fake.apiCalls.Load(); n != 7 {
		t.Fatalf("API calls = %d, want 7", n)
	}

	seasons, err := p.GetSeasons(ctx, &pluginv1.GetSeasonsRequest{SeriesProviderId: channel})
	if err != nil {
		t.Fatal(err)
	}
	if len(seasons.GetSeasons()) != 2 || seasons.GetSeasons()[0].GetSeasonNumber() != 2008 ||
		seasons.GetSeasons()[1].GetSeasonNumber() != 2009 || seasons.GetSeasons()[1].GetAirDate() != "2009-01-01" {
		t.Fatalf("seasons = %v", seasons.GetSeasons())
	}

	episodes, err := p.GetEpisodes(ctx, &pluginv1.GetEpisodesRequest{SeriesProviderId: channel, SeasonNumber: 2009})
	if err != nil {
		t.Fatal(err)
	}
	eps := episodes.GetEpisodes()
	if len(eps) != 89 {
		t.Fatalf("2009 has %d episodes, want 89", len(eps))
	}
	first, last, sameDay := eps[0], eps[len(eps)-2], eps[len(eps)-1]
	if first.GetEpisodeNumber() != 10101 || first.GetAirDate() != "2009-01-01" || first.GetTitle() != "Upload 31" ||
		first.GetProviderIds().AsMap()[CapabilityID] != first.GetProviderId() || first.GetStillPath() == "" {
		t.Fatalf("first = %v", first)
	}
	if last.GetEpisodeNumber() != 32901 || sameDay.GetEpisodeNumber() != 32902 || sameDay.GetTitle() != "Same day" {
		t.Fatalf("last two = %v, %v", last, sameDay)
	}
	// Seasons and episodes come from the cached library.
	if n := fake.apiCalls.Load(); n != 7 {
		t.Fatalf("API calls = %d, want 7", n)
	}

	images, err := p.GetImages(ctx, &pluginv1.GetImagesRequest{ProviderId: channel, ItemType: itemTypeSeries})
	if err != nil {
		t.Fatal(err)
	}
	if len(images.GetImages()) != 2 {
		t.Fatalf("channel images = %v", images.GetImages())
	}
}

func TestChannelSingleSeason(t *testing.T) {
	p, _, _ := newTestProvider(t, withKey(nil))
	ctx := context.Background()

	meta, err := p.GetMetadata(ctx, &pluginv1.GetMetadataRequest{ProviderId: channel, ItemType: itemTypeSeries})
	if err != nil {
		t.Fatal(err)
	}
	item := meta.GetItem()
	if item.GetSeasonCount() != 1 || item.GetMetadata().AsMap()["episode_labels"] != "air_date" {
		t.Fatalf("item = %v", item)
	}

	seasons, err := p.GetSeasons(ctx, &pluginv1.GetSeasonsRequest{SeriesProviderId: channel})
	if err != nil {
		t.Fatal(err)
	}
	if len(seasons.GetSeasons()) != 1 || seasons.GetSeasons()[0].GetSeasonNumber() != 1 {
		t.Fatalf("seasons = %v", seasons.GetSeasons())
	}

	episodes, err := p.GetEpisodes(ctx, &pluginv1.GetEpisodesRequest{SeriesProviderId: channel, SeasonNumber: 1})
	if err != nil {
		t.Fatal(err)
	}
	eps := episodes.GetEpisodes()
	if len(eps) != 120 {
		t.Fatalf("got %d episodes, want 120", len(eps))
	}
	// Oldest first, numbers rising and unique, the two same-day uploads one
	// apart.
	seen := map[int32]bool{}
	for i, ep := range eps {
		if ep.GetSeasonNumber() != 1 || seen[ep.GetEpisodeNumber()] || ep.GetEpisodeNumber() >= 1000000 {
			t.Fatalf("episode %d = %v", i, ep)
		}
		seen[ep.GetEpisodeNumber()] = true
		if i > 0 && ep.GetEpisodeNumber() <= eps[i-1].GetEpisodeNumber() {
			t.Fatalf("episode %d numbered %d after %d", i, ep.GetEpisodeNumber(), eps[i-1].GetEpisodeNumber())
		}
	}
	if eps[0].GetAirDate() != "2008-12-01" || eps[len(eps)-1].GetTitle() != "Same day" ||
		eps[len(eps)-1].GetEpisodeNumber() != eps[len(eps)-2].GetEpisodeNumber()+1 {
		t.Fatalf("first %v, last %v", eps[0], eps[len(eps)-1])
	}
	// A season that does not exist is empty.
	if none, _ := p.GetEpisodes(ctx, &pluginv1.GetEpisodesRequest{SeriesProviderId: channel, SeasonNumber: 2009}); len(none.GetEpisodes()) != 0 {
		t.Fatalf("season 2009 = %v", none.GetEpisodes())
	}
}

func TestKidsChannelRating(t *testing.T) {
	p, _, _ := newTestProvider(t, withKey(map[string]any{fieldDefaultRating: "TV-14"}))
	// The fake marks kidsChan made for kids.
	meta, err := p.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{ProviderId: kidsChan, ItemType: itemTypeSeries})
	if err != nil {
		t.Fatal(err)
	}
	if got := meta.GetItem().GetContentRating(); got != ratingKids {
		t.Fatalf("rating = %q, want %q", got, ratingKids)
	}
}

func TestResolveImage(t *testing.T) {
	cases := map[string]string{
		"youtube://i.ytimg.com/vi/" + video + "/maxresdefault.jpg": "https://i.ytimg.com/vi/" + video + "/maxresdefault.jpg",
		"youtube://img.youtube.com/vi/" + video + "/0.jpg":         "https://img.youtube.com/vi/" + video + "/0.jpg",
		"youtube://yt3.ggpht.com/avatar=s800":                      "https://yt3.ggpht.com/avatar=s800",
		"youtube://evil.example.com/x.jpg":                         "",
		"youtube://i.ytimg.com":                                    "",
	}
	for path, want := range cases {
		if got := resolveImage(path); got != want {
			t.Errorf("resolveImage(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestIgnoresOtherTypes(t *testing.T) {
	p, fake, _ := newTestProvider(t, withKey(nil))
	resp, err := p.Search(context.Background(), &pluginv1.SearchMetadataRequest{Query: "x [dQw4w9WgXcQ]", ItemType: "audiobook"})
	if err != nil || len(resp.GetResults()) != 0 || fake.apiCalls.Load() != 0 {
		t.Fatalf("resp=%v err=%v calls=%d", resp, err, fake.apiCalls.Load())
	}
}

func TestParseConfigKidsChannels(t *testing.T) {
	value, _ := structpb.NewStruct(map[string]any{fieldKidsChannels: " UCuAXFkgsw1L7xaCfnd5JJOw \n\n@Bluey, not a channel\r\nhttps://www.youtube.com/@CoComelon"})
	cfg, err := ParseConfig([]*pluginv1.ConfigEntry{{Key: keyYouTube, Value: value}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{channel, "@Bluey", "@CoComelon"}
	if strings.Join(cfg.KidsChannels, " ") != strings.Join(want, " ") {
		t.Fatalf("kids channels = %v, want %v", cfg.KidsChannels, want)
	}
}
