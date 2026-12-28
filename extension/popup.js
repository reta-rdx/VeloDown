function fmtBytes(b) {
  if (!Number.isFinite(b) || b < 0) return '未知大小'
  if (b === 0) return '0 B'
  const u = ['B', 'KB', 'MB', 'GB']
  const i = Math.min(Math.floor(Math.log(b) / Math.log(1024)), u.length - 1)
  return `${(b / Math.pow(1024, i)).toFixed(i > 1 ? 1 : 0)} ${u[i]}`
}

function showToast(text, isErr = false) {
  const el = document.getElementById('toast')
  el.textContent = text
  el.style.background = isErr ? '#be123c' : '#0284c7'
  el.style.display = 'block'
  clearTimeout(showToast._t)
  showToast._t = setTimeout(() => {
    el.style.display = 'none'
  }, 2600)
}

let currentTabTitle = ''
let currentTabUrl = ''

async function refresh() {
  const res = await chrome.runtime.sendMessage({ type: 'GET_POPUP_STATE' })
  if (!res || !res.ok) return

  currentTabTitle = res.tabTitle || ''
  currentTabUrl = res.tabUrl || ''

  const pill = document.getElementById('statusPill')
  const alertBox = document.getElementById('alertBox')
  const toggleEnabled = document.getElementById('toggleEnabled')
  const modeSelect = document.getElementById('modeSelect')

  toggleEnabled.checked = Boolean(res.cfg.enabled)
  modeSelect.value = res.cfg.takeoverMode || 'inherit'

  if (res.connected) {
    pill.textContent = `已连接 :${res.cfg.port}`
    pill.className = 'status-pill status-ok'
    alertBox.style.display = 'none'
  } else if (res.alive && res.authError) {
    pill.textContent = '需要配对 Token'
    pill.className = 'status-pill status-warn'
    alertBox.style.display = 'block'
    alertBox.innerHTML = `
      检测到 VeloDown 正在运行，但尚未配置安全配对 Token。请前往 VeloDown「偏好设置」复制 API Token 并粘贴到扩展设置，或点击自动读取。
      <div class="alert-actions">
        <button id="btnAutoPair" class="btn-primary">自动读取配对</button>
        <button id="btnGoOpt" class="btn-secondary">打开扩展设置</button>
      </div>
    `
    document.getElementById('btnAutoPair').onclick = handleWakeAndPair
    document.getElementById('btnGoOpt').onclick = () => chrome.runtime.openOptionsPage()
  } else {
    pill.textContent = '客户端离线'
    pill.className = 'status-pill status-off'
    alertBox.style.display = 'block'
    alertBox.innerHTML = `
      VeloDown 桌面端未启动。离线时浏览器将自动回退原生下载；若已注册 Native Messaging，可一键唤醒。
      <div class="alert-actions">
        <button id="btnWake" class="btn-primary">尝试唤醒 VeloDown</button>
        <button id="btnGoOpt2" class="btn-secondary">配对设置</button>
      </div>
    `
    document.getElementById('btnWake').onclick = handleWakeAndPair
    document.getElementById('btnGoOpt2').onclick = () => chrome.runtime.openOptionsPage()
  }

  // Active tasks
  const activeSection = document.getElementById('activeSection')
  const activeList = document.getElementById('activeList')
  const globalSpeed = document.getElementById('globalSpeed')
  const activeTasks = res.statusData?.activeTasks || []

  if (res.connected && activeTasks.length > 0) {
    activeSection.style.display = 'block'
    globalSpeed.textContent = `${fmtBytes(res.statusData.stats?.downloadSpeed || 0)}/s`
    activeList.innerHTML = ''
    for (const t of activeTasks.slice(0, 4)) {
      const pct = t.totalSize > 0 ? Math.min(100, (t.downloaded / t.totalSize) * 100) : 0
      const card = document.createElement('div')
      card.className = 'card'
      card.innerHTML = `
        <div class="card-info">
          <div class="card-title" title="${escapeHtml(t.filename)}">${escapeHtml(t.filename)}</div>
          <div class="card-meta">${fmtBytes(t.speed || 0)}/s · ${pct.toFixed(0)}%</div>
          <div class="prog-track"><div class="prog-bar" style="width:${pct}%"></div></div>
        </div>
        <button class="btn-secondary" data-id="${t.id}" data-act="${t.status === 'paused' ? 'resume' : 'pause'}">
          ${t.status === 'paused' ? '继续' : '暂停'}
        </button>
      `
      card.querySelector('button').onclick = async (e) => {
        const btn = e.currentTarget
        await chrome.runtime.sendMessage({
          type: 'TASK_ACTION',
          id: btn.dataset.id,
          action: btn.dataset.act,
        })
        refresh()
      }
      activeList.appendChild(card)
    }
  } else {
    activeSection.style.display = 'none'
  }

  // Sniffed Media
  const mediaList = document.getElementById('mediaList')
  const mediaCount = document.getElementById('mediaCount')
  const items = res.mediaList || []
  mediaCount.textContent = `${items.length} 项`
  mediaList.innerHTML = ''

  if (items.length === 0) {
    mediaList.innerHTML = `<div class="empty">当前页面暂未嗅探到 m3u8 / MP4 / 音频资源<br/>播放网页视频后会自动捕获显示在这里</div>`
  } else {
    for (const item of items) {
      const card = document.createElement('div')
      card.className = 'card'
      const tagClass = item.kind === 'HLS' ? 'tag-hls' : 'tag-mp4'
      card.innerHTML = `
        <div class="card-info">
          <div class="card-title" title="${escapeHtml(item.url)}">
            <span class="tag ${tagClass}">${item.kind}</span>${escapeHtml(item.label)}
          </div>
          <div class="card-meta">${item.size > 0 ? fmtBytes(item.size) : '流媒体列表'} · ${escapeHtml(item.url.slice(0, 44))}</div>
        </div>
        <button class="btn-primary">下载</button>
      `
      card.querySelector('button').onclick = async () => {
        const dlRes = await chrome.runtime.sendMessage({
          type: 'DOWNLOAD_MEDIA',
          item,
          tabTitle: currentTabTitle,
          tabUrl: currentTabUrl,
        })
        if (dlRes?.ok) {
          showToast('已发送至 VeloDown 下载！')
          setTimeout(refresh, 400)
        } else {
          showToast(dlRes?.error || '发送失败', true)
        }
      }
      mediaList.appendChild(card)
    }
  }
}

async function handleWakeAndPair() {
  showToast('正在联系 Native Host 唤醒客户端...')
  const res = await chrome.runtime.sendMessage({ type: 'WAKE_AND_PAIR' })
  if (res && res.ok) {
    showToast('已连接并自动同步配对信息！')
    setTimeout(refresh, 300)
  } else {
    showToast(res?.error || '未注册 Native Messaging，请先手动启动客户端', true)
  }
}

function escapeHtml(s) {
  return String(s || '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
}

document.getElementById('openOptions').onclick = () => chrome.runtime.openOptionsPage()

document.getElementById('toggleEnabled').onchange = async (e) => {
  await chrome.storage.sync.set({ enabled: e.target.checked })
  showToast(e.target.checked ? '已开启浏览器下载接管' : '已暂停接管，恢复浏览器原生下载')
}

document.getElementById('modeSelect').onchange = async (e) => {
  await chrome.storage.sync.set({ takeoverMode: e.target.value })
  showToast('接管模式已更新')
}

refresh()
setInterval(refresh, 2000)
