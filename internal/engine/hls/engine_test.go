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
	"os"
	"testing"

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
}
