const SYNC_DEFAULTS = {
  enabled: true,
  takeoverMode: 'inherit',
  minSizeMB: 1,
  includeExts: '',
  excludeExts: 'html,htm,mhtml,crx,part,tmp',
  excludeDomains: '',
  sniffMedia: true,
  autoWake: true,
}

const LOCAL_DEFAULTS = {
  port: 16888,
  token: '',
}

const $ = (id) => document.getElementById(id)

function showStatus(msg, ok = true) {
  const el = $('statusMsg')
  el.textContent = msg
  el.className = `status-msg ${ok ? 'status-ok' : 'status-err'}`
  el.style.display = 'block'
}

async function load() {
  $('extId').textContent = chrome.runtime.id
  const [syncCfg, legacySync, localCfg] = await Promise.all([
    chrome.storage.sync.get(SYNC_DEFAULTS),
    chrome.storage.sync.get(['port', 'token']),
    chrome.storage.local.get(LOCAL_DEFAULTS),
  ])

  let port = localCfg.port
  let token = localCfg.token

  // Migrate legacy sync-stored port/token to machine-local storage
  if (legacySync.token !== undefined || legacySync.port !== undefined) {
    const migrateLocal = {}
    if (!token && typeof legacySync.token === 'string' && legacySync.token.trim()) {
      token = legacySync.token.trim()
      migrateLocal.token = token
    }
    if (
      (!port || port === LOCAL_DEFAULTS.port) &&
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

  $('port').value = Number(port) || LOCAL_DEFAULTS.port
  $('token').value = typeof token === 'string' ? token : ''
  $('enabled').checked = syncCfg.enabled
  $('sniffMedia').checked = syncCfg.sniffMedia
  $('autoWake').checked = syncCfg.autoWake
  $('takeoverMode').value = syncCfg.takeoverMode
  $('minSizeMB').value = syncCfg.minSizeMB
  $('includeExts').value = syncCfg.includeExts
  $('excludeExts').value = syncCfg.excludeExts
  $('excludeDomains').value = syncCfg.excludeDomains
}

async function save() {
  const rawPort = Number($('port').value)
  if (!Number.isInteger(rawPort) || rawPort < 1024 || rawPort > 65535) {
    showStatus('本地端口必须为 1024–65535 之间的整数', false)
    return
  }
  const rawMinSize = Number($('minSizeMB').value)
  const safeMinSize =
    Number.isFinite(rawMinSize) && rawMinSize > 0 ? Math.min(rawMinSize, 1048576) : 0
  $('minSizeMB').value = safeMinSize

  const localNext = {
    port: rawPort,
    token: $('token').value.trim(),
  }
  const syncNext = {
    enabled: $('enabled').checked,
    sniffMedia: $('sniffMedia').checked,
    autoWake: $('autoWake').checked,
    takeoverMode: $('takeoverMode').value,
    minSizeMB: safeMinSize,
    includeExts: $('includeExts').value.trim(),
    excludeExts: $('excludeExts').value.trim(),
    excludeDomains: $('excludeDomains').value.trim(),
  }
  try {
    await Promise.all([
      chrome.storage.local.set(localNext),
      chrome.storage.sync.set(syncNext),
      chrome.storage.sync.remove(['token', 'port']).catch(() => {}),
    ])
    showStatus('设置已保存并立即生效！（Token 与端口仅保存在本机，不上传云端）', true)
  } catch (err) {
    showStatus(`保存失败（可能超出浏览器同步存储配额）：${err?.message || err}`, false)
  }
}

$('btnSave').onclick = save

$('btnCopyExtId').onclick = () => {
  navigator.clipboard.writeText(chrome.runtime.id).then(() => {
    showStatus(`已复制扩展 ID：${chrome.runtime.id}`, true)
  })
}

$('btnTest').onclick = async () => {
  const rawPort = Number($('port').value)
  if (!Number.isInteger(rawPort) || rawPort < 1024 || rawPort > 65535) {
    showStatus('本地端口必须为 1024–65535 之间的整数', false)
    return
  }
  const res = await chrome.runtime.sendMessage({
    type: 'TEST_CONNECTION',
    port: rawPort,
    token: $('token').value.trim(),
  })
  if (res?.ok) {
    showStatus('连接与 Token 验证通过！浏览器下载接管已就绪。', true)
  } else {
    showStatus(res?.error || '连接失败', false)
  }
}

$('btnAutoPair').onclick = async () => {
  showStatus('正在通过 Native Messaging 自动读取桌面端配置...', true)
  const res = await chrome.runtime.sendMessage({ type: 'WAKE_AND_PAIR' })
  if (res?.ok && res?.token) {
    // Update only port & token fields without wiping unsaved filter rules on the form.
    if (typeof res.port === 'number' && res.port >= 1024 && res.port <= 65535) {
      $('port').value = res.port
    }
    $('token').value = String(res.token).trim()
    showStatus('已成功从 VeloDown 自动同步端口与 Token！', true)
  } else {
    showStatus(res?.error || '尚未注册 Native Messaging，请先手动复制 Token 或在客户端一键注册唤醒。', false)
  }
}

load()
