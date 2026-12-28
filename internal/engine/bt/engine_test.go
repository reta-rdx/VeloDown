package btengine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"velodown/internal/model"
)

func TestValidateTorrentPathsTraversal(t *testing.T) {
	saveDir := t.TempDir()

	badCases := []struct {
		name string
		info metainfo.Info
	}{
		{name: "empty name", info: metainfo.Info{Name: ""}},
		{name: "dot", info: metainfo.Info{Name: "."}},
		{name: "dotdot", info: metainfo.Info{Name: ".."}},
		{name: "slash escape", info: metainfo.Info{Name: "../escape.bin"}},
		{name: "backslash escape", info: metainfo.Info{Name: `..\escape.bin`}},
		{name: "utf8 escape", info: metainfo.Info{Name: "ok", NameUtf8: ".."}},
		{name: "drive colon", info: metainfo.Info{Name: "C:evil.exe"}},
		{
			name: "multi-file path traversal",
			info: metainfo.Info{
				Name: "legit-folder",
				Files: []metainfo.FileInfo{
					{Path: []string{"sub", "..", "..", "evil.exe"}},
				},
			},
		},
		{
			name: "multi-file utf8 path traversal",
			info: metainfo.Info{
				Name: "legit-folder",
				Files: []metainfo.FileInfo{
					{Path: []string{"ok.txt"}, PathUtf8: []string{"..", "evil.txt"}},
				},
			},
		},
	}

	for _, tc := range badCases {
		if _, err := validateTorrentPaths(saveDir, &tc.info); err == nil {
			t.Fatalf("expected error for malicious torrent metadata (%s), got nil", tc.name)
		}
	}

	goodInfo := metainfo.Info{
		Name: "Ubuntu-ISO",
		Files: []metainfo.FileInfo{
			{Path: []string{"subdir", "ubuntu.iso"}},
		},
	}
	target, err := validateTorrentPaths(saveDir, &goodInfo)
	if err != nil {
		t.Fatalf("expected valid torrent metadata to pass, got error: %v", err)
	}
	if !strings.HasSuffix(target, "Ubuntu-ISO") {
		t.Fatalf("unexpected validated target path: %q", target)
	}
}

func TestLocalBitTorrentDownload(t *testing.T) {
	seedDir := t.TempDir()
	leechDir := t.TempDir()
	dataDir := t.TempDir()

	// Create 256 KB random file to seed
	payload := make([]byte, 256*1024)
	_, _ = rand.Read(payload)
	expectedHash := sha256.Sum256(payload)
	seedFile := filepath.Join(seedDir, "sample.bin")
	if err := os.WriteFile(seedFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	// Build .torrent metainfo
	info := metainfo.Info{PieceLength: 32 * 1024}
	if err := info.BuildFromFilePath(seedFile); err != nil {
		t.Fatalf("build metainfo: %v", err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var torrentBuf bytes.Buffer
	if err := mi.Write(&torrentBuf); err != nil {
		t.Fatal(err)
	}

	// Start local seeder
	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = seedDir
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.DisableWebtorrent = true
	seedCfg.ListenPort = 0
	seedStorage := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: seedDir,
		DisableMmap:   true,
		KeepFileModes: true,
	})
	seedCfg.DefaultStorage = seedStorage
	seeder, err := torrent.NewClient(seedCfg)
	if err != nil {
		_ = seedStorage.Close()
		t.Fatalf("seeder client: %v", err)
	}
	defer func() {
		seeder.Close()
		_ = seedStorage.Close()
	}()

	seedTorrent, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatalf("add seed torrent: %v", err)
	}
	<-seedTorrent.GotInfo()

	// Start our BT engine pointing directly at local seeder via magnet + x.pe peer hint
	eng := New(Config{
		DataDir:               dataDir,
		StopSeedingOnComplete: true,
		DisableDHT:            true,
		ListenPort:            0,
	})
	defer eng.Close()

	seederPort := seeder.LocalPort()
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=sample.bin&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), seederPort)

	task := &model.Task{
		ID:       "bt-test-1",
		Type:     model.TaskTypeBT,
		URL:      magnet,
		Filename: "sample.bin",
		SaveDir:  leechDir,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var outPath string
	if err := eng.Download(ctx, task, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("BT download failed: %v", err)
	}

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read downloaded torrent file: %v", err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("BT downloaded file SHA-256 mismatch")
	}

	if runtime.GOOS == "windows" {
		if ads, err := os.ReadFile(outPath + ":Zone.Identifier"); err == nil {
			if !strings.Contains(string(ads), "ZoneId=3") {
				t.Fatalf("expected ZoneId=3 in BT MoTW ADS, got %q", string(ads))
			}
		}
	}
}
