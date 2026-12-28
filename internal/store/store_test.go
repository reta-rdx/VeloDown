package store

import (
	"testing"
	"time"

	"velodown/internal/model"
)

func TestStoreCRUD(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	settings, err := st.LoadSettings()
	if err != nil {
		t.Fatalf("load settings: %v", err)
	}
	if settings.APIPort != 16888 || settings.APIToken == "" {
		t.Fatalf("unexpected default settings: %+v", settings)
	}

	task := &model.Task{
		ID:          "task-1",
		Type:        model.TaskTypeHTTP,
		Status:      model.StatusPaused,
		URL:         "https://example.com/test.zip",
		Filename:    "test.zip",
		TorrentData: []byte("dummy"),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	if err := st.SaveTask(task); err != nil {
		t.Fatalf("save task: %v", err)
	}

	tasks, err := st.LoadTasks()
	if err != nil || len(tasks) != 1 || tasks[0].ID != "task-1" || string(tasks[0].TorrentData) != "dummy" {
		t.Fatalf("load tasks mismatch: err=%v tasks=%+v", err, tasks)
	}

	if err := st.DeleteTask("task-1"); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	tasks, _ = st.LoadTasks()
	if len(tasks) != 0 {
		t.Fatalf("expected 0 tasks after delete, got %d", len(tasks))
	}
}
