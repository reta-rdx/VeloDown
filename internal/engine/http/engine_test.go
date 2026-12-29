package httpengine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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

	// End-to-end redirect across different localhost ports must NOT leak Cookie, Authorization, or custom API keys (AUD-04)
	var targetCookie, targetAuth, targetAPIKey, targetAuthTok string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCookie = r.Header.Get("Cookie")
		targetAuth = r.Header.Get("Authorization")
		targetAPIKey = r.Header.Get("X-Api-Key")
		targetAuthTok = r.Header.Get("X-Auth-Token")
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
		"X-Api-Key":     "key-123",
		"X-Auth-Token":  "tok-456",
	}, "TestUA")
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("redirect request failed: %v", err)
	}
	_ = resp.Body.Close()
	if targetCookie != "" || targetAuth != "" || targetAPIKey != "" || targetAuthTok != "" {
		t.Fatalf("sensitive headers leaked across redirect: cookie=%q auth=%q apiKey=%q authTok=%q",
			targetCookie, targetAuth, targetAPIKey, targetAuthTok)
	}

	// AUD-04: ScopeHeadersForRedirect must also strip X-Api-Key & X-Auth-Token
	scoped := ScopeHeadersForRedirect(origSrv.URL+"/start", targetSrv.URL+"/final.bin", map[string]string{
		"Cookie":        "sid=secret",
		"Authorization": "Bearer secret-token",
		"X-Api-Key":     "key-123",
		"X-Auth-Token":  "tok-456",
		"User-Agent":    "TestUA",
	})
	if len(scoped) != 1 || scoped["User-Agent"] != "TestUA" {
		t.Fatalf("expected only User-Agent preserved in ScopeHeadersForRedirect, got %+v", scoped)
	}
}

func TestConcurrentSameFilenameAtomicPartFile(t *testing.T) {
	// AUD-06: Concurrent downloads resolving to the same filename must not collide or overwrite each other.
	payloadA := bytes.Repeat([]byte("FILE-A-CONTENT-"), 64*1024)
	payloadB := bytes.Repeat([]byte("FILE-B-CONTENT-"), 64*1024)
	hashA := sha256.Sum256(payloadA)
	hashB := sha256.Sum256(payloadB)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/same.bin":
			http.ServeContent(w, r, "same.bin", time.Now(), bytes.NewReader(payloadA))
		case "/b/same.bin":
			http.ServeContent(w, r, "same.bin", time.Now(), bytes.NewReader(payloadB))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", nil)
	dir := t.TempDir()

	var pathA, pathB string
	var errA, errB error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		errA = eng.Download(context.Background(), &model.Task{
			ID: "c1", Type: model.TaskTypeHTTP, URL: srv.URL + "/a/same.bin",
			Filename: "same.bin", SaveDir: dir, Connections: 2,
		}, nil, Callbacks{
			OnPersist: func(u ProgressUpdate) {
				if u.FilePath != "" {
					pathA = u.FilePath
				}
			},
		})
	}()
	go func() {
		defer wg.Done()
		errB = eng.Download(context.Background(), &model.Task{
			ID: "c2", Type: model.TaskTypeHTTP, URL: srv.URL + "/b/same.bin",
			Filename: "same.bin", SaveDir: dir, Connections: 2,
		}, nil, Callbacks{
			OnPersist: func(u ProgressUpdate) {
				if u.FilePath != "" {
					pathB = u.FilePath
				}
			},
		})
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("concurrent same-name downloads failed: errA=%v errB=%v", errA, errB)
	}
	if pathA == "" || pathB == "" || pathA == pathB {
		t.Fatalf("expected distinct paths for concurrent same-name downloads, got pathA=%q pathB=%q", pathA, pathB)
	}
	gotA, _ := os.ReadFile(pathA)
	gotB, _ := os.ReadFile(pathB)
	if sha256.Sum256(gotA) != hashA || sha256.Sum256(gotB) != hashB {
		t.Fatal("concurrent same-name download content corrupted or overwritten")
	}
}

func TestZeroByteFileDownload(t *testing.T) {
	// AUD-14: 0-byte resource must complete cleanly without failing on HTTP 416 Range Not Satisfiable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "empty.txt", time.Now(), bytes.NewReader(nil))
	}))
	defer srv.Close()

	eng := New("", "TestUA", nil)
	dir := t.TempDir()
	var outPath string
	err := eng.Download(context.Background(), &model.Task{
		ID: "zero1", Type: model.TaskTypeHTTP, URL: srv.URL + "/empty.txt",
		Filename: "empty.txt", SaveDir: dir, Connections: 4,
	}, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	})
	if err != nil {
		t.Fatalf("0-byte download failed: %v", err)
	}
	st, err := os.Stat(outPath)
	if err != nil || st.Size() != 0 {
		t.Fatalf("expected 0-byte file at %q, err=%v st=%v", outPath, err, st)
	}
}

func TestHeadZeroContentLengthDynamicDownload(t *testing.T) {
	// R3-04: Dynamic endpoints returning Content-Length: 0 on HEAD must NOT short-circuit to a 0-byte file;
	// Step 2 GET must fetch the real content.
	payload := bytes.Repeat([]byte("DYNAMIC-BODY-DATA-"), 4096)
	expectedHash := sha256.Sum256(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.ServeContent(w, r, "dynamic.bin", time.Now(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	eng := New("", "TestUA", nil)
	dir := t.TempDir()
	var outPath string
	err := eng.Download(context.Background(), &model.Task{
		ID: "dyn-head-cl0", Type: model.TaskTypeHTTP, URL: srv.URL + "/dynamic.bin",
		Filename: "dynamic.bin", SaveDir: dir, Connections: 4,
	}, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	})
	if err != nil {
		t.Fatalf("dynamic download after HEAD CL:0 failed: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("expected %d bytes with matching SHA-256, got %d bytes", len(payload), len(got))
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

func TestHTTPRedirectSSRFHeadErrorAndResume200Guards(t *testing.T) {
	// 1. R5-02: ValidateHTTPRedirect blocks public -> loopback/link-local/unspecified/file redirects
	// while permitting public -> public and loopback -> loopback redirects.
	mustURL := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	pubOrig := mustURL("https://downloads.example.com/app.zip")
	for _, blocked := range []string{
		"http://127.0.0.1:16888/api/status",
		"http://localhost:8080/internal",
		"http://sub.localhost/internal",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/test",
		"file:///C:/Windows/win.ini",
	} {
		if err := ValidateHTTPRedirect(pubOrig, mustURL(blocked)); err == nil {
			t.Fatalf("expected redirect from public origin to %q to be blocked", blocked)
		}
	}
	if err := ValidateHTTPRedirect(pubOrig, mustURL("https://cdn.example.net/app.zip")); err != nil {
		t.Fatalf("expected public->public redirect allowed, got %v", err)
	}
	if err := ValidateHTTPRedirect(mustURL("http://127.0.0.1:8001/a"), mustURL("http://127.0.0.1:8002/b")); err != nil {
		t.Fatalf("expected loopback->loopback redirect allowed, got %v", err)
	}

	// 2. R5-05: Failed HEAD redirect (e.g. 302 -> /405) must NOT poison FinalURL for GET fallback.
	payload := bytes.Repeat([]byte("HEAD-REDIRECT-SAFE-"), 2048)
	expectedHash := sha256.Sum256(payload)
	headRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download.bin":
			if r.Method == http.MethodHead {
				http.Redirect(w, r, "/error-405", http.StatusFound)
				return
			}
			http.ServeContent(w, r, "download.bin", time.Now(), bytes.NewReader(payload))
		case "/error-405":
			http.Error(w, "HEAD not allowed", http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	}))
	defer headRedirectSrv.Close()

	eng := New("", "TestUA", nil)
	dir := t.TempDir()
	var outPath string
	if err := eng.Download(context.Background(), &model.Task{
		ID: "head-redir-405", Type: model.TaskTypeHTTP,
		URL: headRedirectSrv.URL + "/download.bin", Filename: "download.bin",
		SaveDir: dir, Connections: 2,
	}, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("download failed when HEAD redirected to 405: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil || sha256.Sum256(got) != expectedHash {
		t.Fatalf("downloaded content mismatch after HEAD 405 redirect: err=%v", err)
	}

	// 3. R5-02: Resuming an existing .vdlpart at curPos == 0 must reject a 200 OK non-Range response
	// instead of overwriting existing .vdlpart bytes with an HTML error/login page.
	html200Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>expired link login page</html>"))
	}))
	defer html200Srv.Close()

	resumeDir := t.TempDir()
	resumeTarget := filepath.Join(resumeDir, "resumed.bin")
	sentinel := []byte("EXISTING-VALID-PART-DATA-DO-NOT-CORRUPT")
	if err := os.WriteFile(resumeTarget+".vdlpart", sentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	resumeTask := &model.Task{
		ID: "resume-200-guard", Type: model.TaskTypeHTTP,
		URL: html200Srv.URL + "/resumed.bin", FinalURL: html200Srv.URL + "/resumed.bin",
		Filename: "resumed.bin", SaveDir: resumeDir, FilePath: resumeTarget,
		TotalSize: int64(len(sentinel)), Resumable: true, Connections: 1,
		Segments: []model.Segment{{Index: 0, Start: 0, End: int64(len(sentinel) - 1), Downloaded: 0}},
	}
	if err := eng.Download(context.Background(), resumeTask, nil, Callbacks{}); err == nil {
		t.Fatal("expected resume receiving 200 OK instead of 206 to fail")
	}
	partAfter, err := os.ReadFile(resumeTarget + ".vdlpart")
	if err != nil || !bytes.Equal(partAfter, sentinel) {
		t.Fatalf(".vdlpart was corrupted by unexpected 200 OK on resume: %q", string(partAfter))
	}
}

func TestHTTPZonedIPv6AndDNSRedirectSSRFGuard(t *testing.T) {
	// R6-01: RFC 6874 IPv6 %25zone literals, IPv4-mapped IPv6, and hostnames resolving to
	// loopback/link-local/unspecified IPs must be blocked on redirects from non-loopback origins,
	// while LAN NAS (RFC1918) and TUN Fake-IP (198.18.0.0/15) remain permitted.
	mustURL := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	pubOrig := mustURL("https://downloads.example.com/release.zip")

	for _, blocked := range []string{
		"http://[fe80::550a:9c7:5fb1:689%2513]:8080/meta",
		"http://[::1%251]:16888/api/ping",
		"http://[::ffff:127.0.0.1]:16888/api/ping",
		"http://[::ffff:127.0.0.1%251]:16888/api/ping",
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://[::]/root",
	} {
		if err := ValidateHTTPRedirect(pubOrig, mustURL(blocked)); err == nil {
			t.Fatalf("expected zoned/mapped IPv6 redirect %q to be blocked", blocked)
		}
	}

	fakeLookup := func(ipStr string) func(context.Context, string) ([]net.IPAddr, error) {
		return func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP(ipStr)}}, nil
		}
	}

	for _, blockedIP := range []string{"127.0.0.1", "::1", "169.254.169.254", "fe80::1", "0.0.0.0"} {
		err := validateRedirectResolvedIPs(
			context.Background(),
			pubOrig,
			mustURL("http://rebind.attacker.test:16888/api/ping"),
			fakeLookup(blockedIP),
		)
		if err == nil {
			t.Fatalf("expected redirect domain resolving to %s to be blocked", blockedIP)
		}
	}

	for _, allowedIP := range []string{"93.184.216.34", "192.168.1.50", "10.0.0.12", "198.18.0.10"} {
		err := validateRedirectResolvedIPs(
			context.Background(),
			pubOrig,
			mustURL("https://cdn.example.net/release.zip"),
			fakeLookup(allowedIP),
		)
		if err != nil {
			t.Fatalf("expected redirect domain resolving to %s (CDN/NAS/FakeIP) allowed, got %v", allowedIP, err)
		}
	}

	// Loopback -> loopback domain redirect remains allowed
	if err := validateRedirectResolvedIPs(
		context.Background(),
		mustURL("http://127.0.0.1:8001/start"),
		mustURL("http://local.dev.test:8002/file.bin"),
		fakeLookup("127.0.0.1"),
	); err != nil {
		t.Fatalf("expected loopback->loopback redirect allowed, got %v", err)
	}
}

func TestNonRangeAndChunkedRetryResetsOffsetWithoutCorruption(t *testing.T) {
	// R7-01: When a non-Range server (either known Content-Length or unknown-length chunked)
	// drops the connection mid-stream on attempt #1, retry attempt #2 must reset seg.Downloaded
	// and truncate .vdlpart back to 0 rather than appending from the failed byte offset.
	payload := make([]byte, 512*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	expectedHash := sha256.Sum256(payload)

	// Case 1: Non-Range server with explicit Content-Length aborting halfway on first full GET
	var fixedGetHits int32
	fixedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		// Probe step 2 sends Range: bytes=0-0; return 200 OK full payload on probe,
		// then abort the first real download GET mid-way to force an in-segment retry.
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:1024])
			return
		}
		hit := atomic.AddInt32(&fixedGetHits, 1)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		if hit == 1 {
			_, _ = w.Write(payload[:200*1024])
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(payload)
	}))
	defer fixedSrv.Close()

	eng := New("", "TestUA", nil)
	dir := t.TempDir()
	fixedOut := filepath.Join(dir, "fixed_nonrange.bin")
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r7-01-fixed", Type: model.TaskTypeHTTP,
		URL: fixedSrv.URL + "/fixed_nonrange.bin", Filename: "fixed_nonrange.bin",
		SaveDir: dir, FilePath: fixedOut, Connections: 4,
	}, nil, Callbacks{}); err != nil {
		t.Fatalf("non-Range fixed-length retry download failed: %v", err)
	}
	gotFixed, err := os.ReadFile(fixedOut)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotFixed) != len(payload) || sha256.Sum256(gotFixed) != expectedHash {
		t.Fatalf("non-Range fixed-length file corrupted on retry: got %d bytes, hash match=%v", len(gotFixed), sha256.Sum256(gotFixed) == expectedHash)
	}

	// Case 2: Chunked unknown-length stream (Transfer-Encoding: chunked, ContentLength == -1)
	// aborting mid-chunk on first download GET
	var chunkedGetHits int32
	chunkedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		flusher, _ := w.(http.Flusher)
		if r.Header.Get("Range") != "" {
			// Flush header + first chunk and continue streaming so net/http uses Transfer-Encoding: chunked (ContentLength == -1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:512])
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write(payload[512:])
			return
		}
		hit := atomic.AddInt32(&chunkedGetHits, 1)
		if hit == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:180*1024])
			if flusher != nil {
				flusher.Flush()
			}
			panic(http.ErrAbortHandler)
		}
		for off := 0; off < len(payload); off += 32 * 1024 {
			end := off + 32*1024
			if end > len(payload) {
				end = len(payload)
			}
			_, _ = w.Write(payload[off:end])
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer chunkedSrv.Close()

	chunkedOut := filepath.Join(dir, "chunked_nonrange.bin")
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r7-01-chunked", Type: model.TaskTypeHTTP,
		URL: chunkedSrv.URL + "/chunked_nonrange.bin", Filename: "chunked_nonrange.bin",
		SaveDir: dir, FilePath: chunkedOut, Connections: 4,
	}, nil, Callbacks{}); err != nil {
		t.Fatalf("chunked retry download failed: %v", err)
	}
	gotChunked, err := os.ReadFile(chunkedOut)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotChunked) != len(payload) || sha256.Sum256(gotChunked) != expectedHash {
		t.Fatalf("chunked file corrupted on retry: got %d bytes (want %d), hash match=%v", len(gotChunked), len(payload), sha256.Sum256(gotChunked) == expectedHash)
	}
}

func TestHTTPSameHostPortRedirectAndDNSRebindingDialGuard(t *testing.T) {
	// R7-03: Verify DialContext blocks DNS rebinding (CheckRedirect sees public IP, DialContext
	// sees 127.0.0.1 or 169.254.169.254) and blocks same-hostname port-hop redirects to loopback.
	var targetHits int32
	localTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetHits, 1)
		_, _ = w.Write([]byte("sensitive-loopback-payload"))
	}))
	defer localTarget.Close()
	targetURL, _ := url.Parse(localTarget.URL)
	targetPort := targetURL.Port()

	var lookupCalls int32
	rebindingLookup := func(_ context.Context, host string) ([]net.IPAddr, error) {
		call := atomic.AddInt32(&lookupCalls, 1)
		if host == "rebind.attacker.invalid" {
			// Call 1 (during CheckRedirect): pretends to be a public IP; Call 2 (during DialContext): rebinds to 127.0.0.1!
			if call == 1 {
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		if host == "samehost.attacker.invalid" {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}

	cl := newHTTPClientWithLookup("", rebindingLookup)

	// 1. Direct request from non-loopback hostname resolving to 127.0.0.1 must be blocked by DialContext
	req1, _ := http.NewRequest(http.MethodGet, "http://samehost.attacker.invalid:"+targetPort+"/secret", nil)
	if resp, err := cl.Do(req1); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected non-loopback hostname resolving to 127.0.0.1 to be blocked at DialContext")
	}

	// 2. Simulated redirect from public origin (WithOriginURL=https://public.example/dl) to rebinding host:
	// even if CheckRedirect passed on public IP, DialContext catches the 127.0.0.1 rebind before connecting!
	atomic.StoreInt32(&lookupCalls, 0)
	if err := validateRedirectResolvedIPs(
		context.Background(),
		&url.URL{Scheme: "https", Host: "public.example"},
		&url.URL{Scheme: "http", Host: "rebind.attacker.invalid:" + targetPort},
		rebindingLookup,
	); err != nil {
		t.Fatalf("expected first lookup (public IP) to pass pre-check, got %v", err)
	}
	req2, _ := http.NewRequestWithContext(
		WithOriginURL(context.Background(), "https://public.example/dl"),
		http.MethodGet,
		"http://rebind.attacker.invalid:"+targetPort+"/secret",
		nil,
	)
	if resp, err := cl.Do(req2); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected DNS rebinding to 127.0.0.1 on subsequent FinalURL GET to be blocked by DialContext")
	}

	if atomic.LoadInt32(&targetHits) != 0 {
		t.Fatalf("protected loopback server was contacted %d times!", targetHits)
	}
}

func TestHTTPProxyHop0RestrictedLiteralsBlocked(t *testing.T) {
	// R8-02 & R9-01: Under BOTH explicit ProxyURL and system HTTP_PROXY env var, Hop-0 requests
	// to restricted literal addresses (link-local, unspecified, %zone IPv6, IPv4-mapped IPv6)
	// must be rejected before contacting the proxy, and NewRestrictedHTTPClient must also block loopback.
	var proxyHits int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer proxySrv.Close()

	blockedHop0 := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/",
		"http://[fe80::550a:9c7:5fb1:689%2513]:8080/meta",
		"http://[::ffff:169.254.169.254]/meta",
		"http://[::]/",
	}

	// 1. Explicit ProxyURL mode
	explicitClient := NewHTTPClient(proxySrv.URL)
	for _, raw := range blockedHop0 {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		if resp, err := explicitClient.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected explicit-proxy Hop-0 to %q blocked", raw)
		}
	}

	// 2. System HTTP_PROXY env mode (ProxyURL == "")
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	envClient := NewHTTPClient("")
	for _, raw := range blockedHop0 {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		if resp, err := envClient.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected env-proxy Hop-0 to %q blocked", raw)
		}
	}

	// 3. NewRestrictedHTTPClient (used by BT) also blocks loopback targets even under env/explicit proxy,
	// while still routing legitimate public targets via HTTP_PROXY.
	restricted := NewRestrictedHTTPClient("")
	for _, raw := range append(blockedHop0, proxySrv.URL+"/secret", "http://localhost:16888/api/ping", "http://[::1]:16888/api/ping") {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		if resp, err := restricted.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected restricted client to block %q", raw)
		}
	}
	if atomic.LoadInt32(&proxyHits) != 0 {
		t.Fatalf("proxy was unexpectedly contacted %d times for blocked Hop-0 targets", proxyHits)
	}

	pubReq, _ := http.NewRequest(http.MethodGet, "http://public.example.invalid/ok.bin", nil)
	resp, err := restricted.Do(pubReq)
	if err != nil {
		t.Fatalf("expected restricted client to reach public URL via env HTTP_PROXY, got %v", err)
	}
	_ = resp.Body.Close()
	if atomic.LoadInt32(&proxyHits) != 1 {
		t.Fatalf("expected 1 proxy hit for public URL, got %d", proxyHits)
	}
}

func TestHTTPFalseHeadAcceptRangesAndDynamicRangeDropFallback(t *testing.T) {
	// R9-03: 1) Server advertises Accept-Ranges: bytes on HEAD but returns 200 OK on GET ->
	// Probe detects Resumable=false via GET Range check and Download succeeds cleanly.
	payload := make([]byte, 1536*1024) // 1.5 MB (> minSegmentSize*2 to trigger multi-segment if resumable)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	expectedHash := sha256.Sum256(payload)

	lyingHeadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Ignore Range header and always return 200 OK full body
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer lyingHeadSrv.Close()

	eng := New("", "TestUA", nil)
	dir := t.TempDir()
	out1 := filepath.Join(dir, "lying_head.bin")
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r9-03-lying-head", Type: model.TaskTypeHTTP,
		URL: lyingHeadSrv.URL + "/lying_head.bin", Filename: "lying_head.bin",
		SaveDir: dir, FilePath: out1, Connections: 4,
	}, nil, Callbacks{}); err != nil {
		t.Fatalf("download from server with false HEAD Accept-Ranges failed: %v", err)
	}
	got1, err := os.ReadFile(out1)
	if err != nil || sha256.Sum256(got1) != expectedHash {
		t.Fatalf("lying HEAD output mismatch: err=%v len=%d", err, len(got1))
	}

	// 2) Server honors Probe Range bytes=0-15 (206), then drops Range on multi-segment GET (200 OK) ->
	// Fresh download must automatically fall back once to single-stream mode and succeed.
	flakyRangeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.Method == http.MethodHead {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Range") == "bytes=0-15" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-15/%d", len(payload)))
			w.Header().Set("Content-Length", "16")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:16])
			return
		}
		// Subsequent ranged GETs get 200 OK (server dropped Range under load)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer flakyRangeSrv.Close()

	out2 := filepath.Join(dir, "flaky_range.bin")
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r9-03-flaky-range", Type: model.TaskTypeHTTP,
		URL: flakyRangeSrv.URL + "/flaky_range.bin", Filename: "flaky_range.bin",
		SaveDir: dir, FilePath: out2, Connections: 4,
	}, nil, Callbacks{}); err != nil {
		t.Fatalf("fresh download fallback after mid-transfer 200 OK failed: %v", err)
	}
	got2, err := os.ReadFile(out2)
	if err != nil || sha256.Sum256(got2) != expectedHash {
		t.Fatalf("flaky Range fallback output mismatch: err=%v len=%d", err, len(got2))
	}

	// 3) Static server serving #EXTM3U behind generic URL with text/plain + Accept-Ranges: bytes ->
	// Probe must still sniff #EXTM3U and classify as TaskTypeHLS.
	hlsBody := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	staticHLSSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		http.ServeContent(w, r, "stream", time.Now(), bytes.NewReader(hlsBody))
	}))
	defer staticHLSSrv.Close()

	probe, err := eng.Probe(context.Background(), staticHLSSrv.URL+"/stream", nil)
	if err != nil {
		t.Fatalf("probe static HLS failed: %v", err)
	}
	if probe.Type != model.TaskTypeHLS {
		t.Fatalf("expected #EXTM3U behind Accept-Ranges: bytes to be detected as HLS, got %q", probe.Type)
	}

	// 4) R9-04c: 0-byte download with pre-existing file at task.FilePath must NOT overwrite existing file.
	zeroSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "keep.txt", time.Now(), bytes.NewReader(nil))
	}))
	defer zeroSrv.Close()

	existing := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(existing, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	var zeroFinal string
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r9-04c-zero-safe", Type: model.TaskTypeHTTP,
		URL: zeroSrv.URL + "/keep.txt", Filename: "keep.txt",
		SaveDir: dir, FilePath: existing, Connections: 2,
	}, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			if u.FilePath != "" {
				zeroFinal = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("0-byte download with existing file failed: %v", err)
	}
	kept, _ := os.ReadFile(existing)
	if string(kept) != "precious" {
		t.Fatalf("existing file was overwritten by 0-byte download! got %q", string(kept))
	}
	if zeroFinal == "" || filepath.Clean(zeroFinal) == filepath.Clean(existing) {
		t.Fatalf("expected 0-byte download saved to distinct path, got %q", zeroFinal)
	}
}

func TestHTTPR11RedirectLoopContentRangeETagAndDisposition(t *testing.T) {
	eng := New("", "TestUA", nil)
	dir := t.TempDir()

	// 1) R11-03: Infinite 302 redirect loop (>15 hops) must fail rather than saving 302 HTML as completed.
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/loop")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("<html>redirecting</html>"))
	}))
	defer loopSrv.Close()

	if _, err := eng.Probe(context.Background(), loopSrv.URL+"/loop", nil); err == nil {
		t.Fatal("expected Probe to fail on infinite 302 redirect loop")
	}
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r11-03-loop", Type: model.TaskTypeHTTP,
		URL: loopSrv.URL + "/loop", Filename: "loop.bin", SaveDir: dir, Connections: 1,
	}, nil, Callbacks{}); err == nil {
		t.Fatal("expected Download to fail on infinite 302 redirect loop")
	}

	// 2) R11-07: HEAD without Content-Disposition + GET with Content-Disposition must use GET filename,
	// and a server rejecting Range with 501 must fall back to plain GET probe cleanly.
	dispSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="RealInstaller.exe"`)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("A"), 100))
	}))
	defer dispSrv.Close()

	pr, err := eng.Probe(context.Background(), dispSrv.URL+"/download.php?id=99", nil)
	if err != nil {
		t.Fatalf("expected plain-GET fallback probe to succeed on 501 Range rejection: %v", err)
	}
	if pr.Filename != "RealInstaller.exe" {
		t.Fatalf("expected GET Content-Disposition filename RealInstaller.exe, got %q", pr.Filename)
	}
	if pr.Resumable {
		t.Fatal("expected Resumable=false after Range rejection fallback")
	}

	// 3) R11-02: Resumed download must detect remote file modification via If-Range/ETag or Content-Range mismatch.
	v2Data := bytes.Repeat([]byte("NEW-VERSION-"), 2048)
	modSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v2-strong"`)
		if r.Header.Get("If-Range") == `"v1-strong"` {
			// Per RFC 9110, mismatched If-Range returns 200 OK full representation
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(v2Data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(v2Data)
			return
		}
		// Simulate mismatched Content-Range total size on 206
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 1024-2047/%d", len(v2Data)+500))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(v2Data[1024:2048])
	}))
	defer modSrv.Close()

	stalePath := filepath.Join(dir, "stale_resume.bin")
	if err := os.WriteFile(stalePath+".vdlpart", bytes.Repeat([]byte("OLD-"), 256), 0o644); err != nil {
		t.Fatal(err)
	}
	// Case A: If-Range mismatch -> ErrResourceModified
	err = eng.Download(context.Background(), &model.Task{
		ID: "r11-02-ifrange", Type: model.TaskTypeHTTP,
		URL: modSrv.URL + "/stale.bin", FinalURL: modSrv.URL + "/stale.bin",
		Filename: "stale_resume.bin", SaveDir: dir, FilePath: stalePath,
		TotalSize: int64(len(v2Data)), Resumable: true, ETag: `"v1-strong"`, Connections: 1,
		Segments: []model.Segment{{Index: 0, Start: 0, End: int64(len(v2Data)) - 1, Downloaded: 1024}},
	}, nil, Callbacks{})
	if !errors.Is(err, ErrResourceModified) {
		t.Fatalf("expected ErrResourceModified on If-Range mismatch, got %v", err)
	}

	// Case B: Content-Range total mismatch on 206 (even without ETag) -> ErrResourceModified
	err = eng.Download(context.Background(), &model.Task{
		ID: "r11-02-cr-total", Type: model.TaskTypeHTTP,
		URL: modSrv.URL + "/stale.bin", FinalURL: modSrv.URL + "/stale.bin",
		Filename: "stale_resume.bin", SaveDir: dir, FilePath: stalePath,
		TotalSize: int64(len(v2Data)), Resumable: true, Connections: 1,
		Segments: []model.Segment{{Index: 0, Start: 0, End: int64(len(v2Data)) - 1, Downloaded: 1024}},
	}, nil, Callbacks{})
	if !errors.Is(err, ErrResourceModified) {
		t.Fatalf("expected ErrResourceModified on 206 Content-Range total mismatch, got %v", err)
	}
}

func TestHTTPR12ShortPartialChunksProgressResetAndBareDisposition(t *testing.T) {
	eng := New("", "TestUA", nil)
	dir := t.TempDir()

	// 1) R12-01: Bare "Content-Disposition: attachment" on HEAD must NOT block GET Content-Disposition
	// filename resolution, and Download must adopt probe.Filename when CustomFilename is false while
	// preserving user-chosen filenames when CustomFilename is true.
	dispPayload := bytes.Repeat([]byte("R12-DISP-PAYLOAD"), 128)
	dispHash := sha256.Sum256(dispPayload)
	bareHeadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Disposition", "attachment")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(dispPayload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="ActualSetup.exe"`)
		http.ServeContent(w, r, "ActualSetup.exe", time.Now().Add(-time.Hour), bytes.NewReader(dispPayload))
	}))
	defer bareHeadSrv.Close()

	pr, err := eng.Probe(context.Background(), bareHeadSrv.URL+"/download.php?id=1", nil)
	if err != nil {
		t.Fatalf("probe bare HEAD disposition failed: %v", err)
	}
	if pr.Filename != "ActualSetup.exe" {
		t.Fatalf("expected ActualSetup.exe from GET Content-Disposition, got %q", pr.Filename)
	}

	var autoOutPath, autoFilename string
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r12-01-auto", Type: model.TaskTypeHTTP,
		URL: bareHeadSrv.URL + "/download.php?id=1", Filename: "download.php",
		CustomFilename: false, SaveDir: dir, Connections: 1,
	}, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			if u.FilePath != "" {
				autoOutPath = u.FilePath
			}
			if u.Filename != "" {
				autoFilename = u.Filename
			}
		},
	}); err != nil {
		t.Fatalf("auto-named download failed: %v", err)
	}
	if autoFilename != "ActualSetup.exe" || filepath.Base(autoOutPath) != "ActualSetup.exe" {
		t.Fatalf("expected auto-named task to adopt ActualSetup.exe, got filename=%q path=%q", autoFilename, autoOutPath)
	}
	gotAuto, err := os.ReadFile(autoOutPath)
	if err != nil || sha256.Sum256(gotAuto) != dispHash {
		t.Fatalf("auto-named file content mismatch: err=%v", err)
	}

	var customOutPath string
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r12-01-custom", Type: model.TaskTypeHTTP,
		URL: bareHeadSrv.URL + "/download.php?id=1", Filename: "MyCustomName.exe",
		CustomFilename: true, SaveDir: dir, Connections: 1,
	}, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			if u.FilePath != "" {
				customOutPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("custom-named download failed: %v", err)
	}
	if filepath.Base(customOutPath) != "MyCustomName.exe" {
		t.Fatalf("expected custom filename preserved, got %q", customOutPath)
	}

	// 2) R12-02a: CDN capping each 206 partial chunk to 128 KB across a 1.5 MB download (>10 chunks,
	// exceeding maxRetries=5) must complete immediately without backoff or failure.
	shortPayload := make([]byte, 1536*1024)
	if _, err := rand.Read(shortPayload); err != nil {
		t.Fatal(err)
	}
	shortHash := sha256.Sum256(shortPayload)
	var chunkHits int32
	const chunkCap = 128 * 1024

	cappedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(shortPayload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, "missing range", http.StatusBadRequest)
			return
		}
		if end >= int64(len(shortPayload)) {
			end = int64(len(shortPayload)) - 1
		}
		if end-start+1 > chunkCap {
			end = start + chunkCap - 1
		}
		atomic.AddInt32(&chunkHits, 1)
		chunk := shortPayload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(shortPayload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)
	}))
	defer cappedSrv.Close()

	cappedStart := time.Now()
	cappedOut := filepath.Join(dir, "capped_chunks.bin")
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r12-02-capped", Type: model.TaskTypeHTTP,
		URL: cappedSrv.URL + "/capped_chunks.bin", Filename: "capped_chunks.bin",
		CustomFilename: true, SaveDir: dir, FilePath: cappedOut, Connections: 1,
	}, nil, Callbacks{}); err != nil {
		t.Fatalf("server-capped 206 chunks download failed: %v", err)
	}
	if elapsed := time.Since(cappedStart); elapsed > 4*time.Second {
		t.Fatalf("capped 206 chunks took too long (%v), expected zero backoff between valid short chunks", elapsed)
	}
	if hits := atomic.LoadInt32(&chunkHits); hits < 12 {
		t.Fatalf("expected >=12 capped 206 requests, got %d", hits)
	}
	gotCapped, err := os.ReadFile(cappedOut)
	if err != nil || len(gotCapped) != len(shortPayload) || sha256.Sum256(gotCapped) != shortHash {
		t.Fatalf("capped 206 chunks output mismatch: err=%v len=%d", err, len(gotCapped))
	}

	// 3) R12-02b: Flaky server dropping TCP connection mid-stream after 256 KB per request
	// across 7 transfers (6 disconnects > maxRetries=5) must reset consecutiveFails on progress and complete.
	flakyPayload := make([]byte, 1792*1024) // 7 * 256 KB
	if _, err := rand.Read(flakyPayload); err != nil {
		t.Fatal(err)
	}
	flakyHash := sha256.Sum256(flakyPayload)
	var dropCount int32
	const dropAfter = 256 * 1024

	flakyDropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(flakyPayload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, "missing range", http.StatusBadRequest)
			return
		}
		if end >= int64(len(flakyPayload)) {
			end = int64(len(flakyPayload)) - 1
		}
		reqLen := end - start + 1
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(flakyPayload)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", reqLen))
		w.WriteHeader(http.StatusPartialContent)
		if reqLen <= dropAfter {
			_, _ = w.Write(flakyPayload[start : end+1])
			return
		}
		_, _ = w.Write(flakyPayload[start : start+dropAfter])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		atomic.AddInt32(&dropCount, 1)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	}))
	defer flakyDropSrv.Close()

	flakyOut := filepath.Join(dir, "flaky_progress_reset.bin")
	if err := eng.Download(context.Background(), &model.Task{
		ID: "r12-02-flaky", Type: model.TaskTypeHTTP,
		URL: flakyDropSrv.URL + "/flaky_progress_reset.bin", Filename: "flaky_progress_reset.bin",
		CustomFilename: true, SaveDir: dir, FilePath: flakyOut, Connections: 1,
	}, nil, Callbacks{}); err != nil {
		t.Fatalf("flaky forward-progress download failed: %v", err)
	}
	if drops := atomic.LoadInt32(&dropCount); drops < 6 {
		t.Fatalf("expected >=6 mid-stream drops (>maxRetries), got %d", drops)
	}
	gotFlaky, err := os.ReadFile(flakyOut)
	if err != nil || len(gotFlaky) != len(flakyPayload) || sha256.Sum256(gotFlaky) != flakyHash {
		t.Fatalf("flaky forward-progress output mismatch: err=%v len=%d", err, len(gotFlaky))
	}
}

func TestHTTPGlobalNonCanonicalIPv4MultiHopTaintFailClosedAndTarpit(t *testing.T) {
	// 1. Non-canonical inet_aton IPv4 literals & NAT64-embedded restricted IPs must be blocked even under proxy.
	for _, raw := range []string{
		"http://127.1/secret",
		"http://127.0.1:16888/api/status",
		"http://0177.0.0.1/secret",
		"http://0x7f000001/secret",
		"http://2130706433/secret",
		"http://2852039166/latest/meta-data/",
		"http://169.254.43518/latest/meta-data/",
		"http://0/root",
		"http://[64:ff9b::127.0.0.1]/secret",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if err := ValidateHTTPTarget(u, false); err == nil {
			t.Fatalf("expected non-canonical/embedded restricted target %q blocked", raw)
		}
	}

	// 2. Multi-hop redirect bounce (HTTPS victim -> evil -> HTTPS victim) must stay tainted and NOT restore credentials.
	origReq, _ := http.NewRequest(http.MethodGet, "https://victim.example/dl", nil)
	origReq.Header.Set("Cookie", "sid=secret")
	origReq.Header.Set("Authorization", "Bearer topsecret")
	origReq.Header.Set("X-Access-Token", "custom-secret")
	origReq.Header.Set("User-Agent", "TestUA")
	evilHop, _ := http.NewRequest(http.MethodGet, "https://evil.attacker.test/bounce", nil)
	bounceReq, _ := http.NewRequest(http.MethodGet, "https://victim.example/admin", nil)
	bounceReq.Header.Set("X-Access-Token", "custom-secret")
	ApplyRedirectHeaderPolicy(bounceReq, []*http.Request{origReq, evilHop})
	if bounceReq.Header.Get("Cookie") != "" || bounceReq.Header.Get("Authorization") != "" || bounceReq.Header.Get("X-Access-Token") != "" {
		t.Fatalf("tainted multi-hop redirect re-injected/leaked credentials: %+v", bounceReq.Header)
	}
	if bounceReq.Header.Get("User-Agent") != "TestUA" {
		t.Fatalf("expected User-Agent preserved, got %q", bounceReq.Header.Get("User-Agent"))
	}

	// 3. ScopeHeadersForRedirect must strip custom secret headers cross-origin and fail closed on bad URLs.
	scoped := ScopeHeadersForRedirect("https://a.example/x", "https://b.example/y", map[string]string{
		"X-Access-Token": "tok",
		"X-Session-Id":   "sess",
		"User-Agent":     "UA",
	})
	if _, leaked := scoped["X-Access-Token"]; leaked {
		t.Fatalf("custom X-Access-Token leaked cross-origin: %+v", scoped)
	}
	badScoped := ScopeHeadersForRedirect("://bad", "https://b.example/y", map[string]string{
		"Cookie":     "sid=1",
		"User-Agent": "UA",
	})
	if _, leaked := badScoped["Cookie"]; leaked {
		t.Fatalf("ScopeHeadersForRedirect failed open on malformed URL: %+v", badScoped)
	}

	// 4. Invalid explicit ProxyURL must fail closed (never leak direct traffic).
	var directHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&directHits, 1)
		_, _ = w.Write([]byte("leaked"))
	}))
	defer srv.Close()
	badProxyClient := NewHTTPClient("socks4://127.0.0.1:1080")
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/test", nil)
	if resp, err := badProxyClient.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected invalid explicit proxy to fail closed, but request succeeded directly")
	}
	if atomic.LoadInt32(&directHits) != 0 {
		t.Fatalf("invalid explicit proxy leaked %d direct requests!", directHits)
	}

	// 5. Hostile 1-byte 206 tarpit must fail after maxTinyChunks instead of looping indefinitely.
	tarpitPayload := bytes.Repeat([]byte("T"), 100*1024)
	tarpitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(tarpitPayload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		var start, end int64
		_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
		if r.Header.Get("Range") == "bytes=0-15" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-15/%d", len(tarpitPayload)))
			w.Header().Set("Content-Length", "16")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(tarpitPayload[:16])
			return
		}
		// Always return only 1 byte per 206 chunk!
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start, len(tarpitPayload)))
		w.Header().Set("Content-Length", "1")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(tarpitPayload[start : start+1])
	}))
	defer tarpitSrv.Close()

	eng := New("", "TestUA", nil)
	if err := eng.Download(context.Background(), &model.Task{
		ID: "global-tarpit", Type: model.TaskTypeHTTP,
		URL: tarpitSrv.URL + "/tarpit.bin", Filename: "tarpit.bin",
		CustomFilename: true, SaveDir: t.TempDir(), Connections: 1,
	}, nil, Callbacks{}); err == nil {
		t.Fatal("expected 1-byte 206 tarpit server to fail cleanly")
	}

	// 6. Truncated .vdlpart must fail validateResumableSegments rather than resuming with zero-filled holes.
	if validateResumableSegments([]model.Segment{{Index: 0, Start: 0, End: 4095, Downloaded: 2048}}, 4096, 512) {
		t.Fatal("expected truncated .vdlpart (512 < 2048) to fail segment validation")
	}
}

func TestRound13IPv6ZoneExplicitProxySegmentsAndTruncate(t *testing.T) {
	// R13-10: Scoped IPv6 unspecified / loopback / link-local literals must be blocked everywhere.
	for _, raw := range []string{
		"http://[::%25lo0]/secret",
		"http://[::1%25lo0]:16888/api/status",
		"http://[fe80::1%2513]/meta",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if err := ValidateHTTPTarget(u, false); err == nil {
			t.Fatalf("expected scoped IPv6 target %q blocked", raw)
		}
	}
	if err := ValidateDialTarget("[::%lo0]:80", false); err == nil {
		t.Fatal("expected ValidateDialTarget to reject [::%lo0]:80")
	}
	if !IsLoopbackHost("[::1]") {
		t.Fatal("expected IsLoopbackHost([::1]) = true")
	}

	// R13-10: Explicit proxy dialContext must fail closed if dialed to any address other than proxyAddr.
	_, explicitDial := NewRestrictedProxyAndDialer("http://127.0.0.1:7890")
	if conn, err := explicitDial(context.Background(), "tcp", "93.184.216.34:80"); err == nil {
		_ = conn.Close()
		t.Fatal("expected explicit proxy dialer to fail closed on direct non-proxy target")
	}

	// R13-08: validateResumableSegments must enforce exact contiguous non-overlapping [0..totalSize-1] coverage.
	if validateResumableSegments([]model.Segment{
		{Index: 0, Start: 0, End: 511, Downloaded: 512, Done: true},
		{Index: 1, Start: 256, End: 1023, Downloaded: 100},
	}, 1024, 1024) {
		t.Fatal("expected overlapping segments to fail validation")
	}
	if validateResumableSegments([]model.Segment{
		{Index: 0, Start: 0, End: 511, Downloaded: 512, Done: true},
		{Index: 1, Start: 600, End: 1023, Downloaded: 100},
	}, 1024, 1024) {
		t.Fatal("expected gapped segments to fail validation")
	}
	if validateResumableSegments([]model.Segment{
		{Index: 0, Start: 0, End: 0, Downloaded: 0},
	}, 0, 0) {
		t.Fatal("expected totalSize <= 0 to fail validation")
	}
	if !validateResumableSegments([]model.Segment{
		{Index: 1, Start: 512, End: 1023, Downloaded: 128},
		{Index: 0, Start: 0, End: 511, Downloaded: 512, Done: true},
	}, 1024, 1024) {
		t.Fatal("expected valid unsorted contiguous segments to pass validation")
	}

	// R13-08: Single-stream 200 OK fallback into an existing larger .vdlpart must truncate stale tail bytes.
	shortBody := []byte("FRESH-SHORT-BODY")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(shortBody)
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	outPath := filepath.Join(tmpDir, "trunc.bin")
	// Pre-seed an oversized stale .vdlpart that simulates an earlier larger download
	if err := os.WriteFile(outPath+".vdlpart", bytes.Repeat([]byte("X"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	eng := New("", "TestUA", nil)
	task := &model.Task{
		ID:             "r13-trunc",
		Type:           model.TaskTypeHTTP,
		URL:            srv.URL + "/trunc.bin",
		Filename:       "trunc.bin",
		CustomFilename: true,
		SaveDir:        tmpDir,
		FilePath:       outPath,
		Connections:    4,
	}
	if err := eng.Download(context.Background(), task, nil, Callbacks{}); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, shortBody) {
		t.Fatalf("expected truncated exact body %q (%d bytes), got %d bytes", string(shortBody), len(shortBody), len(got))
	}

	// Self-Audit Defect 2: Legitimate domains starting with 08/09/0x must NOT be misclassified as malformed IPv4.
	for _, allowed := range []string{
		"https://08.cdn.example.com/file.mp4",
		"https://09.example.com/archive.zip",
		"https://01.08.example.com/video.m3u8",
		"https://0x.org/file.zip",
		"https://0xcdn.example.com/file.zip",
	} {
		u, err := url.Parse(allowed)
		if err != nil {
			t.Fatalf("parse %q: %v", allowed, err)
		}
		if err := ValidateHTTPTarget(u, false); err != nil {
			t.Fatalf("expected legitimate domain %q allowed, got error: %v", allowed, err)
		}
	}
	for _, malformed := range []string{"http://127.0.0.0x/a", "http://08.0.0.1/a"} {
		u, _ := url.Parse(malformed)
		if err := ValidateHTTPTarget(u, false); err == nil {
			t.Fatalf("expected malformed numeric IPv4 target %q blocked", malformed)
		}
	}

	// Self-Audit Defect 4: Re-probe resume must discard partial .vdlpart when Last-Modified changes (without ETag)
	// on a same-size file replacement instead of splicing v2 tail onto v1 head.
	v1Payload := bytes.Repeat([]byte("A"), 2048)
	v2Payload := bytes.Repeat([]byte("B"), 2048)
	t1 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	lmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "same_size.bin", t2, bytes.NewReader(v2Payload))
	}))
	defer lmSrv.Close()

	lmDir := t.TempDir()
	lmOut := filepath.Join(lmDir, "same_size.bin")
	// Pre-populate .vdlpart with version 1's first 1024 bytes
	partial := make([]byte, len(v1Payload))
	copy(partial[:1024], v1Payload[:1024])
	if err := os.WriteFile(lmOut+".vdlpart", partial, 0o644); err != nil {
		t.Fatal(err)
	}
	lmTask := &model.Task{
		ID:             "r13-lm-change",
		Type:           model.TaskTypeHTTP,
		URL:            lmSrv.URL + "/same_size.bin",
		FinalURL:       "", // triggers re-probe (same as RetryTask/ResumeTask after error)
		Filename:       "same_size.bin",
		CustomFilename: true,
		SaveDir:        lmDir,
		FilePath:       lmOut,
		TotalSize:      int64(len(v1Payload)),
		Resumable:      true,
		LastModified:   t1.Format(http.TimeFormat),
		Connections:    2,
		Segments: []model.Segment{
			{Index: 0, Start: 0, End: 1023, Downloaded: 1024, Done: true},
			{Index: 1, Start: 1024, End: 2047, Downloaded: 0, Done: false},
		},
	}
	if err := eng.Download(context.Background(), lmTask, nil, Callbacks{}); err != nil {
		t.Fatalf("Last-Modified re-probe download failed: %v", err)
	}
	gotLM, err := os.ReadFile(lmOut)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotLM, v2Payload) {
		t.Fatalf("Last-Modified change spliced v1 and v2 bytes! head=%q tail=%q", string(gotLM[:8]), string(gotLM[1024:1032]))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestRound14BounceRedirectTaintAndExpandedRestrictedIPs(t *testing.T) {
	// R14-09: Verify CheckRestrictedIP blocks 0.0.0.0/8, all multicast, 255.255.255.255, and SIIT/6to4/RFC8215 embedded IPv4s.
	for _, rawIP := range []string{
		"0.0.0.1",
		"0.255.255.255",
		"239.255.255.250",
		"255.255.255.255",
		"ff01::1",
		"::ffff:0:127.0.0.1",
		"64:ff9b:1::7f00:1",
		"2002:7f00:0001::1",
		"2002:a9fe:a9fe::1",
	} {
		addr := netip.MustParseAddr(rawIP)
		if err := CheckRestrictedIP(addr, false); err == nil {
			t.Fatalf("expected restricted IP %q blocked by CheckRestrictedIP", rawIP)
		}
	}

	// R14-06 & R14-22: Multi-hop cross-origin bounce (Victim -> Evil -> Victim) must taint the redirect chain
	// so neither Probe fallback GET nor Download Range GETs re-inject Cookie/Authorization/X-Api-Key back to Victim,
	// and cross-origin auto-Referer must be trimmed to origin-only.
	payload := bytes.Repeat([]byte("SAFE-EXPORT-DATA"), 128)
	var leakedCreds atomic.Int32
	var evilGotReferer atomic.Value

	eng := New("", "TestUA", nil)
	eng.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch r.URL.Host {
		case "93.184.216.34":
			switch r.URL.Path {
			case "/start":
				http.Redirect(rec, r, "https://1.1.1.1/bounce", http.StatusFound)
			case "/target.bin":
				if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
					leakedCreds.Add(1)
				}
				if r.Method == http.MethodHead {
					rec.WriteHeader(http.StatusMethodNotAllowed)
				} else {
					http.ServeContent(rec, r, "target.bin", time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), bytes.NewReader(payload))
				}
			default:
				http.NotFound(rec, r)
			}
		case "1.1.1.1":
			evilGotReferer.Store(r.Header.Get("Referer"))
			http.Redirect(rec, r, "https://93.184.216.34/target.bin", http.StatusFound)
		default:
			http.NotFound(rec, r)
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	})

	hdrs := map[string]string{
		"Cookie":        "sid=topsecret",
		"Authorization": "Bearer secret-jwt",
		"X-Api-Key":     "key-999",
	}
	startURL := "https://93.184.216.34/start?presigned=secret_query_token"
	pr, err := eng.Probe(context.Background(), startURL, hdrs)
	if err != nil {
		t.Fatalf("bounce Probe failed: %v", err)
	}
	if !pr.RedirectTainted {
		t.Fatal("expected ProbeResult.RedirectTainted = true after Victim -> Evil -> Victim bounce")
	}
	if gotRef, _ := evilGotReferer.Load().(string); gotRef != "" && strings.Contains(gotRef, "secret_query_token") {
		t.Fatalf("expected cross-origin auto-Referer stripped to origin-only without query token, got %q", gotRef)
	}

	dlDir := t.TempDir()
	dlTask := &model.Task{
		ID:              "r14-bounce-taint",
		Type:            model.TaskTypeHTTP,
		URL:             startURL,
		FinalURL:        pr.FinalURL,
		RedirectTainted: pr.RedirectTainted,
		Filename:        "target.bin",
		CustomFilename:  true,
		SaveDir:         dlDir,
		TotalSize:       pr.TotalSize,
		Resumable:       pr.Resumable,
		Connections:     2,
		Headers:         hdrs,
	}
	if err := eng.Download(context.Background(), dlTask, nil, Callbacks{}); err != nil {
		t.Fatalf("bounce Download failed: %v", err)
	}
	if leaked := leakedCreds.Load(); leaked != 0 {
		t.Fatalf("expected 0 credential leaks on Victim -> Evil -> Victim bounce target, got %d", leaked)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dlDir, "target.bin"))
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded payload mismatch: len=%d err=%v", len(gotBytes), err)
	}

	// Self-Audit Defect 2B: Subdomain -> parent domain 1-hop (Level 1) keeps Cookie, while HTTPS->HTTP->HTTPS downgrade (Level 3) strips Referer.
	subScoped := ScopeHeadersForRedirectLevel("https://sub.example.com/dl", "https://example.com/file.zip", RedirectTaintOrigin, map[string]string{
		"Cookie":        "domain_sid=keepme",
		"Authorization": "Bearer stripme",
		"Referer":       "https://sub.example.com/page",
	})
	if subScoped["Cookie"] != "domain_sid=keepme" || subScoped["Authorization"] != "" || subScoped["Referer"] == "" {
		t.Fatalf("expected Level-1 subdomain->parent to keep Cookie & Referer and strip Authorization, got %+v", subScoped)
	}
	downScoped := ScopeHeadersForRedirectLevel("https://victim.example/dl", "https://victim.example/final", RedirectTaintDowngrade, map[string]string{
		"Cookie":  "sid=strip",
		"Referer": "https://victim.example/private?tok=1",
	})
	if downScoped["Cookie"] != "" || downScoped["Referer"] != "" {
		t.Fatalf("expected Level-3 downgrade bounce to strip both Cookie and Referer, got %+v", downScoped)
	}

	// Self-Audit Defect 2A: Authenticated gateway -> 302 -> GET-only presigned S3 (403 on HEAD, 200/206 on GET)
	// must NOT strip Hop-0 Cookie on Step-2 GET when HEAD returned 403.
	s3Eng := New("", "TestUA", nil)
	s3Eng.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch r.URL.Host {
		case "93.184.216.34":
			if r.Header.Get("Cookie") != "gw_auth=valid" {
				rec.WriteHeader(http.StatusUnauthorized)
			} else {
				http.Redirect(rec, r, "https://1.1.1.1/presigned.bin", http.StatusFound)
			}
		case "1.1.1.1":
			if r.Header.Get("Cookie") != "" {
				leakedCreds.Add(1)
			}
			if r.Method == http.MethodHead {
				rec.WriteHeader(http.StatusForbidden) // GET-only presigned URL rejects HEAD with 403
			} else {
				http.ServeContent(rec, r, "presigned.bin", time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), bytes.NewReader(payload))
			}
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	})
	s3Probe, err := s3Eng.Probe(context.Background(), "https://93.184.216.34/download", map[string]string{"Cookie": "gw_auth=valid"})
	if err != nil || s3Probe.TotalSize != int64(len(payload)) || leakedCreds.Load() != 0 {
		t.Fatalf("authenticated gateway -> GET-only S3 Probe failed: pr=%+v err=%v leaked=%d", s3Probe, err, leakedCreds.Load())
	}
}

func TestRound15HTTPValidatorClearOnReprobeAndTruncateCleanup(t *testing.T) {
	// R15-06 (a): Re-probing a mirror that no longer sends ETag/Last-Modified must clear stale
	// validators instead of retaining old ETag and sending a broken If-Range on resume.
	payload := bytes.Repeat([]byte("MIRROR-PAYLOAD-"), 64)
	var sawIfRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/no-validators.bin" {
			if ir := r.Header.Get("If-Range"); ir != "" {
				sawIfRange = ir
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Header.Get("Range") == "bytes=0-15" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-15/%d", len(payload)))
				w.Header().Set("Content-Length", "16")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[:16])
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		// R15-06 (b): Advertise an impossibly huge Content-Length so partFile.Truncate(totalSize) fails.
		if r.URL.Path == "/huge.bin" {
			hugeSize := int64(1) << 62
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", hugeSize))
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-15/%d", hugeSize))
			w.Header().Set("Content-Length", "16")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(bytes.Repeat([]byte("X"), 16))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	eng := New("", "TestUA", nil)
	dir1 := t.TempDir()
	var lastUpdate ProgressUpdate
	if err := eng.Download(context.Background(), &model.Task{
		ID:           "r15-clear-validators",
		Type:         model.TaskTypeHTTP,
		URL:          srv.URL + "/no-validators.bin",
		FinalURL:     "", // triggers re-probe
		Filename:     "no-validators.bin",
		SaveDir:      dir1,
		TotalSize:    -1,
		ETag:         `"stale-etag-from-old-mirror"`,
		LastModified: "Mon, 01 Jan 2024 00:00:00 GMT",
		Connections:  1,
	}, nil, Callbacks{
		OnPersist: func(u ProgressUpdate) {
			lastUpdate = u
		},
	}); err != nil {
		t.Fatalf("download after re-probe without validators failed: %v", err)
	}
	if !lastUpdate.ValidatorsResolved || lastUpdate.ETag != "" || lastUpdate.LastModified != "" {
		t.Fatalf("expected stale ETag/Last-Modified cleared on re-probe, got %+v", lastUpdate)
	}
	if sawIfRange != "" {
		t.Fatalf("expected no stale If-Range sent, got %q", sawIfRange)
	}

	// R15-06 (b): When preallocation Truncate fails on a freshly claimed .vdlpart, no orphan .vdlpart may remain.
	dir2 := t.TempDir()
	err := eng.Download(context.Background(), &model.Task{
		ID:          "r15-huge-truncate-fail",
		Type:        model.TaskTypeHTTP,
		URL:         srv.URL + "/huge.bin",
		Filename:    "huge.bin",
		SaveDir:     dir2,
		TotalSize:   -1,
		Connections: 2,
	}, nil, Callbacks{})
	if err == nil {
		t.Fatal("expected huge 4 EiB Truncate allocation to fail")
	}
	entries, derr := os.ReadDir(dir2)
	if derr != nil {
		t.Fatal(derr)
	}
	if len(entries) != 0 {
		t.Fatalf("expected orphan .vdlpart cleaned up on Truncate failure, found %d entries", len(entries))
	}
}

func TestRound16StrictEXTM3UMagicSnippetAndAttachmentGuard(t *testing.T) {
	// R16-01: #EXTM3U magic sniffing must require a standalone header line and respect explicit non-playlist attachments.
	for _, valid := range []string{
		"#EXTM3U\n#EXT-X-VERSION:3",
		"\xef\xbb\xbf#EXTM3U\r\n#EXTINF:4.0,",
		"  #EXTM3U  \n#EXTINF:4.0,",
	} {
		if !isEXTM3UMagicSnippet([]byte(valid)) {
			t.Fatalf("expected valid #EXTM3U snippet %q to match", valid)
		}
	}
	for _, invalid := range []string{
		"#EXTM3U_HEADER=1\nfoo=bar",
		"#EXTM3U is the header for playlists\n",
		"#EXTM3U",
		"<html>#EXTM3U\n</html>",
	} {
		if isEXTM3UMagicSnippet([]byte(invalid)) {
			t.Fatalf("expected non-standalone snippet %q NOT to match #EXTM3U magic", invalid)
		}
	}

	if !isNonPlaylistDisposition(true, "notes.txt") || !isNonPlaylistDisposition(true, "script.sh") {
		t.Fatal("expected explicit non-playlist Content-Disposition attachments to skip magic HLS hijacking")
	}
	if isNonPlaylistDisposition(true, "stream.m3u8") || isNonPlaylistDisposition(true, "get.php") || isNonPlaylistDisposition(false, "notes.txt") {
		t.Fatal("expected .m3u8, dynamic scripts, and non-disposition filenames not to be blocked by disposition guard")
	}

	// Verify HTTP Probe keeps Type=http for prose starting with "#EXTM3U..." and explicit .txt attachments.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prose":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("#EXTM3U_DOCS: how m3u8 works\nline 2\n"))
		case "/attach":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Disposition", `attachment; filename="guide.txt"`)
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\nseg0.ts\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", nil)
	for _, path := range []string{"/prose", "/attach"} {
		pr, err := eng.Probe(context.Background(), srv.URL+path, nil)
		if err != nil {
			t.Fatalf("Probe %s failed: %v", path, err)
		}
		if pr.Type != model.TaskTypeHTTP {
			t.Fatalf("expected %s to remain TaskTypeHTTP, got %s", path, pr.Type)
		}
	}
}

func TestRound17CanceledAfterProbeNoDiskLeakAndLargeExtM3U(t *testing.T) {
	eng := New("", "TestUA", nil)

	// R17-03: Pre-canceled context (matching cancel arriving right as Probe finishes) must NOT
	// create orphan .vdlpart files or finalize 0-byte downloads on disk.
	zeroDir := t.TempDir()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := eng.Download(canceledCtx, &model.Task{
		ID:          "r17-zero-canceled",
		Type:        model.TaskTypeHTTP,
		URL:         "http://127.0.0.1:1/empty.txt",
		FinalURL:    "http://127.0.0.1:1/empty.txt",
		Filename:    "empty.txt",
		SaveDir:     zeroDir,
		TotalSize:   0,
		Connections: 1,
	}, nil, Callbacks{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for canceled 0-byte download, got %v", err)
	}
	if entries, rerr := os.ReadDir(zeroDir); rerr != nil || len(entries) != 0 {
		t.Fatalf("expected no disk files created for canceled 0-byte download, got err=%v entries=%d", rerr, len(entries))
	}

	partDir := t.TempDir()
	err = eng.Download(canceledCtx, &model.Task{
		ID:          "r17-part-canceled",
		Type:        model.TaskTypeHTTP,
		URL:         "http://127.0.0.1:1/data.bin",
		FinalURL:    "http://127.0.0.1:1/data.bin",
		Filename:    "data.bin",
		SaveDir:     partDir,
		TotalSize:   4096,
		Resumable:   true,
		Connections: 2,
	}, nil, Callbacks{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for canceled non-empty download, got %v", err)
	}
	if entries, rerr := os.ReadDir(partDir); rerr != nil || len(entries) != 0 {
		t.Fatalf("expected no orphan .vdlpart created for canceled download, got err=%v entries=%d", rerr, len(entries))
	}

	// R17-06: Resources larger than maxHLSMagicSniffBytes (16 MiB) must NOT be magic-sniffed as HLS
	// even if their leading bytes start with "#EXTM3U\n".
	const bigSize = 20 * 1024 * 1024
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", bigSize))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-15/%d", bigSize))
		w.Header().Set("Content-Length", "16")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("#EXTM3U\n12345678"))
	}))
	defer bigSrv.Close()

	pr, err := eng.Probe(context.Background(), bigSrv.URL+"/bigdump", nil)
	if err != nil {
		t.Fatalf("Probe on 20 MiB #EXTM3U file failed: %v", err)
	}
	if pr.Type != model.TaskTypeHTTP {
		t.Fatalf("expected 20 MiB resource to remain TaskTypeHTTP, got %s", pr.Type)
	}
	if pr.TotalSize != bigSize {
		t.Fatalf("expected TotalSize=%d, got %d", bigSize, pr.TotalSize)
	}
}
