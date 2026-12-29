package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"velodown/internal/config"
	"velodown/internal/model"
)

var (
	bucketTasks    = []byte("tasks")
	bucketTorrents = []byte("torrents")
	bucketSettings = []byte("settings")
	keySettings    = []byte("app_settings")
)

type Store struct {
	db      *bolt.DB
	dataDir string
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	dbPath := filepath.Join(dataDir, "velodown.db")
	db, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open bolt db: %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketTasks, bucketTorrents, bucketSettings} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init buckets: %w", err)
	}
	return &Store{db: db, dataDir: dataDir}, nil
}

func (s *Store) DataDir() string {
	return s.dataDir
}

func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) SaveTask(task *model.Task) error {
	if task == nil || task.ID == "" {
		return fmt.Errorf("invalid task")
	}
	cp := task.Clone()
	torrentData := cp.TorrentData
	cp.TorrentData = nil // stored in dedicated bucket to keep task JSON compact
	if cp.Type != model.TaskTypeBT {
		cp.HasTorrentData = false
		torrentData = nil
	} else if len(torrentData) > 0 {
		cp.HasTorrentData = true
	}

	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketTasks).Put([]byte(cp.ID), raw); err != nil {
			return err
		}
		tb := tx.Bucket(bucketTorrents)
		if len(torrentData) > 0 {
			return tb.Put([]byte(cp.ID), torrentData)
		}
		if cp.Type != model.TaskTypeBT || !cp.HasTorrentData {
			// Non-BT or magnet-only task overwrite: purge any stale .torrent blob under this ID (R14-15).
			_ = tb.Delete([]byte(cp.ID))
		}
		return nil
	})
}

func (s *Store) DeleteTask(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		_ = tx.Bucket(bucketTorrents).Delete([]byte(id))
		return tx.Bucket(bucketTasks).Delete([]byte(id))
	})
}

func (s *Store) LoadTasks() ([]*model.Task, error) {
	return s.loadTasks(true)
}

// LoadTasksMetadata loads all tasks without hydrating multi-megabyte TorrentData blobs into RAM.
// Call LoadTorrentData(id) lazily only when dispatching a BitTorrent task.
func (s *Store) LoadTasksMetadata() ([]*model.Task, error) {
	return s.loadTasks(false)
}

func (s *Store) LoadTorrentData(id string) ([]byte, error) {
	var data []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		if td := tx.Bucket(bucketTorrents).Get([]byte(id)); len(td) > 0 {
			data = append([]byte(nil), td...)
		}
		return nil
	})
	return data, err
}

func (s *Store) loadTasks(includeTorrentData bool) ([]*model.Task, error) {
	var tasks []*model.Task
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketTasks)
		tb := tx.Bucket(bucketTorrents)
		return b.ForEach(func(k, v []byte) error {
			var t model.Task
			if err := json.Unmarshal(v, &t); err != nil {
				return nil // skip corrupted entry instead of crashing startup
			}
			td := tb.Get(k)
			if t.Type == model.TaskTypeBT && len(td) > 0 {
				t.HasTorrentData = true
				if includeTorrentData {
					t.TorrentData = append([]byte(nil), td...)
				}
			}
			tasks = append(tasks, &t)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].CreatedAt.After(tasks[j].CreatedAt)
	})
	return tasks, nil
}

func (s *Store) LoadSettings() (model.Settings, error) {
	var settings model.Settings
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketSettings).Get(keySettings)
		if len(v) == 0 {
			return nil
		}
		found = true
		return json.Unmarshal(v, &settings)
	})
	if err != nil {
		return config.DefaultSettings(), err
	}
	if !found {
		def := config.DefaultSettings()
		_ = s.SaveSettings(def)
		return def, nil
	}
	hadToken := strings.TrimSpace(settings.APIToken) != ""
	normalized := config.Normalize(settings)
	// Persist repaired missing APIToken immediately so it never changes across restarts.
	if !hadToken && normalized.APIToken != "" {
		_ = s.SaveSettings(normalized)
	}
	return normalized, nil
}

func (s *Store) SaveSettings(settings model.Settings) error {
	settings = config.Normalize(settings)
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSettings).Put(keySettings, raw)
	})
}
