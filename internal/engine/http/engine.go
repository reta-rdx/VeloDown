package httpengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"velodown/internal/engine"
	"velodown/internal/model"
	"velodown/internal/util"
)

const (
	minSegmentSize  int64 = 512 * 1024  // 512 KB minimum chunk for multi-connection split
	minStealSize    int64 = 1024 * 1024 // 1 MB remaining threshold before work-stealing
	readBufferSize        = 64 * 1024   // 64 KB per read
	maxRetries            = 5
	minChunkProgress      int64 = 16 * 1024        // progress below 16 KB counts toward micro-chunk livelock cap
	maxTinyChunks               = 20               // max consecutive <16 KB chunks/disconnects before failing tarpit
	maxHLSMagicSniffBytes int64 = 16 * 1024 * 1024 // never magic-sniff #EXTM3U on resources larger than HLS maxPlaylistBytes (R17-06)
)

// ErrServerIgnoredRange is returned when a ranged GET receives HTTP 200 OK instead of 206.
var ErrServerIgnoredRange = errors.New("server ignored Range header on ranged download (returned 200 OK)")

// ErrResourceModified is returned when a resumed download detects that the remote file changed
// (ETag / If-Range / Content-Range total mismatch) so stale partial data is never silently corrupted (R11-02).
var ErrResourceModified = errors.New("remote file changed since pause (ETag or size mismatch)")

// errShortPartialChunk signals a server-capped 206 Partial Content response that delivered all
// promised bytes up to Content-Range end and should continue immediately from the next offset (R12-02).
var errShortPartialChunk = errors.New("short 206 partial chunk completed")

// DetectedHLSError is returned when HTTP probing discovers that the target is an HLS m3u8 stream
// so the manager can seamlessly hand off the task to the HLS engine.
type DetectedHLSError struct {
	FinalURL           string
	RedirectTainted    bool
	RedirectTaintLevel int
	Filename           string
	MimeType           string
	MagicSniffed       bool
}

type skipHLSMagicDetectKey struct{}

// WithSkipHLSMagicDetect instructs HTTP Probe/Download not to promote a non-.m3u8 URL to HLS
// solely based on #EXTM3U magic bytes (used after HLS validation rejects a non-HLS file) (R16-01).
func WithSkipHLSMagicDetect(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipHLSMagicDetectKey{}, true)
}

func shouldSkipHLSMagicDetect(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(skipHLSMagicDetectKey{}).(bool)
	return v
}

// isEXTM3UMagicSnippet checks whether the leading bytes contain a standalone "#EXTM3U" header line
// terminated by CR or LF, avoiding false positives on "#EXTM3U_..." or prose text (R16-01).
func isEXTM3UMagicSnippet(data []byte) bool {
	s := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	s = strings.TrimLeft(s, " \t\r\n")
	if !strings.HasPrefix(s, "#EXTM3U") {
		return false
	}
	rest := s[len("#EXTM3U"):]
	for i := 0; i < len(rest); i++ {
		if rest[i] == '\r' || rest[i] == '\n' {
			return true
		}
		if rest[i] != ' ' && rest[i] != '\t' {
			return false
		}
	}
	return false
}

// isNonPlaylistDisposition reports whether an explicit Content-Disposition filename carries a
// non-playlist extension (e.g. .txt, .md, .sh) that should not be hijacked into HLS via magic bytes.
func isNonPlaylistDisposition(hasDispositionName bool, filename string) bool {
	if !hasDispositionName {
		return false
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	switch ext {
	case "", ".m3u8", ".m3u", ".php", ".asp", ".aspx", ".jsp", ".cgi", ".do", ".action":
		return false
	default:
		return true
	}
}

func (e *DetectedHLSError) Error() string {
	return "target resolved to HLS playlist"
}

type ProgressUpdate struct {
	TotalSize       int64
	Downloaded      int64
	Speed           int64
	ETA             int64
	ActiveConns     int
	Resumable          bool
	ValidatorsResolved bool
	ETag               string
	LastModified       string
	FinalURL           string
	RedirectTainted    bool
	RedirectTaintLevel int
	Filename           string
	SaveDir         string
	FilePath        string
	MimeType        string
	Segments        []model.Segment
}

type Callbacks struct {
	OnProgress func(update ProgressUpdate)
	OnPersist  func(update ProgressUpdate)
}

type Engine struct {
	mu            sync.RWMutex
	client        *http.Client
	proxyURL      string
	defaultUA     string
	globalLimiter *engine.SpeedLimiter
}

func New(proxyURL, defaultUA string, globalLimiter *engine.SpeedLimiter) *Engine {
	proxyURL = strings.TrimSpace(proxyURL)
	return &Engine{
		client:        NewHTTPClient(proxyURL),
		proxyURL:      proxyURL,
		defaultUA:     defaultUA,
		globalLimiter: globalLimiter,
	}
}

func (e *Engine) UpdateConfig(proxyURL, defaultUA string) {
	proxyURL = strings.TrimSpace(proxyURL)
	e.mu.Lock()
	var oldClient *http.Client
	if e.client == nil || e.proxyURL != proxyURL {
		oldClient = e.client
		e.client = NewHTTPClient(proxyURL)
		e.proxyURL = proxyURL
	}
	e.defaultUA = defaultUA
	e.mu.Unlock()
	if oldClient != nil {
		oldClient.CloseIdleConnections()
	}
}

func (e *Engine) getConfig() (*http.Client, string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.client, e.defaultUA
}

// Probe inspects a URL via HEAD (with GET bytes=0-0 fallback) to resolve filename,
// content length, range support, final URL, and MIME type.
func (e *Engine) Probe(ctx context.Context, rawURL string, headers map[string]string) (*model.ProbeResult, error) {
	res := &model.ProbeResult{
		URL:       rawURL,
		FinalURL:  rawURL,
		Type:      model.TaskTypeHTTP,
		TotalSize: -1,
	}

	probeCtx, cancel := context.WithTimeout(WithOriginURL(ctx, rawURL), 20*time.Second)
	defer cancel()

	client, defaultUA := e.getConfig()

	// Step 1: Try HEAD
	headReq, err := http.NewRequestWithContext(probeCtx, http.MethodHead, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	ApplyHeaders(headReq, headers, defaultUA)

	hasDispositionName := false
	if resp, err := client.Do(headReq); err != nil {
		if IsNonRetryableNetError(err) {
			return nil, fmt.Errorf("probe request failed: %w", err)
		}
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// Only adopt HEAD's FinalURL and redirect taint when HEAD succeeded (2xx); a non-2xx HEAD
			// (e.g. 403/405 on a GET-only presigned S3 redirect) leaves res.FinalURL == rawURL so Step-2
			// GET must still authenticate against Hop 0 cleanly (Self-Audit Defect 2A).
			if lvl := ResponseRedirectTaintLevel(resp); lvl > res.RedirectTaintLevel {
				res.RedirectTaintLevel = lvl
				res.RedirectTainted = true
			}
			if resp.Request != nil && resp.Request.URL != nil {
				res.FinalURL = resp.Request.URL.String()
			}
			res.MimeType = resp.Header.Get("Content-Type")
			cd := resp.Header.Get("Content-Disposition")
			if util.FilenameFromContentDisposition(cd) != "" {
				hasDispositionName = true
			}
			res.Filename = util.FilenameFromHeadersOrURL(cd, res.FinalURL, res.MimeType)
			if et := strings.TrimSpace(resp.Header.Get("ETag")); isStrongETag(et) {
				res.ETag = et
			}
			if lm := extractStrongLastModified(resp.Header); lm != "" {
				res.LastModified = lm
			}
			// Never short-circuit HEAD Content-Length: 0 or trust HEAD Accept-Ranges without a real GET Range probe:
			// gateways frequently advertise Accept-Ranges: bytes on HEAD while returning 200 OK on GET, or serve
			// #EXTM3U playlists under text/plain with Accept-Ranges: bytes (R3-04 / R9-03).
			if resp.ContentLength > 0 {
				res.TotalSize = resp.ContentLength
			}
		}
	}

	// Step 2: Lightweight ranged GET to verify real 206 Range support, true total size, and #EXTM3U magic bytes.
	if util.DetectTaskType(res.FinalURL, res.MimeType, false) != model.TaskTypeHLS {
		baseTaintLevel := res.RedirectTaintLevel
		doGetProbe := func(withRange bool) (*http.Response, []byte, int, int, error) {
			getReq, gerr := http.NewRequestWithContext(probeCtx, http.MethodGet, res.FinalURL, nil)
			if gerr != nil {
				return nil, nil, 0, baseTaintLevel, gerr
			}
			ApplyHeaders(getReq, ScopeHeadersForRedirectLevel(rawURL, res.FinalURL, baseTaintLevel, headers), defaultUA)
			if withRange {
				getReq.Header.Set("Range", "bytes=0-15")
			}
			r, derr := client.Do(getReq)
			if derr != nil {
				return nil, nil, 0, baseTaintLevel, derr
			}
			hopLevel := baseTaintLevel
			if lvl := ResponseRedirectTaintLevel(r); lvl > hopLevel {
				hopLevel = lvl
			}
			snip := make([]byte, 256)
			readN, _ := io.ReadAtLeast(r.Body, snip, 16)
			_ = r.Body.Close()
			return r, snip, readN, hopLevel, nil
		}

		resp, snippet, n, getTaintLevel, err := doGetProbe(true)
		if err != nil {
			return nil, fmt.Errorf("probe request failed: %w", err)
		}

		// Handle 0-byte resources (Content-Range: bytes */0) and tiny (<16B) files whose server
		// rejects bytes=0-15 with 416 Content-Range: bytes */N (R9-03).
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			if total, ok := parseContentRangeTotal(resp.Header.Get("Content-Range")); ok {
				if resp.Request != nil && resp.Request.URL != nil {
					res.FinalURL = resp.Request.URL.String()
				}
				res.RedirectTaintLevel = getTaintLevel
				res.RedirectTainted = getTaintLevel > 0
				res.TotalSize = total
				res.Resumable = false
				if dispName := util.FilenameFromContentDisposition(resp.Header.Get("Content-Disposition")); dispName != "" && !hasDispositionName {
					res.Filename = dispName
				} else if res.Filename == "" {
					res.Filename = util.FilenameFromHeadersOrURL("", res.FinalURL, res.MimeType)
				}
				return res, nil
			}
		}

		// Fallback to a plain GET without Range when a server rejects Range with 416 (no Content-Range) or 501 (R11-07).
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable || resp.StatusCode == http.StatusNotImplemented {
			resp2, snippet2, n2, getTaintLevel2, err2 := doGetProbe(false)
			if err2 == nil {
				resp, snippet, n, getTaintLevel = resp2, snippet2, n2, getTaintLevel2
			}
		}

		if resp.Request != nil && resp.Request.URL != nil {
			res.FinalURL = resp.Request.URL.String()
		}
		res.RedirectTaintLevel = getTaintLevel
		res.RedirectTainted = getTaintLevel > 0

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("server returned HTTP %d %s", resp.StatusCode, resp.Status)
		}
		if getCT := strings.TrimSpace(resp.Header.Get("Content-Type")); getCT != "" {
			headLower := strings.ToLower(strings.TrimSpace(res.MimeType))
			if headLower == "" || strings.HasPrefix(headLower, "application/octet-stream") || strings.HasPrefix(headLower, "text/plain") {
				res.MimeType = getCT
			}
		}
		// Prefer GET Content-Disposition / redirected FinalURL / MIME inference whenever HEAD
		// did not provide an explicit Content-Disposition filename (R11-07 / R12-01).
		cd := resp.Header.Get("Content-Disposition")
		if dispName := util.FilenameFromContentDisposition(cd); dispName != "" && !hasDispositionName {
			res.Filename = dispName
			hasDispositionName = true
		} else if !hasDispositionName || res.Filename == "" || res.Filename == "download" {
			if candidate := util.FilenameFromHeadersOrURL(cd, res.FinalURL, res.MimeType); candidate != "" {
				res.Filename = candidate
			}
		}
		// Replace HEAD validators with GET's authoritative validators so stale HEAD ETag/LastModified never linger.
		res.ETag = ""
		res.LastModified = ""
		if et := strings.TrimSpace(resp.Header.Get("ETag")); isStrongETag(et) {
			res.ETag = et
		}
		if lm := extractStrongLastModified(resp.Header); lm != "" {
			res.LastModified = lm
		}

		if resp.StatusCode == http.StatusPartialContent {
			if total, ok := parseContentRangeTotal(resp.Header.Get("Content-Range")); ok && total > 0 {
				res.TotalSize = total
				res.Resumable = true
			} else {
				res.TotalSize = -1
				res.Resumable = false
			}
		} else if resp.StatusCode == http.StatusNoContent {
			res.TotalSize = 0
			res.Resumable = false
		} else {
			if resp.ContentLength >= 0 {
				res.TotalSize = resp.ContentLength
			} else {
				res.TotalSize = -1
			}
			// Server returned non-206 2xx to Range request -> does not support byte ranges
			res.Resumable = false
		}

		if n > 0 &&
			(res.TotalSize < 0 || res.TotalSize <= maxHLSMagicSniffBytes) &&
			!shouldSkipHLSMagicDetect(ctx) &&
			!isNonPlaylistDisposition(hasDispositionName, res.Filename) &&
			isEXTM3UMagicSnippet(snippet[:n]) {
			res.Type = model.TaskTypeHLS
		}
	}

	if res.Filename == "" {
		res.Filename = util.FilenameFromHeadersOrURL("", res.FinalURL, res.MimeType)
	}
	if util.DetectTaskType(res.FinalURL, res.MimeType, false) == model.TaskTypeHLS {
		res.Type = model.TaskTypeHLS
	}
	return res, nil
}

func isStrongETag(etag string) bool {
	et := strings.TrimSpace(etag)
	return et != "" && !strings.HasPrefix(et, "W/") && !strings.HasPrefix(et, "w/")
}

// extractStrongLastModified follows RFC 9110 §8.8.2.2: a Last-Modified HTTP-date is only a
// strong validator for If-Range when the response Date is at least 2 seconds later than Last-Modified
// (preventing false mismatches on dynamic servers that emit Last-Modified == time.Now()).
func extractStrongLastModified(h http.Header) string {
	lm := strings.TrimSpace(h.Get("Last-Modified"))
	if lm == "" {
		return ""
	}
	lmTime, err := http.ParseTime(lm)
	if err != nil {
		return ""
	}
	dateStr := strings.TrimSpace(h.Get("Date"))
	if dateStr == "" {
		return ""
	}
	dateTime, err := http.ParseTime(dateStr)
	if err != nil {
		return ""
	}
	if dateTime.Sub(lmTime) < 2*time.Second {
		return ""
	}
	return lm
}

func parseContentRange(header string) (start, end, total int64, ok bool) {
	return ParseContentRange(header)
}

func parseContentRangeTotal(header string) (int64, bool) {
	return ParseContentRangeTotal(header)
}

func validateResumableSegments(segs []model.Segment, totalSize, diskSize int64) bool {
	if len(segs) == 0 || totalSize <= 0 {
		return false
	}
	sorted := make([]model.Segment, len(segs))
	copy(sorted, segs)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start != sorted[j].Start {
			return sorted[i].Start < sorted[j].Start
		}
		return sorted[i].End < sorted[j].End
	})
	if sorted[0].Start != 0 || sorted[len(sorted)-1].End != totalSize-1 {
		return false
	}
	for i, s := range sorted {
		if s.Start < 0 || s.End < s.Start || s.End >= totalSize || s.Downloaded < 0 {
			return false
		}
		if i > 0 && s.Start != sorted[i-1].End+1 {
			return false
		}
		segLen := s.End - s.Start + 1
		if s.Downloaded > segLen {
			return false
		}
		if s.Downloaded > 0 && s.Start+s.Downloaded > diskSize {
			return false
		}
	}
	return true
}

type segState struct {
	model.Segment
	reservedEnd int64 // highest exclusive byte offset currently reserved by an in-flight write
	active      bool
	lastBytes   int64
}

// Download runs (or resumes) an HTTP/HTTPS download task using dynamic multi-segment work stealing.
func (e *Engine) Download(ctx context.Context, task *model.Task, taskLimiter *engine.SpeedLimiter, cb Callbacks) error {
	targetURL := task.FinalURL
	if targetURL == "" {
		targetURL = task.URL
	}

	originURL := task.URL
	if originURL == "" {
		originURL = targetURL
	}
	ctx = WithOriginURL(ctx, originURL)

	// Probe if metadata not yet resolved (fresh task) or FinalURL was cleared on retry to refresh signed redirects (R6-02).
	totalSize := task.TotalSize
	resumable := task.Resumable
	etag := task.ETag
	lastModified := task.LastModified
	validatorsResolved := false
	finalURL := targetURL
	redirectTaintLevel := EffectiveTaintLevel(task.RedirectTainted, task.RedirectTaintLevel)
	if task.FinalURL == "" {
		redirectTaintLevel = RedirectTaintNone
	}
	filename := task.Filename
	mimeType := task.MimeType
	savedSegments := task.Segments

	if len(savedSegments) == 0 || totalSize < 0 || task.FinalURL == "" {
		prevTotalSize := totalSize
		prevETag := etag
		prevLastModified := lastModified
		// Scope headers when re-probing a previously redirected FinalURL (AUD-04 / R14-06)
		probeHeaders := ScopeHeadersForRedirectLevel(task.URL, targetURL, redirectTaintLevel, task.Headers)
		probe, err := e.Probe(ctx, targetURL, probeHeaders)
		if err != nil {
			return err
		}
		if pLvl := EffectiveTaintLevel(probe.RedirectTainted, probe.RedirectTaintLevel); pLvl > redirectTaintLevel {
			redirectTaintLevel = pLvl
		}
		if probe.Type == model.TaskTypeHLS {
			return &DetectedHLSError{
				FinalURL:           probe.FinalURL,
				RedirectTainted:    redirectTaintLevel > 0,
				RedirectTaintLevel: redirectTaintLevel,
				Filename:           probe.Filename,
				MimeType:           probe.MimeType,
				MagicSniffed:       util.DetectTaskType(probe.FinalURL, probe.MimeType, false) != model.TaskTypeHLS,
			}
		}
		finalURL = probe.FinalURL
		totalSize = probe.TotalSize
		resumable = probe.Resumable
		etag = probe.ETag
		lastModified = probe.LastModified
		validatorsResolved = true
		if mimeType == "" {
			mimeType = probe.MimeType
		}
		// Update URL-guessed filename with server-resolved probe.Filename when user did not supply
		// a custom filename and no part file has been claimed yet (R12-01).
		if probe.Filename != "" && ((!task.CustomFilename && task.FilePath == "") || filename == "" || filename == "download") {
			filename = probe.Filename
		}
		etagChanged := isStrongETag(prevETag) && isStrongETag(probe.ETag) && prevETag != probe.ETag
		lmChanged := prevLastModified != "" && probe.LastModified != "" && prevLastModified != probe.LastModified
		if len(savedSegments) > 0 && (!resumable || totalSize <= 0 || etagChanged || lmChanged || (prevTotalSize > 0 && totalSize != prevTotalSize)) {
			savedSegments = nil
		}
	}

	// Abort before creating directories, claiming .vdlpart files, or finalizing 0-byte targets
	// if the task was canceled/trashed/retried while Probe() was finishing (R17-03).
	if err := ctx.Err(); err != nil {
		return err
	}

	saveDir := task.SaveDir
	// Deferred AutoCategorize: when the task was created without a custom SaveDir and has not yet
	// claimed a file on disk, route into <BaseSaveDir>/<category> using the probe-resolved filename.
	if task.FilePath == "" && task.AutoCategorize && strings.TrimSpace(task.BaseSaveDir) != "" {
		if cat := util.DetectCategory(filename, model.TaskTypeHTTP); cat != "" {
			saveDir = filepath.Join(task.BaseSaveDir, cat)
		}
	}

	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		return fmt.Errorf("create save dir: %w", err)
	}

	// Atomically claim a unique .vdlpart for fresh tasks without a pre-assigned safe FilePath (AUD-06 / R9-04c)
	filePath := task.FilePath
	if filePath != "" && !util.IsSafeSubPath(saveDir, filePath) {
		filePath = ""
		savedSegments = nil
	}
	var partPath string
	var partFile *os.File
	canResumeExisting := false

	if filePath != "" {
		partPath = filePath + ".vdlpart"
		if len(savedSegments) > 0 && resumable {
			if st, err := os.Stat(partPath); err == nil && validateResumableSegments(savedSegments, totalSize, st.Size()) {
				canResumeExisting = true
			} else {
				savedSegments = nil
			}
		}
	}

	// Handle confirmed 0-byte resources cleanly without triggering 416 Range errors (AUD-14)
	if totalSize == 0 {
		var err error
		if filePath == "" {
			filePath, filename, partFile, err = util.CreateUniquePartFile(saveDir, filename)
			if err != nil {
				return fmt.Errorf("create empty part file: %w", err)
			}
			partPath = filePath + ".vdlpart"
		} else {
			partPath = filePath + ".vdlpart"
			partFile, err = os.OpenFile(partPath, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
			if err != nil {
				return fmt.Errorf("create empty part file: %w", err)
			}
		}
		_ = partFile.Sync()
		_ = partFile.Close()
		if err := ctx.Err(); err != nil {
			_ = os.Remove(partPath)
			return err
		}
		if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
			_ = os.Remove(partPath)
			return err
		}
		var ferr error
		filePath, filename, ferr = util.FinalizePartFileNoReplace(partPath, filePath)
		if ferr != nil {
			_ = os.Remove(partPath)
			return fmt.Errorf("finalize empty file: %w", ferr)
		}
		_ = util.WriteMarkOfTheWeb(filePath, finalURL, task.Referer)
		doneSnap := ProgressUpdate{
			TotalSize:          0,
			Downloaded:         0,
			Speed:              0,
			ETA:                0,
			ActiveConns:        0,
			Resumable:          false,
			ValidatorsResolved: validatorsResolved,
			ETag:               etag,
			LastModified:       lastModified,
			FinalURL:           finalURL,
			RedirectTainted:    redirectTaintLevel > 0,
			RedirectTaintLevel: redirectTaintLevel,
			Filename:           filename,
			SaveDir:            saveDir,
			FilePath:           filePath,
			MimeType:           mimeType,
		}
		if cb.OnProgress != nil {
			cb.OnProgress(doneSnap)
		}
		if cb.OnPersist != nil {
			cb.OnPersist(doneSnap)
		}
		return nil
	}

	claimedFreshPart := false
	if filePath == "" {
		var err error
		filePath, filename, partFile, err = util.CreateUniquePartFile(saveDir, filename)
		if err != nil {
			return fmt.Errorf("claim part file: %w", err)
		}
		partPath = filePath + ".vdlpart"
		claimedFreshPart = true
	} else if partFile == nil {
		flags := os.O_CREATE | os.O_RDWR
		if !canResumeExisting {
			flags |= os.O_TRUNC
		}
		var err error
		partFile, err = os.OpenFile(partPath, flags, 0o644)
		if err != nil {
			return fmt.Errorf("open part file: %w", err)
		}
	}
	partClosed := false
	closePart := func() {
		if !partClosed {
			partClosed = true
			_ = partFile.Close()
		}
	}
	defer closePart()

	// If a fresh download (never resuming an existing .vdlpart) encounters a server that
	// ignores Range on GET (e.g. dynamic proxy dropping Range under concurrency), fall back
	// once cleanly to single-stream mode without releasing the .vdlpart lock (R9-03 / R10-07).
	fallbackAttempted := false
runTransfer:
	// Initialize or restore segments
	var segs []*segState

	conns := task.Connections
	if conns < 1 {
		conns = 1
	}
	if conns > 32 {
		conns = 32
	}

	if canResumeExisting {
		for _, s := range savedSegments {
			st := &segState{
				Segment:     s,
				reservedEnd: s.Start + s.Downloaded,
			}
			if st.End >= 0 && st.Downloaded >= st.Length() {
				st.Done = true
			}
			segs = append(segs, st)
		}
	} else {
		if resumable && totalSize >= minSegmentSize*2 && conns > 1 {
			maxSegs := int(totalSize / minSegmentSize)
			if maxSegs < 1 {
				maxSegs = 1
			}
			numSegs := conns
			if numSegs > maxSegs {
				numSegs = maxSegs
			}
			chunk := totalSize / int64(numSegs)
			for i := 0; i < numSegs; i++ {
				start := int64(i) * chunk
				end := start + chunk - 1
				if i == numSegs-1 {
					end = totalSize - 1
				}
				segs = append(segs, &segState{
					Segment: model.Segment{
						Index: i,
						Start: start,
						End:   end,
					},
					reservedEnd: start,
				})
			}
		} else {
			end := int64(-1)
			if totalSize > 0 {
				end = totalSize - 1
			}
			segs = append(segs, &segState{
				Segment: model.Segment{
					Index: 0,
					Start: 0,
					End:   end,
				},
				reservedEnd: 0,
			})
			conns = 1
		}
	}

	// Mark fresh multi-segment files sparse on NTFS before sizing so high-offset writes never stall
	// zero-filling gigabytes synchronously, and fail explicitly on ENOSPC/disk errors.
	if !canResumeExisting && totalSize > 0 {
		util.SetSparseFile(partFile)
		if terr := partFile.Truncate(totalSize); terr != nil {
			if claimedFreshPart {
				closePart()
				_ = os.Remove(partPath)
			}
			return fmt.Errorf("allocate part file: %w", terr)
		}
	}

	var segMu sync.Mutex
	var activeWorkers int32
	var fatalErr error
	var errOnce sync.Once

	dlCtx, dlCancel := context.WithCancel(ctx)
	defer dlCancel()

	setFatal := func(err error) {
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		errOnce.Do(func() {
			fatalErr = err
			dlCancel()
		})
	}

	// Pick an unassigned segment OR dynamically steal half of the slowest remaining segment.
	claimSegment := func() *segState {
		segMu.Lock()
		defer segMu.Unlock()

		// 1. Prefer any pending, unassigned segment
		for _, s := range segs {
			if !s.Done && !s.active {
				s.active = true
				return s
			}
		}

		// 2. Dynamic work stealing (only for resumable files with known totalSize)
		if !resumable || totalSize <= 0 {
			return nil
		}
		var best *segState
		var bestRem int64
		for _, s := range segs {
			if s.Done || !s.active || s.End < 0 {
				continue
			}
			floor := s.Start + s.Downloaded
			if s.reservedEnd > floor {
				floor = s.reservedEnd
			}
			rem := s.End - floor + 1
			if rem >= minStealSize*2 && rem > bestRem {
				bestRem = rem
				best = s
			}
		}
		if best == nil {
			return nil
		}

		floor := best.Start + best.Downloaded
		if best.reservedEnd > floor {
			floor = best.reservedEnd
		}
		mid := floor + (best.End-floor+1)/2
		if mid <= floor+readBufferSize || mid > best.End {
			return nil
		}
		oldEnd := best.End
		best.End = mid - 1

		stolen := &segState{
			Segment: model.Segment{
				Index: len(segs),
				Start: mid,
				End:   oldEnd,
			},
			reservedEnd: mid,
			active:      true,
		}
		segs = append(segs, stolen)
		return stolen
	}

	snapshot := func(elapsedSec float64) ProgressUpdate {
		segMu.Lock()
		defer segMu.Unlock()
		var downloaded int64
		var totalSpeed int64
		outSegs := make([]model.Segment, len(segs))
		for i, s := range segs {
			downloaded += s.Downloaded
			if elapsedSec > 0 {
				delta := s.Downloaded - s.lastBytes
				if delta < 0 {
					delta = 0
				}
				s.Speed = int64(float64(delta) / elapsedSec)
				s.lastBytes = s.Downloaded
			}
			totalSpeed += s.Speed
			outSegs[i] = s.Segment
		}
		var eta int64 = -1
		if totalSize > 0 && totalSpeed > 0 {
			rem := totalSize - downloaded
			if rem < 0 {
				rem = 0
			}
			eta = rem / totalSpeed
		}
		return ProgressUpdate{
			TotalSize:          totalSize,
			Downloaded:         downloaded,
			Speed:              totalSpeed,
			ETA:                eta,
			ActiveConns:        int(atomic.LoadInt32(&activeWorkers)),
			Resumable:          resumable,
			ValidatorsResolved: validatorsResolved,
			ETag:               etag,
			LastModified:       lastModified,
			FinalURL:           finalURL,
			RedirectTainted:    redirectTaintLevel > 0,
			RedirectTaintLevel: redirectTaintLevel,
			Filename:           filename,
			SaveDir:            saveDir,
			FilePath:           filePath,
			MimeType:           mimeType,
			Segments:           outSegs,
		}
	}

	// Emit initial snapshot immediately so UI shows resolved filename/size/segments
	if cb.OnProgress != nil {
		cb.OnProgress(snapshot(0))
	}
	claimedFreshPart = false

	// Progress & persistence ticker
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		progTicker := time.NewTicker(400 * time.Millisecond)
		persistTicker := time.NewTicker(2 * time.Second)
		defer progTicker.Stop()
		defer persistTicker.Stop()
		lastTick := time.Now()
		for {
			select {
			case <-dlCtx.Done():
				return
			case now := <-progTicker.C:
				dt := now.Sub(lastTick).Seconds()
				lastTick = now
				snap := snapshot(dt)
				if cb.OnProgress != nil {
					cb.OnProgress(snap)
				}
			case <-persistTicker.C:
				snap := snapshot(0)
				if cb.OnPersist != nil {
					cb.OnPersist(snap)
				}
			}
		}
	}()

	downloadSegment := func(seg *segState) error {
		defer func() {
			segMu.Lock()
			seg.active = false
			seg.Speed = 0
			segMu.Unlock()
		}()

		buf := make([]byte, readBufferSize)
		var lastErr error
		consecutiveFails := 0
		tinyChunks := 0

		for {
			if dlCtx.Err() != nil {
				return dlCtx.Err()
			}

			segMu.Lock()
			if (!resumable || seg.End < 0) && seg.Downloaded > 0 {
				// Non-resumable or unknown-length streams restart from byte 0 on retry; reset offset and truncate partFile (R7-01).
				if terr := partFile.Truncate(0); terr != nil {
					segMu.Unlock()
					return fmt.Errorf("write file: %w", terr)
				}
				seg.Downloaded = 0
				seg.reservedEnd = seg.Start
				seg.lastBytes = 0
			}
			curPos := seg.Start + seg.Downloaded
			endPos := seg.End
			if endPos >= 0 && curPos > endPos {
				seg.Done = true
				segMu.Unlock()
				return nil
			}
			segMu.Unlock()

			req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, finalURL, nil)
			if err != nil {
				return err
			}
			client, defaultUA := e.getConfig()
			ApplyHeaders(req, ScopeHeadersForRedirectLevel(task.URL, finalURL, redirectTaintLevel, task.Headers), defaultUA)
			ifRangeSent := false
			if resumable && endPos >= 0 {
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", curPos, endPos))
				// Guard ranged resume against silent corruption if the remote resource changed (R11-02).
				if canResumeExisting {
					if isStrongETag(etag) {
						req.Header.Set("If-Range", etag)
						ifRangeSent = true
					} else if lastModified != "" {
						req.Header.Set("If-Range", lastModified)
						ifRangeSent = true
					}
				}
			}

			resp, err := client.Do(req)
			if err != nil {
				lastErr = err
				if dlCtx.Err() != nil {
					return dlCtx.Err()
				}
				if IsNonRetryableNetError(err) {
					return lastErr
				}
				consecutiveFails++
				if consecutiveFails > maxRetries {
					return lastErr
				}
				_ = engine.BackoffSleep(dlCtx, consecutiveFails-1, 0)
				continue
			}

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				retryAfter, _ := engine.ParseRetryAfter(resp.Header)
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("HTTP %d %s", resp.StatusCode, resp.Status)
				// Non-retryable 3xx/4xx (except 408, 429) — prevents saving 302 HTML bodies on redirect loops (R11-03).
				if !engine.IsRetryableHTTPStatus(resp.StatusCode) {
					return lastErr
				}
				consecutiveFails++
				if consecutiveFails > maxRetries {
					return lastErr
				}
				_ = engine.BackoffSleep(dlCtx, consecutiveFails-1, retryAfter)
				continue
			}

			// If we requested a byte sub-range or resumed an existing .vdlpart and server returned 200 OK
			if resumable && endPos >= 0 && resp.StatusCode == http.StatusOK && (curPos > 0 || canResumeExisting || (totalSize > 0 && endPos < totalSize-1)) {
				_ = resp.Body.Close()
				if ifRangeSent && canResumeExisting {
					return ErrResourceModified
				}
				return ErrServerIgnoredRange
			}

			// Align single-stream 200 OK expected length AND resize partFile so a server returning
			// a smaller, larger, 0-byte, or chunked unknown-length body neither truncates nor leaves trailing zeros,
			// and unconditionally clear resumable since the server ignored Range (R14-17).
			if resp.StatusCode == http.StatusOK && curPos == 0 && (!resumable || (totalSize > 0 && endPos == totalSize-1)) {
				segMu.Lock()
				resumable = false
				if resp.ContentLength == 0 {
					totalSize = 0
					seg.End = -1
					seg.Downloaded = 0
					seg.Done = true
					segMu.Unlock()
					_ = resp.Body.Close()
					if terr := partFile.Truncate(0); terr != nil {
						return fmt.Errorf("write file: %w", terr)
					}
					return nil
				} else if resp.ContentLength > 0 && resp.ContentLength != totalSize {
					totalSize = resp.ContentLength
					seg.End = totalSize - 1
					endPos = seg.End
					segMu.Unlock()
					if terr := partFile.Truncate(totalSize); terr != nil {
						return fmt.Errorf("write file: %w", terr)
					}
				} else if resp.ContentLength < 0 {
					totalSize = -1
					seg.End = -1
					endPos = -1
					segMu.Unlock()
					if terr := partFile.Truncate(0); terr != nil {
						return fmt.Errorf("write file: %w", terr)
					}
				} else {
					segMu.Unlock()
				}
			}

			// Strictly validate 206 Partial Content byte offsets, total length, strong ETag, and Last-Modified (R11-02 / R14-17).
			crEnd := int64(-1)
			if resumable && endPos >= 0 && resp.StatusCode == http.StatusPartialContent {
				crStart, parsedEnd, crTotal, crOK := parseContentRange(resp.Header.Get("Content-Range"))
				if !crOK || crStart != curPos {
					_ = resp.Body.Close()
					return fmt.Errorf("invalid Content-Range %q (expected start %d)", resp.Header.Get("Content-Range"), curPos)
				}
				crEnd = parsedEnd
				if totalSize > 0 && crTotal > 0 && crTotal != totalSize {
					_ = resp.Body.Close()
					return ErrResourceModified
				}
				if respETag := strings.TrimSpace(resp.Header.Get("ETag")); isStrongETag(etag) && isStrongETag(respETag) && respETag != etag {
					_ = resp.Body.Close()
					return ErrResourceModified
				}
				if !isStrongETag(etag) && lastModified != "" {
					if respLM := strings.TrimSpace(resp.Header.Get("Last-Modified")); respLM != "" {
						if _, lmErr := http.ParseTime(respLM); lmErr == nil && respLM != lastModified {
							_ = resp.Body.Close()
							return ErrResourceModified
						}
					}
				}
			}

			// Stream response into file at exact offsets
			var wroteBytes int64
			streamErr := func() error {
				defer resp.Body.Close()
				for {
					n, rerr := resp.Body.Read(buf)
					if n > 0 {
						// Charge per-task limiter before global limiter so a throttled/canceled task
						// never consumes global tokens belonging to sibling downloads.
						if taskLimiter != nil {
							if werr := taskLimiter.WaitN(dlCtx, n); werr != nil {
								return werr
							}
						}
						if e.globalLimiter != nil {
							if werr := e.globalLimiter.WaitN(dlCtx, n); werr != nil {
								return werr
							}
						}

						segMu.Lock()
						writeOffset := seg.Start + seg.Downloaded
						toWrite := int64(n)
						reachedEnd := false
						if seg.End >= 0 {
							rem := seg.End - writeOffset + 1
							if rem <= 0 {
								seg.Done = true
								segMu.Unlock()
								return nil
							}
							if toWrite >= rem {
								toWrite = rem
								reachedEnd = true
							}
						}
						// Reserve this range before releasing lock so work-stealing can never overlap it
						if writeOffset+toWrite > seg.reservedEnd {
							seg.reservedEnd = writeOffset + toWrite
						}
						segMu.Unlock()

						if _, werr := partFile.WriteAt(buf[:toWrite], writeOffset); werr != nil {
							return fmt.Errorf("write file: %w", werr)
						}
						wroteBytes += toWrite

						segMu.Lock()
						seg.Downloaded += toWrite
						if reachedEnd || (seg.End >= 0 && seg.Start+seg.Downloaded > seg.End) {
							seg.Done = true
							segMu.Unlock()
							return nil
						}
						segMu.Unlock()
					}
					if rerr != nil {
						if errors.Is(rerr, io.EOF) {
							segMu.Lock()
							doneOffset := seg.Start + seg.Downloaded
							if seg.End < 0 || doneOffset > seg.End {
								seg.Done = true
								segMu.Unlock()
								return nil
							}
							segMu.Unlock()
							// Server legally capped this 206 chunk at crEnd < endPos and delivered all promised bytes (R12-02).
							if resp.StatusCode == http.StatusPartialContent && crEnd >= 0 && crEnd < endPos && doneOffset >= crEnd+1 {
								return errShortPartialChunk
							}
							return io.ErrUnexpectedEOF
						}
						return rerr
					}
				}
			}()

			if streamErr == nil {
				return nil
			}
			if dlCtx.Err() != nil {
				return dlCtx.Err()
			}
			// Continue seamlessly without backoff when a CDN caps individual 206 chunk lengths,
			// while capping consecutive micro-chunks (<16 KB) to defeat 1-byte 206 tarpit livelocks.
			if errors.Is(streamErr, errShortPartialChunk) {
				if wroteBytes < minChunkProgress {
					tinyChunks++
					if tinyChunks > maxTinyChunks {
						return fmt.Errorf("server delivered too many tiny partial chunks (%d bytes/chunk)", wroteBytes)
					}
				} else {
					tinyChunks = 0
				}
				consecutiveFails = 0
				continue
			}
			// Disk write errors shouldn't be retried
			if strings.HasPrefix(streamErr.Error(), "write file:") {
				return streamErr
			}
			lastErr = streamErr
			// Reset consecutive retry budget when the connection made real forward progress,
			// while bounding consecutive tiny-progress disconnects (use lock-safe endPos snapshot).
			if wroteBytes > 0 && resumable && endPos >= 0 {
				if wroteBytes < minChunkProgress {
					tinyChunks++
					if tinyChunks > maxTinyChunks {
						return fmt.Errorf("repeated tiny-progress disconnects (%d bytes): %w", wroteBytes, lastErr)
					}
				} else {
					tinyChunks = 0
				}
				consecutiveFails = 0
				_ = engine.BackoffSleep(dlCtx, 0, 0)
				continue
			}
			consecutiveFails++
			if consecutiveFails > maxRetries {
				return lastErr
			}
			_ = engine.BackoffSleep(dlCtx, consecutiveFails-1, 0)
		}
	}

	// Launch worker pool
	workerCount := conns
	if !resumable {
		workerCount = 1
	}

	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if dlCtx.Err() != nil {
					return
				}
				seg := claimSegment()
				if seg == nil {
					return
				}
				atomic.AddInt32(&activeWorkers, 1)
				err := downloadSegment(seg)
				atomic.AddInt32(&activeWorkers, -1)
				if err != nil {
					setFatal(err)
					return
				}
			}
		}()
	}

	wg.Wait()
	dlCancel()
	<-tickerDone

	// If a fresh download hit a server that ignored Range on GET, fall back once cleanly
	// by truncating the open .vdlpart in place (keeping the atomic filename reservation — R9-03 / R10-07).
	if ctx.Err() == nil && errors.Is(fatalErr, ErrServerIgnoredRange) && !canResumeExisting && !fallbackAttempted {
		fallbackAttempted = true
		resumable = false
		savedSegments = nil
		if terr := partFile.Truncate(0); terr != nil {
			return fmt.Errorf("reset part file: %w", terr)
		}
		goto runTransfer
	}

	// Flush final snapshot
	finalSnap := snapshot(0)
	if cb.OnPersist != nil {
		cb.OnPersist(finalSnap)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if fatalErr != nil {
		return fatalErr
	}

	// Verify all segments done
	segMu.Lock()
	var totalWritten int64
	for _, s := range segs {
		if !s.Done {
			segMu.Unlock()
			return fmt.Errorf("incomplete segment %d", s.Index)
		}
		totalWritten += s.Downloaded
	}
	segMu.Unlock()

	if totalSize > 0 && totalWritten != totalSize {
		return fmt.Errorf("size mismatch: expected %d bytes, got %d", totalSize, totalWritten)
	}
	if totalSize <= 0 {
		totalSize = totalWritten
	}

	// Ensure final file length matches exact totalWritten (eliminates trailing zero bytes if server
	// sent a shorter chunked/200 body after preallocation) before sync & close on Windows.
	if terr := partFile.Truncate(totalWritten); terr != nil {
		return fmt.Errorf("truncate finalized file: %w", terr)
	}
	_ = partFile.Sync()
	closePart()

	// Ensure parent exists & atomically finalize without overwriting any concurrent sibling file.
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return err
	}
	var ferr error
	filePath, filename, ferr = util.FinalizePartFileNoReplace(partPath, filePath)
	if ferr != nil {
		return fmt.Errorf("finalize file rename: %w", ferr)
	}
	_ = util.WriteMarkOfTheWeb(filePath, finalURL, task.Referer)

	finalSnap.FilePath = filePath
	finalSnap.Filename = filename
	finalSnap.SaveDir = saveDir
	finalSnap.TotalSize = totalSize
	finalSnap.Downloaded = totalSize
	finalSnap.Speed = 0
	finalSnap.ETA = 0
	finalSnap.ActiveConns = 0
	if cb.OnProgress != nil {
		cb.OnProgress(finalSnap)
	}
	if cb.OnPersist != nil {
		cb.OnPersist(finalSnap)
	}
	return nil
}
