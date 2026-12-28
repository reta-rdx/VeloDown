package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"velodown/internal/manager"
	"velodown/internal/model"
	"velodown/internal/store"
)

func pickFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestBridgeTakeoverAndAuth(t *testing.T) {
	dataDir := t.TempDir()
	dlDir := t.TempDir()
	evilDir := t.TempDir()

	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var prompts []model.IncomingPrompt

	mgr, err := manager.New(st, manager.EventHandlers{
		OnIncomingPrompt: func(p model.IncomingPrompt) {
			mu.Lock()
			prompts = append(prompts, p)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	settings := mgr.GetSettings()
	settings.DefaultSaveDir = dlDir
	settings.APIPort = pickFreePort(t)
	settings.BrowserTakeoverMode = "confirm"
	settings.AllowedExtensionID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	settings, err = mgr.UpdateSettings(settings)
	if err != nil {
		t.Fatal(err)
	}

	srv := New(mgr, nil)
	if err := srv.Start(settings.APIPort); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	base := fmt.Sprintf("http://127.0.0.1:%d", settings.APIPort)

	// 1. Ping should succeed without token and return identity fields
	resp, err := http.Get(base + "/api/ping")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ping failed: err=%v status=%v", err, resp)
	}
	var pingBody map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&pingBody)
	_ = resp.Body.Close()
	if pingBody["app"] != "VeloDown" || pingBody["running"] != true {
		t.Fatalf("unexpected ping body: %+v", pingBody)
	}

	// 2. Status without token must be rejected with 401
	resp, err = http.Get(base + "/api/status")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	// 3. VD-05: Disallowed Origin headers must be rejected for HTTP & WebSocket
	for _, badOrigin := range []string{
		"http://localhost.evil.com",
		"http://127.0.0.1.attacker.test",
		"https://evil.example.com",
		"chrome-extension://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	} {
		req, _ := http.NewRequest(http.MethodGet, base+"/api/status", nil)
		req.Header.Set("Origin", badOrigin)
		req.Header.Set("X-VeloDown-Token", settings.APIToken)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("origin request failed: %v", err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for Origin %q, got %d", badOrigin, r.StatusCode)
		}

		wsURL := fmt.Sprintf("ws://127.0.0.1:%d/api/ws?token=%s", settings.APIPort, settings.APIToken)
		wsHdr := http.Header{"Origin": []string{badOrigin}}
		c, wsResp, wsErr := websocket.DefaultDialer.Dial(wsURL, wsHdr)
		if wsErr == nil {
			_ = c.Close()
			t.Fatalf("expected WebSocket rejection for Origin %q", badOrigin)
		}
		if wsResp != nil && wsResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected WS 403 for Origin %q, got %d", badOrigin, wsResp.StatusCode)
		}
	}

	// Allowed extension origin succeeds
	allowedReq, _ := http.NewRequest(http.MethodGet, base+"/api/status", nil)
	allowedReq.Header.Set("Origin", "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	allowedReq.Header.Set("X-VeloDown-Token", settings.APIToken)
	allowedResp, err := http.DefaultClient.Do(allowedReq)
	if err != nil || allowedResp.StatusCode != http.StatusOK {
		t.Fatalf("expected allowed extension origin 200, got err=%v resp=%v", err, allowedResp)
	}
	_ = allowedResp.Body.Close()

	// 4. Local dummy file server for takeover download test
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "auth=ok" {
			http.Error(w, "no cookie", http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "hello.bin", time.Now(), bytes.NewReader([]byte("hello velodown bridge!")))
	}))
	defer fileSrv.Close()

	// 5. VD-02: In desktop confirm mode, external caller CANNOT force mode="silent" or arbitrary saveDir
	forcedSilentBody, _ := json.Marshal(map[string]any{
		"url":      fileSrv.URL + "/hello.bin",
		"filename": "hello.bin",
		"mode":     "silent",
		"saveDir":  evilDir,
		"headers":  map[string]string{"Cookie": "auth=ok"},
	})
	req, _ := http.NewRequest(http.MethodPost, base+"/api/takeover", bytes.NewReader(forcedSilentBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-VeloDown-Token", settings.APIToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm takeover failed: err=%v resp=%v", err, resp)
	}
	var confirmOut map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&confirmOut)
	_ = resp.Body.Close()
	if confirmOut["mode"] != "confirm" {
		t.Fatalf("expected confirm mode enforced when desktop setting is confirm, got %+v", confirmOut)
	}

	mu.Lock()
	gotPrompts := len(prompts)
	promptSaveDir := ""
	if gotPrompts > 0 {
		promptSaveDir = prompts[0].Request.SaveDir
	}
	mu.Unlock()
	if gotPrompts != 1 {
		t.Fatalf("expected 1 incoming prompt, got %d", gotPrompts)
	}
	if promptSaveDir != "" {
		t.Fatalf("expected external saveDir stripped from prompt, got %q", promptSaveDir)
	}

	// 6. Switch desktop policy to silent mode; verify arbitrary saveDir is STILL ignored and headers are redacted
	settings.BrowserTakeoverMode = "silent"
	settings, err = mgr.UpdateSettings(settings)
	if err != nil {
		t.Fatal(err)
	}

	// Connect WebSocket with allowed Origin to verify BroadcastEvent redacts sensitive headers (VD-07)
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/api/ws?token=%s", settings.APIPort, settings.APIToken)
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{"http://127.0.0.1:5173"}})
	if err != nil {
		t.Fatalf("allowed WS dial failed: %v", err)
	}
	defer wsConn.Close()

	srv.BroadcastEvent("task_test", &model.Task{
		ID:      "redact-check",
		Headers: map[string]string{"Cookie": "secret=123", "Authorization": "Bearer topsecret", "Referer": "https://ref.test"},
	})
	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, wsMsg, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("read ws broadcast: %v", err)
	}
	if strings.Contains(string(wsMsg), "secret=123") || strings.Contains(string(wsMsg), "topsecret") {
		t.Fatalf("WebSocket broadcast leaked sensitive headers: %s", string(wsMsg))
	}

	silentBody, _ := json.Marshal(map[string]any{
		"url":      fileSrv.URL + "/hello.bin",
		"filename": "hello.bin",
		"saveDir":  evilDir,
		"headers":  map[string]string{"Cookie": "auth=ok", "Referer": "https://site.test"},
	})
	req2, _ := http.NewRequest(http.MethodPost, base+"/api/takeover", bytes.NewReader(silentBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-VeloDown-Token", settings.APIToken)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("silent takeover failed: err=%v resp=%v", err, resp2)
	}
	var out struct {
		Mode string     `json:"mode"`
		Task model.Task `json:"task"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&out)
	_ = resp2.Body.Close()

	if out.Mode != "silent" {
		t.Fatalf("expected silent mode, got %q", out.Mode)
	}
	if out.Task.Headers["Cookie"] == "auth=ok" {
		t.Fatalf("expected Cookie redacted in API response, got %+v", out.Task.Headers)
	}
	if filepath.Clean(out.Task.SaveDir) != filepath.Clean(dlDir) {
		t.Fatalf("expected saveDir locked to DefaultSaveDir %q, got %q", dlDir, out.Task.SaveDir)
	}

	// Wait for completion
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tk := mgr.GetTask(out.Task.ID)
		if tk != nil && tk.Status == model.StatusCompleted {
			if !strings.HasPrefix(filepath.Clean(tk.FilePath), filepath.Clean(dlDir)) {
				t.Fatalf("downloaded file escaped DefaultSaveDir: %q", tk.FilePath)
			}
			data, err := os.ReadFile(tk.FilePath)
			if err != nil || string(data) != "hello velodown bridge!" {
				t.Fatalf("unexpected downloaded data: %q err=%v", string(data), err)
			}
			// VD-07: Sensitive headers must be stripped on completion
			if _, hasCookie := tk.Headers["Cookie"]; hasCookie {
				t.Fatalf("expected Cookie stripped on completion, still present: %+v", tk.Headers)
			}
			// Verify persisted BoltDB also stripped Cookie
			persisted, err := st.LoadTasks()
			if err != nil {
				t.Fatalf("load tasks from store: %v", err)
			}
			for _, pt := range persisted {
				if pt.ID == tk.ID {
					if _, has := pt.Headers["Cookie"]; has {
						t.Fatalf("expected Cookie stripped in BoltDB, still present: %+v", pt.Headers)
					}
				}
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for silent takeover task to complete: %+v", mgr.GetTask(out.Task.ID))
}
