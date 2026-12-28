package manager

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"velodown/internal/config"
	"velodown/internal/engine"
	btengine "velodown/internal/engine/bt"
	hlsengine "velodown/internal/engine/hls"
	httpengine "velodown/internal/engine/http"
	"velodown/internal/model"
	"velodown/internal/store"
	"velodown/internal/util"
)

type EventHandlers struct {
	OnTaskAdded      func(task *model.Task)
	OnTaskUpdated    func(task *model.Task)
	OnTaskRemoved    func(id string)
	OnTaskCompleted  func(task *model.Task)
	OnStats          func(stats model.GlobalStats)
	OnIncomingPrompt func(prompt model.IncomingPrompt)
	OnSettingsSaved  func(settings model.Settings)
}

type runningTask struct {
	runID   uint64
	cancel  context.CancelFunc
	done    chan struct{}
	limiter *engine.SpeedLimiter
}

type Manager struct {
	mu        sync.RWMutex
	store     *store.Store
	settings  model.Settings
	tasks     map[string]*model.Task
	running   map[string]*runningTask
	lastDone  map[string]chan struct{}
	nextRunID uint64

	globalLimiter *engine.SpeedLimiter
	httpEngine    *httpengine.Engine
	hlsEngine     *hlsengine.Engine
	btEngine      *btengine.Engine

	handlers EventHandlers

	rootCtx    context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup
}

func New(st *store.Store, handlers EventHandlers) (*Manager, error) {
	settings, err := st.LoadSettings()
	if err != nil {
		settings = config.DefaultSettings()
	}

	globalLimiter := engine.NewSpeedLimiter(settings.GlobalSpeedLimit)
	rootCtx, rootCancel := context.WithCancel(context.Background())

	m := &Manager{
		store:         st,
		settings:      settings,
		tasks:         make(map[string]*model.Task),
		running:       make(map[string]*runningTask),
		lastDone:      make(map[string]chan struct{}),
		globalLimiter: globalLimiter,
		httpEngine:    httpengine.New(settings.ProxyURL, settings.UserAgent, globalLimiter),
		hlsEngine:     hlsengine.New(settings.ProxyURL, settings.UserAgent, settings.FFmpegPath, globalLimiter),
		btEngine: btengine.New(btengine.Config{
			DataDir:               st.DataDir(),
			DownloadLimit:         settings.GlobalSpeedLimit,
			UploadLimit:           settings.GlobalUploadLimit,
			DownloadLimiter:       globalLimiter.RateLimiter(),
			StopSeedingOnComplete: settings.StopSeedingOnComplete,
			SeedRatioLimit:        settings.SeedRatioLimit,
		}),
		handlers:   handlers,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
	}

	// Restore saved tasks; reset previously active/merging/seeding tasks to paused safely
	// and purge any sensitive credentials left on already-completed tasks.
	savedTasks, err := st.LoadTasks()
	if err == nil {
		for _, t := range savedTasks {
			dirty := false
			if t.Status == model.StatusActive || t.Status == model.StatusMerging || t.Status == model.StatusQueued || t.Status == model.StatusSeeding {
				t.Status = model.StatusPaused
				t.Speed = 0
				t.UploadSpeed = 0
				t.ActiveConns = 0
				t.ETA = -1
				dirty = true
			}
			if t.Status == model.StatusCompleted && len(t.Headers) > 0 {
				before := len(t.Headers)
				t.StripSensitiveHeaders()
				if len(t.Headers) != before {
					dirty = true
				}
			}
			if t.Type == model.TaskTypeBT && t.BTInfoHash == "" {
				if ih := btengine.ExtractInfoHash(t.URL, t.TorrentData); ih != "" {
					t.BTInfoHash = ih
					dirty = true
				}
			}
			if dirty {
				_ = st.SaveTask(t)
			}
			m.tasks[t.ID] = t
		}
	}

	m.writeBridgeInfo()

	// Start periodic global stats broadcaster
	m.wg.Add(1)
	go m.statsLoop()

	return m, nil
}

func (m *Manager) SetHandlers(h EventHandlers) {
	m.mu.Lock()
	m.handlers = h
	m.mu.Unlock()
}

func (m *Manager) DataDir() string {
	return m.store.DataDir()
}

func (m *Manager) Shutdown() {
	m.rootCancel()

	m.mu.Lock()
	for _, rt := range m.running {
		rt.cancel()
	}
	m.mu.Unlock()

	m.wg.Wait()
	m.btEngine.Close()
	_ = m.store.Close()
}

func (m *Manager) GetSettings() model.Settings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.settings
}

func (m *Manager) UpdateSettings(s model.Settings) (model.Settings, error) {
	s = config.Normalize(s)
	if err := m.store.SaveSettings(s); err != nil {
		return s, err
	}

	m.mu.Lock()
	m.settings = s
	m.globalLimiter.SetLimit(s.GlobalSpeedLimit)
	m.httpEngine.UpdateConfig(s.ProxyURL, s.UserAgent)
	m.hlsEngine.UpdateConfig(s.ProxyURL, s.UserAgent, s.FFmpegPath)
	m.btEngine.SetRateLimits(s.GlobalSpeedLimit, s.GlobalUploadLimit)
	m.btEngine.UpdateSeedingPolicy(s.StopSeedingOnComplete, s.SeedRatioLimit)
	onSaved := m.handlers.OnSettingsSaved
	m.mu.Unlock()

	m.writeBridgeInfo()
	m.scheduleNext()

	if onSaved != nil {
		onSaved(s)
	}
	return s, nil
}

// writeBridgeInfo persists lightweight non-locked port/token/exe metadata for Native Messaging Host.
func (m *Manager) writeBridgeInfo() {
	m.mu.RLock()
	s := m.settings
	m.mu.RUnlock()

	exePath, _ := os.Executable()
	payload := map[string]any{
		"port":    s.APIPort,
		"token":   s.APIToken,
		"exePath": exePath,
		"mode":    s.BrowserTakeoverMode,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(m.store.DataDir(), "bridge.json"), raw, 0o600)
}

func (m *Manager) Probe(ctx context.Context, rawURL string, headers map[string]string) (*model.ProbeResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("URL is empty")
	}
	tt := util.DetectTaskType(rawURL, "", false)
	switch tt {
	case model.TaskTypeBT:
		return &model.ProbeResult{
			URL:       rawURL,
			FinalURL:  rawURL,
			Type:      model.TaskTypeBT,
			Filename:  util.ParseMagnetDisplayName(rawURL),
			TotalSize: -1,
			Resumable: true,
		}, nil
	case model.TaskTypeHLS:
		return m.hlsEngine.Probe(ctx, rawURL, headers)
	default:
		probe, err := m.httpEngine.Probe(ctx, rawURL, headers)
		if err != nil {
			return nil, err
		}
		if probe.Type == model.TaskTypeHLS {
			scopedHeaders := httpengine.ScopeHeadersForRedirect(rawURL, probe.FinalURL, headers)
			if hlsProbe, herr := m.hlsEngine.Probe(ctx, probe.FinalURL, scopedHeaders); herr == nil {
				return hlsProbe, nil
			}
		}
		return probe, nil
	}
}

func (m *Manager) EmitIncomingPrompt(req model.AddTaskRequest, source string) model.IncomingPrompt {
	prompt := model.IncomingPrompt{
		PromptID: util.NewTaskID(),
		Request:  req,
		Source:   source,
	}
	m.mu.RLock()
	cb := m.handlers.OnIncomingPrompt
	m.mu.RUnlock()
	if cb != nil {
		cb(prompt)
	}
	return prompt
}

func (m *Manager) AddTask(req model.AddTaskRequest) (*model.Task, error) {
	var torrentBytes []byte
	if req.TorrentBase64 != "" {
		b64 := req.TorrentBase64
		if idx := strings.Index(b64, ","); idx >= 0 {
			b64 = b64[idx+1:]
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if err != nil {
			return nil, fmt.Errorf("invalid torrent base64: %w", err)
		}
		torrentBytes = decoded
	}

	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" && len(torrentBytes) == 0 {
		return nil, fmt.Errorf("URL or torrent file is required")
	}

	source := req.Source
	if source == "" {
		source = "manual"
	}

	// Only allow reading local .torrent paths for trusted local UI / CLI invocations.
	if len(torrentBytes) == 0 &&
		(source == "manual" || source == "cli") &&
		strings.HasSuffix(strings.ToLower(rawURL), ".torrent") &&
		!strings.HasPrefix(strings.ToLower(rawURL), "http") {
		if data, err := os.ReadFile(rawURL); err == nil {
			torrentBytes = data
			if req.Filename == "" {
				req.Filename = strings.TrimSuffix(filepath.Base(rawURL), filepath.Ext(rawURL))
			}
		}
	}

	taskType := req.Type
	if taskType == "" {
		taskType = util.DetectTaskType(rawURL, req.MimeType, len(torrentBytes) > 0)
	}

	m.mu.RLock()
	settings := m.settings
	m.mu.RUnlock()

	filename := strings.TrimSpace(req.Filename)
	if filename == "" {
		switch taskType {
		case model.TaskTypeBT:
			if strings.HasPrefix(strings.ToLower(rawURL), "magnet:") {
				filename = util.ParseMagnetDisplayName(rawURL)
			} else {
				filename = "Torrent_" + util.RandomHex(3)
			}
		case model.TaskTypeHLS:
			filename = util.FilenameFromHeadersOrURL("", rawURL, "video/mp4")
			ext := strings.ToLower(filepath.Ext(filename))
			if ext == ".m3u8" || ext == ".m3u" || ext == "" {
				stem := strings.TrimSuffix(filename, filepath.Ext(filename))
				if stem == "" || stem == "index" || stem == "playlist" || stem == "master" {
					stem = "video_" + util.RandomHex(3)
				}
				if settings.FFmpegPath != "" {
					filename = stem + ".mp4"
				} else {
					filename = stem + ".ts"
				}
			}
		default:
			filename = util.FilenameFromHeadersOrURL("", rawURL, req.MimeType)
		}
	} else {
		filename = util.SanitizeFilename(filename)
	}

	category := util.DetectCategory(filename, taskType)

	saveDir := strings.TrimSpace(req.SaveDir)
	if saveDir == "" {
		saveDir = settings.DefaultSaveDir
		if settings.AutoCategorize && category != "" {
			saveDir = filepath.Join(saveDir, category)
		}
	}

	conns := req.Connections
	if conns <= 0 {
		if taskType == model.TaskTypeHLS {
			conns = settings.HLSConcurrency
		} else {
			conns = settings.DefaultConnections
		}
	}

	headers := make(map[string]string)
	for k, v := range req.Headers {
		if strings.TrimSpace(k) != "" && v != "" {
			headers[k] = v
		}
	}
	if req.Referer != "" && headers["Referer"] == "" && headers["referer"] == "" {
		headers["Referer"] = req.Referer
	}

	autoStart := true
	if req.AutoStart != nil {
		autoStart = *req.AutoStart
	}

	now := time.Now()
	status := model.StatusPaused
	if autoStart {
		status = model.StatusQueued
	}

	totalSize := req.TotalSize
	if totalSize == 0 {
		totalSize = -1
	}

	var btInfoHash string
	if taskType == model.TaskTypeBT {
		btInfoHash = btengine.ExtractInfoHash(rawURL, torrentBytes)
	}

	task := &model.Task{
		ID:          util.NewTaskID(),
		Type:        taskType,
		Status:      status,
		URL:         rawURL,
		FinalURL:    rawURL,
		Filename:    filename,
		SaveDir:     saveDir,
		MimeType:    req.MimeType,
		Headers:     headers,
		Referer:     req.Referer,
		Category:    category,
		Source:      source,
		TotalSize:   totalSize,
		ETA:         -1,
		Connections: conns,
		BTInfoHash:  btInfoHash,
		SpeedLimit:  req.SpeedLimit,
		TorrentData: torrentBytes,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	m.mu.Lock()
	if taskType == model.TaskTypeBT && btInfoHash != "" {
		for _, existing := range m.tasks {
			if existing.Status == model.StatusTrashed {
				continue
			}
			if existing.Type == model.TaskTypeBT && strings.EqualFold(existing.BTInfoHash, btInfoHash) {
				existingName := existing.Filename
				m.mu.Unlock()
				return nil, fmt.Errorf("相同 InfoHash 的 BT/磁力任务已存在：%s", existingName)
			}
		}
	}
	if err := m.store.SaveTask(task); err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("save task: %w", err)
	}
	m.tasks[task.ID] = task
	onAdded := m.handlers.OnTaskAdded
	taskClone := task.Clone()
	m.mu.Unlock()

	if onAdded != nil {
		onAdded(taskClone)
	}

	if autoStart {
		m.scheduleNext()
	}

	return taskClone, nil
}

func (m *Manager) AddBatch(rawText, saveDir string, connections int) ([]*model.Task, error) {
	urls := util.ExpandBatchURLs(rawText)
	if len(urls) == 0 {
		return nil, fmt.Errorf("no valid HTTP/HTTPS/Magnet URLs found")
	}
	var added []*model.Task
	for _, u := range urls {
		t, err := m.AddTask(model.AddTaskRequest{
			URL:         u,
			SaveDir:     saveDir,
			Connections: connections,
			Source:      "batch",
		})
		if err == nil {
			added = append(added, t)
		}
	}
	return added, nil
}

func (m *Manager) ListTasks() []*model.Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*model.Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, t.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

func (m *Manager) GetTask(id string) *model.Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if t, ok := m.tasks[id]; ok {
		return t.Clone()
	}
	return nil
}

func (m *Manager) GetStats() model.GlobalStats {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var stats model.GlobalStats
	stats.Timestamp = time.Now().UnixMilli()
	for _, t := range m.tasks {
		if t.Status == model.StatusTrashed {
			continue
		}
		stats.TotalCount++
		switch t.Status {
		case model.StatusActive, model.StatusMerging, model.StatusSeeding:
			stats.ActiveCount++
			stats.DownloadSpeed += t.Speed
			stats.UploadSpeed += t.UploadSpeed
		case model.StatusQueued:
			stats.QueuedCount++
		case model.StatusCompleted:
			stats.CompletedCount++
		}
	}
	return stats
}

func (m *Manager) PauseTask(id string) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if rt, running := m.running[id]; running {
		rt.cancel()
		delete(m.running, id)
	}
	if t.Status == model.StatusActive || t.Status == model.StatusQueued || t.Status == model.StatusMerging || t.Status == model.StatusSeeding {
		t.Status = model.StatusPaused
		t.Speed = 0
		t.UploadSpeed = 0
		t.ActiveConns = 0
		t.ETA = -1
		t.UpdatedAt = time.Now()
		_ = m.store.SaveTask(t)
	}
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
	m.scheduleNext()
	return nil
}

func (m *Manager) ResumeTask(id string) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if t.Status == model.StatusCompleted || t.Status == model.StatusActive || t.Status == model.StatusQueued || t.Status == model.StatusTrashed {
		m.mu.Unlock()
		return nil
	}
	t.Status = model.StatusQueued
	t.Error = ""
	t.UpdatedAt = time.Now()
	_ = m.store.SaveTask(t)
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
	m.scheduleNext()
	return nil
}

func (m *Manager) RetryTask(id string) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if rt, running := m.running[id]; running {
		rt.cancel()
		delete(m.running, id)
	}
	t.Error = ""
	t.Status = model.StatusQueued
	t.Speed = 0
	t.UploadSpeed = 0
	t.ActiveConns = 0
	t.ETA = -1
	t.UpdatedAt = time.Now()
	_ = m.store.SaveTask(t)
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
	m.scheduleNext()
	return nil
}

func (m *Manager) PauseAll() {
	m.mu.RLock()
	var ids []string
	for id, t := range m.tasks {
		if t.Status == model.StatusActive || t.Status == model.StatusQueued || t.Status == model.StatusSeeding {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()
	for _, id := range ids {
		_ = m.PauseTask(id)
	}
}

func (m *Manager) ResumeAll() {
	m.mu.RLock()
	var ids []string
	for id, t := range m.tasks {
		if t.Status == model.StatusPaused || t.Status == model.StatusError {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()
	for _, id := range ids {
		_ = m.ResumeTask(id)
	}
}

func (m *Manager) TrashTask(id string) error {
	_ = m.PauseTask(id)
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	t.Status = model.StatusTrashed
	t.UpdatedAt = time.Now()
	_ = m.store.SaveTask(t)
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
	return nil
}

func (m *Manager) RestoreTask(id string) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if t.Status != model.StatusTrashed {
		m.mu.Unlock()
		return nil
	}
	if t.Type == model.TaskTypeBT && t.BTInfoHash != "" {
		for otherID, existing := range m.tasks {
			if otherID == id || existing.Status == model.StatusTrashed {
				continue
			}
			if existing.Type == model.TaskTypeBT && strings.EqualFold(existing.BTInfoHash, t.BTInfoHash) {
				existingName := existing.Filename
				m.mu.Unlock()
				return fmt.Errorf("无法还原：相同 InfoHash 的任务已存在（%s）", existingName)
			}
		}
	}
	if t.CompletedAt != nil {
		t.Status = model.StatusCompleted
	} else {
		t.Status = model.StatusPaused
	}
	t.UpdatedAt = time.Now()
	_ = m.store.SaveTask(t)
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
	return nil
}

func (m *Manager) DeleteTask(id string, deleteFiles bool) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return nil
	}
	var waitDone chan struct{}
	if rt, running := m.running[id]; running {
		rt.cancel()
		delete(m.running, id)
		waitDone = rt.done
	} else if d, exists := m.lastDone[id]; exists {
		waitDone = d
	}
	filePath := t.FilePath
	saveDir := t.SaveDir
	delete(m.tasks, id)
	delete(m.lastDone, id)
	onRem := m.handlers.OnTaskRemoved
	m.mu.Unlock()

	// Wait outside the lock until any active download goroutine has exited and closed all
	// file / BoltDB handles so Windows file removal succeeds and stale writes cannot occur.
	if waitDone != nil {
		<-waitDone
	}

	_ = m.store.DeleteTask(id)

	// Always clean temp artifacts safely within strict directory bounds.
	if util.IsSafeSubPath(saveDir, filePath) {
		_ = os.Remove(filePath + ".vdlpart")
		if deleteFiles {
			_ = os.RemoveAll(filePath)
		}
	}
	if saveDir != "" {
		hlsTmp := filepath.Join(saveDir, ".vdl_hls_"+id)
		if util.IsSafeSubPath(saveDir, hlsTmp) {
			_ = os.RemoveAll(hlsTmp)
		}
	}
	btPiecesBase := filepath.Join(m.store.DataDir(), "bt-pieces")
	btPieceDir := filepath.Join(btPiecesBase, id)
	if util.IsSafeSubPath(btPiecesBase, btPieceDir) {
		_ = os.RemoveAll(btPieceDir)
	}

	if onRem != nil {
		onRem(id)
	}
	m.scheduleNext()
	return nil
}

func (m *Manager) ClearCompleted() {
	m.mu.RLock()
	var ids []string
	for id, t := range m.tasks {
		if t.Status == model.StatusCompleted {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()
	for _, id := range ids {
		_ = m.DeleteTask(id, false)
	}
}

func (m *Manager) EmptyTrash(deleteFiles bool) {
	m.mu.RLock()
	var ids []string
	for id, t := range m.tasks {
		if t.Status == model.StatusTrashed {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()
	for _, id := range ids {
		_ = m.DeleteTask(id, deleteFiles)
	}
}

func (m *Manager) scheduleNext() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.rootCtx.Err() != nil {
		return
	}

	maxConc := m.settings.MaxConcurrentTasks
	if maxConc < 1 {
		maxConc = 1
	}

	// Collect queued tasks oldest-first
	var queued []*model.Task
	for _, t := range m.tasks {
		if t.Status == model.StatusQueued {
			queued = append(queued, t)
		}
	}
	sort.Slice(queued, func(i, j int) bool {
		return queued[i].CreatedAt.Before(queued[j].CreatedAt)
	})

	for _, t := range queued {
		if len(m.running) >= maxConc {
			break
		}
		if _, exists := m.running[t.ID]; exists {
			continue
		}
		m.startTaskLocked(t)
	}
}

func (m *Manager) startTaskLocked(t *model.Task) {
	ctx, cancel := context.WithCancel(m.rootCtx)
	var taskLimiter *engine.SpeedLimiter
	if t.SpeedLimit > 0 {
		taskLimiter = engine.NewSpeedLimiter(t.SpeedLimit)
	}

	m.nextRunID++
	runID := m.nextRunID
	done := make(chan struct{})
	prevDone := m.lastDone[t.ID]
	m.lastDone[t.ID] = done

	t.Status = model.StatusActive
	t.Error = ""
	t.UpdatedAt = time.Now()
	_ = m.store.SaveTask(t)

	m.running[t.ID] = &runningTask{
		runID:   runID,
		cancel:  cancel,
		done:    done,
		limiter: taskLimiter,
	}
	taskID := t.ID
	initialCopy := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	hlsConc := m.settings.HLSConcurrency

	if onUpd != nil {
		go onUpd(initialCopy)
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			close(done)
			m.mu.Lock()
			if m.lastDone[taskID] == done {
				delete(m.lastDone, taskID)
			}
			m.mu.Unlock()
		}()

		// Serialize against any prior exiting goroutine for the same task ID so no two
		// goroutines ever concurrently write to the same .vdlpart / HLS dir / BT BoltDB.
		if prevDone != nil {
			<-prevDone
		}

		if ctx.Err() != nil {
			m.finishTask(taskID, runID, ctx.Err(), ctx.Err())
			return
		}

		// Reload latest task state after previous run flushed its final offsets/segments.
		m.mu.RLock()
		curTask, exists := m.tasks[taskID]
		rt := m.running[taskID]
		if !exists || rt == nil || rt.runID != runID {
			m.mu.RUnlock()
			return
		}
		taskCopy := curTask.Clone()
		m.mu.RUnlock()

		var runErr error

		switch taskCopy.Type {
		case model.TaskTypeBT:
			runErr = m.btEngine.Download(ctx, taskCopy, btengine.Callbacks{
				OnProgress: func(u btengine.ProgressUpdate) {
					m.applyBTUpdate(taskID, runID, u)
				},
			})
		case model.TaskTypeHLS:
			runErr = m.hlsEngine.Download(ctx, taskCopy, taskLimiter, hlsConc, hlsengine.Callbacks{
				OnProgress: func(u hlsengine.ProgressUpdate) {
					m.applyHLSUpdate(taskID, runID, u)
				},
			})
		default:
			runErr = m.httpEngine.Download(ctx, taskCopy, taskLimiter, httpengine.Callbacks{
				OnProgress: func(u httpengine.ProgressUpdate) {
					m.applyHTTPUpdate(taskID, runID, u, false)
				},
				OnPersist: func(u httpengine.ProgressUpdate) {
					m.applyHTTPUpdate(taskID, runID, u, true)
				},
			})
		}

		m.finishTask(taskID, runID, runErr, ctx.Err())
	}()
}

func (m *Manager) applyHTTPUpdate(id string, runID uint64, u httpengine.ProgressUpdate, persist bool) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	rt := m.running[id]
	isCurrent := rt != nil && rt.runID == runID
	if !isCurrent && !persist {
		m.mu.Unlock()
		return
	}

	t.TotalSize = u.TotalSize
	t.Downloaded = u.Downloaded
	t.Resumable = u.Resumable
	if u.FinalURL != "" {
		t.FinalURL = u.FinalURL
	}
	if u.FilePath != "" {
		t.FilePath = u.FilePath
	}
	if u.Filename != "" {
		t.Filename = u.Filename
		t.Category = util.DetectCategory(t.Filename, t.Type)
		if t.FilePath == "" && t.SaveDir != "" {
			t.FilePath = filepath.Join(t.SaveDir, t.Filename)
		}
	}
	if u.MimeType != "" {
		t.MimeType = u.MimeType
	}
	if len(u.Segments) > 0 {
		t.Segments = u.Segments
	}
	if isCurrent {
		t.Speed = u.Speed
		t.ETA = u.ETA
		t.ActiveConns = u.ActiveConns
	}
	t.UpdatedAt = time.Now()
	if persist {
		_ = m.store.SaveTask(t)
	}
	if !isCurrent {
		m.mu.Unlock()
		return
	}
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
}

func (m *Manager) applyHLSUpdate(id string, runID uint64, u hlsengine.ProgressUpdate) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	rt := m.running[id]
	if rt == nil || rt.runID != runID {
		m.mu.Unlock()
		return
	}
	t.HLSTotalSegments = u.TotalSegments
	t.HLSDoneSegments = u.DoneSegments
	t.Downloaded = u.Downloaded
	t.TotalSize = u.TotalSize
	t.Speed = u.Speed
	t.ETA = u.ETA
	t.ActiveConns = u.ActiveConns
	t.HLSEncrypted = u.Encrypted
	if u.Variant != "" {
		t.HLSVariant = u.Variant
	}
	if u.FilePath != "" {
		t.FilePath = u.FilePath
	}
	if u.Filename != "" {
		t.Filename = u.Filename
	}
	if u.Merging && t.Status == model.StatusActive {
		t.Status = model.StatusMerging
	}
	t.UpdatedAt = time.Now()
	_ = m.store.SaveTask(t)
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
}

func (m *Manager) applyBTUpdate(id string, runID uint64, u btengine.ProgressUpdate) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	rt := m.running[id]
	if rt == nil || rt.runID != runID {
		m.mu.Unlock()
		return
	}
	if u.InfoHash != "" {
		t.BTInfoHash = u.InfoHash
	}
	if u.Filename != "" {
		t.Filename = u.Filename
		t.Category = util.DetectCategory(t.Filename, t.Type)
	}
	if u.FilePath != "" {
		t.FilePath = u.FilePath
	}
	t.TotalSize = u.TotalSize
	t.Downloaded = u.Downloaded
	t.Uploaded = u.Uploaded
	t.Speed = u.Speed
	t.UploadSpeed = u.UploadSpeed
	t.ETA = u.ETA
	t.Peers = u.Peers
	t.Seeds = u.Seeds
	t.ActiveConns = u.Peers
	t.Ratio = u.Ratio
	t.BTFiles = u.Files
	if u.Seeding && t.Status == model.StatusActive {
		t.Status = model.StatusSeeding
	}
	t.UpdatedAt = time.Now()
	_ = m.store.SaveTask(t)
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
}

func (m *Manager) finishTask(id string, runID uint64, runErr error, ctxErr error) {
	m.mu.Lock()
	rt, active := m.running[id]
	if !active || rt.runID != runID {
		// This run was already paused, retried, superseded, or deleted.
		m.mu.Unlock()
		return
	}
	delete(m.running, id)

	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		m.scheduleNext()
		return
	}

	var completed bool
	if runErr == nil {
		now := time.Now()
		t.Status = model.StatusCompleted
		t.Speed = 0
		t.UploadSpeed = 0
		t.ActiveConns = 0
		t.ETA = 0
		t.Error = ""
		if t.TotalSize > 0 && t.Downloaded < t.TotalSize {
			t.Downloaded = t.TotalSize
		} else if t.TotalSize <= 0 && t.Downloaded > 0 {
			t.TotalSize = t.Downloaded
		}
		t.CompletedAt = &now
		t.UpdatedAt = now
		// Purge sensitive session credentials (e.g. Cookie, Authorization) once download completes.
		t.StripSensitiveHeaders()
		completed = true
	} else if errors.Is(runErr, context.Canceled) || ctxErr != nil {
		// Paused or shutting down — leave status as paused/trashed
		if t.Status != model.StatusTrashed {
			t.Status = model.StatusPaused
		}
		t.Speed = 0
		t.UploadSpeed = 0
		t.ActiveConns = 0
		t.ETA = -1
		t.UpdatedAt = time.Now()
	} else {
		t.Status = model.StatusError
		t.Error = runErr.Error()
		t.Speed = 0
		t.UploadSpeed = 0
		t.ActiveConns = 0
		t.ETA = -1
		t.UpdatedAt = time.Now()
	}

	_ = m.store.SaveTask(t)
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	onComp := m.handlers.OnTaskCompleted
	m.mu.Unlock()

	if onUpd != nil {
		onUpd(cp)
	}
	if completed && onComp != nil {
		onComp(cp)
	}

	m.scheduleNext()
}

func (m *Manager) statsLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(800 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-m.rootCtx.Done():
			return
		case <-ticker.C:
			stats := m.GetStats()
			m.mu.RLock()
			cb := m.handlers.OnStats
			m.mu.RUnlock()
			if cb != nil {
				cb(stats)
			}
		}
	}
}
