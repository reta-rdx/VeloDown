export type TaskType = 'http' | 'bt' | 'hls'

export type TaskStatus =
  | 'queued'
  | 'active'
  | 'paused'
  | 'merging'
  | 'seeding'
  | 'completed'
  | 'error'
  | 'trashed'

export interface Segment {
  index: number
  start: number
  end: number
  downloaded: number
  speed: number
  done: boolean
}

export interface BTFile {
  index: number
  path: string
  size: number
  downloaded: number
  selected: boolean
}

export interface HLSVariantInfo {
  url: string
  bandwidth: number
  resolution: string
  label: string
}

export interface Task {
  id: string
  type: TaskType
  status: TaskStatus
  url: string
  finalUrl: string
  filename: string
  customFilename?: boolean
  saveDir: string
  filePath: string
  mimeType: string
  headers?: Record<string, string>
  referer: string
  category: string
  source: string

  totalSize: number
  downloaded: number
  uploaded: number
  speed: number
  uploadSpeed: number
  eta: number

  connections: number
  activeConns: number
  resumable: boolean
  segments?: Segment[]

  btInfoHash?: string
  btFiles?: BTFile[]
  btFilesOmitted?: boolean
  peers: number
  seeds: number
  ratio: number

  hlsTotalSegments: number
  hlsDoneSegments: number
  hlsEncrypted: boolean
  hlsVariant?: string

  speedLimit: number
  error?: string
  createdAt: string
  updatedAt: string
  completedAt?: string
}

export interface AddTaskRequest {
  url: string
  torrentBase64?: string
  filename?: string
  customFilename?: boolean
  saveDir?: string
  headers?: Record<string, string>
  referer?: string
  connections?: number
  speedLimit?: number
  source?: string
  autoStart?: boolean
  type?: TaskType
  mimeType?: string
  totalSize?: number
}

export interface ProbeResult {
  url: string
  finalUrl: string
  type: TaskType
  filename: string
  totalSize: number
  resumable: boolean
  mimeType: string
  hlsVariants?: HLSVariantInfo[]
  error?: string
}

export interface Settings {
  defaultSaveDir: string
  maxConcurrentTasks: number
  defaultConnections: number
  hlsConcurrency: number
  globalSpeedLimit: number
  globalUploadLimit: number
  seedRatioLimit: number
  stopSeedingOnComplete: boolean
  apiPort: number
  apiToken: string
  allowedExtensionId?: string
  browserTakeoverMode: 'confirm' | 'silent'
  clipboardMonitor: boolean
  clipboardExtensions: string[]
  minimizeToTray: boolean
  theme: 'dark' | 'light'
  proxyUrl: string
  userAgent: string
  ffmpegPath: string
  autoCategorize: boolean
  soundOnComplete: boolean
}

export interface GlobalStats {
  downloadSpeed: number
  uploadSpeed: number
  activeCount: number
  queuedCount: number
  completedCount: number
  totalCount: number
  timestamp: number
}

export interface IncomingPrompt {
  promptId: string
  request: AddTaskRequest
  source: string
}

export interface SystemInfo {
  appVersion: string
  dataDir: string
  ffmpegAvailable: boolean
  ffmpegPath: string
  apiPort: number
  apiRunning: boolean
  apiError?: string
  nativeHostReady: boolean
  effectiveExtensionId?: string
  executablePath: string
  extensionDir: string
}
