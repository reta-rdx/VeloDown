import React, { useEffect, useRef, useState } from 'react'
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
  obscured?: boolean
  settings: Settings
  incomingPrompt: IncomingPrompt | null
  pendingCount?: number
  initialBatchText?: string
  initialTorrent?: { name: string; base64: string } | null
  onClose: () => void
  onCreated: (count: number, autoStarted: boolean) => void
  onToast: (msg: string, tone?: 'info' | 'success' | 'error') => void
}

type ModalTab = 'single' | 'batch' | 'torrent'

const SAFE_FALLBACK_HEADERS = new Set(['user-agent', 'accept', 'accept-language'])

function dedupeHeadersCaseInsensitive(raw: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = {}
  const seen = new Map<string, string>()
  for (const [k, v] of Object.entries(raw)) {
    const cleanKey = k.trim()
    const cleanVal = (v || '').trim()
    if (!cleanKey || !cleanVal) continue
    const lower = cleanKey.toLowerCase()
    const prevKey = seen.get(lower)
    if (prevKey) {
      delete out[prevKey]
    }
    out[cleanKey] = cleanVal
    seen.set(lower, cleanKey)
  }
  return out
}

function scopePromptHeadersForEditedURL(
  origURL: string,
  nextURL: string,
  headers: Record<string, string>
): Record<string, string> {
  const clean = dedupeHeadersCaseInsensitive(headers)
  if (!origURL || !nextURL || Object.keys(clean).length === 0) {
    return clean
  }
  try {
    const a = new URL(origURL)
    const b = new URL(nextURL)
    if (a.origin === b.origin) {
      return clean
    }
    // Fail closed on cross-origin URL replacement: allowlist only non-sensitive generic headers
    // (dropping Cookie, Authorization, custom auth tokens, Origin, and unrelated Referer) (R13-13).
    const filtered: Record<string, string> = {}
    for (const [k, v] of Object.entries(clean)) {
      if (SAFE_FALLBACK_HEADERS.has(k.trim().toLowerCase())) {
        filtered[k] = v
      }
    }
    return filtered
  } catch {
    // Fail closed on malformed URL: keep only safe non-sensitive allowlisted headers.
    const safe: Record<string, string> = {}
    for (const [k, v] of Object.entries(clean)) {
      if (SAFE_FALLBACK_HEADERS.has(k.trim().toLowerCase())) {
        safe[k] = v
      }
    }
    return safe
  }
}

function isSameHttpOrigin(aRaw: string, bRaw: string): boolean {
  if (!aRaw || !bRaw) return false
  try {
    const a = new URL(aRaw)
    const b = new URL(bRaw)
    return (a.protocol === 'http:' || a.protocol === 'https:') && a.origin === b.origin
  } catch {
    return false
  }
}

function formatHeadersText(hdrs: Record<string, string>): string {
  return Object.entries(hdrs)
    .map(([k, v]) => `${k}: ${v}`)
    .join('\n')
}

// Removes only prompt-seeded sensitive credentials while preserving any user-added headers (R14-07 / R15-10).
function stripSeededPromptHeaders(
  hdrs: Record<string, string>,
  seeded: Record<string, string>
): Record<string, string> {
  const cleaned: Record<string, string> = {}
  for (const [k, v] of Object.entries(hdrs)) {
    const lower = k.trim().toLowerCase()
    if (SAFE_FALLBACK_HEADERS.has(lower)) {
      cleaned[k] = v
      continue
    }
    if (lower === 'cookie' && seeded.cookie) {
      const origCookies = new Set(
        seeded.cookie
          .split(';')
          .map((c) => c.trim())
          .filter(Boolean)
      )
      const keptCookies = v
        .split(';')
        .map((c) => c.trim())
        .filter((c) => c && !origCookies.has(c))
      if (keptCookies.length > 0) {
        cleaned[k] = keptCookies.join('; ')
      }
      continue
    }
    const origVal = seeded[lower]
    if (origVal !== undefined && (v === origVal || v.includes(origVal))) {
      continue
    }
    cleaned[k] = v
  }
  return cleaned
}

function isLikelyHLSUrl(rawUrl: string, taskType?: string, mimeType?: string): boolean {
  if (taskType === 'hls') return true
  if ((mimeType || '').toLowerCase().includes('mpegurl')) return true
  const lower = (rawUrl || '').trim().toLowerCase()
  if (!lower) return false
  try {
    const u = new URL(lower)
    if (u.pathname.endsWith('.m3u8') || u.pathname.endsWith('.m3u')) return true
  } catch {}
  return lower.includes('.m3u8?') || lower.endsWith('.m3u8')
}

export const NewTaskModal: React.FC<NewTaskModalProps> = ({
  open,
  obscured = false,
  settings,
  incomingPrompt,
  pendingCount = 0,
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
  const [headersEdited, setHeadersEdited] = useState(false)
  const [showAdvanced, setShowAdvanced] = useState(false)
  const [autoStart, setAutoStart] = useState(true)

  const [probing, setProbing] = useState(false)
  const [probe, setProbe] = useState<ProbeResult | null>(null)
  const [submitting, setSubmitting] = useState(false)
  const probeSeqRef = useRef(0)
  const batchSeqRef = useRef(0)

  // Batch state
  const [batchText, setBatchText] = useState('')
  const [batchPreview, setBatchPreview] = useState<string[]>([])

  // Torrent state
  const [torrentFile, setTorrentFile] = useState<{ name: string; base64: string } | null>(null)

  const wasOpenRef = useRef(false)
  const lastPromptIdRef = useRef<string | null>(null)
  const lastBatchInitRef = useRef('')
  const lastTorrentInitRef = useRef<{ name: string; base64: string } | null>(null)
  const connectionsEditedRef = useRef(false)
  const filenameEditedRef = useRef(false)
  const closedRef = useRef(false)
  // Tracks original headers seeded by an incoming browser/CLI prompt so cross-origin URL changes scrub
  // prompt-injected credentials even after customHeadersText was edited, while same-origin URL replacement
  // (e.g. Ctrl+A -> Backspace -> Paste) restores unedited prompt credentials cleanly (R14-07).
  const promptOrigHeadersRef = useRef<Record<string, string>>({})
  const promptSeedSensitiveRef = useRef<Record<string, string>>({})
  const prevUrlSameAsPromptOriginRef = useRef(false)

  // Invalidate in-flight probe / batch preview callbacks when the modal unmounts directly
  // (e.g. incoming confirmation prompt removed from promptQueue without open transitioning to false),
  // and reset init-tracking refs so React.StrictMode remounts re-run probe cleanly.
  useEffect(() => {
    return () => {
      probeSeqRef.current += 1
      batchSeqRef.current += 1
      wasOpenRef.current = false
      lastPromptIdRef.current = null
      lastBatchInitRef.current = ''
      lastTorrentInitRef.current = null
    }
  }, [])

  useEffect(() => {
    if (!open) {
      wasOpenRef.current = false
      lastPromptIdRef.current = null
      lastBatchInitRef.current = ''
      lastTorrentInitRef.current = null
      promptOrigHeadersRef.current = {}
      promptSeedSensitiveRef.current = {}
      prevUrlSameAsPromptOriginRef.current = false
      closedRef.current = false
      probeSeqRef.current += 1
      batchSeqRef.current += 1
      setProbing(false)
      setSubmitting(false)
      setTab('single')
      setBatchText('')
      setBatchPreview([])
      setTorrentFile(null)
      return
    }
    const promptId = incomingPrompt?.promptId ?? null
    const justOpened = !wasOpenRef.current
    const promptChanged = promptId !== lastPromptIdRef.current
    const torrentInjected = initialTorrent !== null && initialTorrent !== lastTorrentInitRef.current
    const batchInjected = initialBatchText !== '' && initialBatchText !== lastBatchInitRef.current

    wasOpenRef.current = true
    lastPromptIdRef.current = promptId
    lastTorrentInitRef.current = initialTorrent
    lastBatchInitRef.current = initialBatchText

    // Do not reset an already-open modal on background settings sync or theme toggle (R7-06).
    if (!justOpened && !promptChanged && !torrentInjected && !batchInjected) {
      return
    }

    // Reset ALL fields unconditionally before switching tabs to prevent cross-session cookie/draft leaks.
    closedRef.current = false
    probeSeqRef.current += 1
    setProbing(false)
    setSubmitting(false)
    setSaveDir(settings.defaultSaveDir)
    setConnections(settings.defaultConnections)
    connectionsEditedRef.current = false
    filenameEditedRef.current = false
    setSpeedLimitKB(0)
    setAutoStart(true)
    setProbe(null)
    setShowAdvanced(false)
    setHeadersEdited(false)
    setUrl('')
    setFilename('')
    setCustomHeadersText('')
    setBatchText('')
    setBatchPreview([])
    setTorrentFile(null)
    promptOrigHeadersRef.current = {}
    promptSeedSensitiveRef.current = {}
    prevUrlSameAsPromptOriginRef.current = false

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
        return
      }
      setTab('single')
      setUrl(req.url || '')
      setFilename(req.filename || '')
      // Do NOT lock filenameEditedRef on browser-suggested names so editing the URL still updates filename cleanly.
      filenameEditedRef.current = false
      if (req.saveDir) setSaveDir(req.saveDir)
      if (req.connections && req.connections > 0) {
        setConnections(req.connections)
        connectionsEditedRef.current = true
      } else if (isLikelyHLSUrl(req.url || '', req.type, req.mimeType)) {
        setConnections(settings.hlsConcurrency)
      }
      const hdrs = dedupeHeadersCaseInsensitive(req.headers || {})
      const hasRef = Object.keys(hdrs).some((k) => k.toLowerCase() === 'referer')
      if (!hasRef && req.referer && req.referer.trim()) {
        hdrs['Referer'] = req.referer.trim()
      }
      const seededSensitive: Record<string, string> = {}
      for (const [k, v] of Object.entries(hdrs)) {
        const lower = k.trim().toLowerCase()
        if (!SAFE_FALLBACK_HEADERS.has(lower) && v.trim()) {
          seededSensitive[lower] = v.trim()
        }
      }
      promptOrigHeadersRef.current = { ...hdrs }
      promptSeedSensitiveRef.current = seededSensitive
      prevUrlSameAsPromptOriginRef.current = Boolean(req.url && isSameHttpOrigin(req.url, req.url))
      setCustomHeadersText(formatHeadersText(hdrs))
      if (req.url && !req.url.startsWith('magnet:')) {
        void runProbe(req.url, hdrs)
      }
      return
    }

    setTab('single')
  }, [
    open,
    incomingPrompt,
    initialBatchText,
    initialTorrent,
    settings.defaultSaveDir,
    settings.defaultConnections,
    settings.hlsConcurrency,
  ])

  useEffect(() => {
    if (!open || obscured) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !submitting && !closedRef.current) {
        closedRef.current = true
        onClose()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [open, obscured, submitting, onClose])

  useEffect(() => {
    if (!open || tab !== 'batch') return
    const seq = ++batchSeqRef.current
    const timer = setTimeout(async () => {
      if (!batchText.trim()) {
        if (seq === batchSeqRef.current) setBatchPreview([])
        return
      }
      try {
        const expanded = await backend.expandBatchPreview(batchText)
        if (seq === batchSeqRef.current) setBatchPreview(expanded || [])
      } catch {
        if (seq === batchSeqRef.current) setBatchPreview([])
      }
    }, 220)
    return () => clearTimeout(timer)
  }, [open, batchText, tab])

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
    return dedupeHeadersCaseInsensitive(parsed)
  }

  // Canonical header & referer resolver shared by BOTH runProbe() and handleSubmit()
  // so editing a browser-prompt URL never leaks hidden cookies/tokens on Probe or drops MOTW ReferrerUrl on Submit (R14-07).
  const getEffectiveHeadersAndReferer = (
    targetUrl: string,
    explicitHeaders?: Record<string, string>
  ): { headers: Record<string, string>; referer: string } => {
    const trimmed = targetUrl.trim()
    let hdrs = explicitHeaders ? dedupeHeadersCaseInsensitive(explicitHeaders) : parseHeadersText()
    const origPromptUrl = (incomingPrompt?.request.url || '').trim()
    const sameAsPrompt = Boolean(origPromptUrl && origPromptUrl === trimmed)
    if (!explicitHeaders && origPromptUrl && !sameAsPrompt) {
      if (!headersEdited) {
        hdrs = scopePromptHeadersForEditedURL(origPromptUrl, trimmed, hdrs)
      } else if (!isSameHttpOrigin(origPromptUrl, trimmed)) {
        // Strip only prompt-seeded sensitive credentials on cross-origin URLs while preserving
        // manually added headers (R14-07 / R15-10).
        hdrs = stripSeededPromptHeaders(hdrs, promptSeedSensitiveRef.current)
      }
    }
    const refKey = Object.keys(hdrs).find((k) => k.toLowerCase() === 'referer')
    let referer = refKey ? hdrs[refKey] : ''
    if (!referer && !headersEdited && sameAsPrompt && incomingPrompt?.request.referer) {
      referer = incomingPrompt.request.referer.trim()
      if (referer) {
        hdrs['Referer'] = referer
      }
    }
    return { headers: hdrs, referer }
  }

  const parsedHeaderCount = Object.keys(parseHeadersText()).length
  const isMagnetInput =
    tab === 'single' && (url.trim().toLowerCase().startsWith('magnet:') || probe?.type === 'bt')

  const runProbe = async (targetUrl = url, explicitHdrs?: Record<string, string>) => {
    const trimmed = targetUrl.trim()
    if (!trimmed) return
    const { headers: effectiveHeaders } = getEffectiveHeadersAndReferer(trimmed, explicitHdrs)
    const seq = ++probeSeqRef.current
    setProbing(true)
    try {
      const res = await backend.probeURL(trimmed, effectiveHeaders)
      if (seq !== probeSeqRef.current) return
      setProbe(res)
      if (!connectionsEditedRef.current) {
        setConnections(res.type === 'hls' ? settings.hlsConcurrency : settings.defaultConnections)
      }
      if (res.filename) {
        // Update filename unless the user manually typed one (still preserves browser-suggested name when URL matches).
        setFilename((prev) => {
          if (filenameEditedRef.current) return prev
          return prev.trim() ? prev : res.filename
        })
      }
    } catch (err: any) {
      if (seq !== probeSeqRef.current) return
      onToast(`链接探测失败：${err?.message || err}`, 'error')
    } finally {
      if (seq === probeSeqRef.current) {
        setProbing(false)
      }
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

  const useAutoDefaultDir =
    saveDir.trim() === '' || saveDir.trim() === settings.defaultSaveDir.trim()

  const safeClose = () => {
    if (submitting || closedRef.current) return
    closedRef.current = true
    onClose()
  }

  const finishAndClose = () => {
    if (closedRef.current) return
    closedRef.current = true
    onClose()
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (submitting) return
    setSubmitting(true)
    // Pass empty saveDir when user kept the default save directory so backend AutoCategorize
    // consistently creates category subfolders across all modal/confirm/batch/torrent paths (R9-02).
    const effectiveSaveDir = useAutoDefaultDir ? '' : saveDir.trim()
    const safeSpeedLimitBytes =
      Number.isFinite(speedLimitKB) && speedLimitKB > 0
        ? Math.round(Math.min(speedLimitKB, 10 * 1024 * 1024) * 1024)
        : 0
    try {
      if (tab === 'single') {
        const trimmedUrl = url.trim()
        if (!trimmedUrl) {
          onToast('请输入下载链接、磁力链接或 m3u8 地址', 'error')
          setSubmitting(false)
          return
        }
        const matchedProbe = probe && probe.url.trim() === trimmedUrl ? probe : null
        const matchedPromptReq =
          incomingPrompt && (incomingPrompt.request.url || '').trim() === trimmedUrl
            ? incomingPrompt.request
            : null
        const { headers: reqHeaders, referer: effectiveReferer } = getEffectiveHeadersAndReferer(trimmedUrl)
        const trimmedFilename = filename.trim()
        const isExplicitCustomName =
          filenameEditedRef.current ||
          Boolean(
            matchedPromptReq?.filename &&
              trimmedFilename !== '' &&
              trimmedFilename === matchedPromptReq.filename.trim()
          )
        const req: AddTaskRequest = {
          url: trimmedUrl,
          filename: trimmedFilename || undefined,
          customFilename: isExplicitCustomName,
          saveDir: effectiveSaveDir,
          connections,
          speedLimit: !isMagnetInput ? safeSpeedLimitBytes : 0,
          headers: reqHeaders,
          referer: effectiveReferer || undefined,
          source: incomingPrompt?.source || 'manual',
          autoStart,
          type: matchedProbe?.type || matchedPromptReq?.type,
          mimeType: matchedProbe?.mimeType || matchedPromptReq?.mimeType,
          totalSize: matchedProbe ? matchedProbe.totalSize : matchedPromptReq?.totalSize,
        }
        await backend.addTask(req)
        onCreated(1, autoStart)
        finishAndClose()
      } else if (tab === 'batch') {
        if (!batchText.trim()) {
          onToast('请粘贴至少一个链接', 'error')
          setSubmitting(false)
          return
        }
        const tasks = await backend.addBatchURLsWithOptions(
          batchText,
          effectiveSaveDir,
          connections,
          safeSpeedLimitBytes,
          autoStart
        )
        const count = Array.isArray(tasks) ? tasks.length : 0
        if (count === 0) {
          onToast('未添加任何有效下载任务', 'error')
          setSubmitting(false)
          return
        }
        onCreated(count, autoStart)
        finishAndClose()
      } else if (tab === 'torrent') {
        if (!torrentFile) {
          onToast('请先选择 .torrent 种子文件', 'error')
          setSubmitting(false)
          return
        }
        await backend.addTask({
          url: '',
          torrentBase64: torrentFile.base64,
          customFilename: false,
          saveDir: effectiveSaveDir,
          type: 'bt',
          source: incomingPrompt?.source || 'manual',
          autoStart,
        })
        onCreated(1, autoStart)
        finishAndClose()
      }
    } catch (err: any) {
      onToast(`创建任务失败：${err?.message || err}`, 'error')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div
      className={`fixed inset-0 z-50 flex items-center justify-center bg-slate-950/65 backdrop-blur-sm p-4 ${
        obscured ? 'hidden' : ''
      }`}
    >
      <div className="w-full max-w-xl rounded-2xl bg-white dark:bg-surface-900 border border-slate-200 dark:border-slate-700/80 shadow-2xl overflow-hidden">
        {/* Header */}
        <div className="flex items-center justify-between px-5 py-4 border-b border-slate-200/80 dark:border-slate-800">
          <div className="flex items-center gap-2.5">
            <div className="w-8 h-8 rounded-xl bg-gradient-to-br from-sky-500 to-indigo-600 text-white flex items-center justify-center">
              <Sparkles className="w-4 h-4" />
            </div>
            <div>
              <h2 className="text-base font-semibold text-slate-900 dark:text-slate-100 flex items-center gap-2">
                <span>
                  {incomingPrompt
                    ? incomingPrompt.source === 'clipboard'
                      ? '剪贴板检测到可下载链接'
                      : incomingPrompt.source === 'cli'
                      ? '命令行传入下载任务'
                      : incomingPrompt.source === 'manual'
                      ? '确认添加本地下载任务'
                      : '浏览器下载接管确认'
                    : '新建下载任务'}
                </span>
                {incomingPrompt && pendingCount > 1 && (
                  <span className="px-2 py-0.5 rounded-full text-[11px] font-mono bg-sky-500/15 text-sky-600 dark:text-sky-400 border border-sky-500/30">
                    待确认 1/{pendingCount}
                  </span>
                )}
              </h2>
              <p className="text-[11px] text-slate-500 dark:text-slate-400">
                支持 HTTP/HTTPS 多线程 · BT/磁力链接 · HLS (m3u8) 视频流
              </p>
            </div>
          </div>
          <button
            type="button"
            onClick={safeClose}
            disabled={submitting}
            className="p-1.5 rounded-lg text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 hover:bg-slate-100 dark:hover:bg-surface-800 disabled:opacity-40"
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

        <form onSubmit={handleSubmit} noValidate className="p-5 space-y-4">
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
                    onChange={(e) => {
                      const nextUrl = e.target.value
                      probeSeqRef.current += 1
                      setProbing(false)
                      setProbe(null)
                      setUrl(nextUrl)
                      const origPromptUrl = (incomingPrompt?.request.url || '').trim()
                      if (origPromptUrl) {
                        const nowSameOrigin = isSameHttpOrigin(origPromptUrl, nextUrl.trim())
                        if (!nowSameOrigin && !headersEdited) {
                          const scoped = scopePromptHeadersForEditedURL(
                            origPromptUrl,
                            nextUrl.trim(),
                            parseHeadersText(customHeadersText)
                          )
                          setCustomHeadersText(formatHeadersText(scoped))
                        } else if (!nowSameOrigin && prevUrlSameAsPromptOriginRef.current && headersEdited) {
                          // Strip only prompt-seeded sensitive credentials while preserving user-edited headers (R15-10).
                          const scrubbed = stripSeededPromptHeaders(
                            parseHeadersText(customHeadersText),
                            promptSeedSensitiveRef.current
                          )
                          setCustomHeadersText(formatHeadersText(scrubbed))
                        } else if (nowSameOrigin && !prevUrlSameAsPromptOriginRef.current && !headersEdited) {
                          setCustomHeadersText(formatHeadersText(promptOrigHeadersRef.current))
                        }
                        prevUrlSameAsPromptOriginRef.current = nowSameOrigin
                      }
                      if (!connectionsEditedRef.current) {
                        setConnections(
                          isLikelyHLSUrl(nextUrl) ? settings.hlsConcurrency : settings.defaultConnections
                        )
                      }
                      if (!filenameEditedRef.current) {
                        setFilename('')
                      }
                    }}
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
                  onChange={(e) => {
                    filenameEditedRef.current = e.target.value.trim().length > 0
                    setFilename(e.target.value)
                  }}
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
            {settings.autoCategorize && useAutoDefaultDir && (
              <p className="mt-1 text-[11px] text-sky-600 dark:text-sky-400">
                已开启自动分类：将按文件类型保存至默认目录下的对应子文件夹（如 video / archive / software）
              </p>
            )}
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
                  onChange={(e) => {
                    connectionsEditedRef.current = true
                    setConnections(Number(e.target.value))
                  }}
                  className="w-full accent-sky-500"
                />
              </div>

              <div>
                <label className="block text-xs text-slate-600 dark:text-slate-300 mb-1">
                  {isMagnetInput ? '单任务限速（BT 使用全局限速）' : '单任务限速（KB/s，0 不限）'}
                </label>
                <input
                  type="number"
                  min={0}
                  step={1}
                  disabled={isMagnetInput}
                  value={isMagnetInput ? 0 : speedLimitKB}
                  onChange={(e) => {
                    const n = Number(e.target.value)
                    setSpeedLimitKB(Number.isFinite(n) && n > 0 ? Math.min(n, 10 * 1024 * 1024) : 0)
                  }}
                  className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-1.5 text-xs font-mono text-slate-900 dark:text-slate-100 disabled:opacity-50"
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
                  onChange={(e) => {
                    setHeadersEdited(true)
                    setCustomHeadersText(e.target.value)
                  }}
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
                onClick={safeClose}
                disabled={submitting}
                className="px-4 py-2 rounded-xl text-xs font-medium text-slate-600 dark:text-slate-300 hover:bg-slate-100 dark:hover:bg-surface-800 disabled:opacity-40"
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
