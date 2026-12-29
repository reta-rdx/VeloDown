package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"velodown/internal/api"
	"velodown/internal/manager"
	"velodown/internal/model"
	"velodown/internal/store"
	"velodown/internal/tray"
)

func TestFilterCLIArgs(t *testing.T) {
	dir := t.TempDir()
	torrentFile := filepath.Join(dir, "sample.torrent")
	if err := os.WriteFile(torrentFile, []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := filterCLIArgs([]string{
		"--minimized",
		"-dev",
		"not-a-url",
		filepath.Join(dir, "missing.torrent"),
		"https://example.com/file.zip",
		"magnet:?xt=urn:btih:0123456789abcdef",
		torrentFile,
	})
	if len(got) != 3 {
		t.Fatalf("expected 3 valid CLI args, got %d: %v", len(got), got)
	}
	if got[0] != "https://example.com/file.zip" || got[1] != "magnet:?xt=urn:btih:0123456789abcdef" || got[2] != torrentFile {
		t.Fatalf("unexpected filtered CLI args: %v", got)
	}

	// R11-09: Second-instance relative .torrent paths must resolve against WorkingDirectory.
	relGot := filterCLIArgsWithDir([]string{"sample.torrent"}, dir)
	if len(relGot) != 1 || filepath.Clean(relGot[0]) != filepath.Clean(torrentFile) {
		t.Fatalf("expected relative .torrent resolved via workDir %q, got %v", dir, relGot)
	}
}

func TestReadTorrentFileLimited(t *testing.T) {
	// R3-07: SelectTorrentFile helper must enforce >0 and <=16 MB size limit.
	dir := t.TempDir()

	small := filepath.Join(dir, "ok.torrent")
	if err := os.WriteFile(small, []byte("d8:announce4:testee"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := readTorrentFileLimited(small)
	if err != nil || res["name"] != "ok.torrent" || res["base64"] == "" {
		t.Fatalf("expected valid small torrent read, got res=%+v err=%v", res, err)
	}

	empty := filepath.Join(dir, "empty.torrent")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readTorrentFileLimited(empty); err == nil {
		t.Fatal("expected empty torrent file to be rejected")
	}

	oversized := filepath.Join(dir, "huge.torrent")
	f, err := os.Create(oversized)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxCLITorrentBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := readTorrentFileLimited(oversized); err == nil {
		t.Fatal("expected >16 MB torrent file to be rejected")
	}
}

func TestUpdateSettingsRollsBackPortOnPersistFailure(t *testing.T) {
	// R3-07: If BoltDB settings persistence fails after binding a new API port,
	// App.UpdateSettings must roll back apiSrv to the previous port.
	pickPort := func() int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		return p
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	oldPort := pickPort()
	newPort := pickPort()
	s := mgr.GetSettings()
	s.APIPort = oldPort
	s, err = mgr.UpdateSettings(s)
	if err != nil {
		t.Fatal(err)
	}

	srv := api.New(mgr, nil)
	if err := srv.Start(oldPort); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	app := &App{mgr: mgr, apiSrv: srv}

	// Close underlying BoltDB so mgr.UpdateSettings fails on SaveSettings
	_ = st.Close()

	next := s
	next.APIPort = newPort
	if _, err := app.UpdateSettings(next); err == nil {
		t.Fatal("expected UpdateSettings to fail when BoltDB is closed")
	}

	running, activePort, _ := srv.Status()
	if !running || activePort != oldPort {
		t.Fatalf("expected API server rolled back to old port %d, got running=%v port=%d", oldPort, running, activePort)
	}
	resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(oldPort) + "/api/ping")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected rolled-back old port %d responding to /api/ping, err=%v resp=%v", oldPort, err, resp)
	}
	_ = resp.Body.Close()
}

func TestProxyValidationAndWebSocketEviction(t *testing.T) {
	// R5-01 & R5-03: UpdateSettings must auto-complete scheme-less host:port proxies, reject
	// invalid proxy schemes, and evict active WebSocket clients on token rotation or port switch.
	pickPort := func() int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		return p
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	port1 := pickPort()
	port2 := pickPort()
	s := mgr.GetSettings()
	s.APIPort = port1
	s, err = mgr.UpdateSettings(s)
	if err != nil {
		t.Fatal(err)
	}

	srv := api.New(mgr, nil)
	if err := srv.Start(port1); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	app := &App{mgr: mgr, apiSrv: srv}

	// Scheme-less proxy auto-completes to http://
	s.ProxyURL = "127.0.0.1:7890"
	saved, err := app.UpdateSettings(s)
	if err != nil || saved.ProxyURL != "http://127.0.0.1:7890" {
		t.Fatalf("expected normalized http://127.0.0.1:7890, got %q err=%v", saved.ProxyURL, err)
	}

	// Invalid proxy scheme is rejected without overwriting saved settings
	bad := saved
	bad.ProxyURL = "socks4://127.0.0.1:1080"
	if _, err := app.UpdateSettings(bad); err == nil {
		t.Fatal("expected invalid socks4 proxy to be rejected")
	}
	if got := app.GetSettings().ProxyURL; got != "http://127.0.0.1:7890" {
		t.Fatalf("expected previous valid proxy preserved, got %q", got)
	}

	// Connect WebSocket with current token, then rotate token -> socket must be closed
	wsURL1 := "ws://127.0.0.1:" + strconv.Itoa(port1) + "/api/ws?token=" + saved.APIToken
	ws1, _, err := websocket.DefaultDialer.Dial(wsURL1, nil)
	if err != nil {
		t.Fatalf("ws1 dial failed: %v", err)
	}
	defer ws1.Close()

	rotated, err := app.RegenerateAPIToken()
	if err != nil {
		t.Fatalf("RegenerateAPIToken failed: %v", err)
	}
	_ = ws1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, rerr := ws1.ReadMessage(); rerr == nil {
		t.Fatal("expected ws1 connected with revoked token to be closed on RegenerateAPIToken")
	}

	// Connect WebSocket with rotated token, then switch API port -> socket on old port must be closed
	wsURL2 := "ws://127.0.0.1:" + strconv.Itoa(port1) + "/api/ws?token=" + rotated.APIToken
	ws2, _, err := websocket.DefaultDialer.Dial(wsURL2, nil)
	if err != nil {
		t.Fatalf("ws2 dial failed: %v", err)
	}
	defer ws2.Close()

	rotated.APIPort = port2
	if _, err := app.UpdateSettings(rotated); err != nil {
		t.Fatalf("switch port failed: %v", err)
	}
	_ = ws2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, rerr := ws2.ReadMessage(); rerr == nil {
		t.Fatal("expected ws2 on old port to be closed on APIPort switch")
	}
}

func TestBindUnbindExtensionIDStatusAndFFmpegCheck(t *testing.T) {
	// R6-03, R6-05, R6-06: Verify BindExtensionID pin/clear without native-host binary,
	// /api/status allowedExtensionId & paused task reporting, WS eviction, and isFFmpegAvailable.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	s := mgr.GetSettings()
	s.APIPort = port
	s, err = mgr.UpdateSettings(s)
	if err != nil {
		t.Fatal(err)
	}

	srv := api.New(mgr, nil)
	if err := srv.Start(port); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	app := &App{mgr: mgr, apiSrv: srv}

	// Add a paused task and verify /api/status includes paused tasks for popup resume (R6-05)
	autoStart := false
	pausedTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:       "https://example.com/paused.zip",
		Filename:  "paused.zip",
		AutoStart: &autoStart,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pin extension ID via BindExtensionID
	extA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := app.BindExtensionID(extA); err != nil {
		t.Fatalf("BindExtensionID(%q) failed: %v", extA, err)
	}

	// Connect WebSocket under extA, then unbind -> socket must be evicted and allowedExtensionId cleared
	wsURL := "ws://127.0.0.1:" + strconv.Itoa(port) + "/api/ws?token=" + s.APIToken
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Origin": []string{"chrome-extension://" + extA},
	})
	if err != nil {
		t.Fatalf("ws dial with bound extA failed: %v", err)
	}
	defer wsConn.Close()

	// Check /api/status exposes allowedExtensionId and includes pausedTask
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/api/status", nil)
	req.Header.Set("X-VeloDown-Token", s.APIToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/status failed: err=%v resp=%v", err, resp)
	}
	var statusPayload struct {
		AllowedExtensionID string       `json:"allowedExtensionId"`
		ActiveTasks        []model.Task `json:"activeTasks"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&statusPayload)
	_ = resp.Body.Close()
	if statusPayload.AllowedExtensionID != extA {
		t.Fatalf("expected allowedExtensionId=%q, got %q", extA, statusPayload.AllowedExtensionID)
	}
	foundPaused := false
	for _, tk := range statusPayload.ActiveTasks {
		if tk.ID == pausedTask.ID && tk.Status == model.StatusPaused {
			foundPaused = true
		}
	}
	if !foundPaused {
		t.Fatalf("expected paused task included in /api/status activeTasks, got %+v", statusPayload.ActiveTasks)
	}

	// Clear extension ID binding -> must clear allowedExtensionId and close active WS
	unbindCfg, err := app.BindExtensionID("")
	if err != nil || unbindCfg.AllowedExtensionID != "" {
		t.Fatalf("expected AllowedExtensionID cleared, got %q err=%v", unbindCfg.AllowedExtensionID, err)
	}
	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, rerr := wsConn.ReadMessage(); rerr == nil {
		t.Fatal("expected WS connection closed when extension binding changed")
	}

	// Now a different extension origin extB is accepted after unbinding
	extBReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/api/status", nil)
	extBReq.Header.Set("Origin", "chrome-extension://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	extBReq.Header.Set("X-VeloDown-Token", s.APIToken)
	extBResp, err := http.DefaultClient.Do(extBReq)
	if err != nil || extBResp.StatusCode != http.StatusOK {
		t.Fatalf("expected extB allowed after unbinding AllowedExtensionID, err=%v resp=%v", err, extBResp)
	}
	_ = extBResp.Body.Close()

	// R6-06: isFFmpegAvailable must verify real file existence, not non-empty string
	tmpDir := t.TempDir()
	if isFFmpegAvailable("") || isFFmpegAvailable(tmpDir) || isFFmpegAvailable(filepath.Join(tmpDir, "missing-ffmpeg.exe")) {
		t.Fatal("expected empty, directory, or missing path to report FFmpegAvailable=false")
	}
	fakeBin := filepath.Join(tmpDir, "ffmpeg.exe")
	if err := os.WriteFile(fakeBin, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !isFFmpegAvailable(fakeBin) {
		t.Fatalf("expected existing binary file %q to report FFmpegAvailable=true", fakeBin)
	}

	// R7-04: Rebinding from extA to extB via BindExtensionID must remove a stale com.velodown.host.json
	// belonging to extA while keeping a manifest that matches extB.
	manifestPath := filepath.Join(mgr.DataDir(), tray.NativeHostName+".json")
	extAManifest, _ := json.Marshal(tray.NativeHostManifest{
		Name:           tray.NativeHostName,
		Path:           fakeBin,
		Type:           "stdio",
		AllowedOrigins: []string{"chrome-extension://" + extA + "/"},
	})
	if err := os.WriteFile(manifestPath, extAManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	extB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := app.BindExtensionID(extB); err != nil {
		t.Fatalf("BindExtensionID(extB) failed: %v", err)
	}
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale extA Native Host manifest removed when rebinding to extB, stat err=%v", err)
	}
	if tray.IsNativeHostInstalled(mgr.DataDir(), extB) {
		t.Fatal("expected IsNativeHostInstalled=false for extB when manifest is absent")
	}

	// Write a manifest matching extB -> rebinding extB again must preserve it
	extBManifest, _ := json.Marshal(tray.NativeHostManifest{
		Name:           tray.NativeHostName,
		Path:           fakeBin,
		Type:           "stdio",
		AllowedOrigins: []string{"chrome-extension://" + extB + "/"},
	})
	if err := os.WriteFile(manifestPath, extBManifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := app.BindExtensionID(extB); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("expected matching extB manifest preserved on BindExtensionID(extB), err=%v", err)
	}
}

func TestRound14SecondInstanceSingleArgStartupBarrierAndMagnetTorrentSuffix(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	// R14-04: Bindings invoked before startupDone closes must wait cleanly until initialization completes.
	app := NewApp()
	doneList := make(chan []*model.Task, 1)
	go func() {
		doneList <- app.ListTasks()
	}()
	select {
	case <-doneList:
		t.Fatal("expected ListTasks() to wait on startupDone barrier before startup finishes")
	case <-time.After(30 * time.Millisecond):
	}
	app.mgr = mgr
	close(app.startupDone)
	select {
	case got := <-doneList:
		if got == nil {
			t.Fatal("expected non-nil task slice after startupDone barrier released")
		}
	case <-time.After(time.Second):
		t.Fatal("ListTasks() did not unblock after startupDone closed")
	}

	// R14-03 & R14-23: Wails SecondInstanceData.Args already strips os.Args[0]; a single CLI URL or
	// magnet ending in ".torrent" must NOT be sliced off by [1:] or dropped by local os.Stat.
	magnetWithDotTorrent := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Ubuntu.torrent"
	app.onSecondInstance(optionsSecondInstance{
		Args: []string{magnetWithDotTorrent},
	})
	app.cliMu.Lock()
	queued := append([]string(nil), app.pendingCLI...)
	app.cliMu.Unlock()
	if len(queued) != 1 || queued[0] != magnetWithDotTorrent {
		t.Fatalf("expected single second-instance arg preserved without [1:] drop, got %v", queued)
	}
}

func TestRound15CLITorrentPromptPreservesFilename(t *testing.T) {
	// R15-09: handleCLIArgs for a local .torrent file must include Filename=filepath.Base(arg)
	// while keeping CustomFilename=false so NewTaskModal displays the real .torrent name.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var gotPrompt model.IncomingPrompt
	mgr, err := manager.New(st, manager.EventHandlers{
		OnIncomingPrompt: func(p model.IncomingPrompt) {
			gotPrompt = p
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	torrentPath := filepath.Join(t.TempDir(), "ubuntu-24.04.torrent")
	if err := os.WriteFile(torrentPath, []byte("d4:infod4:name6:ubuntuee"), 0o644); err != nil {
		t.Fatal(err)
	}

	app := &App{mgr: mgr}
	app.handleCLIArgs([]string{torrentPath})

	if gotPrompt.Request.Filename != "ubuntu-24.04.torrent" {
		t.Fatalf("expected CLI torrent prompt filename %q, got %q", "ubuntu-24.04.torrent", gotPrompt.Request.Filename)
	}
	if gotPrompt.Request.CustomFilename == nil || *gotPrompt.Request.CustomFilename {
		t.Fatalf("expected CustomFilename=false so metainfo BestName is used on AddTask, got %v", gotPrompt.Request.CustomFilename)
	}
}

func TestRound16OpenDirectoryWarningAndFFmpegExecutableCheck(t *testing.T) {
	// R16-05 (a): Multi-file BT directories ending in .com/.iso must NOT trigger high-risk executable warning,
	// whereas regular executable files still MUST trigger the warning.
	tmpDir := t.TempDir()
	btDir := filepath.Join(tmpDir, "Movie.Release.SiteName.com")
	if err := os.MkdirAll(btDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if shouldPromptHighRiskOpen(btDir) {
		t.Fatalf("expected multi-file BT directory %q not to prompt as high-risk executable", btDir)
	}
	exeFile := filepath.Join(tmpDir, "installer.com")
	if err := os.WriteFile(exeFile, []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !shouldPromptHighRiskOpen(exeFile) {
		t.Fatalf("expected regular .com file %q to prompt as high-risk executable", exeFile)
	}

	// R16-05 (b): isFFmpegAvailable must reject arbitrary non-executable documents like readme.txt,
	// while still accepting real executable paths like ffmpeg.exe.
	txtFile := filepath.Join(tmpDir, "readme.txt")
	if err := os.WriteFile(txtFile, []byte("not ffmpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isFFmpegAvailable(txtFile) {
		t.Fatalf("expected non-executable text file %q to report FFmpegAvailable=false", txtFile)
	}
	ffmpegExe := filepath.Join(tmpDir, "ffmpeg.exe")
	if err := os.WriteFile(ffmpegExe, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !isFFmpegAvailable(ffmpegExe) {
		t.Fatalf("expected executable %q to report FFmpegAvailable=true", ffmpegExe)
	}
}
