package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"velodown/internal/api"
	"velodown/internal/clipboard"
	"velodown/internal/config"
	"velodown/internal/manager"
	"velodown/internal/model"
	"velodown/internal/store"
	"velodown/internal/tray"
	"velodown/internal/util"
)

const (
	AppVersion         = "1.0.0"
	maxCLITorrentBytes = 16 * 1024 * 1024
)

type App struct {
	ctx         context.Context
	startupDone chan struct{}
	mgr         *manager.Manager
	apiSrv      *api.Server
	clip        *clipboard.Watcher
	clipCancel  context.CancelFunc
	sysTray     *tray.Tray
	quitting    atomic.Bool

	cliMu          sync.Mutex
	frontendReady  bool
	pendingCLI     []string
	pendingPrompts []model.IncomingPrompt
}

func NewApp(startupArgs ...[]string) *App {
	a := &App{
		startupDone: make(chan struct{}),
	}
	if len(startupArgs) > 0 && len(startupArgs[0]) > 1 {
		a.pendingCLI = filterCLIArgs(startupArgs[0][1:])
	}
	return a
}

// waitReady blocks until Wails OnStartup finishes initializing Manager & API subsystems
// (no-op in unit tests where startupDone is nil) (R14-04).
func (a *App) waitReady() *manager.Manager {
	if a.startupDone != nil {
		<-a.startupDone
	}
	return a.mgr
}

func filterCLIArgs(rawArgs []string) []string {
	return filterCLIArgsWithDir(rawArgs, "")
}

func filterCLIArgsWithDir(rawArgs []string, workDir string) []string {
	var valid []string
	for _, raw := range rawArgs {
		arg := strings.TrimSpace(raw)
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		lower := strings.ToLower(arg)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			if u, err := url.Parse(arg); err == nil && u.Host != "" {
				valid = append(valid, arg)
			}
			continue
		}
		if strings.HasPrefix(lower, "magnet:") {
			valid = append(valid, arg)
			continue
		}
		if strings.HasSuffix(lower, ".torrent") {
			resolved := arg
			if !filepath.IsAbs(resolved) && strings.TrimSpace(workDir) != "" {
				resolved = filepath.Join(workDir, resolved)
			}
			if st, err := os.Stat(resolved); err == nil && !st.IsDir() {
				valid = append(valid, resolved)
			}
		}
	}
	return valid
}

func (a *App) getCtx() context.Context {
	a.cliMu.Lock()
	ctx := a.ctx
	a.cliMu.Unlock()
	return ctx
}

func (a *App) handleCLIArgs(args []string) {
	if a.mgr == nil || len(args) == 0 {
		return
	}
	var urls []string
	for _, arg := range args {
		lower := strings.ToLower(arg)
		if strings.HasSuffix(lower, ".torrent") && !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "magnet:") {
			st, err := os.Stat(arg)
			if err != nil || st.IsDir() || st.Size() <= 0 || st.Size() > maxCLITorrentBytes {
				continue
			}
			raw, err := os.ReadFile(arg)
			if err != nil {
				continue
			}
			customName := false
			a.mgr.EmitIncomingPrompt(model.AddTaskRequest{
				TorrentBase64:  base64.StdEncoding.EncodeToString(raw),
				Filename:       filepath.Base(arg),
				CustomFilename: &customName,
				Type:           model.TaskTypeBT,
				Source:         "cli",
			}, "cli")
			continue
		}
		urls = append(urls, arg)
	}
	if len(urls) == 1 {
		a.mgr.EmitIncomingPrompt(model.AddTaskRequest{
			URL:    urls[0],
			Source: "cli",
		}, "cli")
	} else if len(urls) > 1 {
		if ctx := a.getCtx(); ctx != nil {
			wailsruntime.EventsEmit(ctx, "cli:batch", urls)
		}
	}
}

func (a *App) startup(ctx context.Context) {
	if a.startupDone != nil {
		defer close(a.startupDone)
	}
	a.cliMu.Lock()
	a.ctx = ctx
	a.cliMu.Unlock()

	dataDir := config.DefaultDataDir()
	st, err := store.Open(dataDir)
	if err != nil {
		// Fallback to local ./data directory if user config dir fails
		st, err = store.Open(filepath.Join(".", "data"))
		if err != nil {
			panic(fmt.Errorf("failed to open database: %w", err))
		}
	}

	mgr, err := manager.New(st, manager.EventHandlers{})
	if err != nil {
		panic(fmt.Errorf("failed to init download manager: %w", err))
	}
	a.mgr = mgr

	a.apiSrv = api.New(mgr, func() {
		a.ShowWindow()
	})
	a.wirePortApplier()

	settings := mgr.GetSettings()

	// Initialize clipboard watcher and system tray BEFORE wiring Manager event handlers so
	// statsLoop / OnSettingsSaved callbacks never race on a.sysTray or a.clip fields (R13-15).
	clipCtx, clipCancel := context.WithCancel(context.Background())
	a.clipCancel = clipCancel
	a.clip = clipboard.NewWatcher(settings.ClipboardMonitor, settings.ClipboardExtensions, func(urls []string) {
		if len(urls) == 1 {
			a.mgr.EmitIncomingPrompt(model.AddTaskRequest{
				URL:    urls[0],
				Source: "clipboard",
			}, "clipboard")
		} else if len(urls) > 1 {
			if c := a.getCtx(); c != nil {
				wailsruntime.EventsEmit(c, "clipboard:batch", urls)
			}
		}
	})

	a.sysTray = tray.Start(mgr.DataDir(), tray.Actions{
		OnShow: func() {
			a.ShowWindow()
		},
		OnNewTask: func() {
			a.ShowWindow()
			if c := a.getCtx(); c != nil {
				wailsruntime.EventsEmit(c, "ui:open-new-task", true)
			}
		},
		OnPauseAll: func() {
			a.mgr.PauseAll()
		},
		OnResumeAll: func() {
			a.mgr.ResumeAll()
		},
		OnQuit: func() {
			a.QuitApp()
		},
	})

	mgr.SetHandlers(manager.EventHandlers{
		OnTaskAdded: func(task *model.Task) {
			safe := task.RedactedClone()
			if c := a.getCtx(); c != nil {
				wailsruntime.EventsEmit(c, "task:added", safe)
			}
			a.apiSrv.BroadcastEvent("task_added", safe)
		},
		OnTaskUpdated: func(task *model.Task) {
			safe := task.RedactedClone()
			if c := a.getCtx(); c != nil {
				wailsruntime.EventsEmit(c, "task:updated", safe)
			}
			a.apiSrv.BroadcastEvent("task_updated", safe)
		},
		OnTaskRemoved: func(id string) {
			if c := a.getCtx(); c != nil {
				wailsruntime.EventsEmit(c, "task:removed", id)
			}
			a.apiSrv.BroadcastEvent("task_removed", map[string]string{"id": id})
		},
		OnTaskCompleted: func(task *model.Task) {
			safe := task.RedactedClone()
			if c := a.getCtx(); c != nil {
				wailsruntime.EventsEmit(c, "task:completed", safe)
			}
			a.apiSrv.BroadcastEvent("task_completed", safe)
		},
		OnStats: func(stats model.GlobalStats) {
			if c := a.getCtx(); c != nil {
				wailsruntime.EventsEmit(c, "stats:update", stats)
			}
			a.apiSrv.BroadcastEvent("stats", stats)
			if a.sysTray != nil {
				if stats.ActiveCount > 0 {
					a.sysTray.UpdateTooltip(fmt.Sprintf("VeloDown - %d 个任务进行中 (%s/s)", stats.ActiveCount, formatBytesShort(stats.DownloadSpeed)))
				} else {
					a.sysTray.UpdateTooltip("VeloDown 下载器 - 就绪")
				}
			}
		},
		OnIncomingPrompt: func(prompt model.IncomingPrompt) {
			a.dispatchIncomingPrompt(prompt)
		},
		OnSettingsSaved: func(s model.Settings) {
			if a.clip != nil {
				a.clip.SetEnabled(s.ClipboardMonitor)
				a.clip.SetExtensions(s.ClipboardExtensions)
			}
		},
	})

	_ = a.apiSrv.Start(settings.APIPort)
	go a.clip.Run(clipCtx)
}

func (a *App) beforeClose(ctx context.Context) (prevent bool) {
	if a.quitting.Load() {
		return false
	}
	mgr := a.waitReady()
	if mgr != nil && mgr.GetSettings().MinimizeToTray {
		wailsruntime.WindowHide(ctx)
		return true
	}
	return false
}

func (a *App) shutdown(ctx context.Context) {
	a.waitReady()
	if a.clipCancel != nil {
		a.clipCancel()
	}
	if a.sysTray != nil {
		a.sysTray.Stop()
	}
	if a.apiSrv != nil {
		a.apiSrv.Stop()
	}
	if a.mgr != nil {
		a.mgr.Shutdown()
	}
}

func (a *App) dispatchIncomingPrompt(prompt model.IncomingPrompt) {
	a.cliMu.Lock()
	if !a.frontendReady || a.ctx == nil {
		// Buffer cold-wake browser confirmation prompts until React registers EventsOn listeners.
		a.pendingPrompts = append(a.pendingPrompts, prompt)
		a.cliMu.Unlock()
		return
	}
	ctx := a.ctx
	a.cliMu.Unlock()
	wailsruntime.EventsEmit(ctx, "prompt:incoming", prompt)
}

func (a *App) onSecondInstance(data optionsSecondInstance) {
	a.waitReady()
	a.ShowWindow()
	if len(data.Args) > 0 {
		// Wails SecondInstanceData.Args already strips os.Args[0] (single_instance.go:50) (R14-03).
		valid := filterCLIArgsWithDir(data.Args, data.WorkingDirectory)
		if len(valid) > 0 {
			a.cliMu.Lock()
			if !a.frontendReady {
				a.pendingCLI = append(a.pendingCLI, valid...)
				a.cliMu.Unlock()
				return
			}
			a.cliMu.Unlock()
			a.handleCLIArgs(valid)
		}
	}
}

type optionsSecondInstance struct {
	Args             []string
	WorkingDirectory string
}

// IgnoreClipboardText prevents VeloDown's clipboard monitor from re-triggering on links
// copied from inside the VeloDown UI itself.
func (a *App) IgnoreClipboardText(text string) {
	a.waitReady()
	if a.clip != nil {
		a.clip.IgnoreText(text)
	}
}

// FlushStartupArgs drains any buffered cold-start CLI args and cold-wake browser takeover
// prompts in FIFO order before flipping frontendReady, preventing lost or out-of-order events.
func (a *App) FlushStartupArgs() {
	if a.waitReady() == nil {
		return
	}
	ctx := a.getCtx()
	if ctx == nil {
		return
	}
	for {
		a.cliMu.Lock()
		prompts := a.pendingPrompts
		a.pendingPrompts = nil
		args := a.pendingCLI
		a.pendingCLI = nil
		if len(prompts) == 0 && len(args) == 0 {
			a.frontendReady = true
			a.cliMu.Unlock()
			return
		}
		a.cliMu.Unlock()

		for _, p := range prompts {
			wailsruntime.EventsEmit(ctx, "prompt:incoming", p)
		}
		if len(args) > 0 {
			a.handleCLIArgs(args)
		}
	}
}

func (a *App) ShowWindow() {
	ctx := a.getCtx()
	if ctx == nil {
		return
	}
	wailsruntime.WindowUnminimise(ctx)
	wailsruntime.WindowShow(ctx)
	wailsruntime.WindowSetAlwaysOnTop(ctx, true)
	wailsruntime.WindowSetAlwaysOnTop(ctx, false)
}

func (a *App) QuitApp() {
	a.quitting.Store(true)
	if ctx := a.getCtx(); ctx != nil {
		wailsruntime.Quit(ctx)
	}
}

// --- Frontend Wails Bindings ---

func (a *App) ListTasks() []*model.Task {
	mgr := a.waitReady()
	if mgr == nil {
		return []*model.Task{}
	}
	tasks := mgr.ListTasks()
	out := make([]*model.Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.RedactedClone())
	}
	return out
}

func (a *App) GetStats() model.GlobalStats {
	mgr := a.waitReady()
	if mgr == nil {
		return model.GlobalStats{}
	}
	return mgr.GetStats()
}

func (a *App) GetSettings() model.Settings {
	mgr := a.waitReady()
	if mgr == nil {
		return config.DefaultSettings()
	}
	return mgr.GetSettings()
}

func (a *App) wirePortApplier() {
	if a.mgr == nil || a.apiSrv == nil {
		return
	}
	a.mgr.SetPortApplier(func(oldPort, newPort int, rollback bool) error {
		if err := a.apiSrv.Start(newPort); err != nil {
			if rollback {
				// If re-binding the previous port fails during BoltDB save rollback, tear down
				// the uncommitted listener rather than serving on an unpersisted port (R13-12).
				a.apiSrv.StopListener(fmt.Sprintf("本地 API 端口回滚至 %d 失败：%v", newPort, err))
			}
			return fmt.Errorf("本地 API 端口 %d 已被占用或无法监听：%w", newPort, err)
		}
		return nil
	})
}

func (a *App) UpdateSettings(s model.Settings) (model.Settings, error) {
	if a.waitReady() == nil {
		return config.DefaultSettings(), fmt.Errorf("下载管理器尚未就绪")
	}
	a.wirePortApplier()
	current := a.mgr.GetSettings()
	saved, err := a.mgr.UpdateSettings(s)
	if err != nil {
		if saved.APIToken == "" {
			return a.mgr.GetSettings(), err
		}
		return saved, err
	}
	if a.apiSrv != nil {
		// Retry binding if API server was previously down even when port number did not change.
		if running, _, _ := a.apiSrv.Status(); !running {
			_ = a.apiSrv.Start(saved.APIPort)
		}
		if saved.APIToken != current.APIToken || !strings.EqualFold(saved.AllowedExtensionID, current.AllowedExtensionID) {
			a.apiSrv.CloseWebSockets()
		}
	}
	return saved, nil
}

// SetTheme atomically updates only the UI theme without risking clobbering other settings or APIToken.
func (a *App) SetTheme(theme string) (model.Settings, error) {
	if a.waitReady() == nil {
		return config.DefaultSettings(), fmt.Errorf("下载管理器尚未就绪")
	}
	return a.mgr.SetTheme(theme)
}

func (a *App) RegenerateAPIToken() (model.Settings, error) {
	if a.waitReady() == nil {
		return config.DefaultSettings(), fmt.Errorf("下载管理器尚未就绪")
	}
	saved, err := a.mgr.RegenerateAPIToken()
	if err == nil && a.apiSrv != nil {
		a.apiSrv.CloseWebSockets()
	}
	return saved, err
}

func (a *App) ProbeURL(rawURL string, headers map[string]string) (*model.ProbeResult, error) {
	if a.waitReady() == nil {
		return nil, fmt.Errorf("下载管理器尚未就绪")
	}
	ctx := a.getCtx()
	if ctx == nil {
		ctx = context.Background()
	}
	return a.mgr.Probe(ctx, rawURL, headers)
}

func (a *App) AddTask(req model.AddTaskRequest) (*model.Task, error) {
	if a.waitReady() == nil {
		return nil, fmt.Errorf("下载管理器尚未就绪")
	}
	t, err := a.mgr.AddTask(req)
	if err != nil {
		return nil, err
	}
	return t.RedactedClone(), nil
}

func (a *App) AddBatchURLs(rawText, saveDir string, connections int) ([]*model.Task, error) {
	return a.AddBatchURLsWithOptions(rawText, saveDir, connections, 0, true)
}

func (a *App) AddBatchURLsWithOptions(rawText string, saveDir string, connections int, speedLimit int64, autoStart bool) ([]*model.Task, error) {
	if a.waitReady() == nil {
		return nil, fmt.Errorf("下载管理器尚未就绪")
	}
	tasks, err := a.mgr.AddBatchWithOptions(rawText, saveDir, connections, speedLimit, autoStart)
	if err != nil {
		return nil, err
	}
	out := make([]*model.Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.RedactedClone())
	}
	return out, nil
}

func (a *App) ExpandBatchPreview(rawText string) []string {
	return util.ExpandBatchURLs(rawText)
}

func (a *App) PauseTask(id string) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	return a.mgr.PauseTask(id)
}

func (a *App) ResumeTask(id string) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	return a.mgr.ResumeTask(id)
}

func (a *App) RetryTask(id string) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	return a.mgr.RetryTask(id)
}

func (a *App) PauseAll() {
	if a.waitReady() != nil {
		a.mgr.PauseAll()
	}
}

func (a *App) ResumeAll() {
	if a.waitReady() != nil {
		a.mgr.ResumeAll()
	}
}

func (a *App) TrashTask(id string) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	return a.mgr.TrashTask(id)
}

func (a *App) RestoreTask(id string) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	return a.mgr.RestoreTask(id)
}

func (a *App) DeleteTask(id string, deleteFiles bool) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	return a.mgr.DeleteTask(id, deleteFiles)
}

func (a *App) ClearCompleted() {
	if a.waitReady() != nil {
		a.mgr.ClearCompleted()
	}
}

func (a *App) EmptyTrash(deleteFiles bool) {
	if a.waitReady() != nil {
		a.mgr.EmptyTrash(deleteFiles)
	}
}

func resolveExistingDirectory(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	cur, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return ""
	}
	for {
		if st, err := os.Stat(cur); err == nil && st.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func (a *App) SelectDirectory(defaultDir string) (string, error) {
	mgr := a.waitReady()
	startDir := resolveExistingDirectory(defaultDir)
	if startDir == "" && mgr != nil {
		startDir = resolveExistingDirectory(mgr.GetSettings().DefaultSaveDir)
	}
	return wailsruntime.OpenDirectoryDialog(a.getCtx(), wailsruntime.OpenDialogOptions{
		Title:            "选择下载保存目录",
		DefaultDirectory: startDir,
	})
}

func readTorrentFileLimited(p string) (map[string]string, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if st.IsDir() || st.Size() <= 0 {
		return nil, fmt.Errorf("无效的种子文件")
	}
	if st.Size() > maxCLITorrentBytes {
		return nil, fmt.Errorf("种子文件超过 16 MB 限制，已拒绝加载")
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"name":   filepath.Base(p),
		"path":   p,
		"base64": base64.StdEncoding.EncodeToString(raw),
	}, nil
}

func (a *App) SelectTorrentFile() (map[string]string, error) {
	p, err := wailsruntime.OpenFileDialog(a.getCtx(), wailsruntime.OpenDialogOptions{
		Title: "选择 BT 种子文件 (.torrent)",
		Filters: []wailsruntime.FileFilter{
			{DisplayName: "BitTorrent 文件 (*.torrent)", Pattern: "*.torrent"},
		},
	})
	if err != nil || p == "" {
		return nil, err
	}
	return readTorrentFileLimited(p)
}

func shouldPromptHighRiskOpen(target string) bool {
	// Multi-file BT directories (e.g. "Release.SiteName.com") open in Explorer rather than executing;
	// only trigger the high-risk executable prompt for non-directory targets (R16-05).
	if st, err := os.Lstat(target); err == nil && st.IsDir() {
		return false
	}
	return tray.IsHighRiskExecutable(target)
}

// OpenFile opens a completed task's downloaded file after verifying task ownership,
// saveDir path containment, and warning before running high-risk executable extensions.
func (a *App) OpenFile(taskID string) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	task := a.mgr.GetTask(taskID)
	if task == nil {
		return fmt.Errorf("未找到对应的下载任务")
	}
	if task.Status != model.StatusCompleted && !(task.Status == model.StatusSeeding && task.CompletedAt != nil) {
		return fmt.Errorf("任务尚未完成，无法直接打开")
	}
	target := task.FilePath
	if !util.IsSafeSubPath(task.SaveDir, target) {
		return fmt.Errorf("文件路径超出下载目录边界，已阻止打开")
	}
	if shouldPromptHighRiskOpen(target) {
		if ctx := a.getCtx(); ctx != nil {
			// On Windows, Wails WarningDialog maps to MB_OK (single button); QuestionDialog maps
			// to MB_YESNO and returns "Yes"/"No", defaulting safely to "No" (R13-02).
			choice, err := wailsruntime.MessageDialog(ctx, wailsruntime.MessageDialogOptions{
				Type:          wailsruntime.QuestionDialog,
				Title:         "安全提醒：即将运行可执行文件",
				Message:       fmt.Sprintf("文件「%s」属于可执行程序或脚本，直接运行可能存在安全风险。\n\n是否继续直接运行？选择「否」将改为在资源管理器中定位该文件。", filepath.Base(target)),
				DefaultButton: "No",
				CancelButton:  "No",
			})
			if err != nil || (choice != "Yes" && choice != "是") {
				return tray.RevealInExplorer(target)
			}
		} else {
			return tray.RevealInExplorer(target)
		}
	}
	return tray.OpenPath(target)
}

// RevealFile opens Windows Explorer on a task's downloaded file or strictly inside its save directory (R14-08).
func (a *App) RevealFile(taskID string) error {
	if a.waitReady() == nil {
		return fmt.Errorf("下载管理器尚未就绪")
	}
	task := a.mgr.GetTask(taskID)
	if task == nil {
		return fmt.Errorf("未找到对应的下载任务")
	}
	if task.FilePath != "" && util.IsSafeSubPath(task.SaveDir, task.FilePath) {
		return tray.RevealInExplorer(task.FilePath)
	}
	if task.SaveDir != "" {
		return tray.OpenDirectory(task.SaveDir)
	}
	return fmt.Errorf("任务保存路径不可用")
}

// BindExtensionID explicitly pins (or clears when empty) the allowed Chrome/Edge extension ID
// for local HTTP/WebSocket Origin checks without requiring velodown-native-host.exe (R6-03).
func (a *App) BindExtensionID(extensionID string) (model.Settings, error) {
	if a.waitReady() == nil {
		return config.DefaultSettings(), fmt.Errorf("下载管理器尚未就绪")
	}
	trimmed := strings.TrimSpace(extensionID)
	prev := a.mgr.GetSettings().AllowedExtensionID
	if prev == "" && a.apiSrv != nil {
		prev = a.apiSrv.EffectiveAllowedExtensionID()
	}
	if trimmed == "" {
		saved, err := a.mgr.SetAllowedExtensionID("")
		if err != nil {
			return saved, err
		}
		tray.RemoveStaleNativeHostManifest(a.mgr.DataDir(), "")
		if a.apiSrv != nil {
			a.apiSrv.InvalidateManifestCache()
			if prev != "" {
				a.apiSrv.CloseWebSockets()
			}
		}
		return saved, nil
	}
	normID, err := tray.NormalizeExtensionID(trimmed)
	if err != nil {
		return a.mgr.GetSettings(), err
	}
	saved, err := a.mgr.SetAllowedExtensionID(normID)
	if err != nil {
		return saved, err
	}
	// Purge any stale Native Host manifest still granting access to a previously bound extension ID (R7-04).
	tray.RemoveStaleNativeHostManifest(a.mgr.DataDir(), normID)
	if a.apiSrv != nil {
		a.apiSrv.InvalidateManifestCache()
		if !strings.EqualFold(prev, normID) {
			a.apiSrv.CloseWebSockets()
		}
	}
	return saved, nil
}

func (a *App) InstallNativeHost(extensionID string) (string, error) {
	if a.waitReady() == nil {
		return "", fmt.Errorf("下载管理器尚未就绪")
	}
	normID, err := tray.NormalizeExtensionID(extensionID)
	if err != nil {
		return "", err
	}
	// Pin local API CORS/WebSocket Origin allowlist first so live browser takeover works even if
	// velodown-native-host.exe has not been compiled in the current environment (R6-03).
	if _, err := a.BindExtensionID(normID); err != nil {
		return "", err
	}
	manifestPath, err := tray.InstallNativeHost(a.mgr.DataDir(), normID)
	if err != nil {
		return "", fmt.Errorf("已绑定扩展 ID（%s），但离线唤醒注册未完成：%w", normID, err)
	}
	if a.apiSrv != nil {
		a.apiSrv.InvalidateManifestCache()
	}
	return manifestPath, nil
}

func isExecutableFilePath(p string) bool {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" {
		return st.Mode()&0o111 != 0
	}
	switch strings.ToLower(filepath.Ext(p)) {
	case ".exe", ".bat", ".cmd", ".com":
		return true
	default:
		return false
	}
}

func isFFmpegAvailable(rawPath string) bool {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return false
	}
	if resolved, err := exec.LookPath(p); err == nil && resolved != "" {
		if isExecutableFilePath(resolved) {
			return true
		}
	}
	return isExecutableFilePath(p)
}

func (a *App) GetSystemInfo() model.SystemInfo {
	if a.waitReady() == nil {
		return model.SystemInfo{AppVersion: AppVersion}
	}
	s := a.mgr.GetSettings()
	exe, _ := os.Executable()
	extDir := ""
	if exe != "" {
		exeDir := filepath.Dir(exe)
		for _, cand := range []string{
			filepath.Join(exeDir, "extension"),
			filepath.Join(exeDir, "..", "..", "extension"),
		} {
			if abs, err := filepath.Abs(cand); err == nil {
				if st, err := os.Stat(abs); err == nil && st.IsDir() {
					extDir = abs
					break
				}
			}
		}
	}
	if extDir == "" {
		if wd, err := os.Getwd(); err == nil {
			cand := filepath.Join(wd, "extension")
			if _, err := os.Stat(cand); err == nil {
				extDir = cand
			}
		}
	}
	apiRunning := false
	apiPort := s.APIPort
	apiErr := ""
	effectiveExtID := s.AllowedExtensionID
	if a.apiSrv != nil {
		apiRunning, apiPort, apiErr = a.apiSrv.Status()
		if apiPort == 0 {
			apiPort = s.APIPort
		}
		if eff := a.apiSrv.EffectiveAllowedExtensionID(); eff != "" {
			effectiveExtID = eff
		}
	}
	return model.SystemInfo{
		AppVersion:           AppVersion,
		DataDir:              a.mgr.DataDir(),
		FFmpegAvailable:      isFFmpegAvailable(s.FFmpegPath),
		FFmpegPath:           s.FFmpegPath,
		APIPort:              apiPort,
		APIRunning:           apiRunning,
		APIError:             apiErr,
		NativeHostReady:      tray.IsNativeHostInstalled(a.mgr.DataDir(), effectiveExtID),
		EffectiveExtensionID: effectiveExtID,
		ExecutablePath:       exe,
		ExtensionDir:         extDir,
	}
}

func formatBytesShort(b int64) string {
	switch {
	case b >= 1024*1024*1024:
		return fmt.Sprintf("%.2f GB", float64(b)/(1024*1024*1024))
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.0f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
