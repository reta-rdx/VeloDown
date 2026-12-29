function fmtBytes(b) {
  if (!Number.isFinite(b) || b < 0) return '未知大小'
  if (b === 0) return '0 B'
  const u = ['B', 'KB', 'MB', 'GB']
  const i = Math.max(0, Math.min(Math.floor(Math.log(b) / Math.log(1024)), u.length - 1))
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

let currentTabId = null
let currentTabIncognito = false
let currentTabTitle = ''
let currentTabUrl = ''
let refreshInFlight = false
let refreshQueued = false
let refreshQueuedSync = false
let lastAlertSig = ''
let lastMediaSig = ''
let cfgWriteLockUntil = 0

function buildAlertContent(container, text, primaryLabel, primaryHandler, secondaryLabel, secondaryHandler) {
  container.replaceChildren()
  container.appendChild(document.createTextNode(text))
  const actions = document.createElement('div')
  actions.className = 'alert-actions'

  const btn1 = document.createElement('button')
  btn1.className = 'btn-primary'
  btn1.textContent = primaryLabel
  btn1.onclick = primaryHandler

  const btn2 = document.createElement('button')
  btn2.className = 'btn-secondary'
  btn2.textContent = secondaryLabel
  btn2.onclick = secondaryHandler

  actions.append(btn1, btn2)
  container.appendChild(actions)
}

async function refresh(syncNative = false) {
  if (refreshInFlight) {
    refreshQueued = true
    if (syncNative) refreshQueuedSync = true
    return
  }
  refreshInFlight = true
  try {
    await doRefresh(syncNative)
  } finally {
    refreshInFlight = false
    if (refreshQueued) {
      const nextSync = refreshQueuedSync
      refreshQueued = false
      refreshQueuedSync = false
      void refresh(nextSync)
    }
  }
}

async function doRefresh(syncNative = false) {
  // Query active tab inside popup window context so multi-window setups never resolve the wrong window's tab (R14-21).
  const [popupTab] = await chrome.tabs.query({ active: true, currentWindow: true }).catch(() => [])
  if (popupTab && typeof popupTab.id === 'number') {
    currentTabId = popupTab.id
    currentTabIncognito = Boolean(popupTab.incognito)
  }
  const pollStartedAt = Date.now()
  const res = await chrome.runtime.sendMessage({
    type: 'GET_POPUP_STATE',
    syncNative,
    tabId: currentTabId,
  })
  if (!res || !res.ok) return

  currentTabTitle = res.tabTitle || popupTab?.title || ''
  currentTabUrl = res.tabUrl || popupTab?.url || ''

  const pill = document.getElementById('statusPill')
  const alertBox = document.getElementById('alertBox')
  const toggleEnabled = document.getElementById('toggleEnabled')
  const modeSelect = document.getElementById('modeSelect')

  // Never overwrite user control changes made while an older poll was in flight (R14-21).
  if (pollStartedAt >= cfgWriteLockUntil) {
    toggleEnabled.checked = Boolean(res.cfg.enabled)
    modeSelect.value = res.cfg.takeoverMode || 'inherit'
  }

  if (res.connected) {
    pill.textContent = `已连接 :${res.cfg.port}`
    pill.className = 'status-pill status-ok'
    alertBox.style.display = 'none'
    lastAlertSig = 'connected'
  } else if (res.alive && res.originMismatch) {
    pill.textContent = '扩展 ID 未绑定'
    pill.className = 'status-pill status-warn'
    alertBox.style.display = 'block'
    const sig = `origin:${res.pinnedExtensionId || ''}:${chrome.runtime.id}`
    if (lastAlertSig !== sig) {
      lastAlertSig = sig
      buildAlertContent(
        alertBox,
        `VeloDown 当前绑定了其他扩展 ID（${res.pinnedExtensionId || '旧扩展'}）。请复制当前扩展 ID（${chrome.runtime.id}）并在客户端「偏好设置」重新绑定或点击解除绑定。`,
        '复制当前扩展 ID',
        () => {
          navigator.clipboard.writeText(chrome.runtime.id).then(() => showToast('已复制当前扩展 ID'))
        },
        '打开扩展设置',
        () => chrome.runtime.openOptionsPage()
      )
    }
  } else if (res.alive && res.authError) {
    pill.textContent = '需要配对 Token'
    pill.className = 'status-pill status-warn'
    alertBox.style.display = 'block'
    if (lastAlertSig !== 'auth') {
      lastAlertSig = 'auth'
      buildAlertContent(
        alertBox,
        '检测到 VeloDown 正在运行，但尚未配置安全配对 Token。请前往 VeloDown「偏好设置」复制 API Token 并粘贴到扩展设置，或点击自动读取。',
        '自动读取配对',
        handleWakeAndPair,
        '打开扩展设置',
        () => chrome.runtime.openOptionsPage()
      )
    }
  } else {
    pill.textContent = '客户端离线'
    pill.className = 'status-pill status-off'
    alertBox.style.display = 'block'
    if (lastAlertSig !== 'offline') {
      lastAlertSig = 'offline'
      buildAlertContent(
        alertBox,
        'VeloDown 桌面端未启动。离线时浏览器将自动回退原生下载；若已注册 Native Messaging，可一键唤醒。',
        '尝试唤醒 VeloDown',
        handleWakeAndPair,
        '配对设置',
        () => chrome.runtime.openOptionsPage()
      )
    }
  }

  // Active tasks (built with safe DOM APIs instead of innerHTML interpolation — AUD-15)
  const activeSection = document.getElementById('activeSection')
  const activeList = document.getElementById('activeList')
  const globalSpeed = document.getElementById('globalSpeed')
  const activeTasks = res.statusData?.activeTasks || []

  if (res.connected && activeTasks.length > 0) {
    activeSection.style.display = 'block'
    globalSpeed.textContent = `${fmtBytes(res.statusData.stats?.downloadSpeed || 0)}/s`
    const visibleTasks = activeTasks.slice(0, 4)
    const existingById = new Map()
    for (const child of Array.from(activeList.children)) {
      if (child.dataset && child.dataset.taskId) {
        existingById.set(child.dataset.taskId, child)
      }
    }
    const desiredCards = []
    for (const t of visibleTasks) {
      const taskId = String(t.id || '')
      let pct = 0
      if (t.status === 'completed' || t.status === 'seeding') {
        pct = 100
      } else if (t.type === 'hls' && t.hlsTotalSegments > 0) {
        pct = Math.min(100, (t.hlsDoneSegments / t.hlsTotalSegments) * 100)
      } else if (t.totalSize > 0) {
        pct = Math.min(100, (t.downloaded / t.totalSize) * 100)
      }

      let metaText = ''
      if (t.status === 'paused') {
        metaText = `已暂停 · ${pct.toFixed(0)}%`
      } else if (t.status === 'error') {
        metaText = `下载失败 · ${pct.toFixed(0)}%`
      } else if (t.status === 'queued') {
        metaText = `排队中 · ${pct.toFixed(0)}%`
      } else if (t.status === 'merging') {
        metaText = `封装合并中 · 99%`
      } else if (t.status === 'seeding') {
        metaText = `做种中 · ↑${fmtBytes(t.uploadSpeed || 0)}/s · 100%`
      } else {
        metaText = `${fmtBytes(t.speed || 0)}/s · ${pct.toFixed(0)}%`
      }

      const act = t.status === 'paused' ? 'resume' : t.status === 'error' ? 'retry' : 'pause'
      const actLabel = t.status === 'paused' ? '继续' : t.status === 'error' ? '重试' : '暂停'

      let card = existingById.get(taskId)
      if (!card) {
        card = document.createElement('div')
        card.className = 'card'
        card.dataset.taskId = taskId

        const info = document.createElement('div')
        info.className = 'card-info'

        const title = document.createElement('div')
        title.className = 'card-title'

        const meta = document.createElement('div')
        meta.className = 'card-meta'

        const track = document.createElement('div')
        track.className = 'prog-track'
        const bar = document.createElement('div')
        bar.className = 'prog-bar'
        track.appendChild(bar)

        info.append(title, meta, track)

        const btn = document.createElement('button')
        btn.className = 'btn-secondary'
        btn.onclick = async (e) => {
          const target = e.currentTarget
          const actRes = await chrome.runtime.sendMessage({
            type: 'TASK_ACTION',
            id: target.dataset.id,
            action: target.dataset.act,
          })
          if (!actRes?.ok) {
            showToast(actRes?.error || '操作失败，请检查桌面端状态', true)
          }
          refresh()
        }

        card.append(info, btn)
      }

      const titleEl = card.querySelector('.card-title')
      const metaEl = card.querySelector('.card-meta')
      const barEl = card.querySelector('.prog-bar')
      const btnEl = card.querySelector('button')

      const nextTitle = String(t.filename || '')
      if (titleEl.textContent !== nextTitle) {
        titleEl.textContent = nextTitle
        titleEl.title = nextTitle
      }
      if (metaEl.textContent !== metaText) {
        metaEl.textContent = metaText
      }
      barEl.style.width = `${pct}%`
      btnEl.dataset.id = taskId
      btnEl.dataset.act = act
      if (btnEl.textContent !== actLabel) {
        btnEl.textContent = actLabel
      }

      desiredCards.push(card)
    }

    // Reconcile DOM children in place without destroying existing button nodes mid-click (R14-21).
    const currentChildren = Array.from(activeList.children)
    const sameOrder =
      currentChildren.length === desiredCards.length &&
      currentChildren.every((el, idx) => el === desiredCards[idx])
    if (!sameOrder) {
      activeList.replaceChildren(...desiredCards)
    }
  } else {
    activeSection.style.display = 'none'
    activeList.replaceChildren()
  }

  // Sniffed Media (safe DOM APIs; diff signature & preserve scrollTop to avoid breaking clicks/scrolling — R13-20)
  const mediaList = document.getElementById('mediaList')
  const mediaCount = document.getElementById('mediaCount')
  const items = res.mediaList || []
  mediaCount.textContent = `${items.length} 项`

  const nextMediaSig = JSON.stringify(
    items.map((it) => [it.url || '', it.kind || '', it.size || -1, it.label || ''])
  )
  if (lastMediaSig !== nextMediaSig) {
    lastMediaSig = nextMediaSig
    const prevScrollTop = mediaList.scrollTop
    mediaList.replaceChildren()

    if (items.length === 0) {
      const empty = document.createElement('div')
      empty.className = 'empty'
      empty.append(
        document.createTextNode('当前页面暂未嗅探到 m3u8 / MP4 / 音频资源'),
        document.createElement('br'),
        document.createTextNode('播放网页视频后会自动捕获显示在这里')
      )
      mediaList.appendChild(empty)
    } else {
      for (const item of items) {
        const card = document.createElement('div')
        card.className = 'card'

        const info = document.createElement('div')
        info.className = 'card-info'

        const title = document.createElement('div')
        title.className = 'card-title'
        title.title = String(item.url || '')

        const tag = document.createElement('span')
        tag.className = `tag ${item.kind === 'HLS' ? 'tag-hls' : 'tag-mp4'}`
        tag.textContent = String(item.kind || '')
        title.append(tag, document.createTextNode(String(item.label || '')))

        const meta = document.createElement('div')
        meta.className = 'card-meta'
        meta.textContent = `${item.size > 0 ? fmtBytes(item.size) : '流媒体列表'} · ${String(item.url || '').slice(0, 44)}`

        info.append(title, meta)

        const btn = document.createElement('button')
        btn.className = 'btn-primary'
        btn.textContent = '下载'
        btn.onclick = async () => {
          const dlRes = await chrome.runtime.sendMessage({
            type: 'DOWNLOAD_MEDIA',
            item,
            tabId: currentTabId,
            incognito: currentTabIncognito,
            tabTitle: currentTabTitle,
            tabUrl: currentTabUrl,
          })
          if (dlRes?.ok) {
            showToast(dlRes.data?.mode === 'confirm' ? '已发送至 VeloDown 弹窗确认！' : '已发送至 VeloDown 下载！')
            setTimeout(refresh, 400)
          } else {
            showToast(dlRes?.error || '发送失败', true)
          }
        }

        card.append(info, btn)
        mediaList.appendChild(card)
      }
    }
    mediaList.scrollTop = prevScrollTop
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

document.getElementById('openOptions').onclick = () => chrome.runtime.openOptionsPage()

document.getElementById('toggleEnabled').onchange = async (e) => {
  const checked = e.target.checked
  cfgWriteLockUntil = Date.now() + 2500
  try {
    await chrome.storage.sync.set({ enabled: checked })
    cfgWriteLockUntil = Date.now() + 600
    showToast(checked ? '已开启浏览器下载接管' : '已暂停接管，恢复浏览器原生下载')
  } catch (err) {
    cfgWriteLockUntil = 0
    showToast(`保存开关状态失败：${err?.message || err}`, true)
  }
}

document.getElementById('modeSelect').onchange = async (e) => {
  const val = e.target.value
  cfgWriteLockUntil = Date.now() + 2500
  try {
    await chrome.storage.sync.set({ takeoverMode: val })
    cfgWriteLockUntil = Date.now() + 600
    showToast('接管模式已更新')
  } catch (err) {
    cfgWriteLockUntil = 0
    showToast(`保存接管模式失败：${err?.message || err}`, true)
  }
}

refresh(true)
setInterval(() => refresh(false), 2000)
