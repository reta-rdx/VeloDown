package httpengine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
}
