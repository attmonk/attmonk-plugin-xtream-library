package plugin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/model"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	testCatchupStart   = int64(1767225600) // 2026-01-01T00:00:00Z
	testPasswordA      = "pw-acct-a"
	testPasswordB      = "pw-acct-b"
	testCatchupChannel = "catchup:xtream:1001:1767225600:60"
)

// poolTestServer builds a server with one Xtream source that has two
// playback accounts, each limited to a single connection.
func poolTestServer(t *testing.T, allowDirect *bool, baseURL string) (*HTTPRoutesServer, config.XtreamSource) {
	t.Helper()
	source := config.XtreamSource{
		ID: "primary", Name: "Primary", BaseURL: baseURL, Enabled: true, LiveFormat: "ts", CatalogAccountID: "a",
		Accounts: []config.XtreamAccount{
			{ID: "a", Username: "user-a", Password: testPasswordA, Enabled: true, Catalog: true, Compatible: true, ConnectionLimit: 1},
			{ID: "b", Username: "user-b", Password: testPasswordB, Enabled: true, Compatible: true, ConnectionLimit: 1},
		},
	}
	store := cache.NewStore()
	store.Replace(cache.Snapshot{Catalog: model.CatalogState{
		Source: model.LiveTVSource(model.SourceModeXtream),
		Channels: []model.Channel{
			{ID: "xtream:1001", Name: "News HD", Catchup: true, CatchupMins: 120},
			{ID: "xtream:1002", Name: "No Replay"},
		},
		Content: model.ContentState{VODItems: []model.VODItem{{ID: "vod:2001", Name: "Movie", Container: "mp4"}}},
	}})
	if allowDirect != nil {
		store.SetAdminSettings([]byte(fmt.Sprintf(`{"allowDirectProviderURLs":%t}`, *allowDirect)))
	}
	server := NewHTTPRoutesServerWithSettings(store, func() config.Settings {
		return config.Settings{SourceMode: config.SourceModeXtream, XtreamSources: []config.XtreamSource{source}, ChannelRefreshH: 24, EPGRefreshH: 24}
	})
	server.relay.keyPath = filepath.Join(t.TempDir(), "relay.key")
	return server, source
}

func queryRequest(path string, values map[string]any) *pluginv1.HandleHTTPRequest {
	query, _ := structpb.NewStruct(values)
	return &pluginv1.HandleHTTPRequest{Method: http.MethodGet, Path: path, Query: query}
}

func assertNoSecrets(t *testing.T, label string, response *pluginv1.HandleHTTPResponse, upstreamURL string) {
	t.Helper()
	haystack := string(response.GetBody())
	for key, value := range response.GetHeaders() {
		haystack += "\n" + key + ": " + value
	}
	for _, secret := range []string{testPasswordA, testPasswordB, "user-a", "user-b"} {
		if strings.Contains(haystack, secret) {
			t.Fatalf("%s: response leaked %q: %s", label, secret, haystack)
		}
	}
	if upstreamURL != "" && strings.Contains(haystack, upstreamURL) {
		t.Fatalf("%s: response leaked the provider URL: %s", label, haystack)
	}
}

func TestParseCatchupChannelInput(t *testing.T) {
	t.Parallel()

	got, err := parseCatchupChannelInput(testCatchupChannel)
	if err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	if got.ChannelID != "xtream:1001" || got.StartUnix != testCatchupStart || got.DurationMinutes != 60 {
		t.Fatalf("unexpected parse: %+v", got)
	}
	scoped, err := parseCatchupChannelInput("catchup:xtream:east_1:2002:1767225600:1440")
	if err != nil || scoped.ChannelID != "xtream:east_1:2002" || scoped.DurationMinutes != 1440 {
		t.Fatalf("scoped channel id mis-parsed: %+v, %v", scoped, err)
	}

	for _, bad := range []string{
		"",
		"catchup:",
		"xtream:1001",
		"Catchup:xtream:1001:1767225600:60",
		"catchup:xtream:1001",
		"catchup:xtream:1001:1767225600",
		"catchup:xtream:1001:1767225600:60:extra",
		"catchup:xtream:1001:0:60",
		"catchup:xtream:1001:-5:60",
		"catchup:xtream:1001:+1767225600:60",
		"catchup:xtream:1001:01767225600:60",
		"catchup:xtream:1001: 1767225600:60",
		"catchup:xtream:1001:1767225600:0",
		"catchup:xtream:1001:1767225600:-1",
		"catchup:xtream:1001:1767225600:060",
		"catchup:xtream:1001:1767225600:44641",
		"catchup:xtream:1001:1767225600:99999999999",
		"catchup:xtream:1001:99999999999999:60",
		"catchup:xtream:1001:1767225600.5:60",
		"catchup:xtream:1001:1e9:60",
		"catchup:xtream:1001:915148799:60",    // before the year 2000
		"catchup:xtream:1001:4102444801:60",   // after the year 2100
		"catchup:vod:2001:1767225600:60",      // not a live channel
		"catchup:dispatcharr:7:1767225600:60", // not an Xtream channel
		"catchup:xtream:0:1767225600:60",
		"catchup:xtream:a:b:c:1767225600:60",
		"catchup:xtream:100/../1:1767225600:60",
		"catchup:xtream:http://host.example:1:1767225600:60",
		"catchup:xtream:1001:1767225600:60\n",
		"catchup:xtream:1001\n:1767225600:60",
		"catchup:" + strings.Repeat("x", 300) + ":1767225600:60",
	} {
		if parsed, err := parseCatchupChannelInput(bad); err == nil {
			t.Errorf("%q must be rejected, parsed as %+v", bad, parsed)
		}
	}
	if isCatchupChannelInput("xtream:1001") || !isCatchupChannelInput("catchup:anything") {
		t.Fatal("catch-up prefix detection is wrong")
	}
}

func TestCatchupInputRejectsUnknownAndIneligibleChannels(t *testing.T) {
	t.Parallel()

	server, _ := poolTestServer(t, nil, "https://provider.example")
	for name, channel := range map[string]string{
		"unknown channel":      "catchup:xtream:9999:1767225600:60",
		"catch-up unsupported": "catchup:xtream:1002:1767225600:60",
		"beyond the window":    "catchup:xtream:1001:1767225600:121",
		"future start":         "catchup:xtream:1001:4000000000:60",
		"malformed":            "catchup:xtream:1001:soon:60",
	} {
		input, err := server.resolveCatchupInput(context.Background(), channel, "7:", "media-test")
		if err == nil {
			input.Release()
			t.Errorf("%s: expected rejection", name)
			continue
		}
		for _, secret := range []string{testPasswordA, testPasswordB, "provider.example"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error leaks %q: %v", name, secret, err)
			}
		}
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("rejected catch-up inputs must not hold leases, got %v", usage)
	}
}

func TestCatchupResolveLeasesAndReleasesTheAccountPool(t *testing.T) {
	t.Parallel()

	server, source := poolTestServer(t, nil, "https://provider.example")
	input, err := server.resolveCatchupInput(context.Background(), testCatchupChannel, "7:", "media-one")
	if err != nil {
		t.Fatalf("resolve catch-up: %v", err)
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 || len(usage) != 1 {
		t.Fatalf("expected one lease on account a, got %v", usage)
	}
	if !strings.Contains(input.URL, "/timeshift/user-a/"+testPasswordA+"/60/2026-01-01:00-00/1001.ts") {
		t.Fatalf("archive URL should be built server-side from the leased account, got a different shape")
	}
	if input.Client == nil || input.Release == nil || input.Heartbeat == nil || input.Container != "mpegts" {
		t.Fatalf("catch-up input is incomplete: %+v", input)
	}
	if err := input.Heartbeat(); err != nil {
		t.Fatalf("heartbeat should renew a held lease: %v", err)
	}

	// A second viewer lands on the other account; a third finds the pool full.
	second, err := server.resolveCatchupInput(context.Background(), testCatchupChannel, "8:", "media-two")
	if err != nil {
		t.Fatalf("second catch-up: %v", err)
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 || usage["b"] != 1 {
		t.Fatalf("expected one lease per account, got %v", usage)
	}
	if _, err := server.resolveCatchupInput(context.Background(), testCatchupChannel, "9:", "media-three"); !errors.Is(err, errAccountPoolFull) {
		t.Fatalf("expected errAccountPoolFull, got %v", err)
	} else if strings.Contains(err.Error(), testPasswordA) || strings.Contains(err.Error(), testPasswordB) {
		t.Fatalf("pool-full error leaks credentials: %v", err)
	}

	input.Release()
	if usage := server.accountPool.Usage("primary"); usage["a"] != 0 || usage["b"] != 1 {
		t.Fatalf("release should free only its own lease, got %v", usage)
	}
	if err := input.Heartbeat(); err == nil {
		t.Fatal("heartbeat after release must report the lease expired")
	}
	second.Release()
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("expected an empty pool, got %v", usage)
	}
	_ = source
}

func TestMediaStartRejectsBadCatchupWithoutLeasing(t *testing.T) {
	t.Parallel()

	server, _ := poolTestServer(t, nil, "https://provider.example")
	for _, channel := range []string{"catchup:xtream:1001:1:60", "catchup:xtream:9999:1767225600:60", "catchup:garbage"} {
		request := &pluginv1.HandleHTTPRequest{
			Method:  http.MethodPost,
			Path:    "/xtream/api/media/start",
			Headers: map[string]string{"X-Silo-User-Id": "7"},
			Body:    []byte(fmt.Sprintf(`{"channelId":%q}`, channel)),
		}
		response, err := server.Handle(context.Background(), request)
		if err != nil {
			t.Fatalf("%s: %v", channel, err)
		}
		if response.GetStatusCode() != http.StatusConflict {
			t.Fatalf("%s: expected 409, got %d %s", channel, response.GetStatusCode(), response.GetBody())
		}
		assertNoSecrets(t, channel, response, "provider.example")
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("rejected starts must not hold leases, got %v", usage)
	}
}

func TestCatchupRouteNeverRedirectsToCredentialedURL(t *testing.T) {
	t.Parallel()

	on, off := true, false
	for name, allow := range map[string]*bool{"default": nil, "on": &on, "off": &off} {
		server, _ := poolTestServer(t, allow, "https://provider.example")
		request := queryRequest("/dispatcharr/catchup/stream", map[string]any{"channel_id": "xtream:1001", "start_unix": "1767225600", "end_unix": "1767229200"})
		response, err := server.Handle(context.Background(), request)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if response.GetStatusCode() != http.StatusUnprocessableEntity || response.GetHeaders()["location"] != "" {
			t.Fatalf("%s: expected 422 without a redirect, got %d %v", name, response.GetStatusCode(), response.GetHeaders())
		}
		body := string(response.GetBody())
		if !strings.Contains(body, `"code":"stream_requires_relay"`) || !strings.Contains(body, `"ok":false`) || !strings.Contains(body, "Silo player") {
			t.Fatalf("%s: unexpected 422 body %s", name, body)
		}
		assertNoSecrets(t, name, response, "provider.example")
		if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
			t.Fatalf("%s: the refused route must not hold a lease, got %v", name, usage)
		}
	}
}

func TestDirectLiveStreamNeverRedirectsToCredentialedTS(t *testing.T) {
	t.Parallel()

	on, off := true, false
	for name, allow := range map[string]*bool{"default": nil, "on": &on, "off": &off} {
		server, _ := poolTestServer(t, allow, "https://provider.example")
		for _, path := range []string{"/dispatcharr/stream", "/xtream/stream"} {
			response, err := server.Handle(context.Background(), queryRequest(path, map[string]any{"channel_id": "xtream:1001"}))
			if err != nil {
				t.Fatalf("%s %s: %v", name, path, err)
			}
			if response.GetStatusCode() != http.StatusUnprocessableEntity || response.GetHeaders()["location"] != "" {
				t.Fatalf("%s %s: expected 422 without a redirect, got %d %v", name, path, response.GetStatusCode(), response.GetHeaders())
			}
			if !strings.Contains(string(response.GetBody()), `"code":"stream_requires_relay"`) {
				t.Fatalf("%s %s: unexpected body %s", name, path, response.GetBody())
			}
			assertNoSecrets(t, name+" "+path, response, "provider.example")
		}
	}
}

func TestDirectLiveStreamStillRelaysHLSAndRedirectsCredentialFreeURLs(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2,\nseg.ts\n"))
	}))
	defer upstream.Close()

	off := false
	server, source := poolTestServer(t, &off, upstream.URL)
	source.LiveFormat = "m3u8"
	server.settingsProvider = func() config.Settings {
		return config.Settings{SourceMode: config.SourceModeXtream, XtreamSources: []config.XtreamSource{source}}
	}
	response, err := server.Handle(context.Background(), queryRequest("/xtream/stream", map[string]any{"channel_id": "xtream:1001"}))
	if err != nil || response.GetStatusCode() != http.StatusOK || len(relayLines(response.GetBody())) != 1 {
		t.Fatalf("credentialed HLS must still be relayed, got %d %q %v", response.GetStatusCode(), response.GetBody(), err)
	}
	assertNoSecrets(t, "relayed HLS", response, upstream.URL)

	open, err := server.serveLiveOrArchiveStream(context.Background(), "https://cdn.example/public/live.ts", &pluginv1.HandleHTTPRequest{Method: http.MethodGet})
	if err != nil || open.GetStatusCode() != http.StatusFound {
		t.Fatalf("credential-free URLs may still redirect, got %d %v", open.GetStatusCode(), err)
	}
}

func TestVODRequestSkipsFullAccountsAndReturns409WhenPoolExhausted(t *testing.T) {
	t.Parallel()

	on := true
	server, source := poolTestServer(t, &on, "https://provider.example")
	request := queryRequest("/dispatcharr/vod/stream", map[string]any{"item_id": "vod:2001"})

	if _, err := server.accountPool.Lease("other-viewer", source); err != nil { // fills account a
		t.Fatal(err)
	}
	response, err := server.Handle(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	location := response.GetHeaders()["location"]
	if response.GetStatusCode() != http.StatusFound || !strings.Contains(location, "/movie/user-b/"+testPasswordB+"/2001.mp4") || strings.Contains(location, testPasswordA) {
		t.Fatalf("expected a redirect built from the non-full account b, got %d %q", response.GetStatusCode(), location)
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 || usage["b"] != 1 {
		t.Fatalf("the redirect must hold a lease on account b, got %v", usage)
	}

	response, err = server.Handle(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if response.GetStatusCode() != http.StatusConflict || response.GetHeaders()["location"] != "" {
		t.Fatalf("expected 409 with every account full, got %d %v", response.GetStatusCode(), response.GetHeaders())
	}
	assertNoSecrets(t, "vod pool full", response, "provider.example")
}

func TestVODRefusedByPolicyDoesNotHoldALease(t *testing.T) {
	t.Parallel()

	off := false
	server, _ := poolTestServer(t, &off, "https://provider.example")
	response, err := server.Handle(context.Background(), queryRequest("/dispatcharr/vod/stream", map[string]any{"item_id": "vod:2001"}))
	if err != nil {
		t.Fatal(err)
	}
	if response.GetStatusCode() != http.StatusUnprocessableEntity || !strings.Contains(string(response.GetBody()), `"code":"stream_requires_hls"`) {
		t.Fatalf("VOD keeps the movies-and-series setting, got %d %s", response.GetStatusCode(), response.GetBody())
	}
	assertNoSecrets(t, "vod refused", response, "provider.example")
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("a refused request must release its lease, got %v", usage)
	}
}

func TestEpisodeRequestSkipsFullAccountsAndReturns409WhenPoolExhausted(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/player_api.php" || request.URL.Query().Get("action") != "get_series_info" {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = writer.Write([]byte(`{"info":{"name":"Example"},"episodes":{"1":[{"id":"9001","episode_num":1,"title":"Pilot","container_extension":"mkv"}]}}`))
	}))
	defer upstream.Close()

	on := true
	server, source := poolTestServer(t, &on, upstream.URL)
	request := queryRequest("/dispatcharr/episode/stream", map[string]any{"series_id": "series:501", "episode_id": "episode:9001"})

	if _, err := server.accountPool.Lease("other-viewer", source); err != nil { // fills account a
		t.Fatal(err)
	}
	response, err := server.Handle(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	location := response.GetHeaders()["location"]
	if response.GetStatusCode() != http.StatusFound || !strings.Contains(location, "/series/user-b/"+testPasswordB+"/9001.mkv") || strings.Contains(location, testPasswordA) {
		t.Fatalf("expected a redirect built from the non-full account b, got %d %q", response.GetStatusCode(), location)
	}

	response, err = server.Handle(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if response.GetStatusCode() != http.StatusConflict || response.GetHeaders()["location"] != "" {
		t.Fatalf("expected 409 with every account full, got %d %v", response.GetStatusCode(), response.GetHeaders())
	}
	assertNoSecrets(t, "episode pool full", response, upstream.URL)
}

func viewerRequest(path, user string, values map[string]any) *pluginv1.HandleHTTPRequest {
	request := queryRequest(path, values)
	request.Headers = map[string]string{"X-Silo-User-Id": user, "X-Silo-Profile-Id": "main"}
	return request
}

func TestRepeatVODRequestsFromOneViewerHoldOneLease(t *testing.T) {
	t.Parallel()

	on := true
	server, _ := poolTestServer(t, &on, "https://provider.example")
	values := map[string]any{"item_id": "vod:2001"}
	// Reloads, seeks and the pre-play probe all re-hit the gateway.
	for attempt := 0; attempt < 3; attempt++ {
		response, err := server.Handle(context.Background(), viewerRequest("/dispatcharr/vod/stream", "7", values))
		if err != nil {
			t.Fatal(err)
		}
		if response.GetStatusCode() != http.StatusFound {
			t.Fatalf("attempt %d: got %d, want a redirect", attempt, response.GetStatusCode())
		}
	}
	if usage := server.accountPool.Usage("primary"); usage["a"]+usage["b"] != 1 {
		t.Fatalf("one viewer playing one title must hold one lease, got %v", usage)
	}
	// Another viewer still gets the second account.
	response, err := server.Handle(context.Background(), viewerRequest("/dispatcharr/vod/stream", "8", values))
	if err != nil {
		t.Fatal(err)
	}
	if response.GetStatusCode() != http.StatusFound {
		t.Fatalf("a second viewer got %d, want a redirect from the other account", response.GetStatusCode())
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 || usage["b"] != 1 {
		t.Fatalf("want one lease per viewer, got %v", usage)
	}
}

func TestCatchupInputClientRefusesPrivateAddresses(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	server, _ := poolTestServer(t, nil, "https://provider.example")
	input, err := server.resolveCatchupInput(context.Background(), testCatchupChannel, "7:", "media-private")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Release()
	response, err := input.Client.Get(upstream.URL)
	if err == nil {
		response.Body.Close()
		t.Fatal("the catch-up client must refuse a loopback address")
	}
}

func TestCatchupFallbackCoolsTheFailedAccountAndKeepsOneLease(t *testing.T) {
	t.Parallel()

	server, _ := poolTestServer(t, nil, "https://provider.example")
	input, err := server.resolveCatchupInput(context.Background(), testCatchupChannel, "7:", "media-fallback")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Release()
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 {
		t.Fatalf("want the first lease on account a, got %v", usage)
	}
	next, _, err := input.Fallback(context.Background())
	if err != nil {
		t.Fatalf("fallback: %v", err)
	}
	if !strings.Contains(next, "/user-b/") {
		t.Fatal("the fallback must move to the other account, not retry the one that failed")
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 0 || usage["b"] != 1 {
		t.Fatalf("the fallback must leave exactly one lease, on account b, got %v", usage)
	}
}
