import React, { useState } from 'react'
import {
  Archive,
  ChevronDown,
  ChevronUp,
  Copy,
  File,
  FileAudio,
  FileImage,
  FileText,
  FileVideo,
  FolderOpen,
  Globe,
  HardDrive,
  Lock,
  Magnet,
  Package,
  Pause,
  Play,
  Radio,
  RotateCcw,
  Trash2,
  ExternalLink,
  Undo2,
  AlertCircle,
  Zap,
} from 'lucide-react'
import type { Task } from '../types'
import {
  formatBytes,
  formatDateTime,
  formatETA,
  formatSpeed,
  getTaskProgress,
  sourceLabel,
  statusLabel,
} from '../utils/format'
import { SegmentBar } from './SegmentBar'

interface TaskCardProps {
  task: Task
  onPause: (id: string) => void
  onResume: (id: string) => void
  onRetry: (id: string) => void
  onTrash: (id: string) => void
  onRestore: (id: string) => void
  onDelete: (id: string, deleteFiles: boolean) => void
  onOpenFile: (taskID: string) => void
  onRevealFile: (taskID: string) => void
  onCopyURL: (url: string) => void
}

function CategoryIcon({ category, type }: { category: string; type: Task['type'] }) {
  if (type === 'bt') {
    return (
      <div className="w-10 h-10 rounded-xl bg-violet-500/15 text-violet-500 dark:text-violet-400 flex items-center justify-center shrink-0">
        <Magnet className="w-5 h-5" />
      </div>
    )
  }
  if (type === 'hls') {
    return (
      <div className="w-10 h-10 rounded-xl bg-rose-500/15 text-rose-500 dark:text-rose-400 flex items-center justify-center shrink-0">
        <Radio className="w-5 h-5" />
      </div>
    )
  }
  const map: Record<string, { bg: string; icon: React.ReactNode }> = {
    video: { bg: 'bg-pink-500/15 text-pink-500 dark:text-pink-400', icon: <FileVideo className="w-5 h-5" /> },
    audio: { bg: 'bg-amber-500/15 text-amber-500 dark:text-amber-400', icon: <FileAudio className="w-5 h-5" /> },
    archive: { bg: 'bg-orange-500/15 text-orange-500 dark:text-orange-400', icon: <Archive className="w-5 h-5" /> },
    software: { bg: 'bg-sky-500/15 text-sky-500 dark:text-sky-400', icon: <Package className="w-5 h-5" /> },
    document: { bg: 'bg-emerald-500/15 text-emerald-500 dark:text-emerald-400', icon: <FileText className="w-5 h-5" /> },
    image: { bg: 'bg-cyan-500/15 text-cyan-500 dark:text-cyan-400', icon: <FileImage className="w-5 h-5" /> },
  }
  const cfg = map[category] || {
    bg: 'bg-slate-500/15 text-slate-500 dark:text-slate-400',
    icon: <File className="w-5 h-5" />,
  }
  return <div className={`w-10 h-10 rounded-xl flex items-center justify-center shrink-0 ${cfg.bg}`}>{cfg.icon}</div>
}

export const TaskCard: React.FC<TaskCardProps> = ({
  task,
  onPause,
  onResume,
  onRetry,
  onTrash,
  onRestore,
  onDelete,
  onOpenFile,
  onRevealFile,
  onCopyURL,
}) => {
  const [expanded, setExpanded] = useState(false)
  const [btVisibleCount, setBtVisibleCount] = useState(200)
  const progress = getTaskProgress(task)
  const isPausable =
    task.status === 'active' ||
    task.status === 'queued' ||
    task.status === 'merging' ||
    task.status === 'seeding'
  const isResumable = task.status === 'paused'
  const srcText = sourceLabel(task.source)

  const statusColor = {
    active: 'text-sky-600 dark:text-sky-400 bg-sky-500/10 border-sky-500/20',
    merging: 'text-amber-600 dark:text-amber-400 bg-amber-500/10 border-amber-500/20',
    seeding: 'text-emerald-600 dark:text-emerald-400 bg-emerald-500/10 border-emerald-500/20',
    queued: 'text-indigo-600 dark:text-indigo-400 bg-indigo-500/10 border-indigo-500/20',
    paused: 'text-slate-600 dark:text-slate-400 bg-slate-500/10 border-slate-500/20',
    completed: 'text-emerald-600 dark:text-emerald-400 bg-emerald-500/10 border-emerald-500/20',
    error: 'text-rose-600 dark:text-rose-400 bg-rose-500/10 border-rose-500/20',
    trashed: 'text-slate-500 bg-slate-500/10 border-slate-500/20',
  }[task.status]

  const progressBarColor =
    task.status === 'completed'
      ? 'from-emerald-500 to-teal-400'
      : task.status === 'error'
      ? 'from-rose-500 to-red-400'
      : task.status === 'paused'
      ? 'from-slate-500 to-slate-400'
      : task.status === 'merging'
      ? 'from-amber-500 to-orange-400'
      : 'from-sky-500 via-cyan-400 to-blue-500'

  return (
    <div className="group rounded-2xl bg-white dark:bg-surface-900/90 border border-slate-200/80 dark:border-slate-800/80 hover:border-sky-400/50 dark:hover:border-sky-500/40 transition-all shadow-sm hover:shadow-md">
      <div className="p-4">
        <div className="flex items-start gap-3.5">
          <CategoryIcon category={task.category} type={task.type} />

          <div className="min-w-0 flex-1">
            {/* Title row */}
            <div className="flex items-center gap-2">
              <h3
                className="font-semibold text-sm text-slate-900 dark:text-slate-100 truncate select-text"
                title={task.filename}
              >
                {task.filename}
              </h3>

              <span className={`px-2 py-0.5 text-[11px] font-medium rounded-full border shrink-0 ${statusColor}`}>
                {statusLabel(task.status)}
              </span>

              {task.type === 'bt' && (
                <span className="px-1.5 py-0.5 text-[10px] font-semibold uppercase tracking-wide rounded bg-violet-500/15 text-violet-600 dark:text-violet-300 shrink-0">
                  BT
                </span>
              )}
              {task.type === 'hls' && (
                <span className="px-1.5 py-0.5 text-[10px] font-semibold uppercase tracking-wide rounded bg-rose-500/15 text-rose-600 dark:text-rose-300 shrink-0 flex items-center gap-0.5">
                  HLS
                  {task.hlsEncrypted && <Lock className="w-2.5 h-2.5" />}
                </span>
              )}
              {srcText && (
                <span className="hidden sm:inline-flex items-center gap-1 px-1.5 py-0.5 text-[10px] rounded bg-slate-100 dark:bg-surface-800 text-slate-500 dark:text-slate-400 shrink-0">
                  <Globe className="w-2.5 h-2.5" />
                  {srcText}
                </span>
              )}
            </div>

            {/* Metrics row */}
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 mt-1.5 text-xs text-slate-500 dark:text-slate-400 font-mono">
              <span>
                {formatBytes(task.downloaded)}
                {task.totalSize > 0 ? ` / ${formatBytes(task.totalSize)}` : ''}
              </span>

              {task.type === 'hls' && task.hlsTotalSegments > 0 && (
                <span className="text-rose-500 dark:text-rose-400">
                  切片 {task.hlsDoneSegments}/{task.hlsTotalSegments}
                </span>
              )}

              {task.status === 'active' && (
                <>
                  <span className="text-sky-600 dark:text-sky-400 font-semibold flex items-center gap-0.5">
                    <Zap className="w-3 h-3" />
                    {formatSpeed(task.speed)}
                  </span>
                  {task.eta >= 0 && <span>剩余 {formatETA(task.eta)}</span>}
                  {task.type === 'http' && (
                    <span className="text-slate-400 dark:text-slate-500">
                      {task.activeConns || task.connections} 线程
                    </span>
                  )}
                </>
              )}

              {task.type === 'bt' && (task.status === 'active' || task.status === 'seeding') && (
                <>
                  <span className="text-violet-500 dark:text-violet-400">
                    节点 {task.peers} (种子 {task.seeds})
                  </span>
                  {task.uploadSpeed > 0 && (
                    <span className="text-emerald-500">↑ {formatSpeed(task.uploadSpeed)}</span>
                  )}
                  <span>分享率 {task.ratio.toFixed(2)}</span>
                </>
              )}

              {task.status === 'completed' && (
                <span className="text-emerald-600 dark:text-emerald-400">
                  完成于 {formatDateTime(task.completedAt || task.updatedAt)}
                </span>
              )}
            </div>

            {/* Progress bar */}
            {task.status !== 'trashed' && (
              <div className="mt-2.5">
                {task.type === 'http' &&
                task.segments &&
                task.segments.length > 1 &&
                task.totalSize > 0 &&
                task.status !== 'completed' ? (
                  <SegmentBar task={task} />
                ) : (
                  <div className="relative h-2 w-full rounded-full overflow-hidden bg-slate-200 dark:bg-surface-950">
                    <div
                      style={{ width: `${Math.max(progress, task.status === 'active' ? 2 : 0)}%` }}
                      className={`relative h-full rounded-full bg-gradient-to-r transition-all duration-300 ${progressBarColor} ${
                        task.status === 'active' || task.status === 'merging' ? 'progress-shimmer' : ''
                      }`}
                    />
                  </div>
                )}
              </div>
            )}

            {/* Error banner */}
            {task.status === 'error' && task.error && (
              <div className="mt-2 flex items-center gap-1.5 text-xs text-rose-600 dark:text-rose-400 bg-rose-500/10 border border-rose-500/20 rounded-lg px-2.5 py-1.5 select-text">
                <AlertCircle className="w-3.5 h-3.5 shrink-0" />
                <span className="truncate" title={task.error}>
                  {task.error}
                </span>
              </div>
            )}
          </div>

          {/* Right action buttons */}
          <div className="flex items-center gap-1 shrink-0">
            {task.status === 'trashed' ? (
              <>
                <button
                  onClick={() => onRestore(task.id)}
                  title="还原任务"
                  className="p-2 rounded-xl text-slate-500 hover:text-sky-500 hover:bg-sky-500/10 transition-colors"
                >
                  <Undo2 className="w-4 h-4" />
                </button>
                <button
                  onClick={() => onDelete(task.id, false)}
                  title="仅删除记录（保留磁盘文件）"
                  className="px-2 py-1.5 rounded-xl text-[11px] font-medium text-slate-500 hover:text-amber-500 hover:bg-amber-500/10 transition-colors"
                >
                  删记录
                </button>
                <button
                  onClick={() => onDelete(task.id, true)}
                  title="彻底删除（含文件）"
                  className="p-2 rounded-xl text-slate-500 hover:text-rose-500 hover:bg-rose-500/10 transition-colors"
                >
                  <Trash2 className="w-4 h-4" />
                </button>
              </>
            ) : (
              <>
                {isPausable && (
                  <button
                    onClick={() => onPause(task.id)}
                    title="暂停下载"
                    className="p-2 rounded-xl text-slate-600 dark:text-slate-300 hover:text-amber-500 hover:bg-amber-500/10 transition-colors"
                  >
                    <Pause className="w-4 h-4" />
                  </button>
                )}

                {isResumable && (
                  <button
                    onClick={() => onResume(task.id)}
                    title="继续下载"
                    className="p-2 rounded-xl text-slate-600 dark:text-slate-300 hover:text-sky-500 hover:bg-sky-500/10 transition-colors"
                  >
                    <Play className="w-4 h-4" />
                  </button>
                )}

                {task.status === 'error' && (
                  <button
                    onClick={() => onRetry(task.id)}
                    title="重试下载"
                    className="p-2 rounded-xl text-slate-600 dark:text-slate-300 hover:text-sky-500 hover:bg-sky-500/10 transition-colors"
                  >
                    <RotateCcw className="w-4 h-4" />
                  </button>
                )}

                {(task.status === 'completed' || (task.status === 'seeding' && Boolean(task.completedAt))) && task.filePath && (
                  <button
                    onClick={() => onOpenFile(task.id)}
                    title="打开文件"
                    className="p-2 rounded-xl text-slate-600 dark:text-slate-300 hover:text-emerald-500 hover:bg-emerald-500/10 transition-colors"
                  >
                    <ExternalLink className="w-4 h-4" />
                  </button>
                )}

                <button
                  onClick={() => onRevealFile(task.id)}
                  title="在资源管理器中显示"
                  className="p-2 rounded-xl text-slate-500 hover:text-sky-500 hover:bg-sky-500/10 transition-colors"
                >
                  <FolderOpen className="w-4 h-4" />
                </button>

                <button
                  onClick={() => onTrash(task.id)}
                  title="移入回收站"
                  className="p-2 rounded-xl text-slate-500 hover:text-rose-500 hover:bg-rose-500/10 transition-colors"
                >
                  <Trash2 className="w-4 h-4" />
                </button>

                <button
                  onClick={() => setExpanded((v) => !v)}
                  title="展开详情与分片"
                  className="p-2 rounded-xl text-slate-400 hover:text-slate-700 dark:hover:text-slate-200 hover:bg-slate-100 dark:hover:bg-surface-800 transition-colors"
                >
                  {expanded ? <ChevronUp className="w-4 h-4" /> : <ChevronDown className="w-4 h-4" />}
                </button>
              </>
            )}
          </div>
        </div>
      </div>

      {/* Expanded Details Panel */}
      {expanded && (
        <div className="px-4 pb-4 pt-2 border-t border-slate-100 dark:border-slate-800/80 space-y-3 text-xs">
          {/* Multi-segment detailed grid */}
          {task.type === 'http' && task.totalSize > 0 && task.segments && task.segments.length > 0 && (
            <div>
              <div className="text-[11px] font-medium text-slate-500 dark:text-slate-400 mb-1.5 flex items-center justify-between">
                <span>多线程分片状态（共 {task.segments.length} 个分片{task.resumable ? ' · 支持断点续传' : ' · 单流模式'}）</span>
                <span className="font-mono">{progress.toFixed(1)}%</span>
              </div>
              <SegmentBar task={task} detailed />
            </div>
          )}

          {/* BT file list */}
          {task.type === 'bt' && task.btFiles && task.btFiles.length > 0 && (
            <div>
              <div className="text-[11px] font-medium text-slate-500 dark:text-slate-400 mb-1.5">
                种子包含文件（{task.btFiles.length} 个）
              </div>
              <div className="max-h-36 overflow-y-auto space-y-1 pr-1">
                {task.btFiles.slice(0, btVisibleCount).map((f) => {
                  const isDone =
                    task.status === 'completed' || task.status === 'seeding' || Boolean(task.completedAt)
                  const fpct =
                    f.size > 0 ? Math.min(100, (f.downloaded / f.size) * 100) : isDone ? 100 : 0
                  return (
                    <div
                      key={f.index}
                      className="flex items-center justify-between gap-2 px-2.5 py-1.5 rounded-lg bg-slate-100/80 dark:bg-surface-950/70"
                    >
                      <span className="truncate text-slate-700 dark:text-slate-300 select-text" title={f.path}>
                        {f.path}
                      </span>
                      <span className="font-mono text-[11px] text-slate-500 shrink-0">
                        {formatBytes(f.size)} · {fpct.toFixed(0)}%
                      </span>
                    </div>
                  )
                })}
                {task.btFiles.length > btVisibleCount && (
                  <button
                    type="button"
                    onClick={() => setBtVisibleCount((n) => n + 200)}
                    className="w-full py-1.5 rounded-lg text-[11px] font-medium text-sky-600 dark:text-sky-400 hover:bg-sky-500/10 transition-colors"
                  >
                    显示更多文件（已显示 {btVisibleCount} / {task.btFiles.length}）
                  </button>
                )}
              </div>
            </div>
          )}

          {/* Metadata rows */}
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-2 text-[11px] text-slate-500 dark:text-slate-400">
            <div className="flex items-center gap-1.5 min-w-0">
              <HardDrive className="w-3.5 h-3.5 shrink-0 text-slate-400" />
              <span className="truncate select-text" title={task.filePath || task.saveDir}>
                {task.filePath || task.saveDir}
              </span>
            </div>
            <div className="flex items-center gap-1.5 min-w-0 justify-between">
              <span className="truncate select-text font-mono" title={task.url}>
                {task.url || task.btInfoHash || '-'}
              </span>
              {task.url && (
                <button
                  onClick={() => onCopyURL(task.url)}
                  className="shrink-0 p-1 rounded hover:bg-slate-200 dark:hover:bg-surface-800 text-slate-400 hover:text-sky-400"
                  title="复制原始链接"
                >
                  <Copy className="w-3.5 h-3.5" />
                </button>
              )}
            </div>
          </div>

          {task.headers && Object.keys(task.headers).length > 0 && (
            <div className="text-[11px] text-slate-500 dark:text-slate-400">
              已透传请求头：{Object.keys(task.headers).join(', ')}
            </div>
          )}
        </div>
      )}
    </div>
  )
}
