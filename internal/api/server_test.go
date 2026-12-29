package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	// 5b. Global Pillar 4 (R10-05): POST /api/tasks must ALSO enforce confirm mode when desktop is in confirm mode,
	// and REST endpoints must reject ?token= query string without X-VeloDown-Token header.
	qReq, _ := http.NewRequest(http.MethodGet, base+"/api/status?token="+settings.APIToken, nil)
	qResp, err := http.DefaultClient.Do(qReq)
	if err != nil || qResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected REST endpoint to reject query ?token= without header (401), got err=%v resp=%v", err, qResp)
	}
	_ = qResp.Body.Close()

	tasksConfirmBody, _ := json.Marshal(map[string]any{
		"url":      fileSrv.URL + "/hello.bin",
		"filename": "hello.bin",
	})
	tReq, _ := http.NewRequest(http.MethodPost, base+"/api/tasks", bytes.NewReader(tasksConfirmBody))
	tReq.Header.Set("Content-Type", "application/json")
	tReq.Header.Set("X-VeloDown-Token", settings.APIToken)
	tResp, err := http.DefaultClient.Do(tReq)
	if err != nil || tResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/tasks in confirm mode failed: err=%v resp=%v", err, tResp)
	}
	var tasksConfirmOut map[string]any
	_ = json.NewDecoder(tResp.Body).Decode(&tasksConfirmOut)
	_ = tResp.Body.Close()
	if tasksConfirmOut["mode"] != "confirm" || len(mgr.ListTasks()) != 0 {
		t.Fatalf("expected POST /api/tasks to route to confirm prompt without silent task creation, got %+v tasks=%d", tasksConfirmOut, len(mgr.ListTasks()))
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

func TestAPIBypassPreventionAndPortPreservation(t *testing.T) {
	dataDir := t.TempDir()
	dlDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	settings := mgr.GetSettings()
	settings.DefaultSaveDir = dlDir
	settings.APIPort = pickFreePort(t)
	settings.BrowserTakeoverMode = "silent"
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

	// AUD-01: Whitespace / empty data-URI torrentBase64 must NOT bypass URL scheme validation
	bypassPayloads := []map[string]any{
		{
			"url":           `\\attacker.invalid\share\leak.torrent`,
			"torrentBase64": "   ",
			"source":        "cli",
		},
		{
			"url":           `C:\Windows\System32\fake.torrent`,
			"torrentBase64": "data:application/x-bittorrent;base64,",
			"source":        "manual",
		},
		{
			"url":    "file:///C:/Windows/win.ini",
			"source": "cli",
		},
	}
	for _, endpoint := range []string{"/api/tasks", "/api/takeover"} {
		for _, bodyMap := range bypassPayloads {
			raw, _ := json.Marshal(bodyMap)
			req, _ := http.NewRequest(http.MethodPost, base+endpoint, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-VeloDown-Token", settings.APIToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request %s failed: %v", endpoint, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400 for bypass payload on %s (%+v), got %d", endpoint, bodyMap, resp.StatusCode)
			}
		}
	}

	// AUD-03: /api/probe must reject non-http/https/magnet URLs
	probeRaw, _ := json.Marshal(map[string]any{"url": "file:///C:/Windows/win.ini"})
	probeReq, _ := http.NewRequest(http.MethodPost, base+"/api/probe", bytes.NewReader(probeRaw))
	probeReq.Header.Set("Content-Type", "application/json")
	probeReq.Header.Set("X-VeloDown-Token", settings.APIToken)
	probeResp, err := http.DefaultClient.Do(probeReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = probeResp.Body.Close()
	if probeResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for file:// on /api/probe, got %d", probeResp.StatusCode)
	}

	// AUD-11: Failed port change must preserve the previously running listener
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupiedLn.Close()
	occupiedPort := occupiedLn.Addr().(*net.TCPAddr).Port

	if err := srv.Start(occupiedPort); err == nil {
		t.Fatal("expected Start on occupied port to return error")
	}
	running, activePort, _ := srv.Status()
	if !running || activePort != settings.APIPort {
		t.Fatalf("expected old port %d still running after failed switch, got running=%v port=%d", settings.APIPort, running, activePort)
	}
	pingResp, err := http.Get(base + "/api/ping")
	if err != nil || pingResp.StatusCode != http.StatusOK {
		t.Fatalf("old listener went down after failed port switch: err=%v resp=%v", err, pingResp)
	}
	_ = pingResp.Body.Close()

	// R8-03: Non-loopback HTTP Host header (DNS Rebinding with empty Origin) must be rejected with 403
	for _, badHost := range []string{
		fmt.Sprintf("rebind.attacker.test:%d", settings.APIPort),
		"evil.localhost.attacker.com",
		"192.168.1.50:16888",
	} {
		req, _ := http.NewRequest(http.MethodGet, base+"/api/ping", nil)
		req.Host = badHost
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("host rebinding request failed: %v", err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for non-loopback Host %q on /api/ping, got %d", badHost, r.StatusCode)
		}

		wsURL := fmt.Sprintf("ws://127.0.0.1:%d/api/ws?token=%s", settings.APIPort, settings.APIToken)
		c, wsResp, wsErr := websocket.DefaultDialer.Dial(wsURL, http.Header{"Host": []string{badHost}})
		if wsErr == nil {
			_ = c.Close()
			t.Fatalf("expected WS rejection for non-loopback Host %q", badHost)
		}
		if wsResp != nil && wsResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected WS 403 for non-loopback Host %q, got %d", badHost, wsResp.StatusCode)
		}
	}

	// Legitimate loopback Host headers (127.0.0.1, localhost, [::1]) must continue to work
	for _, okHost := range []string{
		fmt.Sprintf("127.0.0.1:%d", settings.APIPort),
		fmt.Sprintf("localhost:%d", settings.APIPort),
		fmt.Sprintf("[::1]:%d", settings.APIPort),
	} {
		req, _ := http.NewRequest(http.MethodGet, base+"/api/ping", nil)
		req.Host = okHost
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("loopback host request failed: %v", err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for loopback Host %q, got %d", okHost, r.StatusCode)
		}
	}
}

func TestRound13APIManifestCacheStopPermanenceAndValidation(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var promptCount int
	mgr, err := manager.New(st, manager.EventHandlers{
		OnIncomingPrompt: func(p model.IncomingPrompt) {
			promptCount++
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	settings := mgr.GetSettings()
	settings.APIPort = pickFreePort(t)
	settings.BrowserTakeoverMode = "confirm"
	settings.AllowedExtensionID = ""
	settings, err = mgr.UpdateSettings(settings)
	if err != nil {
		t.Fatal(err)
	}

	srv := New(mgr, nil)

	// R13-12: Manifest cache must fail closed on transient corrupt JSON (retain prior pinned ID, never return "")
	manifestPath := filepath.Join(dataDir, "com.velodown.host.json")
	validExt := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	_ = os.WriteFile(manifestPath, []byte(`{"allowed_origins":["chrome-extension://`+validExt+`/"]}`), 0o644)
	if got := srv.EffectiveAllowedExtensionID(); got != validExt {
		t.Fatalf("expected pinned manifest ext %q, got %q", validExt, got)
	}
	// Simulate partial/corrupt read while manifest is being rewritten: must retain validExt (fail closed)
	_ = os.WriteFile(manifestPath, []byte(`{"allowed_origins":[`), 0o644)
	if got := srv.EffectiveAllowedExtensionID(); got != validExt {
		t.Fatalf("expected fail-closed pinned ext %q on corrupt manifest, got %q", validExt, got)
	}
	// Removing manifest + InvalidateManifestCache clears restriction cleanly
	_ = os.Remove(manifestPath)
	srv.InvalidateManifestCache()
	if got := srv.EffectiveAllowedExtensionID(); got != "" {
		t.Fatalf("expected empty ext after removal + invalidate, got %q", got)
	}

	// R13-21: Invalid task type must return 400 BEFORE confirm-mode prompt emission on both endpoints
	if err := srv.Start(settings.APIPort); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", settings.APIPort)
	for _, ep := range []string{"/api/tasks", "/api/takeover"} {
		body := []byte(`{"url":"https://example.com/file.bin","type":"ftp"}`)
		req, _ := http.NewRequest(http.MethodPost, base+ep, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-VeloDown-Token", settings.APIToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid type on %s in confirm mode, got %d", ep, resp.StatusCode)
		}
	}
	if promptCount != 0 {
		t.Fatalf("expected 0 prompts emitted for invalid task types, got %d", promptCount)
	}

	// R14-15: Cross-type smuggling (torrentBase64 + type=http, or type=bt + http URL) must also 400 before confirm prompt.
	validDummyB64 := base64.StdEncoding.EncodeToString([]byte("d8:announce4:test4:infod6:lengthi1e4:name8:test.bin12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
	for _, ep := range []string{"/api/tasks", "/api/takeover"} {
		for _, badPayload := range []string{
			`{"type":"http","torrentBase64":"` + validDummyB64 + `"}`,
			`{"type":"bt","url":"https://example.com/not-bt.zip"}`,
			`{"type":"hls","url":"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}`,
			`{"torrentBase64":"dGVzdA=="}`,
			`{"url":"magnet:?dn=missing_xt"}`,
		} {
			req, _ := http.NewRequest(http.MethodPost, base+ep, strings.NewReader(badPayload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-VeloDown-Token", settings.APIToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400 for cross-type payload %s on %s, got %d", badPayload, ep, resp.StatusCode)
			}
		}
	}
	if promptCount != 0 {
		t.Fatalf("expected 0 prompts emitted for cross-type smuggled payloads, got %d", promptCount)
	}

	// R13-21: validateTorrentBase64 must enforce 16 MiB decoded limit
	oversized := base64.StdEncoding.EncodeToString(make([]byte, 16*1024*1024+1))
	if present, valid := validateTorrentBase64(oversized); !present || valid {
		t.Fatalf("expected oversized torrentBase64 rejected, got present=%v valid=%v", present, valid)
	}

	// R13-12: StopListener stops active listener while allowing later Start; Stop() is permanent.
	srv.StopListener("rollback failed")
	if running, _, lastErr := srv.Status(); running || lastErr == "" {
		t.Fatalf("expected stopped listener with error reason, got running=%v err=%q", running, lastErr)
	}
	newPort := pickFreePort(t)
	if err := srv.Start(newPort); err != nil {
		t.Fatalf("expected Start to succeed after StopListener, got %v", err)
	}
	srv.Stop()
	if err := srv.Start(pickFreePort(t)); !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("expected http.ErrServerClosed on Start after permanent Stop(), got %v", err)
	}
}

type panicMarshaler struct{}

func (panicMarshaler) MarshalJSON() ([]byte, error) {
	panic("BroadcastEvent must not marshal payload when zero WebSocket clients are connected")
}

func TestRound16StatusEmptyArrayAndBroadcastZeroClientFastPath(t *testing.T) {
	// R16-03 & R16-06: BroadcastEvent must fast-path return before marshaling when 0 WS clients exist,
	// and /api/status must serialize empty activeTasks as JSON [] instead of null.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	settings := mgr.GetSettings()
	settings.APIPort = pickFreePort(t)
	settings, err = mgr.UpdateSettings(settings)
	if err != nil {
		t.Fatal(err)
	}

	srv := New(mgr, nil)
	if err := srv.Start(settings.APIPort); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	// Zero WS subscribers: BroadcastEvent must skip json.Marshal completely (would panic otherwise).
	srv.BroadcastEvent("noop", panicMarshaler{})

	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/status", settings.APIPort), nil)
	req.Header.Set("X-VeloDown-Token", settings.APIToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/status, got %d: %s", resp.StatusCode, string(rawBody))
	}
	if !strings.Contains(string(rawBody), `"activeTasks":[]`) {
		t.Fatalf("expected /api/status to serialize empty activeTasks as [], got: %s", string(rawBody))
	}
}

func TestRound17StatusOmitsLargeBTFilesAndRedactsHeaders(t *testing.T) {
	// R17-04: /api/status must exclude completed tasks, omit >200-entry BTFiles slices with
	// btFilesOmitted=true, and still redact sensitive headers, while /api/tasks retains full BTFiles.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bigFiles := make([]model.BTFile, 250)
	for i := range bigFiles {
		bigFiles[i] = model.BTFile{Index: i, Path: fmt.Sprintf("pack/file_%03d.bin", i), Size: 2048, Selected: true}
	}
	now := time.Now()
	if err := st.SaveTask(&model.Task{
		ID:        "r17-bt-paused",
		Type:      model.TaskTypeBT,
		Status:    model.StatusPaused,
		Filename:  "BigPausedTorrent",
		SaveDir:   t.TempDir(),
		TotalSize: 250 * 2048,
		BTFiles:   bigFiles,
		Headers:   map[string]string{"Cookie": "sid=topsecret", "User-Agent": "TestUA"},
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	doneAt := now.Add(-time.Minute)
	if err := st.SaveTask(&model.Task{
		ID:          "r17-bt-done",
		Type:        model.TaskTypeBT,
		Status:      model.StatusCompleted,
		Filename:    "BigDoneTorrent",
		SaveDir:     t.TempDir(),
		TotalSize:   250 * 2048,
		BTFiles:     bigFiles,
		CreatedAt:   doneAt,
		UpdatedAt:   doneAt,
		CompletedAt: &doneAt,
	}); err != nil {
		t.Fatal(err)
	}

	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	settings := mgr.GetSettings()
	settings.APIPort = pickFreePort(t)
	settings, err = mgr.UpdateSettings(settings)
	if err != nil {
		t.Fatal(err)
	}

	srv := New(mgr, nil)
	if err := srv.Start(settings.APIPort); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/status", settings.APIPort), nil)
	req.Header.Set("X-VeloDown-Token", settings.APIToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/status, got %d", resp.StatusCode)
	}
	var statusPayload struct {
		ActiveTasks []*model.Task `json:"activeTasks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&statusPayload); err != nil {
		t.Fatal(err)
	}
	if len(statusPayload.ActiveTasks) != 1 || statusPayload.ActiveTasks[0].ID != "r17-bt-paused" {
		t.Fatalf("expected only paused task in /api/status, got %+v", statusPayload.ActiveTasks)
	}
	got := statusPayload.ActiveTasks[0]
	if !got.BTFilesOmitted || len(got.BTFiles) != 0 {
		t.Fatalf("expected /api/status to omit >200 BTFiles with BTFilesOmitted=true, got omitted=%v len=%d", got.BTFilesOmitted, len(got.BTFiles))
	}
	if got.Headers["Cookie"] != "[redacted]" {
		t.Fatalf("expected /api/status to redact Cookie header, got %q", got.Headers["Cookie"])
	}

	// /api/tasks must still return full BTFiles for both tasks.
	req2, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/tasks", settings.APIPort), nil)
	req2.Header.Set("X-VeloDown-Token", settings.APIToken)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var tasksPayload struct {
		Tasks []*model.Task `json:"tasks"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&tasksPayload); err != nil {
		t.Fatal(err)
	}
	if len(tasksPayload.Tasks) != 2 || len(tasksPayload.Tasks[0].BTFiles) != 250 {
		t.Fatalf("expected /api/tasks to preserve full 250 BTFiles, got %+v", tasksPayload.Tasks)
	}
}
