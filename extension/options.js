const DEFAULTS = {
  enabled: true,
  port: 16888,
  token: '',
  takeoverMode: 'inherit',
  minSizeMB: 1,
  includeExts: '',
  excludeExts: 'html,htm,mhtml,crx,part,tmp',
  excludeDomains: '',
  sniffMedia: true,
  autoWake: true,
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
  const cfg = await chrome.storage.sync.get(DEFAULTS)
  $('port').value = cfg.port
  $('token').value = cfg.token
  $('enabled').checked = cfg.enabled
  $('sniffMedia').checked = cfg.sniffMedia
  $('autoWake').checked = cfg.autoWake
  $('takeoverMode').value = cfg.takeoverMode
  $('minSizeMB').value = cfg.minSizeMB
  $('includeExts').value = cfg.includeExts
  $('excludeExts').value = cfg.excludeExts
  $('excludeDomains').value = cfg.excludeDomains
}

async function save() {
  const next = {
    port: Number($('port').value) || 16888,
    token: $('token').value.trim(),
    enabled: $('enabled').checked,
    sniffMedia: $('sniffMedia').checked,
    autoWake: $('autoWake').checked,
    takeoverMode: $('takeoverMode').value,
    minSizeMB: Math.max(0, Number($('minSizeMB').value) || 0),
    includeExts: $('includeExts').value.trim(),
    excludeExts: $('excludeExts').value.trim(),
    excludeDomains: $('excludeDomains').value.trim(),
  }
  await chrome.storage.sync.set(next)
  showStatus('设置已保存并立即生效！', true)
}

$('btnSave').onclick = save

$('btnCopyExtId').onclick = () => {
  navigator.clipboard.writeText(chrome.runtime.id).then(() => {
    showStatus(`已复制扩展 ID：${chrome.runtime.id}`, true)
  })
}

$('btnTest').onclick = async () => {
  const res = await chrome.runtime.sendMessage({
    type: 'TEST_CONNECTION',
    port: Number($('port').value) || 16888,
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
  if (res?.ok) {
    await load()
    showStatus('已成功从 VeloDown 自动同步端口与 Token！', true)
  } else {
    showStatus(res?.error || '尚未注册 Native Messaging，请先手动复制 Token 或在客户端一键注册唤醒。', false)
  }
}

load()
