package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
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

	"velodown/internal/manager"
	"velodown/internal/model"
)

type Server struct {
	mgr          *manager.Manager
	bringToFront func()

	mu      sync.Mutex
	srv     *http.Server
	port    int
	wsMu    sync.Mutex
	wsConns map[*websocket.Conn]struct{}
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
		wsConns:      make(map[*websocket.Conn]struct{}),
	}
}

func (s *Server) allowedExtensionID() string {
	if s.mgr == nil {
		return ""
	}
	if id := strings.TrimSpace(s.mgr.GetSettings().AllowedExtensionID); id != "" {
		return strings.ToLower(id)
	}
	// Fallback: inspect registered Native Messaging manifest if present
	manifestPath := filepath.Join(s.mgr.DataDir(), "com.velodown.host.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return ""
	}
	var m struct {
		AllowedOrigins []string `json:"allowed_origins"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return ""
	}
	for _, orig := range m.AllowedOrigins {
		if u, err := url.Parse(orig); err == nil && u.Host != "" {
			return strings.ToLower(u.Host)
		}
	}
	return ""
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

func (s *Server) Start(port int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.srv != nil && s.port == port {
		return nil
	}
	if s.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.srv.Shutdown(ctx)
		cancel()
		s.srv = nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/ping", s.handlePing)
	mux.HandleFunc("/api/status", s.auth(s.handleStatus))
	mux.HandleFunc("/api/tasks", s.auth(s.handleTasks))
	mux.HandleFunc("/api/tasks/", s.auth(s.handleTaskAction))
	mux.HandleFunc("/api/takeover", s.auth(s.handleTakeover))
	mux.HandleFunc("/api/probe", s.auth(s.handleProbe))
	mux.HandleFunc("/api/ws", s.handleWS)

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           s.corsMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.srv = srv
	s.port = port

	go func() {
		_ = srv.Serve(ln)
	}()
	return nil
}

func (s *Server) Stop() {
	s.mu.Lock()
	srv := s.srv
	s.srv = nil
	s.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	s.wsMu.Lock()
	for c := range s.wsConns {
		_ = c.Close()
		delete(s.wsConns, c)
	}
	s.wsMu.Unlock()
}

func (s *Server) BroadcastEvent(eventType string, payload any) {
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
	defer s.wsMu.Unlock()
	for c := range s.wsConns {
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if err := c.WriteMessage(websocket.TextMessage, msg); err != nil {
			_ = c.Close()
			delete(s.wsConns, c)
		}
	}
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-VeloDown-Token")
		if tok == "" {
			tok = r.URL.Query().Get("token")
		}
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
	writeJSON(w, http.StatusOK, map[string]any{
		"app":     "VeloDown",
		"version": "1.0.0",
		"running": true,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	settings := s.mgr.GetSettings()
	stats := s.mgr.GetStats()
	tasks := s.mgr.ListTasks()
	var active []*model.Task
	for _, t := range tasks {
		if t.Status == model.StatusActive || t.Status == model.StatusQueued || t.Status == model.StatusMerging || t.Status == model.StatusSeeding {
			active = append(active, t.RedactedClone())
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":               stats,
		"activeTasks":         active,
		"browserTakeoverMode": settings.BrowserTakeoverMode,
		"defaultSaveDir":      settings.DefaultSaveDir,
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
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024*1024)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if req.TorrentBase64 == "" && !isAllowedAPIURL(req.URL) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "only http, https, or magnet URLs are allowed"})
			return
		}
		// Lock local HTTP API created tasks to configured DefaultSaveDir (and auto-categorization).
		req.SaveDir = ""
		if req.Source == "" {
			req.Source = "api"
		}
		task, err := s.mgr.AddTask(req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"accepted": true,
			"task":     task.RedactedClone(),
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTaskAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 {
		w.WriteHeader(http.StatusNotFound)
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
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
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
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var payload takeoverPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024*1024)).Decode(&payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if strings.TrimSpace(payload.URL) == "" && payload.TorrentBase64 == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "url is required"})
		return
	}
	if payload.TorrentBase64 == "" && !isAllowedAPIURL(payload.URL) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "only http, https, or magnet URLs are allowed"})
		return
	}
	if payload.Source == "" {
		payload.Source = "browser"
	}

	// Never trust caller-supplied saveDir over the local API.
	payload.SaveDir = ""

	// Enforce desktop takeover policy: when desktop is in "confirm" mode, external callers
	// cannot downgrade it to "silent".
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
		w.WriteHeader(http.StatusMethodNotAllowed)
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
	res, err := s.mgr.Probe(r.Context(), body.URL, body.Headers)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("token")
	if tok == "" {
		tok = r.Header.Get("X-VeloDown-Token")
	}
	if !s.validateToken(tok) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	up := s.wsUpgrader()
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.wsMu.Lock()
	s.wsConns[conn] = struct{}{}
	s.wsMu.Unlock()

	// Drain reader until closed
	go func() {
		defer func() {
			s.wsMu.Lock()
			delete(s.wsConns, conn)
			s.wsMu.Unlock()
			_ = conn.Close()
		}()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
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
