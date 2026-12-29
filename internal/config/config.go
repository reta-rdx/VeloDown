package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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
	s.DefaultSaveDir = strings.TrimSpace(s.DefaultSaveDir)
	s.APIToken = strings.TrimSpace(s.APIToken)
	s.UserAgent = strings.TrimSpace(s.UserAgent)
	s.FFmpegPath = strings.TrimSpace(s.FFmpegPath)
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
	if s.SeedRatioLimit < 0 {
		s.SeedRatioLimit = 0
	}
	if normProxy, err := util.NormalizeProxyURL(s.ProxyURL); err == nil {
		s.ProxyURL = normProxy
	} else {
		s.ProxyURL = ""
	}
	if s.APIPort < 1024 || s.APIPort > 65535 {
		s.APIPort = def.APIPort
	}
	if s.APIToken == "" {
		s.APIToken = def.APIToken
	}
	if strings.TrimSpace(s.AllowedExtensionID) != "" {
		if normExt, err := util.NormalizeExtensionIDString(s.AllowedExtensionID); err == nil {
			s.AllowedExtensionID = normExt
		} else {
			s.AllowedExtensionID = ""
		}
	} else {
		s.AllowedExtensionID = ""
	}
	if s.BrowserTakeoverMode != "confirm" && s.BrowserTakeoverMode != "silent" {
		s.BrowserTakeoverMode = "confirm"
	}
	// Only populate default clipboard extensions when nil (uninitialized); preserve an explicit
	// non-nil empty slice []string{} when the user wants magnet/m3u8-only clipboard monitoring (R14-20).
	if s.ClipboardExtensions == nil {
		s.ClipboardExtensions = def.ClipboardExtensions
	} else {
		cleanExts := make([]string, 0, len(s.ClipboardExtensions))
		seenExt := make(map[string]struct{}, len(s.ClipboardExtensions))
		for _, rawExt := range s.ClipboardExtensions {
			e := strings.ToLower(strings.TrimSpace(rawExt))
			e = strings.TrimLeft(e, "*.")
			if e == "" {
				continue
			}
			e = "." + e
			if _, dup := seenExt[e]; !dup {
				seenExt[e] = struct{}{}
				cleanExts = append(cleanExts, e)
			}
		}
		s.ClipboardExtensions = cleanExts
	}
	if s.Theme != "dark" && s.Theme != "light" {
		s.Theme = "dark"
	}
	if s.UserAgent == "" {
		s.UserAgent = def.UserAgent
	}
	// Auto-detect ffmpeg in PATH whenever FFmpegPath is blank, honoring the Settings UI contract (R14-18).
	if s.FFmpegPath == "" {
		s.FFmpegPath = def.FFmpegPath
	}
	return s
}
