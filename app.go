package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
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

const AppVersion = "1.0.0"

type App struct {
	ctx        context.Context
	mgr        *manager.Manager
	apiSrv     *api.Server
	clip       *clipboard.Watcher
	clipCancel context.CancelFunc
	sysTray    *tray.Tray
	quitting   atomic.Bool
}

func NewApp() *App {
	return &App{}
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
			wailsruntime.EventsEmit(a.ctx, "task:added", task)
			a.apiSrv.BroadcastEvent("task_added", task)
		},
		OnTaskUpdated: func(task *model.Task) {
			wailsruntime.EventsEmit(a.ctx, "task:updated", task)
			a.apiSrv.BroadcastEvent("task_updated", task)
		},
		OnTaskRemoved: func(id string) {
			wailsruntime.EventsEmit(a.ctx, "task:removed", id)
			a.apiSrv.BroadcastEvent("task_removed", map[string]string{"id": id})
		},
		OnTaskCompleted: func(task *model.Task) {
			wailsruntime.EventsEmit(a.ctx, "task:completed", task)
			a.apiSrv.BroadcastEvent("task_completed", task)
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
		arg := data.Args[1]
		if arg != "" {
			a.mgr.EmitIncomingPrompt(model.AddTaskRequest{
				URL:    arg,
				Source: "cli",
			}, "cli")
		}
	}
}

type optionsSecondInstance struct {
	Args []string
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
	return a.mgr.ListTasks()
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
	return a.mgr.AddTask(req)
}

func (a *App) AddBatchURLs(rawText, saveDir string, connections int) ([]*model.Task, error) {
	return a.mgr.AddBatch(rawText, saveDir, connections)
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

func (a *App) OpenFile(filePath string) error {
	return tray.OpenPath(filePath)
}

func (a *App) RevealFile(filePath string) error {
	return tray.RevealInExplorer(filePath)
}

func (a *App) InstallNativeHost(extensionID string) (string, error) {
	return tray.InstallNativeHost(a.mgr.DataDir(), extensionID)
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
