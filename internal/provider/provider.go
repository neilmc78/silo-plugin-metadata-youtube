// Package provider implements Silo's metadata_provider.v1 capability for
// downloaded YouTube videos.
//
// Silo hands a metadata source the title it parsed from the file name, not
// the path. The provider finds the video's ID in that title, where yt-dlp's
// default file name already puts it ("Title [dQw4w9WgXcQ].mp4"), or in a
// {yt-…} tag or a pasted watch link. A title with no ID costs nothing.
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
// Silo stores the provider's own ID, the video ID, under this key.
const CapabilityID = "youtube"

// Global config key and fields. They must match manifest.json.
const (
	keyYouTube      = "youtube"
	fieldAPIKey     = "api_key"
	fieldDailyLimit = "daily_limit"
)

const (
	defaultDailyLimit = 9000
	cacheTTL          = 24 * time.Hour
	itemTypeMovie     = "movie"
)

var (
	videoIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	// A watch, short or share link.
	linkPattern = regexp.MustCompile(`(?:youtube\.com/(?:watch\?(?:[^\s]*&)?v=|shorts/|embed/|live/)|youtu\.be/)([A-Za-z0-9_-]{11})`)
	// A {yt-ID}, [youtube-ID] or (yt=ID) tag.
	tagPattern = regexp.MustCompile(`(?i)[{\[(]\s*(?:yt|youtube)(?:id)?[-=]([A-Za-z0-9_-]{11})\s*[})\]]`)
	// yt-dlp's default file name ends in " [ID]".
	trailingIDPattern = regexp.MustCompile(`\[([A-Za-z0-9_-]{11})\]\s*$`)
	// A bare ID pasted into the Match dialog. It must hold a digit, '-' or
	// '_', so an ordinary 11-letter word is not taken for one.
	bareIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]*[0-9_-][A-Za-z0-9_-]*$`)
)

// VideoID finds a video ID in a search query, or returns "".
func VideoID(query string) string {
	query = strings.TrimSpace(query)
	for _, re := range []*regexp.Regexp{linkPattern, tagPattern, trailingIDPattern} {
		if m := re.FindStringSubmatch(query); m != nil {
			return m[1]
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
		if raw, ok := values[fieldAPIKey]; ok && raw != nil {
			s, ok := raw.(string)
			if !ok {
				return Config{}, fmt.Errorf("%s.%s must be a string", keyYouTube, fieldAPIKey)
			}
			cfg.APIKey = strings.TrimSpace(s)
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
	cfg, err := p.spend()
	if err != nil {
		return youtube.Video{}, err
	}
	video, err := p.newClient(cfg.APIKey).Video(ctx, id)
	if err != nil && !errors.Is(err, youtube.ErrNotFound) {
		return youtube.Video{}, err
	}
	p.mu.Lock()
	p.cache[id] = cacheEntry{video: video, notFound: err != nil, at: p.now()}
	p.mu.Unlock()
	return video, err
}

// keyCheckID is the video looked up to prove the API key works.
const keyCheckID = "dQw4w9WgXcQ"

// checkKey proves the API key once per process. Silo's connection check sends
// a title search with no video ID, which otherwise costs nothing, so without
// this a bad key would pass the check. With no key there is nothing to prove.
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

// Search answers a match search for a video whose ID the query or the known
// provider IDs carry.
func (p *Provider) Search(ctx context.Context, req *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	resp := &pluginv1.SearchMetadataResponse{}
	if req.GetItemType() != itemTypeMovie {
		return resp, nil
	}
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
		Year:        int32(year(video)),
		Overview:    video.Description,
		ProviderIds: ids,
		ImageUrl:    imagePath(video.Thumbnail.URL),
	})
	return resp, nil
}

// requestedID is the video ID of a GetMetadata or GetImages request.
func requestedID(providerID string, ids *structpb.Struct) string {
	if providerID == "" {
		providerID = stringMap(ids)[CapabilityID]
	}
	if !videoIDPattern.MatchString(providerID) {
		return ""
	}
	return providerID
}

// GetMetadata loads a video Silo matched through this provider.
func (p *Provider) GetMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	id := requestedID(req.GetProviderId(), req.GetProviderIds())
	if req.GetItemType() != itemTypeMovie || id == "" {
		return &pluginv1.GetMetadataResponse{}, nil
	}
	video, err := p.lookup(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) {
		return &pluginv1.GetMetadataResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	item, err := metadataItem(id, video)
	if err != nil {
		return nil, err
	}
	return &pluginv1.GetMetadataResponse{Item: item}, nil
}

// GetImages offers the video's thumbnail as both poster and backdrop.
func (p *Provider) GetImages(ctx context.Context, req *pluginv1.GetImagesRequest) (*pluginv1.GetImagesResponse, error) {
	resp := &pluginv1.GetImagesResponse{}
	id := requestedID(req.GetProviderId(), req.GetProviderIds())
	if req.GetItemType() != itemTypeMovie || req.SeasonNumber != nil || id == "" {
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

func year(v youtube.Video) int {
	if v.Published.IsZero() {
		return 0
	}
	return v.Published.UTC().Year()
}

func metadataItem(id string, v youtube.Video) (*pluginv1.MetadataItem, error) {
	ids, err := providerIDs(id)
	if err != nil {
		return nil, err
	}
	path := imagePath(v.Thumbnail.URL)
	item := &pluginv1.MetadataItem{
		ProviderId:   id,
		ItemType:     itemTypeMovie,
		Title:        v.Title,
		Year:         int32(year(v)),
		Overview:     v.Description,
		ProviderIds:  ids,
		PosterPath:   path,
		BackdropPath: path,
	}
	if v.Channel != "" {
		item.Studios = []string{v.Channel}
	}
	if name := youtube.Categories[v.CategoryID]; name != "" {
		item.Genres = []string{name}
	}
	if !v.Published.IsZero() {
		item.ReleaseDate = v.Published.UTC().Format(time.DateOnly)
	}
	if v.Duration > 0 {
		// Round up, so a 40-second short does not show as 0 minutes.
		item.Runtime = int32((v.Duration + time.Minute - 1) / time.Minute)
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
// (ResolveImageURL). Thumbnails therefore travel as
// "youtube://i.ytimg.com/vi/<id>/<file>" and resolve to https on that host.
const imageScheme = CapabilityID + "://"

var thumbHosts = map[string]bool{"i.ytimg.com": true, "img.youtube.com": true}

// imagePath turns a thumbnail URL into the path Silo stores.
func imagePath(raw string) string {
	rest := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(raw), "https://"), "http://")
	host, _, ok := strings.Cut(rest, "/")
	if !ok || !thumbHosts[strings.ToLower(host)] {
		return ""
	}
	return imageScheme + rest
}

// resolveImage turns a stored path back into an address. YouTube serves one
// size per file name, so the variant is ignored.
func resolveImage(path string) string {
	rest := strings.TrimPrefix(strings.TrimSpace(path), imageScheme)
	host, _, ok := strings.Cut(rest, "/")
	if !ok || !thumbHosts[strings.ToLower(host)] {
		return ""
	}
	return "https://" + rest
}

// ResolveImageURL turns one stored thumbnail path into an address.
func (p *Provider) ResolveImageURL(_ context.Context, req *pluginv1.ResolveImageURLRequest) (*pluginv1.ResolveImageURLResponse, error) {
	return &pluginv1.ResolveImageURLResponse{Url: resolveImage(req.GetPath())}, nil
}

// ResolveImageURLs turns stored thumbnail paths into addresses; a path that
// does not resolve is left out.
func (p *Provider) ResolveImageURLs(_ context.Context, req *pluginv1.ResolveImageURLsRequest) (*pluginv1.ResolveImageURLsResponse, error) {
	urls := make(map[string]string, len(req.GetPaths()))
	for _, path := range req.GetPaths() {
		if url := resolveImage(path); url != "" {
			urls[path] = url
		}
	}
	return &pluginv1.ResolveImageURLsResponse{Urls: urls}, nil
}
