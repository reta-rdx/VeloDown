package api

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	btengine "velodown/internal/engine/bt"
	"velodown/internal/manager"
	"velodown/internal/model"
)

const (
	maxWSClients        = 32
	wsReadLimit   int64 = 64 * 1024
	wsPingPeriod        = 30 * time.Second
	wsPongTimeout       = 65 * time.Second
	maxAPITaskBodyBytes = 24 * 1024 * 1024 // accommodates 16 MiB .torrent after ~33% Base64 expansion
)

type wsClient struct {
	owner *http.Server
	conn  *websocket.Conn
	send  chan []byte
	once  sync.Once
}

func (c *wsClient) close() {
	c.once.Do(func() {
		close(c.send)
		_ = c.conn.Close()
	})
}

type Server struct {
	mgr          *manager.Manager
	bringToFront func()

	mu      sync.Mutex
	srv     *http.Server
	ln      net.Listener
	port    int
	lastErr string
	stopped bool

	wsMu      sync.Mutex
	wsConns   map[*wsClient]struct{}
	activeSrv *http.Server
	wsEpoch   uint64
	wsClosed  bool

	manifestMu      sync.Mutex
	manifestModTime time.Time
	manifestSize    int64
	manifestExtID   string
}

// isLoopbackRequestHost guards the local bridge against browser DNS Rebinding attacks where a
// malicious domain rebinds to 127.0.0.1 and issues same-origin requests without an Origin header.
func isLoopbackRequestHost(rawHost string) bool {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return true
	}
	host := h
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		host = parsedHost
	} else {
		host = strings.Trim(h, "[]")
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func isAllowedOrigin(origin, allowedExtID string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		h := strings.ToLower(u.Hostname())
		return h == "127.0.0.1" || h == "localhost"
	case "chrome-extension", "extension", "moz-extension":
		extHost := strings.ToLower(strings.TrimSpace(u.Host))
		if extHost == "" {
			return false
		}
		if allowedExtID != "" {
			return strings.EqualFold(extHost, allowedExtID)
		}
		return true
	default:
		return false
	}
}

func isAllowedAPIURL(rawURL string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.Host != ""
	case "magnet":
		return true
	default:
		return false
	}
}

// validateTorrentBase64 returns (present, valid):
// - If the raw field is empty, returns (false, false).
// - If non-empty (even whitespace or "data:,"), verifies it decodes to (0, 16 MiB] bytes of valid Base64.
func validateTorrentBase64(raw string) (present bool, valid bool) {
	const maxDecodedTorrentBytes = 16 * 1024 * 1024
	if raw == "" {
		return false, false
	}
	b64 := raw
	if idx := strings.Index(b64, ","); idx >= 0 {
		b64 = b64[idx+1:]
	}
	b64 = strings.TrimSpace(b64)
	if b64 == "" {
		return true, false
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(decoded) == 0 || len(decoded) > maxDecodedTorrentBytes {
		return true, false
	}
	if v1, v2 := btengine.ExtractInfoHashes("", decoded); v1 == "" && v2 == "" {
		return true, false
	}
	return true, true
}

func validateAPITaskRequest(req *model.AddTaskRequest, validTorrent bool) error {
	if !isValidTaskType(req.Type) {
		return fmt.Errorf("invalid task type %q", req.Type)
	}
	trimmedURL := strings.TrimSpace(req.URL)
	if validTorrent {
		if req.Type == model.TaskTypeHTTP || req.Type == model.TaskTypeHLS {
			return fmt.Errorf("torrentBase64 cannot be combined with task type %q", req.Type)
		}
		if trimmedURL != "" && !isAllowedAPIURL(trimmedURL) {
			req.URL = ""
		}
		return nil
	}
	if !isAllowedAPIURL(trimmedURL) {
		return fmt.Errorf("only http, https, or magnet URLs are allowed")
	}
	isMagnet := strings.HasPrefix(strings.ToLower(trimmedURL), "magnet:")
	if req.Type == model.TaskTypeBT && !isMagnet {
		return fmt.Errorf("BitTorrent tasks require a magnet URI or torrentBase64")
	}
	if (req.Type == model.TaskTypeHTTP || req.Type == model.TaskTypeHLS) && isMagnet {
		return fmt.Errorf("magnet URIs cannot be submitted with task type %q", req.Type)
	}
	if isMagnet {
		if v1, v2 := btengine.ExtractInfoHashes(trimmedURL, nil); v1 == "" && v2 == "" {
			return fmt.Errorf("invalid magnet URI: missing valid xt infohash")
		}
	}
	return nil
}

// sanitizeAPISource strictly restricts API callers to non-local source tags so callers
// cannot forge "manual" or "cli" to enable local filesystem .torrent reads.
func isValidTaskType(t model.TaskType) bool {
	return t == "" || t == model.TaskTypeHTTP || t == model.TaskTypeBT || t == model.TaskTypeHLS
}

func sanitizeAPISource(src, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(src)) {
	case "browser", "media-sniff", "api":
		return strings.ToLower(strings.TrimSpace(src))
	default:
		return fallback
	}
}

func redactTasks(tasks []*model.Task) []*model.Task {
	out := make([]*model.Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.RedactedClone())
	}
	return out
}

func New(mgr *manager.Manager, bringToFront func()) *Server {
	return &Server{
		mgr:          mgr,
		bringToFront: bringToFront,
		wsConns:      make(map[*wsClient]struct{}),
	}
}

func (s *Server) Status() (running bool, port int, lastErr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srv != nil, s.port, s.lastErr
}

// EffectiveAllowedExtensionID returns the currently enforced extension ID (from Settings or
// cached Native Messaging manifest fallback) so UI settings can always display/unbind it.
func (s *Server) EffectiveAllowedExtensionID() string {
	return s.allowedExtensionID()
}

// InvalidateManifestCache clears the cached Native Messaging manifest extension ID so
// subsequent CORS/WebSocket origin checks immediately re-read the manifest on disk.
func (s *Server) InvalidateManifestCache() {
	s.manifestMu.Lock()
	s.manifestModTime = time.Time{}
	s.manifestSize = 0
	s.manifestExtID = ""
	s.manifestMu.Unlock()
}

func (s *Server) allowedExtensionID() string {
	if s.mgr == nil {
		return ""
	}
	if id := strings.TrimSpace(s.mgr.GetSettings().AllowedExtensionID); id != "" {
		return strings.ToLower(id)
	}
	// Cached fallback: serialize Stat + ReadFile under manifestMu, bypass coarse mtime cache
	// for recent writes (<2s), and fail closed (retaining previous pinned ID) on transient errors.
	manifestPath := filepath.Join(s.mgr.DataDir(), "com.velodown.host.json")
	s.manifestMu.Lock()
	defer s.manifestMu.Unlock()

	st, err := os.Stat(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.manifestModTime = time.Time{}
			s.manifestSize = 0
			s.manifestExtID = ""
			return ""
		}
		return s.manifestExtID
	}
	if !s.manifestModTime.IsZero() &&
		s.manifestModTime.Equal(st.ModTime()) &&
		s.manifestSize == st.Size() &&
		time.Since(st.ModTime()) >= 2*time.Second {
		return s.manifestExtID
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.manifestModTime = time.Time{}
			s.manifestSize = 0
			s.manifestExtID = ""
			return ""
		}
		return s.manifestExtID
	}
	var m struct {
		AllowedOrigins []string `json:"allowed_origins"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return s.manifestExtID
	}
	extID := ""
	for _, orig := range m.AllowedOrigins {
		if u, err := url.Parse(orig); err == nil && u.Host != "" {
			extID = strings.ToLower(u.Host)
			break
		}
	}
	s.manifestModTime = st.ModTime()
	s.manifestSize = st.Size()
	s.manifestExtID = extID
	return extID
}

func (s *Server) checkOrigin(origin string) bool {
	return isAllowedOrigin(origin, s.allowedExtensionID())
}

func (s *Server) wsUpgrader() websocket.Upgrader {
	return websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if origin == "" {
				return true
			}
			return s.checkOrigin(origin)
		},
	}
}

// Start binds the new TCP listener BEFORE tearing down any existing listener so a port
// conflict never silently brings down the local API bridge or poisons lastErr while healthy.
func (s *Server) Start(port int) error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return http.ErrServerClosed
	}
	if s.srv != nil && s.port == port {
		s.mu.Unlock()
		return nil
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if s.srv == nil {
			s.lastErr = err.Error()
		}
		s.mu.Unlock()
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	var srv *http.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/api/ping", s.handlePing)
	mux.HandleFunc("/api/status", s.auth(s.handleStatus))
	mux.HandleFunc("/api/tasks", s.auth(s.handleTasks))
	mux.HandleFunc("/api/tasks/", s.auth(s.handleTaskAction))
	mux.HandleFunc("/api/takeover", s.auth(s.handleTakeover))
	mux.HandleFunc("/api/probe", s.auth(s.handleProbe))
	mux.HandleFunc("/api/ws", func(w http.ResponseWriter, r *http.Request) {
		s.handleWS(srv, w, r)
	})

	srv = &http.Server{
		Addr:              addr,
		Handler:           s.corsMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	oldSrv := s.srv
	oldLn := s.ln
	s.srv = srv
	s.ln = ln
	s.port = port
	s.lastErr = ""
	s.wsMu.Lock()
	s.wsClosed = false
	s.activeSrv = srv
	s.wsMu.Unlock()
	s.mu.Unlock()

	// Serve immediately on the new listener before draining oldSrv so there is zero downtime stall.
	go func() {
		defer ln.Close()
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.mu.Lock()
			if s.srv == srv {
				s.srv = nil
				s.ln = nil
				s.lastErr = err.Error()
			}
			s.mu.Unlock()
		}
	}()

	if oldSrv != nil {
		// Shut down oldSrv FIRST so no late WebSocket upgrades can start on the old port,
		// explicitly close oldLn in case oldSrv.Serve had not yet registered it (prevents port rollback race),
		// then evict only clients belonging to oldSrv so live clients on the new port stay connected.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = oldSrv.Shutdown(ctx)
		cancel()
		if oldLn != nil {
			_ = oldLn.Close()
		}
		s.closeWebSocketsForServer(oldSrv)
	}

	return nil
}

func (s *Server) closeWebSocketsForServer(target *http.Server) {
	s.wsMu.Lock()
	if target == nil {
		s.wsEpoch++
	}
	for cl := range s.wsConns {
		if target == nil || cl.owner == target {
			cl.close()
			delete(s.wsConns, cl)
		}
	}
	s.wsMu.Unlock()
}

// CloseWebSockets disconnects all active WebSocket subscribers and advances wsEpoch so any
// concurrent in-flight Upgrade sees the eviction cleanly.
func (s *Server) CloseWebSockets() {
	s.closeWebSocketsForServer(nil)
}

// StopListener shuts down the current HTTP listener and its WebSockets without permanently
// closing the Server (used to clean up an uncommitted port if settings rollback fails).
func (s *Server) StopListener(reason string) {
	s.mu.Lock()
	srv := s.srv
	ln := s.ln
	s.srv = nil
	s.ln = nil
	s.port = 0
	if reason != "" {
		s.lastErr = reason
	}
	s.wsMu.Lock()
	s.activeSrv = nil
	s.wsEpoch++
	for cl := range s.wsConns {
		cl.close()
		delete(s.wsConns, cl)
	}
	s.wsMu.Unlock()
	s.mu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
}

func (s *Server) Stop() {
	s.mu.Lock()
	s.stopped = true
	srv := s.srv
	ln := s.ln
	s.srv = nil
	s.ln = nil
	s.wsMu.Lock()
	s.wsClosed = true
	s.activeSrv = nil
	s.wsEpoch++
	for cl := range s.wsConns {
		cl.close()
		delete(s.wsConns, cl)
	}
	s.wsMu.Unlock()
	s.mu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
}

// BroadcastEvent enqueues messages to each WebSocket client's bounded channel without holding
// wsMu across network writes, preventing a slow client from blocking download callbacks.
func (s *Server) BroadcastEvent(eventType string, payload any) {
	// Fast-path skip cloning and JSON marshaling when no WebSocket subscribers are connected (R16-03).
	s.wsMu.Lock()
	if len(s.wsConns) == 0 {
		s.wsMu.Unlock()
		return
	}
	s.wsMu.Unlock()

	if task, ok := payload.(*model.Task); ok {
		payload = task.RedactedClone()
	}
	msg, err := json.Marshal(map[string]any{
		"type": eventType,
		"data": payload,
	})
	if err != nil {
		return
	}
	s.wsMu.Lock()
	for cl := range s.wsConns {
		select {
		case cl.send <- msg:
		default:
			delete(s.wsConns, cl)
			cl.close()
		}
	}
	s.wsMu.Unlock()
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequestHost(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "host not allowed",
			})
			return
		}
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !s.checkOrigin(origin) {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error": "origin not allowed",
				})
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-VeloDown-Token")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) validateToken(token string) bool {
	expected := s.mgr.GetSettings().APIToken
	if expected == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

// auth enforces X-VeloDown-Token header on REST endpoints (query-string tokens are restricted to /api/ws).
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-VeloDown-Token")
		if !s.validateToken(tok) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": "invalid or missing X-VeloDown-Token",
			})
			return
		}
		next(w, r)
	}
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"app":     "VeloDown",
		"version": "1.0.0",
		"running": true,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	settings := s.mgr.GetSettings()
	stats := s.mgr.GetStats()
	active := s.mgr.ListStatusTasks()
	if active == nil {
		active = make([]*model.Task, 0)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":               stats,
		"activeTasks":         active,
		"browserTakeoverMode": settings.BrowserTakeoverMode,
		"defaultSaveDir":      settings.DefaultSaveDir,
		"allowedExtensionId":  s.allowedExtensionID(),
	})
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"tasks": redactTasks(s.mgr.ListTasks()),
		})
	case http.MethodPost:
		var req model.AddTaskRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAPITaskBodyBytes)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		hasTorrent, validTorrent := validateTorrentBase64(req.TorrentBase64)
		if hasTorrent && !validTorrent {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid or empty torrentBase64"})
			return
		}
		if err := validateAPITaskRequest(&req, validTorrent); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// Lock local HTTP API created tasks to DefaultSaveDir and safe API source tags.
		req.SaveDir = ""
		req.Source = sanitizeAPISource(req.Source, "api")

		// Enforce desktop BrowserTakeoverMode == "confirm" uniformly on BOTH /api/tasks and /api/takeover
		// so authenticated callers can never bypass user confirmation.
		if s.mgr.GetSettings().BrowserTakeoverMode == "confirm" {
			prompt := s.mgr.EmitIncomingPrompt(req, req.Source)
			if s.bringToFront != nil {
				go s.bringToFront()
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"accepted": true,
				"mode":     "confirm",
				"promptId": prompt.PromptID,
			})
			return
		}

		task, err := s.mgr.AddTask(req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"accepted": true,
			"mode":     "silent",
			"task":     task.RedactedClone(),
		})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleTaskAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	id, action := parts[0], parts[1]
	var err error
	switch action {
	case "pause":
		err = s.mgr.PauseTask(id)
	case "resume":
		err = s.mgr.ResumeTask(id)
	case "retry":
		err = s.mgr.RetryTask(id)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown action"})
		return
	}
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type takeoverPayload struct {
	model.AddTaskRequest
	Mode string `json:"mode,omitempty"` // optional: "confirm" can tighten a desktop "silent" policy, never vice versa
}

func (s *Server) handleTakeover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var payload takeoverPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAPITaskBodyBytes)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	hasTorrent, validTorrent := validateTorrentBase64(payload.TorrentBase64)
	if hasTorrent && !validTorrent {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid or empty torrentBase64"})
		return
	}
	if strings.TrimSpace(payload.URL) == "" && !validTorrent {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "url is required"})
		return
	}
	if err := validateAPITaskRequest(&payload.AddTaskRequest, validTorrent); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	payload.Source = sanitizeAPISource(payload.Source, "browser")
	payload.SaveDir = ""

	desktopMode := s.mgr.GetSettings().BrowserTakeoverMode
	mode := desktopMode
	if desktopMode == "silent" && payload.Mode == "confirm" {
		mode = "confirm"
	}

	if mode == "confirm" {
		prompt := s.mgr.EmitIncomingPrompt(payload.AddTaskRequest, payload.Source)
		if s.bringToFront != nil {
			go s.bringToFront()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"accepted": true,
			"mode":     "confirm",
			"promptId": prompt.PromptID,
		})
		return
	}

	task, err := s.mgr.AddTask(payload.AddTaskRequest)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accepted": true,
		"mode":     "silent",
		"task":     task.RedactedClone(),
	})
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var body struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if !isAllowedAPIURL(body.URL) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "only http, https, or magnet URLs are allowed"})
		return
	}
	res, err := s.mgr.Probe(r.Context(), body.URL, body.Headers)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleWS(owner *http.Server, w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("token")
	if tok == "" {
		tok = r.Header.Get("X-VeloDown-Token")
	}
	if !s.validateToken(tok) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	s.wsMu.Lock()
	if s.wsClosed || (owner != nil && s.activeSrv != owner) {
		s.wsMu.Unlock()
		http.Error(w, "server closed", http.StatusServiceUnavailable)
		return
	}
	if len(s.wsConns) >= maxWSClients {
		s.wsMu.Unlock()
		http.Error(w, "too many websocket connections", http.StatusTooManyRequests)
		return
	}
	startEpoch := s.wsEpoch
	s.wsMu.Unlock()

	up := s.wsUpgrader()
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(wsReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsPongTimeout))
	})

	cl := &wsClient{
		owner: owner,
		conn:  conn,
		send:  make(chan []byte, 64),
	}

	s.wsMu.Lock()
	if s.wsClosed || (owner != nil && s.activeSrv != owner) || s.wsEpoch != startEpoch || len(s.wsConns) >= maxWSClients {
		s.wsMu.Unlock()
		cl.close()
		return
	}
	s.wsConns[cl] = struct{}{}
	s.wsMu.Unlock()

	remove := func() {
		s.wsMu.Lock()
		delete(s.wsConns, cl)
		s.wsMu.Unlock()
		cl.close()
	}

	// Dedicated writer + ping keepalive goroutine per client
	go func() {
		defer remove()
		pingTicker := time.NewTicker(wsPingPeriod)
		defer pingTicker.Stop()
		for {
			select {
			case msg, ok := <-cl.send:
				if !ok {
					return
				}
				_ = cl.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if err := cl.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
					return
				}
			case <-pingTicker.C:
				_ = cl.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if err := cl.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					return
				}
			}
		}
	}()

	// Drain reader until closed or deadline exceeded
	go func() {
		defer remove()
		for {
			if _, _, err := cl.conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
