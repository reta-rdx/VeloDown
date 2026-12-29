package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func serverPort(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPingDesktopIdentityCheck(t *testing.T) {
	// Fake 200 server must be rejected
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"app":"OtherApp","running":true}`))
	}))
	defer fakeSrv.Close()
	if pingDesktop(serverPort(t, fakeSrv)) {
		t.Fatal("expected non-VeloDown 200 server to fail pingDesktop")
	}

	// Plain HTML 200 server must be rejected
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>ok</html>"))
	}))
	defer htmlSrv.Close()
	if pingDesktop(serverPort(t, htmlSrv)) {
		t.Fatal("expected plain HTML 200 server to fail pingDesktop")
	}

	// Genuine VeloDown ping must succeed
	realSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ping" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"app":"VeloDown","version":"1.0.0","running":true}`))
	}))
	defer realSrv.Close()
	if !pingDesktop(serverPort(t, realSrv)) {
		t.Fatal("expected genuine VeloDown ping server to pass pingDesktop")
	}
}

func TestLoadBridgeInfoPortBounds(t *testing.T) {
	// R8-05: bridge.json ports outside 1024..65535 must safely default to 16888.
	dir := t.TempDir()
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{`{"port": 0}`, 16888},
		{`{"port": 80}`, 16888},
		{`{"port": 70000}`, 16888},
		{`{"port": -5}`, 16888},
		{`{"port": 17888, "token": "abc"}`, 17888},
	} {
		p := filepath.Join(dir, "bridge.json")
		if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		got := loadBridgeInfoFromPath(p)
		if got.Port != tc.want {
			t.Fatalf("loadBridgeInfoFromPath(%s).Port = %d, want %d", tc.raw, got.Port, tc.want)
		}
	}

	// R11-01: Stale non-existent exePath in bridge.json must fall back to sibling velodown.exe.
	stalePath := filepath.Join(dir, "bridge_stale.json")
	if err := os.WriteFile(stalePath, []byte(`{"port": 16888, "exePath": "Z:\\does\\not\\exist\\velodown.exe"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	gotStale := loadBridgeInfoFromPath(stalePath)
	if gotStale.ExePath == `Z:\does\not\exist\velodown.exe` || filepath.Base(gotStale.ExePath) != "velodown.exe" {
		t.Fatalf("expected stale exePath to fall back to sibling velodown.exe, got %q", gotStale.ExePath)
	}

	// R14-19: Non-.exe or relative exePath in bridge.json must be rejected in favor of sibling velodown.exe.
	nonExeFile := filepath.Join(dir, "payload.bat")
	_ = os.WriteFile(nonExeFile, []byte("echo bad"), 0o644)
	badBridge := filepath.Join(dir, "bridge_non_exe.json")
	_ = os.WriteFile(badBridge, []byte(`{"port": 16888, "exePath": "`+filepath.ToSlash(nonExeFile)+`"}`), 0o600)
	gotBad := loadBridgeInfoFromPath(badBridge)
	if gotBad.ExePath == nonExeFile || filepath.Base(gotBad.ExePath) != "velodown.exe" {
		t.Fatalf("expected non-.exe exePath rejected, got %q", gotBad.ExePath)
	}
	// Self-Audit Defect 7A: UNC remote SMB exePath in bridge.json must be rejected without dialing remote share.
	uncBridge := filepath.Join(dir, "bridge_unc.json")
	_ = os.WriteFile(uncBridge, []byte(`{"port": 16888, "exePath": "\\\\127.0.0.1\\share\\velodown.exe"}`), 0o600)
	gotUNC := loadBridgeInfoFromPath(uncBridge)
	if strings.HasPrefix(gotUNC.ExePath, `\\`) || filepath.Base(gotUNC.ExePath) != "velodown.exe" {
		t.Fatalf("expected UNC exePath rejected in favor of local velodown.exe, got %q", gotUNC.ExePath)
	}
}

func TestRound14WriteNativeMessageFrameLimit(t *testing.T) {
	// R14-19: Payloads exceeding Chrome's 1 MiB Native Messaging stdout cap must emit a compact error frame.
	huge := make([]byte, maxNativeStdoutBytes+16)
	for i := range huge {
		huge[i] = 'a'
	}
	origStdout := os.Stdout
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wPipe
	writeNativeMessage(map[string]string{"blob": string(huge)})
	_ = wPipe.Close()
	os.Stdout = origStdout

	var frameLen uint32
	if err := binary.Read(rPipe, binary.LittleEndian, &frameLen); err != nil {
		t.Fatalf("read native frame length: %v", err)
	}
	if frameLen == 0 || frameLen > maxNativeStdoutBytes {
		t.Fatalf("expected compact error frame <= 1 MiB, got %d bytes", frameLen)
	}
	body, err := io.ReadAll(rPipe)
	_ = rPipe.Close()
	if err != nil {
		t.Fatal(err)
	}
	var msg outgoingMsg
	if err := json.Unmarshal(body, &msg); err != nil || msg.OK {
		t.Fatalf("expected OK=false error frame, got msg=%+v err=%v", msg, err)
	}
}
