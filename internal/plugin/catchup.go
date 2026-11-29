package plugin

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/model"
	mediaweb "github.com/attmonk/silo-plugins/pkg/livemedia/web"
)

// Catch-up plays through the same live media session as a channel, so the
// archive URL (which embeds the account credentials) is built and fetched on
// the server and never reaches the browser. The shared controller only passes
// a channel string to Resolve, so the player encodes a catch-up request into
// it:
//
//	catchup:<xtream channel id>:<start unix seconds>:<duration minutes>
//
// ui/app.js (playCatchup) builds the same string.
//
// The form is parsed strictly. Anything that does not match exactly is
// rejected rather than guessed at, and it never falls through to live
// playback.
const (
	catchupInputPrefix = "catchup:"
	// Catch-up archives start between 2000-01-01 and 2100-01-01 UTC.
	catchupMinStartUnix = int64(946684800)
	catchupMaxStartUnix = int64(4102444800)
	// 31 days is far beyond any provider archive; the channel's own
	// CatchupMins is the real limit and is checked when resolving.
	catchupMaxDurationMinutes = 44640
	// A catch-up cannot start in the future; allow a little clock skew.
	catchupFutureSkew = 5 * time.Minute
)

// The channel part is an Xtream channel ID: "xtream:<id>" or
// "xtream:<source>:<id>". Digits have no sign, whitespace or leading zero.
var catchupInputPattern = regexp.MustCompile(`^catchup:(xtream:[A-Za-z0-9_.-]{1,160}(?::[A-Za-z0-9_.-]{1,160})?):([1-9][0-9]{0,11}):([1-9][0-9]{0,5})$`)

type catchupRequest struct {
	ChannelID       string
	StartUnix       int64
	DurationMinutes int
}

func isCatchupChannelInput(value string) bool {
	return strings.HasPrefix(value, catchupInputPrefix)
}

func parseCatchupChannelInput(value string) (catchupRequest, error) {
	match := catchupInputPattern.FindStringSubmatch(value)
	if match == nil {
		return catchupRequest{}, fmt.Errorf("invalid catchup request")
	}
	if _, _, err := parseScopedXtreamID(match[1], "xtream:"); err != nil {
		return catchupRequest{}, fmt.Errorf("invalid catchup request")
	}
	start, err := strconv.ParseInt(match[2], 10, 64)
	if err != nil || start < catchupMinStartUnix || start > catchupMaxStartUnix {
		return catchupRequest{}, fmt.Errorf("invalid catchup start time")
	}
	duration, err := strconv.Atoi(match[3])
	if err != nil || duration < 1 || duration > catchupMaxDurationMinutes {
		return catchupRequest{}, fmt.Errorf("invalid catchup duration")
	}
	return catchupRequest{ChannelID: match[1], StartUnix: start, DurationMinutes: duration}, nil
}

// catchupStreamURL validates a catch-up request against the catalog the same
// way for every entry point (media session and the legacy route) and builds
// the provider archive URL. With a leaseID the account comes from the pool, so
// each account's connection limit applies; without one it uses the source's
// catalog account (only for the legacy route, which never hands the URL out).
func (s *HTTPRoutesServer) catchupStreamURL(request catchupRequest, leaseID string) (string, error) {
	if s.settingsProvider == nil {
		return "", fmt.Errorf("source settings are unavailable")
	}
	if time.Unix(request.StartUnix, 0).After(time.Now().Add(catchupFutureSkew)) {
		return "", fmt.Errorf("catchup start time is in the future")
	}
	var channel model.Channel
	found := false
	for _, candidate := range s.store.Current().Catalog.Channels {
		if candidate.ID == request.ChannelID {
			channel, found = candidate, true
			break
		}
	}
	if !found || !channel.Catchup || !strings.HasPrefix(channel.ID, "xtream:") {
		return "", fmt.Errorf("catchup is unavailable for channel")
	}
	sourceID, streamID, err := parseScopedXtreamID(channel.ID, "xtream:")
	if err != nil {
		return "", fmt.Errorf("invalid xtream channel id")
	}
	if request.DurationMinutes <= 0 || request.DurationMinutes > channel.CatchupMins {
		return "", fmt.Errorf("catchup duration is unavailable")
	}
	settings := s.settingsProvider()
	if settings.EffectiveSourceMode() != config.SourceModeXtream {
		return "", fmt.Errorf("catchup is available only for Xtream Codes")
	}
	source, ok := settings.XtreamSourceByID(sourceID)
	if !ok {
		return "", fmt.Errorf("xtream source is unavailable")
	}
	var account config.XtreamAccount
	if leaseID != "" {
		account, err = s.accountPool.Lease(leaseID, source)
		if err != nil {
			return "", err
		}
	} else if account, ok = source.EffectiveCatalogAccount(); !ok {
		return "", fmt.Errorf("xtream catalog account is unavailable")
	}
	target := s.xtreamClient(source.BaseURL, account.Username, account.Password).ResolveCatchupStreamURL(streamID, request.DurationMinutes, time.Unix(request.StartUnix, 0).UTC().Format("2006-01-02:15-04"))
	if target == "" {
		if leaseID != "" {
			s.accountPool.Release(leaseID)
		}
		return "", fmt.Errorf("unable to resolve catchup stream")
	}
	return target, nil
}

// resolveCatchupInput is the media controller's Resolve for a catch-up
// request. It leases the provider account pool like live playback does, and
// the lease lives exactly as long as the session: Release frees it and
// Heartbeat renews it.
func (s *HTTPRoutesServer) resolveCatchupInput(_ context.Context, channel, _, inputID string) (mediaweb.Input, error) {
	request, err := parseCatchupChannelInput(channel)
	if err != nil {
		return mediaweb.Input{}, err
	}
	source, err := s.catchupStreamURL(request, inputID)
	if err != nil {
		return mediaweb.Input{}, err
	}
	client := s.newMediaHTTPClient()
	format := publicStreamFormat(source)
	return mediaweb.Input{URL: source, Container: format, Client: client, Release: func() {
		s.accountPool.Release(inputID)
	}, Heartbeat: func() error {
		if !s.accountPool.Touch(inputID) {
			return fmt.Errorf("source reservation expired")
		}
		return nil
	}, Fallback: func(context.Context) (string, *http.Client, error) {
		// Cool the account that failed, then lease whichever other account
		// the pool offers. There is no alternate station for an archive.
		s.accountPool.Reject(inputID)
		next, err := s.catchupStreamURL(request, inputID)
		if err != nil || publicStreamFormat(next) != format {
			return "", nil, fmt.Errorf("no alternate source is available")
		}
		return next, client, nil
	}}, nil
}

// resolveCatchupRouteURL serves the legacy /catchup/stream route, which takes
// a start and end time. That route only ever answers 422 for credentialed
// URLs, so no account is leased.
func (s *HTTPRoutesServer) resolveCatchupRouteURL(request *pluginv1.HandleHTTPRequest) (string, error) {
	startUnix, err := strconv.ParseInt(queryValue(request, "start_unix"), 10, 64)
	if err != nil || startUnix <= 0 {
		return "", fmt.Errorf("invalid catchup start time")
	}
	endUnix, err := strconv.ParseInt(queryValue(request, "end_unix"), 10, 64)
	if err != nil || endUnix <= startUnix {
		return "", fmt.Errorf("invalid catchup end time")
	}
	return s.catchupStreamURL(catchupRequest{
		ChannelID:       queryValue(request, "channel_id"),
		StartUnix:       startUnix,
		DurationMinutes: int((endUnix - startUnix + 59) / 60),
	}, "")
}
