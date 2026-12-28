package config

import (
	"os"
	"os/exec"
	"path/filepath"

	"velodown/internal/model"
	"velodown/internal/util"
)

const DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"

func DefaultDataDir() string {
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		return filepath.Join(cfgDir, "VeloDown")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".velodown")
}

func DefaultDownloadDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "."
	}
	return filepath.Join(home, "Downloads", "VeloDown")
}

func DetectFFmpeg() string {
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return ""
}

func DefaultSettings() model.Settings {
	return model.Settings{
		DefaultSaveDir:        DefaultDownloadDir(),
		MaxConcurrentTasks:    5,
		DefaultConnections:    16,
		HLSConcurrency:        8,
		GlobalSpeedLimit:      0,
		GlobalUploadLimit:     0,
		SeedRatioLimit:        0,
		StopSeedingOnComplete: true,
		APIPort:               16888,
		APIToken:              util.RandomHex(16),
		BrowserTakeoverMode:   "confirm",
		ClipboardMonitor:      true,
		ClipboardExtensions: []string{
			".zip", ".rar", ".7z", ".tar", ".gz", ".iso",
			".exe", ".msi", ".apk", ".dmg",
			".mp4", ".mkv", ".webm", ".flv", ".mov", ".m3u8",
			".mp3", ".flac", ".wav", ".m4a",
			".pdf", ".epub", ".torrent",
		},
		MinimizeToTray:  true,
		Theme:           "dark",
		ProxyURL:        "",
		UserAgent:       DefaultUserAgent,
		FFmpegPath:      DetectFFmpeg(),
		AutoCategorize:  false,
		SoundOnComplete: true,
	}
}

// Normalize clamps user-provided settings into safe bounds and preserves defaults.
func Normalize(s model.Settings) model.Settings {
	def := DefaultSettings()
	if s.DefaultSaveDir == "" {
		s.DefaultSaveDir = def.DefaultSaveDir
	}
	if s.MaxConcurrentTasks < 1 {
		s.MaxConcurrentTasks = 1
	} else if s.MaxConcurrentTasks > 20 {
		s.MaxConcurrentTasks = 20
	}
	if s.DefaultConnections < 1 {
		s.DefaultConnections = 1
	} else if s.DefaultConnections > 32 {
		s.DefaultConnections = 32
	}
	if s.HLSConcurrency < 1 {
		s.HLSConcurrency = 1
	} else if s.HLSConcurrency > 32 {
		s.HLSConcurrency = 32
	}
	if s.GlobalSpeedLimit < 0 {
		s.GlobalSpeedLimit = 0
	}
	if s.GlobalUploadLimit < 0 {
		s.GlobalUploadLimit = 0
	}
	if s.APIPort < 1024 || s.APIPort > 65535 {
		s.APIPort = def.APIPort
	}
	if s.APIToken == "" {
		s.APIToken = def.APIToken
	}
	if s.BrowserTakeoverMode != "confirm" && s.BrowserTakeoverMode != "silent" {
		s.BrowserTakeoverMode = "confirm"
	}
	if len(s.ClipboardExtensions) == 0 {
		s.ClipboardExtensions = def.ClipboardExtensions
	}
	if s.Theme != "dark" && s.Theme != "light" {
		s.Theme = "dark"
	}
	if s.UserAgent == "" {
		s.UserAgent = def.UserAgent
	}
	if s.FFmpegPath == "" {
		s.FFmpegPath = DetectFFmpeg()
	}
	return s
}
