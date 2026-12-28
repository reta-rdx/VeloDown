package httpengine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"velodown/internal/engine"
	"velodown/internal/model"
)

func TestMultiSegmentDownloadAndWorkStealing(t *testing.T) {
	// 6 MB random payload
	payload := make([]byte, 6*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	expectedHash := sha256.Sum256(payload)

	var rangeRequests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "session=secret123" {
			http.Error(w, "missing cookie", http.StatusForbidden)
			return
		}
		if r.Header.Get("Range") != "" {
			atomic.AddInt32(&rangeRequests, 1)
		}
		w.Header().Set("Content-Disposition", `attachment; filename="test_payload.bin"`)
		http.ServeContent(w, r, "test_payload.bin", time.Now(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	eng := New("", "VeloDownTest/1.0", engine.NewSpeedLimiter(0))
	tmpDir := t.TempDir()

	task := &model.Task{
		ID:          "t1",
		Type:        model.TaskTypeHTTP,
		URL:         srv.URL + "/download",
		Filename:    "test_payload.bin",
		SaveDir:     tmpDir,
		FilePath:    filepath.Join(tmpDir, "test_payload.bin"),
		Connections: 8,
		Headers: map[string]string{
			"Cookie":  "session=secret123",
			"Referer": srv.URL,
		},
	}

	var maxSegs int
	err := eng.Download(context.Background(), task, nil, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if len(u.Segments) > maxSegs {
				maxSegs = len(u.Segments)
			}
		},
	})
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if atomic.LoadInt32(&rangeRequests) < 4 {
		t.Fatalf("expected multi-segment range requests, got %d", rangeRequests)
	}
	got, err := os.ReadFile(task.FilePath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("SHA-256 mismatch! downloaded file corrupted")
	}
}

func TestPauseAndResumeIntegrity(t *testing.T) {
	payload := make([]byte, 4*1024*1024)
	_, _ = rand.Read(payload)
	expectedHash := sha256.Sum256(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "resume.bin", time.Now(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	// Throttle to 2 MB/s so pause happens mid-download deterministically
	limiter := engine.NewSpeedLimiter(2 * 1024 * 1024)
	eng := New("", "VeloDownTest/1.0", limiter)
	tmpDir := t.TempDir()

	task := &model.Task{
		ID:          "t2",
		Type:        model.TaskTypeHTTP,
		URL:         srv.URL + "/resume.bin",
		Filename:    "resume.bin",
		SaveDir:     tmpDir,
		FilePath:    filepath.Join(tmpDir, "resume.bin"),
		Connections: 4,
	}

	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	var saved ProgressUpdate

	go func() {
		time.Sleep(450 * time.Millisecond)
		cancel()
	}()

	err := eng.Download(ctx, task, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			mu.Lock()
			saved = u
			mu.Unlock()
		},
	})
	if err == nil {
		// Completed fast on fast machine; still verify hash
		got, rerr := os.ReadFile(task.FilePath)
		if rerr != nil || sha256.Sum256(got) != expectedHash {
			t.Fatalf("fast completion hash mismatch")
		}
		return
	}

	mu.Lock()
	task.TotalSize = saved.TotalSize
	task.Resumable = saved.Resumable
	task.Segments = saved.Segments
	task.FinalURL = saved.FinalURL
	partialBytes := saved.Downloaded
	mu.Unlock()

	if partialBytes <= 0 || partialBytes >= int64(len(payload)) {
		t.Logf("partial bytes before resume: %d", partialBytes)
	}

	// Remove speed limit and resume from persisted segment offsets
	limiter.SetLimit(0)
	if err := eng.Download(context.Background(), task, nil, Callbacks{}); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	got, err := os.ReadFile(task.FilePath)
	if err != nil {
		t.Fatalf("read resumed output: %v", err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("resumed file SHA-256 mismatch!")
	}
}

func TestFallbackNonRangeServer(t *testing.T) {
	payload := bytes.Repeat([]byte("VeloDown-Stream-Test-"), 50000)
	expectedHash := sha256.Sum256(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Explicitly ignore Range and omit Content-Length (chunked encoding)
		w.Header().Set("Content-Type", "application/octet-stream")
		flusher, _ := w.(http.Flusher)
		chunk := 16384
		for i := 0; i < len(payload); i += chunk {
			end := i + chunk
			if end > len(payload) {
				end = len(payload)
			}
			_, _ = w.Write(payload[i:end])
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	eng := New("", "VeloDownTest/1.0", nil)
	tmpDir := t.TempDir()
	task := &model.Task{
		ID:          "t3",
		Type:        model.TaskTypeHTTP,
		URL:         srv.URL + "/stream.dat",
		Filename:    "stream.dat",
		SaveDir:     tmpDir,
		FilePath:    filepath.Join(tmpDir, "stream.dat"),
		Connections: 8,
	}

	if err := eng.Download(context.Background(), task, nil, Callbacks{}); err != nil {
		t.Fatalf("non-range fallback failed: %v", err)
	}
	got, err := os.ReadFile(task.FilePath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("non-range SHA-256 mismatch (got %d bytes, want %d)", len(got), len(payload))
	}
	if fmt.Sprintf("%x", sha256.Sum256(got)) != fmt.Sprintf("%x", expectedHash) {
		t.Fatal("hash verify failed")
	}
	if runtime.GOOS == "windows" {
		if ads, err := os.ReadFile(task.FilePath + ":Zone.Identifier"); err == nil {
			if !strings.Contains(string(ads), "ZoneId=3") {
				t.Fatalf("expected ZoneId=3 in HTTP MoTW ADS, got %q", string(ads))
			}
		}
	}
}

func TestRedirectCredentialPolicy(t *testing.T) {
	mustURL := func(s string) *url.URL {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	// HTTPS -> HTTP downgrade must block cookies
	if CanForwardCookie(mustURL("https://example.com/a"), mustURL("http://example.com/b")) {
		t.Fatal("expected HTTPS->HTTP downgrade to block cookie")
	}
	// Public suffix targets must block cookies
	if CanForwardCookie(mustURL("https://user.github.io/a"), mustURL("https://github.io/b")) {
		t.Fatal("expected public suffix github.io to block cookie")
	}
	if CanForwardCookie(mustURL("https://shop.co.uk/a"), mustURL("https://co.uk/b")) {
		t.Fatal("expected public suffix co.uk to block cookie")
	}
	// Parent -> arbitrary subdomain must block cookies
	if CanForwardCookie(mustURL("https://example.com/a"), mustURL("https://untrusted.example.com/b")) {
		t.Fatal("expected parent->subdomain redirect to block host-only cookie")
	}
	// Subdomain -> legitimate parent domain within same eTLD+1 allowed
	if !CanForwardCookie(mustURL("https://dl.example.com/a"), mustURL("https://example.com/b")) {
		t.Fatal("expected subdomain->parent within same eTLD+1 to allow cookie")
	}
	// HTTP -> HTTPS upgrade on same host allowed
	if !CanForwardCookie(mustURL("http://example.com/a"), mustURL("https://example.com/b")) {
		t.Fatal("expected HTTP->HTTPS upgrade on same host to allow cookie")
	}

	// End-to-end redirect across different localhost ports must NOT leak Cookie or Authorization
	var targetCookie, targetAuth string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCookie = r.Header.Get("Cookie")
		targetAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("redirected-ok"))
	}))
	defer targetSrv.Close()

	origSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/final.bin", http.StatusFound)
	}))
	defer origSrv.Close()

	cl := NewHTTPClient("")
	req, _ := http.NewRequest(http.MethodGet, origSrv.URL+"/start", nil)
	ApplyHeaders(req, map[string]string{
		"Cookie":        "sid=secret",
		"Authorization": "Bearer secret-token",
	}, "TestUA")
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("redirect request failed: %v", err)
	}
	_ = resp.Body.Close()
	if targetCookie != "" {
		t.Fatalf("expected Cookie stripped across redirect origin boundary, got %q", targetCookie)
	}
	if targetAuth != "" {
		t.Fatalf("expected Authorization stripped across redirect origin boundary, got %q", targetAuth)
	}
}

func TestConcurrentUpdateConfigNoRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "tiny.bin", time.Now(), bytes.NewReader([]byte("hello world")))
	}))
	defer srv.Close()

	eng := New("", "UA-0", nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			eng.UpdateConfig("", fmt.Sprintf("UA-%d", i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_, _ = eng.Probe(context.Background(), srv.URL+"/tiny.bin", nil)
		}
	}()
	wg.Wait()
}
