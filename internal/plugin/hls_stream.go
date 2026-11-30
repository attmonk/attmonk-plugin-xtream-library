package plugin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxHLSStreams = 64

type hlsStream struct {
	response *http.Response
	reader   io.Reader
	cancel   context.CancelFunc
	method   string
	claimed  bool
	timer    *time.Timer
	once     sync.Once
}

// queueStream retains an already guarded response, so handing it to the host
// opens no second provider connection. Unclaimed tickets expire after 30s.
func (r *hlsRelay) queueStream(response *http.Response, reader io.Reader, cancel context.CancelFunc, method string) (string, error) {
	r.streamsMu.Lock()
	defer r.streamsMu.Unlock()
	if r.ctx.Err() != nil || len(r.streams) >= maxHLSStreams {
		return "", errors.New("relay unavailable")
	}
	if r.streamServer == nil {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
		r.streamServer = &http.Server{Addr: listener.Addr().String(), Handler: http.HandlerFunc(r.serveStream), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10}
		go r.streamServer.Serve(listener)
	}
	var token [24]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(token[:])
	s := &hlsStream{response: response, reader: reader, cancel: cancel, method: method}
	if r.streams == nil {
		r.streams = make(map[string]*hlsStream)
	}
	r.streams[id] = s
	s.timer = time.AfterFunc(30*time.Second, func() { r.releaseStream(id, s) })
	return "http://" + r.streamServer.Addr + "/" + id, nil
}

func (r *hlsRelay) releaseStream(id string, s *hlsStream) {
	r.streamsMu.Lock()
	if r.streams[id] == s {
		delete(r.streams, id)
	}
	r.streamsMu.Unlock()
	s.once.Do(func() { s.timer.Stop(); s.cancel(); s.response.Body.Close() })
}

func (r *hlsRelay) serveStream(w http.ResponseWriter, request *http.Request) {
	id := strings.TrimPrefix(request.URL.Path, "/")
	r.streamsMu.Lock()
	s := r.streams[id]
	if s == nil || s.claimed || request.Method != s.method {
		r.streamsMu.Unlock()
		http.NotFound(w, request)
		return
	}
	s.claimed = true
	s.timer.Stop()
	r.streamsMu.Unlock()
	defer r.releaseStream(id, s)
	stop := context.AfterFunc(request.Context(), s.cancel)
	defer stop()
	response := s.response
	kind, _, _ := strings.Cut(strings.ToLower(response.Header.Get("Content-Type")), ";")
	switch kind {
	case "video/mp2t", "video/mp4", "audio/aac", "audio/mpeg", "application/octet-stream", "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif", "application/vnd.apple.mpegurl", "application/x-mpegurl":
	default:
		kind = "application/octet-stream"
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if response.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(response.ContentLength, 10))
	}
	for _, name := range []string{"Content-Range", "Accept-Ranges"} {
		if value := response.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	if request.Method == http.MethodHead {
		return
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	idle := time.AfterFunc(60*time.Second, s.cancel)
	defer idle.Stop()
	_, _ = io.CopyBuffer(hlsStreamWriter{w, idle}, s.reader, make([]byte, 32<<10))
}

type hlsStreamWriter struct {
	http.ResponseWriter
	idle *time.Timer
}

func (w hlsStreamWriter) Write(data []byte) (int, error) {
	w.idle.Reset(60 * time.Second)
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(60 * time.Second))
	n, err := w.ResponseWriter.Write(data)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}

func (r *hlsRelay) Close() {
	r.cancel()
	r.streamsMu.Lock()
	server := r.streamServer
	streams := make(map[string]*hlsStream, len(r.streams))
	for id, s := range r.streams {
		streams[id] = s
	}
	r.streamsMu.Unlock()
	if server != nil {
		server.Close()
	}
	for id, s := range streams {
		r.releaseStream(id, s)
	}
	r.clientsMu.Lock()
	defer r.clientsMu.Unlock()
	for _, client := range r.clients {
		client.CloseIdleConnections()
	}
}
