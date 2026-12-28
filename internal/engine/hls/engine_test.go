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
