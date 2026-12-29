import React, { useEffect, useRef, useState } from 'react'
import {
  CheckCircle2,
  Clipboard,
  Copy,
  FolderOpen,
  Globe,
  HardDrive,
  Magnet,
  Plug,
  RefreshCw,
  Save,
  ShieldCheck,
  Sliders,
} from 'lucide-react'
import { backend } from '../api/wails'
import type { Settings, SystemInfo } from '../types'

interface SettingsViewProps {
  settings: Settings
  onSaved: (next: Settings) => void
  onToast: (msg: string, tone?: 'info' | 'success' | 'error') => void
}

function parseFiniteNonNegative(raw: string, prev: number, max?: number): number {
  if (raw.trim() === '') return 0
  const n = Number(raw)
  if (!Number.isFinite(n)) return Number.isFinite(prev) ? prev : 0
  const clamped = Math.max(0, n)
  return max !== undefined ? Math.min(clamped, max) : clamped
}

function finiteOrZero(n: number): number {
  return Number.isFinite(n) ? n : 0
}

export const SettingsView: React.FC<SettingsViewProps> = ({ settings, onSaved, onToast }) => {
  const [form, setForm] = useState<Settings>(settings)
  const [sysInfo, setSysInfo] = useState<SystemInfo | null>(null)
  const [extText, setExtText] = useState((settings.clipboardExtensions || []).join(', '))
  const [extensionID, setExtensionID] = useState(settings.allowedExtensionId || '')
  const [saving, setSaving] = useState(false)
  const [installingHost, setInstallingHost] = useState(false)
  const prevSettingsRef = useRef<Settings>(settings)

  useEffect(() => {
    const prev = prevSettingsRef.current
    prevSettingsRef.current = settings
    const {
      theme: prevTheme,
      apiToken: prevTok,
      allowedExtensionId: prevExt,
      ...prevRest
    } = prev
    const {
      theme: nextTheme,
      apiToken: nextTok,
      allowedExtensionId: nextExt,
      ...nextRest
    } = settings
    if (JSON.stringify(prevRest) === JSON.stringify(nextRest)) {
      // Preserve unsaved form edits whenever non-meta settings did not change on the backend
      // (covers theme toggle, token rotation, extension bind/unbind, and identical-settings refreshes).
      if (prevTheme !== nextTheme || prevTok !== nextTok || prevExt !== nextExt) {
        setForm((f) => ({
          ...f,
          theme: nextTheme,
          apiToken: nextTok,
          allowedExtensionId: nextExt,
        }))
        if (prevExt !== nextExt) {
          setExtensionID(nextExt || '')
        }
      }
      return
    }
    setForm(settings)
    setExtText((settings.clipboardExtensions || []).join(', '))
    if (prevExt !== nextExt) {
      setExtensionID(nextExt || '')
    }
  }, [settings])

  const loadSystemInfo = async () => {
    try {
      const info = await backend.getSystemInfo()
      setSysInfo(info)
    } catch {}
  }

  useEffect(() => {
    void loadSystemInfo()
  }, [])

  const save = async () => {
    const port = Number(form.apiPort)
    if (!Number.isInteger(port) || port < 1024 || port > 65535) {
      onToast('本地接管端口必须为 1024–65535 之间的整数', 'error')
      return
    }
    const safeInt = (v: number, fallback: number, min: number, max?: number) => {
      if (!Number.isFinite(v)) return fallback
      let n = Math.round(v)
      if (n < min) n = min
      if (max !== undefined && n > max) n = max
      return n
    }
    const trimmedExtID = extensionID.trim()
    const prevBoundExtID = (form.allowedExtensionId || '').trim()
    // Validate extension ID upfront and commit updateSettings BEFORE bindExtensionID so an invalid
    // proxy/port never leaves extension binding or Native Host registration half-mutated (R16-06).
    if (
      trimmedExtID !== prevBoundExtID &&
      trimmedExtID !== '' &&
      !/^(?:chrome-extension:\/\/)?[a-pA-P]{32}\/?$/.test(trimmedExtID)
    ) {
      onToast('扩展程序 ID 格式无效：应为 32 位字母（a-p）', 'error')
      return
    }
    setSaving(true)
    try {
      const parsedExts = extText
        .split(/[,，;；、\s]+/)
        .map((s) => s.trim().replace(/^\*\./, '').replace(/^\./, ''))
        .filter(Boolean)
      let next = await backend.updateSettings({
        ...form,
        apiPort: port,
        allowedExtensionId: prevBoundExtID,
        maxConcurrentTasks: safeInt(form.maxConcurrentTasks, settings.maxConcurrentTasks, 1, 20),
        defaultConnections: safeInt(form.defaultConnections, settings.defaultConnections, 1, 32),
        hlsConcurrency: safeInt(form.hlsConcurrency, settings.hlsConcurrency, 1, 32),
        globalSpeedLimit: Number.isFinite(form.globalSpeedLimit) ? Math.max(0, Math.round(form.globalSpeedLimit)) : 0,
        globalUploadLimit: Number.isFinite(form.globalUploadLimit) ? Math.max(0, Math.round(form.globalUploadLimit)) : 0,
        seedRatioLimit: Number.isFinite(form.seedRatioLimit) ? Math.max(0, form.seedRatioLimit) : 0,
        clipboardExtensions: parsedExts,
      })
      if (trimmedExtID !== prevBoundExtID) {
        next = await backend.bindExtensionID(trimmedExtID)
      }
      setForm(next)
      setExtText((next.clipboardExtensions || []).join(', '))
      setExtensionID(next.allowedExtensionId || '')
      onSaved(next)
      onToast('设置已保存并实时生效', 'success')
      void loadSystemInfo()
    } catch (err: any) {
      onToast(`保存失败：${err?.message || err}`, 'error')
    } finally {
      setSaving(false)
    }
  }

  const pickSaveDir = async () => {
    try {
      const dir = await backend.selectDirectory(form.defaultSaveDir)
      if (dir) setForm((f) => ({ ...f, defaultSaveDir: dir }))
    } catch {}
  }

  const regenToken = async () => {
    try {
      const next = await backend.regenerateAPIToken()
      // Patch only apiToken in form so unsaved changes to other fields are preserved.
      setForm((f) => ({ ...f, apiToken: next.apiToken }))
      onSaved(next)
      onToast('已生成新的安全配对 Token，请同步更新浏览器扩展设置', 'info')
    } catch (err: any) {
      onToast(`重置 Token 失败：${err?.message || err}`, 'error')
    }
  }

  const copyText = (text: string, label: string) => {
    navigator.clipboard.writeText(text).then(
      () => onToast(`已复制 ${label}`, 'success'),
      () => onToast('复制失败', 'error')
    )
  }

  const syncFreshExtensionBinding = async (preserveInputIfUnchanged = false) => {
    try {
      const freshSettings = await backend.getSettings()
      if (freshSettings) {
        const prevBound = form.allowedExtensionId || ''
        const nextBound = freshSettings.allowedExtensionId || ''
        setForm((f) => ({ ...f, allowedExtensionId: freshSettings.allowedExtensionId }))
        onSaved(freshSettings)
        if (!preserveInputIfUnchanged || nextBound !== prevBound) {
          setExtensionID(nextBound)
        }
      }
    } catch {}
  }

  const installHost = async () => {
    setInstallingHost(true)
    try {
      const manifestPath = await backend.installNativeHost(extensionID)
      await syncFreshExtensionBinding(false)
      onToast(`Native Messaging 注册成功！清单路径：${manifestPath}`, 'success')
      void loadSystemInfo()
    } catch (err: any) {
      await syncFreshExtensionBinding(true)
      onToast(err?.message || String(err), 'error')
      void loadSystemInfo()
    } finally {
      setInstallingHost(false)
    }
  }

  const unbindExtension = async () => {
    setInstallingHost(true)
    try {
      const next = await backend.bindExtensionID('')
      setForm((f) => ({ ...f, allowedExtensionId: '' }))
      onSaved(next)
      setExtensionID('')
      onToast('已解除扩展 ID 绑定限制', 'info')
      void loadSystemInfo()
    } catch (err: any) {
      onToast(`解除绑定失败：${err?.message || err}`, 'error')
    } finally {
      setInstallingHost(false)
    }
  }

  return (
    <div className="max-w-4xl mx-auto space-y-5 pb-10">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-xl font-bold text-slate-900 dark:text-slate-100">偏好设置与浏览器接管</h1>
          <p className="text-xs text-slate-500 dark:text-slate-400 mt-0.5">
            配置下载内核并发、限速、BitTorrent 做种策略及 Chrome / Edge 扩展配对
          </p>
        </div>
        <button
          onClick={save}
          disabled={saving}
          className="px-4 py-2 rounded-xl bg-gradient-to-r from-sky-500 to-indigo-600 hover:from-sky-400 hover:to-indigo-500 text-white text-xs font-semibold shadow-lg shadow-sky-500/20 flex items-center gap-1.5"
        >
          <Save className="w-3.5 h-3.5" />
          {saving ? '保存中...' : '保存设置'}
        </button>
      </div>

      {/* Browser Takeover & Pairing Section */}
      <section className="rounded-2xl bg-white dark:bg-surface-900/90 border border-slate-200/80 dark:border-slate-800/80 p-5 space-y-4">
        <div className="flex items-center gap-2 text-sm font-semibold text-slate-900 dark:text-slate-100">
          <Globe className="w-4 h-4 text-sky-500" />
          Chrome / Edge 浏览器接管与桥接配置
        </div>

        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <div>
            <label className="block text-xs text-slate-500 dark:text-slate-400 mb-1">本地接管端口 (127.0.0.1)</label>
            <input
              type="number"
              value={finiteOrZero(form.apiPort)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  apiPort: Math.trunc(parseFiniteNonNegative(e.target.value, f.apiPort, 65535)),
                }))
              }
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 text-xs font-mono"
            />
          </div>

          <div className="md:col-span-2">
            <label className="block text-xs text-slate-500 dark:text-slate-400 mb-1">
              扩展安全配对 Token（填入 Chrome/Edge 扩展设置）
            </label>
            <div className="flex gap-2">
              <input
                type="text"
                readOnly
                value={form.apiToken}
                className="flex-1 rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 text-xs font-mono select-text"
              />
              <button
                type="button"
                onClick={() => copyText(form.apiToken, 'API Token')}
                className="px-3 py-2 rounded-xl bg-slate-100 dark:bg-surface-800 hover:bg-slate-200 dark:hover:bg-surface-700 text-xs flex items-center gap-1"
              >
                <Copy className="w-3.5 h-3.5" /> 复制
              </button>
              <button
                type="button"
                onClick={regenToken}
                className="px-3 py-2 rounded-xl bg-slate-100 dark:bg-surface-800 hover:bg-slate-200 dark:hover:bg-surface-700 text-xs flex items-center gap-1"
                title="重新生成 Token"
              >
                <RefreshCw className="w-3.5 h-3.5" />
              </button>
            </div>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-4 pt-1">
          <span className="text-xs text-slate-600 dark:text-slate-300">浏览器拦截下载后：</span>
          {[
            { id: 'confirm' as const, label: '弹窗确认（可改文件名、路径与线程数）' },
            { id: 'silent' as const, label: '静默极速接管（直接按默认目录开始下载）' },
          ].map((opt) => (
            <label key={opt.id} className="flex items-center gap-2 text-xs cursor-pointer">
              <input
                type="radio"
                name="takeoverMode"
                checked={form.browserTakeoverMode === opt.id}
                onChange={() => setForm((f) => ({ ...f, browserTakeoverMode: opt.id }))}
                className="accent-sky-500"
              />
              <span>{opt.label}</span>
            </label>
          ))}
        </div>

        {/* Native Messaging Registration */}
        <div className="rounded-xl bg-slate-50 dark:bg-surface-950/70 border border-slate-200/80 dark:border-slate-800 p-4 space-y-2.5">
          <div className="flex items-center justify-between">
            <div className="flex items-center gap-2 text-xs font-semibold text-slate-800 dark:text-slate-200">
              <Plug className="w-4 h-4 text-emerald-500" />
              离线自动唤醒（Chrome / Edge Native Messaging）
            </div>
            {sysInfo?.nativeHostReady ? (
              <span className="inline-flex items-center gap-1 text-[11px] font-medium text-emerald-600 dark:text-emerald-400">
                <CheckCircle2 className="w-3.5 h-3.5" /> 已注册
              </span>
            ) : (
              <span className="text-[11px] text-slate-400">未注册（仅在客户端打开时接管）</span>
            )}
          </div>
          <p className="text-[11px] text-slate-500 dark:text-slate-400 leading-relaxed">
            在浏览器地址栏打开 <code className="font-mono text-sky-500">chrome://extensions</code> 或{' '}
            <code className="font-mono text-sky-500">edge://extensions</code>，开启开发者模式并加载已解压的扩展目录
            {sysInfo?.extensionDir ? (
              <button
                type="button"
                onClick={() => copyText(sysInfo.extensionDir, '扩展目录路径')}
                className="mx-1 underline text-sky-500 font-mono"
              >
                {sysInfo.extensionDir}
              </button>
            ) : (
              ' extension/'
            )}
            ，然后把该扩展的 ID 粘贴到下方点击注册（写入当前用户 HKCU 注册表，无需管理员权限），即可实现“软件没开也能自动唤醒接管”。
          </p>
          <div className="flex gap-2">
            <input
              type="text"
              value={extensionID}
              onChange={(e) => setExtensionID(e.target.value)}
              placeholder="粘贴 Chrome/Edge 扩展 ID，例如 abcdefghijklmnop..."
              className="flex-1 rounded-xl bg-white dark:bg-surface-900 border border-slate-200 dark:border-slate-700/80 px-3 py-1.5 text-xs font-mono select-text"
            />
            <button
              type="button"
              onClick={installHost}
              disabled={installingHost}
              className="px-3.5 py-1.5 rounded-xl bg-emerald-600 hover:bg-emerald-500 text-white text-xs font-medium shrink-0 disabled:opacity-50"
            >
              {installingHost ? '处理中...' : '一键注册唤醒'}
            </button>
            {(form.allowedExtensionId || sysInfo?.effectiveExtensionId) && (
              <button
                type="button"
                onClick={unbindExtension}
                disabled={installingHost}
                title={`当前已限制仅允许扩展 ${form.allowedExtensionId || sysInfo?.effectiveExtensionId} 访问本地 API`}
                className="px-3 py-1.5 rounded-xl bg-slate-200/80 dark:bg-surface-800 hover:bg-rose-500/15 hover:text-rose-500 text-slate-600 dark:text-slate-300 text-xs font-medium shrink-0 disabled:opacity-50 transition-colors"
              >
                解除绑定
              </button>
            )}
          </div>
        </div>
      </section>

      {/* Storage & General */}
      <section className="rounded-2xl bg-white dark:bg-surface-900/90 border border-slate-200/80 dark:border-slate-800/80 p-5 space-y-4">
        <div className="flex items-center gap-2 text-sm font-semibold text-slate-900 dark:text-slate-100">
          <HardDrive className="w-4 h-4 text-sky-500" />
          常规与存储
        </div>

        <div>
          <label className="block text-xs text-slate-500 dark:text-slate-400 mb-1">默认下载保存目录</label>
          <div className="flex gap-2">
            <input
              type="text"
              value={form.defaultSaveDir}
              onChange={(e) => setForm((f) => ({ ...f, defaultSaveDir: e.target.value }))}
              className="flex-1 rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 text-xs font-mono select-text"
            />
            <button
              type="button"
              onClick={pickSaveDir}
              className="px-3 py-2 rounded-xl bg-slate-100 dark:bg-surface-800 hover:bg-slate-200 dark:hover:bg-surface-700 text-xs flex items-center gap-1"
            >
              <FolderOpen className="w-3.5 h-3.5" /> 选择目录
            </button>
          </div>
        </div>

        <div className="grid grid-cols-1 sm:grid-cols-2 gap-3 text-xs">
          <label className="flex items-center gap-2.5 cursor-pointer">
            <input
              type="checkbox"
              checked={form.autoCategorize}
              onChange={(e) => setForm((f) => ({ ...f, autoCategorize: e.target.checked }))}
              className="accent-sky-500"
            />
            <span>按文件类别自动建立子文件夹（video / archive / software 等）</span>
          </label>

          <label className="flex items-center gap-2.5 cursor-pointer">
            <input
              type="checkbox"
              checked={form.minimizeToTray}
              onChange={(e) => setForm((f) => ({ ...f, minimizeToTray: e.target.checked }))}
              className="accent-sky-500"
            />
            <span>点击关闭按钮时最小化到系统托盘后台保活</span>
          </label>

          <label className="flex items-center gap-2.5 cursor-pointer">
            <input
              type="checkbox"
              checked={form.soundOnComplete}
              onChange={(e) => setForm((f) => ({ ...f, soundOnComplete: e.target.checked }))}
              className="accent-sky-500"
            />
            <span>下载完成时播放提示音</span>
          </label>
        </div>
      </section>

      {/* Engine & Network */}
      <section className="rounded-2xl bg-white dark:bg-surface-900/90 border border-slate-200/80 dark:border-slate-800/80 p-5 space-y-4">
        <div className="flex items-center gap-2 text-sm font-semibold text-slate-900 dark:text-slate-100">
          <Sliders className="w-4 h-4 text-sky-500" />
          下载引擎、并发与网络代理
        </div>

        <div className="grid grid-cols-1 sm:grid-cols-2 md:grid-cols-4 gap-4 text-xs">
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">最大同时下载任务</label>
            <input
              type="number"
              min={1}
              max={20}
              value={finiteOrZero(form.maxConcurrentTasks)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  maxConcurrentTasks: Math.trunc(
                    parseFiniteNonNegative(e.target.value, f.maxConcurrentTasks, 20)
                  ),
                }))
              }
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono"
            />
          </div>
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">默认 HTTP 线程数 (1-32)</label>
            <input
              type="number"
              min={1}
              max={32}
              value={finiteOrZero(form.defaultConnections)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  defaultConnections: Math.trunc(
                    parseFiniteNonNegative(e.target.value, f.defaultConnections, 32)
                  ),
                }))
              }
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono"
            />
          </div>
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">HLS (m3u8) 并发切片数</label>
            <input
              type="number"
              min={1}
              max={32}
              value={finiteOrZero(form.hlsConcurrency)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  hlsConcurrency: Math.trunc(
                    parseFiniteNonNegative(e.target.value, f.hlsConcurrency, 32)
                  ),
                }))
              }
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono"
            />
          </div>
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">全局下载限速 (KB/s, 0不限)</label>
            <input
              type="number"
              min={0}
              step={512}
              value={Math.round(finiteOrZero(form.globalSpeedLimit) / 1024)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  globalSpeedLimit:
                    Math.round(
                      parseFiniteNonNegative(
                        e.target.value,
                        Math.round(finiteOrZero(f.globalSpeedLimit) / 1024),
                        10 * 1024 * 1024
                      )
                    ) * 1024,
                }))
              }
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono"
            />
          </div>
        </div>

        <div className="grid grid-cols-1 md:grid-cols-2 gap-4 text-xs">
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">
              网络代理（留空则跟随系统代理，如 http://127.0.0.1:7890）
            </label>
            <input
              type="text"
              value={form.proxyUrl}
              onChange={(e) => setForm((f) => ({ ...f, proxyUrl: e.target.value }))}
              placeholder="http://127.0.0.1:7890"
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono select-text"
            />
          </div>
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">
              FFmpeg 路径（用于 HLS 无损封装 MP4）
            </label>
            <div className="flex items-center gap-2">
              <input
                type="text"
                value={form.ffmpegPath}
                onChange={(e) => setForm((f) => ({ ...f, ffmpegPath: e.target.value }))}
                placeholder="自动检测 PATH 中的 ffmpeg"
                className="flex-1 rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono select-text"
              />
              {form.ffmpegPath.trim() !== (settings.ffmpegPath || '').trim() ? (
                <span className="text-slate-400 text-[11px] font-medium shrink-0">保存后检测</span>
              ) : sysInfo?.ffmpegAvailable ? (
                <span className="text-emerald-500 text-[11px] font-medium shrink-0 flex items-center gap-1">
                  <ShieldCheck className="w-3.5 h-3.5" /> 就绪
                </span>
              ) : form.ffmpegPath.trim() ? (
                <span className="text-amber-500 text-[11px] font-medium shrink-0">路径无效</span>
              ) : (
                <span className="text-slate-400 text-[11px] font-medium shrink-0">未检测到</span>
              )}
            </div>
          </div>
        </div>
      </section>

      {/* BitTorrent Settings */}
      <section className="rounded-2xl bg-white dark:bg-surface-900/90 border border-slate-200/80 dark:border-slate-800/80 p-5 space-y-4">
        <div className="flex items-center gap-2 text-sm font-semibold text-slate-900 dark:text-slate-100">
          <Magnet className="w-4 h-4 text-violet-500" />
          BitTorrent / 磁力策略
        </div>
        <div className="grid grid-cols-1 sm:grid-cols-3 gap-4 text-xs items-center">
          <label className="flex items-center gap-2 cursor-pointer">
            <input
              type="checkbox"
              checked={form.stopSeedingOnComplete}
              onChange={(e) => setForm((f) => ({ ...f, stopSeedingOnComplete: e.target.checked }))}
              className="accent-violet-500"
            />
            <span>下载完成后立即停止做种</span>
          </label>
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">全局上传限速 (KB/s, 0不限)</label>
            <input
              type="number"
              min={0}
              step={128}
              value={Math.round(finiteOrZero(form.globalUploadLimit) / 1024)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  globalUploadLimit:
                    Math.round(
                      parseFiniteNonNegative(
                        e.target.value,
                        Math.round(finiteOrZero(f.globalUploadLimit) / 1024),
                        10 * 1024 * 1024
                      )
                    ) * 1024,
                }))
              }
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono"
            />
          </div>
          <div>
            <label className="block text-slate-500 dark:text-slate-400 mb-1">做种分享率上限（0 不限）</label>
            <input
              type="number"
              min={0}
              step={0.1}
              value={finiteOrZero(form.seedRatioLimit)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  seedRatioLimit: parseFiniteNonNegative(e.target.value, f.seedRatioLimit, 1000),
                }))
              }
              className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 font-mono"
            />
          </div>
        </div>
      </section>

      {/* Clipboard Monitor */}
      <section className="rounded-2xl bg-white dark:bg-surface-900/90 border border-slate-200/80 dark:border-slate-800/80 p-5 space-y-3">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-2 text-sm font-semibold text-slate-900 dark:text-slate-100">
            <Clipboard className="w-4 h-4 text-sky-500" />
            剪贴板自动监听
          </div>
          <label className="flex items-center gap-2 text-xs cursor-pointer">
            <input
              type="checkbox"
              checked={form.clipboardMonitor}
              onChange={(e) => setForm((f) => ({ ...f, clipboardMonitor: e.target.checked }))}
              className="accent-sky-500"
            />
            <span>启用自动捕获（磁力 / m3u8 / 指定后缀直链）</span>
          </label>
        </div>
        <div>
          <label className="block text-xs text-slate-500 dark:text-slate-400 mb-1">
            监听的文件后缀（逗号分隔）
          </label>
          <input
            type="text"
            value={extText}
            onChange={(e) => setExtText(e.target.value)}
            className="w-full rounded-xl bg-slate-100 dark:bg-surface-950 border border-slate-200 dark:border-slate-700/80 px-3 py-2 text-xs font-mono select-text"
          />
        </div>
      </section>
    </div>
  )
}
