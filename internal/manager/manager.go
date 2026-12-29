package manager

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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

const (
	maxLocalTorrentBytes    = 16 * 1024 * 1024
	progressPersistInterval = 2500 * time.Millisecond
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
	runID       uint64
	epoch       uint64
	cancel      context.CancelFunc
	done        chan struct{}
	limiter     *engine.SpeedLimiter
	lastPersist time.Time
}

type pendingStart struct {
	taskID        string
	runID         uint64
	epoch         uint64
	ctx           context.Context
	done          chan struct{}
	prevDone      chan struct{}
	rt            *runningTask
	taskLimiter   *engine.SpeedLimiter
	hlsConc       int
	cleanHLS      bool
	cleanBT       bool
	stalePartPath string
	staleHLSDir   string
	saveDir       string
	baseSaveDir   string
	initialCopy   *model.Task
}

type Manager struct {
	settingsMu      sync.Mutex
	persistMu       sync.Mutex // serializes BoltDB SaveTask/DeleteTask outside m.mu (lock order: settingsMu -> persistMu -> mu)
	storeClosed     bool       // guarded by persistMu; set ONLY after wg.Wait() drains final worker checkpoints (R14-05)
	mu              sync.RWMutex
	closing         bool
	store           *store.Store
	settings        model.Settings
	tasks           map[string]*model.Task
	deleting        map[string]bool   // guarded by m.mu; hides in-flight DeleteTask while allowing final path flush (R14-14)
	taskRev         map[string]uint64 // guarded by m.mu; incremented on every persisted state mutation
	persistedRev    map[string]uint64 // guarded by m.persistMu; highest revision durably saved to BoltDB
	running         map[string]*runningTask
	lastDone        map[string]chan struct{}
	btActiveDones   map[chan struct{}]struct{}
	resetEpoch      map[string]uint64
	btProxyDraining int
	nextRunID       uint64

	// Optional hook injected by App to atomically bind/rollback the local HTTP API port
	// inside settingsMu during UpdateSettings.
	portApplier func(oldPort, newPort int, rollback bool) error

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
		deleting:      make(map[string]bool),
		taskRev:       make(map[string]uint64),
		persistedRev:  make(map[string]uint64),
		running:       make(map[string]*runningTask),
		lastDone:      make(map[string]chan struct{}),
		btActiveDones: make(map[chan struct{}]struct{}),
		resetEpoch:    make(map[string]uint64),
		globalLimiter: globalLimiter,
		httpEngine:    httpengine.New(settings.ProxyURL, settings.UserAgent, globalLimiter),
		hlsEngine:     hlsengine.New(settings.ProxyURL, settings.UserAgent, settings.FFmpegPath, globalLimiter),
		btEngine: btengine.New(btengine.Config{
			DataDir:               st.DataDir(),
			ProxyURL:              settings.ProxyURL,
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

	// Restore saved task metadata without holding 16 MB TorrentData blobs in RAM.
	savedTasks, err := st.LoadTasksMetadata()
	if err == nil {
		for _, t := range savedTasks {
			dirty := false
			if t.Status == model.StatusActive || t.Status == model.StatusMerging || t.Status == model.StatusQueued || t.Status == model.StatusSeeding {
				if t.CompletedAt != nil {
					t.Status = model.StatusCompleted
					resetTransientMetrics(t, true)
				} else {
					t.Status = model.StatusPaused
					resetTransientMetrics(t, false)
				}
				dirty = true
			}
			if t.Status == model.StatusCompleted && len(t.Headers) > 0 {
				before := len(t.Headers)
				t.StripSensitiveHeaders()
				if len(t.Headers) != before {
					dirty = true
				}
			}
			if t.Type == model.TaskTypeBT && (t.BTInfoHash == "" || (t.HasTorrentData && t.BTInfoHashV2 == "")) {
				td, _ := st.LoadTorrentData(t.ID)
				v1, v2 := btengine.ExtractInfoHashes(t.URL, td)
				primary := v1
				if primary == "" {
					primary = v2
				}
				if primary != "" && t.BTInfoHash == "" {
					t.BTInfoHash = primary
					dirty = true
				}
				if v2 != "" && t.BTInfoHashV2 == "" {
					t.BTInfoHashV2 = v2
					dirty = true
				}
			}
			if dirty {
				_ = st.SaveTask(t)
			}
			m.tasks[t.ID] = t
			m.taskRev[t.ID] = 1
			m.persistedRev[t.ID] = 1
		}
	}

	m.writeBridgeInfo()

	m.wg.Add(1)
	go m.statsLoop()

	return m, nil
}

// --- Centralized Task State Machine Helpers (Single Source of Truth) ---

func resetTransientMetrics(t *model.Task, completed bool) {
	t.Speed = 0
	t.UploadSpeed = 0
	t.ActiveConns = 0
	t.Peers = 0
	t.Seeds = 0
	if completed {
		t.ETA = 0
	} else {
		t.ETA = -1
	}
}

func expandBTHashTokens(hashes ...string) []string {
	var out []string
	for _, raw := range hashes {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			continue
		}
		out = append(out, h)
		// BEP 52: also match the truncated 20-byte (40-hex) short hash of a v2 SHA-256 infohash
		// against `xt=urn:btih:<first-40-hex-of-v2>` magnets so they cannot collide in cl.torrentsByShortHash.
		if strings.HasPrefix(h, "v2:") && len(h) == 3+64 {
			out = append(out, h[3:43])
		}
	}
	return out
}

func btHashesConflict(a1, a2, b1, b2 string) bool {
	aTokens := expandBTHashTokens(a1, a2)
	bTokens := expandBTHashTokens(b1, b2)
	for _, a := range aTokens {
		for _, b := range bTokens {
			if a == b {
				return true
			}
		}
	}
	return false
}

func isHTTPOrHTTPSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")
}

func resetForFreshStart(t *model.Task, clearFile bool) {
	wasIncomplete := t.CompletedAt == nil
	resetTransientMetrics(t, false)
	t.CompletedAt = nil
	t.RedirectTainted = false
	t.RedirectTaintLevel = 0
	t.TotalSize = -1
	t.Downloaded = 0
	t.Uploaded = 0
	t.Ratio = 0
	t.Segments = nil
	t.BTFiles = nil
	t.ETag = ""
	t.LastModified = ""
	t.Resumable = false
	t.HLSDoneSegments = 0
	t.HLSTotalSegments = 0
	t.HLSEncrypted = false
	t.HLSVariant = ""
	t.NeedsFullReset = false
	t.Error = ""
	if clearFile {
		if t.Type == model.TaskTypeHTTP && wasIncomplete && t.FilePath != "" {
			t.StalePartPath = t.FilePath
		}
		t.FilePath = ""
		if t.AutoCategorize && strings.TrimSpace(t.BaseSaveDir) != "" {
			if t.Type == model.TaskTypeHLS {
				t.SaveDir = filepath.Join(t.BaseSaveDir, "video")
			} else {
				t.SaveDir = t.BaseSaveDir
			}
		}
	}
}

// normalizeHeadersAndReferer deduplicates headers case-insensitively and guarantees bidirectional
// consistency between task.Referer and headers["Referer"] so MOTW ReferrerUrl is never dropped.
func normalizeHeadersAndReferer(rawHeaders map[string]string, rawReferer string) (map[string]string, string) {
	headers := make(map[string]string)
	seenLower := make(map[string]string)
	headerReferer := ""

	// Deterministic order when normalizing case-variant keys
	keys := make([]string, 0, len(rawHeaders))
	for k := range rawHeaders {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		cleanKey := strings.TrimSpace(k)
		val := strings.TrimSpace(rawHeaders[k])
		if cleanKey == "" || val == "" {
			continue
		}
		canonical := http.CanonicalHeaderKey(cleanKey)
		lower := strings.ToLower(cleanKey)
		if prevKey, dup := seenLower[lower]; dup {
			delete(headers, prevKey)
		}
		headers[canonical] = val
		seenLower[lower] = canonical
		if lower == "referer" {
			headerReferer = val
		}
	}

	effectiveReferer := strings.TrimSpace(rawReferer)
	if effectiveReferer == "" {
		effectiveReferer = headerReferer
	}
	if effectiveReferer != "" && headerReferer == "" {
		headers["Referer"] = effectiveReferer
	}
	return headers, effectiveReferer
}

// persistTaskSnapshot writes the latest monotonic task revision to BoltDB OUTSIDE m.mu while
// serializing writes via persistMu. Reading the newest state under persistMu guarantees out-of-order
// goroutines can never overwrite a newer task transition (e.g. StatusCompleted) with an older snapshot.
func (m *Manager) persistTaskSnapshot(id string) {
	if id == "" {
		return
	}
	m.persistMu.Lock()
	defer m.persistMu.Unlock()
	if m.storeClosed {
		return
	}

	m.mu.RLock()
	t, exists := m.tasks[id]
	rev := m.taskRev[id]
	deleting := m.deleting[id]
	if !exists || deleting || rev <= m.persistedRev[id] {
		m.mu.RUnlock()
		return
	}
	latest := t.Clone()
	m.mu.RUnlock()

	if err := m.store.SaveTask(latest); err == nil {
		m.persistedRev[id] = rev
	}
}

func (m *Manager) SetHandlers(h EventHandlers) {
	m.mu.Lock()
	m.handlers = h
	m.mu.Unlock()
}

// SetPortApplier installs a transactional port-binding callback executed inside settingsMu
// whenever UpdateSettings changes APIPort.
func (m *Manager) SetPortApplier(fn func(oldPort, newPort int, rollback bool) error) {
	m.settingsMu.Lock()
	m.portApplier = fn
	m.settingsMu.Unlock()
}

func (m *Manager) DataDir() string {
	return m.store.DataDir()
}

func (m *Manager) Shutdown() {
	m.rootCancel()

	m.mu.Lock()
	m.closing = true
	for _, rt := range m.running {
		rt.cancel()
	}
	m.mu.Unlock()

	m.wg.Wait()
	m.btEngine.Close()
	m.persistMu.Lock()
	m.storeClosed = true
	_ = m.store.Close()
	m.persistMu.Unlock()
}

func (m *Manager) GetSettings() model.Settings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.settings.Clone()
}

// SetAllowedExtensionID explicitly pins or clears (when empty) Settings.AllowedExtensionID.
func (m *Manager) SetAllowedExtensionID(extID string) (model.Settings, error) {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return model.Settings{}, context.Canceled
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()

	normExt := ""
	if strings.TrimSpace(extID) != "" {
		var err error
		normExt, err = util.NormalizeExtensionIDString(extID)
		if err != nil {
			return m.GetSettings(), err
		}
	}
	m.mu.RLock()
	if m.closing {
		m.mu.RUnlock()
		return model.Settings{}, context.Canceled
	}
	s := m.settings.Clone()
	m.mu.RUnlock()

	s.AllowedExtensionID = normExt
	if err := m.store.SaveSettings(s); err != nil {
		return m.GetSettings(), err
	}
	m.mu.Lock()
	m.settings.AllowedExtensionID = normExt
	saved := m.settings.Clone()
	onSaved := m.handlers.OnSettingsSaved
	m.mu.Unlock()
	if onSaved != nil {
		onSaved(saved)
	}
	return saved, nil
}

// SetTheme atomically updates only Settings.Theme without touching any other setting or APIToken.
func (m *Manager) SetTheme(theme string) (model.Settings, error) {
	if theme != "dark" && theme != "light" {
		return m.GetSettings(), fmt.Errorf("invalid theme %q", theme)
	}
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return model.Settings{}, context.Canceled
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()

	m.mu.RLock()
	if m.closing {
		m.mu.RUnlock()
		return model.Settings{}, context.Canceled
	}
	s := m.settings.Clone()
	m.mu.RUnlock()

	s.Theme = theme
	if err := m.store.SaveSettings(s); err != nil {
		return m.GetSettings(), err
	}
	m.mu.Lock()
	m.settings.Theme = theme
	saved := m.settings.Clone()
	onSaved := m.handlers.OnSettingsSaved
	m.mu.Unlock()
	if onSaved != nil {
		onSaved(saved)
	}
	return saved, nil
}

// RegenerateAPIToken atomically rotates Settings.APIToken under settingsMu without racing
// with concurrent UpdateSettings or BindExtensionID calls.
func (m *Manager) RegenerateAPIToken() (model.Settings, error) {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return model.Settings{}, context.Canceled
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()

	m.mu.RLock()
	if m.closing {
		m.mu.RUnlock()
		return model.Settings{}, context.Canceled
	}
	s := m.settings.Clone()
	m.mu.RUnlock()

	s.APIToken = util.RandomHex(16)
	if err := m.store.SaveSettings(s); err != nil {
		return m.GetSettings(), err
	}
	m.mu.Lock()
	m.settings.APIToken = s.APIToken
	saved := m.settings.Clone()
	onSaved := m.handlers.OnSettingsSaved
	m.mu.Unlock()

	m.writeBridgeInfo()
	if onSaved != nil {
		onSaved(saved)
	}
	return saved, nil
}

func (m *Manager) UpdateSettings(s model.Settings) (model.Settings, error) {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return model.Settings{}, context.Canceled
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	m.settingsMu.Lock()

	m.mu.RLock()
	if m.closing {
		m.mu.RUnlock()
		m.settingsMu.Unlock()
		return model.Settings{}, context.Canceled
	}
	prevSettings := m.settings.Clone()
	m.mu.RUnlock()

	normProxy, err := util.NormalizeProxyURL(s.ProxyURL)
	if err != nil {
		m.settingsMu.Unlock()
		return prevSettings, err
	}
	s.ProxyURL = normProxy

	// Never silently rotate APIToken or wipe an already-pinned AllowedExtensionID on partial/stale payloads;
	// validate any explicit non-empty AllowedExtensionID before normalizing (R14-23).
	if strings.TrimSpace(s.APIToken) == "" && prevSettings.APIToken != "" {
		s.APIToken = prevSettings.APIToken
	}
	if trimmedExt := strings.TrimSpace(s.AllowedExtensionID); trimmedExt != "" {
		normExt, extErr := util.NormalizeExtensionIDString(trimmedExt)
		if extErr != nil {
			m.settingsMu.Unlock()
			return prevSettings, extErr
		}
		s.AllowedExtensionID = normExt
	} else if prevSettings.AllowedExtensionID != "" {
		s.AllowedExtensionID = prevSettings.AllowedExtensionID
	}
	s = config.Normalize(s)

	// Atomically apply API port change (if port changed) BEFORE committing to BoltDB, rolling back on DB error.
	portChanged := prevSettings.APIPort != s.APIPort
	if portChanged && m.portApplier != nil {
		if err := m.portApplier(prevSettings.APIPort, s.APIPort, false); err != nil {
			m.settingsMu.Unlock()
			return prevSettings, err
		}
	}

	if err := m.store.SaveSettings(s); err != nil {
		if portChanged && m.portApplier != nil {
			_ = m.portApplier(s.APIPort, prevSettings.APIPort, true)
		}
		m.settingsMu.Unlock()
		return prevSettings, err
	}

	m.mu.Lock()
	proxyChanged := m.settings.ProxyURL != s.ProxyURL
	m.settings = s.Clone()
	m.globalLimiter.SetLimit(s.GlobalSpeedLimit)
	m.httpEngine.UpdateConfig(s.ProxyURL, s.UserAgent)
	m.hlsEngine.UpdateConfig(s.ProxyURL, s.UserAgent, s.FFmpegPath)
	m.btEngine.SetRateLimits(s.GlobalSpeedLimit, s.GlobalUploadLimit)
	m.btEngine.UpdateSeedingPolicy(s.StopSeedingOnComplete, s.SeedRatioLimit)

	// When ProxyURL changes, raise btProxyDraining BEFORE unlocking m.mu and cancel/requeue ALL
	// active HTTP, HLS, and BT tasks so in-flight HTTP multi-connection streams also cut over to
	// the new proxy instead of continuing over the old proxy or direct IP (R14-14).
	var btWaitDones []chan struct{}
	var requeued []*model.Task
	if proxyChanged {
		m.btProxyDraining++
		seenDone := make(map[chan struct{}]struct{})
		for id, rt := range m.running {
			t := m.tasks[id]
			if t == nil || m.deleting[id] {
				continue
			}
			rt.cancel()
			if t.Type == model.TaskTypeBT {
				if _, dup := seenDone[rt.done]; !dup {
					seenDone[rt.done] = struct{}{}
					btWaitDones = append(btWaitDones, rt.done)
				}
			}
			delete(m.running, id)
			if t.Status == model.StatusActive || t.Status == model.StatusSeeding || t.Status == model.StatusMerging {
				t.Status = model.StatusQueued
				resetTransientMetrics(t, false)
				t.UpdatedAt = time.Now()
				m.taskRev[t.ID]++
				requeued = append(requeued, t.Clone())
			}
		}
		for ch := range m.btActiveDones {
			if _, dup := seenDone[ch]; !dup {
				seenDone[ch] = struct{}{}
				btWaitDones = append(btWaitDones, ch)
			}
		}
		for id, ch := range m.lastDone {
			t := m.tasks[id]
			if t == nil || t.Type != model.TaskTypeBT {
				continue
			}
			if _, dup := seenDone[ch]; !dup {
				seenDone[ch] = struct{}{}
				btWaitDones = append(btWaitDones, ch)
			}
		}
	}
	onUpd := m.handlers.OnTaskUpdated
	onSaved := m.handlers.OnSettingsSaved
	savedCopy := m.settings.Clone()
	m.mu.Unlock()

	for _, cp := range requeued {
		m.persistTaskSnapshot(cp.ID)
		if onUpd != nil {
			onUpd(cp)
		}
	}
	if proxyChanged {
		m.btEngine.UpdateProxy(savedCopy.ProxyURL)
		for _, ch := range btWaitDones {
			<-ch
		}
		m.mu.RLock()
		latestProxy := m.settings.ProxyURL
		m.mu.RUnlock()
		m.btEngine.UpdateProxy(latestProxy)

		m.mu.Lock()
		if m.btProxyDraining > 0 {
			m.btProxyDraining--
		}
		m.mu.Unlock()
	} else {
		m.mu.RLock()
		latestProxy := m.settings.ProxyURL
		m.mu.RUnlock()
		m.btEngine.UpdateProxy(latestProxy)
	}

	m.writeBridgeInfo()
	m.settingsMu.Unlock()

	m.scheduleNext()

	if onSaved != nil {
		onSaved(savedCopy)
	}
	return savedCopy, nil
}

// writeBridgeInfo persists port/token/exe metadata for Native Messaging Host, retrying briefly
// on Windows sharing violations when velodown-native-host.exe is concurrently reading bridge.json.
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
	target := filepath.Join(m.store.DataDir(), "bridge.json")
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if renameErr = os.Rename(tmp, target); renameErr == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = os.Remove(tmp)
	// Fallback in-place write if another reader held delete-share lock across all rename attempts.
	_ = os.WriteFile(target, raw, 0o600)
}

func (m *Manager) Probe(ctx context.Context, rawURL string, headers map[string]string) (*model.ProbeResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("URL is empty")
	}
	normHeaders, _ := normalizeHeadersAndReferer(headers, "")
	tt := util.DetectTaskType(rawURL, "", false)
	switch tt {
	case model.TaskTypeBT:
		if v1, v2 := btengine.ExtractInfoHashes(rawURL, nil); v1 == "" && v2 == "" {
			return nil, fmt.Errorf("invalid BitTorrent magnet URI")
		}
		return &model.ProbeResult{
			URL:       rawURL,
			FinalURL:  rawURL,
			Type:      model.TaskTypeBT,
			Filename:  util.ParseMagnetDisplayName(rawURL),
			TotalSize: -1,
			Resumable: true,
		}, nil
	case model.TaskTypeHLS:
		return m.hlsEngine.Probe(ctx, rawURL, normHeaders)
	default:
		probe, err := m.httpEngine.Probe(ctx, rawURL, normHeaders)
		if err != nil {
			return nil, err
		}
		if probe.Type == model.TaskTypeHLS {
			if probe.FinalURL != "" {
				if herr := hlsengine.ValidateRedirectHandoff(rawURL, probe.FinalURL); herr != nil {
					return nil, fmt.Errorf("blocked HLS handoff: %w", herr)
				}
			}
			probeLevel := httpengine.EffectiveTaintLevel(probe.RedirectTainted, probe.RedirectTaintLevel)
			scopedHeaders := httpengine.ScopeHeadersForRedirectLevel(rawURL, probe.FinalURL, probeLevel, normHeaders)
			hlsProbe, herr := m.hlsEngine.Probe(ctx, probe.FinalURL, scopedHeaders)
			if herr == nil {
				// Preserve caller's original URL and maximum redirect taint level across handoff.
				hlsProbe.URL = rawURL
				if probeLevel > hlsProbe.RedirectTaintLevel {
					hlsProbe.RedirectTaintLevel = probeLevel
				}
				if hlsProbe.RedirectTaintLevel > 0 || probe.RedirectTainted {
					hlsProbe.RedirectTainted = true
				}
				return hlsProbe, nil
			}
			if errors.Is(herr, httpengine.ErrBlockedTarget) {
				return nil, herr
			}
			// If HLS was only guessed via #EXTM3U magic bytes and strict M3U8 parsing rejected it,
			// downgrade back to HTTP rather than returning an unplayable HLS probe (R16-01).
			if errors.Is(herr, hlsengine.ErrInvalidPlaylist) && util.DetectTaskType(probe.FinalURL, probe.MimeType, false) != model.TaskTypeHLS {
				probe.Type = model.TaskTypeHTTP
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

func isUNCPath(p string) bool {
	return strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")
}

func (m *Manager) AddTask(req model.AddTaskRequest) (*model.Task, error) {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return nil, context.Canceled
	}
	m.wg.Add(1)
	settings := m.settings.Clone()
	m.mu.Unlock()
	defer m.wg.Done()

	var torrentBytes []byte
	if req.TorrentBase64 != "" {
		b64 := req.TorrentBase64
		if idx := strings.Index(b64, ","); idx >= 0 {
			b64 = b64[idx+1:]
		}
		b64 = strings.TrimSpace(b64)
		if b64 == "" {
			return nil, fmt.Errorf("invalid torrent base64: empty payload")
		}
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(decoded) == 0 {
			return nil, fmt.Errorf("invalid torrent base64: %w", err)
		}
		if len(decoded) > maxLocalTorrentBytes {
			return nil, fmt.Errorf("torrent payload exceeds maximum allowed size (%d bytes)", maxLocalTorrentBytes)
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

	// Only allow reading local (non-UNC, <=16 MB) .torrent paths for trusted local UI / CLI invocations.
	localTorrentFallbackName := ""
	lowerRawURL := strings.ToLower(rawURL)
	if len(torrentBytes) == 0 &&
		(source == "manual" || source == "cli") &&
		!isUNCPath(rawURL) &&
		strings.HasSuffix(lowerRawURL, ".torrent") &&
		!strings.HasPrefix(lowerRawURL, "http") &&
		!strings.HasPrefix(lowerRawURL, "magnet:") {
		if st, err := os.Stat(rawURL); err == nil && !st.IsDir() && st.Size() > 0 && st.Size() <= maxLocalTorrentBytes {
			if data, err := os.ReadFile(rawURL); err == nil {
				torrentBytes = data
				localTorrentFallbackName = strings.TrimSuffix(filepath.Base(rawURL), filepath.Ext(rawURL))
			}
		}
	}

	taskType := req.Type
	if taskType != "" && taskType != model.TaskTypeHTTP && taskType != model.TaskTypeBT && taskType != model.TaskTypeHLS {
		return nil, fmt.Errorf("invalid task type %q", taskType)
	}
	if taskType == "" {
		taskType = util.DetectTaskType(rawURL, req.MimeType, len(torrentBytes) > 0)
	}
	if len(torrentBytes) > 0 && taskType != model.TaskTypeBT {
		return nil, fmt.Errorf("torrent payload requires task type %q", model.TaskTypeBT)
	}
	switch taskType {
	case model.TaskTypeHTTP, model.TaskTypeHLS:
		if !isHTTPOrHTTPSURL(rawURL) {
			return nil, fmt.Errorf("%s task requires a valid http:// or https:// URL", taskType)
		}
	case model.TaskTypeBT:
		if len(torrentBytes) == 0 && !strings.HasPrefix(lowerRawURL, "magnet:") {
			return nil, fmt.Errorf("bt task requires a magnet: URI or .torrent payload")
		}
	}

	rawFilename := strings.TrimSpace(req.Filename)
	customFilename := rawFilename != ""
	if req.CustomFilename != nil {
		customFilename = *req.CustomFilename && rawFilename != ""
	}
	var filename string
	if rawFilename != "" {
		filename = util.SanitizeFilename(rawFilename)
	} else {
		switch taskType {
		case model.TaskTypeBT:
			if len(torrentBytes) > 0 {
				if dn := btengine.ExtractDisplayName(torrentBytes); dn != "" {
					filename = util.SanitizeFilename(dn)
				}
			}
			if filename == "" && strings.HasPrefix(strings.ToLower(rawURL), "magnet:") {
				filename = util.ParseMagnetDisplayName(rawURL)
			}
			if filename == "" && localTorrentFallbackName != "" {
				filename = util.SanitizeFilename(localTorrentFallbackName)
			}
			if filename == "" {
				filename = "Torrent_" + util.RandomHex(3)
			}
		case model.TaskTypeHLS:
			rawName := util.FilenameFromHeadersOrURL("", rawURL, "video/mp4")
			filename = util.NormalizeHLSFilename(rawName, settings.FFmpegPath)
		default:
			filename = util.FilenameFromHeadersOrURL("", rawURL, req.MimeType)
		}
	}

	category := util.DetectCategory(filename, taskType)

	saveDir := strings.TrimSpace(req.SaveDir)
	autoCategorize := false
	baseSaveDir := ""
	if saveDir == "" {
		baseSaveDir = settings.DefaultSaveDir
		saveDir = settings.DefaultSaveDir
		if settings.AutoCategorize {
			autoCategorize = true
			if category != "" {
				saveDir = filepath.Join(saveDir, category)
			}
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
	if conns < 1 {
		conns = 1
	} else if conns > 32 {
		conns = 32
	}

	speedLimit := req.SpeedLimit
	if speedLimit < 0 {
		speedLimit = 0
	}

	headers, effectiveReferer := normalizeHeadersAndReferer(req.Headers, req.Referer)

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

	var btInfoHash, btInfoHashV2 string
	if taskType == model.TaskTypeBT {
		v1, v2 := btengine.ExtractInfoHashes(rawURL, torrentBytes)
		btInfoHash = v1
		if btInfoHash == "" {
			btInfoHash = v2
		}
		btInfoHashV2 = v2
		if btInfoHash == "" && btInfoHashV2 == "" {
			return nil, fmt.Errorf("invalid BitTorrent metainfo or magnet URI")
		}
	}

	task := &model.Task{
		ID:             util.NewTaskID(),
		Type:           taskType,
		Status:         status,
		URL:            rawURL,
		FinalURL:       rawURL,
		Filename:       filename,
		CustomFilename: customFilename,
		AutoCategorize: autoCategorize,
		BaseSaveDir:    baseSaveDir,
		SaveDir:        saveDir,
		MimeType:       req.MimeType,
		Headers:        headers,
		Referer:        effectiveReferer,
		Category:       category,
		Source:         source,
		TotalSize:      totalSize,
		ETA:            -1,
		Connections:    conns,
		BTInfoHash:     btInfoHash,
		BTInfoHashV2:   btInfoHashV2,
		HasTorrentData: len(torrentBytes) > 0,
		SpeedLimit:     speedLimit,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	// Persist task + TorrentData to BoltDB BEFORE exposing the task in m.tasks so no concurrent
	// scheduleNext() can start a BT worker before bucketTorrents has committed the .torrent bytes (R13-05).
	persistCopy := task.Clone()
	persistCopy.TorrentData = torrentBytes

	checkDuplicateLocked := func() string {
		if taskType != model.TaskTypeBT || (btInfoHash == "" && btInfoHashV2 == "") {
			return ""
		}
		for id, existing := range m.tasks {
			if m.deleting[id] || existing.Status == model.StatusTrashed {
				continue
			}
			if existing.Type == model.TaskTypeBT && btHashesConflict(btInfoHash, btInfoHashV2, existing.BTInfoHash, existing.BTInfoHashV2) {
				return existing.Filename
			}
		}
		return ""
	}

	m.persistMu.Lock()
	m.mu.RLock()
	if m.closing {
		m.mu.RUnlock()
		m.persistMu.Unlock()
		return nil, context.Canceled
	}
	if dupName := checkDuplicateLocked(); dupName != "" {
		m.mu.RUnlock()
		m.persistMu.Unlock()
		return nil, fmt.Errorf("相同 InfoHash 的 BT/磁力任务已存在：%s", dupName)
	}
	m.mu.RUnlock()

	if saveErr := m.store.SaveTask(persistCopy); saveErr != nil {
		m.persistMu.Unlock()
		return nil, fmt.Errorf("save task: %w", saveErr)
	}

	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		_ = m.store.DeleteTask(task.ID)
		m.persistMu.Unlock()
		return nil, context.Canceled
	}
	if dupName := checkDuplicateLocked(); dupName != "" {
		m.mu.Unlock()
		_ = m.store.DeleteTask(task.ID)
		m.persistMu.Unlock()
		return nil, fmt.Errorf("相同 InfoHash 的 BT/磁力任务已存在：%s", dupName)
	}
	m.tasks[task.ID] = task
	m.taskRev[task.ID] = 1
	m.persistedRev[task.ID] = 1
	onAdded := m.handlers.OnTaskAdded
	taskClone := task.Clone()
	m.mu.Unlock()
	m.persistMu.Unlock()

	if onAdded != nil {
		onAdded(taskClone)
	}

	if autoStart {
		m.scheduleNext()
	}

	return taskClone, nil
}

func (m *Manager) AddBatch(rawText, saveDir string, connections int) ([]*model.Task, error) {
	return m.AddBatchWithOptions(rawText, saveDir, connections, 0, true)
}

func (m *Manager) AddBatchWithOptions(rawText, saveDir string, connections int, speedLimit int64, autoStart bool) ([]*model.Task, error) {
	urls := util.ExpandBatchURLs(rawText)
	if len(urls) == 0 {
		return nil, fmt.Errorf("no valid HTTP/HTTPS/Magnet URLs found")
	}
	added := make([]*model.Task, 0, len(urls))
	var lastErr error
	for _, u := range urls {
		as := autoStart
		t, err := m.AddTask(model.AddTaskRequest{
			URL:         u,
			SaveDir:     saveDir,
			Connections: connections,
			SpeedLimit:  speedLimit,
			AutoStart:   &as,
			Source:      "batch",
		})
		if err == nil {
			added = append(added, t)
		} else {
			lastErr = err
		}
	}
	if len(added) == 0 {
		if lastErr != nil {
			return added, lastErr
		}
		return added, fmt.Errorf("no tasks could be added")
	}
	return added, nil
}

func (m *Manager) ListTasks() []*model.Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*model.Task, 0, len(m.tasks))
	for id, t := range m.tasks {
		if m.deleting[id] {
			continue
		}
		out = append(out, t.Clone())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// ListStatusTasks returns redacted snapshots of non-completed, non-trashed tasks ordered by
// status priority (active/queued/merging/seeding -> paused -> error) for lightweight /api/status
// polling, omitting >200-entry BTFiles slices to avoid multi-MB JSON spikes (R17-04).
func (m *Manager) ListStatusTasks() []*model.Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	active := make([]*model.Task, 0)
	var paused []*model.Task
	var failed []*model.Task
	cloneForStatus := func(t *model.Task) *model.Task {
		var cp *model.Task
		if len(t.BTFiles) > 200 {
			cp = t.CloneWithoutBTFiles()
		} else {
			cp = t.Clone()
		}
		for k := range cp.Headers {
			if model.IsSensitiveHeader(k) {
				cp.Headers[k] = "[redacted]"
			}
		}
		return cp
	}
	for id, t := range m.tasks {
		if m.deleting[id] {
			continue
		}
		switch t.Status {
		case model.StatusActive, model.StatusQueued, model.StatusMerging, model.StatusSeeding:
			active = append(active, cloneForStatus(t))
		case model.StatusPaused:
			paused = append(paused, cloneForStatus(t))
		case model.StatusError:
			failed = append(failed, cloneForStatus(t))
		}
	}
	sortDesc := func(list []*model.Task) {
		sort.Slice(list, func(i, j int) bool {
			return list[i].CreatedAt.After(list[j].CreatedAt)
		})
	}
	sortDesc(active)
	sortDesc(paused)
	sortDesc(failed)
	active = append(active, paused...)
	active = append(active, failed...)
	return active
}

func (m *Manager) GetTask(id string) *model.Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.deleting[id] {
		return nil
	}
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
	for id, t := range m.tasks {
		if m.deleting[id] || t.Status == model.StatusTrashed {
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
	if !ok || m.deleting[id] {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	wasPausable := t.Status == model.StatusActive || t.Status == model.StatusQueued || t.Status == model.StatusMerging || t.Status == model.StatusSeeding
	if rt, running := m.running[id]; running {
		rt.cancel()
		delete(m.running, id)
	}
	if !wasPausable {
		m.mu.Unlock()
		return nil
	}
	if t.CompletedAt != nil {
		t.Status = model.StatusCompleted
		resetTransientMetrics(t, true)
	} else {
		t.Status = model.StatusPaused
		resetTransientMetrics(t, false)
	}
	t.UpdatedAt = time.Now()
	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	m.persistTaskSnapshot(id)
	if onUpd != nil {
		onUpd(cp)
	}
	m.scheduleNext()
	return nil
}

func prepareResumeLocked(t *model.Task) {
	if t.Type == model.TaskTypeHTTP && t.URL != "" && (t.Status == model.StatusError || t.NeedsFullReset) {
		// Clear cached FinalURL and any prior redirect taint so expired presigned redirects refresh cleanly.
		t.FinalURL = ""
		t.RedirectTainted = false
		t.RedirectTaintLevel = 0
		if t.NeedsFullReset ||
			strings.Contains(t.Error, httpengine.ErrServerIgnoredRange.Error()) ||
			strings.Contains(t.Error, httpengine.ErrResourceModified.Error()) {
			resetForFreshStart(t, true)
		}
	} else if t.Type == model.TaskTypeHLS && t.URL != "" && t.Status == model.StatusError {
		// Clear cached FinalURL and prior redirect taint so expired presigned HLS CDN playlists refresh from gateway URL.
		t.FinalURL = ""
		t.RedirectTainted = false
		t.RedirectTaintLevel = 0
	}
	t.Status = model.StatusQueued
	t.Error = ""
	t.UpdatedAt = time.Now()
}

// ResumeTask transitions only paused or failed tasks back to queued without disrupting
// already running, merging, seeding, queued, completed, or trashed tasks.
func (m *Manager) ResumeTask(id string) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || m.deleting[id] {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if t.Status != model.StatusPaused && t.Status != model.StatusError {
		m.mu.Unlock()
		return nil
	}
	prepareResumeLocked(t)
	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	m.persistTaskSnapshot(id)
	if onUpd != nil {
		onUpd(cp)
	}
	m.scheduleNext()
	return nil
}

func (m *Manager) RetryTask(id string) error {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return context.Canceled
	}
	t, ok := m.tasks[id]
	if !ok || m.deleting[id] {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if t.Status == model.StatusTrashed {
		m.mu.Unlock()
		return fmt.Errorf("回收站中的任务请先还原后再重试")
	}
	if rt, running := m.running[id]; running {
		rt.cancel()
		delete(m.running, id)
	}
	// Bump resetEpoch so any exiting Run-1 OnPersist flush cannot clobber the freshly reset state.
	m.resetEpoch[id]++

	if t.Status == model.StatusCompleted || t.Status == model.StatusSeeding || t.CompletedAt != nil {
		if t.Type == model.TaskTypeBT {
			t.CleanBTPiecesOnStart = true
		}
		if t.Type == model.TaskTypeHLS {
			t.CleanHLSOnStart = true
			if t.SaveDir != "" && t.StaleHLSDir == "" {
				t.StaleHLSDir = t.SaveDir
			}
		}
		resetForFreshStart(t, true)
		t.FinalURL = t.URL
	} else if t.Type == model.TaskTypeHTTP && t.URL != "" {
		t.FinalURL = ""
		t.RedirectTainted = false
		t.RedirectTaintLevel = 0
		if t.NeedsFullReset ||
			(t.Status == model.StatusError &&
				(strings.Contains(t.Error, httpengine.ErrServerIgnoredRange.Error()) ||
					strings.Contains(t.Error, httpengine.ErrResourceModified.Error()))) {
			resetForFreshStart(t, true)
		} else {
			resetTransientMetrics(t, false)
		}
	} else if t.Type == model.TaskTypeHLS {
		if t.URL != "" {
			t.FinalURL = ""
		}
		t.CleanHLSOnStart = true
		if t.SaveDir != "" && t.StaleHLSDir == "" {
			t.StaleHLSDir = t.SaveDir
		}
		resetForFreshStart(t, false)
	} else {
		resetTransientMetrics(t, false)
	}
	t.Error = ""
	t.Status = model.StatusQueued
	t.UpdatedAt = time.Now()
	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	m.persistTaskSnapshot(id)
	if onUpd != nil {
		onUpd(cp)
	}
	m.scheduleNext()
	return nil
}

// PauseAll atomically pauses every active/queued/merging/seeding task under one lock without
// triggering intermediate scheduleNext() cascading start storms.
func (m *Manager) PauseAll() {
	m.mu.Lock()
	now := time.Now()
	var updated []*model.Task
	for id, t := range m.tasks {
		if m.deleting[id] {
			continue
		}
		if t.Status != model.StatusActive && t.Status != model.StatusQueued && t.Status != model.StatusMerging && t.Status != model.StatusSeeding {
			continue
		}
		if rt, running := m.running[id]; running {
			rt.cancel()
			delete(m.running, id)
		}
		if t.CompletedAt != nil {
			t.Status = model.StatusCompleted
			resetTransientMetrics(t, true)
		} else {
			t.Status = model.StatusPaused
			resetTransientMetrics(t, false)
		}
		t.UpdatedAt = now
		m.taskRev[id]++
		updated = append(updated, t.Clone())
	}
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	for _, cp := range updated {
		m.persistTaskSnapshot(cp.ID)
		if onUpd != nil {
			onUpd(cp)
		}
	}
}

// ResumeAll transitions all paused/error tasks to queued in deterministic CreatedAt FIFO order
// under one lock, then dispatches once via scheduleNext().
func (m *Manager) ResumeAll() {
	m.mu.Lock()
	var targets []*model.Task
	for id, t := range m.tasks {
		if m.deleting[id] {
			continue
		}
		if t.Status == model.StatusPaused || t.Status == model.StatusError {
			targets = append(targets, t)
		}
	}
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].CreatedAt.Before(targets[j].CreatedAt)
	})
	updated := make([]*model.Task, 0, len(targets))
	for _, t := range targets {
		prepareResumeLocked(t)
		m.taskRev[t.ID]++
		updated = append(updated, t.Clone())
	}
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	for _, cp := range updated {
		m.persistTaskSnapshot(cp.ID)
		if onUpd != nil {
			onUpd(cp)
		}
	}
	if len(updated) > 0 {
		m.scheduleNext()
	}
}

// TrashTask atomically cancels any running worker, bumps resetEpoch, and moves the task into
// StatusTrashed under a single lock so concurrent Resume/Retry cannot leave an active task in Trash.
func (m *Manager) TrashTask(id string) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || m.deleting[id] {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if rt, running := m.running[id]; running {
		rt.cancel()
		delete(m.running, id)
	}
	m.resetEpoch[id]++
	resetTransientMetrics(t, t.CompletedAt != nil)
	t.Error = ""
	t.Status = model.StatusTrashed
	t.UpdatedAt = time.Now()
	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	m.persistTaskSnapshot(id)
	if onUpd != nil {
		onUpd(cp)
	}
	m.scheduleNext()
	return nil
}

func (m *Manager) RestoreTask(id string) error {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok || m.deleting[id] {
		m.mu.Unlock()
		return fmt.Errorf("task not found")
	}
	if t.Status != model.StatusTrashed {
		m.mu.Unlock()
		return nil
	}
	if t.Type == model.TaskTypeBT && (t.BTInfoHash != "" || t.BTInfoHashV2 != "") {
		for otherID, existing := range m.tasks {
			if otherID == id || m.deleting[otherID] || existing.Status == model.StatusTrashed {
				continue
			}
			if existing.Type == model.TaskTypeBT && btHashesConflict(t.BTInfoHash, t.BTInfoHashV2, existing.BTInfoHash, existing.BTInfoHashV2) {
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
	t.Error = ""
	t.UpdatedAt = time.Now()
	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	m.persistTaskSnapshot(id)
	if onUpd != nil {
		onUpd(cp)
	}
	return nil
}

func (m *Manager) DeleteTask(id string, deleteFiles bool) error {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return context.Canceled
	}
	_, ok := m.tasks[id]
	if !ok || m.deleting[id] {
		m.mu.Unlock()
		return nil
	}
	m.deleting[id] = true
	m.wg.Add(1)
	var waitDone chan struct{}
	if rt, running := m.running[id]; running {
		rt.cancel()
		delete(m.running, id)
		waitDone = rt.done
	} else if d, exists := m.lastDone[id]; exists {
		waitDone = d
	}
	m.mu.Unlock()
	defer m.wg.Done()

	// Wait for any active worker to finish so its final OnPersist / OnProgress callback has
	// recorded the actual allocated FilePath and categorized SaveDir in m.tasks[id] before we
	// snapshot paths and clean disk artifacts (R14-14).
	if waitDone != nil {
		<-waitDone
	}

	m.persistMu.Lock()
	delErr := m.store.DeleteTask(id)
	if delErr != nil {
		// Database deletion failed: unhide task metadata in memory and abort disk removal (R13-07, R14-14).
		m.mu.Lock()
		delete(m.deleting, id)
		if t, exists := m.tasks[id]; exists {
			wasComp := t.Status == model.StatusCompleted || t.CompletedAt != nil
			if t.Status == model.StatusActive || t.Status == model.StatusQueued || t.Status == model.StatusMerging || t.Status == model.StatusSeeding {
				if wasComp {
					t.Status = model.StatusCompleted
					resetTransientMetrics(t, true)
				} else {
					t.Status = model.StatusPaused
					resetTransientMetrics(t, false)
				}
			}
			m.taskRev[id] = m.persistedRev[id] + 1
		}
		m.mu.Unlock()
		m.persistMu.Unlock()
		return fmt.Errorf("delete task: %w", delErr)
	}

	m.mu.Lock()
	var (
		filePath      string
		saveDir       string
		baseSaveDir   string
		stalePartPath string
		staleHLSDir   string
		taskType      model.TaskType
		wasCompleted  bool
	)
	if t, exists := m.tasks[id]; exists {
		filePath = t.FilePath
		saveDir = t.SaveDir
		baseSaveDir = t.BaseSaveDir
		stalePartPath = t.StalePartPath
		staleHLSDir = t.StaleHLSDir
		taskType = t.Type
		wasCompleted = t.Status == model.StatusCompleted || t.CompletedAt != nil
	}
	delete(m.tasks, id)
	delete(m.deleting, id)
	delete(m.lastDone, id)
	delete(m.resetEpoch, id)
	delete(m.taskRev, id)
	onRem := m.handlers.OnTaskRemoved
	m.mu.Unlock()
	delete(m.persistedRev, id)
	m.persistMu.Unlock()

	if util.IsSafeSubPath(saveDir, filePath) {
		_ = os.Remove(filePath + ".vdlpart")
		_ = os.Remove(filePath + ".part")
		if deleteFiles {
			_ = os.RemoveAll(filePath)
		} else if taskType == model.TaskTypeBT && !wasCompleted {
			cleanIncompleteBTPartFiles(saveDir, filePath)
		}
	}
	if stalePartPath != "" {
		for _, base := range []string{saveDir, baseSaveDir} {
			if base != "" && util.IsSafeSubPath(base, stalePartPath) {
				_ = os.Remove(stalePartPath + ".vdlpart")
				_ = os.Remove(stalePartPath + ".part")
				break
			}
		}
	}
	hlsCandidateDirs := []string{saveDir, staleHLSDir, baseSaveDir}
	if baseSaveDir != "" {
		hlsCandidateDirs = append(hlsCandidateDirs, filepath.Join(baseSaveDir, "video"))
	}
	for _, dir := range hlsCandidateDirs {
		if dir != "" {
			hlsTmp := filepath.Join(dir, ".vdl_hls_"+id)
			if util.IsSafeSubPath(dir, hlsTmp) {
				_ = os.RemoveAll(hlsTmp)
			}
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

func cleanIncompleteBTPartFiles(saveDir, rootPath string) {
	if !util.IsSafeSubPath(saveDir, rootPath) {
		return
	}
	st, err := os.Lstat(rootPath)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return
	}
	var dirs []string
	_ = filepath.WalkDir(rootPath, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p == rootPath || util.IsSafeSubPath(rootPath, p) {
				dirs = append(dirs, p)
			}
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".part") && util.IsSafeSubPath(rootPath, p) {
			_ = os.Remove(p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
}

func (m *Manager) ClearCompleted() {
	m.mu.RLock()
	var ids []string
	for id, t := range m.tasks {
		if !m.deleting[id] && t.Status == model.StatusCompleted {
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
		if !m.deleting[id] && t.Status == model.StatusTrashed {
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
	if m.closing || m.rootCtx.Err() != nil {
		m.mu.Unlock()
		return
	}

	maxConc := m.settings.MaxConcurrentTasks
	if maxConc < 1 {
		maxConc = 1
	}

	var queued []*model.Task
	for id, t := range m.tasks {
		if !m.deleting[id] && t.Status == model.StatusQueued {
			queued = append(queued, t)
		}
	}
	sort.Slice(queued, func(i, j int) bool {
		return queued[i].CreatedAt.Before(queued[j].CreatedAt)
	})

	activeDownloads := 0
	for id := range m.running {
		if rtTask := m.tasks[id]; rtTask == nil || rtTask.Status != model.StatusSeeding {
			activeDownloads++
		}
	}

	var starts []pendingStart
	for _, t := range queued {
		if t.Type == model.TaskTypeBT && m.btProxyDraining > 0 {
			continue
		}
		if _, exists := m.running[t.ID]; exists {
			continue
		}
		// Already-completed BT seeding tasks requeued by proxy switch do not consume download slots.
		isRequeuedSeed := t.Type == model.TaskTypeBT && t.CompletedAt != nil
		if !isRequeuedSeed && activeDownloads >= maxConc {
			continue
		}
		ps := m.prepareTaskStartLocked(t)
		// Increment wg INSIDE m.mu.Lock() before unlocking so Shutdown()'s wg.Wait() can never race.
		m.wg.Add(1)
		starts = append(starts, ps)
		if !isRequeuedSeed {
			activeDownloads++
		}
	}
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	for _, ps := range starts {
		m.persistTaskSnapshot(ps.taskID)
		if onUpd != nil {
			m.mu.RLock()
			stillCurrent := m.running[ps.taskID] == ps.rt
			m.mu.RUnlock()
			if stillCurrent {
				onUpd(ps.initialCopy)
			}
		}
		go m.runTaskWorker(ps)
	}
}

func (m *Manager) prepareTaskStartLocked(t *model.Task) pendingStart {
	ctx, cancel := context.WithCancel(m.rootCtx)
	var taskLimiter *engine.SpeedLimiter
	if t.SpeedLimit > 0 {
		taskLimiter = engine.NewSpeedLimiter(t.SpeedLimit)
	}

	m.nextRunID++
	runID := m.nextRunID
	epoch := m.resetEpoch[t.ID]
	done := make(chan struct{})
	prevDone := m.lastDone[t.ID]
	m.lastDone[t.ID] = done
	if t.Type == model.TaskTypeBT {
		m.btActiveDones[done] = struct{}{}
	}

	cleanHLS := t.CleanHLSOnStart
	t.CleanHLSOnStart = false
	cleanBT := t.CleanBTPiecesOnStart
	t.CleanBTPiecesOnStart = false
	stalePartPath := t.StalePartPath
	t.StalePartPath = ""
	staleHLSDir := t.StaleHLSDir
	t.StaleHLSDir = ""
	saveDir := t.SaveDir
	baseSaveDir := t.BaseSaveDir

	t.Status = model.StatusActive
	t.Error = ""
	t.UpdatedAt = time.Now()
	m.taskRev[t.ID]++

	rt := &runningTask{
		runID:       runID,
		epoch:       epoch,
		cancel:      cancel,
		done:        done,
		limiter:     taskLimiter,
		lastPersist: time.Now(),
	}
	m.running[t.ID] = rt

	hlsConc := t.Connections
	if hlsConc < 1 {
		hlsConc = m.settings.HLSConcurrency
	}

	return pendingStart{
		taskID:        t.ID,
		runID:         runID,
		epoch:         epoch,
		ctx:           ctx,
		done:          done,
		prevDone:      prevDone,
		rt:            rt,
		taskLimiter:   taskLimiter,
		hlsConc:       hlsConc,
		cleanHLS:      cleanHLS,
		cleanBT:       cleanBT,
		stalePartPath: stalePartPath,
		staleHLSDir:   staleHLSDir,
		saveDir:       saveDir,
		baseSaveDir:   baseSaveDir,
		initialCopy:   t.Clone(),
	}
}

func (m *Manager) runTaskWorker(ps pendingStart) {
	defer m.wg.Done()
	defer func() {
		close(ps.done)
		m.mu.Lock()
		delete(m.btActiveDones, ps.done)
		if m.lastDone[ps.taskID] == ps.done {
			delete(m.lastDone, ps.taskID)
		}
		m.mu.Unlock()
	}()

	if ps.prevDone != nil {
		<-ps.prevDone
	}

	// Execute scheduled pre-start cleanups immediately after prevDone exits and BEFORE checking
	// ps.ctx.Err() so an early cancel/pause after prepareTaskStartLocked cleared the flags
	// never leaks stale HLS temp dirs, BT piece metadata, or orphan HTTP .vdlpart files (R13-06, R13-14).
	if ps.cleanHLS {
		for _, dir := range []string{ps.staleHLSDir, ps.saveDir} {
			if dir != "" {
				hlsTmp := filepath.Join(dir, ".vdl_hls_"+ps.taskID)
				if util.IsSafeSubPath(dir, hlsTmp) {
					_ = os.RemoveAll(hlsTmp)
				}
			}
		}
	}
	if ps.cleanBT {
		btPiecesBase := filepath.Join(m.store.DataDir(), "bt-pieces")
		btPieceDir := filepath.Join(btPiecesBase, ps.taskID)
		if util.IsSafeSubPath(btPiecesBase, btPieceDir) {
			_ = os.RemoveAll(btPieceDir)
		}
	}
	if ps.stalePartPath != "" {
		for _, base := range []string{ps.saveDir, ps.baseSaveDir} {
			if base != "" && util.IsSafeSubPath(base, ps.stalePartPath) {
				_ = os.Remove(ps.stalePartPath + ".vdlpart")
				_ = os.Remove(ps.stalePartPath + ".part")
				break
			}
		}
	}

	if ps.ctx.Err() != nil {
		m.finishTask(ps.taskID, ps.runID, ps.epoch, ps.ctx.Err(), ps.ctx.Err())
		return
	}

	m.mu.RLock()
	curTask, exists := m.tasks[ps.taskID]
	rt := m.running[ps.taskID]
	if !exists || m.deleting[ps.taskID] || rt == nil || rt.runID != ps.runID {
		m.mu.RUnlock()
		return
	}
	taskCopy := curTask.Clone()
	m.mu.RUnlock()

	var runErr error

	switch taskCopy.Type {
	case model.TaskTypeBT:
		// Lazily hydrate TorrentData from BoltDB bucketTorrents only while BT engine starts.
		if len(taskCopy.TorrentData) == 0 {
			if td, err := m.store.LoadTorrentData(ps.taskID); err == nil && len(td) > 0 {
				taskCopy.TorrentData = td
			}
		}
		runErr = m.btEngine.Download(ps.ctx, taskCopy, btengine.Callbacks{
			OnProgress: func(u btengine.ProgressUpdate) {
				m.applyBTUpdate(ps.taskID, ps.runID, ps.epoch, u)
			},
			CheckDuplicateHashes: func(v1, v2 string) error {
				m.mu.Lock()
				defer m.mu.Unlock()
				for otherID, existing := range m.tasks {
					if otherID == ps.taskID || m.deleting[otherID] || existing.Status == model.StatusTrashed {
						continue
					}
					if existing.Type == model.TaskTypeBT && btHashesConflict(v1, v2, existing.BTInfoHash, existing.BTInfoHashV2) {
						return fmt.Errorf("相同 InfoHash 的 BT/磁力任务已存在：%s", existing.Filename)
					}
				}
				if cur, ok := m.tasks[ps.taskID]; ok {
					changed := false
					if v1 != "" && cur.BTInfoHash != v1 {
						cur.BTInfoHash = v1
						changed = true
					} else if cur.BTInfoHash == "" && v2 != "" {
						cur.BTInfoHash = v2
						changed = true
					}
					if v2 != "" && cur.BTInfoHashV2 != v2 {
						cur.BTInfoHashV2 = v2
						changed = true
					}
					if changed {
						m.taskRev[ps.taskID]++
					}
				}
				return nil
			},
		})
	case model.TaskTypeHLS:
		runErr = m.hlsEngine.Download(ps.ctx, taskCopy, ps.taskLimiter, ps.hlsConc, hlsengine.Callbacks{
			OnProgress: func(u hlsengine.ProgressUpdate) {
				m.applyHLSUpdate(ps.taskID, ps.runID, ps.epoch, u)
			},
		})
	default:
		runErr = m.httpEngine.Download(ps.ctx, taskCopy, ps.taskLimiter, httpengine.Callbacks{
			OnProgress: func(u httpengine.ProgressUpdate) {
				m.applyHTTPUpdate(ps.taskID, ps.runID, ps.epoch, u, false)
			},
			OnPersist: func(u httpengine.ProgressUpdate) {
				m.applyHTTPUpdate(ps.taskID, ps.runID, ps.epoch, u, true)
			},
		})
		var hlsDetected *httpengine.DetectedHLSError
		if errors.As(runErr, &hlsDetected) && ps.ctx.Err() == nil {
			if hlsDetected.FinalURL != "" {
				if herr := hlsengine.ValidateRedirectHandoff(taskCopy.URL, hlsDetected.FinalURL); herr != nil {
					runErr = fmt.Errorf("blocked HLS handoff: %w", herr)
					hlsDetected = nil
				}
			}
			// When HLS was only guessed via #EXTM3U magic bytes (not .m3u8 URL / mpegurl MIME),
			// verify the full body parses as a valid HLS playlist before permanently promoting;
			// otherwise download cleanly as a regular HTTP file (R16-01).
			if hlsDetected != nil && hlsDetected.MagicSniffed {
				probeURL := hlsDetected.FinalURL
				if probeURL == "" {
					probeURL = taskCopy.URL
				}
				detLevel := httpengine.EffectiveTaintLevel(hlsDetected.RedirectTainted, hlsDetected.RedirectTaintLevel)
				scopedHeaders := httpengine.ScopeHeadersForRedirectLevel(taskCopy.URL, probeURL, detLevel, taskCopy.Headers)
				if _, herr := m.hlsEngine.Probe(ps.ctx, probeURL, scopedHeaders); herr != nil {
					if errors.Is(herr, hlsengine.ErrInvalidPlaylist) {
						hlsDetected = nil
						runErr = m.httpEngine.Download(httpengine.WithSkipHLSMagicDetect(ps.ctx), taskCopy, ps.taskLimiter, httpengine.Callbacks{
							OnProgress: func(u httpengine.ProgressUpdate) {
								m.applyHTTPUpdate(ps.taskID, ps.runID, ps.epoch, u, false)
							},
							OnPersist: func(u httpengine.ProgressUpdate) {
								m.applyHTTPUpdate(ps.taskID, ps.runID, ps.epoch, u, true)
							},
						})
					} else {
						runErr = herr
						hlsDetected = nil
					}
				}
			}
			if hlsDetected != nil {
				hlsCopy, hlsConc := m.promoteTaskToHLS(ps.taskID, ps.runID, hlsDetected)
				if hlsCopy != nil {
					runErr = m.hlsEngine.Download(ps.ctx, hlsCopy, ps.taskLimiter, hlsConc, hlsengine.Callbacks{
						OnProgress: func(u hlsengine.ProgressUpdate) {
							m.applyHLSUpdate(ps.taskID, ps.runID, ps.epoch, u)
						},
					})
				}
			}
		}
	}

	m.finishTask(ps.taskID, ps.runID, ps.epoch, runErr, ps.ctx.Err())
}

func (m *Manager) promoteTaskToHLS(id string, runID uint64, det *httpengine.DetectedHLSError) (*model.Task, int) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	rt := m.running[id]
	if !ok || m.deleting[id] || rt == nil || rt.runID != runID {
		m.mu.Unlock()
		return nil, 0
	}
	// Preserve original gateway t.URL so retries can refresh expired presigned CDN redirects.
	if det.FinalURL != "" {
		t.FinalURL = det.FinalURL
	}
	if detLvl := httpengine.EffectiveTaintLevel(det.RedirectTainted, det.RedirectTaintLevel); detLvl > t.RedirectTaintLevel {
		t.RedirectTaintLevel = detLvl
		t.RedirectTainted = true
	}
	oldPart := ""
	if t.FilePath != "" && t.CompletedAt == nil {
		oldPart = t.FilePath
	}
	oldSaveDir := t.SaveDir
	oldBaseDir := t.BaseSaveDir

	t.Type = model.TaskTypeHLS
	t.Category = "video"
	t.MimeType = "video/mp4"
	if !t.CustomFilename && det.Filename != "" && det.Filename != "download" {
		t.Filename = util.NormalizeHLSFilename(det.Filename, m.settings.FFmpegPath)
	} else {
		t.Filename = util.NormalizeHLSFilename(t.Filename, m.settings.FFmpegPath)
	}
	// Deferred AutoCategorize: always re-route SaveDir to <BaseSaveDir>/video before HLS creates temp dir (R14-14).
	if t.AutoCategorize && strings.TrimSpace(t.BaseSaveDir) != "" {
		t.SaveDir = filepath.Join(t.BaseSaveDir, "video")
	}
	t.FilePath = ""
	t.Segments = nil
	t.TotalSize = -1
	t.Downloaded = 0
	t.ETag = ""
	t.LastModified = ""
	t.Resumable = true
	// Switch default HTTP connection count to HLSConcurrency unless user already diverged.
	hlsConc := m.settings.HLSConcurrency
	if hlsConc < 1 {
		hlsConc = 8
	}
	if t.Connections == m.settings.DefaultConnections || t.Connections < 1 {
		t.Connections = hlsConc
	} else {
		hlsConc = t.Connections
	}
	t.UpdatedAt = time.Now()
	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if oldPart != "" {
		for _, base := range []string{oldSaveDir, oldBaseDir} {
			if base != "" && util.IsSafeSubPath(base, oldPart) {
				_ = os.Remove(oldPart + ".vdlpart")
				_ = os.Remove(oldPart + ".part")
				break
			}
		}
	}

	m.persistTaskSnapshot(id)
	if onUpd != nil {
		onUpd(cp)
	}
	return cp, hlsConc
}

func (m *Manager) applyHTTPUpdate(id string, runID, epoch uint64, u httpengine.ProgressUpdate, persist bool) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	rt := m.running[id]
	isCurrent := rt != nil && rt.runID == runID
	// Allow a just-paused or deleting run to flush its final offsets/FilePath ONLY when no Retry/Trash reset occurred (epoch matches).
	if !isCurrent && (!persist || m.resetEpoch[id] != epoch || t.Status == model.StatusTrashed) {
		m.mu.Unlock()
		return
	}
	isDeleting := m.deleting[id]

	t.TotalSize = u.TotalSize
	t.Downloaded = u.Downloaded
	t.Resumable = u.Resumable
	if uLvl := httpengine.EffectiveTaintLevel(u.RedirectTainted, u.RedirectTaintLevel); isCurrent || uLvl > t.RedirectTaintLevel {
		t.RedirectTaintLevel = uLvl
		t.RedirectTainted = uLvl > 0
	}
	if u.ValidatorsResolved {
		t.ETag = u.ETag
		t.LastModified = u.LastModified
	} else {
		if u.ETag != "" {
			t.ETag = u.ETag
		}
		if u.LastModified != "" {
			t.LastModified = u.LastModified
		}
	}
	if u.FinalURL != "" && (isCurrent || t.FinalURL != "") {
		t.FinalURL = u.FinalURL
	}
	if u.SaveDir != "" {
		t.SaveDir = u.SaveDir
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
		if persist && !isDeleting {
			rt.lastPersist = time.Now()
		}
	}
	t.UpdatedAt = time.Now()
	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if persist && !isDeleting {
		m.persistTaskSnapshot(id)
	}
	if isCurrent && !isDeleting && onUpd != nil {
		onUpd(cp)
	}
}

func (m *Manager) applyHLSUpdate(id string, runID, epoch uint64, u hlsengine.ProgressUpdate) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	rt := m.running[id]
	isCurrent := rt != nil && rt.runID == runID
	// Allow a just-paused or deleting HLS run to flush its final FilePath/progress when epoch still matches (R14-14).
	if !isCurrent && (m.resetEpoch[id] != epoch || t.Status == model.StatusTrashed) {
		m.mu.Unlock()
		return
	}
	isDeleting := m.deleting[id]

	metaChanged := false
	t.HLSTotalSegments = u.TotalSegments
	t.HLSDoneSegments = u.DoneSegments
	t.Downloaded = u.Downloaded
	t.TotalSize = u.TotalSize
	t.HLSEncrypted = u.Encrypted
	if u.Variant != "" && u.Variant != t.HLSVariant {
		t.HLSVariant = u.Variant
		metaChanged = true
	}
	if u.FilePath != "" && u.FilePath != t.FilePath {
		t.FilePath = u.FilePath
		metaChanged = true
	}
	if u.Filename != "" && u.Filename != t.Filename {
		t.Filename = u.Filename
		metaChanged = true
	}
	if isCurrent {
		t.Speed = u.Speed
		t.ETA = u.ETA
		t.ActiveConns = u.ActiveConns
		if u.Merging && t.Status == model.StatusActive {
			t.Status = model.StatusMerging
			metaChanged = true
		}
	}
	now := time.Now()
	t.UpdatedAt = now
	m.taskRev[id]++
	shouldPersist := !isDeleting && (metaChanged || (isCurrent && now.Sub(rt.lastPersist) >= progressPersistInterval))
	if shouldPersist && isCurrent {
		rt.lastPersist = now
	}
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	m.mu.Unlock()

	if shouldPersist {
		m.persistTaskSnapshot(id)
	}
	if isCurrent && !isDeleting && onUpd != nil {
		onUpd(cp)
	}
}

func (m *Manager) applyBTUpdate(id string, runID, epoch uint64, u btengine.ProgressUpdate) {
	m.mu.Lock()
	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	rt := m.running[id]
	isCurrent := rt != nil && rt.runID == runID
	// Allow a just-paused or deleting BT run to flush its allocated FilePath/SaveDir/InfoHash when epoch still matches (R14-14).
	if !isCurrent && (m.resetEpoch[id] != epoch || t.Status == model.StatusTrashed) {
		m.mu.Unlock()
		return
	}
	isDeleting := m.deleting[id]

	metaChanged := false
	if u.InfoHash != "" && u.InfoHash != t.BTInfoHash {
		t.BTInfoHash = u.InfoHash
		metaChanged = true
	}
	if u.InfoHashV2 != "" && u.InfoHashV2 != t.BTInfoHashV2 {
		t.BTInfoHashV2 = u.InfoHashV2
		metaChanged = true
	}
	if u.SaveDir != "" && u.SaveDir != t.SaveDir {
		t.SaveDir = u.SaveDir
		metaChanged = true
	}
	if u.Filename != "" && u.Filename != t.Filename {
		t.Filename = u.Filename
		t.Category = util.DetectCategory(t.Filename, t.Type)
		metaChanged = true
	}
	if u.FilePath != "" && u.FilePath != t.FilePath {
		t.FilePath = u.FilePath
		metaChanged = true
	}
	t.TotalSize = u.TotalSize
	t.Downloaded = u.Downloaded
	t.Uploaded = u.Uploaded
	t.Ratio = u.Ratio
	if u.FilesUpdated || len(u.Files) > 0 {
		t.BTFiles = u.Files
	}

	enteredSeeding := false
	firstCompleted := false
	now := time.Now()
	if isCurrent {
		t.Speed = u.Speed
		t.UploadSpeed = u.UploadSpeed
		t.ETA = u.ETA
		t.Peers = u.Peers
		t.Seeds = u.Seeds
		t.ActiveConns = u.Peers
		if u.Seeding && t.Status == model.StatusActive {
			t.Status = model.StatusSeeding
			if t.CompletedAt == nil {
				t.CompletedAt = &now
				t.StripSensitiveHeaders()
				firstCompleted = true
			}
			metaChanged = true
			enteredSeeding = true
		}
	}
	t.UpdatedAt = now
	m.taskRev[id]++
	shouldPersist := !isDeleting && (metaChanged || (isCurrent && now.Sub(rt.lastPersist) >= progressPersistInterval))
	if shouldPersist && isCurrent {
		rt.lastPersist = now
	}
	var cp *model.Task
	if isCurrent && !isDeleting && len(t.BTFiles) > 200 && !u.FilesUpdated && !metaChanged && !enteredSeeding && !firstCompleted {
		cp = t.CloneWithoutBTFiles()
	} else {
		cp = t.Clone()
	}
	onUpd := m.handlers.OnTaskUpdated
	onComp := m.handlers.OnTaskCompleted
	m.mu.Unlock()

	if shouldPersist {
		m.persistTaskSnapshot(id)
	}
	if isCurrent && !isDeleting && onUpd != nil {
		onUpd(cp)
	}
	if isCurrent && !isDeleting && firstCompleted && onComp != nil {
		onComp(cp)
	}
	if isCurrent && !isDeleting && enteredSeeding {
		m.scheduleNext()
	}
}

func (m *Manager) finishTask(id string, runID, epoch uint64, runErr error, ctxErr error) {
	m.mu.Lock()
	if m.deleting[id] {
		if rt, active := m.running[id]; active && rt.runID == runID {
			delete(m.running, id)
		}
		m.mu.Unlock()
		return
	}
	rt, active := m.running[id]
	if active && rt.runID == runID {
		delete(m.running, id)
	} else if runErr == nil {
		// PauseTask/PauseAll (even followed by ResumeTask parking a successor run at <-ps.prevDone)
		// may have detached or replaced m.running[id] after Run 1 already committed the final file to disk;
		// cancel any parked successor run and reconcile to StatusCompleted when no reset/trash occurred (R13-14, R14-14).
		t, ok := m.tasks[id]
		if !ok || m.resetEpoch[id] != epoch || t.Status == model.StatusTrashed {
			m.mu.Unlock()
			return
		}
		if rt != nil && rt.runID != runID {
			rt.cancel()
			delete(m.running, id)
		}
	} else {
		m.mu.Unlock()
		return
	}

	t, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		m.scheduleNext()
		return
	}
	// Never resurrect a task that was moved to Trash.
	if t.Status == model.StatusTrashed {
		resetTransientMetrics(t, t.CompletedAt != nil)
		t.UpdatedAt = time.Now()
		m.taskRev[id]++
		m.mu.Unlock()
		m.persistTaskSnapshot(id)
		m.scheduleNext()
		return
	}

	var completed bool
	if runErr == nil {
		now := time.Now()
		alreadyCompleted := t.CompletedAt != nil
		t.Status = model.StatusCompleted
		resetTransientMetrics(t, true)
		t.Error = ""
		t.NeedsFullReset = false
		if t.TotalSize > 0 && t.Downloaded < t.TotalSize {
			t.Downloaded = t.TotalSize
		} else if t.TotalSize < 0 && t.Downloaded > 0 {
			t.TotalSize = t.Downloaded
		}
		if !alreadyCompleted {
			t.CompletedAt = &now
			completed = true
		}
		t.UpdatedAt = now
		t.StripSensitiveHeaders()
	} else if errors.Is(runErr, context.Canceled) || ctxErr != nil {
		if t.CompletedAt != nil {
			t.Status = model.StatusCompleted
			resetTransientMetrics(t, true)
		} else {
			t.Status = model.StatusPaused
			resetTransientMetrics(t, false)
		}
		t.UpdatedAt = time.Now()
	} else {
		t.Status = model.StatusError
		t.Error = runErr.Error()
		if errors.Is(runErr, httpengine.ErrServerIgnoredRange) || errors.Is(runErr, httpengine.ErrResourceModified) {
			t.NeedsFullReset = true
		}
		resetTransientMetrics(t, false)
		t.UpdatedAt = time.Now()
	}

	m.taskRev[id]++
	cp := t.Clone()
	onUpd := m.handlers.OnTaskUpdated
	onComp := m.handlers.OnTaskCompleted
	m.mu.Unlock()

	m.persistTaskSnapshot(id)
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
