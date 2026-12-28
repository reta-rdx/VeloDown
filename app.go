package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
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
	ctx        context.Context
	mgr        *manager.Manager
	apiSrv     *api.Server
	clip       *clipboard.Watcher
	clipCancel context.CancelFunc
	sysTray    *tray.Tray
	quitting   atomic.Bool

	cliMu      sync.Mutex
	pendingCLI []string
}

func NewApp(startupArgs ...[]string) *App {
	a := &App{}
	if len(startupArgs) > 0 && len(startupArgs[0]) > 1 {
		a.pendingCLI = filterCLIArgs(startupArgs[0][1:])
	}
	return a
}

func filterCLIArgs(rawArgs []string) []string {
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
			if st, err := os.Stat(arg); err == nil && !st.IsDir() {
				valid = append(valid, arg)
			}
		}
	}
	return valid
}

func (a *App) handleCLIArgs(args []string) {
	if a.mgr == nil || len(args) == 0 {
		return
	}
	var urls []string
	for _, arg := range args {
		lower := strings.ToLower(arg)
		if strings.HasSuffix(lower, ".torrent") && !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			st, err := os.Stat(arg)
			if err != nil || st.IsDir() || st.Size() <= 0 || st.Size() > maxCLITorrentBytes {
				continue
			}
			raw, err := os.ReadFile(arg)
			if err != nil {
				continue
			}
			a.mgr.EmitIncomingPrompt(model.AddTaskRequest{
				TorrentBase64: base64.StdEncoding.EncodeToString(raw),
				Filename:      filepath.Base(arg),
				Type:          model.TaskTypeBT,
				Source:        "cli",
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
	} else if len(urls) > 1 && a.ctx != nil {
		wailsruntime.EventsEmit(a.ctx, "clipboard:batch", urls)
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx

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

	mgr.SetHandlers(manager.EventHandlers{
		OnTaskAdded: func(task *model.Task) {
			safe := task.RedactedClone()
			wailsruntime.EventsEmit(a.ctx, "task:added", safe)
			a.apiSrv.BroadcastEvent("task_added", safe)
		},
		OnTaskUpdated: func(task *model.Task) {
			safe := task.RedactedClone()
			wailsruntime.EventsEmit(a.ctx, "task:updated", safe)
			a.apiSrv.BroadcastEvent("task_updated", safe)
		},
		OnTaskRemoved: func(id string) {
			wailsruntime.EventsEmit(a.ctx, "task:removed", id)
			a.apiSrv.BroadcastEvent("task_removed", map[string]string{"id": id})
		},
		OnTaskCompleted: func(task *model.Task) {
			safe := task.RedactedClone()
			wailsruntime.EventsEmit(a.ctx, "task:completed", safe)
			a.apiSrv.BroadcastEvent("task_completed", safe)
		},
		OnStats: func(stats model.GlobalStats) {
			wailsruntime.EventsEmit(a.ctx, "stats:update", stats)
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
			wailsruntime.EventsEmit(a.ctx, "prompt:incoming", prompt)
		},
		OnSettingsSaved: func(s model.Settings) {
			_ = a.apiSrv.Start(s.APIPort)
			if a.clip != nil {
				a.clip.SetEnabled(s.ClipboardMonitor)
				a.clip.SetExtensions(s.ClipboardExtensions)
			}
		},
	})

	settings := mgr.GetSettings()
	_ = a.apiSrv.Start(settings.APIPort)

	// Start Windows clipboard watcher
	clipCtx, clipCancel := context.WithCancel(context.Background())
	a.clipCancel = clipCancel
	a.clip = clipboard.NewWatcher(settings.ClipboardMonitor, settings.ClipboardExtensions, func(urls []string) {
		if len(urls) == 1 {
			a.mgr.EmitIncomingPrompt(model.AddTaskRequest{
				URL:    urls[0],
				Source: "clipboard",
			}, "clipboard")
		} else if len(urls) > 1 {
			wailsruntime.EventsEmit(a.ctx, "clipboard:batch", urls)
		}
		a.ShowWindow()
	})
	go a.clip.Run(clipCtx)

	// Start Windows system tray
	a.sysTray = tray.Start(mgr.DataDir(), tray.Actions{
		OnShow: func() {
			a.ShowWindow()
		},
		OnNewTask: func() {
			a.ShowWindow()
			wailsruntime.EventsEmit(a.ctx, "ui:open-new-task", true)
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
}

func (a *App) beforeClose(ctx context.Context) (prevent bool) {
	if a.quitting.Load() {
		return false
	}
	if a.mgr != nil && a.mgr.GetSettings().MinimizeToTray {
		wailsruntime.WindowHide(ctx)
		return true
	}
	return false
}

func (a *App) shutdown(ctx context.Context) {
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

func (a *App) onSecondInstance(data optionsSecondInstance) {
	a.ShowWindow()
	if len(data.Args) > 1 {
		valid := filterCLIArgs(data.Args[1:])
		if len(valid) > 0 {
			a.handleCLIArgs(valid)
		}
	}
}

type optionsSecondInstance struct {
	Args []string
}

// FlushStartupArgs dispatches any valid URL or .torrent file passed on cold start
// once the frontend has mounted and subscribed to Wails runtime events.
func (a *App) FlushStartupArgs() {
	a.cliMu.Lock()
	args := a.pendingCLI
	a.pendingCLI = nil
	a.cliMu.Unlock()
	if len(args) > 0 {
		a.handleCLIArgs(args)
	}
}

func (a *App) ShowWindow() {
	if a.ctx == nil {
		return
	}
	wailsruntime.WindowUnminimise(a.ctx)
	wailsruntime.WindowShow(a.ctx)
	wailsruntime.WindowSetAlwaysOnTop(a.ctx, true)
	wailsruntime.WindowSetAlwaysOnTop(a.ctx, false)
}

func (a *App) QuitApp() {
	a.quitting.Store(true)
	if a.ctx != nil {
		wailsruntime.Quit(a.ctx)
	}
}

// --- Frontend Wails Bindings ---

func (a *App) ListTasks() []*model.Task {
	tasks := a.mgr.ListTasks()
	out := make([]*model.Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.RedactedClone())
	}
	return out
}

func (a *App) GetStats() model.GlobalStats {
	return a.mgr.GetStats()
}

func (a *App) GetSettings() model.Settings {
	return a.mgr.GetSettings()
}

func (a *App) UpdateSettings(s model.Settings) (model.Settings, error) {
	return a.mgr.UpdateSettings(s)
}

func (a *App) RegenerateAPIToken() (model.Settings, error) {
	s := a.mgr.GetSettings()
	s.APIToken = util.RandomHex(16)
	return a.mgr.UpdateSettings(s)
}

func (a *App) ProbeURL(rawURL string, headers map[string]string) (*model.ProbeResult, error) {
	return a.mgr.Probe(a.ctx, rawURL, headers)
}

func (a *App) AddTask(req model.AddTaskRequest) (*model.Task, error) {
	t, err := a.mgr.AddTask(req)
	if err != nil {
		return nil, err
	}
	return t.RedactedClone(), nil
}

func (a *App) AddBatchURLs(rawText, saveDir string, connections int) ([]*model.Task, error) {
	tasks, err := a.mgr.AddBatch(rawText, saveDir, connections)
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
	return a.mgr.PauseTask(id)
}

func (a *App) ResumeTask(id string) error {
	return a.mgr.ResumeTask(id)
}

func (a *App) RetryTask(id string) error {
	return a.mgr.RetryTask(id)
}

func (a *App) PauseAll() {
	a.mgr.PauseAll()
}

func (a *App) ResumeAll() {
	a.mgr.ResumeAll()
}

func (a *App) TrashTask(id string) error {
	return a.mgr.TrashTask(id)
}

func (a *App) RestoreTask(id string) error {
	return a.mgr.RestoreTask(id)
}

func (a *App) DeleteTask(id string, deleteFiles bool) error {
	return a.mgr.DeleteTask(id, deleteFiles)
}

func (a *App) ClearCompleted() {
	a.mgr.ClearCompleted()
}

func (a *App) EmptyTrash(deleteFiles bool) {
	a.mgr.EmptyTrash(deleteFiles)
}

func (a *App) SelectDirectory(defaultDir string) (string, error) {
	if defaultDir == "" {
		defaultDir = a.mgr.GetSettings().DefaultSaveDir
	}
	_ = os.MkdirAll(defaultDir, 0o755)
	return wailsruntime.OpenDirectoryDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title:            "选择下载保存目录",
		DefaultDirectory: defaultDir,
	})
}

func (a *App) SelectTorrentFile() (map[string]string, error) {
	p, err := wailsruntime.OpenFileDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "选择 BT 种子文件 (.torrent)",
		Filters: []wailsruntime.FileFilter{
			{DisplayName: "BitTorrent 文件 (*.torrent)", Pattern: "*.torrent"},
		},
	})
	if err != nil || p == "" {
		return nil, err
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

// OpenFile opens a completed task's downloaded file after verifying task ownership,
// saveDir path containment, and warning before running high-risk executable extensions.
func (a *App) OpenFile(taskID string) error {
	task := a.mgr.GetTask(taskID)
	if task == nil {
		return fmt.Errorf("未找到对应的下载任务")
	}
	if task.Status != model.StatusCompleted {
		return fmt.Errorf("任务尚未完成，无法直接打开")
	}
	target := task.FilePath
	if !util.IsSafeSubPath(task.SaveDir, target) {
		return fmt.Errorf("文件路径超出下载目录边界，已阻止打开")
	}
	if tray.IsHighRiskExecutable(target) {
		if a.ctx != nil {
			choice, err := wailsruntime.MessageDialog(a.ctx, wailsruntime.MessageDialogOptions{
				Type:          wailsruntime.WarningDialog,
				Title:         "安全提醒：即将运行可执行文件",
				Message:       fmt.Sprintf("文件「%s」属于可执行程序或脚本，直接运行可能存在安全风险。\n\n选择「是」继续运行，选择「否」改为在资源管理器中定位该文件。", filepath.Base(target)),
				Buttons:       []string{"是", "否"},
				DefaultButton: "否",
				CancelButton:  "否",
			})
			if err != nil || choice != "是" {
				return tray.RevealInExplorer(target)
			}
		} else {
			return tray.RevealInExplorer(target)
		}
	}
	return tray.OpenPath(target)
}

// RevealFile opens Windows Explorer on a task's downloaded file or its save directory.
func (a *App) RevealFile(taskID string) error {
	task := a.mgr.GetTask(taskID)
	if task == nil {
		return fmt.Errorf("未找到对应的下载任务")
	}
	if task.FilePath != "" && util.IsSafeSubPath(task.SaveDir, task.FilePath) {
		return tray.RevealInExplorer(task.FilePath)
	}
	if task.SaveDir != "" {
		return tray.RevealInExplorer(task.SaveDir)
	}
	return fmt.Errorf("任务保存路径不可用")
}

func (a *App) InstallNativeHost(extensionID string) (string, error) {
	normID, err := tray.NormalizeExtensionID(extensionID)
	if err != nil {
		return "", err
	}
	manifestPath, err := tray.InstallNativeHost(a.mgr.DataDir(), normID)
	if err != nil {
		return "", err
	}
	// Pin local API CORS/WebSocket Origin allowlist to this registered extension ID.
	s := a.mgr.GetSettings()
	if !strings.EqualFold(s.AllowedExtensionID, normID) {
		s.AllowedExtensionID = normID
		_, _ = a.mgr.UpdateSettings(s)
	}
	return manifestPath, nil
}

func (a *App) GetSystemInfo() model.SystemInfo {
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
	return model.SystemInfo{
		AppVersion:      AppVersion,
		DataDir:         a.mgr.DataDir(),
		FFmpegAvailable: s.FFmpegPath != "",
		FFmpegPath:      s.FFmpegPath,
		APIPort:         s.APIPort,
		NativeHostReady: tray.IsNativeHostInstalled(a.mgr.DataDir()),
		ExecutablePath:  exe,
		ExtensionDir:    extDir,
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
