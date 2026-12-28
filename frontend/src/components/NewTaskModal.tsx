import React, { useEffect, useState } from 'react'
import {
  FileUp,
  FolderOpen,
  Globe,
  Layers,
  Link2,
  Loader2,
  Magnet,
  Search,
  Sparkles,
  X,
} from 'lucide-react'
import { backend } from '../api/wails'
import type { AddTaskRequest, IncomingPrompt, ProbeResult, Settings } from '../types'
import { formatBytes } from '../utils/format'

interface NewTaskModalProps {
  open: boolean
  settings: Settings
  incomingPrompt: IncomingPrompt | null
  initialBatchText?: string
  initialTorrent?: { name: string; base64: string } | null
  onClose: () => void
  onCreated: (count: number) => void
  onToast: (msg: string, tone?: 'info' | 'success' | 'error') => void
}

type ModalTab = 'single' | 'batch' | 'torrent'

export const NewTaskModal: React.FC<NewTaskModalProps> = ({
  open,
  settings,
  incomingPrompt,
  initialBatchText = '',
  initialTorrent = null,
  onClose,
  onCreated,
  onToast,
}) => {
  const [tab, setTab] = useState<ModalTab>('single')
  const [url, setUrl] = useState('')
  const [filename, setFilename] = useState('')
  const [saveDir, setSaveDir] = useState(settings.defaultSaveDir)
  const [connections, setConnections] = useState(settings.defaultConnections)
  const [speedLimitKB, setSpeedLimitKB] = useState(0)
  const [customHeadersText, setCustomHeadersText] = useState('')
  const [showAdvanced, setShowAdvanced] = useState(false)
  const [autoStart, setAutoStart] = useState(true)

  const [probing, setProbing] = useState(false)
  const [probe, setProbe] = useState<ProbeResult | null>(null)
  const [submitting, setSubmitting] = useState(false)

  // Batch state
  const [batchText, setBatchText] = useState('')
  const [batchPreview, setBatchPreview] = useState<string[]>([])

  // Torrent state
  const [torrentFile, setTorrentFile] = useState<{ name: string; base64: string } | null>(null)

  useEffect(() => {
    if (!open) return
    setSaveDir(settings.defaultSaveDir)
    setConnections(settings.defaultConnections)
    setSpeedLimitKB(0)
    setAutoStart(true)
    setProbe(null)
    setShowAdvanced(false)

    if (initialTorrent) {
      setTab('torrent')
      setTorrentFile(initialTorrent)
      return
    }
    if (initialBatchText) {
      setTab('batch')
      setBatchText(initialBatchText)
      return
    }
    if (incomingPrompt) {
      const req = incomingPrompt.request
      if (req.torrentBase64) {
        setTab('torrent')
        setTorrentFile({
          name: req.filename || 'download.torrent',
          base64: req.torrentBase64,
        })
        setUrl('')
        setFilename('')
        setCustomHeadersText('')
        return
      }
      setTab('single')
      setUrl(req.url || '')
      setFilename(req.filename || '')
      if (req.saveDir) setSaveDir(req.saveDir)
      if (req.connections && req.connections > 0) setConnections(req.connections)
      const hdrs = req.headers || {}
      setCustomHeadersText(
        Object.entries(hdrs)
          .map(([k, v]) => `${k}: ${v}`)
          .join('\n')
      )
      if (req.url && !req.url.startsWith('magnet:')) {
        void runProbe(req.url, hdrs)
      }
      return
    }

    setTab('single')
    setUrl('')
    setFilename('')
    setCustomHeadersText('')
    setBatchText('')
    setBatchPreview([])
    setTorrentFile(null)
  }, [open, incomingPrompt, initialBatchText, initialTorrent, settings.defaultSaveDir, settings.defaultConnections])

  useEffect(() => {
    if (tab !== 'batch') return
    const timer = setTimeout(async () => {
      if (!batchText.trim()) {
        setBatchPreview([])
        return
      }
      try {
        const expanded = await backend.expandBatchPreview(batchText)
        setBatchPreview(expanded || [])
      } catch {
        setBatchPreview([])
      }
    }, 220)
    return () => clearTimeout(timer)
  }, [batchText, tab])

  if (!open) return null

  const parseHeadersText = (text = customHeadersText): Record<string, string> => {
    const parsed: Record<string, string> = {}
    if (!text.trim()) return parsed
    for (const line of text.split('\n')) {
      const idx = line.indexOf(':')
      if (idx > 0) {
        const k = line.slice(0, idx).trim()
        const v = line.slice(idx + 1).trim()
        if (k && v) parsed[k] = v
      }
    }
    return parsed
  }

  const parsedHeaderCount = Object.keys(parseHeadersText()).length

  const runProbe = async (targetUrl = url, hdrs = parseHeadersText()) => {
    const trimmed = targetUrl.trim()
    if (!trimmed) return
    setProbing(true)
    try {
      const res = await backend.probeURL(trimmed, hdrs)
      setProbe(res)
      if (res.filename && !filename) {
        setFilename(res.filename)
      }
    } catch (err: any) {
      onToast(`链接探测失败：${err?.message || err}`, 'error')
    } finally {
      setProbing(false)
    }
  }

  const pickDir = async () => {
    try {
      const dir = await backend.selectDirectory(saveDir)
      if (dir) setSaveDir(dir)
    } catch {}
  }

  const pickTorrent = async () => {
    try {
      const res = await backend.selectTorrentFile()
      if (res && res.base64) {
        setTorrentFile({ name: res.name, base64: res.base64 })
      }
    } catch (err: any) {
      onToast(`读取种子失败：${err?.message || err}`, 'error')
    }
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    setSubmitting(true)
    try {
      if (tab === 'single') {
        if (!url.trim()) {
          onToast('请输入下载链接、磁力链接或 m3u8 地址', 'error')
          setSubmitting(false)
          return
        }
        const req: AddTaskRequest = {
          url: url.trim(),
          filename: filename.trim() || undefined,
          saveDir: saveDir.trim() || settings.defaultSaveDir,
          connections,
          speedLimit: speedLimitKB > 0 ? speedLimitKB * 1024 : 0,
          headers: parseHeadersText(),
          source: incomingPrompt?.source || 'manual',
          autoStart,
          type: probe?.type || incomingPrompt?.request.type,
          mimeType: probe?.mimeType || incomingPrompt?.request.mimeType,
          totalSize: probe?.totalSize || incomingPrompt?.request.totalSize,
        }
        await backend.addTask(req)
        onCreated(1)
        onClose()
      } else if (tab === 'batch') {
        if (!batchText.trim()) {
          onToast('请粘贴至少一个链接', 'error')
          setSubmitting(false)
          return
        }
        const tasks = await backend.addBatchURLs(batchText, saveDir, connections)
        onCreated(tasks.length)
        onClose()
      } else if (tab === 'torrent') {
        if (!torrentFile) {
          onToast('请先选择 .torrent 种子文件', 'error')
          setSubmitting(false)
          return
        }
        await backend.addTask({
          url: '',
          torrentBase64: torrentFile.base64,
          filename: torrentFile.name.replace(/\.torrent$/i, ''),
          saveDir,
          type: 'bt',
          source: 'manual',
          autoStart,
        })
        onCreated(1)
        onClose()
      }
    } catch (err: any) {
      onToast(`创建任务失败：${err?.message || err}`, 'error')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-slate-950/65 backdrop-blur-sm p-4">
      <div className="w-full max-w-xl rounded-2xl bg-white dark:bg-surface-900 border border-slate-200 dark:border-slate-700/80 shadow-2xl overflow-hidden">
        {/* Header */}
        <div className="flex items-center justify-between px-5 py-4 border-b border-slate-200/80 dark:border-slate-800">
          <div className="flex items-center gap-2.5">
            <div className="w-8 h-8 rounded-xl bg-gradient-to-br from-sky-500 to-indigo-600 text-white flex items-center justify-center">
              <Sparkles className="w-4 h-4" />
            </div>
            <div>
              <h2 className="text-base font-semibold text-slate-900 dark:text-slate-100">
                {incomingPrompt
                  ? incomingPrompt.source === 'clipboard'
                    ? '剪贴板检测到可下载链接'
                    : '浏览器下载接管确认'
                  : '新建下载任务'}
              </h2>
              <p className="text-[11px] text-slate-500 dark:text-slate-400">
                支持 HTTP/HTTPS 多线程 · BT/磁力链接 · HLS (m3u8) 视频流
              </p>
            </div>
          </div>
          <button
            onClick={onClose}
            className="p-1.5 rounded-lg text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 hover:bg-slate-100 dark:hover:bg-surface-800"
          >
            <X className="w-4 h-4" />
          </button>
        </div>

        {/* Mode Tabs */}
        {!incomingPrompt && (
          <div className="flex gap-1 px-5 pt-3">
            {[
              { id: 'single' as ModalTab, label: '单链接 / 磁力 / m3u8', icon: Link2 },
              { id: 'batch' as ModalTab, label: '批量链接 / 通配符', icon: Layers },
              { id: 'torrent' as ModalTab, label: 'BT 种子文件', icon: Magnet },
            ].map((t) => {
              const Icon = t.icon
              const active = tab === t.id
              return (
                <button
                  key={t.id}
                  type="button"
                  onClick={() => setTab(t.id)}
                  className={`flex items-center gap-1.5 px-3 py-1.5 rounded-xl text-xs font-medium transition-colors ${
                    active
                      ? 'bg-sky-500/15 text-sky-600 dark:text-sky-400 border border-sky-500/30'
                      : 'text-slate-500 hover:bg-slate-100 dark:hover:bg-surface-800'
                  }`}
                >
                  <Icon className="w-3.5 h-3.5" />
                  {t.label}
                </button>
              )
            })}
          </div>
        )}

        <form onSubmit={handleSubmit} className="p-5 space-y-4">
          {tab === 'single' && (
            <>
              <div>
                <label className="block text-xs font-medium text-slate-600 dark:text-slate-300 mb-1.5">
                  下载地址（URL / magnet:? / .m3u8）
                </label>
                <div className="flex gap-2">
                  <input
                    type="text"
                    value={url}
                    onChange={(e) => setUrl(e.target.value)}
                    placeholder="https://... 或 magnet:?xt=urn:btih:... 或 .m3u8"
                    className="flex-1 rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 text-sm text-slate-900 dark:text-slate-100 focus:outline-none focus:ring-2 focus:ring-sky-500/50 select-text"
                    autoFocus
                  />
                  <button
                    type="button"
                    onClick={() => runProbe()}
                    disabled={probing || !url.trim()}
                    className="px-3 py-2 rounded-xl bg-slate-100 dark:bg-surface-800 hover:bg-slate-200 dark:hover:bg-surface-700 text-xs font-medium text-slate-700 dark:text-slate-200 flex items-center gap-1.5 disabled:opacity-50 shrink-0"
                  >
                    {probing ? <Loader2 className="w-3.5 h-3.5 animate-spin" /> : <Search className="w-3.5 h-3.5" />}
                    探测
                  </button>
                </div>
              </div>

              {/* Probe Summary */}
              {probe && (
                <div className="flex flex-wrap items-center gap-2 px-3 py-2 rounded-xl bg-sky-500/10 border border-sky-500/20 text-xs text-sky-700 dark:text-sky-300">
                  <span className="font-semibold uppercase">{probe.type}</span>
                  <span>·</span>
                  <span>{probe.totalSize > 0 ? formatBytes(probe.totalSize) : '动态大小'}</span>
                  <span>·</span>
                  <span>{probe.resumable ? '支持多线程断点续传' : '单流模式'}</span>
                  {probe.hlsVariants && probe.hlsVariants.length > 0 && (
                    <>
                      <span>·</span>
                      <span>最高画质 {probe.hlsVariants[0].label}</span>
                    </>
                  )}
                </div>
              )}

              {/* Filename */}
              <div>
                <label className="block text-xs font-medium text-slate-600 dark:text-slate-300 mb-1.5">
                  保存文件名（留空则自动解析）
                </label>
                <input
                  type="text"
                  value={filename}
                  onChange={(e) => setFilename(e.target.value)}
                  placeholder="自动识别服务端文件名..."
                  className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 text-sm text-slate-900 dark:text-slate-100 focus:outline-none focus:ring-2 focus:ring-sky-500/50 select-text"
                />
              </div>
            </>
          )}

          {tab === 'batch' && (
            <div>
              <label className="block text-xs font-medium text-slate-600 dark:text-slate-300 mb-1.5">
                每行一条链接，支持序号通配符（例如 <code className="font-mono text-sky-500">https://site.com/p_[001-020].jpg</code>）
              </label>
              <textarea
                rows={5}
                value={batchText}
                onChange={(e) => setBatchText(e.target.value)}
                placeholder={'https://example.com/file_[01-05].zip\nhttps://example.com/video.mp4\nmagnet:?xt=urn:btih:...'}
                className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 p-3 text-xs font-mono text-slate-900 dark:text-slate-100 focus:outline-none focus:ring-2 focus:ring-sky-500/50 select-text"
              />
              <div className="mt-1.5 flex items-center justify-between text-xs text-slate-500 dark:text-slate-400">
                <span>已解析有效任务：{batchPreview.length} 个</span>
                {batchPreview.length > 0 && (
                  <span className="truncate max-w-xs font-mono text-[11px]">{batchPreview[0]}</span>
                )}
              </div>
            </div>
          )}

          {tab === 'torrent' && (
            <div
              onClick={pickTorrent}
              className="cursor-pointer rounded-2xl border-2 border-dashed border-slate-300 dark:border-slate-700 hover:border-sky-500/70 p-7 text-center transition-colors bg-slate-50/70 dark:bg-surface-950/60"
            >
              <FileUp className="w-9 h-9 mx-auto text-violet-500 mb-2" />
              {torrentFile ? (
                <div>
                  <p className="text-sm font-semibold text-slate-800 dark:text-slate-100">{torrentFile.name}</p>
                  <p className="text-xs text-emerald-500 mt-1">种子文件已就绪 · 点击可重新选择</p>
                </div>
              ) : (
                <div>
                  <p className="text-sm font-medium text-slate-700 dark:text-slate-200">
                    点击选择本地 .torrent 种子文件
                  </p>
                  <p className="text-xs text-slate-500 mt-1">也可直接将 .torrent 文件拖拽到主窗口任意位置</p>
                </div>
              )}
            </div>
          )}

          {/* Save Directory */}
          <div>
            <label className="block text-xs font-medium text-slate-600 dark:text-slate-300 mb-1.5">
              保存位置
            </label>
            <div className="flex gap-2">
              <input
                type="text"
                value={saveDir}
                onChange={(e) => setSaveDir(e.target.value)}
                className="flex-1 rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 text-xs font-mono text-slate-800 dark:text-slate-200 focus:outline-none focus:ring-2 focus:ring-sky-500/50 select-text"
              />
              <button
                type="button"
                onClick={pickDir}
                className="px-3 py-2 rounded-xl bg-slate-100 dark:bg-surface-800 hover:bg-slate-200 dark:hover:bg-surface-700 text-xs font-medium text-slate-700 dark:text-slate-200 flex items-center gap-1.5 shrink-0"
              >
                <FolderOpen className="w-3.5 h-3.5" />
                浏览
              </button>
            </div>
          </div>

          {/* Threads & Quick Options */}
          {tab !== 'torrent' && (
            <div className="grid grid-cols-2 gap-3">
              <div>
                <div className="flex justify-between text-xs mb-1">
                  <span className="text-slate-600 dark:text-slate-300">下载线程数</span>
                  <span className="font-mono font-semibold text-sky-500">{connections} 线程</span>
                </div>
                <input
                  type="range"
                  min={1}
                  max={32}
                  value={connections}
                  onChange={(e) => setConnections(Number(e.target.value))}
                  className="w-full accent-sky-500"
                />
              </div>

              <div>
                <label className="block text-xs text-slate-600 dark:text-slate-300 mb-1">
                  单任务限速（KB/s，0 不限）
                </label>
                <input
                  type="number"
                  min={0}
                  step={256}
                  value={speedLimitKB}
                  onChange={(e) => setSpeedLimitKB(Math.max(0, Number(e.target.value)))}
                  className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-1.5 text-xs font-mono text-slate-900 dark:text-slate-100"
                />
              </div>
            </div>
          )}

          {/* Advanced Headers (Cookie/Referer) */}
          {tab === 'single' && (
            <div>
              <button
                type="button"
                onClick={() => setShowAdvanced((v) => !v)}
                className="text-xs text-sky-600 dark:text-sky-400 hover:underline flex items-center gap-1"
              >
                <Globe className="w-3.5 h-3.5" />
                {showAdvanced ? '隐藏自定义请求头 / Cookie' : '展开请求头 / Cookie 透传'}
                {parsedHeaderCount > 0 && ` (已携带 ${parsedHeaderCount} 项)`}
              </button>
              {showAdvanced && (
                <textarea
                  rows={3}
                  value={customHeadersText}
                  onChange={(e) => setCustomHeadersText(e.target.value)}
                  placeholder={'Referer: https://example.com/\nCookie: session=xxx'}
                  className="mt-2 w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 p-2.5 text-xs font-mono text-slate-800 dark:text-slate-200 select-text"
                />
              )}
            </div>
          )}

          {/* Footer actions */}
          <div className="flex items-center justify-between pt-2 border-t border-slate-200/80 dark:border-slate-800">
            <label className="flex items-center gap-2 text-xs text-slate-600 dark:text-slate-300 cursor-pointer">
              <input
                type="checkbox"
                checked={autoStart}
                onChange={(e) => setAutoStart(e.target.checked)}
                className="rounded accent-sky-500"
              />
              立即开始下载
            </label>

            <div className="flex items-center gap-2">
              <button
                type="button"
                onClick={onClose}
                className="px-4 py-2 rounded-xl text-xs font-medium text-slate-600 dark:text-slate-300 hover:bg-slate-100 dark:hover:bg-surface-800"
              >
                取消
              </button>
              <button
                type="submit"
                disabled={submitting}
                className="px-5 py-2 rounded-xl text-xs font-semibold text-white bg-gradient-to-r from-sky-500 to-indigo-600 hover:from-sky-400 hover:to-indigo-500 shadow-lg shadow-sky-500/25 disabled:opacity-50 flex items-center gap-1.5"
              >
                {submitting && <Loader2 className="w-3.5 h-3.5 animate-spin" />}
                {tab === 'batch' ? `批量添加 (${batchPreview.length})` : '开始下载'}
              </button>
            </div>
          </div>
        </form>
      </div>
    </div>
  )
}
