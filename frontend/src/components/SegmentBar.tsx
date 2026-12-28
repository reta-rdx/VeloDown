import React from 'react'
import type { Segment, Task } from '../types'
import { formatBytes, formatSpeed } from '../utils/format'

interface SegmentBarProps {
  task: Task
  detailed?: boolean
}

export const SegmentBar: React.FC<SegmentBarProps> = ({ task, detailed = false }) => {
  const segments: Segment[] = task.segments || []
  if (task.type !== 'http' || segments.length === 0 || task.totalSize <= 0) {
    return null
  }

  return (
    <div className="space-y-2">
      {/* Proportional IDM-style multi-chunk map */}
      <div className="relative h-2.5 w-full rounded-full overflow-hidden bg-slate-200 dark:bg-surface-950 border border-slate-300/60 dark:border-slate-800">
        {segments.map((seg) => {
          const leftPct = (seg.start / task.totalSize) * 100
          const segLen = seg.end >= 0 ? seg.end - seg.start + 1 : 0
          const widthPct = (segLen / task.totalSize) * 100
          const fillPct = segLen > 0 ? Math.min(100, (seg.downloaded / segLen) * 100) : 0
          const isActive = !seg.done && seg.speed > 0

          return (
            <div
              key={seg.index}
              style={{ left: `${leftPct}%`, width: `${widthPct}%` }}
              className="absolute top-0 bottom-0 border-r border-slate-950/30 last:border-r-0"
              title={`分片 #${seg.index + 1}: ${fillPct.toFixed(1)}% (${formatBytes(seg.downloaded)} / ${formatBytes(segLen)})`}
            >
              <div
                style={{ width: `${fillPct}%` }}
                className={`h-full transition-all duration-300 ${
                  seg.done
                    ? 'bg-emerald-500/90'
                    : isActive
                    ? 'bg-gradient-to-r from-sky-500 to-cyan-400'
                    : 'bg-sky-600/70'
                }`}
              />
            </div>
          )
        })}
      </div>

      {detailed && (
        <div className="grid grid-cols-2 sm:grid-cols-4 gap-1.5 pt-1">
          {segments.map((seg) => {
            const segLen = seg.end >= 0 ? seg.end - seg.start + 1 : 0
            const pct = segLen > 0 ? Math.min(100, (seg.downloaded / segLen) * 100) : 0
            return (
              <div
                key={seg.index}
                className="flex items-center justify-between px-2 py-1 rounded-md bg-slate-100 dark:bg-surface-900/90 border border-slate-200/70 dark:border-slate-800/80 text-[11px] font-mono"
              >
                <span className="text-slate-500 dark:text-slate-400">#{seg.index + 1}</span>
                <span
                  className={
                    seg.done
                      ? 'text-emerald-600 dark:text-emerald-400 font-medium'
                      : seg.speed > 0
                      ? 'text-sky-600 dark:text-sky-400'
                      : 'text-slate-500'
                  }
                >
                  {seg.done ? '完成' : seg.speed > 0 ? formatSpeed(seg.speed) : `${pct.toFixed(0)}%`}
                </span>
              </div>
            )
          })}
        </div>
      )}
    </div>
  )
}
