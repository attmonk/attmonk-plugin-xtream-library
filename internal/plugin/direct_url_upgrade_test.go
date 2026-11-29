package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
)

func boolPointer(value bool) *bool { return &value }

// The three upgrade states from D-L5, plus the edge cases decideDirectURLStart settles.
func TestDecideDirectURLStart(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		evidence installEvidence
		want     directURLStart
	}{
		{
			name:     "new install: nothing saved, no sources, never synced",
			evidence: installEvidence{},
			want:     directURLStart{Save: true, Allow: false, BannerPending: false},
		},
		{
			name:     "existing install that never saved the setting",
			evidence: installEvidence{SettingsSaved: true, RegisteredSources: 1, CatalogChannels: 120},
			want:     directURLStart{Save: true, Allow: true, BannerPending: true},
		},
		// Any single sign of earlier use counts as existing: wrongly calling an install new
		// silently stops streams, while wrongly calling it existing only shows the banner.
		{
			name:     "settings saved, but no sources and never synced",
			evidence: installEvidence{SettingsSaved: true},
			want:     directURLStart{Save: true, Allow: true, BannerPending: true},
		},
		{
			name:     "synced before, settings never saved",
			evidence: installEvidence{CatalogChannels: 120},
			want:     directURLStart{Save: true, Allow: true, BannerPending: true},
		},
		{
			name:     "only a source configured in Silo's plugin settings",
			evidence: installEvidence{SiloSourceConfigured: true},
			want:     directURLStart{Save: true, Allow: true, BannerPending: true},
		},
		{
			name:     "only a source on the Sources tab",
			evidence: installEvidence{RegisteredSources: 1},
			want:     directURLStart{Save: true, Allow: true, BannerPending: true},
		},
		{
			name:     "existing install that saved the setting on",
			evidence: installEvidence{SettingsSaved: true, DirectURLsSaved: boolPointer(true), RegisteredSources: 1, CatalogChannels: 120},
			want:     directURLStart{Save: false},
		},
		{
			name:     "existing install that saved the setting off",
			evidence: installEvidence{SettingsSaved: true, DirectURLsSaved: boolPointer(false), RegisteredSources: 1, CatalogChannels: 120},
			want:     directURLStart{Save: false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := decideDirectURLStart(tc.evidence); got != tc.want {
				t.Fatalf("decideDirectURLStart(%+v) = %+v, want %+v", tc.evidence, got, tc.want)
			}
		})
	}
}

func upgradeTestServer(t *testing.T) (*HTTPRoutesServer, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "category-settings.json")
	server := NewHTTPRoutesServer(cache.NewStore())
	server.adminStorage = NewFileAdminSettingsStorage(path)
	server.sourceRegistry = config.NewSourceRegistry(filepath.Join(dir, "sources.json"))
	return server, path
}

func savedSettings(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	return settings
}

func TestNewInstallStartsWithDirectURLsOff(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	if server.directProviderURLsAllowed() {
		t.Fatal("a new install must start with direct provider URLs off")
	}
	settings := savedSettings(t, path)
	if settings[allowDirectProviderURLsKey] != false || settings[directURLBannerPendingKey] != false {
		t.Fatalf("saved %v, want direct URLs off and no banner", settings)
	}
}

func TestUpgradedInstallKeepsDirectURLsAndGetsTheBanner(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	if err := os.WriteFile(path, []byte(`{"sportsEnabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := server.sourceRegistry.Save([]config.XtreamSource{{ID: "home", Name: "Home", BaseURL: "https://provider.example", Username: "viewer", Password: "placeholder", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	if !server.directProviderURLsAllowed() {
		t.Fatal("an upgraded install must keep direct provider URLs on")
	}
	settings := savedSettings(t, path)
	if settings[allowDirectProviderURLsKey] != true || settings[directURLBannerPendingKey] != true || settings["sportsEnabled"] != true {
		t.Fatalf("saved %v, want direct URLs on, the banner pending and other settings kept", settings)
	}
}

func TestTheDirectURLDefaultIsAppliedOnlyOnce(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	server.ensureDirectURLStart()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	server.ensureDirectURLStart()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the second call must not save again: %v", err)
	}
}

func TestDismissingTheDirectURLBannerNeedsAnAdmin(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	if err := os.WriteFile(path, []byte(`{"allowDirectProviderURLs":true,"directURLBannerPending":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	request := func(role string) *pluginv1.HandleHTTPResponse {
		response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodPost, Path: "/dispatcharr/api/admin-settings/direct-url-banner", Headers: map[string]string{"X-Silo-User-Role": role}})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	if response := request("user"); response.GetStatusCode() != http.StatusForbidden {
		t.Fatalf("a viewer got %d, want 403", response.GetStatusCode())
	}
	if savedSettings(t, path)[directURLBannerPendingKey] != true {
		t.Fatal("a viewer must not dismiss the banner")
	}
	if response := request("admin"); response.GetStatusCode() != http.StatusOK {
		t.Fatalf("an admin got %d: %s", response.GetStatusCode(), response.GetBody())
	}
	settings := savedSettings(t, path)
	if settings[directURLBannerPendingKey] != false || settings[allowDirectProviderURLsKey] != true {
		t.Fatalf("saved %v, want the banner gone and the setting unchanged", settings)
	}
}

func postAdmin(t *testing.T, server *HTTPRoutesServer, method, path, body string) *pluginv1.HandleHTTPResponse {
	t.Helper()
	response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: method, Path: path, Body: []byte(body), Headers: map[string]string{"X-Silo-User-Role": "admin"}})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestAnInstallThatSavedDirectURLsOffIsLeftAlone(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	if err := os.WriteFile(path, []byte(`{"allowDirectProviderURLs":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if server.directProviderURLsAllowed() {
		t.Fatal("a saved off must stay off")
	}
	if savedSettings(t, path)[directURLBannerPendingKey] == true {
		t.Fatal("an install that chose off must not get the banner")
	}
}

func TestDismissingFirstStillAppliesTheNewInstallDefault(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	if response := postAdmin(t, server, http.MethodPost, "/dispatcharr/api/admin-settings/direct-url-banner", "{}"); response.GetStatusCode() != http.StatusOK {
		t.Fatalf("dismiss: %d %s", response.GetStatusCode(), response.GetBody())
	}
	if savedSettings(t, path)[allowDirectProviderURLsKey] != false {
		t.Fatal("a dismiss before any other request must not save direct URLs on for a new install")
	}
}

func TestTheDismissRouteOnlyAcceptsPost(t *testing.T) {
	t.Parallel()
	server, _ := upgradeTestServer(t)
	if response := postAdmin(t, server, http.MethodGet, "/dispatcharr/api/admin-settings/direct-url-banner", ""); response.GetStatusCode() != http.StatusMethodNotAllowed {
		t.Fatalf("GET got %d, want 405", response.GetStatusCode())
	}
}

func TestASaveCanClearTheBannerButNeverRaiseIt(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	if err := os.WriteFile(path, []byte(`{"allowDirectProviderURLs":true,"directURLBannerPending":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A stale tab, loaded before another admin dismissed the banner, posts it back as pending.
	if response := postAdmin(t, server, http.MethodPost, "/dispatcharr/api/admin-settings", `{"allowDirectProviderURLs":true,"directURLBannerPending":true}`); response.GetStatusCode() != http.StatusOK {
		t.Fatalf("save: %d %s", response.GetStatusCode(), response.GetBody())
	}
	if savedSettings(t, path)[directURLBannerPendingKey] != false {
		t.Fatal("a settings save must not bring a dismissed banner back")
	}
}

func TestTurningDirectURLsOffClearsTheBanner(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	if err := os.WriteFile(path, []byte(`{"allowDirectProviderURLs":true,"directURLBannerPending":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if response := postAdmin(t, server, http.MethodPost, "/dispatcharr/api/admin-settings", `{"allowDirectProviderURLs":false,"directURLBannerPending":true}`); response.GetStatusCode() != http.StatusOK {
		t.Fatalf("save: %d %s", response.GetStatusCode(), response.GetBody())
	}
	settings := savedSettings(t, path)
	if settings[allowDirectProviderURLsKey] != false || settings[directURLBannerPendingKey] != false {
		t.Fatalf("saved %v, want direct URLs off and the banner gone for good", settings)
	}
}

func TestATenantNeverAppliesTheDirectURLDefault(t *testing.T) {
	t.Parallel()
	shared, _ := upgradeTestServer(t)
	tenant, path := upgradeTestServer(t)
	tenant.adminSettingsFrom = shared
	tenant.ensureDirectURLStart()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a tenant must not write admin settings: %v", err)
	}
}

func TestAFailedFirstRunDecisionIsRetried(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	// A directory where the settings file should be makes the read fail.
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	server.ensureDirectURLStart()
	if server.directURLDone {
		t.Fatal("a failed decision must not count as done")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	server.ensureDirectURLStart()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the retry must wait for its delay")
	}
	server.directURLMu.Lock()
	server.directURLRetryAt = time.Now().Add(-time.Second)
	server.directURLMu.Unlock()
	server.ensureDirectURLStart()
	if savedSettings(t, path)[allowDirectProviderURLsKey] != false {
		t.Fatal("the retry must apply the new-install default")
	}
}

func TestConcurrentFirstRequestsApplyTheDefaultOnce(t *testing.T) {
	t.Parallel()
	server, path := upgradeTestServer(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if server.directProviderURLsAllowed() {
				t.Error("no request may see direct URLs on for a new install")
			}
		}()
	}
	wg.Wait()
	if savedSettings(t, path)[allowDirectProviderURLsKey] != false {
		t.Fatal("want direct URLs off")
	}
}
