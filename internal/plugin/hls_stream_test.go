package plugin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

func TestHLSMediaStreamsBeforeCompletionBeyondBufferedLimit(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		io.WriteString(w, "segment-")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		block := []byte(strings.Repeat("s", 64<<10))
		for i := 0; i < 528; i++ {
			if _, err := w.Write(block); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	defer unblock()
	relay := newHLSRelay()
	t.Cleanup(relay.Close)
	relay.keyPath = filepath.Join(t.TempDir(), "relay.key")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	type result struct {
		out *pluginv1.HandleHTTPResponse
		err error
	}
	ready := make(chan result, 1)
	go func() {
		out, err := relay.start(ctx, false, upstream.URL+"/segment.ts?token=private", nil, &pluginv1.HandleHTTPRequest{Method: "GET"})
		ready <- result{out, err}
	}()
	var out *pluginv1.HandleHTTPResponse
	select {
	case got := <-ready:
		if got.err != nil {
			t.Fatal(got.err)
		}
		out = got.out
	case <-ctx.Done():
		unblock()
		<-ready
		t.Fatal("media RPC waited for the whole provider body")
	}
	cancel() // The RPC ends before the host consumes the stream.
	target := headerValue(out.GetHeaders(), "X-Silo-Relay-URL")
	if target == "" || len(out.GetBody()) != 0 || strings.Contains(target, "private") {
		t.Fatalf("media was buffered or exposed its provider: %v", out)
	}
	response, err := (&http.Client{Timeout: 5 * time.Second}).Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	first := make([]byte, len("segment-"))
	if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != "segment-" {
		t.Fatalf("first bytes unavailable while provider waits: %q %v", first, err)
	}
	unblock()
	remaining, err := io.Copy(io.Discard, response.Body)
	if err != nil || remaining != 33<<20 {
		t.Fatalf("large segment truncated: %d %v", remaining, err)
	}
}

func TestHLSRangeHeaderNamesAreCaseInsensitive(t *testing.T) {
	for _, key := range []string{"range", "Range", "rAnGe"} {
		t.Run(key, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=2-4" {
					t.Errorf("upstream range = %q", r.Header.Get("Range"))
				}
				w.Header().Set("Content-Range", "bytes 2-4/20")
				w.Header().Set("Set-Cookie", "token=private")
				w.WriteHeader(206)
				io.WriteString(w, "seg")
			}))
			defer upstream.Close()
			relay := newHLSRelay()
			t.Cleanup(relay.Close)
			relay.keyPath = filepath.Join(t.TempDir(), "relay.key")
			out, err := relay.start(t.Context(), false, upstream.URL+"/segment.ts", nil, &pluginv1.HandleHTTPRequest{Method: "GET", Headers: map[string]string{key: "bytes=2-4"}})
			if err != nil {
				t.Fatal(err)
			}
			target := headerValue(out.GetHeaders(), "X-Silo-Relay-URL")
			if target == "" {
				t.Fatal("missing streaming handoff")
			}
			response, err := (&http.Client{Timeout: 3 * time.Second}).Get(target)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != 206 || string(body) != "seg" || response.Header.Get("Content-Range") != "bytes 2-4/20" || response.Header.Get("Set-Cookie") != "" {
				t.Fatalf("range response: %d %q %v", response.StatusCode, body, err)
			}
		})
	}
}

func TestHLSStreamDisconnectAndShutdownReleaseProvider(t *testing.T) {
	for _, action := range []string{"disconnect", "shutdown before claim"} {
		t.Run(action, func(t *testing.T) {
			stopped := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				io.WriteString(w, "segment-")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(stopped)
			}))
			defer upstream.Close()
			relay := newHLSRelay()
			defer relay.Close()
			out, err := relay.start(t.Context(), false, upstream.URL+"/segment.ts", nil, &pluginv1.HandleHTTPRequest{Method: "GET"})
			if err != nil || out.GetStatusCode() != 200 {
				t.Fatalf("start: %v %v", out, err)
			}
			target := headerValue(out.GetHeaders(), "X-Silo-Relay-URL")
			if action == "disconnect" {
				response, err := (&http.Client{Timeout: 3 * time.Second}).Get(target)
				if err != nil {
					t.Fatal(err)
				}
				first := make([]byte, 8)
				if _, err := io.ReadFull(response.Body, first); err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
			} else {
				relay.Close()
			}
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("provider connection remained open")
			}
		})
	}
}

func TestHLSHeadUsesOneShotTicketAndPreservesLength(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("provider request: %s %v", r.Method, r.Header)
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", "123456")
		w.Header().Set("Set-Cookie", "private=token")
	}))
	defer upstream.Close()
	relay := newHLSRelay()
	defer relay.Close()
	out, err := relay.start(t.Context(), false, upstream.URL+"/segment.mp4", nil, &pluginv1.HandleHTTPRequest{Method: "HEAD"})
	if err != nil {
		t.Fatal(err)
	}
	target := headerValue(out.GetHeaders(), "X-Silo-Relay-URL")
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Head(target)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || response.ContentLength != 123456 || len(body) != 0 || response.Header.Get("Set-Cookie") != "" {
		t.Fatalf("HEAD response: %v %q %v", response, body, err)
	}
	replayed, err := client.Head(target)
	if err != nil {
		t.Fatal(err)
	}
	replayed.Body.Close()
	if replayed.StatusCode != 404 {
		t.Fatalf("consumed ticket returned %d", replayed.StatusCode)
	}
}

func TestHLSFailuresPreserveSafeHeadersThroughRPC(t *testing.T) {
	for _, status := range []int{416, 429, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Range", "bytes */20")
				w.Header().Set("Retry-After", "4")
				w.Header().Set("Set-Cookie", "private=token")
				w.WriteHeader(status)
				io.WriteString(w, "private provider diagnostics")
			}))
			defer upstream.Close()
			relay := newHLSRelay()
			defer relay.Close()
			out, err := relay.start(t.Context(), false, upstream.URL+"/segment.ts", nil, &pluginv1.HandleHTTPRequest{Method: "GET"})
			if err != nil || int(out.GetStatusCode()) != status || strings.Contains(string(out.GetBody()), "private") || headerValue(out.GetHeaders(), "Set-Cookie") != "" {
				t.Fatalf("error response: %v %v", out, err)
			}
			if status == 416 && headerValue(out.GetHeaders(), "Content-Range") != "bytes */20" {
				t.Fatalf("range hint lost: %v", out)
			}
			if status != 416 && headerValue(out.GetHeaders(), "Retry-After") != "4" {
				t.Fatalf("retry hint lost: %v", out)
			}
		})
	}
}

func TestHLSManifestSniffingAndSizeLimit(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		t.Run(fmt.Sprint(oversized), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				io.WriteString(w, " \ufeff \n#EXTM3U\n#EXTINF:2,\nsegment.ts?token=private\n")
				if oversized {
					io.WriteString(w, strings.Repeat("# comment\n", 240000))
				}
			}))
			defer upstream.Close()
			relay := newHLSRelay()
			defer relay.Close()
			relay.keyPath = filepath.Join(t.TempDir(), "relay.key")
			out, err := relay.start(t.Context(), false, upstream.URL+"/opaque", nil, &pluginv1.HandleHTTPRequest{Method: "GET"})
			if err != nil {
				t.Fatal(err)
			}
			if oversized {
				if out.GetStatusCode() != 502 {
					t.Fatalf("oversized manifest: %v", out)
				}
			} else if out.GetStatusCode() != 200 || len(relayLines(out.GetBody())) != 1 || strings.Contains(string(out.GetBody()), "private") {
				t.Fatalf("manifest wasn't rewritten: %v", out)
			}
		})
	}
}
