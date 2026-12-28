package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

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

	// 1. Ping should succeed without token
	resp, err := http.Get(base + "/api/ping")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ping failed: err=%v status=%v", err, resp)
	}
	_ = resp.Body.Close()

	// 2. Status without token must be rejected with 401
	resp, err = http.Get(base + "/api/status")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	// 3. Local dummy file server for silent takeover download test
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "auth=ok" {
			http.Error(w, "no cookie", http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "hello.bin", time.Now(), bytes.NewReader([]byte("hello velodown bridge!")))
	}))
	defer fileSrv.Close()

	// 4. Confirm-mode takeover emits incoming prompt
	confirmBody, _ := json.Marshal(map[string]any{
		"url":      fileSrv.URL + "/hello.bin",
		"filename": "hello.bin",
		"headers":  map[string]string{"Cookie": "auth=ok"},
	})
	req, _ := http.NewRequest(http.MethodPost, base+"/api/takeover", bytes.NewReader(confirmBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-VeloDown-Token", settings.APIToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm takeover failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	mu.Lock()
	gotPrompts := len(prompts)
	mu.Unlock()
	if gotPrompts != 1 {
		t.Fatalf("expected 1 incoming prompt, got %d", gotPrompts)
	}

	// 5. Silent-mode takeover starts & completes real download with forwarded Cookie
	silentBody, _ := json.Marshal(map[string]any{
		"url":      fileSrv.URL + "/hello.bin",
		"filename": "hello.bin",
		"mode":     "silent",
		"headers":  map[string]string{"Cookie": "auth=ok"},
	})
	req2, _ := http.NewRequest(http.MethodPost, base+"/api/takeover", bytes.NewReader(silentBody))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-VeloDown-Token", settings.APIToken)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("silent takeover failed: err=%v resp=%v", err, resp2)
	}
	var out struct {
		Task model.Task `json:"task"`
	}
	_ = json.NewDecoder(resp2.Body).Decode(&out)
	_ = resp2.Body.Close()

	// Wait for completion
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tk := mgr.GetTask(out.Task.ID)
		if tk != nil && tk.Status == model.StatusCompleted {
			data, err := os.ReadFile(tk.FilePath)
			if err != nil || string(data) != "hello velodown bridge!" {
				t.Fatalf("unexpected downloaded data: %q err=%v", string(data), err)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for silent takeover task to complete: %+v", mgr.GetTask(out.Task.ID))
}
