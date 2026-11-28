package provider

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/neilmc78/silo-plugin-metadata-youtube/internal/youtube"
)

// maxChannelVideos bounds how many uploads of one channel become episodes:
// 10,000 uploads cost about 400 requests.
const maxChannelVideos = 10000

// Ratings the plugin gives. Silo reads both: TV-Y is all ages, 18 is adults.
const (
	ratingKids  = "TV-Y"
	ratingAdult = "18"
)

var (
	channelIDPattern = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)
	handlePattern    = regexp.MustCompile(`^@[A-Za-z0-9._-]{3,30}$`)
	// Silo turns underscores and dots in folder names into spaces before a
	// source sees them, so these accept spaces where '_' (or, in a handle,
	// '.') stood.
	looseChannelID = regexp.MustCompile(`^UC[A-Za-z0-9_ -]{22}$`)
	looseHandle    = regexp.MustCompile(`^@[A-Za-z0-9._ -]{3,30}$`)
	channelRefRes  = []*regexp.Regexp{
		regexp.MustCompile(`youtube\.com/channel/(UC[A-Za-z0-9_-]{22})`),
		regexp.MustCompile(`youtube\.com/(@[A-Za-z0-9._-]{3,30})`),
		regexp.MustCompile(`[\[{(]\s*(?:(?i:yt|youtube)[-=])?(UC[A-Za-z0-9_ -]{22})\s*[\]})]`),
		regexp.MustCompile(`[\[{(]\s*(?:(?i:yt|youtube)[-=])?(@[A-Za-z0-9._ -]{3,30}?)\s*[\]})]`),
	}
)

// maxHandleSpaces bounds the spaces a handle may carry: each one is '_' or
// '.', and every combination costs a lookup.
const maxHandleSpaces = 3

// ChannelRef finds a channel ID ("UC…") or handle ("@name") in a folder
// title, a channel link, or on its own, or returns "". A channel ID comes back
// with spaces turned back into underscores. A handle keeps its spaces, which
// resolveChannelID tries as '_' and '.'.
func ChannelRef(s string) string {
	s = strings.TrimSpace(s)
	ref := ""
	switch {
	case looseChannelID.MatchString(s) || looseHandle.MatchString(s):
		ref = s
	default:
		for _, re := range channelRefRes {
			if m := re.FindStringSubmatch(s); m != nil {
				ref = m[1]
				break
			}
		}
	}
	switch {
	case strings.HasPrefix(ref, "UC"):
		if id := strings.ReplaceAll(ref, " ", "_"); channelIDPattern.MatchString(id) {
			return id
		}
	case strings.HasPrefix(ref, "@") && strings.Count(ref, " ") <= maxHandleSpaces:
		return ref
	}
	return ""
}

// handleCandidates lists the handles a handle with spaces may have been: each
// space was '_' or '.'.
func handleCandidates(ref string) []string {
	out := []string{""}
	for _, r := range ref {
		var next []string
		for _, prefix := range out {
			if r == ' ' {
				next = append(next, prefix+"_", prefix+".")
			} else {
				next = append(next, prefix+string(r))
			}
		}
		out = next
	}
	return out
}

// channelLibrary is a channel and its uploads, oldest first.
type channelLibrary struct {
	channel youtube.Channel
	videos  []youtube.Video
	// episode numbers by video ID.
	episodes map[string]int32
	at       time.Time
}

// resolveChannelID turns a channel reference into a channel ID. A handle
// costs one request the first time, and one per spelling a handle with spaces
// may have had.
func (p *Provider) resolveChannelID(ctx context.Context, ref string) (string, error) {
	if channelIDPattern.MatchString(ref) {
		return ref, nil
	}
	if !looseHandle.MatchString(ref) {
		return "", youtube.ErrNotFound
	}
	for _, handle := range handleCandidates(ref) {
		if !handlePattern.MatchString(handle) {
			continue
		}
		id, err := p.resolveHandle(ctx, handle)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, youtube.ErrNotFound) {
			return "", err
		}
	}
	return "", youtube.ErrNotFound
}

func (p *Provider) resolveHandle(ctx context.Context, handle string) (string, error) {
	key := strings.ToLower(handle)
	p.mu.Lock()
	id, ok := p.handles[key]
	p.mu.Unlock()
	if ok {
		if id == "" {
			return "", youtube.ErrNotFound
		}
		return id, nil
	}
	c, err := p.client()
	if err != nil {
		return "", err
	}
	ch, err := c.ChannelByHandle(ctx, handle)
	if err != nil && !errors.Is(err, youtube.ErrNotFound) {
		return "", err
	}
	p.mu.Lock()
	p.handles[key] = ch.ID
	p.mu.Unlock()
	if err != nil {
		return "", err
	}
	return ch.ID, nil
}

// library loads a channel and its uploads through the cache.
func (p *Provider) library(ctx context.Context, channelID string) (*channelLibrary, error) {
	p.buildMu.Lock()
	defer p.buildMu.Unlock()
	p.mu.Lock()
	lib, ok := p.channels[channelID]
	p.mu.Unlock()
	if ok && p.now().Sub(lib.at) < cacheTTL {
		return lib, nil
	}

	c, err := p.client()
	if err != nil {
		return nil, err
	}
	ch, err := c.Channel(ctx, channelID)
	if err != nil {
		return nil, err
	}

	var ids []string
	page := ""
	for len(ids) < maxChannelVideos {
		if c, err = p.client(); err != nil {
			return nil, err
		}
		batch, next, err := c.PlaylistPage(ctx, ch.Uploads, page)
		if errors.Is(err, youtube.ErrNotFound) {
			break // a channel with no uploads has no uploads playlist
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, batch...)
		if next == "" {
			break
		}
		page = next
	}
	if len(ids) > maxChannelVideos {
		ids = ids[:maxChannelVideos]
	}
	if len(ids) == maxChannelVideos {
		p.logger.Warn("youtube channel has more uploads than the plugin lists; the oldest are left out",
			"channel", channelID, "limit", maxChannelVideos)
	}

	videos := make([]youtube.Video, 0, len(ids))
	for start := 0; start < len(ids); start += youtube.MaxBatch {
		end := min(start+youtube.MaxBatch, len(ids))
		if c, err = p.client(); err != nil {
			return nil, err
		}
		batch, err := c.Videos(ctx, ids[start:end])
		if err != nil {
			return nil, err
		}
		for _, v := range batch {
			if v.Published.IsZero() {
				continue
			}
			videos = append(videos, v)
			p.remember(v, v.ID, false)
		}
	}
	sort.SliceStable(videos, func(i, j int) bool { return videos[i].Published.Before(videos[j].Published) })

	lib = &channelLibrary{channel: ch, videos: videos, episodes: episodeNumbers(videos, p.config().SeasonsByYear), at: p.now()}
	p.mu.Lock()
	p.channels[channelID] = lib
	p.mu.Unlock()
	return lib, nil
}

// youTubeEpoch is the day before YouTube's first upload.
var youTubeEpoch = time.Date(2005, 1, 1, 0, 0, 0, 0, time.UTC)

// maxPerDay bounds the uploads of one day that get their own episode number
// in a single-season channel.
const maxPerDay = 49

// episodeNumbers numbers each upload by its UTC upload date, then its place
// among that day's uploads. Numbers stay put when YouTube removes another
// video, which sequential numbering would not. Silo shows titles and dates,
// not these numbers, for a channel (episodeLabelsAirDate).
//
// With seasons by year, the number is the month and day: 25 October's first
// upload is episode 102501 of the year's season. In a single season it is the
// day counted from 2005 times 50, which stays below Silo's limit of 1,000,000
// until 2059. videos must be oldest first.
func episodeNumbers(videos []youtube.Video, byYear bool) map[string]int32 {
	out := make(map[string]int32, len(videos))
	perDay := map[string]int32{}
	for _, v := range videos {
		day := v.Published.UTC()
		key := day.Format(time.DateOnly)
		perDay[key]++
		if byYear {
			out[v.ID] = int32(int(day.Month())*10000+day.Day()*100) + perDay[key]
			continue
		}
		days := int32(day.Sub(youTubeEpoch) / (24 * time.Hour))
		out[v.ID] = days*(maxPerDay+1) + min(perDay[key], maxPerDay)
	}
	return out
}

// singleSeason is the season number of every upload when seasons are not by
// year.
const singleSeason = 1

// seasonOf is the season an upload belongs to.
func seasonOf(v youtube.Video, byYear bool) int32 {
	if byYear {
		return int32(yearOf(v.Published))
	}
	return singleSeason
}

// episodeLabelsAirDate asks Silo to label a channel's episodes by their title
// and upload date instead of season and episode numbers.
const episodeLabelsAirDate = "air_date"

// requestedChannelID is the channel ID of a request about a channel.
func requestedChannelID(providerID string, ids *structpb.Struct) string {
	if providerID == "" {
		providerID = stringMap(ids)[CapabilityID]
	}
	if !channelIDPattern.MatchString(providerID) {
		return ""
	}
	return providerID
}

func (p *Provider) searchChannel(ctx context.Context, req *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	resp := &pluginv1.SearchMetadataResponse{}
	ref := requestedChannelID("", req.GetProviderIds())
	if ref == "" {
		ref = ChannelRef(req.GetQuery())
	}
	if ref == "" || p.config().APIKey == "" {
		if err := p.checkKey(ctx); err != nil && !errors.Is(err, errBudgetSpent) {
			return nil, err
		}
		return resp, nil
	}
	id, err := p.resolveChannelID(ctx, ref)
	if err == nil {
		var c *youtube.Client
		if c, err = p.client(); err == nil {
			var ch youtube.Channel
			if ch, err = c.Channel(ctx, id); err == nil {
				ids, err := providerIDs(ch.ID)
				if err != nil {
					return nil, err
				}
				resp.Results = append(resp.Results, &pluginv1.ProviderSearchResult{
					ProviderId:  ch.ID,
					ItemType:    itemTypeSeries,
					Title:       ch.Title,
					Year:        int32(yearOf(ch.Published)),
					Overview:    ch.Description,
					ProviderIds: ids,
					ImageUrl:    imagePath(ch.Avatar.URL),
				})
				return resp, nil
			}
		}
	}
	if errors.Is(err, youtube.ErrNotFound) || errors.Is(err, errBudgetSpent) {
		return resp, nil
	}
	return nil, err
}

func (p *Provider) channelMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	id := requestedChannelID(req.GetProviderId(), req.GetProviderIds())
	if id == "" || p.config().APIKey == "" {
		return &pluginv1.GetMetadataResponse{}, nil
	}
	lib, err := p.library(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) {
		return &pluginv1.GetMetadataResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	ids, err := providerIDs(id)
	if err != nil {
		return nil, err
	}
	ch := lib.channel
	item := &pluginv1.MetadataItem{
		ProviderId:    id,
		ItemType:      itemTypeSeries,
		Title:         ch.Title,
		Year:          int32(yearOf(ch.Published)),
		Overview:      ch.Description,
		ProviderIds:   ids,
		PosterPath:    imagePath(ch.Avatar.URL),
		BackdropPath:  imagePath(ch.Banner),
		Networks:      []string{"YouTube"},
		SeasonCount:   int32(len(seasonYears(lib.videos))),
		ContentRating: p.channelRating(ctx, ch),
	}
	if !p.config().SeasonsByYear && len(lib.videos) > 0 {
		item.SeasonCount = 1
	}
	if item.Metadata, err = structpb.NewStruct(map[string]any{"episode_labels": episodeLabelsAirDate}); err != nil {
		return nil, err
	}
	if n := len(lib.videos); n > 0 {
		item.Year = int32(yearOf(lib.videos[0].Published))
		item.FirstAirDate = dateOf(lib.videos[0].Published)
		item.LastAirDate = dateOf(lib.videos[n-1].Published)
	}
	return &pluginv1.GetMetadataResponse{Item: item}, nil
}

// seasonYears are the years a channel uploaded in, oldest first.
func seasonYears(videos []youtube.Video) []int {
	var years []int
	for _, v := range videos {
		if y := yearOf(v.Published); len(years) == 0 || years[len(years)-1] != y {
			years = append(years, y)
		}
	}
	return years
}

// GetSeasons lists one season holding every upload, or with seasons by year
// one season per year the channel uploaded in, numbered by the year.
func (p *Provider) GetSeasons(ctx context.Context, req *pluginv1.GetSeasonsRequest) (*pluginv1.GetSeasonsResponse, error) {
	resp := &pluginv1.GetSeasonsResponse{}
	id := requestedChannelID(req.GetSeriesProviderId(), req.GetProviderIds())
	if id == "" || p.config().APIKey == "" {
		return resp, nil
	}
	lib, err := p.library(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	if !p.config().SeasonsByYear {
		if len(lib.videos) > 0 {
			resp.Seasons = append(resp.Seasons, &pluginv1.SeasonRecord{
				SeasonNumber: singleSeason,
				Title:        "Videos",
				AirDate:      dateOf(lib.videos[0].Published),
			})
		}
		return resp, nil
	}
	first := map[int]string{}
	for _, v := range lib.videos {
		if y := yearOf(v.Published); first[y] == "" {
			first[y] = dateOf(v.Published)
		}
	}
	for _, y := range seasonYears(lib.videos) {
		resp.Seasons = append(resp.Seasons, &pluginv1.SeasonRecord{
			SeasonNumber: int32(y),
			Title:        strconv.Itoa(y),
			AirDate:      first[y],
		})
	}
	return resp, nil
}

// GetEpisodes lists a season's uploads, oldest first.
func (p *Provider) GetEpisodes(ctx context.Context, req *pluginv1.GetEpisodesRequest) (*pluginv1.GetEpisodesResponse, error) {
	resp := &pluginv1.GetEpisodesResponse{}
	id := requestedChannelID(req.GetSeriesProviderId(), req.GetProviderIds())
	if id == "" || p.config().APIKey == "" {
		return resp, nil
	}
	lib, err := p.library(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	byYear := p.config().SeasonsByYear
	for _, v := range lib.videos {
		if seasonOf(v, byYear) != req.GetSeasonNumber() {
			continue
		}
		ids, err := providerIDs(v.ID)
		if err != nil {
			return nil, err
		}
		resp.Episodes = append(resp.Episodes, &pluginv1.EpisodeRecord{
			SeasonNumber:  req.GetSeasonNumber(),
			EpisodeNumber: lib.episodes[v.ID],
			Title:         v.Title,
			Overview:      v.Description,
			AirDate:       dateOf(v.Published),
			Runtime:       runtimeMinutes(v.Duration),
			StillPath:     imagePath(v.Thumbnail.URL),
			ProviderId:    v.ID,
			ProviderIds:   ids,
		})
	}
	return resp, nil
}

func (p *Provider) channelImages(ctx context.Context, req *pluginv1.GetImagesRequest) (*pluginv1.GetImagesResponse, error) {
	resp := &pluginv1.GetImagesResponse{}
	id := requestedChannelID(req.GetProviderId(), req.GetProviderIds())
	if id == "" || p.config().APIKey == "" {
		return resp, nil
	}
	lib, err := p.library(ctx, id)
	if errors.Is(err, youtube.ErrNotFound) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	ch := lib.channel
	if path := imagePath(ch.Avatar.URL); path != "" {
		resp.Images = append(resp.Images, &pluginv1.ImageRecord{
			Kind: "poster", Url: path, Width: int32(ch.Avatar.Width), Height: int32(ch.Avatar.Height),
		})
	}
	if path := imagePath(ch.Banner); path != "" {
		resp.Images = append(resp.Images, &pluginv1.ImageRecord{Kind: "backdrop", Url: path})
	}
	return resp, nil
}

// isKidsChannel reports whether channelID is on the kids' channel list. A
// handle that cannot be resolved right now counts as not on it.
func (p *Provider) isKidsChannel(ctx context.Context, channelID string) bool {
	if channelID == "" {
		return false
	}
	for _, ref := range p.config().KidsChannels {
		id, err := p.resolveChannelID(ctx, ref)
		if err != nil {
			if !errors.Is(err, youtube.ErrNotFound) {
				p.logger.Warn("youtube kids' channel could not be resolved", "channel", ref, "error", err)
			}
			continue
		}
		if id == channelID {
			return true
		}
	}
	return false
}

// videoRating rates a single video: age-restricted videos are for adults
// whatever else is set, made-for-kids videos and videos from the kids'
// channel list are for everyone, and the rest get the default rating.
func (p *Provider) videoRating(ctx context.Context, v youtube.Video) (string, error) {
	switch {
	case v.AgeRestricted:
		return ratingAdult, nil
	case v.MadeForKids || p.isKidsChannel(ctx, v.ChannelID):
		return ratingKids, nil
	}
	return p.config().DefaultRating, nil
}

// channelRating rates a channel shown as a series. Silo rates episodes by
// their series, so this covers every upload.
func (p *Provider) channelRating(ctx context.Context, ch youtube.Channel) string {
	if ch.MadeForKids || p.isKidsChannel(ctx, ch.ID) {
		return ratingKids
	}
	return p.config().DefaultRating
}
