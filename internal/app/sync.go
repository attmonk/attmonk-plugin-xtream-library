package app

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/mapping"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/matching"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/model"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/upstream/dispatcharr"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/upstream/m3u"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/upstream/xmltv"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/upstream/xtream"
	sharedhttp "github.com/attmonk/silo-plugins/pkg/livemedia/httpclient"
)

const (
	dispatcharrGuideLookback  = time.Hour
	dispatcharrGuideLookahead = 7 * 24 * time.Hour
)

func dispatcharrGuideSearchWindow(nowUnix int64) (time.Time, time.Time) {
	now := time.Unix(nowUnix, 0)
	return now.Add(-dispatcharrGuideLookback), now.Add(dispatcharrGuideLookahead)
}

type xtreamAppCatalogClient interface {
	LiveCategories(ctx context.Context) ([]xtream.LiveCategory, error)
	VODCategories(ctx context.Context) ([]xtream.VODCategory, error)
	VODStreams(ctx context.Context) ([]xtream.VODStream, error)
	SeriesCategories(ctx context.Context) ([]xtream.SeriesCategory, error)
	Series(ctx context.Context) ([]xtream.Series, error)
}

type syncOptions struct {
	exactGuide   bool
	channelsOnly bool
}

func (s *Service) SyncNow(ctx context.Context, settings config.Settings, nowUnix int64) error {
	return s.syncNow(ctx, settings, nowUnix, syncOptions{})
}

func (s *Service) RefreshChannelsNow(ctx context.Context, settings config.Settings, nowUnix int64) error {
	return s.syncNow(ctx, settings, nowUnix, syncOptions{channelsOnly: true})
}

func (s *Service) syncNow(ctx context.Context, settings config.Settings, nowUnix int64, options syncOptions) error {
	if err := settings.Validate(); err != nil {
		return err
	}

	switch settings.SourceMode {
	case config.SourceModeDirectLogin, config.SourceModeAPIKey:
		return s.syncDispatcharr(ctx, settings, nowUnix, options)
	case config.SourceModeXtream:
		return s.syncXtream(ctx, settings, model.SourceModeXtream, nowUnix, options)
	case config.SourceModeM3UXMLTV:
		playlistData, err := s.fetchURL(ctx, settings.M3UURL)
		if err != nil {
			s.store.RecordFailure(nowUnix, err.Error())
			return err
		}
		entries, err := m3u.Parse(playlistData)
		if err != nil {
			s.store.RecordFailure(nowUnix, err.Error())
			return err
		}
		channels := make([]model.Channel, 0, len(entries))
		programs := make([]model.Program, 0)
		for _, entry := range entries {
			channels = append(channels, mapping.MapM3UChannel(entry))
		}
		if options.channelsOnly {
			programs, err = s.preservedPrograms(ctx, settings, channels)
			if err != nil {
				return err
			}
		} else {
			doc, err := s.fetchXMLTV(ctx, settings.EPGXMLURL, "")
			if err != nil {
				s.store.RecordFailure(nowUnix, err.Error())
				return err
			}
			programs = programsForM3UEntries(entries, channels, doc)
		}
		content := model.ContentState{}
		if options.channelsOnly {
			content = s.preservedContent(settings)
		}
		catalog := model.CatalogState{Source: model.LiveTVSource(model.SourceModeM3UXMLTV), Channels: channels, Programs: programs, Health: s.syncHealthForOperation(settings, nowUnix, len(programs), options), Content: content}
		state := cache.SnapshotFromCatalog(catalog)
		state.Health.LastSuccessUnix = nowUnix
		state.ConfigKey = config.CatalogCacheKey(settings)
		return s.replaceSnapshotAfterSync(state, options.exactGuide)
	default:
		return fmt.Errorf("source mode %q not implemented", settings.SourceMode)
	}
}

func (s *Service) syncDispatcharr(ctx context.Context, settings config.Settings, nowUnix int64, options syncOptions) error {
	client := s.dispatcharrFactory(settings)
	tightDeadline := hasTightDeadline(ctx)
	if err := requireDispatcharrMinimumVersion(ctx, client); err != nil {
		s.store.RecordFailure(nowUnix, err.Error())
		return err
	}

	upstreamChannels, err := client.Channels(ctx)
	if err != nil {
		s.store.RecordFailure(nowUnix, err.Error())
		return err
	}

	groups, err := client.ChannelGroups(ctx)
	if err != nil {
		s.store.RecordFailure(nowUnix, err.Error())
		return err
	}
	profiles, profilesErr := client.ChannelProfiles(ctx)
	if profilesErr != nil {
		if settings.EffectiveSourceMode() == config.SourceModeAPIKey || strings.TrimSpace(settings.ChannelProfile) != "" {
			err := fmt.Errorf("dispatcharr channel profiles unavailable: %w", profilesErr)
			s.store.RecordFailure(nowUnix, err.Error())
			return err
		}
		profiles = nil
	}
	var currentUser dispatcharr.CurrentUser
	var currentUserErr error
	if profilesErr == nil && len(profiles) == 0 {
		currentUser, currentUserErr = client.CurrentUser(ctx)
	}
	profile, allowedChannels, err := selectedChannelProfile(settings.ChannelProfile, profiles)
	if err != nil {
		s.store.RecordFailure(nowUnix, err.Error())
		return err
	}
	profileIDsByChannel := profileIDsByDispatcharrChannel(profiles)

	content := model.ContentState{LiveCategories: make([]model.Category, 0, len(groups))}
	categoryNames := map[string]string{}
	for _, group := range groups {
		category := mapping.MapDispatcharrCategory(group)
		if category.ID == "" || category.Name == "" {
			continue
		}
		content.LiveCategories = append(content.LiveCategories, category)
		categoryNames[category.ID] = category.Name
	}

	channels := make([]model.Channel, 0, len(upstreamChannels))
	channelByGuideID := map[string]string{}
	channelByUpstreamID := map[string]string{}
	for _, upstream := range upstreamChannels {
		if upstream.HiddenFromOutput {
			continue
		}
		if allowedChannels != nil && !allowedChannels[upstream.ID.String()] {
			continue
		}
		channel := mapping.MapDispatcharrChannel(upstream, client.LiveStreamURL(upstream.UUID.String()))
		channel.ProfileIDs = profileIDsByChannel[upstream.ID.String()]
		channel.LogoURL = client.AbsoluteURL(channel.LogoURL)
		if channel.LogoURL == "" {
			channel.LogoURL = client.LogoCacheURL(firstPresent(upstream.EffectiveLogoID.String(), upstream.LogoID.String()))
		}
		channel.CategoryName = categoryNames[channel.CategoryID]
		channels = append(channels, channel)
		if channel.GuideID != "" {
			channelByGuideID[channel.GuideID] = channel.ID
		}
		if upstream.EffectiveEPGDataID.String() != "" {
			channelByGuideID[upstream.EffectiveEPGDataID.String()] = channel.ID
		}
		if upstream.UUID.String() != "" {
			channelByGuideID[upstream.UUID.String()] = channel.ID
		}
		if upstream.ID.String() != "" {
			channelByUpstreamID[upstream.ID.String()] = channel.ID
		}
	}
	sortChannelsByLineupNumber(channels)

	programs := make([]model.Program, 0)
	programIDs := map[string]struct{}{}
	if options.channelsOnly {
		programs, err = s.preservedPrograms(ctx, settings, channels)
		if err != nil {
			return err
		}
		content = mergePreservedContent(content, s.preservedContent(settings))
	} else if upstreamPrograms, err := client.Programs(ctx); err == nil {
		for _, upstream := range upstreamPrograms {
			channelID := channelByGuideID[upstream.TVGID.String()]
			if channelID == "" {
				continue
			}
			program := mapping.MapDispatcharrProgram(channelID, upstream)
			programs = append(programs, program)
			programIDs[program.ID] = struct{}{}
		}
	}
	if !options.channelsOnly && !tightDeadline {
		start, end := dispatcharrGuideSearchWindow(nowUnix)
		if upstreamPrograms, err := client.SearchPrograms(ctx, start, end); err == nil {
			for _, upstream := range upstreamPrograms {
				channelID := ""
				for _, channel := range upstream.Channels {
					if mapped := channelByUpstreamID[channel.ID.String()]; mapped != "" {
						channelID = mapped
						break
					}
				}
				if channelID == "" {
					continue
				}
				program := mapping.MapDispatcharrProgram(channelID, upstream.Program)
				if _, ok := programIDs[program.ID]; ok {
					continue
				}
				programs = append(programs, program)
				programIDs[program.ID] = struct{}{}
			}
		}
	}

	if !options.channelsOnly && !tightDeadline {
		if categories, err := client.VODCategories(ctx); err == nil {
			for _, upstream := range categories {
				category := mapping.MapDispatcharrVODCategory(upstream)
				if category.Kind == "series" {
					content.SeriesCategories = append(content.SeriesCategories, category)
				} else {
					content.VODCategories = append(content.VODCategories, category)
				}
			}
		}
		if movies, err := client.Movies(ctx); err == nil {
			content.VODItems = make([]model.VODItem, 0, len(movies))
			for _, movie := range movies {
				item := mapping.MapDispatcharrMovie(movie, client.MovieStreamURL(movie.UUID.String()))
				item.PosterURL = client.AbsoluteURL(item.PosterURL)
				content.VODItems = append(content.VODItems, item)
			}
		}
		if series, err := client.Series(ctx); err == nil {
			content.SeriesItems = make([]model.SeriesItem, 0, len(series))
			for _, item := range series {
				seriesItem := mapping.MapDispatcharrSeries(item, client.SeriesStreamURL(item.UUID.String()))
				seriesItem.PosterURL = client.AbsoluteURL(seriesItem.PosterURL)
				content.SeriesItems = append(content.SeriesItems, seriesItem)
			}
		}
	}

	catalog := model.CatalogState{
		Source:   directSourceWithProfiles(profiles, profile, profilesErr, currentUser, currentUserErr),
		Channels: channels,
		Programs: programs,
		Health:   s.syncHealthForOperation(settings, nowUnix, len(programs), options),
		Content:  content,
	}
	state := cache.SnapshotFromCatalog(catalog)
	state.Health.LastSuccessUnix = nowUnix
	state.ConfigKey = config.CatalogCacheKey(settings)
	if err := s.replaceSnapshotAfterSync(state, options.exactGuide); err != nil {
		return err
	}
	return nil
}

func (s *Service) syncXtream(ctx context.Context, settings config.Settings, sourceMode model.SourceMode, nowUnix int64, options syncOptions) error {
	sources := settings.EffectiveXtreamSources()
	merged := model.CatalogState{Source: model.LiveTVSource(sourceMode)}
	successfulSources := 0
	var refreshed []config.XtreamSource
	failures := make([]string, 0)
	for _, source := range sources {
		catalog, err := s.loadXtreamSource(ctx, settings, source, nowUnix, options)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", source.Name, err))
			if err := appendStaleXtreamSource(ctx, &merged, s.store.Current(), config.CatalogCacheKey(settings), source.ID); err != nil {
				return fmt.Errorf("retain Xtream source %q: %w", source.ID, err)
			}
			continue
		}
		successfulSources++
		refreshed = append(refreshed, source)
		merged.Channels = append(merged.Channels, catalog.Channels...)
		merged.Programs = append(merged.Programs, catalog.Programs...)
		merged.Content.LiveCategories = append(merged.Content.LiveCategories, catalog.Content.LiveCategories...)
		merged.Content.VODCategories = append(merged.Content.VODCategories, catalog.Content.VODCategories...)
		merged.Content.SeriesCategories = append(merged.Content.SeriesCategories, catalog.Content.SeriesCategories...)
		merged.Content.VODItems = append(merged.Content.VODItems, catalog.Content.VODItems...)
		merged.Content.SeriesItems = append(merged.Content.SeriesItems, catalog.Content.SeriesItems...)
	}
	if successfulSources == 0 {
		message := strings.Join(failures, "; ")
		s.store.RecordFailure(nowUnix, message)
		return fmt.Errorf("all Xtream sources failed: %s", message)
	}
	s.retainAccountInfo(sources)
	sortChannelsByLineupNumber(merged.Channels)
	merged.Health = s.syncHealthForOperation(settings, nowUnix, len(merged.Programs), options)
	state := cache.SnapshotFromCatalog(merged)
	state.Health.LastSuccessUnix = nowUnix
	state.ConfigKey = config.CatalogCacheKey(settings)
	if err := s.replaceSnapshotAfterSync(state, options.exactGuide); err != nil {
		return err
	}
	// Account info is best-effort and can be slow per account, so it runs after the new catalog
	// is live rather than holding it back.
	for _, source := range refreshed {
		s.refreshAccountInfo(ctx, source, nowUnix)
	}
	if len(failures) > 0 {
		s.store.RecordFailure(nowUnix, strings.Join(failures, "; "))
		return s.persistSnapshot()
	}
	return nil
}

func appendStaleXtreamSource(ctx context.Context, target *model.CatalogState, snapshot cache.Snapshot, configKey, sourceID string) error {
	// Failed providers may retain data only from the same configuration.
	if snapshot.ConfigKey != configKey {
		return nil
	}
	channels := xtreamChannelsForSource(snapshot.Catalog.Channels, sourceID)
	programs, err := preservedProgramsForChannels(ctx, snapshot, configKey, channels)
	if err != nil {
		return err
	}
	target.Channels = append(target.Channels, channels...)
	target.Programs = append(target.Programs, programs...)
	// Source namespaces apply to content even when an item has no category.
	owns := func(id, kind string) bool {
		id = strings.TrimPrefix(id, kind)
		if sourceID == "primary" {
			return !strings.Contains(id, ":")
		}
		return strings.HasPrefix(id, sourceID+":")
	}
	content := snapshot.Catalog.Content
	for _, category := range content.LiveCategories {
		if owns(category.ID, "") {
			target.Content.LiveCategories = append(target.Content.LiveCategories, category)
		}
	}
	for _, category := range content.VODCategories {
		if owns(category.ID, "") {
			target.Content.VODCategories = append(target.Content.VODCategories, category)
		}
	}
	for _, category := range content.SeriesCategories {
		if owns(category.ID, "") {
			target.Content.SeriesCategories = append(target.Content.SeriesCategories, category)
		}
	}
	for _, item := range content.VODItems {
		if owns(item.ID, "vod:") {
			target.Content.VODItems = append(target.Content.VODItems, item)
		}
	}
	for _, item := range content.SeriesItems {
		if owns(item.ID, "series:") {
			target.Content.SeriesItems = append(target.Content.SeriesItems, item)
		}
	}
	return nil
}

func (s *Service) loadXtreamSource(ctx context.Context, settings config.Settings, source config.XtreamSource, nowUnix int64, options syncOptions) (model.CatalogState, error) {
	client := s.xtreamFactory(source.BaseURL, source.Username, source.Password)
	streams, err := client.LiveStreams(ctx)
	if err != nil {
		return model.CatalogState{}, err
	}

	content := model.ContentState{}
	categoryNames := map[string]string{}
	tightDeadline := hasTightDeadline(ctx)
	if catalogClient, ok := client.(xtreamAppCatalogClient); ok {
		content = loadXtreamAppCatalog(ctx, catalogClient, !tightDeadline && !options.channelsOnly)
		namespaceXtreamContent(&content, source)
		for _, category := range content.LiveCategories {
			categoryNames[category.ID] = category.Name
		}
	}

	channels := make([]model.Channel, 0, len(streams))
	programs := make([]model.Program, 0)
	for _, stream := range streams {
		channel := mapping.MapXtreamChannel(stream)
		namespaceXtreamChannel(&channel, source)
		channel.StreamURL = client.ResolveLiveStreamURL(stream.StreamID)
		if resolver, ok := client.(interface{ ResolveLiveStreamURLWithExtension(int64, string) string }); ok {
			channel.StreamURL = resolver.ResolveLiveStreamURLWithExtension(stream.StreamID, source.EffectiveLiveFormat())
		}
		channel.CategoryName = categoryNames[channel.CategoryID]
		channels = append(channels, channel)
	}

	if options.channelsOnly {
		programs, err = preservedProgramsForChannels(ctx, s.store.Current(), config.CatalogCacheKey(settings), channels)
		if err != nil {
			return model.CatalogState{}, err
		}
	} else if !tightDeadline && (channelsHaveGuideIDs(channels) || source.AlternateEPGEnabled) {
		xmltvPrograms, err := s.xtreamProgramsForSource(ctx, source, channels)
		if err != nil {
			s.store.RecordFailure(nowUnix, err.Error())
			return model.CatalogState{}, err
		}
		programs = append(programs, xmltvPrograms...)
	}

	return model.CatalogState{
		Source:   model.LiveTVSource(model.SourceModeXtream),
		Channels: channels,
		Programs: programs,
		Health:   s.syncHealthForOperation(settings, nowUnix, len(programs), options),
		Content:  content,
	}, nil
}

func channelsHaveGuideIDs(channels []model.Channel) bool {
	for _, channel := range channels {
		if strings.TrimSpace(channel.GuideID) != "" {
			return true
		}
	}
	return false
}

func namespaceXtreamChannel(channel *model.Channel, source config.XtreamSource) {
	channel.SourceID = "xtream-source:" + source.ID
	if source.ID == "primary" {
		return
	}
	channel.ID = "xtream:" + source.ID + ":" + strings.TrimPrefix(channel.ID, "xtream:")
	channel.CategoryID = source.ID + ":" + channel.CategoryID
}

func namespaceXtreamContent(content *model.ContentState, source config.XtreamSource) {
	if source.ID == "primary" {
		return
	}
	for index := range content.LiveCategories {
		content.LiveCategories[index].ID = source.ID + ":" + content.LiveCategories[index].ID
		content.LiveCategories[index].Name = source.Name + " · " + content.LiveCategories[index].Name
	}
	for index := range content.VODCategories {
		content.VODCategories[index].ID = source.ID + ":" + content.VODCategories[index].ID
		content.VODCategories[index].Name = source.Name + " · " + content.VODCategories[index].Name
	}
	for index := range content.SeriesCategories {
		content.SeriesCategories[index].ID = source.ID + ":" + content.SeriesCategories[index].ID
		content.SeriesCategories[index].Name = source.Name + " · " + content.SeriesCategories[index].Name
	}
	for index := range content.VODItems {
		content.VODItems[index].ID = "vod:" + source.ID + ":" + strings.TrimPrefix(content.VODItems[index].ID, "vod:")
		content.VODItems[index].CategoryID = source.ID + ":" + content.VODItems[index].CategoryID
	}
	for index := range content.SeriesItems {
		content.SeriesItems[index].ID = "series:" + source.ID + ":" + strings.TrimPrefix(content.SeriesItems[index].ID, "series:")
		content.SeriesItems[index].CategoryID = source.ID + ":" + content.SeriesItems[index].CategoryID
	}
}

func preservedProgramsForChannels(ctx context.Context, snapshot cache.Snapshot, configKey string, channels []model.Channel) ([]model.Program, error) {
	if snapshot.ConfigKey != configKey {
		return nil, nil
	}
	ids := make([]string, 0, len(channels))
	for _, channel := range channels {
		ids = append(ids, channel.ID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return snapshot.ProgramQuery(ctx, ids, math.MinInt64, math.MaxInt64)
}

func requireDispatcharrMinimumVersion(ctx context.Context, client DispatcharrClient) error {
	version, err := client.Version(ctx)
	if err != nil {
		return fmt.Errorf("dispatcharr version check failed: %w", err)
	}
	if !dispatcharrVersionAtLeast(version, config.MinimumDispatcharrVersion) {
		return fmt.Errorf("dispatcharr %s or newer is required; connected server is %s", config.MinimumDispatcharrVersion, strings.TrimSpace(version.Version.String()))
	}
	return nil
}

func xtreamConnectionSettings(settings config.Settings) (string, string, string) {
	if settings.SourceMode == config.SourceModeDirectLogin {
		return settings.DispatcharrURL, settings.DispatcharrUser, settings.DispatcharrPass
	}
	return settings.XtreamBaseURL, settings.XtreamUsername, settings.XtreamPassword
}

func selectedChannelProfile(selection string, profiles []dispatcharr.ChannelProfile) (*dispatcharr.ChannelProfile, map[string]bool, error) {
	selection = strings.TrimSpace(selection)
	if selection == "" {
		return nil, nil, nil
	}
	for _, profile := range profiles {
		if profile.ID.String() != selection && !strings.EqualFold(strings.TrimSpace(profile.Name.String()), selection) {
			continue
		}
		allowed := make(map[string]bool, len(profile.Channels))
		for _, channelID := range profile.Channels {
			if value := strings.TrimSpace(channelID.String()); value != "" {
				allowed[value] = true
			}
		}
		matched := profile
		return &matched, allowed, nil
	}
	return nil, nil, fmt.Errorf("dispatcharr channel profile %q was not found", selection)
}

func profileIDsByDispatcharrChannel(profiles []dispatcharr.ChannelProfile) map[string][]string {
	membership := map[string][]string{}
	seen := map[string]map[string]bool{}
	for _, profile := range profiles {
		profileID := strings.TrimSpace(profile.ID.String())
		if profileID == "" {
			continue
		}
		for _, channelID := range profile.Channels {
			key := strings.TrimSpace(channelID.String())
			if key == "" {
				continue
			}
			if seen[key] == nil {
				seen[key] = map[string]bool{}
			}
			if seen[key][profileID] {
				continue
			}
			seen[key][profileID] = true
			membership[key] = append(membership[key], profileID)
		}
	}
	return membership
}

func directSourceWithProfiles(profiles []dispatcharr.ChannelProfile, selected *dispatcharr.ChannelProfile, profilesErr error, currentUser dispatcharr.CurrentUser, currentUserErr error) model.Source {
	source := model.LiveTVSource(model.SourceModeDirectLogin)
	access := &model.ProfileAccess{}
	source.ProfileAccess = access
	if profilesErr != nil {
		access.Status = "unavailable"
		access.Message = "Dispatcharr channel profiles could not be loaded: " + profilesErr.Error()
		return source
	}
	access.Status = "empty"
	access.Message = "No Channel Profiles are assigned to the configured Dispatcharr account."
	if currentUserErr == nil && currentUser.UserLevel > 0 && currentUser.UserLevel < 10 {
		access.Status = "all_access"
		access.Message = "Dispatcharr grants this account All profile access, but does not enumerate unrestricted profiles for non-admin users. Assign specific profiles or connect with a Dispatcharr admin/API key."
	}
	if len(profiles) > 0 {
		access.Status = "available"
		access.ProfileCount = len(profiles)
		access.Message = ""
		source.Profiles = make([]model.ChannelProfile, 0, len(profiles))
		for _, profile := range profiles {
			access.ChannelMembershipCount += len(profile.Channels)
			source.Profiles = append(source.Profiles, model.ChannelProfile{
				ID:           profile.ID.String(),
				Name:         profile.Name.String(),
				ChannelCount: len(profile.Channels),
			})
		}
	}
	if selected != nil {
		source.ChannelProfile = &model.ChannelProfile{
			ID:           selected.ID.String(),
			Name:         selected.Name.String(),
			ChannelCount: len(selected.Channels),
		}
	}
	return source
}

func (s *Service) xmltvProgramsForChannels(ctx context.Context, rawURL string, channels []model.Channel) ([]model.Program, error) {
	doc, err := s.xmltvDocument(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return programsFromXMLTVDocument(channels, doc), nil
}

func (s *Service) xmltvDocument(ctx context.Context, rawURL string) (xmltv.Document, error) {
	return s.fetchXMLTV(ctx, rawURL, "custom")
}

func programsFromXMLTVDocument(channels []model.Channel, doc xmltv.Document) []model.Program {
	channelByGuideID := map[string]string{}
	for _, channel := range channels {
		if channel.GuideID != "" {
			channelByGuideID[channel.GuideID] = channel.ID
		}
	}
	programs := make([]model.Program, 0, len(doc.Programmes))
	for _, programme := range doc.Programmes {
		channelID := channelByGuideID[programme.Channel]
		if channelID == "" {
			continue
		}
		programs = append(programs, mapping.MapXMLTVProgramme(channelID, programme))
	}
	return programs
}

func mergeAlternateEPGPrograms(channels []model.Channel, provider []model.Program, doc xmltv.Document, policy string) ([]model.Program, matching.AlternateEPGCoverage) {
	matched := matching.MatchAlternateEPGChannels(channels, doc)
	alternate := make([]model.Program, 0, len(doc.Programmes))
	for _, programme := range doc.Programmes {
		for _, channelID := range matched.ChannelIDsByXMLTVID[strings.ToLower(strings.TrimSpace(programme.Channel))] {
			alternate = append(alternate, mapping.MapXMLTVProgramme(channelID, programme))
		}
	}
	coverage := matched.Coverage(doc)
	if len(alternate) == 0 {
		return provider, coverage
	}
	alternateChannels := map[string]bool{}
	for _, program := range alternate {
		alternateChannels[program.ChannelID] = true
	}
	result := make([]model.Program, 0, len(provider)+len(alternate))
	providerByChannel := map[string][]model.Program{}
	for _, program := range provider {
		providerByChannel[program.ChannelID] = append(providerByChannel[program.ChannelID], program)
		if policy == config.AlternateEPGPolicyPreferAlternate && alternateChannels[program.ChannelID] {
			continue
		}
		result = append(result, program)
	}
	for _, program := range alternate {
		if policy == config.AlternateEPGPolicyFillMissing && overlapsAnyProgram(program, providerByChannel[program.ChannelID]) {
			continue
		}
		result = append(result, program)
	}
	return result, coverage
}

func overlapsAnyProgram(candidate model.Program, existing []model.Program) bool {
	if candidate.StartUnix <= 0 || candidate.EndUnix <= candidate.StartUnix {
		return false
	}
	for _, program := range existing {
		if program.StartUnix < candidate.EndUnix && program.EndUnix > candidate.StartUnix {
			return true
		}
	}
	return false
}

func (s *Service) xtreamProgramsForSource(ctx context.Context, source config.XtreamSource, channels []model.Channel) ([]model.Program, error) {
	providerURL, err := xtreamXMLTVURL(source)
	if err != nil {
		return nil, err
	}
	providerPrograms, providerErr := s.xmltvProgramsForChannels(ctx, providerURL, channels)
	if !source.AlternateEPGEnabled || strings.TrimSpace(source.AlternateEPGURL) == "" {
		return providerPrograms, providerErr
	}

	doc, alternateErr := s.xmltvDocument(ctx, source.AlternateEPGURL)
	if alternateErr != nil {
		if providerErr != nil {
			return nil, fmt.Errorf("provider guide failed: %v; alternate EPG failed: %w", providerErr, alternateErr)
		}
		log.Printf("xtream: alternate EPG source %q unavailable; keeping provider guide: %v", source.ID, alternateErr)
		return providerPrograms, nil
	}
	merged, coverage := mergeAlternateEPGPrograms(channels, providerPrograms, doc, source.EffectiveAlternateEPGPolicy())
	log.Printf("xtream: alternate EPG source %q matched %d/%d channels and supplied %d programs", source.ID, coverage.MatchedChannels, coverage.MatchedChannels+coverage.UnmatchedChannels, coverage.ProgramCount)
	if providerErr != nil && coverage.ProgramCount == 0 {
		return nil, providerErr
	}
	return merged, nil
}

func programsForM3UEntries(entries []m3u.Entry, channels []model.Channel, doc xmltv.Document) []model.Program {
	matcher := matching.NewIndex(doc)
	programsByGuideID := make(map[string][]xmltv.Programme, len(doc.Channels))
	for _, programme := range doc.Programmes {
		key := strings.ToLower(strings.TrimSpace(programme.Channel))
		programsByGuideID[key] = append(programsByGuideID[key], programme)
	}

	programs := make([]model.Program, 0, len(doc.Programmes))
	for index, entry := range entries {
		if index >= len(channels) {
			break
		}
		matchedChannel, ok := matcher.Match(entry)
		if !ok {
			continue
		}
		for _, programme := range programsByGuideID[strings.ToLower(strings.TrimSpace(matchedChannel.ID))] {
			programs = append(programs, mapping.MapXMLTVProgramme(channels[index].ID, programme))
		}
	}
	return programs
}

func (s *Service) preservedPrograms(ctx context.Context, settings config.Settings, channels []model.Channel) ([]model.Program, error) {
	snapshot := s.store.Current()
	if snapshot.ConfigKey != config.CatalogCacheKey(settings) {
		return nil, nil
	}
	channelIDs := make(map[string]bool, len(channels))
	for _, channel := range channels {
		channelIDs[channel.ID] = true
	}
	if snapshot.Guide != nil {
		complete := true
		for _, id := range snapshot.Guide.Channels {
			if id != "" && !channelIDs[id] {
				complete = false
				break
			}
		}
		if complete {
			return nil, nil
		}
		ids := make([]string, 0, len(channelIDs))
		for id := range channelIDs {
			ids = append(ids, id)
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		programs, err := snapshot.ProgramQuery(ctx, ids, math.MinInt64, math.MaxInt64)
		if err != nil {
			return nil, err
		}
		return programs, nil
	}
	programs := make([]model.Program, 0, len(snapshot.Catalog.Programs))
	for _, program := range snapshot.Catalog.Programs {
		if channelIDs[program.ChannelID] {
			programs = append(programs, program)
		}
	}
	return programs, nil
}

func (s *Service) preservedContent(settings config.Settings) model.ContentState {
	snapshot := s.store.Current()
	if snapshot.ConfigKey != config.CatalogCacheKey(settings) {
		return model.ContentState{}
	}
	return snapshot.Catalog.Content
}

func mergePreservedContent(fresh, preserved model.ContentState) model.ContentState {
	fresh.VODCategories = preserved.VODCategories
	fresh.SeriesCategories = preserved.SeriesCategories
	fresh.VODItems = preserved.VODItems
	fresh.SeriesItems = preserved.SeriesItems
	return fresh
}

func sortChannelsByLineupNumber(channels []model.Channel) {
	sort.SliceStable(channels, func(i, j int) bool {
		leftNumber, leftOK := leadingChannelNumber(channels[i].Number)
		rightNumber, rightOK := leadingChannelNumber(channels[j].Number)
		if leftOK && rightOK && leftNumber != rightNumber {
			return leftNumber < rightNumber
		}
		if leftOK != rightOK {
			return leftOK
		}
		left := strings.TrimSpace(strings.ToLower(channels[i].Number))
		right := strings.TrimSpace(strings.ToLower(channels[j].Number))
		if left != "" && right != "" && left != right {
			return left < right
		}
		return false
	})
}

func leadingChannelNumber(value string) (float64, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	end := 0
	dotSeen := false
	for end < len(value) {
		ch := value[end]
		if ch >= '0' && ch <= '9' {
			end++
			continue
		}
		if ch == '.' && !dotSeen {
			dotSeen = true
			end++
			continue
		}
		break
	}
	if end == 0 || value[:end] == "." {
		return 0, false
	}
	number, err := strconv.ParseFloat(value[:end], 64)
	return number, err == nil
}

func firstPresent(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func loadXtreamAppCatalog(ctx context.Context, client xtreamAppCatalogClient, includeExtended bool) model.ContentState {
	content := model.ContentState{}
	if categories, err := client.LiveCategories(ctx); err == nil {
		content.LiveCategories = make([]model.Category, 0, len(categories))
		for _, category := range categories {
			content.LiveCategories = append(content.LiveCategories, mapping.MapLiveCategory(category))
		}
	}
	if !includeExtended {
		return content
	}
	if categories, err := client.VODCategories(ctx); err == nil {
		content.VODCategories = make([]model.Category, 0, len(categories))
		for _, category := range categories {
			content.VODCategories = append(content.VODCategories, mapping.MapVODCategory(category))
		}
	}
	if streams, err := client.VODStreams(ctx); err == nil {
		content.VODItems = make([]model.VODItem, 0, len(streams))
		for _, stream := range streams {
			content.VODItems = append(content.VODItems, mapping.MapVODItem(stream))
		}
	}
	if categories, err := client.SeriesCategories(ctx); err == nil {
		content.SeriesCategories = make([]model.Category, 0, len(categories))
		for _, category := range categories {
			content.SeriesCategories = append(content.SeriesCategories, mapping.MapSeriesCategory(category))
		}
	}
	if series, err := client.Series(ctx); err == nil {
		content.SeriesItems = make([]model.SeriesItem, 0, len(series))
		for _, item := range series {
			content.SeriesItems = append(content.SeriesItems, mapping.MapSeriesItem(item))
		}
	}
	return content
}

func hasTightDeadline(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < 45*time.Second
}

func (s *Service) RefreshEPGNow(ctx context.Context, settings config.Settings, nowUnix int64) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	if usesDispatcharrAPI(settings) {
		if err := s.syncNow(ctx, settings, nowUnix, syncOptions{exactGuide: true}); err != nil {
			s.store.RecordEPGFailure(nowUnix, err.Error())
			_ = s.persistSnapshot()
			return err
		}
		return nil
	}
	if settings.EffectiveSourceMode() == config.SourceModeXtream {
		return s.refreshXtreamEPG(ctx, settings, nowUnix)
	}
	if _, err := epgURL(settings); err != nil {
		return s.syncNow(ctx, settings, nowUnix, syncOptions{exactGuide: true})
	}
	if err := s.refreshEPG(ctx, settings, nowUnix); err != nil {
		s.store.RecordEPGFailure(nowUnix, err.Error())
		_ = s.persistSnapshot()
		return err
	}
	return nil
}

func (s *Service) RefreshGuideOnlyNow(ctx context.Context, settings config.Settings, nowUnix int64) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	current := s.store.Current()
	if current.ConfigKey != "" && current.ConfigKey != config.CatalogCacheKey(settings) {
		return s.SyncNow(ctx, settings, nowUnix)
	}
	if usesDispatcharrAPI(settings) {
		programs, err := s.dispatcharrGuidePrograms(ctx, settings, nowUnix)
		if err != nil {
			s.store.RecordEPGFailure(nowUnix, err.Error())
			_ = s.persistSnapshot()
			return err
		}
		return s.replacePrograms(programs, nowUnix)
	}
	if settings.EffectiveSourceMode() == config.SourceModeXtream {
		return s.refreshXtreamEPG(ctx, settings, nowUnix)
	}
	if _, err := epgURL(settings); err != nil {
		return s.SyncNow(ctx, settings, nowUnix)
	}
	if err := s.refreshEPG(ctx, settings, nowUnix); err != nil {
		s.store.RecordEPGFailure(nowUnix, err.Error())
		_ = s.persistSnapshot()
		return err
	}
	return nil
}

// RefreshGuideChannelsNow refreshes only the channels currently visible to the
// client. Xtream catalogs can contain tens of thousands of streams, while a
// Silo HTTP route has a short request deadline.
func (s *Service) RefreshGuideChannelsNow(ctx context.Context, settings config.Settings, channelIDs []string, nowUnix int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	snapshot := s.store.Current()
	if snapshot.ConfigKey != "" && snapshot.ConfigKey != config.CatalogCacheKey(settings) {
		return context.Canceled
	}
	if err := settings.Validate(); err != nil {
		return err
	}
	if settings.EffectiveSourceMode() != config.SourceModeXtream || len(channelIDs) == 0 {
		return s.RefreshGuideOnlyNow(ctx, settings, nowUnix)
	}
	requested := make(map[string]bool, len(channelIDs))
	for _, channelID := range channelIDs {
		requested[strings.TrimSpace(channelID)] = true
	}
	alternateSourceIDs := map[string]bool{}
	providerRequested := make(map[string]bool, len(requested))
	for channelID := range requested {
		providerRequested[channelID] = true
	}
	for _, channel := range s.store.Current().Catalog.Channels {
		if !requested[channel.ID] {
			continue
		}
		if source, ok := settings.XtreamSourceByID(xtreamChannelSourceID(channel)); ok && source.AlternateEPGEnabled {
			alternateSourceIDs[source.ID] = true
			delete(providerRequested, channel.ID)
		}
	}
	if len(alternateSourceIDs) > 0 {
		if err := s.refreshXtreamEPGSources(ctx, settings, alternateSourceIDs, nowUnix); err != nil {
			return err
		}
		if len(providerRequested) == 0 {
			return nil
		}
	}
	return s.refreshXtreamEPGChannels(ctx, settings, providerRequested, nowUnix)
}

func (s *Service) refreshXtreamEPG(ctx context.Context, settings config.Settings, nowUnix int64) error {
	return s.refreshXtreamEPGSources(ctx, settings, nil, nowUnix)
}

func (s *Service) refreshXtreamEPGSources(ctx context.Context, settings config.Settings, sourceIDs map[string]bool, nowUnix int64) error {
	snapshot := s.store.Current()
	programs := make([]model.Program, 0)
	if len(sourceIDs) > 0 {
		retained := []model.Channel{}
		for _, channel := range snapshot.Catalog.Channels {
			if !sourceIDs[xtreamChannelSourceID(channel)] {
				retained = append(retained, channel)
			}
		}
		var err error
		programs, err = preservedProgramsForChannels(ctx, snapshot, snapshot.ConfigKey, retained)
		if err != nil {
			return err
		}
	}
	freshSources := 0
	var firstErr error
	for _, source := range settings.EffectiveXtreamSources() {
		if len(sourceIDs) > 0 && !sourceIDs[source.ID] {
			continue
		}
		channels := xtreamChannelsForSource(snapshot.Catalog.Channels, source.ID)
		if len(channels) == 0 {
			continue
		}
		sourcePrograms, err := s.xtreamProgramsForSource(ctx, source, channels)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("refresh Xtream source %q guide: %w", source.ID, err)
			}
			preserved, readErr := preservedProgramsForChannels(ctx, snapshot, config.CatalogCacheKey(settings), channels)
			if readErr != nil {
				return readErr
			}
			programs = append(programs, preserved...)
			continue
		}
		if len(sourcePrograms) == 0 {
			if firstErr == nil {
				firstErr = fmt.Errorf("Xtream source %q returned no guide programs", source.ID)
			}
			preserved, readErr := preservedProgramsForChannels(ctx, snapshot, config.CatalogCacheKey(settings), channels)
			if readErr != nil {
				return readErr
			}
			programs = append(programs, preserved...)
			continue
		}
		freshSources++
		programs = append(programs, sourcePrograms...)
	}
	if freshSources == 0 && firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.replacePrograms(programs, nowUnix)
}

func xtreamChannelsForSource(channels []model.Channel, sourceID string) []model.Channel {
	sourceID = normalizedXtreamSourceID(sourceID)
	result := make([]model.Channel, 0)
	for _, channel := range channels {
		if xtreamChannelSourceID(channel) == sourceID {
			result = append(result, channel)
		}
	}
	return result
}

func xtreamXMLTVURL(source config.XtreamSource) (string, error) {
	rawURL, err := providerXMLTVURL(source.BaseURL, source.Username, source.Password)
	if err != nil {
		return "", fmt.Errorf("parse Xtream source %q base url: %w", source.ID, err)
	}
	return rawURL, nil
}

func normalizedXtreamSourceID(sourceID string) string {
	sourceID = strings.TrimPrefix(strings.TrimSpace(sourceID), "xtream-source:")
	if sourceID == "" {
		return "primary"
	}
	return sourceID
}

func xtreamChannelSourceID(channel model.Channel) string {
	return normalizedXtreamSourceID(channel.SourceID)
}

func (s *Service) refreshXtreamEPGChannels(ctx context.Context, settings config.Settings, requested map[string]bool, nowUnix int64) error {
	snapshot := s.store.Current()
	if len(snapshot.Catalog.Channels) == 0 {
		return s.SyncNow(ctx, settings, nowUnix)
	}
	type epgJob struct {
		channel  model.Channel
		streamID int64
		client   XtreamClient
	}
	clients := make(map[string]XtreamClient)
	for _, source := range settings.EffectiveXtreamSources() {
		clients[source.ID] = s.xtreamFactory(source.BaseURL, source.Username, source.Password)
	}
	jobs := make([]epgJob, 0, len(snapshot.Catalog.Channels))
	for _, channel := range snapshot.Catalog.Channels {
		if requested != nil && !requested[channel.ID] {
			continue
		}
		sourceID := xtreamChannelSourceID(channel)
		client := clients[sourceID]
		streamID, ok := xtreamStreamID(channel.ID, sourceID)
		if client == nil || !ok {
			continue
		}
		jobs = append(jobs, epgJob{channel: channel, streamID: streamID, client: client})
	}
	if len(jobs) == 0 {
		return fmt.Errorf("no Xtream channels were available for guide refresh")
	}
	workerCount := 12
	if len(jobs) < workerCount {
		workerCount = len(jobs)
	}
	jobQueue := make(chan epgJob)
	programs := make([]model.Program, 0)
	var programsMu sync.Mutex
	var failuresMu sync.Mutex
	failures := 0
	var firstErr error
	var workers sync.WaitGroup
	for worker := 0; worker < workerCount; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range jobQueue {
				epg, err := job.client.ShortEPG(ctx, job.streamID)
				if err != nil {
					failuresMu.Lock()
					failures++
					if firstErr == nil {
						firstErr = err
					}
					failuresMu.Unlock()
					continue
				}
				mapped := make([]model.Program, 0, len(epg.EPGListings))
				for _, listing := range epg.EPGListings {
					mapped = append(mapped, mapping.MapXtreamProgram(job.channel.ID, listing))
				}
				programsMu.Lock()
				programs = append(programs, mapped...)
				programsMu.Unlock()
			}
		}()
	}
	for _, job := range jobs {
		select {
		case jobQueue <- job:
		case <-ctx.Done():
			close(jobQueue)
			workers.Wait()
			return ctx.Err()
		}
	}
	close(jobQueue)
	workers.Wait()
	if failures == len(jobs) && firstErr != nil {
		return fmt.Errorf("all Xtream guide requests failed: %w", firstErr)
	}
	if requested != nil {
		retained := []model.Channel{}
		for _, channel := range snapshot.Catalog.Channels {
			if !requested[channel.ID] {
				retained = append(retained, channel)
			}
		}
		merged, err := preservedProgramsForChannels(ctx, snapshot, snapshot.ConfigKey, retained)
		if err != nil {
			return err
		}
		programs = append(merged, programs...)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.replacePrograms(programs, nowUnix)
}

func xtreamStreamID(channelID string, sourceID string) (int64, bool) {
	prefix := "xtream:"
	if sourceID != "" && sourceID != "primary" {
		prefix += sourceID + ":"
	}
	if !strings.HasPrefix(channelID, prefix) {
		return 0, false
	}
	streamID, err := strconv.ParseInt(strings.TrimPrefix(channelID, prefix), 10, 64)
	return streamID, err == nil && streamID > 0
}

func (s *Service) ForceSyncNow(ctx context.Context, settings config.Settings, nowUnix int64) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	if err := s.syncNow(ctx, settings, nowUnix, syncOptions{exactGuide: true}); err != nil {
		s.store.RecordEPGFailure(nowUnix, err.Error())
		_ = s.persistSnapshot()
		return err
	}
	return nil
}

func (s *Service) dispatcharrGuidePrograms(ctx context.Context, settings config.Settings, nowUnix int64) ([]model.Program, error) {
	client := s.dispatcharrFactory(settings)
	if err := requireDispatcharrMinimumVersion(ctx, client); err != nil {
		return nil, err
	}
	upstreamChannels, err := client.Channels(ctx)
	if err != nil {
		return nil, err
	}
	profiles, _ := client.ChannelProfiles(ctx)
	_, allowedChannels, err := selectedChannelProfile(settings.ChannelProfile, profiles)
	if err != nil {
		return nil, err
	}

	channelByGuideID := map[string]string{}
	channelByUpstreamID := map[string]string{}
	for _, upstream := range upstreamChannels {
		if upstream.HiddenFromOutput {
			continue
		}
		if allowedChannels != nil && !allowedChannels[upstream.ID.String()] {
			continue
		}
		channel := mapping.MapDispatcharrChannel(upstream, client.LiveStreamURL(upstream.UUID.String()))
		if channel.GuideID != "" {
			channelByGuideID[channel.GuideID] = channel.ID
		}
		if upstream.EffectiveEPGDataID.String() != "" {
			channelByGuideID[upstream.EffectiveEPGDataID.String()] = channel.ID
		}
		if upstream.UUID.String() != "" {
			channelByGuideID[upstream.UUID.String()] = channel.ID
		}
		if upstream.ID.String() != "" {
			channelByUpstreamID[upstream.ID.String()] = channel.ID
		}
	}

	programs := make([]model.Program, 0)
	programIDs := map[string]struct{}{}
	var guideErr error
	if upstreamPrograms, err := client.Programs(ctx); err == nil {
		for _, upstream := range upstreamPrograms {
			channelID := channelByGuideID[upstream.TVGID.String()]
			if channelID == "" {
				continue
			}
			program := mapping.MapDispatcharrProgram(channelID, upstream)
			programs = append(programs, program)
			programIDs[program.ID] = struct{}{}
		}
	} else {
		guideErr = err
	}

	if !hasTightDeadline(ctx) {
		start, end := dispatcharrGuideSearchWindow(nowUnix)
		if upstreamPrograms, err := client.SearchPrograms(ctx, start, end); err == nil {
			for _, upstream := range upstreamPrograms {
				channelID := ""
				for _, channel := range upstream.Channels {
					if mapped := channelByUpstreamID[channel.ID.String()]; mapped != "" {
						channelID = mapped
						break
					}
				}
				if channelID == "" {
					continue
				}
				program := mapping.MapDispatcharrProgram(channelID, upstream.Program)
				if _, ok := programIDs[program.ID]; ok {
					continue
				}
				programs = append(programs, program)
				programIDs[program.ID] = struct{}{}
			}
		} else if guideErr == nil {
			guideErr = err
		}
	}
	if len(programs) == 0 && guideErr != nil {
		return nil, guideErr
	}
	return programs, nil
}

func usesDispatcharrAPI(settings config.Settings) bool {
	mode := settings.EffectiveSourceMode()
	return mode == config.SourceModeDirectLogin || mode == config.SourceModeAPIKey
}

func syncHealth(nowUnix int64, programCount int) model.SyncHealth {
	health := model.SyncHealth{LastSuccessUnix: nowUnix}
	if programCount > 0 {
		health.EPGStatus = "ok"
		health.EPGProgramCount = programCount
		health.EPGLastSuccessUnix = nowUnix
	}
	return health
}

func (s *Service) syncHealthForOperation(settings config.Settings, nowUnix int64, programCount int, options syncOptions) model.SyncHealth {
	if !options.channelsOnly {
		return syncHealth(nowUnix, programCount)
	}
	current := s.store.Current()
	if current.ConfigKey != config.CatalogCacheKey(settings) {
		return model.SyncHealth{LastSuccessUnix: nowUnix}
	}
	health := current.Health
	health.LastSuccessUnix = nowUnix
	health.LastFailureUnix = 0
	health.LastError = ""
	health.EPGProgramCount = programCount
	return health
}

func epgURL(settings config.Settings) (string, error) {
	if settings.SourceMode == config.SourceModeM3UXMLTV && strings.TrimSpace(settings.EPGXMLURL) != "" {
		return strings.TrimSpace(settings.EPGXMLURL), nil
	}
	if settings.SourceMode == config.SourceModeXtream && strings.TrimSpace(settings.EPGXMLURL) != "" {
		return strings.TrimSpace(settings.EPGXMLURL), nil
	}
	baseURL, username, password := epgConnectionSettings(settings)
	if baseURL == "" || username == "" || password == "" {
		return "", fmt.Errorf("epg connection settings are required")
	}
	rawURL, err := providerXMLTVURL(baseURL, username, password)
	if err != nil {
		return "", fmt.Errorf("parse epg base url: %w", err)
	}
	return rawURL, nil
}

func providerXMLTVURL(baseURL string, username string, password string) (string, error) {
	endpoint, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "", sharedhttp.RedactErrorURL(err)
	}
	endpoint.Path = "/xmltv.php"
	query := endpoint.Query()
	query.Set("username", username)
	query.Set("password", password)
	endpoint.RawQuery = query.Encode()
	return endpoint.String(), nil
}

func epgConnectionSettings(settings config.Settings) (string, string, string) {
	if settings.SourceMode == config.SourceModeDirectLogin {
		return settings.DispatcharrURL, settings.DispatcharrUser, settings.DispatcharrPass
	}
	if settings.SourceMode == config.SourceModeXtream {
		return settings.XtreamBaseURL, settings.XtreamUsername, settings.XtreamPassword
	}
	return "", "", ""
}

func (s *Service) refreshEPG(ctx context.Context, settings config.Settings, nowUnix int64) error {
	rawURL, err := epgURL(settings)
	if err != nil {
		return err
	}
	doc, err := s.fetchXMLTV(ctx, rawURL, "epg")
	if err != nil {
		return err
	}

	snapshot := s.store.Current()
	programs := programsFromXMLTVDocument(snapshot.Catalog.Channels, doc)
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.replacePrograms(programs, nowUnix)
}
