package manager

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btengine "velodown/internal/engine/bt"
	httpengine "velodown/internal/engine/http"
	"velodown/internal/model"
	"velodown/internal/store"
)

func TestDeleteTaskSafePathGuard(t *testing.T) {
	dataDir := t.TempDir()
	parentDir := t.TempDir()
	saveDir := filepath.Join(parentDir, "downloads")
	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	victimFile := filepath.Join(saveDir, "important_user_file.txt")
	if err := os.WriteFile(victimFile, []byte("do not delete"), 0o644); err != nil {
		t.Fatal(err)
	}
	parentVictim := filepath.Join(parentDir, "parent_secret.txt")
	if err := os.WriteFile(parentVictim, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	// Inject tasks with corrupted/malicious FilePath pointing to SaveDir itself and its parent
	for i, badPath := range []string{saveDir, parentDir} {
		id := "bad-path-" + string(rune('a'+i))
		task := &model.Task{
			ID:       id,
			Type:     model.TaskTypeBT,
			Status:   model.StatusPaused,
			SaveDir:  saveDir,
			FilePath: badPath,
		}
		mgr.mu.Lock()
		mgr.tasks[id] = task
		mgr.mu.Unlock()
		_ = st.SaveTask(task)

		if err := mgr.DeleteTask(id, true); err != nil {
			t.Fatalf("DeleteTask failed: %v", err)
		}
	}

	if _, err := os.Stat(victimFile); err != nil {
		t.Fatalf("victimFile inside saveDir was deleted! err=%v", err)
	}
	if _, err := os.Stat(parentVictim); err != nil {
		t.Fatalf("parentVictim in parent dir was deleted! err=%v", err)
	}
}

func TestRapidPauseResumeAndDeleteNoRace(t *testing.T) {
	dataDir := t.TempDir()
	dlDir := t.TempDir()

	payload := make([]byte, 3*1024*1024)
	_, _ = rand.Read(payload)
	expectedHash := sha256.Sum256(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "race_test.bin", time.Now(), bytes.NewReader(payload))
	}))
	defer srv.Close()

	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	settings := mgr.GetSettings()
	settings.DefaultSaveDir = dlDir
	settings.GlobalSpeedLimit = 1024 * 1024 // 1 MB/s so pause/resume happens mid-flight
	if _, err := mgr.UpdateSettings(settings); err != nil {
		t.Fatal(err)
	}

	task, err := mgr.AddTask(model.AddTaskRequest{
		URL:         srv.URL + "/race_test.bin",
		Filename:    "race_test.bin",
		SaveDir:     dlDir,
		Connections: 4,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Rapidly toggle pause/resume/retry to stress VD-06 serialization
	for i := 0; i < 4; i++ {
		time.Sleep(80 * time.Millisecond)
		if err := mgr.PauseTask(task.ID); err != nil {
			t.Fatalf("pause #%d: %v", i, err)
		}
		if err := mgr.ResumeTask(task.ID); err != nil {
			t.Fatalf("resume #%d: %v", i, err)
		}
	}

	// Remove speed limit and let it complete cleanly
	settings.GlobalSpeedLimit = 0
	_, _ = mgr.UpdateSettings(settings)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cur := mgr.GetTask(task.ID)
		if cur != nil && cur.Status == model.StatusCompleted {
			got, err := os.ReadFile(cur.FilePath)
			if err != nil {
				t.Fatalf("read completed file: %v", err)
			}
			if sha256.Sum256(got) != expectedHash {
				t.Fatalf("file corrupted after rapid pause/resume cycles")
			}
			goto testDeleteActive
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task completion: %+v", mgr.GetTask(task.ID))

testDeleteActive:
	// Now test deleting an actively downloading task: .vdlpart must be cleanly removed without handle lock
	settings.GlobalSpeedLimit = 256 * 1024
	_, _ = mgr.UpdateSettings(settings)

	task2, err := mgr.AddTask(model.AddTaskRequest{
		URL:         srv.URL + "/delete_active.bin",
		Filename:    "delete_active.bin",
		SaveDir:     dlDir,
		Connections: 4,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait until .vdlpart appears
	partPath := filepath.Join(dlDir, "delete_active.bin.vdlpart")
	partDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(partDeadline) {
		if _, err := os.Stat(partPath); err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	if err := mgr.DeleteTask(task2.ID, true); err != nil {
		t.Fatalf("DeleteTask active failed: %v", err)
	}
	if _, err := os.Stat(partPath); !os.IsNotExist(err) {
		t.Fatalf("expected .vdlpart deleted cleanly after waiting for worker exit, stat err=%v", err)
	}
}

func TestDuplicateBTInfoHashRejected(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	autoStart := false
	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=test.iso"
	if _, err := mgr.AddTask(model.AddTaskRequest{
		URL:       magnet,
		AutoStart: &autoStart,
	}); err != nil {
		t.Fatalf("first magnet add failed: %v", err)
	}

	if _, err := mgr.AddTask(model.AddTaskRequest{
		URL:       magnet,
		AutoStart: &autoStart,
	}); err == nil {
		t.Fatal("expected duplicate BT infohash task to be rejected")
	}
}

func TestSettingsPreservesExtensionIDAndStateMachineGuards(t *testing.T) {
	dataDir := t.TempDir()
	dlDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	// AUD-05: Stale settings save with empty AllowedExtensionID must NOT wipe a pinned extension ID
	s := mgr.GetSettings()
	s.AllowedExtensionID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	s, err = mgr.UpdateSettings(s)
	if err != nil || s.AllowedExtensionID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("failed to save AllowedExtensionID: %+v err=%v", s, err)
	}
	stale := s
	stale.AllowedExtensionID = ""
	stale.Theme = "light"
	after, err := mgr.UpdateSettings(stale)
	if err != nil {
		t.Fatal(err)
	}
	if after.AllowedExtensionID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("AllowedExtensionID was wiped by stale settings update: %q", after.AllowedExtensionID)
	}

	// AUD-07: ResumeTask must NOT overwrite StatusMerging or StatusSeeding
	mergingTask := &model.Task{
		ID:      "merging-1",
		Type:    model.TaskTypeHLS,
		Status:  model.StatusMerging,
		SaveDir: dlDir,
	}
	mgr.mu.Lock()
	mgr.tasks[mergingTask.ID] = mergingTask
	mgr.mu.Unlock()

	if err := mgr.ResumeTask(mergingTask.ID); err != nil {
		t.Fatal(err)
	}
	if got := mgr.GetTask(mergingTask.ID).Status; got != model.StatusMerging {
		t.Fatalf("ResumeTask corrupted merging task status to %q", got)
	}

	// AUD-07: PauseAll must pause StatusMerging tasks
	mgr.PauseAll()
	if got := mgr.GetTask(mergingTask.ID).Status; got != model.StatusPaused {
		t.Fatalf("PauseAll missed StatusMerging task, got %q", got)
	}

	// AUD-08: DeleteTask must also remove BT .part temp files
	partFile := filepath.Join(dlDir, "incomplete.iso.part")
	if err := os.WriteFile(partFile, []byte("bt-part"), 0o644); err != nil {
		t.Fatal(err)
	}
	btTask := &model.Task{
		ID:       "bt-part-1",
		Type:     model.TaskTypeBT,
		Status:   model.StatusPaused,
		SaveDir:  dlDir,
		FilePath: filepath.Join(dlDir, "incomplete.iso"),
	}
	mgr.mu.Lock()
	mgr.tasks[btTask.ID] = btTask
	mgr.mu.Unlock()
	if err := mgr.DeleteTask(btTask.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partFile); !os.IsNotExist(err) {
		t.Fatalf("expected BT .part temp file removed on DeleteTask, stat err=%v", err)
	}

	// AUD-11: AddTask must reject invalid Type and clamp Connections / SpeedLimit
	autoStart := false
	if _, err := mgr.AddTask(model.AddTaskRequest{
		URL:       "https://example.com/a.bin",
		Type:      model.TaskType("invalid"),
		AutoStart: &autoStart,
	}); err == nil {
		t.Fatal("expected invalid TaskType to be rejected")
	}
	clamped, err := mgr.AddTask(model.AddTaskRequest{
		URL:         "https://example.com/a.bin",
		Connections: 999,
		SpeedLimit:  -100,
		AutoStart:   &autoStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	if clamped.Connections != 32 || clamped.SpeedLimit != 0 {
		t.Fatalf("expected Connections=32 SpeedLimit=0, got %d / %d", clamped.Connections, clamped.SpeedLimit)
	}
}

func TestHTTPAutoHandoffToHLS(t *testing.T) {
	// AUD-14: HTTP URL without .m3u8 suffix serving #EXTM3U must seamlessly hand off to HLS engine
	segData := bytes.Repeat([]byte("HLS-HANDOFF-DATA-"), 200)
	expectedHash := sha256.Sum256(segData)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:4.0,\n/part0.ts\n#EXT-X-ENDLIST\n"))
		case "/part0.ts":
			_, _ = w.Write(segData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	dlDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	s := mgr.GetSettings()
	s.DefaultSaveDir = dlDir
	s.FFmpegPath = ""
	_, _ = mgr.UpdateSettings(s)

	task, err := mgr.AddTask(model.AddTaskRequest{
		URL:     srv.URL + "/watch",
		SaveDir: dlDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		cur := mgr.GetTask(task.ID)
		if cur != nil && cur.Status == model.StatusCompleted {
			if cur.Type != model.TaskTypeHLS {
				t.Fatalf("expected task promoted to HLS, got %q", cur.Type)
			}
			got, err := os.ReadFile(cur.FilePath)
			if err != nil || sha256.Sum256(got) != expectedHash {
				t.Fatalf("HLS handoff output mismatch: err=%v len=%d", err, len(got))
			}
			return
		}
		if cur != nil && cur.Status == model.StatusError {
			t.Fatalf("HLS handoff task failed: %s", cur.Error)
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for HTTP->HLS handoff: %+v", mgr.GetTask(task.ID))
}

func TestRetryTaskRejectsTrashAndResetsCompleted(t *testing.T) {
	// R3-05: RetryTask must reject trashed tasks and cleanly reset metadata on completed tasks.
	dataDir := t.TempDir()
	dlDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	autoStart := false
	btTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:       "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&dn=trashed.iso",
		AutoStart: &autoStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.TrashTask(btTask.ID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RetryTask(btTask.ID); err == nil {
		t.Fatal("expected RetryTask to reject trashed task")
	}
	if got := mgr.GetTask(btTask.ID).Status; got != model.StatusTrashed {
		t.Fatalf("expected trashed task status unchanged, got %q", got)
	}

	// Completed task retried must reset CompletedAt, Downloaded, Segments, FilePath
	now := time.Now()
	comp := &model.Task{
		ID:          "comp-retry-1",
		Type:        model.TaskTypeHTTP,
		Status:      model.StatusCompleted,
		URL:         "https://example.invalid/file.bin",
		FinalURL:    "https://cdn.example.invalid/file.bin",
		SaveDir:     dlDir,
		FilePath:    filepath.Join(dlDir, "file.bin"),
		Downloaded:  1024,
		TotalSize:   1024,
		Segments:    []model.Segment{{Index: 0, Start: 0, End: 1023, Downloaded: 1024, Done: true}},
		CompletedAt: &now,
	}
	// Block the concurrency slot so RetryTask leaves comp in StatusQueued for deterministic inspection
	mgr.mu.Lock()
	mgr.tasks[comp.ID] = comp
	prevMax := mgr.settings.MaxConcurrentTasks
	mgr.settings.MaxConcurrentTasks = 1
	mgr.running["slot-blocker"] = &runningTask{runID: 999, cancel: func() {}, done: make(chan struct{})}
	mgr.mu.Unlock()
	defer func() {
		mgr.mu.Lock()
		mgr.settings.MaxConcurrentTasks = prevMax
		delete(mgr.running, "slot-blocker")
		mgr.mu.Unlock()
	}()

	if err := mgr.RetryTask(comp.ID); err != nil {
		t.Fatalf("RetryTask on completed task failed: %v", err)
	}
	after := mgr.GetTask(comp.ID)
	if after.Status != model.StatusQueued || after.CompletedAt != nil || after.Downloaded != 0 || after.FilePath != "" || len(after.Segments) != 0 || after.FinalURL != comp.URL {
		t.Fatalf("expected completed task metadata fully reset on RetryTask, got %+v", after)
	}
}

func TestRetryTaskRefreshesExpiredRedirectAndResumes(t *testing.T) {
	// R6-02: When a 302 presigned CDN redirect URL expires (HTTP 403) mid-download,
	// RetryTask must re-probe the original gateway URL (preserving origin auth headers without
	// leaking them cross-origin) to obtain a fresh signed FinalURL and resume partial segments.
	payload := make([]byte, 2*1024*1024)
	_, _ = rand.Read(payload)
	expectedHash := sha256.Sum256(payload)

	var activeSig atomic.Value
	activeSig.Store("sig-v1")
	var leakedCookie atomic.Bool

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			leakedCookie.Store(true)
		}
		wantSig, _ := activeSig.Load().(string)
		if r.URL.Query().Get("sig") != wantSig {
			http.Error(w, "presigned URL expired", http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "release.bin", time.Now(), bytes.NewReader(payload))
	}))
	defer cdnSrv.Close()

	gatewaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "auth=valid" {
			http.Error(w, "unauthorized gateway", http.StatusUnauthorized)
			return
		}
		sig, _ := activeSig.Load().(string)
		http.Redirect(w, r, cdnSrv.URL+"/release.bin?sig="+sig, http.StatusFound)
	}))
	defer gatewaySrv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	dlDir := t.TempDir()
	s := mgr.GetSettings()
	s.DefaultSaveDir = dlDir
	s.GlobalSpeedLimit = 512 * 1024 // throttle so we can pause after partial progress with sig-v1
	if _, err := mgr.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}

	task, err := mgr.AddTask(model.AddTaskRequest{
		URL:         gatewaySrv.URL + "/download/release.bin",
		Filename:    "release.bin",
		SaveDir:     dlDir,
		Connections: 2,
		Headers:     map[string]string{"Cookie": "auth=valid"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait until partial bytes are persisted under sig-v1
	partDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(partDeadline) {
		cur := mgr.GetTask(task.ID)
		if cur != nil && cur.Downloaded > 0 && strings.Contains(cur.FinalURL, "sig-v1") {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if err := mgr.PauseTask(task.ID); err != nil {
		t.Fatal(err)
	}

	// Rotate valid CDN signature to sig-v2 so resuming cached sig-v1 fails with HTTP 403
	activeSig.Store("sig-v2")
	s.GlobalSpeedLimit = 0
	_, _ = mgr.UpdateSettings(s)

	if err := mgr.ResumeTask(task.ID); err != nil {
		t.Fatal(err)
	}
	errDeadline := time.Now().Add(5 * time.Second)
	sawError := false
	for time.Now().Before(errDeadline) {
		cur := mgr.GetTask(task.ID)
		if cur != nil && cur.Status == model.StatusError {
			sawError = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !sawError {
		t.Fatalf("expected ResumeTask with expired sig-v1 FinalURL to enter StatusError, got %+v", mgr.GetTask(task.ID))
	}

	// Now invoke RetryTask -> must re-probe gatewaySrv, refresh to sig-v2, and complete cleanly!
	if err := mgr.RetryTask(task.ID); err != nil {
		t.Fatalf("RetryTask failed: %v", err)
	}
	doneDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(doneDeadline) {
		cur := mgr.GetTask(task.ID)
		if cur != nil && cur.Status == model.StatusCompleted {
			if leakedCookie.Load() {
				t.Fatal("origin Cookie leaked to cross-port CDN during redirect refresh")
			}
			if !strings.Contains(cur.FinalURL, "sig-v2") {
				t.Fatalf("expected refreshed FinalURL with sig-v2, got %q", cur.FinalURL)
			}
			got, rerr := os.ReadFile(cur.FilePath)
			if rerr != nil || sha256.Sum256(got) != expectedHash {
				t.Fatalf("completed file corrupted after redirect refresh retry: err=%v len=%d", rerr, len(got))
			}
			return
		}
		if cur != nil && cur.Status == model.StatusError {
			t.Fatalf("RetryTask failed to refresh expired redirect URL: %s (FinalURL=%s)", cur.Error, cur.FinalURL)
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for RetryTask completion: %+v", mgr.GetTask(task.ID))
}

func TestDeleteTaskCleansMultiFileBTIncompletePartFiles(t *testing.T) {
	// R6-05: Deleting an incomplete multi-file BT task with deleteFiles=false (e.g. EmptyTrash)
	// must remove nested *.part temporary files and empty directories while keeping completed files.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	saveDir := t.TempDir()
	albumDir := filepath.Join(saveDir, "Album")
	disc1 := filepath.Join(albumDir, "Disc1")
	disc2 := filepath.Join(albumDir, "Disc2")
	if err := os.MkdirAll(disc1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(disc2, 0o755); err != nil {
		t.Fatal(err)
	}
	doneFile := filepath.Join(disc1, "cover.jpg")
	partFile1 := filepath.Join(disc1, "track01.flac.part")
	partFile2 := filepath.Join(disc2, "track02.flac.part")
	for _, f := range []string{doneFile, partFile1, partFile2} {
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mgr.mu.Lock()
	mgr.tasks["bt-multi-part"] = &model.Task{
		ID:       "bt-multi-part",
		Type:     model.TaskTypeBT,
		Status:   model.StatusTrashed,
		SaveDir:  saveDir,
		FilePath: albumDir,
	}
	mgr.mu.Unlock()

	if err := mgr.DeleteTask("bt-multi-part", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(partFile1); !os.IsNotExist(err) {
		t.Fatalf("expected nested .part file %q removed, err=%v", partFile1, err)
	}
	if _, err := os.Stat(partFile2); !os.IsNotExist(err) {
		t.Fatalf("expected nested .part file %q removed, err=%v", partFile2, err)
	}
	if _, err := os.Stat(disc2); !os.IsNotExist(err) {
		t.Fatalf("expected now-empty subdirectory %q removed, err=%v", disc2, err)
	}
	if _, err := os.Stat(doneFile); err != nil {
		t.Fatalf("expected completed non-.part file %q preserved when deleteFiles=false, err=%v", doneFile, err)
	}
}

func TestResumeAllRefreshesExpiredRedirectAndHLSRetryPurgesStaleTemp(t *testing.T) {
	// R7-05: ResumeAll() on a StatusError HTTP task whose presigned FinalURL expired must clear
	// FinalURL, re-probe task.URL, and complete cleanly rather than looping on HTTP 403.
	payload := bytes.Repeat([]byte("RESUME-ALL-REFRESH-OK-"), 8192)
	expectedHash := sha256.Sum256(payload)

	var activeSig atomic.Value
	activeSig.Store("v2-fresh")

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want, _ := activeSig.Load().(string)
		if r.URL.Query().Get("sig") != want {
			http.Error(w, "expired sig", http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "pkg.bin", time.Now(), bytes.NewReader(payload))
	}))
	defer cdnSrv.Close()

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sig, _ := activeSig.Load().(string)
		http.Redirect(w, r, cdnSrv.URL+"/pkg.bin?sig="+sig, http.StatusFound)
	}))
	defer gwSrv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	dlDir := t.TempDir()
	errTask := &model.Task{
		ID:          "r7-05-resumeall",
		Type:        model.TaskTypeHTTP,
		Status:      model.StatusError,
		Error:       "HTTP 403 Forbidden",
		URL:         gwSrv.URL + "/download",
		FinalURL:    cdnSrv.URL + "/pkg.bin?sig=v1-expired",
		Filename:    "pkg.bin",
		SaveDir:     dlDir,
		Connections: 2,
		TotalSize:   int64(len(payload)),
		Resumable:   true,
	}
	mgr.mu.Lock()
	mgr.tasks[errTask.ID] = errTask
	mgr.mu.Unlock()

	mgr.ResumeAll()

	deadline := time.Now().Add(6 * time.Second)
	completed := false
	for time.Now().Before(deadline) {
		cur := mgr.GetTask(errTask.ID)
		if cur != nil && cur.Status == model.StatusCompleted {
			got, rerr := os.ReadFile(cur.FilePath)
			if rerr != nil || sha256.Sum256(got) != expectedHash {
				t.Fatalf("ResumeAll output corrupted: err=%v", rerr)
			}
			completed = true
			break
		}
		if cur != nil && cur.Status == model.StatusError {
			t.Fatalf("ResumeAll failed to clear expired FinalURL: %s (FinalURL=%s)", cur.Error, cur.FinalURL)
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !completed {
		t.Fatalf("timed out waiting for ResumeAll completion: %+v", mgr.GetTask(errTask.ID))
	}

	// R7-07: RetryTask on a failed HLS task must purge stale cached segments in .vdl_hls_<id>
	goodSeg := []byte("CLEAN-FRESH-HLS-SEGMENT")
	hlsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/s.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\n/seg0.ts\n#EXT-X-ENDLIST\n"))
		case "/seg0.ts":
			_, _ = w.Write(goodSeg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hlsSrv.Close()

	s := mgr.GetSettings()
	s.FFmpegPath = ""
	_, _ = mgr.UpdateSettings(s)

	hlsDir := t.TempDir()
	hlsID := "r7-07-hls-retry"
	staleTmp := filepath.Join(hlsDir, ".vdl_hls_"+hlsID)
	if err := os.MkdirAll(staleTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleTmp, "seg_000000.ts"), []byte("CORRUPTED-STALE-BYTES"), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr.mu.Lock()
	mgr.tasks[hlsID] = &model.Task{
		ID:       hlsID,
		Type:     model.TaskTypeHLS,
		Status:   model.StatusError,
		URL:      hlsSrv.URL + "/s.m3u8",
		Filename: "clean.ts",
		SaveDir:  hlsDir,
	}
	mgr.mu.Unlock()

	if err := mgr.RetryTask(hlsID); err != nil {
		t.Fatalf("HLS RetryTask failed: %v", err)
	}
	hlsDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(hlsDeadline) {
		cur := mgr.GetTask(hlsID)
		if cur != nil && cur.Status == model.StatusCompleted {
			got, rerr := os.ReadFile(cur.FilePath)
			if rerr != nil || !bytes.Equal(got, goodSeg) {
				t.Fatalf("expected fresh segment %q after HLS RetryTask, got %q (err=%v)", string(goodSeg), string(got), rerr)
			}
			return
		}
		if cur != nil && cur.Status == model.StatusError {
			t.Fatalf("HLS RetryTask failed: %s", cur.Error)
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for HLS RetryTask completion")
}

func TestUpdateSettingsBTProxyDrainBlocksConcurrentScheduleNext(t *testing.T) {
	// R8-01: While UpdateSettings is draining active BT tasks for a ProxyURL change,
	// concurrent scheduleNext() calls must NOT dispatch any queued BT task until all
	// canceled BT goroutines have exited and btEngine.UpdateProxy has applied the new proxy.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	fakeBTDone := make(chan struct{})
	fakeBTCanceled := make(chan struct{})
	mgr.mu.Lock()
	mgr.tasks["bt-draining"] = &model.Task{
		ID:        "bt-draining",
		Type:      model.TaskTypeBT,
		Status:    model.StatusActive,
		URL:       "magnet:?xt=urn:btih:1111111111111111111111111111111111111111",
		SaveDir:   t.TempDir(),
		CreatedAt: time.Now().Add(-2 * time.Second),
	}
	mgr.running["bt-draining"] = &runningTask{
		runID: 1,
		cancel: func() {
			select {
			case <-fakeBTCanceled:
			default:
				close(fakeBTCanceled)
			}
		},
		done: fakeBTDone,
	}
	mgr.tasks["bt-queued"] = &model.Task{
		ID:        "bt-queued",
		Type:      model.TaskTypeBT,
		Status:    model.StatusQueued,
		URL:       "magnet:?xt=urn:btih:2222222222222222222222222222222222222222",
		SaveDir:   t.TempDir(),
		CreatedAt: time.Now().Add(-1 * time.Second),
	}
	mgr.mu.Unlock()

	updateDone := make(chan error, 1)
	go func() {
		s := mgr.GetSettings()
		s.ProxyURL = "http://127.0.0.1:7890"
		_, uerr := mgr.UpdateSettings(s)
		updateDone <- uerr
	}()

	select {
	case <-fakeBTCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UpdateSettings to cancel running BT task")
	}

	// Trigger concurrent scheduleNext() while fakeBTDone is still open (draining in progress)
	mgr.scheduleNext()
	mgr.mu.RLock()
	drainingCount := mgr.btProxyDraining
	_, bt1Started := mgr.running["bt-draining"]
	_, bt2Started := mgr.running["bt-queued"]
	mgr.mu.RUnlock()

	if drainingCount <= 0 {
		t.Fatalf("expected btProxyDraining > 0 while waiting for old BT worker, got %d", drainingCount)
	}
	if bt1Started || bt2Started {
		t.Fatalf("concurrent scheduleNext() dispatched BT task during proxy drain! bt1=%v bt2=%v", bt1Started, bt2Started)
	}

	// Release fakeBTDone -> UpdateSettings must finish cleanly and reset btProxyDraining to 0
	close(fakeBTDone)
	select {
	case uerr := <-updateDone:
		if uerr != nil {
			t.Fatalf("UpdateSettings failed: %v", uerr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UpdateSettings to complete after BT drain")
	}

	mgr.mu.RLock()
	afterDraining := mgr.btProxyDraining
	mgr.mu.RUnlock()
	if afterDraining != 0 {
		t.Fatalf("expected btProxyDraining == 0 after UpdateSettings, got %d", afterDraining)
	}
}

func TestAutoCategorizeEmptySaveDirCreatesCategorySubfolder(t *testing.T) {
	// R9-02: With AutoCategorize enabled, tasks submitted with empty SaveDir (as sent by
	// NewTaskModal when the default directory is unchanged) must route into category subfolders,
	// whereas explicit custom SaveDir must be preserved verbatim.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	baseDir := t.TempDir()
	customDir := t.TempDir()
	s := mgr.GetSettings()
	s.DefaultSaveDir = baseDir
	s.AutoCategorize = true
	if _, err := mgr.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}

	autoStart := false
	zipTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:       "https://example.com/release.zip",
		Filename:  "release.zip",
		SaveDir:   "",
		AutoStart: &autoStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantArchiveDir := filepath.Join(baseDir, "archive")
	if filepath.Clean(zipTask.SaveDir) != filepath.Clean(wantArchiveDir) {
		t.Fatalf("expected auto-categorized dir %q, got %q", wantArchiveDir, zipTask.SaveDir)
	}

	customTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:       "https://example.com/movie.mp4",
		Filename:  "movie.mp4",
		SaveDir:   customDir,
		AutoStart: &autoStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(customTask.SaveDir) != filepath.Clean(customDir) {
		t.Fatalf("expected custom SaveDir %q preserved verbatim, got %q", customDir, customTask.SaveDir)
	}
}

func TestRetryRecoversAfterPausedHTTPServerDropsRange(t *testing.T) {
	// R10-07: If a previously paused resumable HTTP task resumes against a server that still
	// answers bytes=0-15 probes with 206 but drops Range (returns 200 OK) on mid-file offsets,
	// initial ResumeTask fails cleanly with ErrServerIgnoredRange (protecting partial .vdlpart),
	// and subsequent explicit RetryTask resets segments and completes via single-stream fallback.
	payload := make([]byte, 1280*1024) // > 1 MB
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	expectedHash := sha256.Sum256(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		// Drop Range on actual transfer requests -> always return 200 OK full payload
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	dlDir := t.TempDir()
	outPath := filepath.Join(dlDir, "dropped_range.bin")
	// Simulate an existing paused partial download on disk
	if err := os.WriteFile(outPath+".vdlpart", payload[:256*1024], 0o644); err != nil {
		t.Fatal(err)
	}

	taskID := "r10-07-range-drop"
	mgr.mu.Lock()
	mgr.tasks[taskID] = &model.Task{
		ID:          taskID,
		Type:        model.TaskTypeHTTP,
		Status:      model.StatusPaused,
		URL:         srv.URL + "/dropped_range.bin",
		FinalURL:    srv.URL + "/dropped_range.bin",
		Filename:    "dropped_range.bin",
		SaveDir:     dlDir,
		FilePath:    outPath,
		TotalSize:   int64(len(payload)),
		Downloaded:  256 * 1024,
		Resumable:   true,
		Connections: 4,
		Segments: []model.Segment{
			{Index: 0, Start: 0, End: int64(len(payload))/2 - 1, Downloaded: 256 * 1024},
			{Index: 1, Start: int64(len(payload)) / 2, End: int64(len(payload)) - 1, Downloaded: 0},
		},
	}
	mgr.mu.Unlock()

	// Step 1: ResumeTask must fail with ErrServerIgnoredRange rather than silently overwriting .vdlpart
	if err := mgr.ResumeTask(taskID); err != nil {
		t.Fatalf("ResumeTask failed: %v", err)
	}
	deadline := time.Now().Add(6 * time.Second)
	sawRangeErr := false
	for time.Now().Before(deadline) {
		cur := mgr.GetTask(taskID)
		if cur != nil && cur.Status == model.StatusError {
			if !strings.Contains(cur.Error, httpengine.ErrServerIgnoredRange.Error()) {
				t.Fatalf("expected ErrServerIgnoredRange error, got %q", cur.Error)
			}
			sawRangeErr = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !sawRangeErr {
		t.Fatalf("expected paused task resume to report ErrServerIgnoredRange, state=%+v", mgr.GetTask(taskID))
	}

	// Step 2: Explicit RetryTask must clear stale segments, fall back to single-stream, and succeed
	if err := mgr.RetryTask(taskID); err != nil {
		t.Fatalf("RetryTask failed: %v", err)
	}
	retryDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(retryDeadline) {
		cur := mgr.GetTask(taskID)
		if cur != nil && cur.Status == model.StatusCompleted {
			got, rerr := os.ReadFile(cur.FilePath)
			if rerr != nil || sha256.Sum256(got) != expectedHash {
				t.Fatalf("retry single-stream output corrupted: err=%v len=%d", rerr, len(got))
			}
			return
		}
		if cur != nil && cur.Status == model.StatusError {
			t.Fatalf("RetryTask failed to recover after ErrServerIgnoredRange: %s", cur.Error)
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for RetryTask recovery: %+v", mgr.GetTask(taskID))
}

func TestUpdateSettingsDrainsPausedBTLastDoneAndSerializesProxy(t *testing.T) {
	// R10-04: Even if a BT task was already paused and deleted from m.running just before
	// UpdateSettings changes ProxyURL, UpdateSettings must still wait for its exiting channel
	// (m.lastDone / m.btActiveDones) before releasing btProxyDraining, and concurrent
	// UpdateSettings calls must serialize cleanly without reverting ProxyURL.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	exitingBTDone := make(chan struct{})
	mgr.mu.Lock()
	mgr.tasks["bt-just-paused"] = &model.Task{
		ID:        "bt-just-paused",
		Type:      model.TaskTypeBT,
		Status:    model.StatusPaused,
		URL:       "magnet:?xt=urn:btih:3333333333333333333333333333333333333333",
		SaveDir:   t.TempDir(),
		CreatedAt: time.Now().Add(-2 * time.Second),
	}
	// Present in lastDone & btActiveDones, but NOT in m.running (simulating post-PauseTask unwind)
	mgr.lastDone["bt-just-paused"] = exitingBTDone
	mgr.btActiveDones[exitingBTDone] = struct{}{}
	mgr.tasks["bt-waiting"] = &model.Task{
		ID:        "bt-waiting",
		Type:      model.TaskTypeBT,
		Status:    model.StatusQueued,
		URL:       "magnet:?xt=urn:btih:4444444444444444444444444444444444444444",
		SaveDir:   t.TempDir(),
		CreatedAt: time.Now().Add(-1 * time.Second),
	}
	mgr.mu.Unlock()

	proxyDone := make(chan error, 1)
	go func() {
		s := mgr.GetSettings()
		s.ProxyURL = "http://127.0.0.1:7890"
		_, uerr := mgr.UpdateSettings(s)
		proxyDone <- uerr
	}()

	// Wait until btProxyDraining is raised
	waitDrain := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDrain) {
		mgr.mu.RLock()
		d := mgr.btProxyDraining
		mgr.mu.RUnlock()
		if d > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mgr.mu.RLock()
	draining := mgr.btProxyDraining
	mgr.mu.RUnlock()
	if draining == 0 {
		t.Fatal("expected btProxyDraining > 0 while waiting on paused BT task's lastDone channel")
	}

	// Ensure scheduleNext() skips bt-waiting while exitingBTDone is still open
	mgr.scheduleNext()
	mgr.mu.RLock()
	_, queuedDispatched := mgr.running["bt-waiting"]
	mgr.mu.RUnlock()
	if queuedDispatched {
		t.Fatal("bt-waiting was dispatched while paused BT worker was still unwinding")
	}

	// Release exitingBTDone and verify UpdateSettings finishes
	close(exitingBTDone)
	mgr.mu.Lock()
	delete(mgr.btActiveDones, exitingBTDone)
	delete(mgr.lastDone, "bt-just-paused")
	mgr.mu.Unlock()

	select {
	case uerr := <-proxyDone:
		if uerr != nil {
			t.Fatalf("UpdateSettings proxy change failed: %v", uerr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UpdateSettings after exitingBTDone closed")
	}

	// Concurrent UpdateSettings (theme toggle vs proxy switch) must keep memory & BoltDB identical
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cur := mgr.GetSettings()
			if idx%2 == 0 {
				cur.Theme = "light"
			} else {
				cur.Theme = "dark"
			}
			_, _ = mgr.UpdateSettings(cur)
		}(i)
	}
	wg.Wait()

	memSettings := mgr.GetSettings()
	dbSettings, err := st.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if memSettings.Theme != dbSettings.Theme || memSettings.ProxyURL != dbSettings.ProxyURL {
		t.Fatalf("settings desynced between memory (%+v) and BoltDB (%+v)", memSettings, dbSettings)
	}
}

func TestBTSeedingDoesNotStarveQueuedDownloadsAndBatchOptions(t *testing.T) {
	// R11-04: A BT task in StatusSeeding must NOT consume a MaxConcurrentTasks download slot.
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	s := mgr.GetSettings()
	s.MaxConcurrentTasks = 1
	if _, err := mgr.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("HELLO-NOT-STARVED"))
	}))
	defer httpSrv.Close()

	seedingDone := make(chan struct{})
	defer close(seedingDone)
	mgr.mu.Lock()
	mgr.tasks["bt-seeding-1"] = &model.Task{
		ID: "bt-seeding-1", Type: model.TaskTypeBT, Status: model.StatusSeeding,
		URL: "magnet:?xt=urn:btih:5555555555555555555555555555555555555555", SaveDir: t.TempDir(),
	}
	mgr.running["bt-seeding-1"] = &runningTask{runID: 1, cancel: func() {}, done: seedingDone}
	mgr.mu.Unlock()

	httpTask, err := mgr.AddTask(model.AddTaskRequest{
		URL: httpSrv.URL + "/hello.txt", Filename: "hello.txt", SaveDir: t.TempDir(), Connections: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	completed := false
	for time.Now().Before(deadline) {
		cur := mgr.GetTask(httpTask.ID)
		if cur != nil && cur.Status == model.StatusCompleted {
			completed = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !completed {
		t.Fatalf("queued HTTP download was starved by StatusSeeding BT task! state=%+v", mgr.GetTask(httpTask.ID))
	}

	// R11-09: AddBatchWithOptions must honor speedLimit and autoStart=false, and HLS task must honor task.Connections.
	batchTasks, err := mgr.AddBatchWithOptions(
		"https://example.com/a_[1-2].zip",
		t.TempDir(),
		4,
		512*1024,
		false,
	)
	if err != nil || len(batchTasks) != 2 {
		t.Fatalf("AddBatchWithOptions failed: len=%d err=%v", len(batchTasks), err)
	}
	for _, bt := range batchTasks {
		if bt.Status != model.StatusPaused || bt.SpeedLimit != 512*1024 || bt.Connections != 4 {
			t.Fatalf("batch task options not applied: status=%s speedLimit=%d conns=%d", bt.Status, bt.SpeedLimit, bt.Connections)
		}
	}

	autoStart := false
	hlsTask, err := mgr.AddTask(model.AddTaskRequest{
		URL: "https://example.com/stream.m3u8", SaveDir: t.TempDir(), Connections: 12, AutoStart: &autoStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.mu.Lock()
	ps := mgr.prepareTaskStartLocked(mgr.tasks[hlsTask.ID])
	delete(mgr.running, hlsTask.ID)
	delete(mgr.lastDone, hlsTask.ID)
	mgr.mu.Unlock()
	if ps.hlsConc != 12 {
		t.Fatalf("expected HLS task concurrency 12 from task.Connections, got %d", ps.hlsConc)
	}
}

func TestAddTaskUsesServerContentDispositionAndPreservesCustomFilename(t *testing.T) {
	// R12-01: AddTask with empty req.Filename against a dynamic URL like /download.php?id=7
	// must adopt the server's Content-Disposition filename instead of keeping "download.php",
	// while explicit user-provided req.Filename must be preserved.
	payload := []byte("SERVER-CONTENT-DISPOSITION-PAYLOAD")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="ServerNamed.zip"`)
		http.ServeContent(w, r, "ServerNamed.zip", time.Now().Add(-time.Hour), bytes.NewReader(payload))
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	dlDir := t.TempDir()

	// Case 1: Empty req.Filename -> adopts ServerNamed.zip
	autoTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:     srv.URL + "/download.php?id=7",
		SaveDir: dlDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if autoTask.CustomFilename {
		t.Fatal("expected CustomFilename=false when req.Filename is empty")
	}

	// Case 2: Explicit req.Filename -> preserves UserChosen.zip
	customTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:      srv.URL + "/download.php?id=7",
		Filename: "UserChosen.zip",
		SaveDir:  dlDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !customTask.CustomFilename {
		t.Fatal("expected CustomFilename=true when req.Filename is provided")
	}

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		t1 := mgr.GetTask(autoTask.ID)
		t2 := mgr.GetTask(customTask.ID)
		if t1 != nil && t1.Status == model.StatusError {
			t.Fatalf("autoTask failed: %s", t1.Error)
		}
		if t2 != nil && t2.Status == model.StatusError {
			t.Fatalf("customTask failed: %s", t2.Error)
		}
		if t1 != nil && t1.Status == model.StatusCompleted && t2 != nil && t2.Status == model.StatusCompleted {
			if t1.Filename != "ServerNamed.zip" || filepath.Base(t1.FilePath) != "ServerNamed.zip" {
				t.Fatalf("expected autoTask saved as ServerNamed.zip, got filename=%q path=%q", t1.Filename, t1.FilePath)
			}
			if t2.Filename != "UserChosen.zip" || filepath.Base(t2.FilePath) != "UserChosen.zip" {
				t.Fatalf("expected customTask saved as UserChosen.zip, got filename=%q path=%q", t2.Filename, t2.FilePath)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for R12-01 manager tasks: auto=%+v custom=%+v", mgr.GetTask(autoTask.ID), mgr.GetTask(customTask.ID))
}

func TestManagerGlobalDeferredAutoCategorizeRefererAndLazyTorrent(t *testing.T) {
	// 1. Deferred AutoCategorize: dynamic /download.php?id=99 serving Content-Disposition Bundle.zip
	// must land inside <DefaultSaveDir>/archive/Bundle.zip (not /other/).
	payload := []byte("DEFERRED-ARCHIVE-PAYLOAD")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="Bundle.zip"`)
		http.ServeContent(w, r, "Bundle.zip", time.Now().Add(-time.Hour), bytes.NewReader(payload))
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	baseDir := t.TempDir()
	s := mgr.GetSettings()
	s.DefaultSaveDir = baseDir
	s.AutoCategorize = true
	origToken := s.APIToken
	if _, err := mgr.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}

	// Confirm-mode header-only referer must back-populate task.Referer for NTFS MOTW
	task, err := mgr.AddTask(model.AddTaskRequest{
		URL:     srv.URL + "/download.php?id=99",
		SaveDir: "",
		Headers: map[string]string{"referer": "https://origin.example/page"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.Referer != "https://origin.example/page" {
		t.Fatalf("expected task.Referer back-populated from headers, got %q", task.Referer)
	}

	deadline := time.Now().Add(6 * time.Second)
	var completed *model.Task
	for time.Now().Before(deadline) {
		cur := mgr.GetTask(task.ID)
		if cur != nil && cur.Status == model.StatusError {
			t.Fatalf("deferred categorize task failed: %s", cur.Error)
		}
		if cur != nil && cur.Status == model.StatusCompleted {
			completed = cur
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if completed == nil {
		t.Fatalf("timed out waiting for deferred categorize task: %+v", mgr.GetTask(task.ID))
	}
	wantDir := filepath.Join(baseDir, "archive")
	if filepath.Clean(filepath.Dir(completed.FilePath)) != filepath.Clean(wantDir) {
		t.Fatalf("expected file routed to %q, got %q", wantDir, completed.FilePath)
	}

	// 2. SetTheme must never rotate APIToken or clobber other settings.
	themed, err := mgr.SetTheme("light")
	if err != nil || themed.Theme != "light" || themed.APIToken != origToken || !themed.AutoCategorize {
		t.Fatalf("SetTheme mutated unexpected fields: %+v err=%v", themed, err)
	}

	// 3. Lazy TorrentData: AddTask persists TorrentData in BoltDB while keeping RAM copy nil.
	autoStart := false
	rawTorrent := "d8:announce4:test4:infod6:lengthi1e4:name8:test.bin12:piece lengthi16384e6:pieces20:01234567890123456789ee"
	btTask, err := mgr.AddTask(model.AddTaskRequest{
		TorrentBase64: base64.StdEncoding.EncodeToString([]byte(rawTorrent)),
		Filename:      "lazy.torrent",
		AutoStart:     &autoStart,
	})
	if err != nil {
		t.Fatalf("AddTask torrent failed: %v", err)
	}
	mgr.mu.RLock()
	inMemLen := len(mgr.tasks[btTask.ID].TorrentData)
	mgr.mu.RUnlock()
	if inMemLen != 0 {
		t.Fatalf("expected in-memory TorrentData nil to avoid clone storms, got %d bytes", inMemLen)
	}
	storedBytes, err := st.LoadTorrentData(btTask.ID)
	if err != nil || string(storedBytes) != rawTorrent {
		t.Fatalf("expected lazy TorrentData persisted in BoltDB, got %q err=%v", string(storedBytes), err)
	}
}

func TestRound13ManagerPersistenceOrderShutdownAndHLSReset(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	baseDir := t.TempDir()
	s := mgr.GetSettings()
	s.DefaultSaveDir = baseDir
	s.AutoCategorize = true
	if _, err := mgr.UpdateSettings(s); err != nil {
		t.Fatal(err)
	}

	// R13-14: Completed HLS task with AutoCategorize=true must keep <BaseSaveDir>/video on RetryTask
	// and clear FinalURL when URL is non-empty.
	now := time.Now()
	hlsDir := filepath.Join(baseDir, "video")
	hlsTask := &model.Task{
		ID:             "r13-hls-cat",
		Type:           model.TaskTypeHLS,
		Status:         model.StatusCompleted,
		URL:            "https://gateway.example/live.m3u8",
		FinalURL:       "https://cdn-expired.example/live.m3u8?sig=old",
		Filename:       "clip.mp4",
		AutoCategorize: true,
		BaseSaveDir:    baseDir,
		SaveDir:        hlsDir,
		FilePath:       filepath.Join(hlsDir, "clip.mp4"),
		CompletedAt:    &now,
	}
	// R13-14: Requeued completed BT task (StatusQueued + CompletedAt != nil) paused must return to StatusCompleted.
	btSeed := &model.Task{
		ID:          "r13-bt-requeue-seed",
		Type:        model.TaskTypeBT,
		Status:      model.StatusQueued,
		URL:         "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Filename:    "seed.iso",
		SaveDir:     baseDir,
		CompletedAt: &now,
	}

	mgr.mu.Lock()
	mgr.tasks[hlsTask.ID] = hlsTask
	mgr.taskRev[hlsTask.ID] = 1
	mgr.tasks[btSeed.ID] = btSeed
	mgr.taskRev[btSeed.ID] = 1
	prevMax := mgr.settings.MaxConcurrentTasks
	mgr.settings.MaxConcurrentTasks = 1
	mgr.running["slot-block"] = &runningTask{runID: 9999, cancel: func() {}, done: make(chan struct{})}
	mgr.mu.Unlock()

	if err := mgr.RetryTask(hlsTask.ID); err != nil {
		t.Fatalf("RetryTask on completed HLS failed: %v", err)
	}
	afterHLS := mgr.GetTask(hlsTask.ID)
	if filepath.Clean(afterHLS.SaveDir) != filepath.Clean(hlsDir) {
		t.Fatalf("expected AutoCategorize HLS SaveDir preserved as %q, got %q", hlsDir, afterHLS.SaveDir)
	}
	if !afterHLS.CleanHLSOnStart || afterHLS.StaleHLSDir == "" {
		t.Fatalf("expected CleanHLSOnStart and StaleHLSDir set, got %+v", afterHLS)
	}

	if err := mgr.PauseTask(btSeed.ID); err != nil {
		t.Fatalf("PauseTask on completed queued BT task failed: %v", err)
	}
	if got := mgr.GetTask(btSeed.ID); got == nil || got.Status != model.StatusCompleted {
		t.Fatalf("expected PauseTask on completed queued BT task to become StatusCompleted, got %+v", got)
	}

	// R13-06: BT piece cleanup scheduled by RetryTask must execute inside runTaskWorker even if canceled immediately.
	btPiecesDir := filepath.Join(dataDir, "bt-pieces", "r13-bt-requeue-seed")
	if err := os.MkdirAll(btPiecesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(btPiecesDir, "piece.db"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RetryTask(btSeed.ID); err != nil {
		t.Fatalf("RetryTask on BT task failed: %v", err)
	}
	afterBT := mgr.GetTask(btSeed.ID)
	if !afterBT.CleanBTPiecesOnStart {
		t.Fatal("expected CleanBTPiecesOnStart set on completed BT RetryTask")
	}

	// Unblock concurrency slot and pause hlsTask via PauseTask so revision bumps and it does not hit network.
	mgr.mu.Lock()
	mgr.settings.MaxConcurrentTasks = prevMax
	delete(mgr.running, "slot-block")
	mgr.mu.Unlock()
	if err := mgr.PauseTask(hlsTask.ID); err != nil {
		t.Fatalf("PauseTask on hlsTask failed: %v", err)
	}

	// Dispatch worker with already-canceled context via prepareTaskStartLocked + runTaskWorker
	mgr.mu.Lock()
	ps := mgr.prepareTaskStartLocked(mgr.tasks[btSeed.ID])
	mgr.wg.Add(1)
	ps.rt.cancel()
	mgr.mu.Unlock()
	mgr.runTaskWorker(ps)

	if _, err := os.Stat(btPiecesDir); !os.IsNotExist(err) {
		t.Fatalf("expected bt-pieces dir cleaned even when worker ctx canceled early, stat err=%v", err)
	}

	// R13-04: Verify monotonic persisted state in BoltDB reflects latest StatusPaused/StatusCompleted
	mgr.persistTaskSnapshot(hlsTask.ID)
	loaded, err := st.LoadTasksMetadata()
	if err != nil {
		t.Fatal(err)
	}
	foundHLS := false
	for _, lt := range loaded {
		if lt.ID == hlsTask.ID {
			foundHLS = true
			if lt.Status != model.StatusPaused {
				t.Fatalf("expected persisted status paused, got %s", lt.Status)
			}
		}
	}
	if !foundHLS {
		t.Fatal("expected hlsTask persisted in BoltDB")
	}

	// R13-07: After Shutdown(), mutators must return context.Canceled cleanly instead of hitting closed BoltDB.
	mgr.Shutdown()
	if _, err := mgr.SetTheme("light"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SetTheme after Shutdown, got %v", err)
	}
	if _, err := mgr.SetAllowedExtensionID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SetAllowedExtensionID after Shutdown, got %v", err)
	}
	if _, err := mgr.RegenerateAPIToken(); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from RegenerateAPIToken after Shutdown, got %v", err)
	}
	if err := mgr.RetryTask(hlsTask.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from RetryTask after Shutdown, got %v", err)
	}
	if err := mgr.DeleteTask(hlsTask.ID, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from DeleteTask after Shutdown, got %v", err)
	}
}

func TestRound14ShutdownPersistsFinalOffsetsDeleteWaitAndTypeValidation(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}

	// R14-15: Cross-type payload smuggling and invalid BT inputs must be rejected by AddTask.
	rawTorrent := "d8:announce4:test4:infod6:lengthi1e4:name8:test.bin12:piece lengthi16384e6:pieces20:01234567890123456789ee"
	b64Torrent := base64.StdEncoding.EncodeToString([]byte(rawTorrent))
	if _, err := mgr.AddTask(model.AddTaskRequest{
		Type:          model.TaskTypeHTTP,
		TorrentBase64: b64Torrent,
	}); err == nil {
		t.Fatal("expected AddTask to reject torrentBase64 with type=http")
	}
	for _, badBT := range []model.AddTaskRequest{
		{Type: model.TaskTypeBT, URL: "https://example.com/not-a-magnet.bin"},
		{Type: model.TaskTypeBT, URL: "magnet:?dn=missing_xt"},
		{Type: model.TaskTypeBT, TorrentBase64: base64.StdEncoding.EncodeToString([]byte("not-bencode"))},
		{Type: model.TaskTypeBT, TorrentBase64: base64.StdEncoding.EncodeToString([]byte("d8:announce4:teste"))},
	} {
		if _, err := mgr.AddTask(badBT); err == nil {
			t.Fatalf("expected AddTask to reject invalid BT request %+v", badBT)
		}
	}

	// R14-12 & Self-Audit Defect 4A: Hybrid dual-hash and BEP 52 truncated 40-hex v2 short-hash conflict detection.
	v1Hash := "0123456789abcdef0123456789abcdef01234567"
	v2Hash := "v2:" + strings.Repeat("a", 40) + strings.Repeat("b", 24)
	if !btHashesConflict(v1Hash, v2Hash, v2Hash, "") {
		t.Fatal("expected hybrid (v1, v2) task to conflict with v2-only magnet")
	}
	if !btHashesConflict("", v2Hash, strings.Repeat("a", 40), "") {
		t.Fatal("expected full v2 infohash to conflict with BEP 52 truncated 40-hex btih short hash")
	}

	// R14-05 & R14-14: Active HTTP task serving first chunk then blocking:
	// 1) DeleteTask on task A must wait for worker exit and clean its newly created .vdlpart file.
	// 2) Shutdown() on task B must persist the worker's final Downloaded checkpoint to BoltDB before store.Close().
	chunk := bytes.Repeat([]byte("Z"), 64*1024)
	firstChunkFlushedA := make(chan struct{})
	firstChunkFlushedB := make(chan struct{})
	var onceA, onceB sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", 512*1024))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", 512*1024))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(chunk)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if strings.Contains(r.URL.Path, "del.bin") {
			onceA.Do(func() { close(firstChunkFlushedA) })
		} else {
			onceB.Do(func() { close(firstChunkFlushedB) })
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	saveDir := t.TempDir()
	delTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:         srv.URL + "/del.bin",
		Filename:    "del.bin",
		SaveDir:     saveDir,
		Connections: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-firstChunkFlushedA
	time.Sleep(50 * time.Millisecond)
	if err := mgr.DeleteTask(delTask.ID, false); err != nil {
		t.Fatalf("DeleteTask on active download failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(saveDir, "del.bin.vdlpart")); !os.IsNotExist(err) {
		t.Fatalf("expected active .vdlpart removed after DeleteTask waited for worker, stat err=%v", err)
	}

	shutTask, err := mgr.AddTask(model.AddTaskRequest{
		URL:         srv.URL + "/shut.bin",
		Filename:    "shut.bin",
		SaveDir:     saveDir,
		Connections: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-firstChunkFlushedB
	time.Sleep(50 * time.Millisecond)

	// Shutdown must wait for worker's final OnPersist checkpoint BEFORE marking storeClosed / closing BoltDB!
	mgr.Shutdown()

	stReopen, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("reopen store after Shutdown: %v", err)
	}
	defer stReopen.Close()
	persisted, err := stReopen.LoadTasksMetadata()
	if err != nil {
		t.Fatal(err)
	}
	var gotShut *model.Task
	for _, pt := range persisted {
		if pt.ID == shutTask.ID {
			gotShut = pt
		}
	}
	if gotShut == nil || gotShut.Downloaded < int64(len(chunk)) || gotShut.Status != model.StatusPaused {
		t.Fatalf("expected Shutdown to persist final Downloaded>=%d and StatusPaused, got %+v", len(chunk), gotShut)
	}
}

func TestRound16NonHLSExtM3UDowngradeAndLargeBTFilesOmission(t *testing.T) {
	// R16-01: A regular HTTP resource whose line 1 is "#EXTM3U" followed by plain text (not a valid HLS playlist)
	// must downgrade back to TaskTypeHTTP in Manager.Probe AND download cleanly over HTTP in Manager.AddTask.
	nonHLSBody := []byte("#EXTM3U\nThis is plain documentation text, not a media playlist.\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/doc" {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(nonHLSBody)))
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(nonHLSBody)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	dlDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var updatedEvents []*model.Task
	var evMu sync.Mutex
	mgr, err := New(st, EventHandlers{
		OnTaskUpdated: func(task *model.Task) {
			evMu.Lock()
			updatedEvents = append(updatedEvents, task)
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	pr, err := mgr.Probe(context.Background(), srv.URL+"/doc", nil)
	if err != nil {
		t.Fatalf("Manager.Probe failed on non-HLS #EXTM3U doc: %v", err)
	}
	if pr.Type != model.TaskTypeHTTP {
		t.Fatalf("expected non-HLS #EXTM3U doc downgraded to TaskTypeHTTP, got %s", pr.Type)
	}

	task, err := mgr.AddTask(model.AddTaskRequest{
		URL:         srv.URL + "/doc",
		Filename:    "doc.txt",
		SaveDir:     dlDir,
		Connections: 1,
	})
	if err != nil {
		t.Fatalf("AddTask failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur := mgr.GetTask(task.ID)
		if cur != nil && (cur.Status == model.StatusCompleted || cur.Status == model.StatusError) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	doneTask := mgr.GetTask(task.ID)
	if doneTask == nil || doneTask.Status != model.StatusCompleted || doneTask.Type != model.TaskTypeHTTP {
		t.Fatalf("expected non-HLS #EXTM3U file to complete as HTTP, got %+v", doneTask)
	}
	gotBody, err := os.ReadFile(doneTask.FilePath)
	if err != nil || !bytes.Equal(gotBody, nonHLSBody) {
		t.Fatalf("downloaded HTTP file content mismatch: got %q err=%v", string(gotBody), err)
	}

	// R16-03: For large multi-file BT tasks (>200 files), intermediate ticks with FilesUpdated=false
	// must emit BTFilesOmitted=true (nil BTFiles) on OnTaskUpdated while preserving full BTFiles in Manager/GetTask.
	bigFiles := make([]model.BTFile, 250)
	for i := range bigFiles {
		bigFiles[i] = model.BTFile{Index: i, Path: fmt.Sprintf("dir/file_%03d.bin", i), Size: 1024, Selected: true}
	}
	btID := "r16-large-bt"
	mgr.mu.Lock()
	mgr.tasks[btID] = &model.Task{
		ID:        btID,
		Type:      model.TaskTypeBT,
		Status:    model.StatusActive,
		Filename:  "LargeTorrent",
		SaveDir:   dlDir,
		TotalSize: 250 * 1024,
	}
	mgr.running[btID] = &runningTask{runID: 99, epoch: 1, cancel: func() {}, lastPersist: time.Now()}
	mgr.resetEpoch[btID] = 1
	mgr.mu.Unlock()

	evMu.Lock()
	updatedEvents = nil
	evMu.Unlock()

	// Tick 1: initial metadata with FilesUpdated=true -> emits full 250 BTFiles.
	mgr.applyBTUpdate(btID, 99, 1, btengine.ProgressUpdate{
		TotalSize:    250 * 1024,
		Downloaded:   1024,
		Speed:        512,
		Files:        bigFiles,
		FilesUpdated: true,
	})
	// Tick 2: intermediate 500ms tick with FilesUpdated=false -> omits BTFiles on UI event.
	mgr.applyBTUpdate(btID, 99, 1, btengine.ProgressUpdate{
		TotalSize:    250 * 1024,
		Downloaded:   4096,
		Speed:        2048,
		FilesUpdated: false,
	})

	evMu.Lock()
	defer evMu.Unlock()
	if len(updatedEvents) != 2 {
		t.Fatalf("expected 2 BT update events, got %d", len(updatedEvents))
	}
	if len(updatedEvents[0].BTFiles) != 250 || updatedEvents[0].BTFilesOmitted {
		t.Fatalf("expected tick 1 to carry full 250 BTFiles with BTFilesOmitted=false, got len=%d omitted=%v", len(updatedEvents[0].BTFiles), updatedEvents[0].BTFilesOmitted)
	}
	if len(updatedEvents[1].BTFiles) != 0 || !updatedEvents[1].BTFilesOmitted {
		t.Fatalf("expected tick 2 to omit BTFiles with BTFilesOmitted=true, got len=%d omitted=%v", len(updatedEvents[1].BTFiles), updatedEvents[1].BTFilesOmitted)
	}
	storedBT := mgr.GetTask(btID)
	if storedBT == nil || len(storedBT.BTFiles) != 250 || storedBT.BTFilesOmitted {
		t.Fatalf("expected Manager.GetTask to retain all 250 BTFiles, got %+v", storedBT)
	}
}

func TestRound17ChunkedOversizedExtM3UDowngradesToHTTP(t *testing.T) {
	// R17-06: A chunked (unknown Content-Length) >16 MiB non-HLS file whose first line is "#EXTM3U"
	// hits HLS maxPlaylistBytes during magic-sniff validation and must downgrade cleanly to HTTP.
	chunk := bytes.Repeat([]byte("A"), 64*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("#EXTM3U\n"))
		// Write >16 MiB without Content-Length (chunked); stop early once client aborts connection.
		for i := 0; i < 260; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := New(st, EventHandlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()

	pr, err := mgr.Probe(context.Background(), srv.URL+"/chunked-dump", nil)
	if err != nil {
		t.Fatalf("Manager.Probe failed on chunked >16 MiB #EXTM3U stream: %v", err)
	}
	if pr.Type != model.TaskTypeHTTP {
		t.Fatalf("expected oversized chunked #EXTM3U stream downgraded to TaskTypeHTTP, got %s", pr.Type)
	}
}
