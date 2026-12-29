//go:build windows

package clipboard

import (
	"context"
	"net/url"
	"path"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cfUnicodeText    = 13
	maxClipboardUTF16 = 16384
)

var (
	user32                     = windows.NewLazySystemDLL("user32.dll")
	kernel32                   = windows.NewLazySystemDLL("kernel32.dll")
	procGetClipboardSeqNum     = user32.NewProc("GetClipboardSequenceNumber")
	procOpenClipboard          = user32.NewProc("OpenClipboard")
	procCloseClipboard         = user32.NewProc("CloseClipboard")
	procGetClipboardData       = user32.NewProc("GetClipboardData")
	procIsClipboardFormatAvail = user32.NewProc("IsClipboardFormatAvailable")
	procGlobalLock             = kernel32.NewProc("GlobalLock")
	procGlobalUnlock           = kernel32.NewProc("GlobalUnlock")
	procGlobalSize             = kernel32.NewProc("GlobalSize")
	procRtlMoveMemory          = kernel32.NewProc("RtlMoveMemory")
)

type Watcher struct {
	mu           sync.RWMutex
	enabled      bool
	extensions   map[string]bool
	lastSeq      uint32
	lastText     string
	ignoredText  string
	ignoredUntil time.Time
	onDetected   func(urls []string)
}

func NewWatcher(enabled bool, extensions []string, onDetected func(urls []string)) *Watcher {
	w := &Watcher{
		enabled:    enabled,
		onDetected: onDetected,
		lastSeq:    getClipboardSequenceNumber(),
	}
	w.SetExtensions(extensions)
	return w
}

func (w *Watcher) SetEnabled(enabled bool) {
	w.mu.Lock()
	w.enabled = enabled
	if enabled {
		w.lastSeq = getClipboardSequenceNumber()
	}
	w.mu.Unlock()
}

// IgnoreText records text written to the clipboard by VeloDown itself (e.g. "Copy URL" button)
// in a dedicated field separate from lastText so concurrent pollOnce ticks cannot race and clobber it.
func (w *Watcher) IgnoreText(text string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return
	}
	w.mu.Lock()
	w.ignoredText = trimmed
	w.ignoredUntil = time.Now().Add(5 * time.Second)
	w.lastText = trimmed
	w.mu.Unlock()
}

func (w *Watcher) SetExtensions(exts []string) {
	m := make(map[string]bool, len(exts))
	for _, e := range exts {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		m[e] = true
	}
	w.mu.Lock()
	w.extensions = m
	w.mu.Unlock()
}

func (w *Watcher) Run(ctx context.Context) {
	ticker := time.NewTicker(550 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.pollOnce()
		}
	}
}

func (w *Watcher) pollOnce() {
	w.mu.RLock()
	enabled := w.enabled
	lastSeq := w.lastSeq
	w.mu.RUnlock()

	if !enabled {
		return
	}

	seq := getClipboardSequenceNumber()
	if seq == 0 || seq == lastSeq {
		return
	}

	text, ok, retryable := readClipboardText()
	w.mu.Lock()
	if !w.enabled {
		w.mu.Unlock()
		return
	}
	if retryable {
		// Transient clipboard lock contention: do not advance lastSeq so the next poll retries (AUD-13).
		w.mu.Unlock()
		return
	}
	w.lastSeq = seq
	if !ok {
		w.mu.Unlock()
		return
	}
	text = strings.TrimSpace(text)
	if text == "" || text == w.lastText || len(text) > 16384 {
		w.mu.Unlock()
		return
	}
	if w.ignoredText != "" && time.Now().Before(w.ignoredUntil) && text == w.ignoredText {
		w.lastText = text
		w.mu.Unlock()
		return
	}
	w.lastText = text
	exts := w.extensions
	cb := w.onDetected
	w.mu.Unlock()

	if cb == nil {
		return
	}
	if matched := extractDownloadableURLs(text, exts); len(matched) > 0 {
		cb(matched)
	}
}

func isASCIIHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func isASCIIBase32(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '2' && c <= '7')) {
			return false
		}
	}
	return len(s) > 0
}

func isValidClipboardMagnet(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "magnet") {
		return false
	}
	for k, vals := range u.Query() {
		if !strings.EqualFold(k, "xt") {
			continue
		}
		for _, xt := range vals {
			lx := strings.ToLower(strings.TrimSpace(xt))
			if strings.HasPrefix(lx, "urn:btih:") {
				hash := strings.TrimPrefix(lx, "urn:btih:")
				if (len(hash) == 40 && isASCIIHex(hash)) || (len(hash) == 32 && isASCIIBase32(hash)) {
					return true
				}
			} else if strings.HasPrefix(lx, "urn:btmh:1220") {
				hash := strings.TrimPrefix(lx, "urn:btmh:1220")
				if len(hash) == 64 && isASCIIHex(hash) {
					return true
				}
			}
		}
	}
	return false
}

func matchesDownloadExtension(urlPath string, exts map[string]bool) bool {
	base := strings.ToLower(path.Base(urlPath))
	if base == "" || base == "." || base == "/" {
		return false
	}
	ext := path.Ext(base)
	if ext == ".m3u8" || ext == ".torrent" || exts[ext] {
		return true
	}
	// Support configured multi-dot extensions such as .tar.gz, .tar.xz, .tar.bz2 (R15-08).
	for candidate := range exts {
		if strings.Count(candidate, ".") > 1 && len(base) > len(candidate) && strings.HasSuffix(base, candidate) {
			return true
		}
	}
	return false
}

func extractDownloadableURLs(text string, exts map[string]bool) []string {
	lines := strings.Split(text, "\n")
	var found []string
	seen := make(map[string]bool)

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.ContainsAny(line, " \t") || seen[line] {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "magnet:?") {
			if isValidClipboardMagnet(line) {
				seen[line] = true
				found = append(found, line)
			}
			continue
		}
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Host == "" {
			continue
		}
		if matchesDownloadExtension(u.Path, exts) {
			seen[line] = true
			found = append(found, line)
		}
	}
	return found
}

func getClipboardSequenceNumber() uint32 {
	r, _, _ := procGetClipboardSeqNum.Call()
	return uint32(r)
}

func readClipboardText() (text string, ok bool, retryable bool) {
	avail, _, _ := procIsClipboardFormatAvail.Call(cfUnicodeText)
	if avail == 0 {
		return "", false, false
	}
	// Windows clipboard lock ownership is strictly thread-affine: pin the OS thread across
	// OpenClipboard..CloseClipboard so goroutine migration can never orphan the system clipboard lock.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	r, _, _ := procOpenClipboard.Call(0)
	if r == 0 {
		return "", false, true
	}
	defer procCloseClipboard.Call()

	h, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		// OpenClipboard already succeeded, so a nil handle indicates delayed-render failure rather
		// than clipboard lock contention; advance lastSeq to avoid a 550ms infinite lock loop.
		return "", false, false
	}

	byteLen, _, _ := procGlobalSize.Call(h)
	if byteLen < 2 {
		return "", false, false
	}
	totalChars := int(byteLen / 2)
	// GlobalSize can exceed actual string length due to allocator padding; copy at most
	// maxClipboardUTF16+1 UTF-16 code units and reject ONLY if the NUL-terminated string exceeds maxClipboardUTF16.
	readChars := totalChars
	if readChars > maxClipboardUTF16+1 {
		readChars = maxClipboardUTF16 + 1
	}

	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		return "", false, true
	}
	defer procGlobalUnlock.Call(h)

	buf := make([]uint16, readChars)
	procRtlMoveMemory.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		ptr,
		uintptr(readChars*2),
	)
	runtime.KeepAlive(buf)

	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	if n > maxClipboardUTF16 || (n == readChars && totalChars > maxClipboardUTF16) {
		return "", false, false
	}
	return syscall.UTF16ToString(buf[:n]), true, false
}
