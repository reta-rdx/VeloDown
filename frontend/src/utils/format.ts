import type { Task, TaskStatus } from '../types'

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '未知大小'
  if (bytes === 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  const i = Math.max(0, Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1))
  const val = bytes / Math.pow(1024, i)
  return `${val >= 100 ? val.toFixed(0) : val >= 10 ? val.toFixed(1) : val.toFixed(2)} ${units[i]}`
}

export function formatSpeed(bytesPerSec: number): string {
  if (!Number.isFinite(bytesPerSec) || bytesPerSec <= 0) return '0 B/s'
  return `${formatBytes(bytesPerSec)}/s`
}

export function formatETA(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return '--:--'
  if (seconds === 0) return '0秒'
  const h = Math.floor(seconds / 3600)
  const m = Math.floor((seconds % 3600) / 60)
  const s = Math.floor(seconds % 60)
  if (h > 0) return `${h}时${String(m).padStart(2, '0')}分`
  if (m > 0) return `${m}分${String(s).padStart(2, '0')}秒`
  return `${s}秒`
}

export function getTaskProgress(task: Task): number {
  if (task.status === 'completed' || task.status === 'seeding') return 100
  if (task.type === 'hls' && task.hlsTotalSegments > 0) {
    return Math.min(100, (task.hlsDoneSegments / task.hlsTotalSegments) * 100)
  }
  if (task.totalSize > 0) {
    return Math.min(100, (task.downloaded / task.totalSize) * 100)
  }
  return 0
}

export function statusLabel(status: TaskStatus): string {
  switch (status) {
    case 'queued':
      return '排队中'
    case 'active':
      return '下载中'
    case 'paused':
      return '已暂停'
    case 'merging':
      return '合流封装中'
    case 'seeding':
      return '做种中'
    case 'completed':
      return '已完成'
    case 'error':
      return '下载失败'
    case 'trashed':
      return '已移至回收站'
    default:
      return status
  }
}

export function sourceLabel(source: string): string {
  switch (source) {
    case 'browser':
      return '浏览器接管'
    case 'media-sniff':
      return '流媒体嗅探'
    case 'clipboard':
      return '剪贴板捕获'
    case 'batch':
      return '批量导入'
    case 'cli':
      return '命令行传入'
    case 'api':
      return 'API 调用'
    default:
      return ''
  }
}

export function formatDateTime(iso?: string): string {
  if (!iso) return '-'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '-'
  return d.toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })
}
