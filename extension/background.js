const NATIVE_HOST = 'com.velodown.host'

const DEFAULT_SYNC_CONFIG = {
  enabled: true,
  takeoverMode: 'inherit', // 'inherit' | 'confirm' | 'silent'
  minSizeMB: 1,
  includeExts: '',
  excludeExts: 'html,htm,mhtml,crx,part,tmp',
  excludeDomains: '',
  sniffMedia: true,
  autoWake: true,
}

const DEFAULT_LOCAL_CONFIG = {
  port: 16888,
  token: '',
}

const LOCAL_ONLY_KEYS = new Set(['port', 'token'])
const TAB_MEDIA_PREFIX = 'tabMedia:'
const FALLBACK_BYPASS_KEY = 'fallbackBypassState'
const BYPASS_TTL_MS = 120000
const MAX_MEDIA_PER_TAB = 30

// Fallback in-memory storage if chrome.storage.session is unavailable
const memoryTabMedia = new Map()
// Per-tab promise queue to serialize session storage read-modify-write updates
const tabMediaQueues = new Map()
// Serialized queue for session-persisted fallbackBypass state across MV3 SW restarts (R14-21)
let bypassQueue = Promise.resolve()
// Short-lived request header cache: requestId -> { referer, origin, userAgent }
const reqHeadersCache = new Map()
// In-memory mirror of bypass tables (persisted in chrome.storage.session so MV3 SW sleep never loses them)
const fallbackBypassUrls = new Map()
const fallbackBypassIds = new Map()
// Unified cooldown timestamp preventing popup 2s polling from repeatedly spawning native-host (R13-20)
let lastNativeSyncAt = 0

function normalizeBypassUrl(raw) {
  const s = String(raw || '').trim()
  if (!s) return ''
  try {
    const u = new URL(s)
    u.hash = ''
    return u.href
  } catch {
    return s.split('#')[0]
  }
}

function stripUrlHash(raw) {
  const s = String(raw || '').trim()
  if (!s) return ''
  try {
    const u = new URL(s)
    return `${u.origin}${u.pathname}${u.search}`
  } catch {
    return s.split('#')[0]
  }
}

function enqueueBypassOp(fn) {
  const next = bypassQueue.then(fn, fn)
  bypassQueue = next.catch(() => {})
  return next
}

async function loadBypassStateLocked() {
  const now = Date.now()
  if (hasSessionStorage()) {
    try {
      const raw = await chrome.storage.session.get(FALLBACK_BYPASS_KEY)
      const st = raw && raw[FALLBACK_BYPASS_KEY]
      if (st && typeof st === 'object') {
        for (const [u, exp] of Object.entries(st.urls || {})) {
          if (typeof exp === 'number' && exp > now) {
            const cur = fallbackBypassUrls.get(u) || 0
            if (exp > cur) fallbackBypassUrls.set(u, exp)
          }
        }
        for (const [idStr, exp] of Object.entries(st.ids || {})) {
          const idNum = Number(idStr)
          if (Number.isInteger(idNum) && typeof exp === 'number' && exp > now) {
            const cur = fallbackBypassIds.get(idNum) || 0
            if (exp > cur) fallbackBypassIds.set(idNum, exp)
          }
        }
      }
    } catch {}
  }
  for (const [k, exp] of fallbackBypassUrls.entries()) {
    if (exp <= now) fallbackBypassUrls.delete(k)
  }
  for (const [k, exp] of fallbackBypassIds.entries()) {
    if (exp <= now) fallbackBypassIds.delete(k)
  }
}

async function persistBypassStateLocked() {
  if (!hasSessionStorage()) return
  try {
    if (fallbackBypassUrls.size === 0 && fallbackBypassIds.size === 0) {
      await chrome.storage.session.remove(FALLBACK_BYPASS_KEY)
      return
    }
    const urls = {}
    const ids = {}
    for (const [k, exp] of fallbackBypassUrls.entries()) urls[k] = exp
    for (const [k, exp] of fallbackBypassIds.entries()) ids[String(k)] = exp
    await chrome.storage.session.set({ [FALLBACK_BYPASS_KEY]: { urls, ids } })
  } catch {}
}

function markFallbackBypass(urlStr) {
  const key = normalizeBypassUrl(urlStr)
  if (!key) return Promise.resolve()
  return enqueueBypassOp(async () => {
    await loadBypassStateLocked()
    fallbackBypassUrls.set(key, Date.now() + BYPASS_TTL_MS)
    await persistBypassStateLocked()
  })
}

function clearFallbackBypass(urlStr) {
  const key = normalizeBypassUrl(urlStr)
  if (!key) return Promise.resolve()
  return enqueueBypassOp(async () => {
    await loadBypassStateLocked()
    fallbackBypassUrls.delete(key)
    await persistBypassStateLocked()
  })
}

function consumeFallbackBypass(urlStr) {
  const key = normalizeBypassUrl(urlStr)
  if (!key) return Promise.resolve(false)
  return enqueueBypassOp(async () => {
    await loadBypassStateLocked()
    const exp = fallbackBypassUrls.get(key)
    if (!exp) return false
    fallbackBypassUrls.delete(key)
    await persistBypassStateLocked()
    return exp > Date.now()
  })
}

function markFallbackBypassId(downloadId) {
  if (typeof downloadId !== 'number') return Promise.resolve()
  return enqueueBypassOp(async () => {
    await loadBypassStateLocked()
    fallbackBypassIds.set(downloadId, Date.now() + BYPASS_TTL_MS)
    await persistBypassStateLocked()
  })
}

function consumeFallbackBypassId(downloadId) {
  if (typeof downloadId !== 'number') return Promise.resolve(false)
  return enqueueBypassOp(async () => {
    await loadBypassStateLocked()
    const exp = fallbackBypassIds.get(downloadId)
    if (!exp) return false
    fallbackBypassIds.delete(downloadId)
    await persistBypassStateLocked()
    return exp > Date.now()
  })
}

function canSyncNativeInPopup(forceSync) {
  const nowMs = Date.now()
  if (!forceSync && nowMs - lastNativeSyncAt < 30000) {
    return false
  }
  lastNativeSyncAt = nowMs
  return true
}

async function fetchWithTimeout(urlStr, options = {}, timeoutMs = 6000) {
  const ctrl = new AbortController()
  const timer = setTimeout(() => ctrl.abort(), timeoutMs)
  try {
    return await fetch(urlStr, { ...options, signal: ctrl.signal })
  } catch (err) {
    if (err && err.name === 'AbortError') {
      const timeoutErr = new Error('连接 VeloDown 桌面端超时，请检查客户端是否繁忙或无响应')
      timeoutErr.isTimeout = true
      throw timeoutErr
    }
    throw err
  } finally {
    clearTimeout(timer)
  }
}

function hasSessionStorage() {
  return Boolean(chrome.storage && chrome.storage.session)
}

function enqueueTabMediaOp(tabId, fn) {
  const prev = tabMediaQueues.get(tabId) || Promise.resolve()
  const next = prev.then(fn, fn)
  tabMediaQueues.set(tabId, next)
  next.finally(() => {
    if (tabMediaQueues.get(tabId) === next) {
      tabMediaQueues.delete(tabId)
    }
  })
  return next
}

function normalizeTabRecord(val) {
  if (Array.isArray(val)) {
    return { baseUrl: '', items: val }
  }
  if (val && typeof val === 'object') {
    return {
      baseUrl: typeof val.baseUrl === 'string' ? val.baseUrl : '',
      items: Array.isArray(val.items) ? val.items : [],
    }
  }
  return { baseUrl: '', items: [] }
}

async function getTabMediaRecord(tabId) {
  if (tabId == null || tabId < 0) return { baseUrl: '', items: [] }
  const key = `${TAB_MEDIA_PREFIX}${tabId}`
  if (hasSessionStorage()) {
    try {
      const data = await chrome.storage.session.get(key)
      return normalizeTabRecord(data[key])
    } catch {}
  }
  return normalizeTabRecord(memoryTabMedia.get(tabId))
}

async function setTabMediaRecord(tabId, record) {
  if (tabId == null || tabId < 0) return
  const clean = normalizeTabRecord(record)
  const key = `${TAB_MEDIA_PREFIX}${tabId}`
  if (hasSessionStorage()) {
    try {
      if (!clean.baseUrl && clean.items.length === 0) {
        await chrome.storage.session.remove(key)
      } else {
        await chrome.storage.session.set({ [key]: clean })
      }
      return
    } catch {}
  }
  if (!clean.baseUrl && clean.items.length === 0) {
    memoryTabMedia.delete(tabId)
  } else {
    memoryTabMedia.set(tabId, clean)
  }
}

async function getTabMediaList(tabId) {
  const rec = await getTabMediaRecord(tabId)
  return rec.items
}

function updateTabBadgeCount(tabId, count) {
  if (tabId == null || tabId < 0) return
  chrome.action
    .setBadgeText({ tabId, text: count > 0 ? String(Math.min(count, 99)) : '' })
    .catch(() => {})
  if (count > 0) {
    chrome.action.setBadgeBackgroundColor({ tabId, color: '#0ea5e9' }).catch(() => {})
  }
}

function flashTabErrorBadge(tabId) {
  if (tabId == null || tabId < 0) return
  chrome.action.setBadgeBackgroundColor({ tabId, color: '#e11d48' }).catch(() => {})
  chrome.action.setBadgeText({ tabId, text: '!' }).catch(() => {})
  setTimeout(() => {
    void getTabMediaList(tabId).then((items) => updateTabBadgeCount(tabId, items.length))
  }, 4000)
}

function addTabMediaItem(tabId, item) {
  if (tabId == null || tabId < 0) return Promise.resolve()
  return enqueueTabMediaOp(tabId, async () => {
    const rec = await getTabMediaRecord(tabId)
    const list = rec.items
    const idx = list.findIndex((existing) => existing.url === item.url)
    if (idx >= 0) {
      // Upgrade previously unknown/partial size when a better Content-Range total arrives (R11-06).
      if (item.size > 0 && (!(list[idx].size > 0) || item.size > list[idx].size)) {
        const updated = list.slice()
        updated[idx] = { ...list[idx], size: item.size }
        await setTabMediaRecord(tabId, { baseUrl: rec.baseUrl, items: updated })
      }
      return
    }
    const next = [...list, item]
    while (next.length > MAX_MEDIA_PER_TAB) {
      // Prefer evicting non-HLS segments so fMP4 playback chunks never push out the master .m3u8 playlist (R14-13).
      const nonHlsIdx = next.findIndex((it) => it.kind !== 'HLS')
      if (nonHlsIdx >= 0) {
        next.splice(nonHlsIdx, 1)
      } else {
        next.shift()
      }
    }
    await setTabMediaRecord(tabId, { baseUrl: rec.baseUrl, items: next })
    updateTabBadgeCount(tabId, next.length)
  })
}

function clearTabMedia(tabId, nextBaseUrl = '') {
  if (tabId == null || tabId < 0) return Promise.resolve()
  return enqueueTabMediaOp(tabId, async () => {
    await setTabMediaRecord(tabId, { baseUrl: nextBaseUrl, items: [] })
    updateTabBadgeCount(tabId, 0)
  })
}

async function getConfig() {
  const [syncStored, legacySync, localStored] = await Promise.all([
    chrome.storage.sync.get(DEFAULT_SYNC_CONFIG),
    chrome.storage.sync.get(['port', 'token']),
    chrome.storage.local.get(DEFAULT_LOCAL_CONFIG),
  ])

  let port = localStored.port
  let token = localStored.token

  // One-time migration: move legacy local credentials out of chrome.storage.sync into local storage.
  const hasLegacySyncCreds = legacySync.token !== undefined || legacySync.port !== undefined
  if (hasLegacySyncCreds) {
    const migrateLocal = {}
    if (!token && typeof legacySync.token === 'string' && legacySync.token.trim()) {
      token = legacySync.token.trim()
      migrateLocal.token = token
    }
    if (
      (!port || port === DEFAULT_LOCAL_CONFIG.port) &&
      typeof legacySync.port === 'number' &&
      legacySync.port >= 1024 &&
      legacySync.port <= 65535
    ) {
      port = legacySync.port
      migrateLocal.port = port
    }
    if (Object.keys(migrateLocal).length > 0) {
      await chrome.storage.local.set(migrateLocal)
    }
    await chrome.storage.sync.remove(['token', 'port']).catch(() => {})
  }

  return {
    ...DEFAULT_SYNC_CONFIG,
    ...syncStored,
    port: Number(port) || DEFAULT_LOCAL_CONFIG.port,
    token: typeof token === 'string' ? token : '',
  }
}

async function saveConfig(partial) {
  const syncPart = {}
  const localPart = {}
  for (const [k, v] of Object.entries(partial || {})) {
    if (LOCAL_ONLY_KEYS.has(k)) {
      localPart[k] = v
    } else {
      syncPart[k] = v
    }
  }
  const ops = []
  if (Object.keys(syncPart).length > 0) {
    ops.push(chrome.storage.sync.set(syncPart))
  }
  if (Object.keys(localPart).length > 0) {
    ops.push(chrome.storage.local.set(localPart))
  }
  if (ops.length > 0) {
    await Promise.all(ops)
  }
  return getConfig()
}

function parseList(csv) {
  return String(csv || '')
    .split(/[\s,，;；、\n]+/)
    .map((s) => s.trim().toLowerCase().replace(/^\*\./, '').replace(/^\./, ''))
    .filter(Boolean)
}

function parseDomains(csv) {
  return String(csv || '')
    .split(/[\s,，;；、\n]+/)
    .map((raw) => {
      let s = raw.trim().toLowerCase()
      if (!s) return ''
      s = s.replace(/^\*\./, '').replace(/^\./, '')
      if (s.includes('://')) {
        try {
          s = new URL(s).hostname.toLowerCase()
        } catch {}
      } else {
        s = s.split(/[/?#]/)[0]
        if (!s.startsWith('[') && s.includes(':')) {
          s = s.split(':')[0]
        }
      }
      return s.replace(/^\*\./, '').replace(/^\.+|\.+$/g, '')
    })
    .filter(Boolean)
}

function extractSingleExt(name) {
  const s = String(name || '')
  const dotIdx = s.lastIndexOf('.')
  // Require a non-empty stem before the dot so bare dotfiles like ".zip" never match as extensions (R17-07).
  if (dotIdx <= 0 || dotIdx >= s.length - 1) return ''
  return s.slice(dotIdx + 1).toLowerCase()
}

function getUrlBasename(rawUrl) {
  try {
    const u = new URL(rawUrl)
    const rawSeg = u.pathname.split('/').pop() || ''
    if (!rawSeg) return ''
    try {
      return decodeURIComponent(rawSeg).toLowerCase()
    } catch {
      return rawSeg.toLowerCase()
    }
  } catch {
    return ''
  }
}

function getFileExtension(filename, rawUrl, { allowUrlFallback = true } = {}) {
  const fromName = (filename || '').split(/[\\/]/).pop() || ''
  const nameExt = extractSingleExt(fromName)
  if (nameExt) return nameExt
  if (fromName && !allowUrlFallback) return ''
  return extractSingleExt(getUrlBasename(rawUrl))
}

function getDownloadBasename(filename, rawUrl, { allowUrlFallback = true } = {}) {
  const fromName = (filename || '').split(/[\\/]/).pop() || ''
  if (fromName && extractSingleExt(fromName)) {
    return fromName.toLowerCase()
  }
  if (fromName && !allowUrlFallback) {
    return fromName.toLowerCase()
  }
  const urlBase = getUrlBasename(rawUrl)
  if (urlBase && extractSingleExt(urlBase)) {
    return urlBase
  }
  return fromName.toLowerCase()
}

// Supports both single-segment ("zip") and multi-dot ("tar.gz", "tar.xz") extension rules (R16-04 / R17-07).
function matchesExtList(filename, rawUrl, extList, opts = {}) {
  if (!extList || extList.length === 0) return false
  const ext = getFileExtension(filename, rawUrl, opts)
  if (ext && extList.includes(ext)) return true
  const base = getDownloadBasename(filename, rawUrl, opts)
  if (!base) return false
  return extList.some(
    (rule) => rule.includes('.') && base.length > rule.length + 1 && base.endsWith('.' + rule)
  )
}

function shouldInterceptDownload(item, cfg) {
  if (!cfg.enabled) return false
  const targetUrl = item.finalUrl || item.url || ''
  if (!targetUrl.startsWith('http://') && !targetUrl.startsWith('https://')) {
    return false
  }
  // Never intercept local VeloDown bridge itself (127.0.0.1 / localhost / ::1)
  try {
    const u = new URL(targetUrl)
    const hostLower = u.hostname.toLowerCase()
    const isLocalBridgeHost =
      hostLower === '127.0.0.1' ||
      hostLower === 'localhost' ||
      hostLower === '[::1]' ||
      hostLower === '::1'
    if (isLocalBridgeHost && Number(u.port) === Number(cfg.port)) {
      return false
    }
    const excludedDomains = parseDomains(cfg.excludeDomains)
    if (excludedDomains.length > 0) {
      const candidateUrls = [item.finalUrl, item.url, item.referrer].filter(Boolean)
      for (const raw of candidateUrls) {
        try {
          const h = new URL(raw).hostname.toLowerCase()
          if (h && excludedDomains.some((d) => h === d || h.endsWith('.' + d))) {
            return false
          }
        } catch {}
      }
    }
  } catch {
    return false
  }

  const excludeExts = parseList(cfg.excludeExts)
  // Do not fall back to URL page extensions (e.g. download.html) when Chrome already resolved an
  // explicit extensionless attachment filename, while still allowing URL fallback for includeExts (R17-07).
  if (matchesExtList(item.filename, targetUrl, excludeExts, { allowUrlFallback: false })) {
    return false
  }

  const includeExts = parseList(cfg.includeExts)
  if (includeExts.length > 0 && !matchesExtList(item.filename, targetUrl, includeExts, { allowUrlFallback: true })) {
    return false
  }

  const minBytes = Math.max(0, Number(cfg.minSizeMB) || 0) * 1024 * 1024
  if (minBytes > 0 && typeof item.fileSize === 'number' && item.fileSize > 0 && item.fileSize < minBytes) {
    return false
  }

  return true
}

function isHttpUrl(raw) {
  try {
    const u = new URL(String(raw || ''))
    return u.protocol === 'http:' || u.protocol === 'https:'
  } catch {
    return false
  }
}

// Enforce browser-aligned Referrer-Policy (strict-origin-when-cross-origin, never downgrade HTTPS -> HTTP
// and never leak non-HTTP internal page URLs such as chrome:// or file://) (R10-08).
function safeRefererForTarget(pageUrl, targetUrl) {
  if (!pageUrl || !targetUrl) return ''
  try {
    const src = new URL(pageUrl)
    const dst = new URL(targetUrl)
    if (src.protocol !== 'http:' && src.protocol !== 'https:') return ''
    if (dst.protocol !== 'http:' && dst.protocol !== 'https:') return ''
    if (src.protocol === 'https:' && dst.protocol === 'http:') return ''
    return src.origin === dst.origin ? src.href : `${src.origin}/`
  } catch {
    return ''
  }
}

async function resolveCookieStoreId({ incognito = false, tabId = -1 } = {}) {
  try {
    const stores = await chrome.cookies.getAllCookieStores()
    if (!Array.isArray(stores) || stores.length === 0) {
      return incognito ? null : undefined
    }
    if (typeof tabId === 'number' && tabId >= 0) {
      const matched = stores.find((s) => Array.isArray(s.tabIds) && s.tabIds.includes(tabId))
      if (matched) return matched.id
    }
    if (incognito) {
      const incStore = stores.find((s) => s.id && s.id !== '0')
      return incStore ? incStore.id : null
    }
    const normalStore = stores.find((s) => s.id === '0')
    return normalStore ? normalStore.id : undefined
  } catch {
    return incognito ? null : undefined
  }
}

async function getCookieHeader(targetUrl, opts = {}) {
  try {
    const storeId = await resolveCookieStoreId(opts)
    // Never fall back to the default non-incognito profile store for Incognito downloads (R10-08).
    if (opts.incognito && !storeId) return ''
    const query = storeId ? { url: targetUrl, storeId } : { url: targetUrl }
    const cookies = await chrome.cookies.getAll(query)
    if (!cookies || cookies.length === 0) return ''
    return cookies.map((c) => `${c.name}=${c.value}`).join('; ')
  } catch {
    return ''
  }
}

function sendNative(msg) {
  return new Promise((resolve) => {
    try {
      chrome.runtime.sendNativeMessage(NATIVE_HOST, msg, (resp) => {
        if (chrome.runtime.lastError) {
          resolve({ ok: false, error: chrome.runtime.lastError.message })
          return
        }
        resolve(resp || { ok: false })
      })
    } catch (err) {
      resolve({ ok: false, error: String(err) })
    }
  })
}

// Distinguishes "desktop offline" from HTTP 403 ("origin not allowed") when Origin is sent on GET (R17-05).
async function probeDesktop(port) {
  try {
    const ctrl = new AbortController()
    const timer = setTimeout(() => ctrl.abort(), 1200)
    const resp = await fetch(`http://127.0.0.1:${port}/api/ping`, { signal: ctrl.signal })
    clearTimeout(timer)
    if (resp.status === 403) {
      const data = await resp.json().catch(() => null)
      if (data && data.error === 'origin not allowed') {
        return { alive: true, originMismatch: true }
      }
      return { alive: false, originMismatch: false }
    }
    if (!resp.ok) return { alive: false, originMismatch: false }
    const data = await resp.json().catch(() => null)
    return {
      alive: Boolean(data && data.app === 'VeloDown' && data.running === true),
      originMismatch: false,
    }
  } catch {
    return { alive: false, originMismatch: false }
  }
}

async function pingDesktop(port) {
  const res = await probeDesktop(port)
  return res.alive && !res.originMismatch
}

// Unified Native Host config sync: updates both changed port AND rotated token in one pass (R8-05 / R9-05 / R10-08).
async function syncConfigFromNative(cfg, action = 'config') {
  const nativeResp = await sendNative({ action })
  if (!nativeResp || !nativeResp.ok) {
    return { synced: false, changed: false, running: false, cfg, raw: nativeResp || { ok: false } }
  }
  const updates = {}
  if (
    typeof nativeResp.port === 'number' &&
    nativeResp.port >= 1024 &&
    nativeResp.port <= 65535 &&
    nativeResp.port !== cfg.port
  ) {
    updates.port = nativeResp.port
  }
  if (
    typeof nativeResp.token === 'string' &&
    nativeResp.token.trim() &&
    nativeResp.token.trim() !== cfg.token
  ) {
    updates.token = nativeResp.token.trim()
  }
  const changed = Object.keys(updates).length > 0
  const nextCfg = changed ? await saveConfig(updates) : cfg
  return {
    synced: true,
    changed,
    running: Boolean(nativeResp.running),
    cfg: nextCfg,
    raw: nativeResp,
  }
}

async function ensureDesktopReady(cfg) {
  let activeCfg = { ...cfg }
  const probe = await probeDesktop(activeCfg.port)
  if (probe.originMismatch) {
    return { ready: false, originMismatch: true, cfg: activeCfg }
  }
  const alive = probe.alive
  if (alive && activeCfg.token) {
    return { ready: true, originMismatch: false, cfg: activeCfg }
  }

  // Always attempt passive 'config' sync when desktop may have moved ports or token is missing,
  // even if autoWake is disabled; only use 'wake' when desktop is offline and autoWake is on (R10-08).
  const action = !alive && activeCfg.autoWake ? 'wake' : 'config'
  const synced = await syncConfigFromNative(activeCfg, action)
  if (synced.synced) {
    activeCfg = synced.cfg
    if (synced.running || (await pingDesktop(activeCfg.port))) {
      return { ready: true, originMismatch: false, cfg: activeCfg }
    }
  }

  return { ready: alive, originMismatch: false, cfg: activeCfg }
}

async function sendToVeloDown(payload, modeOverride) {
  const cfg = await getConfig()
  let { ready, originMismatch, cfg: activeCfg } = await ensureDesktopReady(cfg)
  if (originMismatch) {
    return { ok: false, error: '连接被拒绝（403）：当前扩展 ID 与客户端已绑定扩展 ID 不一致' }
  }
  if (!ready) {
    return { ok: false, error: 'VeloDown 客户端未运行' }
  }
  if (!activeCfg.token) {
    return { ok: false, error: '未配置配对 Token，请打开扩展设置填入 VeloDown 的 API Token' }
  }

  const mode = modeOverride || (activeCfg.takeoverMode !== 'inherit' ? activeCfg.takeoverMode : '')
  const body = { ...payload }
  if (mode) body.mode = mode

  const postTakeover = async (port, token) => {
    const resp = await fetchWithTimeout(
      `http://127.0.0.1:${port}/api/takeover`,
      {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'X-VeloDown-Token': token,
        },
        body: JSON.stringify(body),
      },
      8000
    )
    const data = await resp.json().catch(() => ({}))
    return { resp, data }
  }

  try {
    let resp
    let data
    try {
      ;({ resp, data } = await postTakeover(activeCfg.port, activeCfg.token))
    } catch (netErr) {
      // Never replay non-idempotent POST on timeout (server may have already accepted it)
      // or if Native Host did not report a different listening port (R13-20).
      if (netErr && netErr.isTimeout) {
        throw netErr
      }
      const prevPort = activeCfg.port
      const synced = await syncConfigFromNative(activeCfg, 'config')
      if (
        !synced.synced ||
        synced.cfg.port === prevPort ||
        (!synced.running && !(await pingDesktop(synced.cfg.port)))
      ) {
        throw netErr
      }
      activeCfg = synced.cfg
      ;({ resp, data } = await postTakeover(activeCfg.port, activeCfg.token))
    }

    // Auto-recover when the desktop regenerated its API Token (AUD-12 / R9-05)
    if (resp.status === 401) {
      const synced = await syncConfigFromNative(activeCfg, 'config')
      if (synced.changed) {
        activeCfg = synced.cfg
        ;({ resp, data } = await postTakeover(activeCfg.port, activeCfg.token))
      }
    }

    if (!resp.ok || !data.accepted) {
      return { ok: false, error: data.error || `HTTP ${resp.status}` }
    }
    return { ok: true, data }
  } catch (err) {
    return { ok: false, error: String(err) }
  }
}

// ============================================================================
// 1. Browser Download Takeover (onDeterminingFilename)
// ============================================================================
chrome.downloads.onDeterminingFilename.addListener((item, suggest) => {
  ;(async () => {
    try {
      const cfg = await getConfig()
      if (!shouldInterceptDownload(item, cfg)) {
        suggest()
        return
      }

      const targetUrl = item.finalUrl || item.url
      // Consume all session-persisted bypass markers without short-circuiting so fallbackBypass never leaks (R14-21).
      const [bypassById, bypassByTarget, bypassByOrig] = await Promise.all([
        consumeFallbackBypassId(item.id),
        consumeFallbackBypass(targetUrl),
        consumeFallbackBypass(item.url || ''),
      ])
      if (bypassById || bypassByTarget || bypassByOrig) {
        suggest()
        return
      }
      const cookie = await getCookieHeader(targetUrl, { incognito: Boolean(item.incognito) })
      const headers = {
        'User-Agent': navigator.userAgent,
      }
      if (cookie) headers['Cookie'] = cookie
      const safeRef = safeRefererForTarget(item.referrer, targetUrl)
      if (safeRef) headers['Referer'] = safeRef

      const basename = (item.filename || '').split(/[\\/]/).pop() || ''
      const result = await sendToVeloDown({
        url: targetUrl,
        filename: basename,
        mimeType: item.mime || '',
        totalSize: item.fileSize > 0 ? item.fileSize : -1,
        referer: safeRef,
        headers,
        source: 'browser',
      })

      if (result.ok) {
        try {
          await chrome.downloads.cancel(item.id)
          await chrome.downloads.erase({ id: item.id })
        } catch {}
      }
      suggest()
    } catch {
      // Never swallow a download on unexpected error — fall back to browser
      suggest()
    }
  })()
  return true
})

// ============================================================================
// 2. Web Media Sniffer (m3u8, mp4, webm, flv, mp3, m4a)
// ============================================================================
const NON_MEDIA_CONTENT_TYPES = new Set([
  'text/html',
  'application/xhtml+xml',
  'application/json',
  'text/json',
  'text/javascript',
  'application/javascript',
  'application/x-javascript',
  'text/css',
  'text/xml',
  'application/xml',
])

function detectMediaKind(urlStr, contentType, requestType) {
  let pathname = (urlStr || '').toLowerCase()
  try {
    pathname = new URL(urlStr).pathname.toLowerCase()
  } catch {
    pathname = pathname.split(/[?#]/)[0]
  }
  const ct = (contentType || '').toLowerCase().split(';')[0].trim()

  if (
    ct === 'application/vnd.apple.mpegurl' ||
    ct === 'application/x-mpegurl' ||
    ct === 'application/mpegurl' ||
    ct === 'audio/mpegurl' ||
    ct === 'audio/x-mpegurl'
  ) {
    return { kind: 'HLS', ext: '.m3u8' }
  }
  if (ct === 'video/mp4') return { kind: 'MP4', ext: '.mp4' }
  if (ct === 'video/webm') return { kind: 'WEBM', ext: '.webm' }
  if (ct === 'video/x-flv') return { kind: 'FLV', ext: '.flv' }
  if (ct === 'audio/mpeg') return { kind: 'MP3', ext: '.mp3' }
  if (ct === 'audio/mp4') return { kind: 'M4A', ext: '.m4a' }

  // Never fall back to URL extension matching when Content-Type explicitly identifies an HTML web page,
  // JSON/JS/CSS/XML asset, or image/font (e.g. github.com/.../blob/main/demo.mp4 returning text/html) (R14-13).
  if (
    NON_MEDIA_CONTENT_TYPES.has(ct) ||
    ct.startsWith('image/') ||
    ct.startsWith('font/') ||
    ((requestType === 'main_frame' || requestType === 'sub_frame') &&
      (!ct || ct.startsWith('text/')) &&
      !pathname.endsWith('.m3u8'))
  ) {
    return null
  }

  if (pathname.endsWith('.m3u8')) return { kind: 'HLS', ext: '.m3u8' }
  if (pathname.endsWith('.mp4')) return { kind: 'MP4', ext: '.mp4' }
  if (pathname.endsWith('.webm')) return { kind: 'WEBM', ext: '.webm' }
  if (pathname.endsWith('.flv')) return { kind: 'FLV', ext: '.flv' }
  if (pathname.endsWith('.mp3')) return { kind: 'MP3', ext: '.mp3' }
  if (pathname.endsWith('.m4a')) return { kind: 'M4A', ext: '.m4a' }
  return null
}

const onBeforeSendHeadersListener = (details) => {
  if (details.tabId < 0) return
  const hdrs = {}
  for (const h of details.requestHeaders || []) {
    const name = h.name.toLowerCase()
    if (name === 'referer' || name === 'origin' || name === 'user-agent') {
      hdrs[h.name] = h.value || ''
    }
  }
  reqHeadersCache.set(details.requestId, hdrs)
  if (reqHeadersCache.size > 400) {
    const firstKey = reqHeadersCache.keys().next().value
    reqHeadersCache.delete(firstKey)
  }
}

// Request 'extraHeaders' so Chromium exposes Referer & Origin headers for media sniffing (AUD-12)
try {
  chrome.webRequest.onBeforeSendHeaders.addListener(
    onBeforeSendHeadersListener,
    { urls: ['<all_urls>'] },
    ['requestHeaders', 'extraHeaders']
  )
} catch {
  chrome.webRequest.onBeforeSendHeaders.addListener(
    onBeforeSendHeadersListener,
    { urls: ['<all_urls>'] },
    ['requestHeaders']
  )
}

chrome.webRequest.onCompleted.addListener(
  (details) => {
    reqHeadersCache.delete(details.requestId)
  },
  { urls: ['<all_urls>'] }
)

chrome.webRequest.onErrorOccurred.addListener(
  (details) => {
    reqHeadersCache.delete(details.requestId)
  },
  { urls: ['<all_urls>'] }
)

chrome.webRequest.onHeadersReceived.addListener(
  (details) => {
    // Only record 2xx media responses (exclude 3xx redirects to avoid duplicate/broken entries — R11-06).
    if (details.tabId < 0 || details.statusCode < 200 || details.statusCode >= 300) return
    const capturedReqHeaders = reqHeadersCache.get(details.requestId) || {}
    reqHeadersCache.delete(details.requestId)

    let contentType = ''
    let contentLength = -1
    let contentRangeTotal = -1
    for (const h of details.responseHeaders || []) {
      const name = h.name.toLowerCase()
      if (name === 'content-type') contentType = h.value || ''
      if (name === 'content-length') contentLength = parseInt(h.value || '-1', 10)
      if (name === 'content-range') {
        const m = String(h.value || '').match(/\/\s*(\d+)\s*$/)
        if (m) contentRangeTotal = parseInt(m[1], 10)
      }
    }

    const media = detectMediaKind(details.url, contentType, details.type)
    if (!media) return

    // For HTML5 <video> 206 Partial Content requests, prefer Content-Range total size over chunk length (R11-06).
    const effectiveSize =
      Number.isFinite(contentRangeTotal) && contentRangeTotal > 0
        ? contentRangeTotal
        : Number.isFinite(contentLength) && contentLength > 0
        ? contentLength
        : -1

    // Filter out tiny non-HLS media beacons (< 100 KB) based on full resource size
    if (media.kind !== 'HLS' && effectiveSize > 0 && effectiveSize < 100 * 1024) {
      return
    }

    getConfig().then((cfg) => {
      if (!cfg.sniffMedia) return
      let label = ''
      try {
        const u = new URL(details.url)
        label = decodeURIComponent(u.pathname.split('/').pop() || '') || u.hostname
      } catch {
        label = details.url.slice(0, 60)
      }
      void addTabMediaItem(details.tabId, {
        url: details.url,
        kind: media.kind,
        ext: media.ext,
        contentType,
        size: effectiveSize,
        label,
        headers: capturedReqHeaders,
        detectedAt: Date.now(),
      })
    })
  },
  { urls: ['<all_urls>'] },
  ['responseHeaders']
)

chrome.tabs.onRemoved.addListener((tabId) => {
  void clearTabMedia(tabId, '')
})

chrome.tabs.onUpdated.addListener((tabId, changeInfo, tab) => {
  // Persist non-hash baseUrl inside chrome.storage.session so MV3 SW idle restarts preserve
  // SPA #hash vs real navigation detection (R13-19, R14-21).
  if (changeInfo.status === 'loading') {
    const loadingUrl = changeInfo.url || tab?.url || ''
    void clearTabMedia(tabId, loadingUrl ? stripUrlHash(loadingUrl) : '')
    return
  }
  if (changeInfo.url) {
    const nextBase = stripUrlHash(changeInfo.url)
    void enqueueTabMediaOp(tabId, async () => {
      const rec = await getTabMediaRecord(tabId)
      const prevBase = rec.baseUrl
      const shouldClear = prevBase ? prevBase !== nextBase : !changeInfo.url.includes('#')
      if (shouldClear) {
        await setTabMediaRecord(tabId, { baseUrl: nextBase, items: [] })
        updateTabBadgeCount(tabId, 0)
      } else if (rec.baseUrl !== nextBase) {
        await setTabMediaRecord(tabId, { baseUrl: nextBase, items: rec.items })
      }
    })
  }
})

// ============================================================================
// 3. Context Menus
// ============================================================================
chrome.runtime.onInstalled.addListener(() => {
  chrome.contextMenus.removeAll(() => {
    chrome.contextMenus.create({
      id: 'velodown-download',
      title: '使用 VeloDown 下载',
      contexts: ['link', 'video', 'audio', 'image'],
    })
    chrome.contextMenus.create({
      id: 'velodown-download-silent',
      title: '使用 VeloDown 静默极速下载',
      contexts: ['link', 'video', 'audio', 'image'],
    })
  })
})

chrome.contextMenus.onClicked.addListener(async (info, tab) => {
  const targetUrl = String(info.linkUrl || info.srcUrl || '').trim()
  if (!targetUrl) return
  const isHttp = isHttpUrl(targetUrl)
  const isMagnet = targetUrl.toLowerCase().startsWith('magnet:')
  if (!isHttp && !isMagnet) return
  const cookie = isHttp
    ? await getCookieHeader(targetUrl, {
        incognito: Boolean(tab?.incognito),
        tabId: tab?.id ?? -1,
      })
    : ''
  const headers = { 'User-Agent': navigator.userAgent }
  if (cookie) headers['Cookie'] = cookie
  const safeRef = isHttp ? safeRefererForTarget(tab?.url, targetUrl) : ''
  if (safeRef) headers['Referer'] = safeRef

  const mode = info.menuItemId === 'velodown-download-silent' ? 'silent' : 'confirm'
  const res = await sendToVeloDown(
    {
      url: targetUrl,
      referer: safeRef,
      headers,
      source: 'browser',
    },
    mode
  )
  if (!res.ok) {
    if (isHttp && !tab?.incognito) {
      // Mark URL/downloadId in session storage to bypass onDeterminingFilename across SW restarts.
      // Skip chrome.downloads.download fallback for Incognito tabs to avoid leaking URLs to normal history (R13-19, R14-21).
      await markFallbackBypass(targetUrl)
      chrome.downloads
        .download({ url: targetUrl })
        .then((dlId) => {
          if (typeof dlId === 'number') {
            void markFallbackBypassId(dlId)
          }
        })
        .catch(() => {
          void clearFallbackBypass(targetUrl)
        })
    } else {
      // Flash red '!' badge on Incognito or magnet context-menu failures so the user gets immediate feedback
      // without writing Incognito URLs to normal download history (R14-21).
      flashTabErrorBadge(tab?.id)
    }
  }
})

async function resolveTargetTab(explicitTabId) {
  if (typeof explicitTabId === 'number' && explicitTabId >= 0) {
    const tab = await chrome.tabs.get(explicitTabId).catch(() => null)
    if (tab) return tab
  }
  const [tab] = await chrome.tabs.query({ active: true, lastFocusedWindow: true })
  return tab || null
}

// ============================================================================
// 4. Popup & Options Message Router
// ============================================================================
chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
  ;(async () => {
    try {
      if (msg.type === 'GET_POPUP_STATE') {
        let cfg = await getConfig()
        const activeTab = await resolveTargetTab(msg.tabId)
        const rawMedia = activeTab?.id != null ? await getTabMediaList(activeTab.id) : []
        const mediaList = [...rawMedia].reverse()
        if (activeTab?.id != null) {
          updateTabBadgeCount(activeTab.id, mediaList.length)
        }

        let connected = false
        let authError = false
        let originMismatch = false
        let pinnedExtensionId = ''
        let statusData = null

        const firstProbe = await probeDesktop(cfg.port)
        let alive = firstProbe.alive
        if (firstProbe.originMismatch) {
          originMismatch = true
        }
        if (!alive && canSyncNativeInPopup(Boolean(msg.syncNative))) {
          // Sync updated port & rotated token from bridge.json via Native Host without spawning on every 2s poll.
          const synced = await syncConfigFromNative(cfg, 'config')
          if (synced.synced) {
            const portChanged = synced.cfg.port !== cfg.port
            cfg = synced.cfg
            if (synced.running) {
              alive = true
            } else if (portChanged) {
              const reProbe = await probeDesktop(cfg.port)
              alive = reProbe.alive
              if (reProbe.originMismatch) {
                originMismatch = true
              }
            }
          }
        }
        if (alive && !originMismatch) {
          if (!cfg.token && canSyncNativeInPopup(Boolean(msg.syncNative))) {
            const synced = await syncConfigFromNative(cfg, 'config')
            if (synced.changed) {
              cfg = synced.cfg
            }
          }
          const fetchStatus = async (port, token) =>
            fetchWithTimeout(
              `http://127.0.0.1:${port}/api/status`,
              { headers: { 'X-VeloDown-Token': token } },
              4000
            )

          if (cfg.token) {
            try {
              let resp = await fetchStatus(cfg.port, cfg.token)
              if (resp.status === 401 && canSyncNativeInPopup(Boolean(msg.syncNative))) {
                const synced = await syncConfigFromNative(cfg, 'config')
                if (synced.changed) {
                  cfg = synced.cfg
                  resp = await fetchStatus(cfg.port, cfg.token)
                }
              }
              if (resp.ok) {
                statusData = await resp.json()
                const pinnedId = String(statusData?.allowedExtensionId || '').trim().toLowerCase()
                const selfId = String(chrome.runtime.id || '').trim().toLowerCase()
                if (pinnedId && selfId && pinnedId !== selfId) {
                  originMismatch = true
                  pinnedExtensionId = pinnedId
                } else {
                  connected = true
                }
              } else if (resp.status === 401) {
                authError = true
              } else if (resp.status === 403) {
                originMismatch = true
              }
            } catch {}
          } else {
            authError = true
          }
        }

        sendResponse({
          ok: true,
          cfg,
          alive,
          connected,
          authError,
          originMismatch,
          pinnedExtensionId,
          statusData,
          mediaList,
          tabTitle: activeTab?.title || '',
          tabUrl: activeTab?.url || '',
        })
        return
      }

      if (msg.type === 'DOWNLOAD_MEDIA') {
        const item = msg.item
        const activeTab = await resolveTargetTab(msg.tabId)
        const isIncognito =
          activeTab != null ? Boolean(activeTab.incognito) : Boolean(msg.incognito)
        const targetTabId =
          activeTab?.id != null
            ? activeTab.id
            : typeof msg.tabId === 'number'
            ? msg.tabId
            : -1
        const cookie = await getCookieHeader(item.url, {
          incognito: isIncognito,
          tabId: targetTabId,
        })
        const headers = {}
        for (const [k, v] of Object.entries(item.headers || {})) {
          if (k && v) headers[k] = v
        }
        const hasUA = Object.keys(headers).some((k) => k.toLowerCase() === 'user-agent')
        if (!hasUA) headers['User-Agent'] = navigator.userAgent
        if (cookie) headers['Cookie'] = cookie
        // Case-insensitive Referer lookup to avoid duplicating HTTP/2 lowercase 'referer'
        const existingRefKey = Object.keys(headers).find((k) => k.toLowerCase() === 'referer')
        let refererVal = existingRefKey ? headers[existingRefKey] : ''
        if (!refererVal && msg.tabUrl) {
          const safeRef = safeRefererForTarget(msg.tabUrl, item.url)
          if (safeRef) {
            headers['Referer'] = safeRef
            refererVal = safeRef
          }
        }
        const safeTitle = (msg.tabTitle || '').replace(/[<>:"/\\|?*]/g, '_').trim().slice(0, 60)
        const targetExt = item.kind === 'HLS' ? '.mp4' : item.ext
        const filename = safeTitle
          ? safeTitle.toLowerCase().endsWith(targetExt.toLowerCase())
            ? safeTitle
            : `${safeTitle}${targetExt}`
          : ''

        const res = await sendToVeloDown({
          url: item.url,
          filename,
          type: item.kind === 'HLS' ? 'hls' : 'http',
          mimeType: item.contentType || '',
          totalSize: typeof item.size === 'number' && item.size > 0 ? item.size : -1,
          referer: refererVal,
          headers,
          source: 'media-sniff',
        })
        sendResponse(res)
        return
      }

      if (msg.type === 'TASK_ACTION') {
        const allowedActions = new Set(['pause', 'resume', 'retry'])
        if (!msg.id || !allowedActions.has(msg.action)) {
          sendResponse({ ok: false, error: 'invalid task action' })
          return
        }
        const initCfg = await getConfig()
        // Verify the listening port actually belongs to VeloDown via /api/ping / Native Host BEFORE sending X-VeloDown-Token (R14-21).
        let { ready, originMismatch, cfg } = await ensureDesktopReady(initCfg)
        if (originMismatch) {
          sendResponse({ ok: false, error: '当前扩展 ID 与客户端已绑定扩展 ID 不一致（403）' })
          return
        }
        if (!ready) {
          sendResponse({ ok: false, error: 'VeloDown 客户端未运行' })
          return
        }
        if (!cfg.token) {
          sendResponse({ ok: false, error: '未配置配对 Token' })
          return
        }
        const postAction = (port, token) =>
          fetchWithTimeout(
            `http://127.0.0.1:${port}/api/tasks/${encodeURIComponent(String(msg.id))}/${msg.action}`,
            {
              method: 'POST',
              headers: { 'X-VeloDown-Token': token },
            },
            5000
          )
        let resp
        try {
          resp = await postAction(cfg.port, cfg.token)
        } catch (netErr) {
          if (netErr && netErr.isTimeout) {
            throw netErr
          }
          const prevPort = cfg.port
          const synced = await syncConfigFromNative(cfg, 'config')
          if (!synced.synced || synced.cfg.port === prevPort || !(await pingDesktop(synced.cfg.port))) {
            throw netErr
          }
          cfg = synced.cfg
          resp = await postAction(cfg.port, cfg.token)
        }
        if (resp.status === 401) {
          const synced = await syncConfigFromNative(cfg, 'config')
          if (synced.changed) {
            cfg = synced.cfg
            resp = await postAction(cfg.port, cfg.token)
          }
        }
        const errBody = resp.ok ? null : await resp.json().catch(() => ({}))
        sendResponse({ ok: resp.ok, error: errBody?.error || (resp.ok ? '' : `HTTP ${resp.status}`) })
        return
      }

      if (msg.type === 'WAKE_AND_PAIR') {
        const cfg = await getConfig()
        const synced = await syncConfigFromNative(cfg, 'wake')
        const raw = synced.raw || { ok: false }
        // Require a real token directly from Native Host instead of falling back to stale local cfg.token (R13-19).
        const nativeToken = typeof raw.token === 'string' ? raw.token.trim() : ''
        if (!raw.ok || !nativeToken) {
          sendResponse({
            ...raw,
            ok: false,
            error:
              raw.error ||
              '已联系 Native Host，但未读取到有效配对 Token，请确认 VeloDown 客户端已完成初始化',
          })
          return
        }
        sendResponse({ ...raw, port: synced.cfg.port, token: nativeToken })
        return
      }

      if (msg.type === 'TEST_CONNECTION') {
        const { port, token } = msg
        const probe = await probeDesktop(port)
        if (probe.originMismatch) {
          sendResponse({ ok: false, error: '连接被拒绝（403）：当前扩展 ID 与客户端已绑定扩展 ID 不一致' })
          return
        }
        if (!probe.alive) {
          sendResponse({ ok: false, error: `无法连接到 VeloDown (127.0.0.1:${port})，请确认客户端正在运行且端口未被其他程序占用` })
          return
        }
        const resp = await fetchWithTimeout(
          `http://127.0.0.1:${port}/api/status`,
          { headers: { 'X-VeloDown-Token': token || '' } },
          4000
        )
        if (resp.status === 401) {
          sendResponse({ ok: false, error: '连接成功，但 API Token 不匹配（401）' })
          return
        }
        if (resp.status === 403) {
          sendResponse({ ok: false, error: '连接被拒绝（403）：当前扩展 ID 与客户端已绑定扩展 ID 不一致' })
          return
        }
        if (!resp.ok) {
          sendResponse({ ok: false, error: `服务端返回错误 HTTP ${resp.status}` })
          return
        }
        const statusBody = await resp.json().catch(() => ({}))
        const pinnedId = String(statusBody?.allowedExtensionId || '').trim().toLowerCase()
        const selfId = String(chrome.runtime.id || '').trim().toLowerCase()
        if (pinnedId && selfId && pinnedId !== selfId) {
          sendResponse({
            ok: false,
            error: `Token 有效，但客户端已绑定其他扩展 ID（${pinnedId}）。请复制下方当前扩展 ID（${selfId}）前往客户端偏好设置重新绑定或解除绑定`,
          })
          return
        }
        sendResponse({ ok: true })
        return
      }

      sendResponse({ ok: false, error: 'unknown message' })
    } catch (err) {
      sendResponse({ ok: false, error: String(err) })
    }
  })()
  return true
})
