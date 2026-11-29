package plugin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	mediaweb "github.com/attmonk/silo-plugins/pkg/livemedia/web"
)

// Movies and episodes play through the shared media session's file mode
// (POST /api/media/start with "mode":"file"), so the provider URL, which embeds
// the account credentials, is built and fetched on the server and never reaches
// the browser. The shared controller only passes a channel string to Resolve,
// so the player encodes the title into it:
//
//	vod:<[source:]stream id>                 a movie: its catalog item id
//	episode:<[source:]series id>:<episode id>  one episode of a series
//
// The source part is the Xtream source id and is left out for the primary
// source, exactly like the ids in the catalog. Every number is a positive
// decimal with no sign, whitespace or leading zero. ui/app.js (fileMediaInput)
// builds the same strings.
//
// The prefixes are reserved. Live channel ids start with "xtream:", "m3u:" or a
// source mode name, and catch-up inputs with "catchup:", so no channel can be
// mistaken for a file input. The two cannot be mixed up at resolve time either:
// a file input resolves only in file mode, and file mode resolves only a file
// input (see resolveMediaInput).
const (
	fileInputVODPrefix     = "vod:"
	fileInputEpisodePrefix = "episode:"
	fileKindVOD            = "vod"
	fileKindEpisode        = "episode"
)

// Source ids are what the admin registry produces (lowercase letters, digits
// and hyphens) plus underscores for older installs. Numbers stop at 18 digits,
// which always fits an int64.
var (
	vodInputPattern     = regexp.MustCompile(`^vod:(?:([A-Za-z0-9_-]{1,64}):)?([1-9][0-9]{0,17})$`)
	episodeInputPattern = regexp.MustCompile(`^episode:(?:([A-Za-z0-9_-]{1,64}):)?([1-9][0-9]{0,17}):([1-9][0-9]{0,17})$`)
)

type fileMediaInput struct {
	Kind     string
	SourceID string
	// ItemID is the catalog id of the movie (vod:...) or of the series
	// (series:...) the episode belongs to.
	ItemID    string
	SeriesID  string
	StreamID  int64 // the movie's stream id, or the series id
	EpisodeID int64
}

// isFileMediaInput reports whether the channel string claims to be a file
// input. It looks at the prefix only; parseFileMediaInput decides validity.
func isFileMediaInput(value string) bool {
	return strings.HasPrefix(value, fileInputVODPrefix) || strings.HasPrefix(value, fileInputEpisodePrefix)
}

// fileInputAllowed is the media controller's FileAllowed: only well-formed
// movie and episode inputs may start a file session.
func fileInputAllowed(value string) bool {
	_, err := parseFileMediaInput(value)
	return err == nil
}

func parseFileMediaInput(value string) (fileMediaInput, error) {
	invalid := fmt.Errorf("invalid movie or episode request")
	if match := vodInputPattern.FindStringSubmatch(value); match != nil {
		id, err := strconv.ParseInt(match[2], 10, 64)
		if err != nil {
			return fileMediaInput{}, invalid
		}
		return fileMediaInput{Kind: fileKindVOD, SourceID: sourceOrPrimary(match[1]), ItemID: value, StreamID: id}, nil
	}
	if match := episodeInputPattern.FindStringSubmatch(value); match != nil {
		series, err := strconv.ParseInt(match[2], 10, 64)
		if err != nil {
			return fileMediaInput{}, invalid
		}
		episode, err := strconv.ParseInt(match[3], 10, 64)
		if err != nil {
			return fileMediaInput{}, invalid
		}
		seriesID := "series:" + match[2]
		if match[1] != "" {
			seriesID = "series:" + match[1] + ":" + match[2]
		}
		return fileMediaInput{Kind: fileKindEpisode, SourceID: sourceOrPrimary(match[1]), ItemID: seriesID, SeriesID: seriesID, StreamID: series, EpisodeID: episode}, nil
	}
	return fileMediaInput{}, invalid
}

func sourceOrPrimary(sourceID string) string {
	if sourceID == "" {
		return "primary"
	}
	return sourceID
}

// resolveMediaInput is the media controller's Resolve. The mode the player
// asked for decides which kind of input may resolve, so a movie never plays as
// a live channel and a channel never plays as a file.
func (s *HTTPRoutesServer) resolveMediaInput(ctx context.Context, mode, channel, owner, inputID string) (mediaweb.Input, error) {
	fileInput := isFileMediaInput(channel)
	switch {
	case mode == "file":
		if !fileInput {
			return mediaweb.Input{}, fmt.Errorf("only movies and episodes play as files")
		}
		return s.resolveFileInput(ctx, channel, inputID)
	case fileInput:
		return mediaweb.Input{}, fmt.Errorf("movies and episodes play only as files")
	case isCatchupChannelInput(channel):
		return s.resolveCatchupInput(ctx, channel, owner, inputID)
	}
	return s.resolveLiveInput(ctx, channel, owner, inputID)
}

// fileTarget is a movie or episode found in this server's catalog. A tenant's
// server holds only that user's catalog and sources, so another viewer's or the
// admin's titles are never found here.
type fileTarget struct {
	source  config.XtreamSource
	catalog config.XtreamAccount
	// build makes the provider URL for one account. It is nil when the catalog
	// already holds a URL that needs no account (staticURL).
	build     func(config.XtreamAccount) string
	staticURL string
}

func (t fileTarget) leased() bool { return t.staticURL == "" }

// fileTargetURL builds the provider URL. With a lease ID the account comes from the pool,
// so every account's connection limit applies. Without one it uses the source's
// catalog account, only for a route that never hands the URL out.
func (s *HTTPRoutesServer) fileTargetURL(target fileTarget, leaseID string) (string, error) {
	if !target.leased() {
		return target.staticURL, nil
	}
	account := target.catalog
	if leaseID != "" {
		leased, err := s.accountPool.Lease(leaseID, target.source)
		if err != nil {
			return "", err
		}
		account = leased
	}
	resolved := target.build(account)
	if resolved == "" {
		if leaseID != "" {
			s.accountPool.Release(leaseID)
		}
		return "", fmt.Errorf("unable to resolve the stream")
	}
	return resolved, nil
}

// findFileTarget checks the title against this viewer's catalog and the source
// settings, and holds no lease.
func (s *HTTPRoutesServer) findFileTarget(ctx context.Context, request fileMediaInput) (fileTarget, error) {
	switch request.Kind {
	case fileKindVOD:
		return s.findMovieTarget(request)
	case fileKindEpisode:
		return s.findEpisodeTarget(ctx, request)
	}
	return fileTarget{}, fmt.Errorf("invalid movie or episode request")
}

func (s *HTTPRoutesServer) xtreamSourceForFile(sourceID string) (config.XtreamSource, config.XtreamAccount, error) {
	if s.settingsProvider == nil {
		return config.XtreamSource{}, config.XtreamAccount{}, fmt.Errorf("source settings are unavailable")
	}
	settings := s.settingsProvider()
	if settings.EffectiveSourceMode() != config.SourceModeXtream {
		return config.XtreamSource{}, config.XtreamAccount{}, fmt.Errorf("playback is available only for Xtream Codes")
	}
	source, ok := settings.XtreamSourceByID(sourceID)
	if !ok {
		return config.XtreamSource{}, config.XtreamAccount{}, fmt.Errorf("xtream source is unavailable")
	}
	catalog, ok := source.EffectiveCatalogAccount()
	if !ok {
		return config.XtreamSource{}, config.XtreamAccount{}, fmt.Errorf("xtream catalog account is unavailable")
	}
	return source, catalog, nil
}

func (s *HTTPRoutesServer) findMovieTarget(request fileMediaInput) (fileTarget, error) {
	for _, item := range s.store.Current().Catalog.Content.VODItems {
		if item.ID != request.ItemID {
			continue
		}
		if strings.TrimSpace(item.StreamURL) != "" {
			return fileTarget{staticURL: item.StreamURL}, nil
		}
		source, catalog, err := s.xtreamSourceForFile(request.SourceID)
		if err != nil {
			return fileTarget{}, err
		}
		return fileTarget{source: source, catalog: catalog, build: func(account config.XtreamAccount) string {
			return s.xtreamClient(source.BaseURL, account.Username, account.Password).ResolveVODStreamURL(request.StreamID, item.Container)
		}}, nil
	}
	return fileTarget{}, fmt.Errorf("vod item not found")
}

func (s *HTTPRoutesServer) findEpisodeTarget(ctx context.Context, request fileMediaInput) (fileTarget, error) {
	inCatalog := false
	for _, item := range s.store.Current().Catalog.Content.SeriesItems {
		if item.ID == request.SeriesID {
			inCatalog = true
			break
		}
	}
	if !inCatalog {
		return fileTarget{}, fmt.Errorf("series not found")
	}
	source, catalog, err := s.xtreamSourceForFile(request.SourceID)
	if err != nil {
		return fileTarget{}, err
	}
	// The episode list is a metadata call and holds no stream connection, so it
	// uses the catalog account; only the stream URL leases a playback account.
	info, err := s.xtreamClient(source.BaseURL, catalog.Username, catalog.Password).SeriesInfo(ctx, request.StreamID)
	if err != nil {
		return fileTarget{}, fmt.Errorf("series information is unavailable")
	}
	for _, episode := range info.Episodes {
		if episode.ID == request.EpisodeID {
			episode := episode
			return fileTarget{source: source, catalog: catalog, build: func(account config.XtreamAccount) string {
				return s.xtreamClient(source.BaseURL, account.Username, account.Password).ResolveEpisodeStreamURL(episode)
			}}, nil
		}
	}
	return fileTarget{}, fmt.Errorf("episode not found")
}

// fileContainer is the container name the relay maps to a video content type,
// taken from the file name the provider URL ends in.
func fileContainer(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(path.Ext(parsed.Path), "."))
}

// resolveFileInput is the media controller's Resolve for a movie or episode in
// file mode. It leases the provider account pool like live playback does, and
// the lease lives exactly as long as the session: Release frees it and
// Heartbeat (the player's status poll) renews it.
func (s *HTTPRoutesServer) resolveFileInput(ctx context.Context, channel, inputID string) (mediaweb.Input, error) {
	request, err := parseFileMediaInput(channel)
	if err != nil {
		return mediaweb.Input{}, err
	}
	target, err := s.findFileTarget(ctx, request)
	if err != nil {
		return mediaweb.Input{}, err
	}
	source, err := s.fileTargetURL(target, inputID)
	if err != nil {
		return mediaweb.Input{}, err
	}
	// A file session relays bytes; an HLS playlist is not a file.
	if publicStreamFormat(source) == "hls" {
		if target.leased() {
			s.accountPool.Release(inputID)
		}
		return mediaweb.Input{}, fmt.Errorf("this title is not a file")
	}
	client := s.newMediaHTTPClient()
	return mediaweb.Input{URL: source, Container: fileContainer(source), Client: client, Release: func() {
		if target.leased() {
			s.accountPool.Release(inputID)
		}
	}, Heartbeat: func() error {
		if target.leased() && !s.accountPool.Touch(inputID) {
			return fmt.Errorf("source reservation expired")
		}
		return nil
	}, Fallback: func(context.Context) (string, *http.Client, error) {
		// Cool the account that failed, then lease whichever other account the
		// pool offers. There is no alternate source for a single file.
		if !target.leased() {
			return "", nil, fmt.Errorf("no alternate source is available")
		}
		s.accountPool.Reject(inputID)
		next, err := s.fileTargetURL(target, inputID)
		if err != nil || publicStreamFormat(next) == "hls" {
			s.accountPool.Release(inputID)
			return "", nil, fmt.Errorf("no alternate source is available")
		}
		return next, client, nil
	}}, nil
}

// resolveMovieRouteURL and resolveEpisodeRouteURL serve the /vod/stream and
// /episode/stream routes. Those routes only relay credentialed HLS or answer
// 422, so no account is leased.
func (s *HTTPRoutesServer) resolveMovieRouteURL(itemID string) (string, error) {
	request, err := parseFileMediaInput(itemID)
	if err != nil || request.Kind != fileKindVOD {
		// Dispatcharr-mode titles (movie:<id>) aren't Xtream file inputs. Their catalog URL
		// carries no provider credentials; serveProviderStream still refuses one that does.
		for _, item := range s.store.Current().Catalog.Content.VODItems {
			if item.ID == strings.TrimSpace(itemID) && strings.TrimSpace(item.StreamURL) != "" {
				return item.StreamURL, nil
			}
		}
		return "", fmt.Errorf("invalid vod item id")
	}
	target, err := s.findMovieTarget(request)
	if err != nil {
		return "", err
	}
	return s.fileTargetURL(target, "")
}

func (s *HTTPRoutesServer) resolveEpisodeRouteURL(ctx context.Context, seriesID, episodeID string) (string, error) {
	input := fileInputEpisodePrefix + strings.TrimPrefix(strings.TrimSpace(seriesID), "series:") + ":" + strings.TrimPrefix(strings.TrimSpace(episodeID), "episode:")
	request, err := parseFileMediaInput(input)
	if err != nil || request.Kind != fileKindEpisode {
		return "", fmt.Errorf("invalid series or episode id")
	}
	target, err := s.findEpisodeTarget(ctx, request)
	if err != nil {
		return "", err
	}
	return s.fileTargetURL(target, "")
}
