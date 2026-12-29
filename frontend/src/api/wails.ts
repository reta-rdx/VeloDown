import type {
  AddTaskRequest,
  GlobalStats,
  ProbeResult,
  Settings,
  SystemInfo,
  Task,
} from '../types'

interface WailsAppBindings {
  ListTasks(): Promise<Task[]>
  GetStats(): Promise<GlobalStats>
  GetSettings(): Promise<Settings>
  UpdateSettings(s: Settings): Promise<Settings>
  SetTheme?(theme: string): Promise<Settings>
  RegenerateAPIToken(): Promise<Settings>
  ProbeURL(rawURL: string, headers: Record<string, string>): Promise<ProbeResult>
  AddTask(req: AddTaskRequest): Promise<Task>
  AddBatchURLs(rawText: string, saveDir: string, connections: number): Promise<Task[]>
  AddBatchURLsWithOptions?(
    rawText: string,
    saveDir: string,
    connections: number,
    speedLimit: number,
    autoStart: boolean
  ): Promise<Task[]>
  ExpandBatchPreview(rawText: string): Promise<string[]>
  PauseTask(id: string): Promise<void>
  ResumeTask(id: string): Promise<void>
  RetryTask(id: string): Promise<void>
  PauseAll(): Promise<void>
  ResumeAll(): Promise<void>
  TrashTask(id: string): Promise<void>
  RestoreTask(id: string): Promise<void>
  DeleteTask(id: string, deleteFiles: boolean): Promise<void>
  ClearCompleted(): Promise<void>
  EmptyTrash(deleteFiles: boolean): Promise<void>
  SelectDirectory(defaultDir: string): Promise<string>
  SelectTorrentFile(): Promise<{ name: string; path: string; base64: string } | null>
  OpenFile(taskID: string): Promise<void>
  RevealFile(taskID: string): Promise<void>
  FlushStartupArgs?(): Promise<void>
  IgnoreClipboardText?(text: string): Promise<void>
  ShowWindow?(): Promise<void>
  BindExtensionID?(extensionID: string): Promise<Settings>
  InstallNativeHost(extensionID: string): Promise<string>
  GetSystemInfo(): Promise<SystemInfo>
  QuitApp(): Promise<void>
}

interface WailsRuntime {
  EventsOn(eventName: string, callback: (...data: any[]) => void): () => void
  EventsOff(...eventNames: string[]): void
}

declare global {
  interface Window {
    go?: {
      main?: {
        App?: WailsAppBindings
      }
    }
    runtime?: WailsRuntime
  }
}

function getApp(): WailsAppBindings {
  const app = window.go?.main?.App
  if (!app) {
    throw new Error('Wails runtime is not ready')
  }
  return app
}

export const backend = {
  isWailsReady: (): boolean => Boolean(window.go?.main?.App),
  listTasks: () => getApp().ListTasks(),
  getStats: () => getApp().GetStats(),
  getSettings: () => getApp().GetSettings(),
  updateSettings: (s: Settings) => getApp().UpdateSettings(s),
  setTheme: (theme: 'dark' | 'light') => {
    const app = getApp()
    if (!app.SetTheme) {
      return Promise.reject(new Error('SetTheme binding is unavailable'))
    }
    return app.SetTheme(theme)
  },
  regenerateAPIToken: () => getApp().RegenerateAPIToken(),
  probeURL: (rawURL: string, headers: Record<string, string> = {}) =>
    getApp().ProbeURL(rawURL, headers),
  addTask: (req: AddTaskRequest) => getApp().AddTask(req),
  addBatchURLs: (rawText: string, saveDir: string, connections: number) =>
    getApp().AddBatchURLs(rawText, saveDir, connections),
  addBatchURLsWithOptions: (
    rawText: string,
    saveDir: string,
    connections: number,
    speedLimit: number,
    autoStart: boolean
  ) =>
    getApp().AddBatchURLsWithOptions
      ? getApp().AddBatchURLsWithOptions!(rawText, saveDir, connections, speedLimit, autoStart)
      : getApp().AddBatchURLs(rawText, saveDir, connections),
  expandBatchPreview: (rawText: string) => getApp().ExpandBatchPreview(rawText),
  pauseTask: (id: string) => getApp().PauseTask(id),
  resumeTask: (id: string) => getApp().ResumeTask(id),
  retryTask: (id: string) => getApp().RetryTask(id),
  pauseAll: () => getApp().PauseAll(),
  resumeAll: () => getApp().ResumeAll(),
  trashTask: (id: string) => getApp().TrashTask(id),
  restoreTask: (id: string) => getApp().RestoreTask(id),
  deleteTask: (id: string, deleteFiles: boolean) => getApp().DeleteTask(id, deleteFiles),
  clearCompleted: () => getApp().ClearCompleted(),
  emptyTrash: (deleteFiles: boolean) => getApp().EmptyTrash(deleteFiles),
  selectDirectory: (defaultDir: string) => getApp().SelectDirectory(defaultDir),
  selectTorrentFile: () => getApp().SelectTorrentFile(),
  openFile: (taskID: string) => getApp().OpenFile(taskID),
  revealFile: (taskID: string) => getApp().RevealFile(taskID),
  flushStartupArgs: () => getApp().FlushStartupArgs?.() ?? Promise.resolve(),
  ignoreClipboardText: (text: string) => getApp().IgnoreClipboardText?.(text) ?? Promise.resolve(),
  showWindow: () => getApp().ShowWindow?.() ?? Promise.resolve(),
  bindExtensionID: (extensionID: string) => {
    const app = getApp()
    if (!app.BindExtensionID) {
      return Promise.reject(new Error('BindExtensionID binding is unavailable'))
    }
    return app.BindExtensionID(extensionID)
  },
  installNativeHost: (extensionID: string) => getApp().InstallNativeHost(extensionID),
  getSystemInfo: () => getApp().GetSystemInfo(),
  quitApp: () => getApp().QuitApp(),
  onEvent: (event: string, cb: (...args: any[]) => void): (() => void) => {
    if (window.runtime?.EventsOn) {
      return window.runtime.EventsOn(event, cb)
    }
    return () => {}
  },
}
