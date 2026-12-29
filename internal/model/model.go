package model

import (
	"strings"
	"time"
)

type TaskType string

const (
	TaskTypeHTTP TaskType = "http"
	TaskTypeBT   TaskType = "bt"
	TaskTypeHLS  TaskType = "hls"
)

type TaskStatus string

const (
	StatusQueued    TaskStatus = "queued"
	StatusActive    TaskStatus = "active"
	StatusPaused    TaskStatus = "paused"
	StatusMerging   TaskStatus = "merging"
	StatusSeeding   TaskStatus = "seeding"
	StatusCompleted TaskStatus = "completed"
	StatusError     TaskStatus = "error"
	StatusTrashed   TaskStatus = "trashed"
)

type Segment struct {
	Index      int   `json:"index"`
	Start      int64 `json:"start"`
	End        int64 `json:"end"`
	Downloaded int64 `json:"downloaded"`
	Speed      int64 `json:"speed"`
	Done       bool  `json:"done"`
}

func (s Segment) Length() int64 {
	if s.End < 0 {
		return -1
	}
	return s.End - s.Start + 1
}

func (s Segment) Remaining() int64 {
	if s.End < 0 {
		return -1
	}
	rem := s.Length() - s.Downloaded
	if rem < 0 {
		return 0
	}
	return rem
}

type BTFile struct {
	Index      int    `json:"index"`
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Downloaded int64  `json:"downloaded"`
	Selected   bool   `json:"selected"`
}

type HLSVariantInfo struct {
	URL        string `json:"url"`
	Bandwidth  int64  `json:"bandwidth"`
	Resolution string `json:"resolution"`
	Label      string `json:"label"`
}

type Task struct {
	ID              string            `json:"id"`
	Type            TaskType          `json:"type"`
	Status          TaskStatus        `json:"status"`
	URL                string            `json:"url"`
	FinalURL           string            `json:"finalUrl"`
	RedirectTainted    bool              `json:"redirectTainted,omitempty"`
	RedirectTaintLevel int               `json:"redirectTaintLevel,omitempty"`
	Filename           string            `json:"filename"`
	CustomFilename bool              `json:"customFilename,omitempty"`
	AutoCategorize bool              `json:"autoCategorize,omitempty"`
	BaseSaveDir    string            `json:"baseSaveDir,omitempty"`
	SaveDir        string            `json:"saveDir"`
	FilePath       string            `json:"filePath"`
	MimeType    string            `json:"mimeType"`
	Headers     map[string]string `json:"headers,omitempty"`
	Referer     string            `json:"referer"`
	Category    string            `json:"category"`
	Source      string            `json:"source"`

	TotalSize   int64 `json:"totalSize"`
	Downloaded  int64 `json:"downloaded"`
	Uploaded    int64 `json:"uploaded"`
	Speed       int64 `json:"speed"`
	UploadSpeed int64 `json:"uploadSpeed"`
	ETA         int64 `json:"eta"`

	Connections  int       `json:"connections"`
	ActiveConns  int       `json:"activeConns"`
	Resumable    bool      `json:"resumable"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	Segments     []Segment `json:"segments,omitempty"`

	// BitTorrent fields
	BTInfoHash     string   `json:"btInfoHash,omitempty"`
	BTInfoHashV2   string   `json:"btInfoHashV2,omitempty"`
	HasTorrentData bool     `json:"hasTorrentData,omitempty"`
	TorrentData    []byte   `json:"-"`
	BTFiles        []BTFile `json:"btFiles,omitempty"`
	BTFilesOmitted bool     `json:"btFilesOmitted,omitempty"`
	Peers       int      `json:"peers"`
	Seeds       int      `json:"seeds"`
	Ratio       float64  `json:"ratio"`

	// HLS (m3u8) fields
	HLSTotalSegments int    `json:"hlsTotalSegments"`
	HLSDoneSegments  int    `json:"hlsDoneSegments"`
	HLSEncrypted     bool   `json:"hlsEncrypted"`
	HLSVariant       string `json:"hlsVariant,omitempty"`

	// Persistent recovery & lifecycle flags (replaces fragile error-string matching and RAM-only flags)
	NeedsFullReset       bool   `json:"needsFullReset,omitempty"`
	CleanHLSOnStart      bool   `json:"cleanHlsOnStart,omitempty"`
	CleanBTPiecesOnStart bool   `json:"cleanBtPiecesOnStart,omitempty"`
	StalePartPath        string `json:"stalePartPath,omitempty"`
	StaleHLSDir          string `json:"staleHlsDir,omitempty"`

	SpeedLimit  int64      `json:"speedLimit"`
	Error       string     `json:"error,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

func (t *Task) Clone() *Task {
	if t == nil {
		return nil
	}
	cp := *t
	if t.Headers != nil {
		cp.Headers = make(map[string]string, len(t.Headers))
		for k, v := range t.Headers {
			cp.Headers[k] = v
		}
	}
	if len(t.Segments) > 0 {
		cp.Segments = make([]Segment, len(t.Segments))
		copy(cp.Segments, t.Segments)
	}
	if len(t.BTFiles) > 0 {
		cp.BTFiles = make([]BTFile, len(t.BTFiles))
		copy(cp.BTFiles, t.BTFiles)
	}
	if len(t.TorrentData) > 0 {
		cp.TorrentData = make([]byte, len(t.TorrentData))
		copy(cp.TorrentData, t.TorrentData)
	}
	if t.CompletedAt != nil {
		tm := *t.CompletedAt
		cp.CompletedAt = &tm
	}
	return &cp
}

// CloneWithoutBTFiles returns a deep copy of Task omitting BTFiles and flagging BTFilesOmitted
// so intermediate progress ticks on large multi-file torrents avoid copying thousands of entries (R16-03).
func (t *Task) CloneWithoutBTFiles() *Task {
	if t == nil {
		return nil
	}
	cp := *t
	cp.BTFiles = nil
	cp.BTFilesOmitted = true
	if t.Headers != nil {
		cp.Headers = make(map[string]string, len(t.Headers))
		for k, v := range t.Headers {
			cp.Headers[k] = v
		}
	}
	if len(t.Segments) > 0 {
		cp.Segments = make([]Segment, len(t.Segments))
		copy(cp.Segments, t.Segments)
	}
	if len(t.TorrentData) > 0 {
		cp.TorrentData = make([]byte, len(t.TorrentData))
		copy(cp.TorrentData, t.TorrentData)
	}
	if t.CompletedAt != nil {
		tm := *t.CompletedAt
		cp.CompletedAt = &tm
	}
	return &cp
}

// IsSensitiveHeader reports whether a header name carries credentials or session secrets.
func IsSensitiveHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "cookie", "cookie2", "authorization", "proxy-authorization",
		"x-api-key", "x-auth-token", "x-access-token", "x-session-id",
		"private-token", "x-amz-security-token", "x-csrf-token":
		return true
	default:
		return false
	}
}

// RedactedClone returns a deep copy of Task with sensitive header values masked.
func (t *Task) RedactedClone() *Task {
	cp := t.Clone()
	if cp == nil || len(cp.Headers) == 0 {
		return cp
	}
	for k := range cp.Headers {
		if IsSensitiveHeader(k) {
			cp.Headers[k] = "[redacted]"
		}
	}
	return cp
}

// StripSensitiveHeaders removes sensitive credential headers in place (e.g. after completion).
func (t *Task) StripSensitiveHeaders() {
	if t == nil || len(t.Headers) == 0 {
		return
	}
	for k := range t.Headers {
		if IsSensitiveHeader(k) {
			delete(t.Headers, k)
		}
	}
}

type AddTaskRequest struct {
	URL            string            `json:"url"`
	TorrentBase64  string            `json:"torrentBase64,omitempty"`
	Filename       string            `json:"filename,omitempty"`
	CustomFilename *bool             `json:"customFilename,omitempty"`
	SaveDir        string            `json:"saveDir,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	Referer       string            `json:"referer,omitempty"`
	Connections   int               `json:"connections,omitempty"`
	SpeedLimit    int64             `json:"speedLimit,omitempty"`
	Source        string            `json:"source,omitempty"`
	AutoStart     *bool             `json:"autoStart,omitempty"`
	Type          TaskType          `json:"type,omitempty"`
	MimeType      string            `json:"mimeType,omitempty"`
	TotalSize     int64             `json:"totalSize,omitempty"`
}

type ProbeResult struct {
	URL                string           `json:"url"`
	FinalURL           string           `json:"finalUrl"`
	RedirectTainted    bool             `json:"redirectTainted,omitempty"`
	RedirectTaintLevel int              `json:"redirectTaintLevel,omitempty"`
	Type               TaskType         `json:"type"`
	Filename     string           `json:"filename"`
	TotalSize    int64            `json:"totalSize"`
	Resumable    bool             `json:"resumable"`
	ETag         string           `json:"etag,omitempty"`
	LastModified string           `json:"lastModified,omitempty"`
	MimeType     string           `json:"mimeType"`
	HLSVariants  []HLSVariantInfo `json:"hlsVariants,omitempty"`
	Error        string           `json:"error,omitempty"`
}

type Settings struct {
	DefaultSaveDir        string   `json:"defaultSaveDir"`
	MaxConcurrentTasks    int      `json:"maxConcurrentTasks"`
	DefaultConnections    int      `json:"defaultConnections"`
	HLSConcurrency        int      `json:"hlsConcurrency"`
	GlobalSpeedLimit      int64    `json:"globalSpeedLimit"`
	GlobalUploadLimit     int64    `json:"globalUploadLimit"`
	SeedRatioLimit        float64  `json:"seedRatioLimit"`
	StopSeedingOnComplete bool     `json:"stopSeedingOnComplete"`
	APIPort               int      `json:"apiPort"`
	APIToken              string   `json:"apiToken"`
	AllowedExtensionID    string   `json:"allowedExtensionId,omitempty"`
	BrowserTakeoverMode   string   `json:"browserTakeoverMode"` // "confirm" | "silent"
	ClipboardMonitor      bool     `json:"clipboardMonitor"`
	ClipboardExtensions   []string `json:"clipboardExtensions"`
	MinimizeToTray        bool     `json:"minimizeToTray"`
	Theme                 string   `json:"theme"` // "dark" | "light"
	ProxyURL              string   `json:"proxyUrl"`
	UserAgent             string   `json:"userAgent"`
	FFmpegPath            string   `json:"ffmpegPath"`
	AutoCategorize        bool     `json:"autoCategorize"`
	SoundOnComplete       bool     `json:"soundOnComplete"`
}

func (s Settings) Clone() Settings {
	cp := s
	if s.ClipboardExtensions != nil {
		cp.ClipboardExtensions = make([]string, len(s.ClipboardExtensions))
		copy(cp.ClipboardExtensions, s.ClipboardExtensions)
	}
	return cp
}

type GlobalStats struct {
	DownloadSpeed  int64 `json:"downloadSpeed"`
	UploadSpeed    int64 `json:"uploadSpeed"`
	ActiveCount    int   `json:"activeCount"`
	QueuedCount    int   `json:"queuedCount"`
	CompletedCount int   `json:"completedCount"`
	TotalCount     int   `json:"totalCount"`
	Timestamp      int64 `json:"timestamp"`
}

type IncomingPrompt struct {
	PromptID string         `json:"promptId"`
	Request  AddTaskRequest `json:"request"`
	Source   string         `json:"source"`
}

type SystemInfo struct {
	AppVersion       string `json:"appVersion"`
	DataDir          string `json:"dataDir"`
	FFmpegAvailable  bool   `json:"ffmpegAvailable"`
	FFmpegPath       string `json:"ffmpegPath"`
	APIPort          int    `json:"apiPort"`
	APIRunning       bool   `json:"apiRunning"`
	APIError         string `json:"apiError,omitempty"`
	NativeHostReady      bool   `json:"nativeHostReady"`
	EffectiveExtensionID string `json:"effectiveExtensionId,omitempty"`
	ExecutablePath       string `json:"executablePath"`
	ExtensionDir     string `json:"extensionDir"`
}
