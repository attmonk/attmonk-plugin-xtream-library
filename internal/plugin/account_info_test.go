package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
)

var infoNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

const (
	infoBaseURL = "https://frost.example"
	infoDay     = int64(24 * 60 * 60)
)

func infoSource(accounts ...config.XtreamAccount) config.XtreamSource {
	return config.XtreamSource{ID: "frost", Name: "Frost", BaseURL: infoBaseURL, Enabled: true, CatalogAccountID: "catalog", Accounts: accounts}
}

func infoRecord(username string, expires int64, maxConnections, active int) cache.AccountInfoRecord {
	return cache.AccountInfoRecord{Fingerprint: config.AccountInfoFingerprint(infoBaseURL, username), ExpiresUnix: expires, MaxConnections: maxConnections, ActiveConnections: active, CheckedUnix: infoNow.Unix() - 60}
}

func newInfoServer(t *testing.T, sources ...config.XtreamSource) (*HTTPRoutesServer, *cache.AccountInfoStore) {
	t.Helper()
	server := NewHTTPRoutesServerWithSettings(cache.NewStore(), func() config.Settings {
		return config.Settings{SourceMode: config.SourceModeXtream, XtreamSources: sources}
	})
	server.sourceRegistry = config.NewSourceRegistry(filepath.Join(t.TempDir(), "sources.json"))
	if err := server.sourceRegistry.Save(sources); err != nil {
		t.Fatalf("seed registry: %v", err)
	}
	server.clock = func() time.Time { return infoNow }
	store := cache.NewAccountInfoStore()
	server.setAccountInfo(store)
	return server, store
}

func adminGet(t *testing.T, server *HTTPRoutesServer) (map[string]adminAccountPayload, string) {
	t.Helper()
	response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodGet, Path: "/xtream/api/admin-sources", Headers: map[string]string{"x-silo-user-role": "admin"}})
	if err != nil || response.GetStatusCode() != http.StatusOK {
		t.Fatalf("admin sources: status=%d err=%v body=%s", response.GetStatusCode(), err, response.GetBody())
	}
	var decoded struct {
		Sources []adminSourcePayload `json:"sources"`
	}
	if err := json.Unmarshal(response.GetBody(), &decoded); err != nil {
		t.Fatalf("decode admin sources: %v", err)
	}
	accounts := map[string]adminAccountPayload{}
	for _, source := range decoded.Sources {
		for _, account := range source.Accounts {
			accounts[account.ID] = account
		}
	}
	return accounts, string(response.GetBody())
}

func TestAdminSourcesReportExpiryConnectionsAndWhichLimitApplies(t *testing.T) {
	t.Parallel()
	server, store := newInfoServer(t, infoSource(
		config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "catalog-secret", Enabled: true, Catalog: true, Compatible: true},
		config.XtreamAccount{ID: "soon", Username: "soon-user", Password: "soon-secret", Enabled: true, Compatible: true, ConnectionLimit: 1},
		config.XtreamAccount{ID: "lapsed", Username: "lapsed-user", Password: "lapsed-secret", Enabled: true, Compatible: true},
		config.XtreamAccount{ID: "plain", Username: "plain-user", Password: "plain-secret", Enabled: true, Compatible: true},
	))
	puts := map[string]cache.AccountInfoRecord{
		"catalog": infoRecord("catalog-user", infoNow.Unix()+90*infoDay, 3, 2),
		"soon":    infoRecord("soon-user", infoNow.Unix()+3*infoDay, 5, 0),
		"lapsed":  infoRecord("lapsed-user", infoNow.Unix()-infoDay, 1, 0),
	}
	for id, record := range puts {
		if err := store.Put("frost", id, record); err != nil {
			t.Fatal(err)
		}
	}

	accounts, _ := adminGet(t, server)

	catalog := accounts["catalog"]
	if catalog.ExpiryStatus != config.AccountExpiryOK || catalog.ExpiresUnix != puts["catalog"].ExpiresUnix || catalog.ProviderMaxConnections != 3 || catalog.ProviderActiveConnections != 2 {
		t.Fatalf("unexpected catalog account: %+v", catalog)
	}
	if catalog.EffectiveConnectionLimit != 3 || catalog.ConnectionLimitSource != config.ConnectionLimitFromProvider || catalog.ConnectionLimit != 0 {
		t.Fatalf("provider max must prefill an unset limit without storing it: %+v", catalog)
	}
	soon := accounts["soon"]
	if soon.ExpiryStatus != config.AccountExpiryExpiring {
		t.Fatalf("an account expiring in 3 days must warn, got %+v", soon)
	}
	if soon.EffectiveConnectionLimit != 1 || soon.ConnectionLimitSource != config.ConnectionLimitFromAdmin || soon.ConnectionLimit != 1 || soon.ProviderMaxConnections != 5 {
		t.Fatalf("the admin limit must win over the provider's 5 and the provider value stay visible: %+v", soon)
	}
	if lapsed := accounts["lapsed"]; lapsed.ExpiryStatus != config.AccountExpiryExpired {
		t.Fatalf("a past expiry must show as expired, got %+v", lapsed)
	}
	plain := accounts["plain"]
	if plain.ExpiryStatus != "" || plain.ExpiresUnix != 0 || plain.EffectiveConnectionLimit != 0 || plain.ConnectionLimitSource != config.ConnectionLimitUnknown {
		t.Fatalf("an account never checked reports nothing: %+v", plain)
	}
}

func TestAdminSourcesIgnoreInfoReadWithADifferentLogin(t *testing.T) {
	t.Parallel()
	server, store := newInfoServer(t, infoSource(config.XtreamAccount{ID: "catalog", Username: "new-user", Password: "secret", Enabled: true, Catalog: true, Compatible: true}))
	if err := store.Put("frost", "catalog", infoRecord("old-user", infoNow.Unix()+infoDay, 9, 1)); err != nil {
		t.Fatal(err)
	}
	account := mustAccount(t, server, "catalog")
	if account.ProviderMaxConnections != 0 || account.ExpiresUnix != 0 || account.ConnectionLimitSource != config.ConnectionLimitUnknown {
		t.Fatalf("info read for another username must not be applied: %+v", account)
	}
}

func mustAccount(t *testing.T, server *HTTPRoutesServer, id string) adminAccountPayload {
	t.Helper()
	accounts, _ := adminGet(t, server)
	account, ok := accounts[id]
	if !ok {
		t.Fatalf("account %q missing", id)
	}
	return account
}

func TestAdminPayloadCarriesNoSecretsInNewPlaces(t *testing.T) {
	t.Parallel()
	server, store := newInfoServer(t, infoSource(
		config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "catalog-secret", Enabled: true, Catalog: true, Compatible: true},
		config.XtreamAccount{ID: "backup", Username: "backup-user", Password: "backup-secret", Enabled: true, Compatible: true},
	))
	_, baseline := adminGet(t, server)
	for id, username := range map[string]string{"catalog": "catalog-user", "backup": "backup-user"} {
		if err := store.Put("frost", id, infoRecord(username, infoNow.Unix()+infoDay, 2, 1)); err != nil {
			t.Fatal(err)
		}
	}
	_, body := adminGet(t, server)
	for _, secret := range []string{"catalog-secret", "backup-secret"} {
		if strings.Contains(body, secret) {
			t.Fatalf("admin payload leaked a password: %s", body)
		}
	}
	// The existing rows already carry usernames (and a name that defaults to
	// one). Adding provider details must not repeat them anywhere new.
	for _, username := range []string{"catalog-user", "backup-user"} {
		if strings.Count(body, username) != strings.Count(baseline, username) {
			t.Fatalf("provider details added %q to the payload: %s", username, body)
		}
	}
	for _, key := range []string{`"fingerprint"`, `"password"`} {
		if strings.Contains(body, key) {
			t.Fatalf("admin payload exposes %s: %s", key, body)
		}
	}
}

func TestPersistedAccountInfoHoldsNoCredentials(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "account-info.json")
	store := cache.NewFileAccountInfoStore(path)
	if err := store.Put("frost", "catalog", infoRecord("catalog-user", infoNow.Unix()+infoDay, 2, 1)); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, forbidden := range []string{"catalog-user", "secret", "https://"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("persisted info contains %q: %s", forbidden, data)
		}
	}
}

func TestAccountPoolAppliesProviderLimitOnlyWhenAdminLeftItUnset(t *testing.T) {
	t.Parallel()
	pool := newAccountPool(func() time.Time { return infoNow })
	pool.providerMax = func(_ config.XtreamSource, account config.XtreamAccount) int {
		return map[string]int{"unset": 1, "admin": 1}[account.ID]
	}
	unset := config.XtreamSource{ID: "a", Accounts: []config.XtreamAccount{{ID: "unset", Username: "u", Password: "p", Enabled: true, Compatible: true}}}
	if _, err := pool.Lease("one", unset); err != nil {
		t.Fatalf("first lease: %v", err)
	}
	if _, err := pool.Lease("two", unset); err == nil {
		t.Fatal("the provider's max_connections of 1 must cap an account whose limit is unset")
	}
	admin := config.XtreamSource{ID: "b", Accounts: []config.XtreamAccount{{ID: "admin", Username: "u", Password: "p", Enabled: true, Compatible: true, ConnectionLimit: 3}}}
	for _, session := range []string{"x", "y", "z"} {
		if _, err := pool.Lease(session, admin); err != nil {
			t.Fatalf("an admin limit of 3 must override the provider's 1: %v", err)
		}
	}
	if _, err := pool.Lease("w", admin); err == nil {
		t.Fatal("the admin limit still applies")
	}
}

func appPayload(t *testing.T, server *HTTPRoutesServer) AppPayload {
	t.Helper()
	response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodGet, Path: "/xtream/api/app"})
	if err != nil || response.GetStatusCode() != http.StatusOK {
		t.Fatalf("app payload: status=%d err=%v", response.GetStatusCode(), err)
	}
	var payload AppPayload
	if err := json.Unmarshal(response.GetBody(), &payload); err != nil {
		t.Fatalf("decode app payload: %v", err)
	}
	return payload
}

func TestAppPayloadConnectionBudgetIsTheSumOfEffectiveLimits(t *testing.T) {
	t.Parallel()
	one := infoSource(
		config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "secret", Enabled: true, Catalog: true, Compatible: true},
		config.XtreamAccount{ID: "backup", Username: "backup-user", Password: "secret", Enabled: true, Compatible: true, ConnectionLimit: 1},
		config.XtreamAccount{ID: "off", Username: "off-user", Password: "secret", Enabled: false, Compatible: true, ConnectionLimit: 50},
	)
	two := config.XtreamSource{ID: "second", Name: "Second", BaseURL: "https://second.example", Enabled: true, Accounts: []config.XtreamAccount{{ID: "only", Username: "only-user", Password: "secret", Enabled: true, Catalog: true, Compatible: true, ConnectionLimit: 2}}}
	off := config.XtreamSource{ID: "disabled", Name: "Disabled", BaseURL: "https://off.example", Enabled: false, Accounts: []config.XtreamAccount{{ID: "only", Username: "x", Password: "secret", Enabled: true, Catalog: true, Compatible: true, ConnectionLimit: 40}}}
	server, store := newInfoServer(t, one, two, off)
	if err := store.Put("frost", "catalog", infoRecord("catalog-user", 0, 2, 0)); err != nil {
		t.Fatal(err)
	}

	payload := appPayload(t, server)
	// catalog 2 (provider) + backup 1 (admin) + second 2 (admin); the disabled
	// account and the disabled source do not count.
	if payload.ConnectionBudget != 5 {
		t.Fatalf("expected a budget of 5, got %d", payload.ConnectionBudget)
	}
	if payload.SourceMultiviewLimits["xtream-source:frost"] != 3 || payload.SourceMultiviewLimits["xtream-source:second"] != 2 {
		t.Fatalf("per-source limits must use the effective limits: %+v", payload.SourceMultiviewLimits)
	}
}

func TestAppPayloadConnectionBudgetIsUnknownWhenAnyAccountHasNoLimit(t *testing.T) {
	t.Parallel()
	server, _ := newInfoServer(t, infoSource(
		config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "secret", Enabled: true, Catalog: true, Compatible: true, ConnectionLimit: 2},
		config.XtreamAccount{ID: "backup", Username: "backup-user", Password: "secret", Enabled: true, Compatible: true},
	))
	body := func() string {
		response, _ := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodGet, Path: "/xtream/api/app"})
		return string(response.GetBody())
	}()
	if appPayload(t, server).ConnectionBudget != 0 || strings.Contains(body, "connectionBudget") {
		t.Fatalf("an unlimited account means no known budget, so the field is omitted: %s", body)
	}
}

func TestAppPayloadBudgetCarriesNoAccountDetails(t *testing.T) {
	t.Parallel()
	server, store := newInfoServer(t, infoSource(config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "catalog-secret", Enabled: true, Catalog: true, Compatible: true}))
	if err := store.Put("frost", "catalog", infoRecord("catalog-user", infoNow.Unix()+infoDay, 2, 1)); err != nil {
		t.Fatal(err)
	}
	response, _ := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodGet, Path: "/xtream/api/app"})
	body := string(response.GetBody())
	for _, forbidden := range []string{"catalog-secret", "catalog-user", "expiresUnix", "expiryStatus", "providerMax"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("app payload exposes %q to every viewer: %s", forbidden, body)
		}
	}
}

func TestAdminAccountTestReportsInfoAndRecordsItForSavedAccounts(t *testing.T) {
	t.Parallel()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"user_info":{"auth":1,"status":"Active","exp_date":"` + itoa(infoNow.Unix()+2*infoDay) + `","max_connections":"4","active_cons":"1"}}`))
	}))
	t.Cleanup(provider.Close)
	source := infoSource(
		config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "catalog-secret", Enabled: true, Catalog: true, Compatible: true},
		config.XtreamAccount{ID: "backup", Username: "backup-user", Password: "backup-secret", Enabled: true, Compatible: true},
	)
	source.BaseURL = provider.URL
	server, store := newInfoServer(t, source)
	server.upstreamClient = provider.Client()
	headers := map[string]string{"x-silo-user-role": "admin"}
	body := `{"action":"test_account","id":"frost","name":"Frost","baseUrl":"` + provider.URL + `","enabled":true,"catalogAccountId":"catalog","accountId":"backup","accounts":[{"id":"catalog","username":"catalog-user","enabled":true,"catalog":true,"compatible":true},{"id":"backup","username":"backup-user","enabled":true,"compatible":true}]}`
	response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodPost, Path: "/xtream/api/admin-sources", Headers: headers, Body: []byte(body)})
	if err != nil || response.GetStatusCode() != http.StatusOK {
		t.Fatalf("test account: status=%d err=%v body=%s", response.GetStatusCode(), err, response.GetBody())
	}
	var result struct {
		Connected                 bool   `json:"connected"`
		ExpiryStatus              string `json:"expiryStatus"`
		ProviderMaxConnections    int    `json:"providerMaxConnections"`
		ProviderActiveConnections int    `json:"providerActiveConnections"`
	}
	if err := json.Unmarshal(response.GetBody(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Connected || result.ExpiryStatus != config.AccountExpiryExpiring || result.ProviderMaxConnections != 4 || result.ProviderActiveConnections != 1 {
		t.Fatalf("unexpected test result: %s", response.GetBody())
	}
	if strings.Contains(string(response.GetBody()), "backup-secret") || strings.Contains(string(response.GetBody()), provider.URL) {
		t.Fatalf("test response leaked credentials or the provider URL: %s", response.GetBody())
	}
	if _, ok := store.Get("frost", "backup", config.AccountInfoFingerprint(provider.URL, "backup-user")); !ok {
		t.Fatal("a tested account that matches a saved one must have its info recorded")
	}
}

func TestAdminAccountTestDoesNotRecordInfoForUnsavedLogins(t *testing.T) {
	t.Parallel()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"user_info":{"auth":1,"max_connections":"7"}}`))
	}))
	t.Cleanup(provider.Close)
	source := infoSource(config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "catalog-secret", Enabled: true, Catalog: true, Compatible: true})
	source.BaseURL = provider.URL
	server, store := newInfoServer(t, source)
	server.upstreamClient = provider.Client()
	// The extra account has not been saved yet.
	body := `{"action":"test_account","id":"frost","name":"Frost","baseUrl":"` + provider.URL + `","enabled":true,"catalogAccountId":"catalog","accountId":"catalog","accounts":[{"id":"catalog","username":"catalog-user","password":"x","enabled":true,"catalog":true,"compatible":true},{"id":"extra","username":"extra-user","password":"extra-secret","enabled":true,"compatible":true}]}`
	if response, _ := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodPost, Path: "/xtream/api/admin-sources", Headers: map[string]string{"x-silo-user-role": "admin"}, Body: []byte(body)}); response.GetStatusCode() != http.StatusOK {
		t.Fatalf("test: %d %s", response.GetStatusCode(), response.GetBody())
	}
	body = strings.Replace(body, `"accountId":"catalog"`, `"accountId":"extra"`, 1)
	if response, _ := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodPost, Path: "/xtream/api/admin-sources", Headers: map[string]string{"x-silo-user-role": "admin"}, Body: []byte(body)}); response.GetStatusCode() != http.StatusOK {
		t.Fatalf("test extra: %d %s", response.GetStatusCode(), response.GetBody())
	}
	if _, ok := store.Get("frost", "extra", config.AccountInfoFingerprint(provider.URL, "extra-user")); ok {
		t.Fatal("an account that is not saved yet must not be recorded by a test")
	}
}

func TestSavingSourcesDropsInfoForRemovedAccounts(t *testing.T) {
	t.Parallel()
	server, store := newInfoServer(t, infoSource(config.XtreamAccount{ID: "catalog", Username: "catalog-user", Password: "secret", Enabled: true, Catalog: true, Compatible: true}))
	if err := store.Put("frost", "catalog", infoRecord("catalog-user", 0, 2, 0)); err != nil {
		t.Fatal(err)
	}
	response, _ := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodDelete, Path: "/xtream/api/admin-sources", Headers: map[string]string{"x-silo-user-role": "admin"}, Body: []byte(`{"id":"frost"}`)})
	if response.GetStatusCode() != http.StatusOK {
		t.Fatalf("delete: %d %s", response.GetStatusCode(), response.GetBody())
	}
	if _, ok := store.Get("frost", "catalog", config.AccountInfoFingerprint(infoBaseURL, "catalog-user")); ok {
		t.Fatal("deleting a source must drop its account info")
	}
}

func itoa(value int64) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func TestTenantAccountInfoIsPrivateToItsOwner(t *testing.T) {
	t.Parallel()
	router, dir := newTestTenantRouter(t, true)
	const baseURL = "https://user-provider.example"
	save := func(userID, username string) {
		body := `{"name":"Mine","baseUrl":"` + baseURL + `","username":"` + username + `","password":"` + username + `-secret","liveFormat":"m3u8","enabled":true}`
		if response := routeRequest(t, router, http.MethodPost, "/xtream/api/my-sources", userID, "user", body); response.GetStatusCode() != http.StatusOK {
			t.Fatalf("save source for %s: %d %s", userID, response.GetStatusCode(), response.GetBody())
		}
	}
	save("7", "seven-user")
	save("8", "eight-user")

	sevenInfo := router.tenant("7").server.accountInfo
	sourceID := config.DeriveXtreamSourceID(baseURL, "seven-user")
	if err := sevenInfo.Put(sourceID, "seven-user", cache.AccountInfoRecord{Fingerprint: config.AccountInfoFingerprint(baseURL, "seven-user"), ExpiresUnix: infoNow.Unix() + 3*infoDay, MaxConnections: 6, CheckedUnix: 1}); err != nil {
		t.Fatal(err)
	}
	adminInfo := router.shared.accountInfo
	if err := adminInfo.Put("admin-provider", "admin-user", cache.AccountInfoRecord{Fingerprint: config.AccountInfoFingerprint(adminSource.BaseURL, "admin-user"), MaxConnections: 9, CheckedUnix: 1}); err != nil {
		t.Fatal(err)
	}

	own := routeRequest(t, router, http.MethodGet, "/xtream/api/my-sources", "7", "user", "")
	if !strings.Contains(string(own.GetBody()), `"providerMaxConnections":6`) {
		t.Fatalf("a user must see their own account info: %s", own.GetBody())
	}
	other := routeRequest(t, router, http.MethodGet, "/xtream/api/my-sources", "8", "user", "")
	if strings.Contains(string(other.GetBody()), `"providerMaxConnections":6`) || strings.Contains(string(other.GetBody()), `"providerMaxConnections":9`) || strings.Contains(string(other.GetBody()), "expiresUnix") {
		t.Fatalf("user 8 must not see user 7's or the admin's account info: %s", other.GetBody())
	}
	admin := routeRequest(t, router, http.MethodGet, "/xtream/api/admin-sources", "1", "admin", "")
	if strings.Contains(string(admin.GetBody()), `"providerMaxConnections":6`) || strings.Contains(string(admin.GetBody()), "seven-user") {
		t.Fatalf("the admin must not see a user's account info: %s", admin.GetBody())
	}
	if router.tenant("8").server.accountInfo == sevenInfo || router.tenant("7").server.accountInfo == adminInfo {
		t.Fatal("tenants and the shared server must not share an info store")
	}

	// The connection budget is each tenant's own: user 7's 6 never reaches 8.
	app7 := routeRequest(t, router, http.MethodGet, "/xtream/api/app", "7", "user", "")
	var payload7, payload8 AppPayload
	if err := json.Unmarshal(app7.GetBody(), &payload7); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(routeRequest(t, router, http.MethodGet, "/xtream/api/app", "8", "user", "").GetBody(), &payload8); err != nil {
		t.Fatal(err)
	}
	if payload7.ConnectionBudget != 6 || payload8.ConnectionBudget != 0 {
		t.Fatalf("tenant budgets must be private: seven=%d eight=%d", payload7.ConnectionBudget, payload8.ConnectionBudget)
	}

	// At rest the tenant's file is sealed: no host, username or source ID.
	sealed, err := os.ReadFile(filepath.Join(dir, "users", "7", "account-info.sealed"))
	if err != nil {
		t.Fatalf("read tenant account info: %v", err)
	}
	for _, leaked := range []string{"seven-user", "user-provider", sourceID} {
		if strings.Contains(string(sealed), leaked) {
			t.Fatalf("tenant account info leaks %q at rest", leaked)
		}
	}
}

func TestLeftoverXtreamSourcesDontCapPlaybackInOtherModes(t *testing.T) {
	t.Parallel()
	source := config.XtreamSource{ID: "only", Name: "Only", BaseURL: "https://only.example", Enabled: true, Accounts: []config.XtreamAccount{{ID: "a", Username: "u", Password: "secret", Enabled: true, Catalog: true, Compatible: true, ConnectionLimit: 1}}}
	server, _ := newInfoServer(t, source)
	if server.connectionBudget() != 1 {
		t.Fatalf("in Xtream mode the budget must count the source, got %d", server.connectionBudget())
	}
	xtreamSettings := server.settingsProvider
	server.settingsProvider = func() config.Settings {
		settings := xtreamSettings()
		settings.SourceMode = config.SourceModeM3UXMLTV
		return settings
	}
	if budget, limits := server.connectionBudget(), server.sourceMultiviewLimits(); budget != 0 || len(limits) != 0 {
		t.Fatalf("in another source mode saved Xtream sources must not cap playback: budget %d, limits %v", budget, limits)
	}
}
