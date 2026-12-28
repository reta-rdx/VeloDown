package util

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"velodown/internal/model"
)

var (
	invalidWinChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
	wildcardRangeRe = regexp.MustCompile(`\[(\d+)-(\d+)(?::(\d+))?\]`)
	reservedNames   = map[string]bool{
		"CON": true, "PRN": true, "AUX": true, "NUL": true,
		"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
		"COM6": true, "COM7": true, "COM8": true, "COM9": true,
		"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
		"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	}
)

func RandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func NewTaskID() string {
	return RandomHex(8)
}

// SanitizeFilename cleans illegal Windows/POSIX characters and trims whitespace/dots.
func SanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	// Strip any path components that could cause path traversal
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	if decoded, err := url.QueryUnescape(name); err == nil && decoded != "" {
		name = decoded
	}
	name = invalidWinChars.ReplaceAllString(name, "_")
	name = strings.TrimRight(name, ". ")
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "download"
	}
	base := strings.TrimSuffix(name, filepath.Ext(name))
	if reservedNames[strings.ToUpper(base)] {
		name = "_" + name
	}
	// Limit filename length safely (runes)
	runes := []rune(name)
	if len(runes) > 180 {
		ext := filepath.Ext(name)
		extRunes := []rune(ext)
		keep := 180 - len(extRunes)
		if keep < 16 {
			keep = 16
		}
		name = string(runes[:keep]) + ext
	}
	return name
}

// FilenameFromHeadersOrURL extracts a clean filename from Content-Disposition or URL.
func FilenameFromHeadersOrURL(contentDisposition, rawURL, contentType string) string {
	if contentDisposition != "" {
		if _, params, err := mime.ParseMediaType(contentDisposition); err == nil {
			if fn := params["filename*"]; fn != "" {
				// RFC 5987 format: UTF-8''encoded-name
				if parts := strings.SplitN(fn, "''", 2); len(parts) == 2 {
					if dec, err := url.QueryUnescape(parts[1]); err == nil && dec != "" {
						return SanitizeFilename(dec)
					}
				}
				return SanitizeFilename(fn)
			}
			if fn := params["filename"]; fn != "" {
				return SanitizeFilename(fn)
			}
		}
		// Fallback regex-like extraction for non-standard headers
		lower := strings.ToLower(contentDisposition)
		if idx := strings.Index(lower, "filename="); idx >= 0 {
			val := strings.TrimSpace(contentDisposition[idx+len("filename="):])
			if semi := strings.Index(val, ";"); semi >= 0 {
				val = val[:semi]
			}
			val = strings.Trim(val, `"' `)
			if val != "" {
				return SanitizeFilename(val)
			}
		}
	}

	if u, err := url.Parse(rawURL); err == nil {
		base := path.Base(u.Path)
		if base != "" && base != "/" && base != "." {
			cleaned := SanitizeFilename(base)
			if filepath.Ext(cleaned) == "" && contentType != "" {
				if ext := ExtensionFromMime(contentType); ext != "" {
					cleaned += ext
				}
			}
			return cleaned
		}
	}

	ext := ExtensionFromMime(contentType)
	return "download" + ext
}

func ExtensionFromMime(ct string) string {
	if ct == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mt = strings.TrimSpace(strings.Split(ct, ";")[0])
	}
	mt = strings.ToLower(mt)
	switch mt {
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/x-flv":
		return ".flv"
	case "video/x-matroska":
		return ".mkv"
	case "application/vnd.apple.mpegurl", "application/x-mpegurl":
		return ".m3u8"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4":
		return ".m4a"
	case "application/zip":
		return ".zip"
	case "application/x-7z-compressed":
		return ".7z"
	case "application/x-rar-compressed", "application/vnd.rar":
		return ".rar"
	case "application/gzip":
		return ".gz"
	case "application/pdf":
		return ".pdf"
	case "application/x-msdownload", "application/vnd.microsoft.portable-executable":
		return ".exe"
	case "application/x-msi":
		return ".msi"
	case "application/x-bittorrent":
		return ".torrent"
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	}
	return ""
}

// UniqueFilePath ensures we do not overwrite existing completed files (creates "name (1).ext").
func UniqueFilePath(dir, filename string) (string, string) {
	filename = SanitizeFilename(filename)
	candidate := filepath.Join(dir, filename)
	if !pathExists(candidate) && !pathExists(candidate+".vdlpart") {
		return candidate, filename
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	for i := 1; i < 10000; i++ {
		nextName := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		nextPath := filepath.Join(dir, nextName)
		if !pathExists(nextPath) && !pathExists(nextPath+".vdlpart") {
			return nextPath, nextName
		}
	}
	nextName := fmt.Sprintf("%s_%s%s", stem, RandomHex(3), ext)
	return filepath.Join(dir, nextName), nextName
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// IsSafeSubPath returns true iff targetPath resolves strictly inside baseDir
// (never empty, never equal to baseDir, never escaping via "..", never on another volume).
func IsSafeSubPath(baseDir, targetPath string) bool {
	baseDir = strings.TrimSpace(baseDir)
	targetPath = strings.TrimSpace(targetPath)
	if baseDir == "" || targetPath == "" {
		return false
	}
	absBase, err1 := filepath.Abs(filepath.Clean(baseDir))
	absTarget, err2 := filepath.Abs(filepath.Clean(targetPath))
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// DetectTaskType inspects URL, MIME type, or torrent payload to classify the download engine.
func DetectTaskType(rawURL, mimeType string, hasTorrentData bool) model.TaskType {
	if hasTorrentData {
		return model.TaskTypeBT
	}
	trimmed := strings.TrimSpace(rawURL)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "magnet:") {
		return model.TaskTypeBT
	}
	if strings.Contains(strings.ToLower(mimeType), "mpegurl") {
		return model.TaskTypeHLS
	}
	if u, err := url.Parse(trimmed); err == nil {
		p := strings.ToLower(u.Path)
		if strings.HasSuffix(p, ".m3u8") || strings.HasSuffix(p, ".m3u") {
			return model.TaskTypeHLS
		}
		if strings.HasSuffix(p, ".torrent") && (u.Scheme == "" || u.Scheme == "file") {
			return model.TaskTypeBT
		}
	}
	if strings.Contains(lower, ".m3u8?") || strings.HasSuffix(lower, ".m3u8") {
		return model.TaskTypeHLS
	}
	return model.TaskTypeHTTP
}

// DetectCategory classifies a filename into a display/folder category.
func DetectCategory(filename string, taskType model.TaskType) string {
	if taskType == model.TaskTypeHLS {
		return "video"
	}
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".webm", ".ts", ".m4v", ".m3u8":
		return "video"
	case ".mp3", ".flac", ".wav", ".aac", ".m4a", ".ogg", ".opus", ".wma":
		return "audio"
	case ".zip", ".rar", ".7z", ".tar", ".gz", ".bz2", ".xz", ".tgz", ".zst", ".iso":
		return "archive"
	case ".exe", ".msi", ".dmg", ".pkg", ".deb", ".rpm", ".apk", ".appimage", ".msix":
		return "software"
	case ".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".txt", ".md", ".epub", ".csv":
		return "document"
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".svg", ".ico", ".psd", ".raw":
		return "image"
	default:
		return "other"
	}
}

// ExpandBatchURLs expands multi-line text and wildcard numeric ranges such as
// "https://example.com/file_[001-010].jpg" or "https://example.com/p_[1-5:2].png".
func ExpandBatchURLs(input string) []string {
	lines := strings.Split(input, "\n")
	var out []string
	seen := make(map[string]bool)
	const maxTotal = 500

	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] || len(out) >= maxTotal {
			return
		}
		lower := strings.ToLower(u)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "magnet:?") {
			seen[u] = true
			out = append(out, u)
		}
	}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := wildcardRangeRe.FindStringSubmatchIndex(line)
		if m == nil {
			add(line)
			continue
		}
		startStr := line[m[2]:m[3]]
		endStr := line[m[4]:m[5]]
		step := 1
		if m[6] >= 0 && m[7] >= 0 {
			if s, err := strconv.Atoi(line[m[6]:m[7]]); err == nil && s > 0 {
				step = s
			}
		}
		startVal, err1 := strconv.Atoi(startStr)
		endVal, err2 := strconv.Atoi(endStr)
		if err1 != nil || err2 != nil || endVal < startVal {
			add(line)
			continue
		}
		padWidth := 0
		if len(startStr) > 1 && strings.HasPrefix(startStr, "0") {
			padWidth = len(startStr)
		}
		prefix := line[:m[0]]
		suffix := line[m[1]:]
		for v := startVal; v <= endVal && len(out) < maxTotal; v += step {
			var numStr string
			if padWidth > 0 {
				numStr = fmt.Sprintf("%0*d", padWidth, v)
			} else {
				numStr = strconv.Itoa(v)
			}
			add(prefix + numStr + suffix)
		}
	}
	return out
}

// ParseMagnetDisplayName extracts the dn= parameter from a magnet URI if present.
func ParseMagnetDisplayName(magnetURI string) string {
	u, err := url.Parse(magnetURI)
	if err != nil {
		return "Magnet Download"
	}
	if dn := u.Query().Get("dn"); dn != "" {
		return SanitizeFilename(dn)
	}
	if xt := u.Query().Get("xt"); xt != "" {
		parts := strings.Split(xt, ":")
		if len(parts) > 0 {
			last := parts[len(parts)-1]
			if len(last) > 12 {
				last = last[:12]
			}
			return "Magnet_" + last
		}
	}
	return "Magnet Download"
}
