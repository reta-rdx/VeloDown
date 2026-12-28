package httpengine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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
)

type ProgressUpdate struct {
	TotalSize   int64
	Downloaded  int64
	Speed       int64
	ETA         int64
	ActiveConns int
	Resumable   bool
	FinalURL    string
	Filename    string
	FilePath    string
	MimeType    string
	Segments    []model.Segment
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
	defer e.mu.Unlock()
	if e.client == nil || e.proxyURL != proxyURL {
		e.client = NewHTTPClient(proxyURL)
		e.proxyURL = proxyURL
	}
	e.defaultUA = defaultUA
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

	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	client, defaultUA := e.getConfig()

	// Step 1: Try HEAD
	headReq, err := http.NewRequestWithContext(probeCtx, http.MethodHead, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	ApplyHeaders(headReq, headers, defaultUA)

	needRangeProbe := true
	if resp, err := client.Do(headReq); err == nil {
		_ = resp.Body.Close()
		if resp.Request != nil && resp.Request.URL != nil {
			res.FinalURL = resp.Request.URL.String()
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			res.MimeType = resp.Header.Get("Content-Type")
			res.Filename = util.FilenameFromHeadersOrURL(resp.Header.Get("Content-Disposition"), res.FinalURL, res.MimeType)
			if resp.ContentLength > 0 {
				res.TotalSize = resp.ContentLength
			}
			if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes") && res.TotalSize > 0 {
				res.Resumable = true
				needRangeProbe = false
			}
		}
	}

	// Step 2: Range GET 0-0 to verify range support & real total size when HEAD was insufficient
	if needRangeProbe {
		getReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, res.FinalURL, nil)
		if err != nil {
			return res, err
		}
		ApplyHeaders(getReq, ScopeHeadersForRedirect(rawURL, res.FinalURL, headers), defaultUA)
		getReq.Header.Set("Range", "bytes=0-0")

		resp, err := client.Do(getReq)
		if err != nil {
			return nil, fmt.Errorf("probe request failed: %w", err)
		}
		// Read tiny snippet (for HLS sniff) and close immediately
		snippet := make([]byte, 256)
		n, _ := io.ReadAtLeast(resp.Body, snippet, 1)
		_ = resp.Body.Close()

		if resp.Request != nil && resp.Request.URL != nil {
			res.FinalURL = resp.Request.URL.String()
		}
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("server returned HTTP %d %s", resp.StatusCode, resp.Status)
		}
		if res.MimeType == "" {
			res.MimeType = resp.Header.Get("Content-Type")
		}
		if res.Filename == "" || res.Filename == "download" {
			res.Filename = util.FilenameFromHeadersOrURL(resp.Header.Get("Content-Disposition"), res.FinalURL, res.MimeType)
		}

		if resp.StatusCode == http.StatusPartialContent {
			if total, ok := parseContentRangeTotal(resp.Header.Get("Content-Range")); ok && total > 0 {
				res.TotalSize = total
				res.Resumable = true
			}
		} else if resp.StatusCode == http.StatusOK {
			if resp.ContentLength > 0 {
				res.TotalSize = resp.ContentLength
			}
			// Server returned 200 to Range request -> does not support byte ranges
			res.Resumable = false
		}

		if n > 0 && strings.HasPrefix(strings.TrimSpace(string(snippet[:n])), "#EXTM3U") {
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

func parseContentRangeTotal(header string) (int64, bool) {
	// Format: "bytes 0-0/123456" or "bytes 0-0/*"
	idx := strings.LastIndex(header, "/")
	if idx < 0 {
		return -1, false
	}
	totalStr := strings.TrimSpace(header[idx+1:])
	if totalStr == "*" || totalStr == "" {
		return -1, false
	}
	total, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil {
		return -1, false
	}
	return total, true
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

	// Probe if metadata not yet resolved (fresh task)
	totalSize := task.TotalSize
	resumable := task.Resumable
	finalURL := targetURL
	filename := task.Filename
	mimeType := task.MimeType

	if len(task.Segments) == 0 || totalSize <= 0 {
		probe, err := e.Probe(ctx, targetURL, task.Headers)
		if err != nil {
			return err
		}
		finalURL = probe.FinalURL
		totalSize = probe.TotalSize
		resumable = probe.Resumable
		if mimeType == "" {
			mimeType = probe.MimeType
		}
		if filename == "" || filename == "download" {
			filename = probe.Filename
		}
	}

	if err := os.MkdirAll(task.SaveDir, 0o755); err != nil {
		return fmt.Errorf("create save dir: %w", err)
	}

	filePath := task.FilePath
	if filePath == "" {
		var uniqueName string
		filePath, uniqueName = util.UniqueFilePath(task.SaveDir, filename)
		filename = uniqueName
	}
	partPath := filePath + ".vdlpart"

	// Initialize or restore segments
	var segs []*segState
	canResumeExisting := false
	if len(task.Segments) > 0 && resumable {
		if _, err := os.Stat(partPath); err == nil {
			canResumeExisting = true
		}
	}

	conns := task.Connections
	if conns < 1 {
		conns = 1
	}
	if conns > 32 {
		conns = 32
	}

	if canResumeExisting {
		for _, s := range task.Segments {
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
		// Remove stale part file if starting fresh
		_ = os.Remove(partPath)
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

	// Open part file for concurrent random-access WriteAt
	partFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("open part file: %w", err)
	}
	partClosed := false
	closePart := func() {
		if !partClosed {
			partClosed = true
			_ = partFile.Close()
		}
	}
	defer closePart()

	// Pre-allocate target file size when known and fresh (prevents fragmentation)
	if !canResumeExisting && totalSize > 0 {
		_ = partFile.Truncate(totalSize)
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
			TotalSize:   totalSize,
			Downloaded:  downloaded,
			Speed:       totalSpeed,
			ETA:         eta,
			ActiveConns: int(atomic.LoadInt32(&activeWorkers)),
			Resumable:   resumable,
			FinalURL:    finalURL,
			Filename:    filename,
			FilePath:    filePath,
			MimeType:    mimeType,
			Segments:    outSegs,
		}
	}

	// Emit initial snapshot immediately so UI shows resolved filename/size/segments
	if cb.OnProgress != nil {
		cb.OnProgress(snapshot(0))
	}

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

		for attempt := 0; attempt <= maxRetries; attempt++ {
			if dlCtx.Err() != nil {
				return dlCtx.Err()
			}

			segMu.Lock()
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
			ApplyHeaders(req, ScopeHeadersForRedirect(task.URL, finalURL, task.Headers), defaultUA)
			if resumable && endPos >= 0 {
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", curPos, endPos))
			}

			resp, err := client.Do(req)
			if err != nil {
				lastErr = err
				if dlCtx.Err() != nil {
					return dlCtx.Err()
				}
				backoffSleep(dlCtx, attempt)
				continue
			}

			if resp.StatusCode >= 400 {
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("HTTP %d %s", resp.StatusCode, resp.Status)
				// Non-retryable 4xx (except 408, 429)
				if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429 {
					return lastErr
				}
				backoffSleep(dlCtx, attempt)
				continue
			}

			// If we requested a range > 0 and server ignored Range (returned 200 OK)
			if resumable && curPos > 0 && resp.StatusCode == http.StatusOK {
				_ = resp.Body.Close()
				return fmt.Errorf("server ignored Range header on resume (returned 200 OK)")
			}

			// Stream response into file at exact offsets
			streamErr := func() error {
				defer resp.Body.Close()
				for {
					n, rerr := resp.Body.Read(buf)
					if n > 0 {
						if e.globalLimiter != nil {
							if werr := e.globalLimiter.WaitN(dlCtx, n); werr != nil {
								return werr
							}
						}
						if taskLimiter != nil {
							if werr := taskLimiter.WaitN(dlCtx, n); werr != nil {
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
							if seg.End < 0 || seg.Start+seg.Downloaded > seg.End {
								seg.Done = true
								segMu.Unlock()
								return nil
							}
							segMu.Unlock()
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
			// Disk write errors shouldn't be retried
			if strings.HasPrefix(streamErr.Error(), "write file:") {
				return streamErr
			}
			lastErr = streamErr
			backoffSleep(dlCtx, attempt)
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("download segment failed")
		}
		return lastErr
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

	// Sync & close before renaming on Windows
	_ = partFile.Sync()
	closePart()

	// Ensure parent exists & handle rename cleanly
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(filePath)
	if err := os.Rename(partPath, filePath); err != nil {
		return fmt.Errorf("finalize file rename: %w", err)
	}
	_ = util.WriteMarkOfTheWeb(filePath, finalURL, task.Referer)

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

func backoffSleep(ctx context.Context, attempt int) {
	delay := time.Duration(1<<uint(attempt)) * 500 * time.Millisecond
	if delay > 8*time.Second {
		delay = 8 * time.Second
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
