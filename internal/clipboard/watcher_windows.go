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
	mu         sync.RWMutex
	enabled    bool
	extensions map[string]bool
	lastSeq    uint32
	lastText   string
	onDetected func(urls []string)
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

	text, ok := readClipboardText()
	w.mu.Lock()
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
		if strings.HasPrefix(lower, "magnet:?xt=") {
			seen[line] = true
			found = append(found, line)
			continue
		}
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Host == "" {
			continue
		}
		ext := strings.ToLower(path.Ext(u.Path))
		if ext == ".m3u8" || ext == ".torrent" || exts[ext] {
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

func readClipboardText() (string, bool) {
	avail, _, _ := procIsClipboardFormatAvail.Call(cfUnicodeText)
	if avail == 0 {
		return "", false
	}
	r, _, _ := procOpenClipboard.Call(0)
	if r == 0 {
		return "", false
	}
	defer procCloseClipboard.Call()

	h, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", false
	}

	byteLen, _, _ := procGlobalSize.Call(h)
	if byteLen < 2 {
		return "", false
	}
	maxChars := int(byteLen / 2)
	if maxChars > maxClipboardUTF16 {
		maxChars = maxClipboardUTF16
	}
	if maxChars <= 0 {
		return "", false
	}

	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		return "", false
	}
	defer procGlobalUnlock.Call(h)

	// Copy bounded UTF-16 bytes from the HGLOBAL block into a Go-owned slice via RtlMoveMemory,
	// avoiding both out-of-bounds reads past GlobalSize and uintptr->unsafe.Pointer misuse.
	buf := make([]uint16, maxChars)
	procRtlMoveMemory.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		ptr,
		uintptr(maxChars*2),
	)
	runtime.KeepAlive(buf)

	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	return syscall.UTF16ToString(buf[:n]), true
}
