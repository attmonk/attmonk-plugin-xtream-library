package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/upstream/xtream"
)

// authStubClient is a provider client that also reports account info, as the
// real client does. Calls are counted per username.
type authStubClient struct {
	stubXtreamClient
	username string
	log      *authLog
}

type authLog struct {
	mu     sync.Mutex
	calls  map[string]int
	info   map[string]xtream.AccountInfo
	failed map[string]bool
}

func newAuthLog() *authLog {
	return &authLog{calls: map[string]int{}, info: map[string]xtream.AccountInfo{}, failed: map[string]bool{}}
}

func (c *authStubClient) Authenticate(context.Context) (xtream.AccountInfo, error) {
	c.log.mu.Lock()
	defer c.log.mu.Unlock()
	c.log.calls[c.username]++
	if c.log.failed[c.username] {
		return xtream.AccountInfo{}, errors.New("provider rejected credentials")
	}
	return c.log.info[c.username], nil
}

func accountInfoSettings(accounts ...config.XtreamAccount) config.Settings {
	return config.Settings{SourceMode: config.SourceModeXtream, XtreamSources: []config.XtreamSource{
		{ID: "provider", Name: "Provider", BaseURL: "https://provider.example", Username: "catalog-user", Password: "catalog-secret", Enabled: true, CatalogAccountID: "catalog", Accounts: accounts},
	}}
}

func newAccountInfoService(log *authLog, store *cache.AccountInfoStore) *Service {
	streams := []xtream.LiveStream{{Num: 1, Name: "News", StreamID: 1001, CategoryID: "10"}}
	return NewService(Dependencies{
		Store:       cache.NewStore(),
		AccountInfo: store,
		XtreamFactory: func(_, username, _ string) XtreamClient {
			return &authStubClient{stubXtreamClient: stubXtreamClient{streams: streams}, username: username, log: log}
		},
	})
}

func TestSyncRecordsAccountInfoForEnabledAccountsOnly(t *testing.T) {
	t.Parallel()

	log := newAuthLog()
	log.info["catalog-user"] = xtream.AccountInfo{ExpiresUnix: 1893456000, MaxConnections: 2, ActiveConnections: 1}
	log.info["backup-user"] = xtream.AccountInfo{MaxConnections: 5}
	store := cache.NewAccountInfoStore()
	service := newAccountInfoService(log, store)
	settings := accountInfoSettings(
		config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "catalog-secret", Enabled: true, Catalog: true, Compatible: true},
		config.XtreamAccount{ID: "backup", Username: "backup-user", Password: "backup-secret", Enabled: true, Compatible: true, ConnectionLimit: 1},
		config.XtreamAccount{ID: "off", Username: "off-user", Password: "off-secret", Enabled: false, Compatible: true},
	)

	if err := service.SyncNow(context.Background(), settings, 1_700_000_000); err != nil {
		t.Fatalf("sync: %v", err)
	}

	catalog, ok := store.Get("provider", "catalog", config.AccountInfoFingerprint("https://provider.example", "catalog-user"))
	if !ok || catalog.ExpiresUnix != 1893456000 || catalog.MaxConnections != 2 || catalog.ActiveConnections != 1 || catalog.CheckedUnix != 1_700_000_000 {
		t.Fatalf("unexpected catalog record: %+v ok=%v", catalog, ok)
	}
	backup, ok := store.Get("provider", "backup", config.AccountInfoFingerprint("https://provider.example", "backup-user"))
	if !ok || backup.MaxConnections != 5 {
		t.Fatalf("unexpected backup record: %+v ok=%v", backup, ok)
	}
	if _, ok := store.Get("provider", "off", config.AccountInfoFingerprint("https://provider.example", "off-user")); ok {
		t.Fatal("disabled accounts must not be contacted or recorded")
	}
	if log.calls["off-user"] != 0 {
		t.Fatalf("disabled account was contacted %d times", log.calls["off-user"])
	}
	if log.calls["catalog-user"] != 1 || log.calls["backup-user"] != 1 {
		t.Fatalf("expected exactly one auth call per enabled account, got %v", log.calls)
	}
}

func TestSyncRecordsAccountInfoForSingleAccountSource(t *testing.T) {
	t.Parallel()

	log := newAuthLog()
	log.info["catalog-user"] = xtream.AccountInfo{MaxConnections: 4}
	store := cache.NewAccountInfoStore()
	service := newAccountInfoService(log, store)

	if err := service.SyncNow(context.Background(), accountInfoSettings(), 1_700_000_000); err != nil {
		t.Fatalf("sync: %v", err)
	}
	// A source without explicit accounts has one implicit catalog account.
	record, ok := store.Get("provider", "catalog-user", config.AccountInfoFingerprint("https://provider.example", "catalog-user"))
	if !ok || record.MaxConnections != 4 {
		t.Fatalf("expected the implicit account to be recorded, got %+v ok=%v", record, ok)
	}
}

func TestSyncKeepsLastKnownInfoWhenAuthFailsAndStillSucceeds(t *testing.T) {
	t.Parallel()

	log := newAuthLog()
	log.info["catalog-user"] = xtream.AccountInfo{ExpiresUnix: 1893456000, MaxConnections: 2}
	store := cache.NewAccountInfoStore()
	service := newAccountInfoService(log, store)
	settings := accountInfoSettings()
	if err := service.SyncNow(context.Background(), settings, 1_700_000_000); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	log.failed["catalog-user"] = true
	if err := service.SyncNow(context.Background(), settings, 1_700_000_900); err != nil {
		t.Fatalf("a failed account lookup must not fail the sync: %v", err)
	}
	record, ok := store.Get("provider", "catalog-user", config.AccountInfoFingerprint("https://provider.example", "catalog-user"))
	if !ok || record.MaxConnections != 2 || record.CheckedUnix != 1_700_000_000 {
		t.Fatalf("last known info must be kept untouched, got %+v ok=%v", record, ok)
	}
}

func TestSyncDropsInfoForRemovedAccounts(t *testing.T) {
	t.Parallel()

	log := newAuthLog()
	store := cache.NewAccountInfoStore()
	service := newAccountInfoService(log, store)
	if err := store.Put("provider", "removed", cache.AccountInfoRecord{Fingerprint: "fp", MaxConnections: 9}); err != nil {
		t.Fatal(err)
	}
	if err := store.Put("gone-source", "catalog", cache.AccountInfoRecord{Fingerprint: "fp", MaxConnections: 9}); err != nil {
		t.Fatal(err)
	}

	if err := service.SyncNow(context.Background(), accountInfoSettings(), 1_700_000_000); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, ok := store.Get("provider", "removed", "fp"); ok {
		t.Fatal("info for an account no longer configured must be dropped")
	}
	if _, ok := store.Get("gone-source", "catalog", "fp"); ok {
		t.Fatal("info for a removed source must be dropped")
	}
}

func TestSyncWithoutAccountInfoSupportMakesNoAuthCalls(t *testing.T) {
	t.Parallel()

	store := cache.NewAccountInfoStore()
	service := NewService(Dependencies{
		Store:       cache.NewStore(),
		AccountInfo: store,
		XtreamFactory: func(string, string, string) XtreamClient {
			return &stubXtreamClient{streams: []xtream.LiveStream{{Num: 1, Name: "News", StreamID: 1001, CategoryID: "10"}}}
		},
	})
	if err := service.SyncNow(context.Background(), accountInfoSettings(), 1_700_000_000); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if _, ok := store.Get("provider", "catalog-user", config.AccountInfoFingerprint("https://provider.example", "catalog-user")); ok {
		t.Fatal("a client that cannot report account info must record nothing")
	}
}

func TestSyncAccountInfoSkippedWhenDeadlineIsTight(t *testing.T) {
	t.Parallel()

	log := newAuthLog()
	store := cache.NewAccountInfoStore()
	service := newAccountInfoService(log, store)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := service.SyncNow(ctx, accountInfoSettings(), 1_700_000_000); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(log.calls) != 0 {
		t.Fatalf("a tight sync deadline must not spend time on account lookups, got %v", log.calls)
	}
}

type recordingTransport struct{ hosts []string }

func (r *recordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	r.hosts = append(r.hosts, request.URL.Host)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"user_info":{"auth":1,"max_connections":"2"}}`)), Header: http.Header{}, Request: request}, nil
}

// Per-user providers pass a restricted client; the account-info login must use it too.
func TestAccountInfoLoginUsesTheServicesHTTPClient(t *testing.T) {
	transport := &recordingTransport{}
	service := NewService(Dependencies{HTTPClient: &http.Client{Transport: transport}})
	reporter, ok := service.xtreamFactory("https://provider.example", "viewer", "secret").(xtreamAccountInfoClient)
	if !ok {
		t.Fatal("the default Xtream client must report account info")
	}
	info, err := reporter.Authenticate(context.Background())
	if err != nil || info.MaxConnections != 2 {
		t.Fatalf("authenticate: %+v %v", info, err)
	}
	if len(transport.hosts) != 1 || transport.hosts[0] != "provider.example" {
		t.Fatalf("the login must go through the supplied client, saw %v", transport.hosts)
	}
}
