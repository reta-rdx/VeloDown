import React from 'react'
import { ArrowDown, ArrowUp } from 'lucide-react'
import { formatSpeed } from '../utils/format'

interface SpeedChartProps {
  history: number[]
  currentDown: number
  currentUp: number
}

export const SpeedChart: React.FC<SpeedChartProps> = ({
  history,
  currentDown,
  currentUp,
}) => {
  const width = 200
  const height = 56
  const pts = history.length > 1 ? history : [0, 0]
  const maxVal = Math.max(...pts, 1024 * 64)

  const coords = pts.map((v, i) => {
    const x = (i / (pts.length - 1)) * width
    const y = height - 4 - (v / maxVal) * (height - 10)
    return `${x.toFixed(1)},${y.toFixed(1)}`
  })

  const linePath = `M ${coords.join(' L ')}`
  const areaPath = `${linePath} L ${width},${height} L 0,${height} Z`

  return (
    <div className="rounded-xl bg-slate-100/80 dark:bg-surface-900/90 border border-slate-200/80 dark:border-slate-800/80 p-3">
      <div className="flex items-center justify-between text-xs mb-1.5">
        <span className="flex items-center gap-1 font-semibold text-sky-600 dark:text-sky-400 font-mono">
          <ArrowDown className="w-3.5 h-3.5" />
          {formatSpeed(currentDown)}
        </span>
        {currentUp > 0 && (
          <span className="flex items-center gap-0.5 text-[11px] text-emerald-600 dark:text-emerald-400 font-mono">
            <ArrowUp className="w-3 h-3" />
            {formatSpeed(currentUp)}
          </span>
        )}
      </div>
      <svg
        viewBox={`0 0 ${width} ${height}`}
        className="w-full h-12 overflow-visible"
        preserveAspectRatio="none"
      >
        <defs>
          <linearGradient id="velodownSpeedGrad" x1="0" y1="0" x2="0" y2="1">
            <stop offset="0%" stopColor="#0ea5e9" stopOpacity="0.38" />
            <stop offset="100%" stopColor="#0ea5e9" stopOpacity="0.02" />
          </linearGradient>
        </defs>
        <path d={areaPath} fill="url(#velodownSpeedGrad)" />
        <path
          d={linePath}
          fill="none"
          stroke="#38bdf8"
          strokeWidth="1.8"
          strokeLinejoin="round"
          strokeLinecap="round"
        />
      </svg>
    </div>
  )
}
