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
	"unicode/utf8"

	"velodown/internal/model"
)

var (
	invalidWinChars     = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
	wildcardRangeRe     = regexp.MustCompile(`\[(\d+)-(\d+)(?::(\d+))?\]`)
	chromeExtensionIDRe = regexp.MustCompile(`^[a-p]{32}$`)
	reservedNames       = map[string]bool{
		"CON": true, "PRN": true, "AUX": true, "NUL": true,
		"CONIN$": true, "CONOUT$": true, "CLOCK$": true,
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

// IsReservedWindowsName reports whether a filename (including multi-dot names such as
// "CON.tar.gz", names with trailing spaces before the dot like "CON .txt", console devices
// CONIN$/CONOUT$, or superscript COM¹..³/LPT¹..³) hits a Windows reserved DOS device name.
func IsReservedWindowsName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	stem := trimmed
	if idx := strings.IndexAny(stem, ".:"); idx >= 0 {
		stem = stem[:idx]
	}
	stem = strings.TrimRight(stem, " ")
	upper := strings.ToUpper(stem)
	if reservedNames[upper] {
		return true
	}
	switch upper {
	case "COM\u00b9", "COM\u00b2", "COM\u00b3",
		"LPT\u00b9", "LPT\u00b2", "LPT\u00b3":
		return true
	}
	return false
}

// NormalizeExtensionIDString validates and normalizes a Chrome/Edge extension ID (32 lowercase a-p chars).
func NormalizeExtensionIDString(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", fmt.Errorf("请先输入 Chrome/Edge 扩展程序 ID（在 chrome://extensions 页面可一键复制）")
	}
	lower := strings.ToLower(id)
	lower = strings.TrimPrefix(lower, "chrome-extension://")
	lower = strings.Trim(lower, "/")
	if !chromeExtensionIDRe.MatchString(lower) {
		return "", fmt.Errorf("扩展程序 ID 格式无效：应为 32 位小写字母（a-p），当前为 %q", id)
	}
	return lower, nil
}

// IsUnsafeFilenameRune reports whether r is a control character, Unicode BiDi override/isolate
// (RLO extension spoofing), zero-width character, or DEL/C1 control that must never appear in filenames.
func IsUnsafeFilenameRune(r rune) bool {
	if r < 0x20 || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
		return true
	}
	switch r {
	case 0x061C, // Arabic Letter Mark
		0x200B, 0x200C, 0x200D, 0x200E, 0x200F, // ZWSP/ZWNJ/ZWJ/LRM/RLM
		0x202A, 0x202B, 0x202C, 0x202D, 0x202E, // BiDi LRE/RLE/PDF/LRO/RLO
		0x2066, 0x2067, 0x2068, 0x2069, // BiDi Isolates LRI/RLI/FSI/PDI
		0xFEFF: // BOM / ZWNBSP
		return true
	}
	return false
}

func runeUTF16Units(r rune) int {
	if r > 0xFFFF {
		return 2
	}
	return 1
}

func stringFilenameMetrics(s string) (runes int, utf16Units int, utf8Bytes int) {
	for _, r := range s {
		runes++
		utf16Units += runeUTF16Units(r)
		utf8Bytes += utf8.RuneLen(r)
	}
	return runes, utf16Units, utf8Bytes
}

func takePrefixWithinBudget(s string, maxRunes, maxUTF16, maxBytes int) string {
	var rCount, u16Count, bCount int
	for idx, r := range s {
		ru16 := runeUTF16Units(r)
		rb := utf8.RuneLen(r)
		if rCount+1 > maxRunes || u16Count+ru16 > maxUTF16 || bCount+rb > maxBytes {
			return s[:idx]
		}
		rCount++
		u16Count += ru16
		bCount += rb
	}
	return s
}

// SanitizeFilename cleans illegal Windows/POSIX characters, BiDi spoofing runes, and trims whitespace/dots.
func SanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	// Strip any path components that could cause path traversal
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	// Strip BiDi overrides/isolates, zero-width chars, and control characters before char replacement.
	var cleaned strings.Builder
	cleaned.Grow(len(name))
	for _, r := range name {
		if IsUnsafeFilenameRune(r) {
			continue
		}
		cleaned.WriteRune(r)
	}
	name = cleaned.String()
	name = invalidWinChars.ReplaceAllString(name, "_")
	name = strings.TrimRight(name, ". ")
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "download"
	}
	if IsReservedWindowsName(name) {
		name = "_" + name
	}
	// Limit filename length strictly across ALL THREE filesystem limits simultaneously:
	// <= 180 runes, <= 200 UTF-16 code units (NTFS 255-unit cap with headroom for ".vdlpart" & " (9999)"),
	// and <= 200 UTF-8 bytes (POSIX 255-byte NAME_MAX with headroom) (R14-16).
	const (
		maxRunes = 179
		maxUTF16 = 200
		maxBytes = 200
	)
	rLen, u16Len, bLen := stringFilenameMetrics(name)
	if rLen > 180 || u16Len > maxUTF16 || bLen > maxBytes {
		ext := filepath.Ext(name)
		extR, extU16, extB := stringFilenameMetrics(ext)
		if extR > 32 || extU16 > 32 || extB > 32 {
			name = takePrefixWithinBudget(name, maxRunes, maxUTF16, maxBytes)
		} else {
			stem := strings.TrimSuffix(name, ext)
			keptStem := takePrefixWithinBudget(stem, maxRunes-extR, maxUTF16-extU16, maxBytes-extB)
			if keptStem == "" {
				name = takePrefixWithinBudget(name, maxRunes, maxUTF16, maxBytes)
			} else {
				name = keptStem + ext
			}
		}
		name = strings.TrimRight(name, ". ")
		if name == "" {
			name = "download"
		}
		if IsReservedWindowsName(name) {
			name = "_" + name
		}
	}
	return name
}

// indexASCIIFold finds the first byte index of an ASCII lowercase needle in s without changing
// UTF-8 byte lengths (preventing slice-bounds panic when Unicode runes expand under strings.ToLower).
func indexASCIIFold(s, lowerNeedle string) int {
	nLen := len(lowerNeedle)
	if nLen == 0 || len(s) < nLen {
		return -1
	}
	limit := len(s) - nLen
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < nLen; j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

// FilenameFromContentDisposition extracts a sanitized filename ONLY when the Content-Disposition
// header actually carries a filename or filename* parameter (returns "" for bare "attachment" / "inline").
func FilenameFromContentDisposition(contentDisposition string) string {
	if strings.TrimSpace(contentDisposition) == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(contentDisposition); err == nil {
		if fn := params["filename*"]; fn != "" {
			// RFC 5987 format: UTF-8''percent-encoded-name (PathUnescape preserves literal '+').
			if parts := strings.SplitN(fn, "''", 2); len(parts) == 2 {
				if dec, err := url.PathUnescape(parts[1]); err == nil && dec != "" {
					return SanitizeFilename(dec)
				}
			}
			return SanitizeFilename(fn)
		}
		if fn := params["filename"]; fn != "" {
			return SanitizeFilename(fn)
		}
	}
	// Fallback extraction for non-standard headers using byte-length-safe ASCII folding.
	// Check filename*= before filename= so RFC 5987 parameters on malformed headers are preserved.
	if idx := indexASCIIFold(contentDisposition, "filename*="); idx >= 0 {
		val := strings.TrimSpace(contentDisposition[idx+len("filename*="):])
		if semi := strings.IndexByte(val, ';'); semi >= 0 {
			val = val[:semi]
		}
		val = strings.Trim(val, `"' `)
		if val != "" {
			if parts := strings.SplitN(val, "''", 2); len(parts) == 2 {
				if dec, err := url.PathUnescape(parts[1]); err == nil && dec != "" {
					return SanitizeFilename(dec)
				}
			}
			return SanitizeFilename(val)
		}
	}
	if idx := indexASCIIFold(contentDisposition, "filename="); idx >= 0 {
		val := strings.TrimSpace(contentDisposition[idx+len("filename="):])
		if semi := strings.IndexByte(val, ';'); semi >= 0 {
			val = val[:semi]
		}
		val = strings.Trim(val, `"' `)
		if val != "" {
			return SanitizeFilename(val)
		}
	}
	return ""
}

func isDynamicScriptExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".php", ".asp", ".aspx", ".jsp", ".cgi", ".do", ".action":
		return true
	default:
		return false
	}
}

// FilenameFromHeadersOrURL extracts a clean filename from Content-Disposition or URL.
func FilenameFromHeadersOrURL(contentDisposition, rawURL, contentType string) string {
	if fn := FilenameFromContentDisposition(contentDisposition); fn != "" {
		return fn
	}

	if u, err := url.Parse(rawURL); err == nil {
		base := path.Base(u.Path)
		if base != "" && base != "/" && base != "." {
			cleaned := SanitizeFilename(base)
			curExt := filepath.Ext(cleaned)
			if contentType != "" {
				if mimeExt := ExtensionFromMime(contentType); mimeExt != "" {
					if curExt == "" {
						cleaned = SanitizeFilename(cleaned + mimeExt)
					} else if isDynamicScriptExt(curExt) {
						stem := strings.TrimRight(strings.TrimSuffix(cleaned, curExt), ". ")
						if stem == "" {
							stem = "download"
						}
						cleaned = SanitizeFilename(stem + mimeExt)
					}
				}
			}
			return cleaned
		}
	}

	ext := ExtensionFromMime(contentType)
	return "download" + ext
}

func isKnownHLSOutputExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".mp4", ".ts", ".mkv", ".mov", ".m4a", ".m4v", ".webm", ".aac", ".flv", ".avi":
		return true
	default:
		return false
	}
}

// StripKnownHLSExtension removes a trailing extension ONLY if it is a recognized media, playlist,
// or dynamic-script extension so dotted video titles (e.g. "Node.js Crash Course", ".NET 9 Guide")
// are never truncated at internal dots (R14-17).
func StripKnownHLSExtension(name string) (stem string, strippedExt string) {
	ext := filepath.Ext(name)
	lowerExt := strings.ToLower(ext)
	if lowerExt != "" && (lowerExt == ".m3u8" || lowerExt == ".m3u" || isKnownHLSOutputExt(lowerExt) || isDynamicScriptExt(lowerExt)) {
		s := strings.TrimRight(strings.TrimSuffix(name, ext), ". ")
		return s, lowerExt
	}
	return strings.TrimRight(name, ". "), ""
}

// NormalizeHLSFilename normalizes a candidate HLS filename consistently across AddTask,
// HLS Probe, and HTTP->HLS handoff without truncating dotted video titles.
func NormalizeHLSFilename(rawName, ffmpegPath string) string {
	name := SanitizeFilename(rawName)
	ext := strings.ToLower(filepath.Ext(name))
	if isKnownHLSOutputExt(ext) {
		candStem := strings.TrimRight(strings.TrimSuffix(name, ext), ". ")
		lowerCand := strings.ToLower(strings.TrimSpace(candStem))
		if lowerCand != "" && lowerCand != "index" && lowerCand != "playlist" && lowerCand != "master" && lowerCand != "download" {
			return name
		}
	}
	stem, _ := StripKnownHLSExtension(name)
	lowerStem := strings.ToLower(strings.TrimSpace(stem))
	if lowerStem == "" || lowerStem == "index" || lowerStem == "playlist" || lowerStem == "master" || lowerStem == "download" {
		stem = "video_" + RandomHex(3)
	}
	targetExt := ".ts"
	if strings.TrimSpace(ffmpegPath) != "" {
		targetExt = ".mp4"
	}
	return SanitizeFilename(stem + targetExt)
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
	if !pathExists(candidate) && !pathExists(candidate+".vdlpart") && !pathExists(candidate+".part") {
		return candidate, filename
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	for i := 1; i < 10000; i++ {
		nextName := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		nextPath := filepath.Join(dir, nextName)
		if !pathExists(nextPath) && !pathExists(nextPath+".vdlpart") && !pathExists(nextPath+".part") {
			return nextPath, nextName
		}
	}
	nextName := fmt.Sprintf("%s_%s%s", stem, RandomHex(3), ext)
	return filepath.Join(dir, nextName), nextName
}

// CreateUniquePartFile atomically reserves a non-colliding "<filePath>.vdlpart" using O_EXCL
// so concurrent downloads resolving to the same filename never open or overwrite the same file.
func CreateUniquePartFile(dir, filename string) (string, string, *os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", nil, fmt.Errorf("create save dir: %w", err)
	}
	filename = SanitizeFilename(filename)
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)

	tryClaim := func(name string) (string, *os.File, error) {
		candidate := filepath.Join(dir, name)
		if pathExists(candidate) || pathExists(candidate+".part") {
			return "", nil, os.ErrExist
		}
		f, err := os.OpenFile(candidate+".vdlpart", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
		if err != nil {
			return "", nil, err
		}
		return candidate, f, nil
	}

	if p, f, err := tryClaim(filename); err == nil {
		return p, filename, f, nil
	} else if !os.IsExist(err) {
		return "", "", nil, err
	}

	for i := 1; i < 10000; i++ {
		nextName := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if p, f, err := tryClaim(nextName); err == nil {
			return p, nextName, f, nil
		} else if !os.IsExist(err) {
			return "", "", nil, err
		}
	}
	fallbackName := fmt.Sprintf("%s_%s%s", stem, RandomHex(4), ext)
	p, f, err := tryClaim(fallbackName)
	if err != nil {
		return "", "", nil, err
	}
	return p, fallbackName, f, nil
}

// FinalizePartFileNoReplace atomically moves partPath to preferredPath without overwriting
// any existing file. If preferredPath was concurrently claimed, allocates a unique sibling name.
func FinalizePartFileNoReplace(partPath, preferredPath string) (string, string, error) {
	if err := RenameNoReplace(partPath, preferredPath); err == nil {
		return preferredPath, filepath.Base(preferredPath), nil
	} else if !os.IsExist(err) {
		return "", "", err
	}

	dir := filepath.Dir(preferredPath)
	base := filepath.Base(preferredPath)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 1; i < 10000; i++ {
		nextName := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		nextPath := filepath.Join(dir, nextName)
		if err := RenameNoReplace(partPath, nextPath); err == nil {
			return nextPath, nextName, nil
		} else if !os.IsExist(err) {
			return "", "", err
		}
	}
	fallbackName := fmt.Sprintf("%s_%s%s", stem, RandomHex(4), ext)
	fallbackPath := filepath.Join(dir, fallbackName)
	if err := RenameNoReplace(partPath, fallbackPath); err != nil {
		return "", "", err
	}
	return fallbackPath, fallbackName, nil
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func normalizeReadlinkTarget(linkTarget string) string {
	switch {
	case strings.HasPrefix(linkTarget, `\??\UNC\`):
		return `\\` + linkTarget[8:]
	case strings.HasPrefix(linkTarget, `\\?\UNC\`):
		return `\\` + linkTarget[8:]
	case strings.HasPrefix(linkTarget, `\??\`) && len(linkTarget) >= 6 && linkTarget[5] == ':':
		return linkTarget[4:]
	case strings.HasPrefix(linkTarget, `\\?\`) && len(linkTarget) >= 6 && linkTarget[5] == ':':
		return linkTarget[4:]
	case strings.HasPrefix(linkTarget, `\??\`):
		// Preserve non-drive NT device targets (e.g. \??\Volume{...}\) in Win32 extended form
		// so filepath.VolumeName/IsAbs treat them as distinct external volumes and fail closed.
		return `\\?\` + linkTarget[4:]
	default:
		return linkTarget
	}
}

func resolvePathStrict(p string, depth int) (string, bool) {
	if depth > 32 {
		return "", false
	}
	if p == "" {
		return "", false
	}
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	root := vol
	if len(rest) > 0 && (rest[0] == '/' || rest[0] == '\\') {
		root += string(filepath.Separator)
		rest = rest[1:]
	}
	if root == "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", false
		}
		return resolvePathStrict(abs, depth+1)
	}

	comps := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '/' || r == '\\'
	})

	cur := root
	for i, comp := range comps {
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, comp)
		fi, lerr := os.Lstat(next)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				// Remaining components do not exist on disk yet; join and clean lexically onto resolved prefix.
				tail := append([]string{cur}, comps[i:]...)
				return filepath.Clean(filepath.Join(tail...)), true
			}
			return "", false
		}

		// Explicitly resolve BOTH symlinks (ModeSymlink) and Windows NTFS directory junctions (ModeIrregular)
		// via os.Readlink because Go 1.23+ filepath.EvalSymlinks does not follow ModeIrregular mount points.
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			linkTarget, rerr := os.Readlink(next)
			if rerr != nil {
				// Allow non-surrogate reparse directories (e.g. cloud placeholders where IsDir() is true
				// and Readlink fails), while failing closed on unreadable non-dir reparse points / broken links.
				if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
					cur = next
					continue
				}
				return "", false
			}
			linkTarget = normalizeReadlinkTarget(linkTarget)
			var target string
			if filepath.IsAbs(linkTarget) {
				target = linkTarget
			} else if filepath.VolumeName(linkTarget) != "" {
				// Windows drive-relative path (e.g. "C:foo" / "D:secret") -> fail closed.
				return "", false
			} else if len(linkTarget) > 0 && (linkTarget[0] == '/' || linkTarget[0] == '\\') {
				// Windows root-relative path (e.g. "\Windows\System32") -> anchor to next's volume.
				curVol := filepath.VolumeName(next)
				if curVol == "" {
					return "", false
				}
				target = curVol + linkTarget
			} else {
				target = cur + string(filepath.Separator) + linkTarget
			}
			if i+1 < len(comps) {
				target = target + string(filepath.Separator) + strings.Join(comps[i+1:], string(filepath.Separator))
			}
			return resolvePathStrict(target, depth+1)
		}

		cur = next
	}
	return filepath.Clean(cur), true
}

// IsSafeSubPath returns true iff targetPath resolves strictly inside baseDir
// (never empty, never equal to baseDir, never escaping via "..", live symlinks, dangling symlinks,
// or another volume).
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
	if !lexicalStrictSubPath(absBase, absTarget) {
		return false
	}
	realBase, ok1 := resolvePathStrict(absBase, 0)
	realTarget, ok2 := resolvePathStrict(absTarget, 0)
	if !ok1 || !ok2 {
		return false
	}
	return lexicalStrictSubPath(realBase, realTarget)
}

func lexicalStrictSubPath(absBase, absTarget string) bool {
	if !strings.EqualFold(filepath.VolumeName(absBase), filepath.VolumeName(absTarget)) {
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

func hasSupportedBatchScheme(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "magnet:?")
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
		if hasSupportedBatchScheme(u) {
			seen[u] = true
			out = append(out, u)
		}
	}

	const maxCandidateOps = 10000
	totalOps := 0

	for _, line := range lines {
		if len(out) >= maxTotal || totalOps >= maxCandidateOps {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || len(line) > 8192 {
			continue
		}
		// Never apply numeric [start-end] wildcard expansion to magnet:? URIs, whose dn= display
		// names commonly contain episode ranges like "[01-12]" (R17-02).
		if strings.HasPrefix(strings.ToLower(line), "magnet:?") {
			totalOps++
			add(line)
			continue
		}
		m := wildcardRangeRe.FindStringSubmatchIndex(line)
		if m == nil {
			totalOps++
			add(line)
			continue
		}
		// Reject wildcard expansion upfront if the line prefix does not begin with a supported
		// http:// or https:// scheme so non-URL wildcards like "[0-999999999999]" never spin CPU (R14-02).
		prefix := line[:m[0]]
		if !hasSupportedBatchScheme(prefix) {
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
			totalOps++
			add(line)
			continue
		}
		padWidth := 0
		if len(startStr) > 1 && strings.HasPrefix(startStr, "0") {
			padWidth = len(startStr)
			if padWidth > 20 {
				// Prevent multi-GB string allocations on pathological zero-padded ranges (e.g. millions of leading '0's).
				continue
			}
		}
		suffix := line[m[1]:]
		for v, iters := startVal, 0; iters < maxTotal && len(out) < maxTotal && totalOps < maxCandidateOps; iters++ {
			totalOps++
			var numStr string
			if padWidth > 0 {
				numStr = fmt.Sprintf("%0*d", padWidth, v)
			} else {
				numStr = strconv.Itoa(v)
			}
			add(prefix + numStr + suffix)
			// Guard against signed int overflow when endVal is near math.MaxInt (R14-02).
			if v > endVal-step {
				break
			}
			v += step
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

// NormalizeProxyURL validates and normalizes an optional proxy URL.
// Empty input returns ("", nil). Scheme-less "host:port" inputs default to "http://host:port".
// Only http, https, socks5, and socks5h schemes with a non-empty host and valid port are accepted.
func NormalizeProxyURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("代理地址不能包含空白或换行字符")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("代理地址格式无效：%w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", fmt.Errorf("不支持的代理协议 %q（仅支持 http / https / socks5 / socks5h）", u.Scheme)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return "", fmt.Errorf("代理地址缺少有效主机名")
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("代理端口 %q 无效（应为 1–65535）", portStr)
		}
	}
	u.Scheme = scheme
	return u.String(), nil
}
