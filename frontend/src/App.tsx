import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  CheckCircle2,
  Download,
  Inbox,
  Magnet,
  Moon,
  Pause,
  Play,
  Plus,
  Radio,
  Search,
  Settings as SettingsIcon,
  Sun,
  Trash2,
  Wifi,
  Zap,
} from 'lucide-react'
import { backend } from './api/wails'
import { NewTaskModal } from './components/NewTaskModal'
import { SettingsView } from './components/SettingsView'
import { SpeedChart } from './components/SpeedChart'
import { TaskCard } from './components/TaskCard'
import type { GlobalStats, IncomingPrompt, Settings, Task } from './types'

type NavSection = 'all' | 'active' | 'completed' | 'bt' | 'hls' | 'trash' | 'settings'

interface ToastItem {
  id: number
  message: string
  tone: 'info' | 'success' | 'error'
}

interface ConfirmDialogState {
  title: string
  message: string
  confirmLabel: string
  danger?: boolean
  onConfirm: () => void
}

const DEFAULT_SETTINGS: Settings = {
  defaultSaveDir: '',
  maxConcurrentTasks: 5,
  defaultConnections: 16,
  hlsConcurrency: 8,
  globalSpeedLimit: 0,
  globalUploadLimit: 0,
  seedRatioLimit: 0,
  stopSeedingOnComplete: true,
  apiPort: 16888,
  apiToken: '',
  browserTakeoverMode: 'confirm',
  clipboardMonitor: true,
  clipboardExtensions: [],
  minimizeToTray: true,
  theme: 'dark',
  proxyUrl: '',
  userAgent: '',
  ffmpegPath: '',
  autoCategorize: false,
  soundOnComplete: true,
}

function playCompletionChime() {
  try {
    const AudioCtx = window.AudioContext || (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
    if (!AudioCtx) return
    const ctx = new AudioCtx()
    const now = ctx.currentTime
    const notes = [880, 1174.66] // A5 -> D6 soft chime
    notes.forEach((freq, idx) => {
      const osc = ctx.createOscillator()
      const gain = ctx.createGain()
      osc.type = 'sine'
      osc.frequency.setValueAtTime(freq, now + idx * 0.11)
      gain.gain.setValueAtTime(0.001, now + idx * 0.11)
      gain.gain.exponentialRampToValueAtTime(0.1, now + idx * 0.11 + 0.02)
      gain.gain.exponentialRampToValueAtTime(0.0001, now + idx * 0.11 + 0.24)
      osc.connect(gain)
      gain.connect(ctx.destination)
      osc.start(now + idx * 0.11)
      osc.stop(now + idx * 0.11 + 0.26)
    })
    setTimeout(() => {
      void ctx.close().catch(() => {})
    }, 600)
  } catch {}
}

export default function App() {
  const [nav, setNav] = useState<NavSection>('all')
  const [tasks, setTasks] = useState<Task[]>([])
  const [settings, setSettings] = useState<Settings>(DEFAULT_SETTINGS)
  const [stats, setStats] = useState<GlobalStats>({
    downloadSpeed: 0,
    uploadSpeed: 0,
    activeCount: 0,
    queuedCount: 0,
    completedCount: 0,
    totalCount: 0,
    timestamp: Date.now(),
  })
  const [speedHistory, setSpeedHistory] = useState<number[]>(() => Array(28).fill(0))
  const [search, setSearch] = useState('')
  const [toasts, setToasts] = useState<ToastItem[]>([])
  const [apiStatus, setApiStatus] = useState<{ running: boolean; port: number; error?: string }>({
    running: true,
    port: 16888,
  })

  // Modal states: keep manual NewTaskModal and incoming FIFO promptQueue isolated so
  // clipboard/browser takeover prompts never unmount or wipe an open manual draft (R5-04 / R7-06).
  const [manualModalOpen, setManualModalOpen] = useState(false)
  const [promptQueue, setPromptQueue] = useState<IncomingPrompt[]>([])
  const [batchDraft, setBatchDraft] = useState('')
  const [torrentDraft, setTorrentDraft] = useState<{ name: string; base64: string } | null>(null)
  const [confirmDialog, setConfirmDialog] = useState<ConfirmDialogState | null>(null)

  const activePrompt = promptQueue[0] ?? null
  const manualModalOpenRef = useRef(false)
  const confirmOpenRef = useRef(false)
  const anyModalOpenRef = useRef(false)
  const activePromptRef = useRef(false)
  // Keep refs synchronized synchronously during render AND eagerly inside open/close handlers (R14-20).
  manualModalOpenRef.current = manualModalOpen
  confirmOpenRef.current = confirmDialog !== null
  activePromptRef.current = activePrompt !== null
  anyModalOpenRef.current = manualModalOpen || activePrompt !== null || confirmDialog !== null

  const syncModalRefs = (
    nextManual = manualModalOpenRef.current,
    nextPromptActive = activePromptRef.current,
    nextConfirm = confirmOpenRef.current
  ) => {
    manualModalOpenRef.current = nextManual
    activePromptRef.current = nextPromptActive
    confirmOpenRef.current = nextConfirm
    anyModalOpenRef.current = nextManual || nextPromptActive || nextConfirm
  }

  const updateConfirmDialog = (next: ConfirmDialogState | null) => {
    syncModalRefs(manualModalOpenRef.current, activePromptRef.current, next !== null)
    setConfirmDialog(next)
  }

  const soundOnCompleteRef = useRef(settings.soundOnComplete)
  soundOnCompleteRef.current = settings.soundOnComplete
  const themeSeqRef = useRef(0)

  const pushToast = useCallback((message: string, tone: 'info' | 'success' | 'error' = 'info') => {
    const id = Date.now() + Math.random()
    setToasts((prev) => [...prev.slice(-3), { id, message, tone }])
    setTimeout(() => {
      setToasts((prev) => prev.filter((t) => t.id !== id))
    }, 3800)
  }, [])

  // Sync dark/light class on <html>
  useEffect(() => {
    const root = document.documentElement
    if (settings.theme === 'dark') {
      root.classList.add('dark')
    } else {
      root.classList.remove('dark')
    }
  }, [settings.theme])

  // Initial load + Wails event subscriptions
  useEffect(() => {
    if (!backend.isWailsReady()) return
    let cancelled = false
    let hydrated = false
    const removedDuringInit = new Set<string>()

    const unsubs = [
      backend.onEvent('task:added', (task: Task) => {
        if (!hydrated) removedDuringInit.delete(task.id)
        setTasks((prev) => [task, ...prev.filter((t) => t.id !== task.id)])
      }),
      backend.onEvent('task:updated', (task: Task) => {
        if (!hydrated) removedDuringInit.delete(task.id)
        setTasks((prev) => {
          const exists = prev.some((t) => t.id === task.id)
          if (!exists) return [task, ...prev]
          return prev.map((t) => {
            if (t.id !== task.id) return t
            if (task.btFilesOmitted && t.btFiles) {
              return { ...task, btFiles: t.btFiles, btFilesOmitted: false }
            }
            return task
          })
        })
      }),
      backend.onEvent('task:removed', (id: string) => {
        if (!hydrated) removedDuringInit.add(id)
        setTasks((prev) => prev.filter((t) => t.id !== id))
      }),
      backend.onEvent('task:completed', (task: Task) => {
        pushToast(`下载完成：${task.filename}`, 'success')
        if (soundOnCompleteRef.current) {
          playCompletionChime()
        }
      }),
      backend.onEvent('stats:update', (next: GlobalStats) => {
        setStats(next)
        setSpeedHistory((prev) => [...prev.slice(1), next.downloadSpeed])
      }),
      backend.onEvent('prompt:incoming', (prompt: IncomingPrompt) => {
        // When user already has any New Task or Confirmation dialog open (e.g. copying links/args),
        // suppress auto-clipboard popups WITHOUT stealing OS window focus.
        if (prompt?.source === 'clipboard' && anyModalOpenRef.current) {
          return
        }
        anyModalOpenRef.current = true
        activePromptRef.current = true
        setPromptQueue((prev) => [...prev, prompt])
        if (prompt?.source === 'clipboard') {
          void backend.showWindow()
        }
      }),
      backend.onEvent('clipboard:batch', (urls: string[]) => {
        if (anyModalOpenRef.current) {
          return
        }
        if (Array.isArray(urls) && urls.length > 0) {
          manualModalOpenRef.current = true
          anyModalOpenRef.current = true
          setTorrentDraft(null)
          setBatchDraft(urls.join('\n'))
          setManualModalOpen(true)
          void backend.showWindow()
        }
      }),
      backend.onEvent('cli:batch', (urls: string[]) => {
        // Explicit multi-URL CLI invocation must never drop links OR clobber an open manual single/torrent/options draft (R14-20).
        if (Array.isArray(urls) && urls.length > 0) {
          if (manualModalOpenRef.current) {
            anyModalOpenRef.current = true
            activePromptRef.current = true
            setPromptQueue((prev) => [
              ...prev,
              ...urls.map((u, idx) => ({
                promptId: `cli-${Date.now()}-${idx}-${Math.random().toString(36).slice(2, 7)}`,
                source: 'cli',
                request: { url: u, source: 'cli' },
              })),
            ])
            pushToast(`已将命令行传入的 ${urls.length} 条链接加入确认队列`, 'info')
            return
          }
          manualModalOpenRef.current = true
          anyModalOpenRef.current = true
          setTorrentDraft(null)
          setBatchDraft((prev) => (prev.trim() ? `${prev.trim()}\n${urls.join('\n')}` : urls.join('\n')))
          setManualModalOpen(true)
          if (activePromptRef.current) {
            pushToast('已加载命令行批量链接，处理完当前确认弹窗后展示', 'info')
          }
        }
      }),
      backend.onEvent('ui:open-new-task', () => {
        if (activePromptRef.current) {
          pushToast('请先处理当前的下载确认弹窗', 'info')
          return
        }
        if (manualModalOpenRef.current) {
          return
        }
        manualModalOpenRef.current = true
        anyModalOpenRef.current = true
        setBatchDraft('')
        setTorrentDraft(null)
        setManualModalOpen(true)
      }),
    ]

    void (async () => {
      try {
        const [initTasks, initSettings, initStats, initSys] = await Promise.all([
          backend.listTasks(),
          backend.getSettings(),
          backend.getStats(),
          backend.getSystemInfo(),
        ])
        if (cancelled) return
        hydrated = true
        // Merge live events received while Promise.all was in flight: drop IDs deleted during
        // init and resolve overlapping IDs by newest updatedAt timestamp (R13-13).
        setTasks((prev) => {
          const map = new Map<string, Task>()
          for (const t of initTasks || []) {
            if (!removedDuringInit.has(t.id)) {
              map.set(t.id, t)
            }
          }
          for (const t of prev) {
            const existing = map.get(t.id)
            if (
              !existing ||
              new Date(t.updatedAt).getTime() >= new Date(existing.updatedAt).getTime()
            ) {
              if (t.btFilesOmitted && !t.btFiles && existing?.btFiles) {
                map.set(t.id, { ...t, btFiles: existing.btFiles, btFilesOmitted: false })
              } else {
                map.set(t.id, t)
              }
            }
          }
          return Array.from(map.values()).sort(
            (a, b) => new Date(b.createdAt).getTime() - new Date(a.createdAt).getTime()
          )
        })
        if (initSettings) setSettings(initSettings)
        if (initStats) setStats(initStats)
        if (initSys) {
          setApiStatus({
            running: initSys.apiRunning,
            port: initSys.apiPort,
            error: initSys.apiError,
          })
        }
      } catch (err) {
        console.error('init failed:', err)
      } finally {
        if (!cancelled) {
          // Dispatch cold-start CLI arguments AND buffered cold-wake prompts ONLY AFTER hydration & active listeners.
          void backend.flushStartupArgs()
        }
      }
    })()

    return () => {
      cancelled = true
      unsubs.forEach((fn) => fn())
    }
  }, [pushToast])

  // Keyboard shortcut Ctrl+N for New Task & Escape for ConfirmDialog
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && confirmDialog) {
        e.preventDefault()
        updateConfirmDialog(null)
        return
      }
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'n') {
        e.preventDefault()
        if (activePromptRef.current || confirmDialog) {
          pushToast('请先处理当前的确认弹窗', 'info')
          return
        }
        if (manualModalOpenRef.current) {
          return
        }
        manualModalOpenRef.current = true
        anyModalOpenRef.current = true
        setBatchDraft('')
        setTorrentDraft(null)
        setManualModalOpen(true)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [pushToast, confirmDialog])

  // Drag & drop one or more .torrent files onto window without clobbering open drafts or text selection drags (R14-20)
  const handleDrop = (e: React.DragEvent) => {
    if (!Array.from(e.dataTransfer?.types || []).includes('Files')) {
      return
    }
    e.preventDefault()
    const files = Array.from(e.dataTransfer.files || []).filter((f) =>
      f.name.toLowerCase().endsWith('.torrent')
    )
    if (files.length === 0) return

    const queueAll = anyModalOpenRef.current || files.length > 1
    let queuedCount = 0
    for (const file of files) {
      if (file.size <= 0) {
        pushToast(`种子文件「${file.name}」为空文件（0 字节），已拒绝加载`, 'error')
        continue
      }
      if (file.size > 16 * 1024 * 1024) {
        pushToast(`种子文件「${file.name}」超过 16 MB 限制，已拒绝加载`, 'error')
        continue
      }
      anyModalOpenRef.current = true
      const reader = new FileReader()
      reader.onerror = () => {
        syncModalRefs()
        pushToast(`读取种子文件「${file.name}」失败`, 'error')
      }
      reader.onload = () => {
        const res = String(reader.result || '')
        const base64 = res.includes(',') ? res.split(',')[1] : res
        if (queueAll || manualModalOpenRef.current || activePromptRef.current) {
          anyModalOpenRef.current = true
          activePromptRef.current = true
          setPromptQueue((prev) => [
            ...prev,
            {
              promptId: `drop-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`,
              source: 'manual',
              request: {
                url: '',
                torrentBase64: base64,
                filename: file.name,
                type: 'bt',
                source: 'manual',
              },
            },
          ])
          return
        }
        manualModalOpenRef.current = true
        anyModalOpenRef.current = true
        setBatchDraft('')
        setTorrentDraft({ name: file.name, base64 })
        setManualModalOpen(true)
      }
      reader.readAsDataURL(file)
      queuedCount++
    }
    if (queueAll && queuedCount > 0) {
      pushToast(`已将 ${queuedCount} 个种子加入确认队列`, 'info')
    }
  }

  const toggleTheme = async () => {
    const prevTheme = settings.theme
    const nextTheme: 'dark' | 'light' = prevTheme === 'dark' ? 'light' : 'dark'
    const seq = ++themeSeqRef.current
    setSettings((prev) => ({ ...prev, theme: nextTheme }))
    try {
      const saved = await backend.setTheme(nextTheme)
      if (seq !== themeSeqRef.current) return
      if (saved && saved.apiToken) {
        setSettings(saved)
      }
    } catch (err: any) {
      if (seq !== themeSeqRef.current) return
      setSettings((prev) => ({ ...prev, theme: prevTheme }))
      pushToast(`切换主题失败：${err?.message || err}`, 'error')
    }
  }

  const counts = useMemo(() => {
    let all = 0
    let active = 0
    let completed = 0
    let bt = 0
    let hls = 0
    let trash = 0
    for (const t of tasks) {
      if (t.status === 'trashed') {
        trash++
        continue
      }
      all++
      if (t.status === 'active' || t.status === 'queued' || t.status === 'merging' || t.status === 'seeding' || t.status === 'paused' || t.status === 'error') {
        active++
      }
      if (t.status === 'completed') completed++
      if (t.type === 'bt') bt++
      if (t.type === 'hls') hls++
    }
    return { all, active, completed, bt, hls, trash }
  }, [tasks])

  const filteredTasks = useMemo(() => {
    const q = search.trim().toLowerCase()
    return tasks.filter((t) => {
      if (nav === 'trash') {
        if (t.status !== 'trashed') return false
      } else {
        if (t.status === 'trashed') return false
        if (nav === 'active' && t.status === 'completed') return false
        if (nav === 'completed' && t.status !== 'completed') return false
        if (nav === 'bt' && t.type !== 'bt') return false
        if (nav === 'hls' && t.type !== 'hls') return false
      }
      if (q) {
        return (
          t.filename.toLowerCase().includes(q) ||
          (t.url || '').toLowerCase().includes(q) ||
          (t.saveDir || '').toLowerCase().includes(q)
        )
      }
      return true
    })
  }, [tasks, nav, search])

  const navItems: { id: NavSection; label: string; icon: React.ComponentType<any>; count?: number }[] = [
    { id: 'all', label: '全部任务', icon: Inbox, count: counts.all },
    { id: 'active', label: '进行中 / 暂停', icon: Download, count: counts.active },
    { id: 'completed', label: '已完成', icon: CheckCircle2, count: counts.completed },
    { id: 'bt', label: 'BT 与磁力', icon: Magnet, count: counts.bt },
    { id: 'hls', label: '流媒体 / m3u8', icon: Radio, count: counts.hls },
    { id: 'trash', label: '回收站', icon: Trash2, count: counts.trash },
  ]

  const openManualNewTask = () => {
    manualModalOpenRef.current = true
    anyModalOpenRef.current = true
    setBatchDraft('')
    setTorrentDraft(null)
    setManualModalOpen(true)
  }

  return (
    <div
      onDragOver={(e) => {
        if (Array.from(e.dataTransfer?.types || []).includes('Files')) {
          e.preventDefault()
        }
      }}
      onDrop={handleDrop}
      className="h-screen w-screen flex bg-slate-50 dark:bg-surface-950 text-slate-900 dark:text-slate-100 overflow-hidden"
    >
      {/* Left Sidebar */}
      <aside className="w-60 shrink-0 flex flex-col border-r border-slate-200/80 dark:border-slate-800/80 bg-white/80 dark:bg-surface-950/90 p-3.5">
        {/* Brand */}
        <div className="flex items-center gap-2.5 px-2 py-1.5 mb-4">
          <div className="w-9 h-9 rounded-xl bg-gradient-to-br from-indigo-600 via-sky-500 to-cyan-400 flex items-center justify-center shadow-lg shadow-sky-500/25">
            <Zap className="w-5 h-5 text-white fill-white/20" />
          </div>
          <div>
            <div className="font-bold text-base tracking-tight leading-none">VeloDown</div>
            <div className="text-[11px] text-slate-400 mt-0.5">极速全协议下载器</div>
          </div>
        </div>

        {/* New Task CTA */}
        <button
          onClick={openManualNewTask}
          className="w-full py-2.5 px-3.5 rounded-xl bg-gradient-to-r from-sky-500 to-indigo-600 hover:from-sky-400 hover:to-indigo-500 text-white text-sm font-semibold shadow-lg shadow-sky-500/25 flex items-center justify-center gap-2 transition-all active:scale-[0.99] mb-4"
        >
          <Plus className="w-4 h-4 stroke-[2.5]" />
          新建下载
        </button>

        {/* Navigation */}
        <nav className="flex-1 space-y-1 overflow-y-auto">
          {navItems.map((item) => {
            const Icon = item.icon
            const active = nav === item.id
            return (
              <button
                key={item.id}
                onClick={() => setNav(item.id)}
                className={`w-full flex items-center justify-between px-3 py-2 rounded-xl text-xs font-medium transition-colors ${
                  active
                    ? 'bg-sky-500/12 text-sky-600 dark:text-sky-400 font-semibold'
                    : 'text-slate-600 dark:text-slate-400 hover:bg-slate-100 dark:hover:bg-surface-900 hover:text-slate-900 dark:hover:text-slate-200'
                }`}
              >
                <span className="flex items-center gap-2.5">
                  <Icon className="w-4 h-4" />
                  {item.label}
                </span>
                {item.count !== undefined && item.count > 0 && (
                  <span
                    className={`px-1.5 py-0.5 rounded-md text-[10px] font-mono ${
                      active
                        ? 'bg-sky-500/20 text-sky-600 dark:text-sky-300'
                        : 'bg-slate-200/70 dark:bg-surface-800 text-slate-500 dark:text-slate-400'
                    }`}
                  >
                    {item.count}
                  </span>
                )}
              </button>
            )
          })}

          <div className="pt-3 mt-3 border-t border-slate-200/70 dark:border-slate-800/80">
            <button
              onClick={() => setNav('settings')}
              className={`w-full flex items-center gap-2.5 px-3 py-2 rounded-xl text-xs font-medium transition-colors ${
                nav === 'settings'
                  ? 'bg-sky-500/12 text-sky-600 dark:text-sky-400 font-semibold'
                  : 'text-slate-600 dark:text-slate-400 hover:bg-slate-100 dark:hover:bg-surface-900 hover:text-slate-900 dark:hover:text-slate-200'
              }`}
            >
              <SettingsIcon className="w-4 h-4" />
              偏好设置 & 扩展配对
            </button>
          </div>
        </nav>

        {/* Bottom Speed Sparkline */}
        <div className="pt-3 space-y-2">
          <SpeedChart
            history={speedHistory}
            currentDown={stats.downloadSpeed}
            currentUp={stats.uploadSpeed}
          />
          <button
            onClick={() => setNav('settings')}
            className="w-full flex items-center justify-between px-2.5 py-1.5 rounded-lg text-[11px] text-slate-500 dark:text-slate-400 hover:bg-slate-100 dark:hover:bg-surface-900 transition-colors"
            title={
              apiStatus.running
                ? '点击查看浏览器接管设置与配对 Token'
                : `本地 API 监听失败：${apiStatus.error || '端口冲突'}`
            }
          >
            <span className="flex items-center gap-1.5">
              <span
                className={`w-2 h-2 rounded-full ${
                  apiStatus.running ? 'bg-emerald-500 animate-pulse' : 'bg-rose-500'
                }`}
              />
              {apiStatus.running ? '接管桥接在线' : '接管桥接离线'}
            </span>
            <span className="font-mono">:{apiStatus.port || settings.apiPort}</span>
          </button>
        </div>
      </aside>

      {/* Main Content */}
      <main className="flex-1 flex flex-col min-w-0">
        {/* Top Toolbar */}
        <header className="h-14 shrink-0 px-5 border-b border-slate-200/80 dark:border-slate-800/80 flex items-center justify-between gap-4 bg-white/60 dark:bg-surface-950/60 backdrop-blur">
          {nav !== 'settings' ? (
            <div className="relative flex-1 max-w-md">
              <Search className="w-4 h-4 text-slate-400 absolute left-3 top-1/2 -translate-y-1/2" />
              <input
                type="text"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                placeholder="搜索文件名、链接或保存路径..."
                className="w-full pl-9 pr-3 py-1.5 rounded-xl bg-slate-100 dark:bg-surface-900 border border-slate-200/80 dark:border-slate-800 text-xs focus:outline-none focus:ring-2 focus:ring-sky-500/40 select-text"
              />
            </div>
          ) : (
            <div className="text-xs font-medium text-slate-500 dark:text-slate-400 flex items-center gap-2">
              <Wifi className={`w-4 h-4 ${apiStatus.running ? 'text-emerald-500' : 'text-rose-500'}`} />
              {apiStatus.running
                ? `本地 API 监听于 127.0.0.1:${apiStatus.port || settings.apiPort}`
                : `本地 API 监听异常（端口 ${apiStatus.port || settings.apiPort}）`}
            </div>
          )}

          <div className="flex items-center gap-1.5">
            {nav !== 'settings' && nav !== 'trash' && (
              <>
                <button
                  onClick={() => backend.resumeAll()}
                  className="px-2.5 py-1.5 rounded-xl text-xs font-medium text-slate-600 dark:text-slate-300 hover:bg-slate-200/70 dark:hover:bg-surface-800 flex items-center gap-1"
                  title="全部开始"
                >
                  <Play className="w-3.5 h-3.5" />
                  <span className="hidden md:inline">全部继续</span>
                </button>
                <button
                  onClick={() => backend.pauseAll()}
                  className="px-2.5 py-1.5 rounded-xl text-xs font-medium text-slate-600 dark:text-slate-300 hover:bg-slate-200/70 dark:hover:bg-surface-800 flex items-center gap-1"
                  title="全部暂停"
                >
                  <Pause className="w-3.5 h-3.5" />
                  <span className="hidden md:inline">全部暂停</span>
                </button>
              </>
            )}

            {nav === 'completed' && counts.completed > 0 && (
              <button
                onClick={() => {
                  void backend
                    .clearCompleted()
                    .then(() => pushToast('已清除已完成列表记录（保留磁盘文件）', 'info'))
                    .catch((e) => pushToast(`清空记录失败：${e}`, 'error'))
                }}
                className="px-2.5 py-1.5 rounded-xl text-xs font-medium text-rose-500 hover:bg-rose-500/10"
              >
                清空记录
              </button>
            )}

            {nav === 'trash' && counts.trash > 0 && (
              <div className="flex items-center gap-1">
                <button
                  onClick={() => {
                    updateConfirmDialog({
                      title: '清空回收站记录',
                      message: '确定清空回收站中的所有任务记录吗？（本地磁盘文件将被保留）',
                      confirmLabel: '清空记录',
                      danger: false,
                      onConfirm: () => {
                        updateConfirmDialog(null)
                        void backend
                          .emptyTrash(false)
                          .then(() => pushToast('已清空回收站记录（保留磁盘文件）', 'info'))
                          .catch((e) => pushToast(`清空回收站失败：${e}`, 'error'))
                      },
                    })
                  }}
                  className="px-2.5 py-1.5 rounded-xl text-xs font-medium text-slate-600 dark:text-slate-300 hover:bg-slate-200/70 dark:hover:bg-surface-800"
                >
                  清空记录
                </button>
                <button
                  onClick={() => {
                    updateConfirmDialog({
                      title: '彻底清空回收站',
                      message: '确定彻底清空回收站并删除对应本地磁盘文件吗？此操作不可撤销。',
                      confirmLabel: '彻底删除',
                      danger: true,
                      onConfirm: () => {
                        updateConfirmDialog(null)
                        void backend
                          .emptyTrash(true)
                          .then(() => pushToast('已彻底清空回收站及本地文件', 'info'))
                          .catch((e) => pushToast(`彻底清空失败：${e}`, 'error'))
                      },
                    })
                  }}
                  className="px-2.5 py-1.5 rounded-xl text-xs font-medium text-rose-500 hover:bg-rose-500/10"
                >
                  彻底清空（含文件）
                </button>
              </div>
            )}

            <button
              onClick={toggleTheme}
              className="p-2 rounded-xl text-slate-500 hover:text-sky-500 hover:bg-slate-200/70 dark:hover:bg-surface-800 transition-colors"
              title="切换深浅色主题"
            >
              {settings.theme === 'dark' ? <Sun className="w-4 h-4" /> : <Moon className="w-4 h-4" />}
            </button>
          </div>
        </header>

        {/* Scrollable Body */}
        <div className="flex-1 overflow-y-auto p-5">
          {nav === 'settings' ? (
            <SettingsView
              settings={settings}
              onSaved={(next) => {
                const proxyChanged = next.proxyUrl !== settings.proxyUrl
                const hasRunningTasks = tasks.some(
                  (t) => t.status === 'active' || t.status === 'seeding' || t.status === 'merging'
                )
                setSettings(next)
                if (proxyChanged && hasRunningTasks) {
                  pushToast('已将正在运行的下载任务无缝切换至新代理配置', 'info')
                }
                void backend
                  .getSystemInfo()
                  .then((info) => {
                    if (info) {
                      setApiStatus({
                        running: info.apiRunning,
                        port: info.apiPort,
                        error: info.apiError,
                      })
                    }
                  })
                  .catch(() => {})
              }}
              onToast={pushToast}
            />
          ) : filteredTasks.length === 0 ? (
            <div className="h-full flex flex-col items-center justify-center text-center max-w-md mx-auto">
              <div className="w-16 h-16 rounded-2xl bg-slate-200/70 dark:bg-surface-900 border border-slate-200 dark:border-slate-800 flex items-center justify-center mb-4">
                <Download className="w-8 h-8 text-slate-400" />
              </div>
              <h2 className="text-base font-semibold text-slate-700 dark:text-slate-200">
                {search ? '没有匹配的下载任务' : '当前分类暂无任务'}
              </h2>
              <p className="text-xs text-slate-500 dark:text-slate-400 mt-1.5 leading-relaxed">
                点击左上角「新建下载」（快捷键 Ctrl+N）、直接复制下载链接/磁力链接，或安装 Chrome/Edge 扩展接管浏览器下载。
              </p>
              {!search && (
                <button
                  onClick={openManualNewTask}
                  className="mt-4 px-4 py-2 rounded-xl bg-sky-500/15 hover:bg-sky-500/25 text-sky-600 dark:text-sky-400 text-xs font-semibold transition-colors"
                >
                  + 添加第一个下载任务
                </button>
              )}
            </div>
          ) : (
            <div className="max-w-5xl mx-auto space-y-3 pb-8">
              {filteredTasks.map((task) => (
                <TaskCard
                  key={task.id}
                  task={task}
                  onPause={(id) =>
                    void backend.pauseTask(id).catch((e) => pushToast(`暂停失败：${e}`, 'error'))
                  }
                  onResume={(id) =>
                    void backend.resumeTask(id).catch((e) => pushToast(`继续失败：${e}`, 'error'))
                  }
                  onRetry={(id) =>
                    void backend.retryTask(id).catch((e) => pushToast(`重试失败：${e}`, 'error'))
                  }
                  onTrash={(id) =>
                    void backend.trashTask(id).catch((e) => pushToast(`移入回收站失败：${e}`, 'error'))
                  }
                  onRestore={(id) =>
                    void backend.restoreTask(id).catch((e) => pushToast(`还原失败：${e}`, 'error'))
                  }
                  onDelete={(id, del) => {
                    if (!del) {
                      void backend.deleteTask(id, false).catch((e) => pushToast(`删除失败：${e}`, 'error'))
                      return
                    }
                    updateConfirmDialog({
                      title: '彻底删除任务与本地文件',
                      message: `确定彻底删除「${task.filename}」及其本地磁盘文件吗？此操作不可撤销。`,
                      confirmLabel: '彻底删除',
                      danger: true,
                      onConfirm: () => {
                        updateConfirmDialog(null)
                        void backend.deleteTask(id, true).catch((e) => pushToast(`删除失败：${e}`, 'error'))
                      },
                    })
                  }}
                  onOpenFile={(id) =>
                    void backend.openFile(id).catch((e) => pushToast(`无法打开文件：${e}`, 'error'))
                  }
                  onRevealFile={(id) =>
                    void backend.revealFile(id).catch((e) => pushToast(`无法定位目录：${e}`, 'error'))
                  }
                  onCopyURL={(u) => {
                    void backend
                      .ignoreClipboardText(u)
                      .catch(() => {})
                      .finally(() => {
                        navigator.clipboard.writeText(u).then(() => pushToast('已复制原始下载链接', 'success'))
                      })
                  }}
                />
              ))}
            </div>
          )}
        </div>
      </main>

      {/* Manual New Task Modal (kept mounted when temporarily obscured by incoming takeover prompt — R7-06) */}
      <NewTaskModal
        key="manual"
        open={manualModalOpen}
        obscured={activePrompt !== null || confirmDialog !== null}
        settings={settings}
        incomingPrompt={null}
        initialBatchText={batchDraft}
        initialTorrent={torrentDraft}
        onClose={() => {
          syncModalRefs(false, activePromptRef.current, confirmOpenRef.current)
          setManualModalOpen(false)
          setBatchDraft('')
          setTorrentDraft(null)
        }}
        onCreated={(count, autoStarted) => {
          pushToast(
            count > 1
              ? autoStarted
                ? `已批量添加 ${count} 个下载任务`
                : `已批量添加 ${count} 个任务（已暂停）`
              : autoStarted
              ? '下载任务已开始'
              : '已加入下载列表（已暂停）',
            'success'
          )
          if (nav === 'settings' || nav === 'trash' || nav === 'completed') {
            setNav('all')
          }
        }}
        onToast={pushToast}
      />

      {/* Incoming Browser Takeover / CLI / Clipboard Confirmation Queue Modal */}
      {activePrompt && (
        <NewTaskModal
          key={activePrompt.promptId}
          open={true}
          obscured={confirmDialog !== null}
          settings={settings}
          incomingPrompt={activePrompt}
          pendingCount={promptQueue.length}
          onClose={() => {
            const closedId = activePrompt.promptId
            setPromptQueue((prev) => {
              const next = prev.filter((p) => p.promptId !== closedId)
              syncModalRefs(manualModalOpenRef.current, next.length > 0, confirmOpenRef.current)
              return next
            })
          }}
          onCreated={(count, autoStarted) => {
            pushToast(
              count > 1
                ? autoStarted
                  ? `已批量添加 ${count} 个下载任务`
                  : `已批量添加 ${count} 个任务（已暂停）`
                : autoStarted
                ? '下载任务已开始'
                : '已加入下载列表（已暂停）',
              'success'
            )
            if (nav === 'settings' || nav === 'trash' || nav === 'completed') {
              setNav('all')
            }
          }}
          onToast={pushToast}
        />
      )}

      {/* In-App Confirmation Dialog (replaces blocking WebView2 window.confirm — R14-20) */}
      {confirmDialog && (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-slate-950/65 backdrop-blur-sm p-4">
          <div className="w-full max-w-md rounded-2xl bg-white dark:bg-surface-900 border border-slate-200 dark:border-slate-700/80 shadow-2xl p-5 space-y-4">
            <div>
              <h3 className="text-sm font-semibold text-slate-900 dark:text-slate-100">
                {confirmDialog.title}
              </h3>
              <p className="mt-1.5 text-xs text-slate-600 dark:text-slate-300 leading-relaxed select-text">
                {confirmDialog.message}
              </p>
            </div>
            <div className="flex items-center justify-end gap-2 pt-1">
              <button
                type="button"
                onClick={() => updateConfirmDialog(null)}
                className="px-3.5 py-1.5 rounded-xl text-xs font-medium text-slate-600 dark:text-slate-300 hover:bg-slate-100 dark:hover:bg-surface-800"
              >
                取消
              </button>
              <button
                type="button"
                onClick={confirmDialog.onConfirm}
                className={`px-4 py-1.5 rounded-xl text-xs font-semibold text-white shadow-md ${
                  confirmDialog.danger
                    ? 'bg-rose-600 hover:bg-rose-500 shadow-rose-500/20'
                    : 'bg-sky-600 hover:bg-sky-500 shadow-sky-500/20'
                }`}
              >
                {confirmDialog.confirmLabel}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* Toast Stack */}
      <div className="fixed bottom-4 right-4 z-50 space-y-2 pointer-events-none">
        {toasts.map((t) => (
          <div
            key={t.id}
            className={`px-4 py-2.5 rounded-xl text-xs font-medium shadow-xl border backdrop-blur-md pointer-events-auto ${
              t.tone === 'success'
                ? 'bg-emerald-950/90 text-emerald-200 border-emerald-500/40'
                : t.tone === 'error'
                ? 'bg-rose-950/90 text-rose-200 border-rose-500/40'
                : 'bg-slate-900/90 text-slate-100 border-slate-700/80'
            }`}
          >
            {t.message}
          </div>
        ))}
      </div>
    </div>
  )
}
