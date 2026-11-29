package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// directURLBannerPendingKey marks an install that kept "Allow direct provider URLs" on only
// because it was upgraded from a version without the setting (D-L5). The admin page shows a
// warning until an admin dismisses it, and one dismissal hides it for every admin.
const directURLBannerPendingKey = "directURLBannerPending"

// installEvidence is what the plugin can see about this install the first time a version with
// the direct-URL default runs. Each field is read before normalization fills in defaults, so a
// missing setting really means it was never saved.
type installEvidence struct {
	// SettingsSaved: an admin settings file exists, or Silo holds saved admin settings. Silo's
	// copy reaches the plugin only when Silo passes it in its runtime settings, which current
	// versions don't, so in practice this is the file. An install that lost its file but kept
	// settings only in Silo counts as new unless another field says otherwise.
	SettingsSaved bool
	// DirectURLsSaved is allowDirectProviderURLs as it was saved; nil when it never was.
	DirectURLsSaved *bool
	// RegisteredSources counts the sources on the admin Sources tab.
	RegisteredSources int
	// SiloSourceConfigured: an Xtream server is set in Silo's plugin settings. Silo may deliver
	// those after the first request, so false here is weaker evidence than a true elsewhere.
	SiloSourceConfigured bool
	// CatalogChannels is the channel count in the catalog snapshot loaded at startup. Above
	// zero means this install has synced with a provider before.
	CatalogChannels int
}

// directURLStart is what to store on first run. Save false leaves the stored settings alone.
type directURLStart struct {
	Save          bool
	Allow         bool
	BannerPending bool
}

// decideDirectURLStart picks the starting value of allowDirectProviderURLs (D-L5):
//
//   - A new install starts with direct URLs off and no banner.
//   - An install that existed before this version, but never saved the setting, keeps direct
//     URLs on (so nothing stops playing) and gets the one-time banner.
//   - An install that already saved the setting, either way, is left alone.
//
// This runs once per process. After it saves, the setting exists, so later runs fall into the
// last case.
//
// Any one sign of earlier use counts as an existing install. The two mistakes aren't equal:
// calling an existing install new silently stops TS, VOD and catch-up for its viewers, while
// calling a new install existing only leaves direct URLs on behind a banner that says so.
func decideDirectURLStart(evidence installEvidence) directURLStart {
	if evidence.DirectURLsSaved != nil {
		return directURLStart{}
	}
	existing := evidence.SettingsSaved || evidence.RegisteredSources > 0 ||
		evidence.SiloSourceConfigured || evidence.CatalogChannels > 0
	if !existing {
		return directURLStart{Save: true}
	}
	return directURLStart{Save: true, Allow: true, BannerPending: true}
}

// rawAdminSettingsLoader reads saved admin settings exactly as stored.
type rawAdminSettingsLoader interface {
	LoadRaw() ([]byte, bool, error)
}

// LoadRaw returns the admin settings file without normalizing it, so callers can tell a setting
// that was saved from one that normalization would fill in.
func (s *FileAdminSettingsStorage) LoadRaw() ([]byte, bool, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil, false, nil
	}
	return data, true, nil
}

// savedBool returns key from raw settings JSON when it was saved as a boolean.
func savedBool(raw []byte, key string) *bool {
	var payload map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	if value, ok := payload[key].(bool); ok {
		return &value
	}
	return nil
}

func (s *HTTPRoutesServer) directURLEvidence() (installEvidence, error) {
	var evidence installEvidence
	if loader, ok := s.adminStorage.(rawAdminSettingsLoader); ok {
		raw, saved, err := loader.LoadRaw()
		if err != nil {
			return installEvidence{}, err
		}
		if saved {
			evidence.SettingsSaved = true
			evidence.DirectURLsSaved = savedBool(raw, allowDirectProviderURLsKey)
		}
	}
	if s.settingsProvider != nil {
		current := s.settingsProvider()
		if silo := current.AdminSettings; len(silo) > 0 && strings.TrimSpace(string(silo)) != "{}" {
			evidence.SettingsSaved = true
			if evidence.DirectURLsSaved == nil {
				evidence.DirectURLsSaved = savedBool(silo, allowDirectProviderURLsKey)
			}
		}
		evidence.SiloSourceConfigured = strings.TrimSpace(current.XtreamBaseURL) != ""
	}
	if s.sourceRegistry != nil {
		sources, err := s.sourceRegistry.Load()
		if err != nil {
			return installEvidence{}, err
		}
		evidence.RegisteredSources = len(sources)
	}
	if s.store != nil {
		evidence.CatalogChannels = len(s.store.Current().Catalog.Channels)
	}
	return evidence, nil
}

// directURLRetryDelay is how long a failed first-run decision waits before it is tried again.
// Until it succeeds, a missing setting falls back to direct URLs on, so no existing viewer loses
// a stream because of a transient read or write error.
const directURLRetryDelay = 30 * time.Second

// ensureDirectURLStart applies the first-run decision until it succeeds once in this process.
// Tenants share the admin's settings, so only the shared server runs it. Every path that reads or
// writes admin settings calls it first, so nothing can save the setting before the decision does.
func (s *HTTPRoutesServer) ensureDirectURLStart() {
	if s == nil || s.adminSettingsFrom != nil || s.adminStorage == nil {
		return
	}
	s.directURLMu.Lock()
	defer s.directURLMu.Unlock()
	if s.directURLDone || time.Now().Before(s.directURLRetryAt) {
		return
	}
	if err := s.applyDirectURLStart(); err != nil {
		s.directURLRetryAt = time.Now().Add(directURLRetryDelay)
		log.Printf("xtream: set the direct-URL default (retrying in %s): %v", directURLRetryDelay, err)
		return
	}
	s.directURLDone = true
}

func (s *HTTPRoutesServer) applyDirectURLStart() error {
	evidence, err := s.directURLEvidence()
	if err != nil {
		return err
	}
	decision := decideDirectURLStart(evidence)
	if !decision.Save {
		return nil
	}
	return s.updateAdminSettings(func(settings map[string]any) {
		settings[allowDirectProviderURLsKey] = decision.Allow
		settings[directURLBannerPendingKey] = decision.BannerPending
	})
}

// updateAdminSettings changes the saved admin settings and stores them the way a normal admin
// save does: the settings file first, then Silo's plugin settings, and the in-memory copy only
// once Silo has them.
func (s *HTTPRoutesServer) updateAdminSettings(change func(map[string]any)) error {
	settings := map[string]any{}
	if saved, ok, err := s.adminStorage.Load(); err != nil {
		return err
	} else if ok {
		if err := json.Unmarshal(saved, &settings); err != nil {
			return err
		}
	} else if s.settingsProvider != nil && len(s.settingsProvider().AdminSettings) > 0 {
		_ = json.Unmarshal(s.settingsProvider().AdminSettings, &settings)
	}
	change(settings)
	normalized := normalizeAdminSettingsPayload(settings)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	if err := s.adminStorage.Save(encoded); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.persistAdminSettings(ctx, normalized); err != nil {
		return err
	}
	s.store.SetAdminSettings(encoded)
	return nil
}

// storedBannerPending reports whether the saved admin settings still show the direct-URL banner,
// reading them without loading them into memory.
func (s *HTTPRoutesServer) storedBannerPending() bool {
	if s.adminStorage != nil {
		if saved, ok, err := s.adminStorage.Load(); err == nil && ok {
			pending := savedBool(saved, directURLBannerPendingKey)
			return pending != nil && *pending
		}
	}
	pending := savedBool(s.store.AdminSettings(), directURLBannerPendingKey)
	return pending != nil && *pending
}

// handleDismissDirectURLBanner hides the upgrade banner for every admin.
func (s *HTTPRoutesServer) handleDismissDirectURLBanner(request *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	if request.GetMethod() != http.MethodPost {
		return textResponse(http.StatusMethodNotAllowed, "use POST"), nil
	}
	if !s.adminSettingsAuthorized(request) {
		return textResponse(http.StatusForbidden, "Silo administrator access is required"), nil
	}
	if s.adminStorage == nil {
		return textResponse(http.StatusServiceUnavailable, "admin settings are unavailable"), nil
	}
	s.ensureDirectURLStart()
	if err := s.updateAdminSettings(func(settings map[string]any) {
		settings[directURLBannerPendingKey] = false
	}); err != nil {
		log.Printf("xtream: dismiss the direct-URL banner: %v", err)
		return textResponse(http.StatusInternalServerError, "could not save admin settings"), nil
	}
	return s.respondJSON(http.StatusOK, json.RawMessage(s.store.AdminSettings()))
}
