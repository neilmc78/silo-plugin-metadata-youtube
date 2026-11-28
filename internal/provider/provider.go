// Package provider implements Silo's metadata_provider.v1 capability for
// downloaded YouTube videos and channels.
//
// Silo hands a metadata source the title it parsed from the file or folder
// name, not the path. In a movie library each file is one video, found by the
// video ID in its name ("Title [dQw4w9WgXcQ].mp4", yt-dlp's default). In a TV
// library each folder is one channel, found by the channel ID or handle in
// its name ("Rick Astley [UCuAXFkgsw1L7xaCfnd5JJOw]"); its uploads are the
// episodes, in one season or one per year, matched to files by upload date. A title
// with no ID costs nothing.
package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/neilmc78/silo-plugin-metadata-youtube/internal/youtube"
)

// CapabilityID is the metadata_provider.v1 capability id in manifest.json.
// Silo stores the provider's own ID under this key: the video ID for a video
// or episode, the channel ID for a channel.
const CapabilityID = "youtube"

// Global config key and fields. They must match manifest.json.
const (
	keyYouTube         = "youtube"
	fieldAPIKey        = "api_key"
	fieldDailyLimit    = "daily_limit"
	fieldDefaultRating = "default_rating"
	fieldKidsChannels  = "kids_channels"
	fieldSeasonsByYear = "seasons_by_year"
)

const (
	defaultDailyLimit = 9000
	cacheTTL          = 24 * time.Hour
	itemTypeMovie     = "movie"
	itemTypeSeries    = "series"
)

var (
	videoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	// A watch, short or share link.
	linkPattern = regexp.MustCompile(`(?:youtube\.com/(?:watch\?(?:[^\s]*&)?v=|shorts/|embed/|live/)|youtu\.be/)([A-Za-z0-9_-]{11})`)
	// A {yt-ID}, [youtube-ID] or (yt=ID) tag. Silo turns underscores in file
	// names into spaces before a source sees them, so a space inside an ID
	// stands for '_'.
	tagPattern = regexp.MustCompile(`(?i)[{\[(]\s*(?:yt|youtube)(?:id)?[-=]([A-Za-z0-9_ -]{11})[})\]]`)
	// yt-dlp's default file name ends in " [ID]".
	trailingIDPattern = regexp.MustCompile(`\[([A-Za-z0-9_ -]{11})\]\s*$`)
	// A bare ID pasted into the Match dialog. It must hold a digit, '-' or
	// '_', so an ordinary 11-letter word is not taken for one.
	bareIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]*[0-9_-][A-Za-z0-9_-]*$`)
)

// VideoID finds a video ID in a search query, or returns "".
func VideoID(query string) string {
	query = strings.TrimSpace(query)
	if m := linkPattern.FindStringSubmatch(query); m != nil {
		return m[1]
	}
	for _, re := range []*regexp.Regexp{tagPattern, trailingIDPattern} {
		if m := re.FindStringSubmatch(query); m != nil {
			if id := strings.ReplaceAll(m[1], " ", "_"); videoIDPattern.MatchString(id) {
				return id
			}
		}
	}
	if videoIDPattern.MatchString(query) && bareIDPattern.MatchString(query) {
		return query
	}
	return ""
}

// errBudgetSpent means the daily request budget is used up.
var errBudgetSpent = errors.New("youtube daily request budget used up; lookups resume tomorrow (UTC)")

// Config is the plugin's parsed configuration.
type Config struct {
	APIKey     string
	DailyLimit int
	// DefaultRating is the content rating of videos and channels that are
	// neither made for kids nor age-restricted. Empty leaves them unrated.
	DefaultRating string
	// KidsChannels are channel IDs ("UC…") and handles ("@name") whose
	// videos count as made for kids.
	KidsChannels []string
	// SeasonsByYear splits a channel into one season per year of uploads
	// instead of one season holding them all.
	SeasonsByYear bool
}

// ParseConfig reads Configure entries. Missing values take their defaults;
// it fails only on values of the wrong type.
func ParseConfig(entries []*pluginv1.ConfigEntry) (Config, error) {
	cfg := Config{DailyLimit: defaultDailyLimit}
	for _, entry := range entries {
		if entry.GetKey() != keyYouTube {
			continue
		}
		values := entry.GetValue().AsMap()
		text := func(field string) (string, error) {
			raw, ok := values[field]
			if !ok || raw == nil {
				return "", nil
			}
			s, ok := raw.(string)
			if !ok {
				return "", fmt.Errorf("%s.%s must be a string", keyYouTube, field)
			}
			return strings.TrimSpace(s), nil
		}
		var err error
		if cfg.APIKey, err = text(fieldAPIKey); err != nil {
			return Config{}, err
		}
		if cfg.DefaultRating, err = text(fieldDefaultRating); err != nil {
			return Config{}, err
		}
		kids, err := text(fieldKidsChannels)
		if err != nil {
			return Config{}, err
		}
		cfg.KidsChannels = parseChannelList(kids)
		if raw, ok := values[fieldSeasonsByYear]; ok && raw != nil {
			b, ok := raw.(bool)
			if !ok {
				return Config{}, fmt.Errorf("%s.%s must be a boolean", keyYouTube, fieldSeasonsByYear)
			}
			cfg.SeasonsByYear = b
		}
		if raw, ok := values[fieldDailyLimit]; ok && raw != nil {
			n, ok := raw.(float64)
			if !ok {
				return Config{}, fmt.Errorf("%s.%s must be a number", keyYouTube, fieldDailyLimit)
			}
			if n > 0 {
				cfg.DailyLimit = int(n)
			}
		}
	}
	return cfg, nil
}

// parseChannelList reads one channel per line or comma: an ID, a handle, or
// a channel link.
func parseChannelList(s string) []string {
	var out []string
	for _, field := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == ',' || r == '\r' }) {
		if ref := ChannelRef(field); ref != "" {
			out = append(out, ref)
		}
	}
	return out
}

type cacheEntry struct {
	video    youtube.Video
	notFound bool
	at       time.Time
}

// Provider serves MetadataProvider.
type Provider struct {
	pluginv1.UnimplementedMetadataProviderServer

	logger    *slog.Logger
	newClient func(apiKey string) *youtube.Client
	now       func() time.Time

	mu       sync.Mutex
	cfg      Config
	cache    map[string]cacheEntry
	day      string
	spent    int
	warnedAt string
	// keyChecked records that YouTube accepted the configured key. Settings
	// changes restart the plugin, so it resets with a new key.
	keyChecked  bool
	keyFailedAt time.Time

	// channels caches channel libraries by channel ID, and handles maps
	// handles to channel IDs ("" for a handle YouTube does not know).
	channels map[string]*channelLibrary
	handles  map[string]string
	// buildMu lets one channel library build at a time, so Silo asking for a
	// channel's seasons and episodes at once does not list it twice.
	buildMu sync.Mutex
}

var _ pluginv1.MetadataProviderServer = (*Provider)(nil)

// New returns a provider that talks to the real YouTube endpoints.
func New(logger *slog.Logger) *Provider {
	return &Provider{
		logger:    logger,
		newClient: youtube.New,
		now:       time.Now,
		cfg:       Config{DailyLimit: defaultDailyLimit},
		cache:     map[string]cacheEntry{},
		channels:  map[string]*channelLibrary{},
		handles:   map[string]string{},
	}
}

// Configure stores whatever settings arrive.
func (p *Provider) Configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	cfg, err := ParseConfig(entries)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()
	return nil
}

func (p *Provider) config() Config {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg
}

// spend takes one request from today's budget. Only Data API requests count:
// oEmbed has no quota.
func (p *Provider) spend() (Config, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg := p.cfg
	if cfg.APIKey == "" {
		return cfg, nil
	}
	today := p.now().UTC().Format(time.DateOnly)
	if p.day != today {
		p.day, p.spent = today, 0
	}
	if p.spent >= cfg.DailyLimit {
		if p.warnedAt != today {
			p.warnedAt = today
			p.logger.Warn("youtube daily request budget used up", "limit", cfg.DailyLimit)
		}
		return cfg, errBudgetSpent
	}
	p.spent++
	return cfg, nil
}

// client spends one request and returns a client for it.
func (p *Provider) client() (*youtube.Client, error) {
	cfg, err := p.spend()
	if err != nil {
		return nil, err
	}
	return p.newClient(cfg.APIKey), nil
}

// lookup loads a video through the cache.
func (p *Provider) lookup(ctx context.Context, id string) (youtube.Video, error) {
	p.mu.Lock()
	entry, ok := p.cache[id]
	p.mu.Unlock()
	if ok && p.now().Sub(entry.at) < cacheTTL {
		if entry.notFound {
			return youtube.Video{}, youtube.ErrNotFound
		}
		return entry.video, nil
	}
	c, err := p.client()
	if err != nil {
		return youtube.Video{}, err
	}
	video, err := c.Video(ctx, id)
	if err != nil && !errors.Is(err, youtube.ErrNotFound) {
		return youtube.Video{}, err
	}
	p.remember(video, id, err != nil)
	return video, err
}

func (p *Provider) remember(video youtube.Video, id string, notFound bool) {
	p.mu.Lock()
	p.cache[id] = cacheEntry{video: video, notFound: notFound, at: p.now()}
	p.mu.Unlock()
}

// keyCheckID is the video looked up to prove the API key works.
const keyCheckID = "dQw4w9WgXcQ"

// checkKey proves the API key once per process. Silo's connection check sends
// a title search with no ID, which otherwise costs nothing, so without this a
// bad key would pass the check. With no key there is nothing to prove.
func (p *Provider) checkKey(ctx context.Context) error {
	p.mu.Lock()
	checked, key, failedAt := p.keyChecked, p.cfg.APIKey, p.keyFailedAt
	p.mu.Unlock()
	if checked || key == "" {
		return nil
	}
	if !failedAt.IsZero() && p.now().Sub(failedAt) < time.Hour {
		return youtube.ErrUnauthorized
	}
	if _, err := p.lookup(ctx, keyCheckID); err != nil && !errors.Is(err, youtube.ErrNotFound) {
		if errors.Is(err, youtube.ErrUnauthorized) {
			p.mu.Lock()
			p.keyFailedAt = p.now()
			p.mu.Unlock()
		}
		return err
	}
	p.mu.Lock()
	p.keyChecked = true
	p.mu.Unlock()
	return nil
}

// Search answers a match search: a video in a movie library, a channel in a
// TV library.
func (p *Provider) Search(ctx context.Context, req *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	switch req.GetItemType() {
	case itemTypeMovie:
		return p.searchVideo(ctx, req)
	case itemTypeSeries:
		return p.searchChannel(ctx, req)
	}
	return &pluginv1.SearchMetadataResponse{}, nil
}

func (p *Provider) searchVideo(ctx context.Context, req *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	resp := &pluginv1.SearchMetadataResponse{}
	id := stringMap(req.GetProviderIds())[CapabilityID]
	if !videoIDPattern.MatchString(id) {
		id = VideoID(req.GetQuery())
	}
	if id == "" {
		if err := p.checkKey(ctx); err != nil && !errors.Is(err, errBudgetSpent) {
			return nil, err
		}
		return resp, nil
	}
	video, err := p.lookup(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) || errors.Is(err, errBudgetSpent) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	ids, err := providerIDs(id)
	if err != nil {
		return nil, err
	}
	resp.Results = append(resp.Results, &pluginv1.ProviderSearchResult{
		ProviderId:  id,
		ItemType:    itemTypeMovie,
		Title:       video.Title,
		Year:        int32(yearOf(video.Published)),
		Overview:    video.Description,
		ProviderIds: ids,
		ImageUrl:    imagePath(video.Thumbnail.URL),
	})
	return resp, nil
}

// requestedVideoID is the video ID of a GetMetadata or GetImages request.
func requestedVideoID(providerID string, ids *structpb.Struct) string {
	if providerID == "" {
		providerID = stringMap(ids)[CapabilityID]
	}
	if !videoIDPattern.MatchString(providerID) {
		return ""
	}
	return providerID
}

// GetMetadata loads a video or channel Silo matched through this provider.
func (p *Provider) GetMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	switch req.GetItemType() {
	case itemTypeMovie:
		return p.videoMetadata(ctx, req)
	case itemTypeSeries:
		return p.channelMetadata(ctx, req)
	}
	return &pluginv1.GetMetadataResponse{}, nil
}

func (p *Provider) videoMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	id := requestedVideoID(req.GetProviderId(), req.GetProviderIds())
	if id == "" {
		return &pluginv1.GetMetadataResponse{}, nil
	}
	video, err := p.lookup(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) {
		return &pluginv1.GetMetadataResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	rating, err := p.videoRating(ctx, video)
	if err != nil {
		return nil, err
	}
	item, err := videoItem(id, video, rating)
	if err != nil {
		return nil, err
	}
	return &pluginv1.GetMetadataResponse{Item: item}, nil
}

// GetImages offers a video's thumbnail as both poster and backdrop, and a
// channel's avatar and banner.
func (p *Provider) GetImages(ctx context.Context, req *pluginv1.GetImagesRequest) (*pluginv1.GetImagesResponse, error) {
	resp := &pluginv1.GetImagesResponse{}
	if req.SeasonNumber != nil {
		return resp, nil
	}
	switch req.GetItemType() {
	case itemTypeSeries:
		return p.channelImages(ctx, req)
	case itemTypeMovie:
	default:
		return resp, nil
	}
	id := requestedVideoID(req.GetProviderId(), req.GetProviderIds())
	if id == "" {
		return resp, nil
	}
	video, err := p.lookup(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	thumb := video.Thumbnail
	if path := imagePath(thumb.URL); path != "" {
		for _, kind := range []string{"poster", "backdrop"} {
			resp.Images = append(resp.Images, &pluginv1.ImageRecord{
				Kind: kind, Url: path, Width: int32(thumb.Width), Height: int32(thumb.Height),
			})
		}
	}
	return resp, nil
}

func providerIDs(id string) (*structpb.Struct, error) {
	return structpb.NewStruct(map[string]any{CapabilityID: id})
}

func yearOf(t time.Time) int {
	if t.IsZero() {
		return 0
	}
	return t.UTC().Year()
}

func dateOf(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	// yt-dlp's upload_date is the UTC date too, so file names agree.
	return t.UTC().Format(time.DateOnly)
}

// runtimeMinutes rounds up, so a 40-second short does not show as 0 minutes.
func runtimeMinutes(d time.Duration) int32 {
	if d <= 0 {
		return 0
	}
	return int32((d + time.Minute - 1) / time.Minute)
}

func videoItem(id string, v youtube.Video, rating string) (*pluginv1.MetadataItem, error) {
	ids, err := providerIDs(id)
	if err != nil {
		return nil, err
	}
	path := imagePath(v.Thumbnail.URL)
	item := &pluginv1.MetadataItem{
		ProviderId:    id,
		ItemType:      itemTypeMovie,
		Title:         v.Title,
		Year:          int32(yearOf(v.Published)),
		Overview:      v.Description,
		ProviderIds:   ids,
		PosterPath:    path,
		BackdropPath:  path,
		ReleaseDate:   dateOf(v.Published),
		Runtime:       runtimeMinutes(v.Duration),
		ContentRating: rating,
	}
	if v.Channel != "" {
		item.Studios = []string{v.Channel}
	}
	if name := youtube.Categories[v.CategoryID]; name != "" {
		item.Genres = []string{name}
	}
	return item, nil
}

func stringMap(s *structpb.Struct) map[string]string {
	out := map[string]string{}
	for k, v := range s.AsMap() {
		if text, ok := v.(string); ok {
			out[k] = text
		}
	}
	return out
}

// Silo stores plugin artwork as "<capability>://<path>" and asks the plugin
// that owns the scheme to turn a path back into an address
// (ResolveImageURL). Images therefore travel as "youtube://<host>/<path>" and
// resolve to https on that host.
const imageScheme = CapabilityID + "://"

// imageHosts serve video thumbnails (ytimg, youtube) and channel avatars and
// banners (ggpht, googleusercontent).
var imageHosts = map[string]bool{
	"i.ytimg.com":               true,
	"img.youtube.com":           true,
	"yt3.ggpht.com":             true,
	"yt3.googleusercontent.com": true,
}

// imagePath turns an image URL into the path Silo stores.
func imagePath(raw string) string {
	rest := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(raw), "https://"), "http://")
	host, _, ok := strings.Cut(rest, "/")
	if !ok || !imageHosts[strings.ToLower(host)] {
		return ""
	}
	return imageScheme + rest
}

// resolveImage turns a stored path back into an address. YouTube serves one
// size per address, so the variant is ignored.
func resolveImage(path string) string {
	rest := strings.TrimPrefix(strings.TrimSpace(path), imageScheme)
	host, _, ok := strings.Cut(rest, "/")
	if !ok || !imageHosts[strings.ToLower(host)] {
		return ""
	}
	return "https://" + rest
}

// ResolveImageURL turns one stored image path into an address.
func (p *Provider) ResolveImageURL(_ context.Context, req *pluginv1.ResolveImageURLRequest) (*pluginv1.ResolveImageURLResponse, error) {
	return &pluginv1.ResolveImageURLResponse{Url: resolveImage(req.GetPath())}, nil
}

// ResolveImageURLs turns stored image paths into addresses; a path that does
// not resolve is left out.
func (p *Provider) ResolveImageURLs(_ context.Context, req *pluginv1.ResolveImageURLsRequest) (*pluginv1.ResolveImageURLsResponse, error) {
	urls := make(map[string]string, len(req.GetPaths()))
	for _, path := range req.GetPaths() {
		if url := resolveImage(path); url != "" {
			urls[path] = url
		}
	}
	return &pluginv1.ResolveImageURLsResponse{Urls: urls}, nil
}
