package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/cache"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/config"
	"github.com/attmonk/attmonk-plugin-xtream-library/internal/model"
)

const (
	fileTestVOD     = "vod:2001"
	fileTestEpisode = "episode:501:9001"
)

// fileTestServer is poolTestServer with a catalog that has a movie, a movie
// with a credential-free URL, and a series. Its episode list is served by the
// returned upstream.
func fileTestServer(t *testing.T) (*HTTPRoutesServer, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/player_api.php" || request.URL.Query().Get("action") != "get_series_info" {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = writer.Write([]byte(`{"info":{"name":"Example"},"episodes":{"1":[{"id":"9001","episode_num":1,"title":"Pilot","container_extension":"mkv"}]}}`))
	}))
	t.Cleanup(upstream.Close)
	server, _ := poolTestServer(t, upstream.URL)
	server.store.Replace(cache.Snapshot{Catalog: model.CatalogState{
		Source:   model.LiveTVSource(model.SourceModeXtream),
		Channels: []model.Channel{{ID: "xtream:1001", Name: "News HD", Catchup: true, CatchupMins: 120}},
		Content: model.ContentState{
			VODItems: []model.VODItem{
				{ID: fileTestVOD, Name: "Movie", Container: "mp4"},
				{ID: "vod:2002", Name: "Open Movie", Container: "mp4", StreamURL: "https://cdn.example/public/open.mp4"},
			},
			SeriesItems: []model.SeriesItem{{ID: "series:501", Name: "Example"}},
		},
	}})
	return server, upstream
}

func viewerRequest(path, user string, values map[string]any) *pluginv1.HandleHTTPRequest {
	request := queryRequest(path, values)
	request.Headers = map[string]string{"X-Silo-User-Id": user, "X-Silo-Profile-Id": "main"}
	return request
}

func fileModeStart(server *HTTPRoutesServer, user, mode, channel string) *pluginv1.HandleHTTPResponse {
	body := fmt.Sprintf(`{"channelId":%q,"mode":%q}`, channel, mode)
	if mode == "" {
		body = fmt.Sprintf(`{"channelId":%q}`, channel)
	}
	response, _ := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
		Method:  http.MethodPost,
		Path:    "/xtream/api/media/start",
		Headers: map[string]string{"X-Silo-User-Id": user},
		Body:    []byte(body),
	})
	return response
}

func TestParseFileMediaInput(t *testing.T) {
	t.Parallel()

	movie, err := parseFileMediaInput("vod:2001")
	if err != nil || movie.Kind != fileKindVOD || movie.ItemID != "vod:2001" || movie.SourceID != "primary" || movie.StreamID != 2001 {
		t.Fatalf("movie mis-parsed: %+v, %v", movie, err)
	}
	scoped, err := parseFileMediaInput("vod:east_1:2002")
	if err != nil || scoped.ItemID != "vod:east_1:2002" || scoped.SourceID != "east_1" || scoped.StreamID != 2002 {
		t.Fatalf("scoped movie mis-parsed: %+v, %v", scoped, err)
	}
	episode, err := parseFileMediaInput("episode:501:9001")
	if err != nil || episode.Kind != fileKindEpisode || episode.SeriesID != "series:501" || episode.SourceID != "primary" || episode.StreamID != 501 || episode.EpisodeID != 9001 {
		t.Fatalf("episode mis-parsed: %+v, %v", episode, err)
	}
	scopedEpisode, err := parseFileMediaInput("episode:east_1:501:9001")
	if err != nil || scopedEpisode.SeriesID != "series:east_1:501" || scopedEpisode.SourceID != "east_1" || scopedEpisode.EpisodeID != 9001 {
		t.Fatalf("scoped episode mis-parsed: %+v, %v", scopedEpisode, err)
	}

	for _, bad := range []string{
		"", "vod:", "vod", "episode:", "episode:501",
		"VOD:2001", "Vod:2001", " vod:2001", "vod:2001 ", "vod: 2001", "vod:2001\n", "vod:\n2001",
		"vod:0", "vod:-1", "vod:+5", "vod:01", "vod:1e3", "vod:2001.5", "vod:0x10", "vod:99999999999999999999",
		"vod:a:b:2001", "vod::2001", "vod:2001:", "vod:east/../1:2001", "vod:east 1:2001", "vod:http://host.example:1",
		"vod:" + strings.Repeat("x", 100) + ":1",
		"episode:501:0", "episode:0:9001", "episode:501:-9001", "episode:501:09001", "episode:501:9001:extra:more",
		"episode:a:b:501:9001", "episode:east/../1:501:9001", "episode:episode:9001",
		"episode:501:9001\n", "episode:east_1:501", "episode:501:abc",
		"xtream:1001", "catchup:xtream:1001:1767225600:60", "m3u:guide", "direct_login:0123456789abcdef", "dispatcharr:7",
	} {
		if parsed, err := parseFileMediaInput(bad); err == nil {
			t.Errorf("%q must be rejected, parsed as %+v", bad, parsed)
		}
		if bad != "" && !strings.HasPrefix(bad, "vod:") && !strings.HasPrefix(bad, "episode:") && isFileMediaInput(bad) {
			t.Errorf("%q has no file prefix but was detected as a file input", bad)
		}
	}
	if !isFileMediaInput("vod:garbage") || !isFileMediaInput("episode:garbage") || isFileMediaInput("xtream:1001") || isFileMediaInput("catchup:xtream:1:1767225600:60") {
		t.Fatal("file input prefix detection is wrong")
	}
	if !fileInputAllowed("vod:2001") || !fileInputAllowed("episode:east_1:501:9001") || fileInputAllowed("xtream:1001") || fileInputAllowed("vod:garbage") || fileInputAllowed("catchup:xtream:1001:1767225600:60") {
		t.Fatal("fileInputAllowed must accept only well-formed file inputs")
	}
}

// A file input must never be mistaken for a channel, and no channel the plugin
// can produce may be mistaken for a file input.
func TestFileInputPrefixesCannotCollideWithChannelIDs(t *testing.T) {
	t.Parallel()

	identities := []model.ChannelIdentity{
		{UpstreamID: "1001", Name: "News"},
		{GuideID: "news.example", Name: "News"},
		{Name: "vod:2001", StreamURL: "https://cdn.example/vod:2001", LogoURL: "episode:501:9001"},
		{UpstreamID: "vod:2001", GuideID: "episode:501:9001"},
	}
	for _, mode := range []model.SourceMode{model.SourceModeXtream, model.SourceModeDirectLogin, model.SourceModeAPIKey, model.SourceModeM3UXMLTV} {
		for _, identity := range identities {
			id := model.StableChannelID(mode, identity)
			if isFileMediaInput(id) || fileInputAllowed(id) {
				t.Errorf("%s channel id %q collides with a file input", mode, id)
			}
		}
	}
	// Scoped Xtream channel ids are "xtream:<source>:<id>"; even a source named
	// like a file prefix keeps the xtream: prefix first.
	if isFileMediaInput("xtream:vod:2001") || isFileMediaInput("xtream:episode:501:9001") {
		t.Fatal("a scoped channel id must not look like a file input")
	}
}

func TestFileModeStartAcceptsOnlyFileInputs(t *testing.T) {
	t.Parallel()

	server, upstream := fileTestServer(t)
	for name, channel := range map[string]string{
		"live channel":      "xtream:1001",
		"catch-up":          testCatchupChannel,
		"malformed movie":   "vod:garbage",
		"malformed episode": "episode:1:2:3:4:5",
		"zero movie":        "vod:0",
	} {
		response := fileModeStart(server, "7", "file", channel)
		if response.GetStatusCode() != http.StatusConflict {
			t.Errorf("%s: file mode must be refused with 409, got %d %s", name, response.GetStatusCode(), response.GetBody())
		}
		assertNoSecrets(t, name, response, upstream.URL)
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("refused file starts must not hold leases, got %v", usage)
	}
}

func TestFileInputsAreRefusedInLiveModesWithoutLeasing(t *testing.T) {
	t.Parallel()

	server, upstream := fileTestServer(t)
	for _, mode := range []string{"", "direct", "compatible", "rewind"} {
		for _, channel := range []string{fileTestVOD, fileTestEpisode, "vod:2002"} {
			response := fileModeStart(server, "7", mode, channel)
			if response.GetStatusCode() != http.StatusConflict {
				t.Errorf("mode %q %s: expected 409, got %d %s", mode, channel, response.GetStatusCode(), response.GetBody())
			}
			assertNoSecrets(t, mode+" "+channel, response, upstream.URL)
		}
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("a refused live start must not hold a lease, got %v", usage)
	}
	// The resolver itself refuses a file input in every live mode, so a future
	// change to FileAllowed or the controller cannot make one play live.
	for _, mode := range []string{"", "direct", "compatible", "rewind"} {
		for _, channel := range []string{fileTestVOD, fileTestEpisode} {
			if input, err := server.resolveMediaInput(context.Background(), mode, channel, "7:", "media-live"); err == nil {
				input.Release()
				t.Errorf("mode %q must not resolve %s", mode, channel)
			}
		}
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("a refused resolve must not hold a lease, got %v", usage)
	}
}

func TestLiveChannelsAndCatchupNeverResolveInFileMode(t *testing.T) {
	t.Parallel()

	server, _ := fileTestServer(t)
	for _, channel := range []string{"xtream:1001", testCatchupChannel, "m3u:guide", "dispatcharr:7"} {
		if input, err := server.resolveMediaInput(context.Background(), "file", channel, "7:", "media-file"); err == nil {
			input.Release()
			t.Errorf("file mode must not resolve %q", channel)
		}
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("a refused resolve must not hold a lease, got %v", usage)
	}
}

func TestFileResolveBuildsTheMovieURLServerSideAndManagesTheLease(t *testing.T) {
	t.Parallel()

	server, _ := fileTestServer(t)
	input, err := server.resolveMediaInput(context.Background(), "file", fileTestVOD, "7:", "media-one")
	if err != nil {
		t.Fatalf("resolve movie: %v", err)
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 || len(usage) != 1 {
		t.Fatalf("expected one lease on account a, got %v", usage)
	}
	if !strings.HasSuffix(input.URL, "/movie/user-a/"+testPasswordA+"/2001.mp4") {
		t.Fatalf("movie URL should be built from the leased account, got a different shape")
	}
	if input.Container != "mp4" || input.Client == nil || input.Release == nil || input.Heartbeat == nil || input.Fallback == nil {
		t.Fatalf("file input is incomplete: %+v", input)
	}
	if err := input.Heartbeat(); err != nil {
		t.Fatalf("heartbeat should renew a held lease: %v", err)
	}

	second, err := server.resolveMediaInput(context.Background(), "file", fileTestVOD, "8:", "media-two")
	if err != nil {
		t.Fatalf("second viewer: %v", err)
	}
	if !strings.Contains(second.URL, "/user-b/") {
		t.Fatal("the second viewer must land on the other account")
	}
	if _, err := server.resolveMediaInput(context.Background(), "file", fileTestVOD, "9:", "media-three"); !errors.Is(err, errAccountPoolFull) {
		t.Fatalf("expected errAccountPoolFull with every account in use, got %v", err)
	} else if strings.Contains(err.Error(), testPasswordA) || strings.Contains(err.Error(), testPasswordB) || strings.Contains(err.Error(), "provider.example") {
		t.Fatalf("pool-full error leaks provider details: %v", err)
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
}

func TestFileResolveBuildsTheEpisodeURLFromAPoolAccount(t *testing.T) {
	t.Parallel()

	server, _ := fileTestServer(t)
	if _, err := server.accountPool.Lease("other-viewer", testPoolSource(t, server)); err != nil { // fills account a
		t.Fatal(err)
	}
	input, err := server.resolveMediaInput(context.Background(), "file", fileTestEpisode, "7:", "media-episode")
	if err != nil {
		t.Fatalf("resolve episode: %v", err)
	}
	if !strings.HasSuffix(input.URL, "/series/user-b/"+testPasswordB+"/9001.mkv") || input.Container != "mkv" {
		t.Fatalf("episode should be built from the non-full account b with its own container, got container %q", input.Container)
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 || usage["b"] != 1 {
		t.Fatalf("want one lease per account, got %v", usage)
	}
	if _, err := server.resolveMediaInput(context.Background(), "file", fileTestEpisode, "8:", "media-full"); !errors.Is(err, errAccountPoolFull) {
		t.Fatalf("expected errAccountPoolFull, got %v", err)
	}
	input.Release()
	if usage := server.accountPool.Usage("primary"); usage["b"] != 0 || usage["a"] != 1 {
		t.Fatalf("release should free account b only, got %v", usage)
	}
}

func testPoolSource(t *testing.T, server *HTTPRoutesServer) config.XtreamSource {
	t.Helper()
	source, ok := server.settingsProvider().XtreamSourceByID("primary")
	if !ok {
		t.Fatal("primary source is missing")
	}
	return source
}

func TestFileResolveRejectsItemsThatAreNotInTheCatalogWithoutLeasing(t *testing.T) {
	t.Parallel()

	server, upstream := fileTestServer(t)
	for name, channel := range map[string]string{
		"unknown movie":          "vod:9999",
		"unknown source":         "vod:other:2001",
		"unknown series":         "episode:777:9001",
		"unknown episode":        "episode:501:1234",
		"unknown episode source": "episode:other:501:9001",
	} {
		input, err := server.resolveMediaInput(context.Background(), "file", channel, "7:", "media-missing")
		if err == nil {
			input.Release()
			t.Errorf("%s: expected rejection", name)
			continue
		}
		for _, secret := range []string{testPasswordA, testPasswordB, "user-a", "user-b", upstream.URL, "provider.example"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error leaks %q: %v", name, secret, err)
			}
		}
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("rejected inputs must not hold leases, got %v", usage)
	}
}

// A movie with a credential-free URL needs no account, and a file session
// still relays it so every stream goes through one path.
func TestFileResolveUsesACredentialFreeURLWithoutALease(t *testing.T) {
	t.Parallel()

	server, _ := fileTestServer(t)
	input, err := server.resolveMediaInput(context.Background(), "file", "vod:2002", "7:", "media-open")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Release()
	if input.URL != "https://cdn.example/public/open.mp4" || input.Container != "mp4" {
		t.Fatalf("unexpected input %+v", input)
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("a credential-free movie must not hold a lease, got %v", usage)
	}
	if err := input.Heartbeat(); err != nil {
		t.Fatalf("a lease-free file must keep heartbeating: %v", err)
	}
}

func TestFileFallbackRotatesAccountsAndKeepsOneLease(t *testing.T) {
	t.Parallel()

	server, _ := fileTestServer(t)
	input, err := server.resolveMediaInput(context.Background(), "file", fileTestVOD, "7:", "media-fallback")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Release()
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 {
		t.Fatalf("want the first lease on account a, got %v", usage)
	}
	next, client, err := input.Fallback(context.Background())
	if err != nil {
		t.Fatalf("fallback: %v", err)
	}
	if !strings.HasSuffix(next, "/movie/user-b/"+testPasswordB+"/2001.mp4") || client == nil {
		t.Fatal("the fallback must move to the other account, not retry the one that failed")
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 0 || usage["b"] != 1 {
		t.Fatalf("the fallback must leave exactly one lease, on account b, got %v", usage)
	}
	// Both accounts are now cooling down, so there is nothing left to try.
	if _, _, err := input.Fallback(context.Background()); err == nil {
		t.Fatal("expected no alternate source once every account has failed")
	} else if strings.Contains(err.Error(), testPasswordA) || strings.Contains(err.Error(), testPasswordB) {
		t.Fatalf("fallback error leaks credentials: %v", err)
	}
}

func TestFileClientRefusesPrivateAddresses(t *testing.T) {
	t.Parallel()

	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer loopback.Close()
	// The provider is not the loopback host, so the client's allowlist does not cover it.
	server, _ := poolTestServer(t, "https://provider.example")
	server.store.Replace(cache.Snapshot{Catalog: model.CatalogState{
		Source:  model.LiveTVSource(model.SourceModeXtream),
		Content: model.ContentState{VODItems: []model.VODItem{{ID: fileTestVOD, Name: "Movie", Container: "mp4"}}},
	}})
	input, err := server.resolveMediaInput(context.Background(), "file", fileTestVOD, "7:", "media-private")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Release()
	if response, err := input.Client.Get(loopback.URL); err == nil {
		response.Body.Close()
		t.Fatal("the file client must refuse a loopback address")
	}
}

func TestFileSessionStartsThroughTheControllerAndStopReleasesTheLease(t *testing.T) {
	t.Parallel()

	server, upstream := fileTestServer(t)
	response := fileModeStart(server, "7", "file", fileTestVOD)
	if response.GetStatusCode() != http.StatusAccepted {
		t.Fatalf("expected 202, got %d %s", response.GetStatusCode(), response.GetBody())
	}
	assertNoSecrets(t, "file start", response, upstream.URL)
	var started struct {
		SessionID string `json:"sessionId"`
		Path      string `json:"path"`
		Mode      string `json:"mode"`
		Container string `json:"container"`
	}
	if err := json.Unmarshal(response.GetBody(), &started); err != nil {
		t.Fatal(err)
	}
	if started.Mode != "file" || started.Container != "mp4" || !strings.HasPrefix(started.Path, "/xtream/relay/media?session_id="+started.SessionID) {
		t.Fatalf("unexpected start response: %s", response.GetBody())
	}
	if usage := server.accountPool.Usage("primary"); usage["a"] != 1 {
		t.Fatalf("a started file session must hold a lease, got %v", usage)
	}
	stop, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
		Method:  http.MethodPost,
		Path:    "/xtream/api/media/stop",
		Headers: map[string]string{"X-Silo-User-Id": "7"},
		Body:    []byte(fmt.Sprintf(`{"sessionId":%q}`, started.SessionID)),
	})
	if err != nil || stop.GetStatusCode() >= 400 {
		t.Fatalf("stop: %v %v", err, stop)
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("stopping the session must release its lease, got %v", usage)
	}
}

func TestMediaStartFailuresNeverLeakProviderDetails(t *testing.T) {
	t.Parallel()

	server, upstream := fileTestServer(t)
	for _, channel := range []string{"vod:9999", "episode:501:1234", "vod:garbage", "xtream:1001"} {
		response := fileModeStart(server, "7", "file", channel)
		if response.GetStatusCode() != http.StatusConflict {
			t.Fatalf("%s: expected 409, got %d", channel, response.GetStatusCode())
		}
		assertNoSecrets(t, channel, response, upstream.URL)
	}
}

// Per-user providers: a tenant resolves files only from its own catalog and
// pool, never from the admin's.
func TestTenantFileInputsStayInTheTenantsOwnCatalogAndPool(t *testing.T) {
	t.Parallel()

	router, _ := newTestTenantRouter(t, true)
	// The admin (shared server) has a movie in its catalog.
	router.shared.store.Replace(cache.Snapshot{Catalog: model.CatalogState{
		Source:  model.LiveTVSource(model.SourceModeXtream),
		Content: model.ContentState{VODItems: []model.VODItem{{ID: "vod:admin-provider:3001", Name: "Admin Movie", Container: "mp4"}}},
	}})
	user := router.tenant("7").server
	userSource := config.XtreamSource{ID: "mine", Name: "Mine", BaseURL: "https://user-provider.example", Username: "seven-user", Password: "seven-secret", Enabled: true, LiveFormat: "ts"}
	if err := user.sourceRegistry.Save([]config.XtreamSource{userSource}); err != nil {
		t.Fatal(err)
	}
	user.store.Replace(cache.Snapshot{Catalog: model.CatalogState{
		Source:  model.LiveTVSource(model.SourceModeXtream),
		Content: model.ContentState{VODItems: []model.VODItem{{ID: "vod:mine:4001", Name: "My Movie", Container: "mkv"}}},
	}})
	start := func(userID, channel string) *pluginv1.HandleHTTPResponse {
		response, err := router.Handle(context.Background(), &pluginv1.HandleHTTPRequest{
			Method:  http.MethodPost,
			Path:    "/xtream/api/media/start",
			Headers: map[string]string{"X-Silo-User-Id": userID},
			Body:    []byte(fmt.Sprintf(`{"channelId":%q,"mode":"file"}`, channel)),
		})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}

	// User 7 cannot reach the admin's item, even though it is in the shared catalog.
	response := start("7", "vod:admin-provider:3001")
	if response.GetStatusCode() != http.StatusConflict {
		t.Fatalf("a tenant must not play an admin item, got %d %s", response.GetStatusCode(), response.GetBody())
	}
	for _, secret := range []string{"admin-secret", "admin-user", "admin-provider.example", "seven-secret"} {
		if strings.Contains(string(response.GetBody()), secret) {
			t.Fatalf("response leaks %q: %s", secret, response.GetBody())
		}
	}
	// User 8 has no sources and no catalog, so not even user 7's item resolves.
	if response := start("8", "vod:mine:4001"); response.GetStatusCode() != http.StatusConflict {
		t.Fatalf("a tenant must not play another tenant's item, got %d %s", response.GetStatusCode(), response.GetBody())
	}
	// User 7's own item resolves, from the tenant's own pool.
	own := start("7", "vod:mine:4001")
	if own.GetStatusCode() != http.StatusAccepted {
		t.Fatalf("a tenant must play its own item, got %d %s", own.GetStatusCode(), own.GetBody())
	}
	if strings.Contains(string(own.GetBody()), "seven-secret") || strings.Contains(string(own.GetBody()), "user-provider.example") {
		t.Fatalf("start response leaks provider details: %s", own.GetBody())
	}
	if usage := user.accountPool.Usage("mine"); len(usage) != 1 {
		t.Fatalf("the tenant's own pool should hold the lease, got %v", usage)
	}
	if usage := router.shared.accountPool.Usage("admin-provider"); len(usage) != 0 {
		t.Fatalf("the admin's pool must be untouched, got %v", usage)
	}
	var started struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(own.GetBody(), &started)
	_, _ = router.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodPost, Path: "/xtream/api/media/stop", Headers: map[string]string{"X-Silo-User-Id": "7"}, Body: []byte(fmt.Sprintf(`{"sessionId":%q}`, started.SessionID))})
}

func TestMovieAndEpisodeRoutesNeverRedirectToACredentialedURL(t *testing.T) {
	t.Parallel()

	server, upstream := fileTestServer(t)
	for name, request := range map[string]*pluginv1.HandleHTTPRequest{
		"vod":     queryRequest("/dispatcharr/vod/stream", map[string]any{"item_id": fileTestVOD}),
		"episode": queryRequest("/dispatcharr/episode/stream", map[string]any{"series_id": "series:501", "episode_id": "episode:9001"}),
		"viewer":  viewerRequest("/dispatcharr/vod/stream", "7", map[string]any{"item_id": fileTestVOD}),
	} {
		response, err := server.Handle(context.Background(), request)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body := string(response.GetBody())
		if response.GetStatusCode() != http.StatusUnprocessableEntity || response.GetHeaders()["location"] != "" || response.GetHeaders()["Location"] != "" {
			t.Fatalf("%s: expected 422 without a Location, got %d %v", name, response.GetStatusCode(), response.GetHeaders())
		}
		if !strings.Contains(body, `"code":"stream_requires_relay"`) || !strings.Contains(body, `"ok":false`) {
			t.Fatalf("%s: unexpected 422 body %s", name, body)
		}
		assertNoSecrets(t, name, response, upstream.URL)
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("a refused route must not hold a lease, got %v", usage)
	}
}

func TestMovieRouteStillRedirectsCredentialFreeURLs(t *testing.T) {
	t.Parallel()

	server, _ := fileTestServer(t)
	response, err := server.Handle(context.Background(), queryRequest("/dispatcharr/vod/stream", map[string]any{"item_id": "vod:2002"}))
	if err != nil {
		t.Fatal(err)
	}
	if response.GetStatusCode() != http.StatusFound || response.GetHeaders()["location"] != "https://cdn.example/public/open.mp4" {
		t.Fatalf("a credential-free URL may redirect, got %d %v", response.GetStatusCode(), response.GetHeaders())
	}
}

func TestMovieRouteErrorsForUnknownItemsAndFullPoolsStayPlain(t *testing.T) {
	t.Parallel()

	server, upstream := fileTestServer(t)
	response, err := server.Handle(context.Background(), queryRequest("/dispatcharr/vod/stream", map[string]any{"item_id": "vod:9999"}))
	if err != nil || response.GetStatusCode() != http.StatusNotFound {
		t.Fatalf("unknown movie: %v %d", err, response.GetStatusCode())
	}
	assertNoSecrets(t, "unknown movie", response, upstream.URL)
	response, err = server.Handle(context.Background(), queryRequest("/dispatcharr/episode/stream", map[string]any{"series_id": "series:501", "episode_id": "episode:1"}))
	if err != nil || response.GetStatusCode() != http.StatusNotFound {
		t.Fatalf("unknown episode: %v %d", err, response.GetStatusCode())
	}
	assertNoSecrets(t, "unknown episode", response, upstream.URL)
}

// An old settings file may still carry the two retired keys. Loading it must
// work, and nothing may keep them or act on them.
func TestRetiredDirectURLSettingsAreDroppedQuietly(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "category-settings.json")
	old := `{"allowDirectProviderURLs":true,"directURLBannerPending":true,"sportsEnabled":true,"mode":"delimiter","delimiter":"dash"}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	storage := NewFileAdminSettingsStorage(path)
	loaded, ok, err := storage.Load()
	if err != nil || !ok {
		t.Fatalf("an old settings file must load: ok=%v err=%v", ok, err)
	}
	var settings map[string]any
	if err := json.Unmarshal(loaded, &settings); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"allowDirectProviderURLs", "directURLBannerPending"} {
		if _, present := settings[key]; present {
			t.Errorf("loading must drop %q, got %v", key, settings)
		}
	}
	if settings["sportsEnabled"] != true || settings["mode"] != "delimiter" || settings["delimiter"] != "dash" {
		t.Fatalf("loading must keep the other settings, got %v", settings)
	}

	// Normalizing a payload that still has them drops them too.
	normalized := normalizeAdminSettingsPayload(map[string]any{"allowDirectProviderURLs": false, "directURLBannerPending": true})
	for _, key := range []string{"allowDirectProviderURLs", "directURLBannerPending"} {
		if _, present := normalized[key]; present {
			t.Errorf("normalization must drop %q", key)
		}
	}

	// The admin API serves the old file without the keys, and a save through it
	// writes them out.
	server := NewHTTPRoutesServerWithSettings(cache.NewStore(), func() config.Settings { return config.Settings{} })
	server.adminStorage = storage
	admin := map[string]string{"X-Silo-User-Role": "admin"}
	get, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodGet, Path: "/dispatcharr/api/admin-settings", Headers: admin})
	if err != nil || get.GetStatusCode() != http.StatusOK {
		t.Fatalf("GET admin settings: %v %v", err, get)
	}
	if strings.Contains(string(get.GetBody()), "allowDirectProviderURLs") || strings.Contains(string(get.GetBody()), "directURLBannerPending") {
		t.Fatalf("the admin API must not serve the retired keys: %s", get.GetBody())
	}
	save, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodPost, Path: "/dispatcharr/api/admin-settings", Headers: admin, Body: []byte(old)})
	if err != nil || save.GetStatusCode() != http.StatusOK {
		t.Fatalf("POST admin settings: %v %v", err, save)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "allowDirectProviderURLs") || strings.Contains(string(data), "directURLBannerPending") {
		t.Fatalf("a save must not write the retired keys: %s", data)
	}
	// Silo's own copy of the settings can carry them as well.
	silo := NewHTTPRoutesServerWithSettings(cache.NewStore(), func() config.Settings {
		return config.Settings{AdminSettings: json.RawMessage(old)}
	})
	get, err = silo.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodGet, Path: "/dispatcharr/api/admin-settings", Headers: admin})
	if err != nil || get.GetStatusCode() != http.StatusOK || strings.Contains(string(get.GetBody()), "allowDirectProviderURLs") || strings.Contains(string(get.GetBody()), "directURLBannerPending") {
		t.Fatalf("settings from Silo must be served without the retired keys: %v %v", err, get)
	}
}

func TestTheDirectURLBannerRouteIsGone(t *testing.T) {
	t.Parallel()

	server := NewHTTPRoutesServerWithSettings(cache.NewStore(), func() config.Settings { return config.Settings{} })
	response, err := server.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: http.MethodPost, Path: "/dispatcharr/api/admin-settings/direct-url-banner", Headers: map[string]string{"X-Silo-User-Role": "admin"}, Body: []byte("{}")})
	if err != nil || response.GetStatusCode() != http.StatusNotFound {
		t.Fatalf("the dismiss route must be gone, got %v %v", err, response)
	}
}

func TestAnHLSTitleIsRefusedAsAFileWithoutHoldingALease(t *testing.T) {
	t.Parallel()
	server, _ := fileTestServer(t)
	snapshot := server.store.Current()
	snapshot.Catalog.Content.VODItems = append(snapshot.Catalog.Content.VODItems, model.VODItem{ID: "vod:2003", Name: "HLS Movie", Container: "m3u8"})
	server.store.Replace(snapshot)
	if _, err := server.resolveFileInput(context.Background(), "vod:2003", "media-hls"); err == nil {
		t.Fatal("an HLS title must not start as a file")
	}
	if usage := server.accountPool.Usage("primary"); len(usage) != 0 {
		t.Fatalf("a refused HLS title must not hold a lease, got %v", usage)
	}
}

func TestDispatcharrModeMoviesPlayThroughTheRoute(t *testing.T) {
	t.Parallel()
	server, _ := fileTestServer(t)
	snapshot := server.store.Current()
	snapshot.Catalog.Content.VODItems = append(snapshot.Catalog.Content.VODItems,
		model.VODItem{ID: "movie:7f3c", Name: "Open", Container: "mp4", StreamURL: "https://dispatcharr.example/proxy/vod/movie/7f3c"},
		model.VODItem{ID: "movie:9a1b", Name: "Leaky", Container: "mp4", StreamURL: "https://provider.example/movie/user-a/" + testPasswordA + "/9.mp4"})
	server.store.Replace(snapshot)
	open, err := server.Handle(context.Background(), queryRequest("/dispatcharr/vod/stream", map[string]any{"item_id": "movie:7f3c"}))
	if err != nil {
		t.Fatal(err)
	}
	if open.GetStatusCode() != http.StatusFound || open.GetHeaders()["location"] != "https://dispatcharr.example/proxy/vod/movie/7f3c" {
		t.Fatalf("a credential-free Dispatcharr movie must redirect: %d %v", open.GetStatusCode(), open.GetHeaders())
	}
	leaky, err := server.Handle(context.Background(), queryRequest("/dispatcharr/vod/stream", map[string]any{"item_id": "movie:9a1b"}))
	if err != nil {
		t.Fatal(err)
	}
	if leaky.GetStatusCode() != http.StatusUnprocessableEntity || leaky.GetHeaders()["location"] != "" {
		t.Fatalf("a credentialed URL must never be redirected: %d %v", leaky.GetStatusCode(), leaky.GetHeaders())
	}
	assertNoSecrets(t, "dispatcharr-mode movie", leaky, "provider.example")
}
