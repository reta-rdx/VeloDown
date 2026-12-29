package hlsengine

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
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

	httpengine "velodown/internal/engine/http"
	"velodown/internal/model"
)

func encryptAES128CBC(plain, key, iv []byte) []byte {
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(key)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return out
}

func TestHLSMasterEncryptedDownloadAndConcat(t *testing.T) {
	key := []byte("0123456789abcdef")
	segPayloads := [][]byte{
		bytes.Repeat([]byte("SEGMENT-ZERO-DATA-"), 200),
		bytes.Repeat([]byte("SEGMENT-ONE-DATA--"), 250),
		bytes.Repeat([]byte("SEGMENT-TWO-DATA--"), 180),
	}
	var expected bytes.Buffer
	for _, p := range segPayloads {
		expected.Write(p)
	}
	expectedHash := sha256.Sum256(expected.Bytes())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=3200000,RESOLUTION=1920x1080\nhigh.m3u8\n"))
		case "/high.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-KEY:METHOD=AES-128,URI=\"/enc.key\"\n#EXTINF:4.0,\n/seg0.ts\n#EXTINF:4.0,\n/seg1.ts\n#EXTINF:4.0,\n/seg2.ts\n#EXT-X-ENDLIST\n"))
		case "/enc.key":
			_, _ = w.Write(key)
		case "/seg0.ts", "/seg1.ts", "/seg2.ts":
			var idx int
			_, _ = fmt.Sscanf(r.URL.Path, "/seg%d.ts", &idx)
			iv := make([]byte, 16)
			binary.BigEndian.PutUint64(iv[8:], uint64(10+idx))
			_, _ = w.Write(encryptAES128CBC(segPayloads[idx], key, iv))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Disable ffmpeg in unit test so we verify pure decrypted byte-exact output
	eng := New("", "VeloDownTest/1.0", "", nil)
	tmpDir := t.TempDir()

	task := &model.Task{
		ID:       "hls1",
		Type:     model.TaskTypeHLS,
		URL:      srv.URL + "/master.m3u8",
		Filename: "movie.mp4",
		SaveDir:  tmpDir,
	}

	var finalPath string
	var sawEncrypted bool
	err := eng.Download(context.Background(), task, nil, 4, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				finalPath = u.FilePath
			}
			if u.Encrypted {
				sawEncrypted = true
			}
		},
	})
	if err != nil {
		t.Fatalf("HLS download failed: %v", err)
	}
	if !sawEncrypted {
		t.Fatal("expected Encrypted=true")
	}
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatalf("read merged hls file: %v", err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("HLS decrypted output SHA-256 mismatch! got %d bytes want %d", len(got), expected.Len())
	}
	if runtime.GOOS == "windows" {
		if ads, err := os.ReadFile(finalPath + ":Zone.Identifier"); err == nil {
			if !strings.Contains(string(ads), "ZoneId=3") {
				t.Fatalf("expected ZoneId=3 in HLS MoTW ADS, got %q", string(ads))
			}
		}
	}
}

func TestHLSSubURLSSRFAndHeaderScoping(t *testing.T) {
	origin, _ := url.Parse("https://video.example.com/stream/master.m3u8")

	blockedURLs := []string{
		"http://127.0.0.1:16888/api/status",
		"http://localhost:8080/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/key",
		"file:///C:/Windows/win.ini",
	}
	for _, raw := range blockedURLs {
		if _, err := validateSubURL(context.Background(), origin, raw, ""); err == nil {
			t.Fatalf("expected SSRF/scheme block for %q, got nil", raw)
		}
	}

	// Cross-origin CDN must NOT receive Cookie or Authorization
	cdn, _ := url.Parse("https://cdn.otherdomain.net/seg1.ts")
	scoped := httpengine.ScopeHeadersForSubRequest(origin, cdn, map[string]string{
		"Cookie":        "session=secret",
		"Authorization": "Bearer tok",
		"User-Agent":    "TestUA",
		"Referer":       "https://video.example.com/watch",
	})
	if _, ok := scoped["Cookie"]; ok {
		t.Fatalf("Cookie leaked to cross-origin CDN: %+v", scoped)
	}
	if _, ok := scoped["Authorization"]; ok {
		t.Fatalf("Authorization leaked to cross-origin CDN: %+v", scoped)
	}
	if scoped["User-Agent"] != "TestUA" || scoped["Referer"] != "https://video.example.com/watch" {
		t.Fatalf("expected User-Agent and Referer retained for HTTPS CDN, got %+v", scoped)
	}

	// HTTPS -> HTTP downgrade must also drop Referer
	plainHTTP, _ := url.Parse("http://cdn.otherdomain.net/seg1.ts")
	downgraded := httpengine.ScopeHeadersForSubRequest(origin, plainHTTP, map[string]string{
		"Cookie":     "session=secret",
		"User-Agent": "TestUA",
		"Referer":    "https://video.example.com/private",
	})
	if _, ok := downgraded["Referer"]; ok {
		t.Fatalf("expected Referer stripped on HTTPS->HTTP downgrade, got %+v", downgraded)
	}
}

func TestHLSByteRangeSupportAndAmplificationGuard(t *testing.T) {
	part0 := bytes.Repeat([]byte("A"), 512)
	part1 := bytes.Repeat([]byte("B"), 768)
	fullMedia := append(append([]byte(nil), part0...), part1...)
	expectedHash := sha256.Sum256(fullMedia)

	var rangeCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/br.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:4\n#EXTINF:2.0,\n#EXT-X-BYTERANGE:512@0\nmedia.ts\n#EXTINF:2.0,\n#EXT-X-BYTERANGE:768\nmedia.ts\n#EXT-X-ENDLIST\n"))
		case "/media.ts":
			if r.Header.Get("Range") != "" {
				atomic.AddInt32(&rangeCount, 1)
			}
			http.ServeContent(w, r, "media.ts", time.Now(), bytes.NewReader(fullMedia))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", "", nil)
	task := &model.Task{
		ID:       "hls-br-1",
		Type:     model.TaskTypeHLS,
		URL:      srv.URL + "/br.m3u8",
		Filename: "br.mp4",
		SaveDir:  t.TempDir(),
	}
	var finalPath string
	if err := eng.Download(context.Background(), task, nil, 2, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				finalPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("HLS byte-range download failed: %v", err)
	}
	if gotRange := atomic.LoadInt32(&rangeCount); gotRange != 2 {
		t.Fatalf("expected 2 Range requests for byte-range playlist, got %d", gotRange)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("byte-range output mismatch: got %d bytes want %d", len(got), len(fullMedia))
	}

	// Verify server ignoring Range header on BYTERANGE fails instead of downloading full file N times
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/br.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\n#EXT-X-BYTERANGE:512@512\nmedia.ts\n#EXT-X-ENDLIST\n"))
		case "/media.ts":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fullMedia)
		}
	}))
	defer badSrv.Close()

	badTask := &model.Task{
		ID:       "hls-br-bad",
		Type:     model.TaskTypeHLS,
		URL:      badSrv.URL + "/br.m3u8",
		Filename: "bad.mp4",
		SaveDir:  t.TempDir(),
	}
	if err := eng.Download(context.Background(), badTask, nil, 1, Callbacks{}); err == nil {
		t.Fatal("expected error when server ignores Range for EXT-X-BYTERANGE")
	}
}

func TestHLSStrictPKCS7Padding(t *testing.T) {
	key := []byte("0123456789abcdef")
	wrongKey := []byte("fedcba9876543210")
	iv := make([]byte, 16)
	cipherBytes := encryptAES128CBC([]byte("hello valid hls segment data"), key, iv)

	if _, err := decryptAES128CBC(cipherBytes, wrongKey, iv); err == nil {
		t.Fatal("expected decryptAES128CBC to fail on wrong key / invalid PKCS#7 padding")
	}
}

func TestHLSConcurrentUpdateConfigNoRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/seg0.ts":
			_, _ = w.Write([]byte("hls-data"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "UA-0", "", nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 30; i++ {
			eng.UpdateConfig("", fmt.Sprintf("UA-%d", i), "")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_, _ = eng.Probe(context.Background(), srv.URL+"/live.m3u8", nil)
		}
	}()
	wg.Wait()
}

func TestHLSRedirectSSRFAndCredentialIsolation(t *testing.T) {
	// AUD-02 & AUD-03: A playlist redirecting to a different origin/port (loopback SSRF hop)
	// must be blocked by CheckRedirect & DialContext, never leaking credentials or hitting the second port.
	var secondHit int32
	var leakedCookie string
	var mu sync.Mutex
	secondSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&secondHit, 1)
		mu.Lock()
		leakedCookie = r.Header.Get("Cookie")
		mu.Unlock()
		_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer secondSrv.Close()

	firstSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, secondSrv.URL+"/evil.m3u8", http.StatusFound)
	}))
	defer firstSrv.Close()

	eng := New("", "TestUA", "", nil)
	task := &model.Task{
		ID:       "hls-ssrf-redir",
		Type:     model.TaskTypeHLS,
		URL:      firstSrv.URL + "/start.m3u8",
		Filename: "out.mp4",
		SaveDir:  t.TempDir(),
		Headers: map[string]string{
			"Cookie":        "session=topsecret",
			"Authorization": "Bearer secret",
		},
	}
	if err := eng.Download(context.Background(), task, nil, 2, Callbacks{}); err == nil {
		t.Fatal("expected HLS download redirecting to another loopback port to be blocked")
	}
	if atomic.LoadInt32(&secondHit) != 0 {
		t.Fatalf("redirect SSRF target was contacted (%d hits, cookie=%q)", secondHit, leakedCookie)
	}
}

func TestHLSUnsupportedEncryptionShortIVAndCancelConcat(t *testing.T) {
	// AUD-10: Unsupported SAMPLE-AES encryption must fail explicitly
	if _, err := parseM3U8("#EXTM3U\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"/k\"\n#EXTINF:4.0,\nseg0.ts\n", "https://example.com/p.m3u8"); err == nil {
		t.Fatal("expected parseM3U8 to reject unsupported SAMPLE-AES method")
	}

	// AUD-10: Short hex IV (0x1) must be left-padded to 16 bytes rather than dropped
	pl, err := parseM3U8("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"/k\",IV=0x1\n#EXTINF:4.0,\nseg0.ts\n", "https://example.com/p.m3u8")
	if err != nil {
		t.Fatalf("short IV parse failed: %v", err)
	}
	if len(pl.Segments) != 1 || pl.Segments[0].Key == nil || len(pl.Segments[0].Key.IV) != 16 || pl.Segments[0].Key.IV[15] != 1 {
		t.Fatalf("unexpected short IV bytes: %+v", pl.Segments)
	}

	// AUD-10: concatSegments must respect cancellation and leave no final output file
	tmpDir := t.TempDir()
	_ = os.WriteFile(tmpDir+"/seg_000000.ts", []byte("chunk"), 0o644)
	outPath := tmpDir + "/final.ts"
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := concatSegments(canceledCtx, tmpDir, "", 1, outPath); err == nil {
		t.Fatal("expected concatSegments to fail when context is canceled")
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatalf("expected no final output file after canceled concat, stat err=%v", err)
	}
}

func TestHLSSystemLocalProxyAllowedWhileSSRFBlocked(t *testing.T) {
	// R3-03: When HTTP_PROXY points to a local proxy (e.g. 127.0.0.1:<port>) and built-in proxyURL is empty,
	// HLS requests to public domains must succeed via the local proxy, while playlist SSRF targets remain blocked.
	segPayload := []byte("PROXIED-HLS-SEGMENT-DATA-OK")
	expectedHash := sha256.Sum256(segPayload)

	var proxyHits int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		switch r.URL.Path {
		case "/live.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\nhttp://cdn.public-video.invalid/seg0.ts\n#EXT-X-ENDLIST\n"))
		case "/seg0.ts":
			_, _ = w.Write(segPayload)
		case "/ssrf.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\nhttp://127.0.0.1:16888/api/status\n#EXT-X-ENDLIST\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	eng := New("", "TestUA", "", nil)
	var finalPath string
	err := eng.Download(context.Background(), &model.Task{
		ID:       "hls-sysproxy-ok",
		Type:     model.TaskTypeHLS,
		URL:      "http://origin.public-video.invalid/live.m3u8",
		Filename: "proxied.mp4",
		SaveDir:  t.TempDir(),
	}, nil, 2, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				finalPath = u.FilePath
			}
		},
	})
	if err != nil {
		t.Fatalf("HLS download via system local HTTP_PROXY failed: %v", err)
	}
	if atomic.LoadInt32(&proxyHits) < 2 {
		t.Fatalf("expected requests routed through local proxy, got %d hits", proxyHits)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil || sha256.Sum256(got) != expectedHash {
		t.Fatalf("proxied HLS output mismatch: err=%v got=%q", err, string(got))
	}

	// SSRF target embedded inside a proxied playlist must STILL be blocked!
	if err := eng.Download(context.Background(), &model.Task{
		ID:       "hls-sysproxy-ssrf",
		Type:     model.TaskTypeHLS,
		URL:      "http://origin.public-video.invalid/ssrf.m3u8",
		Filename: "ssrf.mp4",
		SaveDir:  t.TempDir(),
	}, nil, 1, Callbacks{}); err == nil {
		t.Fatal("expected loopback SSRF segment inside proxied playlist to remain blocked")
	}

	// R3-03: ValidateRedirectHandoff blocks non-loopback -> loopback promotion
	if err := ValidateRedirectHandoff("https://attacker.example/stream", "http://127.0.0.1:16888/evil.m3u8"); err == nil {
		t.Fatal("expected ValidateRedirectHandoff to block public->loopback redirect")
	}
	if err := ValidateRedirectHandoff("http://127.0.0.1:12345/watch", "http://127.0.0.1:12345/live.m3u8"); err != nil {
		t.Fatalf("expected same-origin loopback handoff to succeed, got %v", err)
	}
}

func TestHLSSchemelessProxyAndInvalidProxyFallbackGuard(t *testing.T) {
	// R5-01: Scheme-less "127.0.0.1:<port>" configured on HLS Engine must route via the HTTP proxy
	// (no silent direct leak), while an invalid proxy scheme must NOT disable SSRF DialContext guards.
	segPayload := []byte("SCHEMELESS-PROXY-HLS-OK")
	var proxyHits int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		switch r.URL.Path {
		case "/p.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\nhttp://cdn.public-video.invalid/s0.ts\n#EXT-X-ENDLIST\n"))
		case "/s0.ts":
			_, _ = w.Write(segPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	u, _ := url.Parse(proxySrv.URL)
	schemelessProxy := u.Host // e.g. "127.0.0.1:54321" without "http://"

	eng := New(schemelessProxy, "TestUA", "", nil)
	if err := eng.Download(context.Background(), &model.Task{
		ID: "hls-schemeless-proxy", Type: model.TaskTypeHLS,
		URL: "http://origin.public-video.invalid/p.m3u8", Filename: "out.mp4", SaveDir: t.TempDir(),
	}, nil, 1, Callbacks{}); err != nil {
		t.Fatalf("HLS download with scheme-less proxy %q failed: %v", schemelessProxy, err)
	}
	if atomic.LoadInt32(&proxyHits) < 2 {
		t.Fatalf("expected scheme-less proxy to receive requests, got %d hits", proxyHits)
	}

	// Malformed proxy must return nil from parseValidProxyURL so SSRF DialContext remains active
	if got := parseValidProxyURL("socks4://127.0.0.1:1080"); got != nil {
		t.Fatalf("expected unsupported socks4 proxy rejected by parseValidProxyURL, got %v", got)
	}
}

func TestHLSZonedIPv6BlockedEvenUnderExplicitProxy(t *testing.T) {
	// R6-01: Zoned IPv6 link-local / loopback literals and IPv4-mapped IPv6 addresses must be
	// blocked by validateSubURL even when an explicit HTTP/SOCKS5 proxy is configured.
	origin, _ := url.Parse("https://stream.example.com/live/master.m3u8")
	blocked := []string{
		"http://[fe80::550a:9c7:5fb1:689%2513]:8080/seg0.ts",
		"http://[::1%251]:16888/api/status",
		"http://[::ffff:127.0.0.1]:16888/api/status",
		"http://[::ffff:169.254.169.254]/enc.key",
	}
	for _, proxyCfg := range []string{"", "http://127.0.0.1:7890"} {
		for _, raw := range blocked {
			if _, err := validateSubURL(context.Background(), origin, raw, proxyCfg); err == nil {
				t.Fatalf("expected HLS sub-URL %q blocked (proxy=%q), got nil", raw, proxyCfg)
			}
		}
	}
	if u, err := validateSubURL(context.Background(), origin, "https://cdn.example.com/seg0.ts", "http://127.0.0.1:7890"); err != nil || u == nil {
		t.Fatalf("expected valid public HLS sub-URL allowed under proxy, got u=%v err=%v", u, err)
	}
}

func TestHLSEncryptedInitMapDecryption(t *testing.T) {
	// R7-07: RFC 8216 §4.3.2.5 requires EXT-X-MAP media initialization sections preceded by
	// EXT-X-KEY:METHOD=AES-128 to be decrypted with that key and IV before concatenation.
	key := []byte("abcdef0123456789")
	initIV := []byte("0011223344556677")
	plainInit := bytes.Repeat([]byte("FTYP-MOOV-INIT-HEADER-"), 32)
	plainSeg0 := bytes.Repeat([]byte("MOOF-MDAT-FRAGMENT-0--"), 64)

	var expected bytes.Buffer
	expected.Write(plainInit)
	expected.Write(plainSeg0)
	expectedHash := sha256.Sum256(expected.Bytes())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fmp4.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MEDIA-SEQUENCE:5\n#EXT-X-KEY:METHOD=AES-128,URI=\"/k.key\",IV=0x%x\n#EXT-X-MAP:URI=\"/init.mp4\"\n#EXTINF:4.0,\n/frag0.m4s\n#EXT-X-ENDLIST\n", initIV)
		case "/k.key":
			_, _ = w.Write(key)
		case "/init.mp4":
			_, _ = w.Write(encryptAES128CBC(plainInit, key, initIV))
		case "/frag0.m4s":
			_, _ = w.Write(encryptAES128CBC(plainSeg0, key, initIV))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", "", nil)
	var finalPath string
	err := eng.Download(context.Background(), &model.Task{
		ID:       "hls-enc-initmap",
		Type:     model.TaskTypeHLS,
		URL:      srv.URL + "/fmp4.m3u8",
		Filename: "fmp4_encrypted.mp4",
		SaveDir:  t.TempDir(),
	}, nil, 2, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				finalPath = u.FilePath
			}
		},
	})
	if err != nil {
		t.Fatalf("encrypted EXT-X-MAP fMP4 download failed: %v", err)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("decrypted EXT-X-MAP + fragment SHA-256 mismatch: got %d bytes, want %d", len(got), expected.Len())
	}
}

func TestHLSConcurrentSameFilenameAtomicConcat(t *testing.T) {
	// R3-08: Concurrent HLS tasks resolving to the exact same output filename must atomically
	// claim distinct destination paths without overwriting each other.
	dataA := bytes.Repeat([]byte("HLS-STREAM-ALPHA-"), 1024)
	dataB := bytes.Repeat([]byte("HLS-STREAM-BETA--"), 1024)
	hashA := sha256.Sum256(dataA)
	hashB := sha256.Sum256(dataB)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\n/a0.ts\n#EXT-X-ENDLIST\n"))
		case "/b.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\n/b0.ts\n#EXT-X-ENDLIST\n"))
		case "/a0.ts":
			_, _ = w.Write(dataA)
		case "/b0.ts":
			_, _ = w.Write(dataB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", "", nil)
	dir := t.TempDir()
	var pathA, pathB string
	var errA, errB error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		errA = eng.Download(context.Background(), &model.Task{
			ID: "hls-same-a", Type: model.TaskTypeHLS, URL: srv.URL + "/a.m3u8",
			Filename: "stream.ts", SaveDir: dir,
		}, nil, 2, Callbacks{
			OnProgress: func(u ProgressUpdate) {
				if u.FilePath != "" {
					pathA = u.FilePath
				}
			},
		})
	}()
	go func() {
		defer wg.Done()
		errB = eng.Download(context.Background(), &model.Task{
			ID: "hls-same-b", Type: model.TaskTypeHLS, URL: srv.URL + "/b.m3u8",
			Filename: "stream.ts", SaveDir: dir,
		}, nil, 2, Callbacks{
			OnProgress: func(u ProgressUpdate) {
				if u.FilePath != "" {
					pathB = u.FilePath
				}
			},
		})
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("concurrent HLS downloads failed: errA=%v errB=%v", errA, errB)
	}
	if pathA == "" || pathB == "" || pathA == pathB {
		t.Fatalf("expected distinct paths for concurrent same-name HLS tasks, got %q and %q", pathA, pathB)
	}
	gotA, _ := os.ReadFile(pathA)
	gotB, _ := os.ReadFile(pathB)
	if sha256.Sum256(gotA) != hashA || sha256.Sum256(gotB) != hashB {
		t.Fatal("concurrent same-name HLS outputs corrupted or overwritten")
	}
}

func TestHLSRemuxConcatUsesRelativeSiblingNames(t *testing.T) {
	// R10-10: remuxWithFFmpeg must write bare sibling filenames ('seg_000000.ts') in concat.txt
	// so relative SaveDir paths (e.g. ./downloads) never duplicate directory prefixes in FFmpeg.
	tmpDir := t.TempDir()
	eng := New("", "TestUA", "", nil)
	// Invoke with a nonexistent ffmpeg path so concat.txt is written and exec fails fast.
	_ = eng.remuxWithFFmpeg(context.Background(), filepath.Join(tmpDir, "missing-ffmpeg"), tmpDir, 2, filepath.Join(tmpDir, "out.mp4"))
	raw, err := os.ReadFile(filepath.Join(tmpDir, "concat.txt"))
	if err != nil {
		t.Fatalf("expected concat.txt written: %v", err)
	}
	want := "file 'seg_000000.ts'\nfile 'seg_000001.ts'\n"
	if string(raw) != want {
		t.Fatalf("concat.txt mismatch:\ngot:  %q\nwant: %q", string(raw), want)
	}
}

func TestHLSRedirectLoopRejected(t *testing.T) {
	// R11-03: Redirect loop (>15 hops) on HLS playlist or segment must fail instead of writing 302 HTML.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list.m3u8" {
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\n/seg_loop.ts\n#EXT-X-ENDLIST\n"))
			return
		}
		w.Header().Set("Location", "/seg_loop.ts")
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte("<html>302</html>"))
	}))
	defer srv.Close()

	eng := New("", "TestUA", "", nil)
	err := eng.Download(context.Background(), &model.Task{
		ID: "r11-03-hls-loop", Type: model.TaskTypeHLS,
		URL: srv.URL + "/list.m3u8", Filename: "loop.ts", SaveDir: t.TempDir(),
	}, nil, 1, Callbacks{})
	if err == nil {
		t.Fatal("expected HLS download to fail when segment hits 302 redirect loop")
	}
}

func TestHLSGlobalBoundsNonCanonicalIPv4StreamingAndManifest(t *testing.T) {
	origin, _ := url.Parse("https://stream.example.com/live/master.m3u8")
	// 1. Non-canonical IPv4 literals blocked even under explicit proxy.
	for _, raw := range []string{
		"http://127.1:16888/api/status",
		"http://0x7f000001/key",
		"http://0177.0.0.1/seg.ts",
		"http://2852039166/meta",
		"http://0/seg.ts",
	} {
		if _, err := validateSubURL(context.Background(), origin, raw, "http://127.0.0.1:7890"); err == nil {
			t.Fatalf("expected HLS sub-URL %q blocked under proxy", raw)
		}
	}

	// 2. #EXT-X-BYTERANGE int64 overflow rejected.
	if _, err := parseM3U8("#EXTM3U\n#EXTINF:2.0,\n#EXT-X-BYTERANGE:100@9223372036854775807\nmedia.ts\n", "https://example.com/p.m3u8"); err == nil {
		t.Fatal("expected byterange int64 overflow to be rejected")
	}

	// 3. Playlist exceeding maxHLSVariants rejected.
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	for i := 0; i <= maxHLSVariants; i++ {
		fmt.Fprintf(&sb, "#EXT-X-STREAM-INF:BANDWIDTH=%d\nv%d.m3u8\n", 1000+i, i)
	}
	if _, err := parseM3U8(sb.String(), "https://example.com/master.m3u8"); err == nil {
		t.Fatal("expected master playlist exceeding maxHLSVariants to be rejected")
	}

	// 4. Resume manifest purges stale cached segments when playlist fingerprint changes.
	tmpDir := t.TempDir()
	segFile := filepath.Join(tmpDir, "seg_000000.ts")
	_ = os.WriteFile(segFile, []byte("OLD-SEG"), 0o644)
	reconcileResumeManifest(tmpDir, "fp-v1")
	if _, err := os.Stat(segFile); err != nil {
		t.Fatalf("expected seg preserved on initial manifest write, err=%v", err)
	}
	reconcileResumeManifest(tmpDir, "fp-v1")
	if _, err := os.Stat(segFile); err != nil {
		t.Fatalf("expected seg preserved when fingerprint matches, err=%v", err)
	}
	reconcileResumeManifest(tmpDir, "fp-v2")
	if _, err := os.Stat(segFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale seg purged when fingerprint changed, err=%v", err)
	}

	// 5. Streaming AES-128-CBC decrypter matches in-memory decryptor across fragmented writes.
	key := []byte("0123456789abcdef")
	iv := []byte("fedcba9876543210")
	plain := bytes.Repeat([]byte("STREAMING-AES-128-CBC-DATA!"), 1024)
	ct := encryptAES128CBC(plain, key, iv)
	var out bytes.Buffer
	dec, err := newStreamingCBCDecrypter(&out, key, iv)
	if err != nil {
		t.Fatal(err)
	}
	// Feed odd-sized chunks (7, 13, 37 bytes...) to stress block boundary buffering
	for off := 0; off < len(ct); {
		step := 17
		if off+step > len(ct) {
			step = len(ct) - off
		}
		if _, err := dec.Write(ct[off : off+step]); err != nil {
			t.Fatal(err)
		}
		off += step
	}
	if err := dec.Flush(); err != nil {
		t.Fatalf("streamingCBCDecrypter.Flush failed: %v", err)
	}
	if !bytes.Equal(out.Bytes(), plain) {
		t.Fatalf("streaming AES-128-CBC output mismatch: got %d bytes want %d", out.Len(), len(plain))
	}
}

func TestRound13HLSCapped206BOMAndStreamingDecrypt(t *testing.T) {
	// R13-16: UTF-8 BOM at playlist start must parse cleanly.
	bomPlaylist := "\xef\xbb\xbf#EXTM3U\n#EXTINF:2.0,\nseg0.ts\n#EXT-X-ENDLIST\n"
	pl, err := parseM3U8(bomPlaylist, "https://example.com/bom.m3u8")
	if err != nil || len(pl.Segments) != 1 {
		t.Fatalf("expected UTF-8 BOM playlist to parse, pl=%+v err=%v", pl, err)
	}

	// R13-16: Server capping 206 Partial Content chunks to 128 bytes on a 512-byte EXT-X-BYTERANGE
	// must loop cleanly until the full 512-byte slice is collected.
	segData := bytes.Repeat([]byte("BYTE-RANGE-CHUNK"), 32) // 512 bytes
	expectedHash := sha256.Sum256(segData)
	var rangeCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cap.m3u8":
			_, _ = w.Write([]byte("\xef\xbb\xbf#EXTM3U\n#EXT-X-VERSION:4\n#EXTINF:2.0,\n#EXT-X-BYTERANGE:512@0\nmedia.ts\n#EXT-X-ENDLIST\n"))
		case "/media.ts":
			atomic.AddInt32(&rangeCalls, 1)
			var start, end int64
			_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
			if end-start+1 > 128 {
				end = start + 127
			}
			chunk := segData[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(segData)))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(chunk)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(chunk)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", "", nil)
	var finalPath string
	if err := eng.Download(context.Background(), &model.Task{
		ID:       "r13-hls-cap206",
		Type:     model.TaskTypeHLS,
		URL:      srv.URL + "/cap.m3u8",
		Filename: "cap.mp4",
		SaveDir:  t.TempDir(),
	}, nil, 1, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				finalPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("capped-206 HLS byterange download failed: %v", err)
	}
	if atomic.LoadInt32(&rangeCalls) != 4 {
		t.Fatalf("expected 4 capped 128-byte 206 requests, got %d", rangeCalls)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil || sha256.Sum256(got) != expectedHash {
		t.Fatalf("capped-206 output mismatch: len=%d err=%v", len(got), err)
	}
}

func TestRound14HLSMapBeforeMediaSequenceIVAndDRMKeyFormat(t *testing.T) {
	// R14-10: When #EXT-X-MAP appears BEFORE #EXT-X-MEDIA-SEQUENCE (valid per RFC 8216),
	// implicit AES-128 IV for init.mp4 MUST use the final MediaSequence (1000) rather than 0.
	key := []byte("fedcba9876543210")
	var iv1000 [16]byte
	binary.BigEndian.PutUint64(iv1000[8:], 1000)

	initPlain := []byte("ftypisom-INIT-HEADER-DATA-1234567890")
	seg0Plain := bytes.Repeat([]byte("FMP4-MOOF-MDAT-PAYLOAD-"), 32)
	encInit := encryptAES128CBC(initPlain, key, iv1000[:])
	encSeg0 := encryptAES128CBC(seg0Plain, key, iv1000[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fmp4.m3u8":
			pl := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-KEY:METHOD=AES-128,KEYFORMAT=\"identity\",URI=\"%s/key.bin\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXT-X-MEDIA-SEQUENCE:1000\n#EXTINF:4.0,\nseg0.m4s\n#EXT-X-ENDLIST\n", srv.URL)
			_, _ = w.Write([]byte(pl))
		case "/key.bin":
			_, _ = w.Write(key)
		case "/init.mp4":
			_, _ = w.Write(encInit)
		case "/seg0.m4s":
			_, _ = w.Write(encSeg0)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", "", nil)

	var outPath string
	if err := eng.Download(context.Background(), &model.Task{
		ID:       "r14-hls-map-iv",
		Type:     model.TaskTypeHLS,
		URL:      srv.URL + "/fmp4.m3u8",
		Filename: "Node.js Tutorial.ts",
		SaveDir:  t.TempDir(),
	}, nil, 2, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("HLS #EXT-X-MAP before #EXT-X-MEDIA-SEQUENCE download failed: %v", err)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte(nil), initPlain...), seg0Plain...)
	if !bytes.Equal(got, want) {
		t.Fatalf("decrypted init.mp4+seg0 mismatch (wrong IV used!): got head=%q want head=%q", string(got[:16]), string(want[:16]))
	}

	// R14-17: Non-identity DRM KEYFORMAT must fail fast instead of silently corrupting AES-128 decryption.
	drmM3U8 := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,KEYFORMAT=\"com.apple.streamingkeydelivery\",URI=\"skd://asset\"\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"
	if _, err := parseM3U8(drmM3U8, "https://example.com/drm.m3u8"); err == nil {
		t.Fatal("expected FairPlay non-identity KEYFORMAT rejected by parseM3U8")
	}

	// Self-Audit Defect 3A: Identity pre-roll followed by DRM-only key rotation must fail fast instead of reusing stale pre-roll key.
	rotatedDRM := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,KEYFORMAT=\"identity\",URI=\"https://example.com/k1.bin\"\n#EXTINF:4.0,\npreroll.ts\n#EXT-X-DISCONTINUITY\n#EXT-X-KEY:METHOD=SAMPLE-AES,KEYFORMAT=\"com.apple.streamingkeydelivery\",URI=\"skd://main\"\n#EXTINF:4.0,\nmain.m4s\n#EXT-X-ENDLIST\n"
	if _, err := parseM3U8(rotatedDRM, "https://example.com/rot.m3u8"); err == nil {
		t.Fatal("expected DRM key rotation after identity pre-roll to fail fast")
	}
}

func TestRound15HLSHeaderGatingExtInfAndDiscontinuitySequence(t *testing.T) {
	// R15-03: HTML login pages / JSON error payloads without #EXTM3U must fail parseM3U8 and Probe.
	for _, bogus := range []string{
		"<!DOCTYPE html>\n<html><body>Login required</body></html>\n",
		`{"error":"token expired"}`,
		"   \n\t\n",
		"#EXTM3U\nstray_without_extinf.ts\n",
	} {
		if _, err := parseM3U8(bogus, "https://example.com/stream.m3u8"); err == nil {
			t.Fatalf("expected parseM3U8 to reject invalid playlist %q", bogus)
		}
	}

	var segHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login.m3u8":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!DOCTYPE html>\n<html>\n<body>Sign in</body>\n</html>\n"))
		default:
			atomic.AddInt32(&segHits, 1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := New("", "TestUA", "", nil)
	if _, err := eng.Probe(context.Background(), srv.URL+"/login.m3u8", nil); err == nil {
		t.Fatal("expected HLS Probe to fail on HTML 200 OK response")
	}
	if err := eng.Download(context.Background(), &model.Task{
		ID:       "r15-hls-html",
		Type:     model.TaskTypeHLS,
		URL:      srv.URL + "/login.m3u8",
		Filename: "login.ts",
		SaveDir:  t.TempDir(),
	}, nil, 2, Callbacks{}); err == nil {
		t.Fatal("expected HLS Download to fail on HTML 200 OK response")
	}
	if hits := atomic.LoadInt32(&segHits); hits != 0 {
		t.Fatalf("expected 0 garbage segment requests for HTML response, got %d", hits)
	}

	// R15-04: #EXT-X-DISCONTINUITY-SEQUENCE:<n> between identity AES-128 and sibling FairPlay DRM tag
	// must NOT flip keyGroupConsumed or wipe the valid identity AES-128 key.
	discontSeqM3U8 := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:5",
		`#EXT-X-KEY:METHOD=AES-128,URI="https://example.com/key.bin",KEYFORMAT="identity"`,
		"#EXT-X-DISCONTINUITY-SEQUENCE:0",
		`#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://fairplay",KEYFORMAT="com.apple.streamingkeydelivery"`,
		"#EXTINF:6.0,",
		"seg0.ts",
		"#EXT-X-ENDLIST",
	}, "\n")
	pl, err := parseM3U8(discontSeqM3U8, "https://example.com/live.m3u8")
	if err != nil {
		t.Fatalf("expected valid AES-128 playlist with #EXT-X-DISCONTINUITY-SEQUENCE to parse, got: %v", err)
	}
	if len(pl.Segments) != 1 || pl.Segments[0].Key == nil || pl.Segments[0].Key.URI != "https://example.com/key.bin" {
		t.Fatalf("expected seg0 to retain identity AES-128 key, got %+v", pl.Segments)
	}
}
