package manager

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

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
