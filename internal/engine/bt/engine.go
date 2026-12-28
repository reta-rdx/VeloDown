package btengine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"

	"velodown/internal/model"
	"velodown/internal/util"
)

type ProgressUpdate struct {
	InfoHash    string
	Filename    string
	FilePath    string
	TotalSize   int64
	Downloaded  int64
	Uploaded    int64
	Speed       int64
	UploadSpeed int64
	ETA         int64
	Peers       int
	Seeds       int
	Ratio       float64
	Files       []model.BTFile
	Seeding     bool
}

type Callbacks struct {
	OnProgress func(update ProgressUpdate)
}

type Config struct {
	DataDir               string
	DownloadLimit         int64
	UploadLimit           int64
	DownloadLimiter       *rate.Limiter // optional shared global download limiter
	StopSeedingOnComplete bool
	SeedRatioLimit        float64
	DisableDHT            bool // primarily for isolated local unit tests
	ListenPort            int  // 0 = random
}

type Engine struct {
	mu             sync.Mutex
	cfg            Config
	client         *torrent.Client
	defaultStorage storage.ClientImplCloser
	dlLimit        *rate.Limiter
	ownsDlLimit    bool
	ulLimit        *rate.Limiter
	activeHashes   map[string]string // infoHash (hex) -> active taskID
}

func New(cfg Config) *Engine {
	dl := cfg.DownloadLimiter
	ownsDl := false
	if dl == nil {
		dl = rate.NewLimiter(rate.Inf, 1024*1024)
		ownsDl = true
	}
	ul := rate.NewLimiter(rate.Inf, 1024*1024)
	e := &Engine{
		cfg:          cfg,
		dlLimit:      dl,
		ownsDlLimit:  ownsDl,
		ulLimit:      ul,
		activeHashes: make(map[string]string),
	}
	e.SetRateLimits(cfg.DownloadLimit, cfg.UploadLimit)
	return e
}

func (e *Engine) SetRateLimits(downBytesPerSec, upBytesPerSec int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.DownloadLimit = downBytesPerSec
	e.cfg.UploadLimit = upBytesPerSec
	// Only mutate dlLimit when owned locally; shared global limiter is managed by SpeedLimiter.
	if e.ownsDlLimit {
		applyLimiter(e.dlLimit, downBytesPerSec)
	}
	applyLimiter(e.ulLimit, upBytesPerSec)
}

func (e *Engine) UpdateSeedingPolicy(stopOnComplete bool, ratioLimit float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.StopSeedingOnComplete = stopOnComplete
	e.cfg.SeedRatioLimit = ratioLimit
}

func applyLimiter(l *rate.Limiter, bytesPerSec int64) {
	if l == nil {
		return
	}
	if bytesPerSec <= 0 {
		l.SetLimit(rate.Inf)
		l.SetBurst(1024 * 1024)
		return
	}
	burst := int(bytesPerSec / 4)
	if burst < 64*1024 {
		burst = 64 * 1024
	}
	if burst > 4*1024*1024 {
		burst = 4 * 1024 * 1024
	}
	l.SetLimit(rate.Limit(bytesPerSec))
	l.SetBurst(burst)
}

// ExtractInfoHash extracts the lowercase hex infohash from raw torrent bytes or a magnet URI.
func ExtractInfoHash(rawURL string, torrentData []byte) string {
	if len(torrentData) > 0 {
		if mi, err := metainfo.Load(bytes.NewReader(torrentData)); err == nil {
			return strings.ToLower(mi.HashInfoBytes().HexString())
		}
	}
	trimmed := strings.TrimSpace(rawURL)
	if strings.HasPrefix(strings.ToLower(trimmed), "magnet:") {
		if spec, err := torrent.TorrentSpecFromMagnetUri(trimmed); err == nil {
			return strings.ToLower(spec.InfoHash.HexString())
		}
	}
	return ""
}

func isSafeTorrentPathComponent(comp string) bool {
	if comp == "" || comp == "." || comp == ".." {
		return false
	}
	if strings.ContainsAny(comp, "/\\\x00") {
		return false
	}
	if filepath.VolumeName(comp) != "" || strings.ContainsRune(comp, ':') {
		return false
	}
	return true
}

// validateTorrentPaths verifies that the torrent's root name and every contained file path
// stay strictly inside saveDir, preventing path traversal and unsafe deletion targets.
func validateTorrentPaths(saveDir string, info *metainfo.Info) (string, error) {
	if info == nil {
		return "", fmt.Errorf("torrent metadata is missing")
	}
	absSaveDir, err := filepath.Abs(filepath.Clean(saveDir))
	if err != nil {
		return "", fmt.Errorf("resolve save dir: %w", err)
	}

	rootName := info.BestName()
	if !isSafeTorrentPathComponent(rootName) {
		return "", fmt.Errorf("unsafe torrent root name: %q", rootName)
	}
	if info.Name != "" && !isSafeTorrentPathComponent(info.Name) {
		return "", fmt.Errorf("unsafe torrent name: %q", info.Name)
	}
	if info.NameUtf8 != "" && !isSafeTorrentPathComponent(info.NameUtf8) {
		return "", fmt.Errorf("unsafe torrent utf8 name: %q", info.NameUtf8)
	}

	targetPath := filepath.Join(absSaveDir, rootName)
	if !util.IsSafeSubPath(absSaveDir, targetPath) {
		return "", fmt.Errorf("torrent root escapes save directory: %q", rootName)
	}

	if info.IsDir() {
		for _, f := range info.UpvertedFiles() {
			for _, parts := range [][]string{f.Path, f.PathUtf8, f.BestPath()} {
				if len(parts) == 0 {
					continue
				}
				elems := make([]string, 0, len(parts)+2)
				elems = append(elems, absSaveDir, rootName)
				for _, part := range parts {
					if !isSafeTorrentPathComponent(part) {
						return "", fmt.Errorf("unsafe torrent file path component: %q", part)
					}
					elems = append(elems, part)
				}
				fullPath := filepath.Join(elems...)
				if !util.IsSafeSubPath(targetPath, fullPath) || !util.IsSafeSubPath(absSaveDir, fullPath) {
					return "", fmt.Errorf("torrent file escapes save directory: %q", strings.Join(parts, "/"))
				}
			}
		}
	}

	return targetPath, nil
}

func (e *Engine) ensureClient() (*torrent.Client, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client != nil {
		return e.client, nil
	}

	metaBase := filepath.Join(e.cfg.DataDir, "bt-client")
	if err := os.MkdirAll(metaBase, 0o755); err != nil {
		return nil, fmt.Errorf("create bt metadata dir: %w", err)
	}

	clientCfg := torrent.NewDefaultClientConfig()
	clientCfg.DataDir = metaBase
	clientCfg.ListenPort = e.cfg.ListenPort
	clientCfg.Seed = true
	clientCfg.NoDHT = e.cfg.DisableDHT
	clientCfg.DisableWebtorrent = true
	clientCfg.DownloadRateLimiter = e.dlLimit
	clientCfg.UploadRateLimiter = e.ulLimit

	// Pure-Go file storage with Bolt piece completion (zero CGO)
	pc, err := storage.NewBoltPieceCompletion(metaBase)
	var defStorage storage.ClientImplCloser
	if err == nil {
		defStorage = storage.NewFileOpts(storage.NewFileClientOpts{
			ClientBaseDir:   metaBase,
			PieceCompletion: pc,
			DisableMmap:     true,
			KeepFileModes:   true,
		})
		clientCfg.DefaultStorage = defStorage
	}

	cl, err := torrent.NewClient(clientCfg)
	if err != nil {
		if defStorage != nil {
			_ = defStorage.Close()
		}
		return nil, fmt.Errorf("init bittorrent client: %w", err)
	}
	e.client = cl
	e.defaultStorage = defStorage
	return cl, nil
}

func (e *Engine) Close() {
	e.mu.Lock()
	cl := e.client
	ds := e.defaultStorage
	e.client = nil
	e.defaultStorage = nil
	e.mu.Unlock()
	if cl != nil {
		cl.Close()
	}
	if ds != nil {
		_ = ds.Close()
	}
}

func (e *Engine) Download(ctx context.Context, task *model.Task, cb Callbacks) error {
	cl, err := e.ensureClient()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(task.SaveDir, 0o755); err != nil {
		return fmt.Errorf("create save dir: %w", err)
	}

	var spec *torrent.TorrentSpec
	if len(task.TorrentData) > 0 {
		mi, err := metainfo.Load(bytes.NewReader(task.TorrentData))
		if err != nil {
			return fmt.Errorf("parse .torrent file: %w", err)
		}
		if info, err := mi.UnmarshalInfo(); err == nil {
			if _, verr := validateTorrentPaths(task.SaveDir, &info); verr != nil {
				return verr
			}
		}
		spec, err = torrent.TorrentSpecFromMetaInfoErr(mi)
		if err != nil {
			return fmt.Errorf("build torrent spec: %w", err)
		}
	} else if task.URL != "" {
		spec, err = torrent.TorrentSpecFromMagnetUri(task.URL)
		if err != nil {
			return fmt.Errorf("parse magnet uri: %w", err)
		}
	} else {
		return fmt.Errorf("no magnet uri or torrent file provided")
	}

	infoHashHex := strings.ToLower(spec.InfoHash.HexString())
	if infoHashHex != "" {
		e.mu.Lock()
		if ownerID, busy := e.activeHashes[infoHashHex]; busy && ownerID != task.ID {
			e.mu.Unlock()
			return fmt.Errorf("duplicate BitTorrent infohash already active in another task (%s)", ownerID)
		}
		e.activeHashes[infoHashHex] = task.ID
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			if e.activeHashes[infoHashHex] == task.ID {
				delete(e.activeHashes, infoHashHex)
			}
			e.mu.Unlock()
		}()
	}

	// Dedicated per-task BoltDB piece completion inside DataDir so user's Downloads stays clean
	pcDir := filepath.Join(e.cfg.DataDir, "bt-pieces", task.ID)
	if err := os.MkdirAll(pcDir, 0o755); err != nil {
		return fmt.Errorf("create piece completion dir: %w", err)
	}
	pc, err := storage.NewBoltPieceCompletion(pcDir)
	if err != nil {
		return fmt.Errorf("open piece completion db: %w", err)
	}
	taskStorage := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   task.SaveDir,
		PieceCompletion: pc,
		DisableMmap:     true,
		KeepFileModes:   true,
	})
	defer taskStorage.Close()

	spec.Storage = taskStorage

	t, isNew, err := cl.AddTorrentSpec(spec)
	if err != nil {
		return fmt.Errorf("add torrent: %w", err)
	}
	if !isNew {
		return fmt.Errorf("torrent infohash is already active in client")
	}
	defer t.Drop()

	// Wait for torrent metadata (instant for .torrent, peer/DHT fetch for magnet)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.GotInfo():
	}

	info := t.Info()
	targetPath, err := validateTorrentPaths(task.SaveDir, info)
	if err != nil {
		return err
	}

	// Double-check every file exposed by torrent.Files() stays strictly within SaveDir
	absSaveDir, _ := filepath.Abs(filepath.Clean(task.SaveDir))
	for _, f := range t.Files() {
		relPath := filepath.FromSlash(f.DisplayPath())
		full := filepath.Join(absSaveDir, relPath)
		if !util.IsSafeSubPath(absSaveDir, full) {
			return fmt.Errorf("torrent file path escapes save directory: %q", f.DisplayPath())
		}
	}

	t.DownloadAll()

	displayName := util.SanitizeFilename(info.BestName())
	if displayName == "" {
		displayName = task.Filename
	}

	buildUpdate := func(dlSpeed, ulSpeed int64, seeding bool) ProgressUpdate {
		total := t.Length()
		completed := t.BytesCompleted()
		stats := t.Stats()
		uploaded := stats.BytesWrittenData.Int64()

		var eta int64 = -1
		if !seeding && total > 0 && dlSpeed > 0 {
			rem := total - completed
			if rem < 0 {
				rem = 0
			}
			eta = rem / dlSpeed
		}
		var ratio float64
		if total > 0 {
			ratio = float64(uploaded) / float64(total)
		}

		tFiles := t.Files()
		btFiles := make([]model.BTFile, 0, len(tFiles))
		for i, f := range tFiles {
			btFiles = append(btFiles, model.BTFile{
				Index:      i,
				Path:       f.DisplayPath(),
				Size:       f.Length(),
				Downloaded: f.BytesCompleted(),
				Selected:   true,
			})
		}

		return ProgressUpdate{
			InfoHash:    strings.ToLower(t.InfoHash().HexString()),
			Filename:    displayName,
			FilePath:    targetPath,
			TotalSize:   total,
			Downloaded:  completed,
			Uploaded:    uploaded,
			Speed:       dlSpeed,
			UploadSpeed: ulSpeed,
			ETA:         eta,
			Peers:       stats.ActivePeers,
			Seeds:       stats.ConnectedSeeders,
			Ratio:       ratio,
			Files:       btFiles,
			Seeding:     seeding,
		}
	}

	if cb.OnProgress != nil {
		cb.OnProgress(buildUpdate(0, 0, false))
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	lastDl := t.BytesCompleted()
	initStats := t.Stats()
	lastUl := initStats.BytesWrittenData.Int64()
	lastTime := time.Now()
	motwWritten := false

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-ticker.C:
			dt := now.Sub(lastTime).Seconds()
			lastTime = now

			curDl := t.BytesCompleted()
			curStats := t.Stats()
			curUl := curStats.BytesWrittenData.Int64()
			var dlSpd, ulSpd int64
			if dt > 0 {
				if curDl >= lastDl {
					dlSpd = int64(float64(curDl-lastDl) / dt)
				}
				if curUl >= lastUl {
					ulSpd = int64(float64(curUl-lastUl) / dt)
				}
			}
			lastDl = curDl
			lastUl = curUl

			complete := t.Length() > 0 && curDl >= t.Length()
			e.mu.Lock()
			stopOnComplete := e.cfg.StopSeedingOnComplete
			ratioLimit := e.cfg.SeedRatioLimit
			e.mu.Unlock()

			if complete {
				if !motwWritten {
					motwWritten = true
					_ = util.WriteMarkOfTheWeb(targetPath, "", "")
				}
				upd := buildUpdate(0, ulSpd, !stopOnComplete)
				if stopOnComplete {
					if cb.OnProgress != nil {
						upd.Seeding = false
						upd.ETA = 0
						cb.OnProgress(upd)
					}
					return nil
				}
				if ratioLimit > 0 && upd.Ratio >= ratioLimit {
					if cb.OnProgress != nil {
						upd.Seeding = false
						upd.ETA = 0
						cb.OnProgress(upd)
					}
					return nil
				}
				if cb.OnProgress != nil {
					cb.OnProgress(upd)
				}
				continue
			}

			if cb.OnProgress != nil {
				cb.OnProgress(buildUpdate(dlSpd, ulSpd, false))
			}
		}
	}
}
