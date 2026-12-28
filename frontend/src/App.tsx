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

  // Modal states
  const [modalOpen, setModalOpen] = useState(false)
  const [incomingPrompt, setIncomingPrompt] = useState<IncomingPrompt | null>(null)
  const [batchDraft, setBatchDraft] = useState('')
  const [torrentDraft, setTorrentDraft] = useState<{ name: string; base64: string } | null>(null)

  const soundOnCompleteRef = useRef(settings.soundOnComplete)
  useEffect(() => {
    soundOnCompleteRef.current = settings.soundOnComplete
  }, [settings.soundOnComplete])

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

    void (async () => {
      try {
        const [initTasks, initSettings, initStats] = await Promise.all([
          backend.listTasks(),
          backend.getSettings(),
          backend.getStats(),
        ])
        setTasks(initTasks || [])
        if (initSettings) setSettings(initSettings)
        if (initStats) setStats(initStats)
      } catch (err) {
        console.error('init failed:', err)
      }
    })()

    const unsubs = [
      backend.onEvent('task:added', (task: Task) => {
        setTasks((prev) => [task, ...prev.filter((t) => t.id !== task.id)])
      }),
      backend.onEvent('task:updated', (task: Task) => {
        setTasks((prev) => {
          const exists = prev.some((t) => t.id === task.id)
          if (!exists) return [task, ...prev]
          return prev.map((t) => (t.id === task.id ? task : t))
        })
      }),
      backend.onEvent('task:removed', (id: string) => {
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
        setBatchDraft('')
        setTorrentDraft(null)
        setIncomingPrompt(prompt)
        setModalOpen(true)
      }),
      backend.onEvent('clipboard:batch', (urls: string[]) => {
        if (Array.isArray(urls) && urls.length > 0) {
          setIncomingPrompt(null)
          setTorrentDraft(null)
          setBatchDraft(urls.join('\n'))
          setModalOpen(true)
        }
      }),
      backend.onEvent('ui:open-new-task', () => {
        setIncomingPrompt(null)
        setBatchDraft('')
        setTorrentDraft(null)
        setModalOpen(true)
      }),
    ]

    // Dispatch any valid URL / .torrent argument passed at cold startup once listeners are ready.
    void backend.flushStartupArgs()

    return () => {
      unsubs.forEach((fn) => fn())
    }
  }, [pushToast])

  // Keyboard shortcut Ctrl+N for New Task
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'n') {
        e.preventDefault()
        setIncomingPrompt(null)
        setBatchDraft('')
        setTorrentDraft(null)
        setModalOpen(true)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])

  // Drag & drop .torrent file onto window
  const handleDrop = (e: React.DragEvent) => {
    e.preventDefault()
    const file = e.dataTransfer.files?.[0]
    if (!file) return
    if (file.name.toLowerCase().endsWith('.torrent')) {
      const reader = new FileReader()
      reader.onload = () => {
        const res = String(reader.result || '')
        const base64 = res.includes(',') ? res.split(',')[1] : res
        setIncomingPrompt(null)
        setBatchDraft('')
        setTorrentDraft({ name: file.name, base64 })
        setModalOpen(true)
      }
      reader.readAsDataURL(file)
    }
  }

  const toggleTheme = async () => {
    const nextTheme = settings.theme === 'dark' ? 'light' : 'dark'
    const updated = { ...settings, theme: nextTheme as 'dark' | 'light' }
    setSettings(updated)
    try {
      await backend.updateSettings(updated)
    } catch {}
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
    setIncomingPrompt(null)
    setBatchDraft('')
    setTorrentDraft(null)
    setModalOpen(true)
  }

  return (
    <div
      onDragOver={(e) => e.preventDefault()}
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
            title="点击查看浏览器接管设置与配对 Token"
          >
            <span className="flex items-center gap-1.5">
              <span className="w-2 h-2 rounded-full bg-emerald-500 animate-pulse" />
              接管桥接在线
            </span>
            <span className="font-mono">:{settings.apiPort}</span>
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
              <Wifi className="w-4 h-4 text-emerald-500" />
              本地 API 监听于 127.0.0.1:{settings.apiPort}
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
                  void backend.clearCompleted()
                  pushToast('已清除已完成列表记录（保留磁盘文件）', 'info')
                }}
                className="px-2.5 py-1.5 rounded-xl text-xs font-medium text-rose-500 hover:bg-rose-500/10"
              >
                清空记录
              </button>
            )}

            {nav === 'trash' && counts.trash > 0 && (
              <button
                onClick={() => {
                  void backend.emptyTrash(false)
                  pushToast('已清空回收站记录', 'info')
                }}
                className="px-2.5 py-1.5 rounded-xl text-xs font-medium text-rose-500 hover:bg-rose-500/10"
              >
                清空回收站
              </button>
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
            <SettingsView settings={settings} onSaved={setSettings} onToast={pushToast} />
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
                  onPause={(id) => void backend.pauseTask(id)}
                  onResume={(id) => void backend.resumeTask(id)}
                  onRetry={(id) => void backend.retryTask(id)}
                  onTrash={(id) => void backend.trashTask(id)}
                  onRestore={(id) => void backend.restoreTask(id)}
                  onDelete={(id, del) => void backend.deleteTask(id, del)}
                  onOpenFile={(id) =>
                    void backend.openFile(id).catch((e) => pushToast(`无法打开文件：${e}`, 'error'))
                  }
                  onRevealFile={(id) =>
                    void backend.revealFile(id).catch((e) => pushToast(`无法定位目录：${e}`, 'error'))
                  }
                  onCopyURL={(u) => {
                    navigator.clipboard.writeText(u).then(() => pushToast('已复制原始下载链接', 'success'))
                  }}
                />
              ))}
            </div>
          )}
        </div>
      </main>

      {/* New Task / Browser Takeover Modal */}
      <NewTaskModal
        open={modalOpen}
        settings={settings}
        incomingPrompt={incomingPrompt}
        initialBatchText={batchDraft}
        initialTorrent={torrentDraft}
        onClose={() => {
          setModalOpen(false)
          setIncomingPrompt(null)
          setBatchDraft('')
          setTorrentDraft(null)
        }}
        onCreated={(count) => {
          pushToast(count > 1 ? `已批量添加 ${count} 个下载任务` : '下载任务已开始', 'success')
          if (nav === 'settings' || nav === 'trash' || nav === 'completed') {
            setNav('all')
          }
        }}
        onToast={pushToast}
      />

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
