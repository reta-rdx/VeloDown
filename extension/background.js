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
const MAX_MEDIA_PER_TAB = 30

// Fallback in-memory storage if chrome.storage.session is unavailable
const memoryTabMedia = new Map()
// Per-tab promise queue to serialize session storage read-modify-write updates
const tabMediaQueues = new Map()
// Short-lived request header cache: requestId -> { referer, origin, userAgent }
const reqHeadersCache = new Map()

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

async function getTabMediaList(tabId) {
  if (tabId == null || tabId < 0) return []
  const key = `${TAB_MEDIA_PREFIX}${tabId}`
  if (hasSessionStorage()) {
    try {
      const data = await chrome.storage.session.get(key)
      return Array.isArray(data[key]) ? data[key] : []
    } catch {}
  }
  return memoryTabMedia.get(tabId) || []
}

async function setTabMediaList(tabId, items) {
  if (tabId == null || tabId < 0) return
  const key = `${TAB_MEDIA_PREFIX}${tabId}`
  if (hasSessionStorage()) {
    try {
      if (items.length === 0) {
        await chrome.storage.session.remove(key)
      } else {
        await chrome.storage.session.set({ [key]: items })
      }
      return
    } catch {}
  }
  if (items.length === 0) {
    memoryTabMedia.delete(tabId)
  } else {
    memoryTabMedia.set(tabId, items)
  }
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

function addTabMediaItem(tabId, item) {
  if (tabId == null || tabId < 0) return Promise.resolve()
  return enqueueTabMediaOp(tabId, async () => {
    const list = await getTabMediaList(tabId)
    if (list.some((existing) => existing.url === item.url)) {
      return
    }
    const next = [...list, item]
    while (next.length > MAX_MEDIA_PER_TAB) {
      next.shift()
    }
    await setTabMediaList(tabId, next)
    updateTabBadgeCount(tabId, next.length)
  })
}

function clearTabMedia(tabId) {
  if (tabId == null || tabId < 0) return Promise.resolve()
  return enqueueTabMediaOp(tabId, async () => {
    await setTabMediaList(tabId, [])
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
    .split(/[\s,;\n]+/)
    .map((s) => s.trim().toLowerCase().replace(/^\./, ''))
    .filter(Boolean)
}

function getFileExtension(filename, rawUrl) {
  const fromName = (filename || '').split(/[\\/]/).pop() || ''
  if (fromName.includes('.')) {
    return fromName.split('.').pop().toLowerCase()
  }
  try {
    const u = new URL(rawUrl)
    const seg = u.pathname.split('/').pop() || ''
    if (seg.includes('.')) {
      return seg.split('.').pop().toLowerCase()
    }
  } catch {}
  return ''
}

function shouldInterceptDownload(item, cfg) {
  if (!cfg.enabled) return false
  const targetUrl = item.finalUrl || item.url || ''
  if (!targetUrl.startsWith('http://') && !targetUrl.startsWith('https://')) {
    return false
  }
  // Never intercept local VeloDown bridge itself
  try {
    const u = new URL(targetUrl)
    if (u.hostname === '127.0.0.1' && Number(u.port) === Number(cfg.port)) {
      return false
    }
    const excludedDomains = parseList(cfg.excludeDomains)
    if (excludedDomains.some((d) => u.hostname === d || u.hostname.endsWith('.' + d))) {
      return false
    }
  } catch {
    return false
  }

  const ext = getFileExtension(item.filename, targetUrl)
  const excludeExts = parseList(cfg.excludeExts)
  if (ext && excludeExts.includes(ext)) {
    return false
  }

  const includeExts = parseList(cfg.includeExts)
  if (includeExts.length > 0 && (!ext || !includeExts.includes(ext))) {
    return false
  }

  const minBytes = Math.max(0, Number(cfg.minSizeMB) || 0) * 1024 * 1024
  if (minBytes > 0 && typeof item.fileSize === 'number' && item.fileSize > 0 && item.fileSize < minBytes) {
    return false
  }

  return true
}

async function getCookieHeader(targetUrl) {
  try {
    const cookies = await chrome.cookies.getAll({ url: targetUrl })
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

async function pingDesktop(port) {
  try {
    const ctrl = new AbortController()
    const timer = setTimeout(() => ctrl.abort(), 1200)
    const resp = await fetch(`http://127.0.0.1:${port}/api/ping`, { signal: ctrl.signal })
    clearTimeout(timer)
    if (!resp.ok) return false
    const data = await resp.json().catch(() => null)
    return Boolean(data && data.app === 'VeloDown' && data.running === true)
  } catch {
    return false
  }
}

async function ensureDesktopReady(cfg) {
  let activeCfg = { ...cfg }
  const alive = await pingDesktop(activeCfg.port)
  if (alive && activeCfg.token) {
    return { ready: true, cfg: activeCfg }
  }

  if (activeCfg.autoWake || !activeCfg.token) {
    const nativeResp = await sendNative({ action: alive ? 'config' : 'wake' })
    if (nativeResp && nativeResp.ok) {
      const updates = {}
      if (nativeResp.port && nativeResp.port !== activeCfg.port) {
        updates.port = nativeResp.port
        activeCfg.port = nativeResp.port
      }
      if (nativeResp.token && !activeCfg.token) {
        updates.token = nativeResp.token
        activeCfg.token = nativeResp.token
      }
      if (Object.keys(updates).length > 0) {
        await saveConfig(updates)
      }
      if (nativeResp.running || (await pingDesktop(activeCfg.port))) {
        return { ready: true, cfg: activeCfg }
      }
    }
  }

  return { ready: alive, cfg: activeCfg }
}

async function sendToVeloDown(payload, modeOverride) {
  const cfg = await getConfig()
  const { ready, cfg: activeCfg } = await ensureDesktopReady(cfg)
  if (!ready) {
    return { ok: false, error: 'VeloDown 客户端未运行' }
  }
  if (!activeCfg.token) {
    return { ok: false, error: '未配置配对 Token，请打开扩展设置填入 VeloDown 的 API Token' }
  }

  const mode = modeOverride || (activeCfg.takeoverMode !== 'inherit' ? activeCfg.takeoverMode : '')
  const body = { ...payload }
  if (mode) body.mode = mode

  try {
    const resp = await fetch(`http://127.0.0.1:${activeCfg.port}/api/takeover`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        'X-VeloDown-Token': activeCfg.token,
      },
      body: JSON.stringify(body),
    })
    const data = await resp.json().catch(() => ({}))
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
      const cookie = await getCookieHeader(targetUrl)
      const headers = {
        'User-Agent': navigator.userAgent,
      }
      if (cookie) headers['Cookie'] = cookie
      if (item.referrer) headers['Referer'] = item.referrer

      const basename = (item.filename || '').split(/[\\/]/).pop() || ''
      const result = await sendToVeloDown({
        url: targetUrl,
        filename: basename,
        mimeType: item.mime || '',
        totalSize: item.fileSize > 0 ? item.fileSize : -1,
        referer: item.referrer || '',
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
function detectMediaKind(urlStr, contentType) {
  const lowerUrl = (urlStr || '').toLowerCase()
  const ct = (contentType || '').toLowerCase().split(';')[0].trim()

  if (
    ct === 'application/vnd.apple.mpegurl' ||
    ct === 'application/x-mpegurl' ||
    lowerUrl.includes('.m3u8?') ||
    lowerUrl.endsWith('.m3u8')
  ) {
    return { kind: 'HLS', ext: '.m3u8' }
  }
  if (ct === 'video/mp4' || lowerUrl.includes('.mp4?') || lowerUrl.endsWith('.mp4')) {
    return { kind: 'MP4', ext: '.mp4' }
  }
  if (ct === 'video/webm' || lowerUrl.includes('.webm?') || lowerUrl.endsWith('.webm')) {
    return { kind: 'WEBM', ext: '.webm' }
  }
  if (ct === 'video/x-flv' || lowerUrl.includes('.flv?') || lowerUrl.endsWith('.flv')) {
    return { kind: 'FLV', ext: '.flv' }
  }
  if (ct === 'audio/mpeg' || lowerUrl.includes('.mp3?') || lowerUrl.endsWith('.mp3')) {
    return { kind: 'MP3', ext: '.mp3' }
  }
  if (ct === 'audio/mp4' || lowerUrl.includes('.m4a?') || lowerUrl.endsWith('.m4a')) {
    return { kind: 'M4A', ext: '.m4a' }
  }
  return null
}

chrome.webRequest.onBeforeSendHeaders.addListener(
  (details) => {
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
  },
  { urls: ['<all_urls>'] },
  ['requestHeaders']
)

chrome.webRequest.onHeadersReceived.addListener(
  (details) => {
    if (details.tabId < 0 || details.statusCode < 200 || details.statusCode >= 400) return
    const capturedReqHeaders = reqHeadersCache.get(details.requestId) || {}
    reqHeadersCache.delete(details.requestId)

    let contentType = ''
    let contentLength = -1
    for (const h of details.responseHeaders || []) {
      const name = h.name.toLowerCase()
      if (name === 'content-type') contentType = h.value || ''
      if (name === 'content-length') contentLength = parseInt(h.value || '-1', 10)
    }

    const media = detectMediaKind(details.url, contentType)
    if (!media) return

    // Filter out tiny non-HLS media beacons (< 100 KB)
    if (media.kind !== 'HLS' && contentLength > 0 && contentLength < 100 * 1024) {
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
        size: Number.isFinite(contentLength) ? contentLength : -1,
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
  void clearTabMedia(tabId)
})

chrome.tabs.onUpdated.addListener((tabId, changeInfo) => {
  if (changeInfo.status === 'loading' && changeInfo.url) {
    void clearTabMedia(tabId)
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
  const targetUrl = info.linkUrl || info.srcUrl
  if (!targetUrl) return
  const cookie = await getCookieHeader(targetUrl)
  const headers = { 'User-Agent': navigator.userAgent }
  if (cookie) headers['Cookie'] = cookie
  if (tab?.url) headers['Referer'] = tab.url

  const mode = info.menuItemId === 'velodown-download-silent' ? 'silent' : 'confirm'
  await sendToVeloDown(
    {
      url: targetUrl,
      referer: tab?.url || '',
      headers,
      source: 'browser',
    },
    mode
  )
})

// ============================================================================
// 4. Popup & Options Message Router
// ============================================================================
chrome.runtime.onMessage.addListener((msg, _sender, sendResponse) => {
  ;(async () => {
    try {
      if (msg.type === 'GET_POPUP_STATE') {
        const cfg = await getConfig()
        const [activeTab] = await chrome.tabs.query({ active: true, currentWindow: true })
        const rawMedia = activeTab?.id != null ? await getTabMediaList(activeTab.id) : []
        const mediaList = [...rawMedia].reverse()
        if (activeTab?.id != null) {
          updateTabBadgeCount(activeTab.id, mediaList.length)
        }

        let connected = false
        let authError = false
        let statusData = null

        const alive = await pingDesktop(cfg.port)
        if (alive) {
          if (cfg.token) {
            try {
              const resp = await fetch(`http://127.0.0.1:${cfg.port}/api/status`, {
                headers: { 'X-VeloDown-Token': cfg.token },
              })
              if (resp.ok) {
                connected = true
                statusData = await resp.json()
              } else if (resp.status === 401) {
                authError = true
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
          statusData,
          mediaList,
          tabTitle: activeTab?.title || '',
          tabUrl: activeTab?.url || '',
        })
        return
      }

      if (msg.type === 'DOWNLOAD_MEDIA') {
        const item = msg.item
        const cookie = await getCookieHeader(item.url)
        const headers = {
          'User-Agent': navigator.userAgent,
          ...(item.headers || {}),
        }
        if (cookie) headers['Cookie'] = cookie
        if (!headers['Referer'] && msg.tabUrl) {
          headers['Referer'] = msg.tabUrl
        }
        const safeTitle = (msg.tabTitle || '').replace(/[<>:"/\\|?*]/g, '_').trim().slice(0, 60)
        const filename = safeTitle ? `${safeTitle}${item.kind === 'HLS' ? '.mp4' : item.ext}` : ''

        const res = await sendToVeloDown({
          url: item.url,
          filename,
          type: item.kind === 'HLS' ? 'hls' : 'http',
          mimeType: item.contentType || '',
          referer: headers['Referer'] || '',
          headers,
          source: 'media-sniff',
        })
        sendResponse(res)
        return
      }

      if (msg.type === 'TASK_ACTION') {
        const cfg = await getConfig()
        const resp = await fetch(`http://127.0.0.1:${cfg.port}/api/tasks/${msg.id}/${msg.action}`, {
          method: 'POST',
          headers: { 'X-VeloDown-Token': cfg.token },
        })
        sendResponse({ ok: resp.ok })
        return
      }

      if (msg.type === 'WAKE_AND_PAIR') {
        const resp = await sendNative({ action: 'wake' })
        if (resp && resp.ok) {
          const updates = {}
          if (resp.port) updates.port = resp.port
          if (resp.token) updates.token = resp.token
          if (Object.keys(updates).length > 0) {
            await saveConfig(updates)
          }
        }
        sendResponse(resp)
        return
      }

      if (msg.type === 'TEST_CONNECTION') {
        const { port, token } = msg
        const alive = await pingDesktop(port)
        if (!alive) {
          sendResponse({ ok: false, error: `无法连接到 VeloDown (127.0.0.1:${port})，请确认客户端正在运行且端口未被其他程序占用` })
          return
        }
        const resp = await fetch(`http://127.0.0.1:${port}/api/status`, {
          headers: { 'X-VeloDown-Token': token || '' },
        })
        if (resp.status === 401) {
          sendResponse({ ok: false, error: '连接成功，但 API Token 不匹配（401）' })
          return
        }
        if (!resp.ok) {
          sendResponse({ ok: false, error: `服务端返回错误 HTTP ${resp.status}` })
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
