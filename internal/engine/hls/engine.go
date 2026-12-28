package hlsengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"velodown/internal/engine"
	httpengine "velodown/internal/engine/http"
	"velodown/internal/model"
	"velodown/internal/util"
)

const (
	maxPlaylistBytes int64 = 16 * 1024 * 1024  // 16 MB max for playlists / keys / init maps
	maxSegmentBytes  int64 = 128 * 1024 * 1024 // 128 MB max per HLS media segment
)

type ProgressUpdate struct {
	TotalSegments int
	DoneSegments  int
	Downloaded    int64
	TotalSize     int64
	Speed         int64
	ETA           int64
	ActiveConns   int
	Encrypted     bool
	Variant       string
	FilePath      string
	Filename      string
	Merging       bool
}

type Callbacks struct {
	OnProgress func(update ProgressUpdate)
}

type Engine struct {
	mu            sync.RWMutex
	client        *http.Client
	proxyURL      string
	defaultUA     string
	ffmpegPath    string
	globalLimiter *engine.SpeedLimiter
}

func New(proxyURL, defaultUA, ffmpegPath string, globalLimiter *engine.SpeedLimiter) *Engine {
	proxyURL = strings.TrimSpace(proxyURL)
	return &Engine{
		client:        httpengine.NewHTTPClient(proxyURL),
		proxyURL:      proxyURL,
		defaultUA:     defaultUA,
		ffmpegPath:    ffmpegPath,
		globalLimiter: globalLimiter,
	}
}

func (e *Engine) UpdateConfig(proxyURL, defaultUA, ffmpegPath string) {
	proxyURL = strings.TrimSpace(proxyURL)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client == nil || e.proxyURL != proxyURL {
		e.client = httpengine.NewHTTPClient(proxyURL)
		e.proxyURL = proxyURL
	}
	e.defaultUA = defaultUA
	e.ffmpegPath = ffmpegPath
}

func (e *Engine) getConfig() (client *http.Client, defaultUA, ffmpegPath, proxyURL string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.client, e.defaultUA, e.ffmpegPath, e.proxyURL
}

type hlsKey struct {
	Method string
	URI    string
	IV     []byte
}

type hlsByteRange struct {
	Offset int64
	Length int64
}

type hlsSegment struct {
	Index     int
	SeqNum    uint64
	URL       string
	Duration  float64
	Key       *hlsKey
	ByteRange *hlsByteRange
}

type parsedPlaylist struct {
	IsMaster         bool
	Variants         []model.HLSVariantInfo
	Segments         []hlsSegment
	InitMapURL       string
	InitMapByteRange *hlsByteRange
	MediaSequence    uint64
	Encrypted        bool
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func validateIPForSubRequest(ip net.IP, sameOrigin bool) error {
	if ip == nil {
		return nil
	}
	if ip.IsUnspecified() {
		return fmt.Errorf("blocked HLS sub-request to unspecified address %s", ip.String())
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return fmt.Errorf("blocked HLS sub-request to link-local address %s", ip.String())
	}
	if ip.IsLoopback() && !sameOrigin {
		return fmt.Errorf("blocked HLS sub-request to loopback address %s", ip.String())
	}
	return nil
}

// validateSubURL blocks non-HTTP(S) schemes and SSRF attempts to loopback/link-local/unspecified
// addresses from playlist-embedded URIs. Loopback sub-resources are only permitted when they share
// the exact same origin as the initial playlist URL (e.g. local tests or local streaming servers).
func validateSubURL(ctx context.Context, originURL *url.URL, rawSubURL, proxyURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawSubURL))
	if err != nil {
		return nil, fmt.Errorf("invalid HLS sub-URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported HLS sub-URL scheme %q", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return nil, fmt.Errorf("empty HLS sub-URL host")
	}

	sameOrigin := httpengine.SameOrigin(originURL, u)
	if (host == "localhost" || strings.HasSuffix(host, ".localhost")) && !sameOrigin {
		return nil, fmt.Errorf("blocked HLS sub-request to loopback host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := validateIPForSubRequest(ip, sameOrigin); err != nil {
			return nil, err
		}
		return u, nil
	}

	// When no explicit proxy is configured, check DNS resolution results for forbidden targets.
	if proxyURL == "" {
		resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		addrs, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
		cancel()
		if err == nil {
			for _, a := range addrs {
				if err := validateIPForSubRequest(a.IP, sameOrigin); err != nil {
					return nil, err
				}
			}
		}
	}
	return u, nil
}

// Probe fetches and parses an m3u8 playlist to discover variants or segment counts.
func (e *Engine) Probe(ctx context.Context, playlistURL string, headers map[string]string) (*model.ProbeResult, error) {
	body, finalURL, err := e.fetchBytes(ctx, playlistURL, headers, nil)
	if err != nil {
		return nil, err
	}
	pl, err := parseM3U8(string(body), finalURL)
	if err != nil {
		return nil, err
	}

	_, _, ffmpegPath, _ := e.getConfig()

	name := util.FilenameFromHeadersOrURL("", finalURL, "video/mp4")
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".m3u8" || ext == ".m3u" || ext == "" {
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		if stem == "" || stem == "index" || stem == "playlist" || stem == "master" {
			stem = "video_" + util.RandomHex(3)
		}
		if ffmpegPath != "" {
			name = stem + ".mp4"
		} else {
			name = stem + ".ts"
		}
	}

	return &model.ProbeResult{
		URL:         playlistURL,
		FinalURL:    finalURL,
		Type:        model.TaskTypeHLS,
		Filename:    name,
		TotalSize:   -1,
		Resumable:   true,
		MimeType:    "video/mp4",
		HLSVariants: pl.Variants,
	}, nil
}

func (e *Engine) Download(ctx context.Context, task *model.Task, taskLimiter *engine.SpeedLimiter, concurrency int, cb Callbacks) error {
	if concurrency < 1 {
		concurrency = 4
	}
	if concurrency > 32 {
		concurrency = 32
	}

	targetURL := task.URL
	body, finalURL, err := e.fetchBytes(ctx, targetURL, task.Headers, nil)
	if err != nil {
		return fmt.Errorf("fetch m3u8 playlist: %w", err)
	}
	pl, err := parseM3U8(string(body), finalURL)
	if err != nil {
		return fmt.Errorf("parse m3u8: %w", err)
	}

	// Origin URL against which all sub-playlist / key / init-map / segment requests are scoped.
	originURL, err := url.Parse(finalURL)
	if err != nil {
		return fmt.Errorf("parse playlist origin url: %w", err)
	}

	_, _, _, proxyURL := e.getConfig()

	selectedVariant := ""
	if pl.IsMaster {
		if len(pl.Variants) == 0 {
			return fmt.Errorf("master playlist has no variants")
		}
		// Pick highest bandwidth variant by default
		best := pl.Variants[0]
		for _, v := range pl.Variants[1:] {
			if v.Bandwidth > best.Bandwidth {
				best = v
			}
		}
		selectedVariant = best.Label
		subURL, err := validateSubURL(ctx, originURL, best.URL, proxyURL)
		if err != nil {
			return fmt.Errorf("validate variant playlist url: %w", err)
		}
		subHeaders := httpengine.ScopeHeadersForSubRequest(originURL, subURL, task.Headers)
		subBody, subFinal, err := e.fetchBytes(ctx, subURL.String(), subHeaders, nil)
		if err != nil {
			return fmt.Errorf("fetch variant playlist: %w", err)
		}
		pl, err = parseM3U8(string(subBody), subFinal)
		if err != nil {
			return fmt.Errorf("parse variant playlist: %w", err)
		}
	}

	if len(pl.Segments) == 0 {
		return fmt.Errorf("playlist contains 0 media segments")
	}

	if err := os.MkdirAll(task.SaveDir, 0o755); err != nil {
		return fmt.Errorf("create save dir: %w", err)
	}

	// Prepare temp directory for segment storage (supports pause/resume cleanly)
	tmpDir := filepath.Join(task.SaveDir, ".vdl_hls_"+task.ID)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return fmt.Errorf("create hls temp dir: %w", err)
	}

	// Download fMP4 init map segment if present
	initMapPath := ""
	if pl.InitMapURL != "" {
		initMapPath = filepath.Join(tmpDir, "init.mp4")
		if _, err := os.Stat(initMapPath); err != nil {
			mapURL, verr := validateSubURL(ctx, originURL, pl.InitMapURL, proxyURL)
			if verr != nil {
				return fmt.Errorf("validate init map url: %w", verr)
			}
			mapHeaders := httpengine.ScopeHeadersForSubRequest(originURL, mapURL, task.Headers)
			initData, _, err := e.fetchBytes(ctx, mapURL.String(), mapHeaders, pl.InitMapByteRange)
			if err != nil {
				return fmt.Errorf("download init map: %w", err)
			}
			if err := os.WriteFile(initMapPath, initData, 0o644); err != nil {
				return err
			}
		}
	}

	// Key cache for AES-128 keys
	var keyMu sync.Mutex
	keyCache := make(map[string][]byte)
	getKey := func(uri string) ([]byte, error) {
		keyMu.Lock()
		if k, ok := keyCache[uri]; ok {
			keyMu.Unlock()
			return k, nil
		}
		keyMu.Unlock()

		_, _, _, curProxy := e.getConfig()
		keyURL, verr := validateSubURL(ctx, originURL, uri, curProxy)
		if verr != nil {
			return nil, fmt.Errorf("validate AES-128 key url %s: %w", uri, verr)
		}
		keyHeaders := httpengine.ScopeHeadersForSubRequest(originURL, keyURL, task.Headers)
		data, _, err := e.fetchBytes(ctx, keyURL.String(), keyHeaders, nil)
		if err != nil {
			return nil, fmt.Errorf("fetch AES-128 key %s: %w", uri, err)
		}
		if len(data) != 16 {
			return nil, fmt.Errorf("invalid AES-128 key length: %d", len(data))
		}
		keyMu.Lock()
		keyCache[uri] = data
		keyMu.Unlock()
		return data, nil
	}

	totalSegs := len(pl.Segments)
	var doneSegs int64
	var downloadedBytes int64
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

	// Scan already downloaded segments on disk (for instant resume!)
	var pending []hlsSegment
	for _, seg := range pl.Segments {
		segFile := filepath.Join(tmpDir, fmt.Sprintf("seg_%06d.ts", seg.Index))
		if st, err := os.Stat(segFile); err == nil && st.Size() > 0 {
			atomic.AddInt64(&doneSegs, 1)
			atomic.AddInt64(&downloadedBytes, st.Size())
		} else {
			pending = append(pending, seg)
		}
	}

	emitProgress := func(speed int64, merging bool, finalPath, finalName string) {
		if cb.OnProgress == nil {
			return
		}
		done := int(atomic.LoadInt64(&doneSegs))
		dlBytes := atomic.LoadInt64(&downloadedBytes)
		var estTotal int64 = -1
		if done > 0 {
			avg := float64(dlBytes) / float64(done)
			estTotal = int64(avg * float64(totalSegs))
			if estTotal < dlBytes {
				estTotal = dlBytes
			}
		}
		var eta int64 = -1
		if estTotal > 0 && speed > 0 {
			rem := estTotal - dlBytes
			if rem < 0 {
				rem = 0
			}
			eta = rem / speed
		}
		cb.OnProgress(ProgressUpdate{
			TotalSegments: totalSegs,
			DoneSegments:  done,
			Downloaded:    dlBytes,
			TotalSize:     estTotal,
			Speed:         speed,
			ETA:           eta,
			ActiveConns:   int(atomic.LoadInt32(&activeWorkers)),
			Encrypted:     pl.Encrypted,
			Variant:       selectedVariant,
			FilePath:      finalPath,
			Filename:      finalName,
			Merging:       merging,
		})
	}

	emitProgress(0, false, task.FilePath, task.Filename)

	// Speed ticker
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		ticker := time.NewTicker(450 * time.Millisecond)
		defer ticker.Stop()
		lastBytes := atomic.LoadInt64(&downloadedBytes)
		lastTime := time.Now()
		for {
			select {
			case <-dlCtx.Done():
				return
			case now := <-ticker.C:
				curBytes := atomic.LoadInt64(&downloadedBytes)
				dt := now.Sub(lastTime).Seconds()
				lastTime = now
				var spd int64
				if dt > 0 && curBytes >= lastBytes {
					spd = int64(float64(curBytes-lastBytes) / dt)
				}
				lastBytes = curBytes
				emitProgress(spd, false, task.FilePath, task.Filename)
			}
		}
	}()

	// Worker pool
	jobs := make(chan hlsSegment, len(pending))
	for _, seg := range pending {
		jobs <- seg
	}
	close(jobs)

	var wg sync.WaitGroup
	workers := concurrency
	if workers > len(pending) {
		workers = len(pending)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seg := range jobs {
				if dlCtx.Err() != nil {
					return
				}
				atomic.AddInt32(&activeWorkers, 1)
				err := e.downloadSegment(dlCtx, originURL, seg, task.Headers, tmpDir, getKey, taskLimiter, &downloadedBytes)
				atomic.AddInt32(&activeWorkers, -1)
				if err != nil {
					setFatal(err)
					return
				}
				atomic.AddInt64(&doneSegs, 1)
			}
		}()
	}

	wg.Wait()
	dlCancel()
	<-tickerDone

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if fatalErr != nil {
		return fatalErr
	}

	// Merging / Remuxing phase
	emitProgress(0, true, task.FilePath, task.Filename)

	outName := task.Filename
	if outName == "" {
		outName = "video_" + task.ID + ".mp4"
	}
	stem := strings.TrimSuffix(outName, filepath.Ext(outName))
	if stem == "" {
		stem = "video_" + task.ID
	}

	var finalPath string
	var finalName string
	_, _, ffmpegPath, _ := e.getConfig()

	if ffmpegPath != "" && initMapPath == "" {
		targetName := stem + ".mp4"
		if strings.EqualFold(filepath.Ext(outName), ".mp4") {
			targetName = outName
		}
		finalPath, finalName = util.UniqueFilePath(task.SaveDir, targetName)
		if err := e.remuxWithFFmpeg(ctx, ffmpegPath, tmpDir, totalSegs, finalPath); err == nil {
			_ = os.RemoveAll(tmpDir)
			_ = util.WriteMarkOfTheWeb(finalPath, finalURL, task.Referer)
			if st, err := os.Stat(finalPath); err == nil {
				atomic.StoreInt64(&downloadedBytes, st.Size())
			}
			emitProgress(0, false, finalPath, finalName)
			return nil
		}
		// Fallback to direct concat if ffmpeg remux failed
		_ = os.Remove(finalPath)
	}

	// Fallback / fMP4 direct concatenation
	fallbackExt := ".ts"
	if initMapPath != "" {
		fallbackExt = ".mp4"
	}
	finalPath, finalName = util.UniqueFilePath(task.SaveDir, stem+fallbackExt)
	if err := concatSegments(tmpDir, initMapPath, totalSegs, finalPath); err != nil {
		return fmt.Errorf("merge hls segments: %w", err)
	}
	_ = os.RemoveAll(tmpDir)
	_ = util.WriteMarkOfTheWeb(finalPath, finalURL, task.Referer)
	if st, err := os.Stat(finalPath); err == nil {
		atomic.StoreInt64(&downloadedBytes, st.Size())
	}
	emitProgress(0, false, finalPath, finalName)
	return nil
}

func (e *Engine) downloadSegment(
	ctx context.Context,
	originURL *url.URL,
	seg hlsSegment,
	headers map[string]string,
	tmpDir string,
	getKey func(uri string) ([]byte, error),
	taskLimiter *engine.SpeedLimiter,
	downloadedBytes *int64,
) error {
	_, _, _, proxyURL := e.getConfig()
	segURL, verr := validateSubURL(ctx, originURL, seg.URL, proxyURL)
	if verr != nil {
		return fmt.Errorf("segment %d blocked: %w", seg.Index, verr)
	}
	scopedHeaders := httpengine.ScopeHeadersForSubRequest(originURL, segURL, headers)

	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		data, err := e.fetchSegmentData(ctx, segURL.String(), scopedHeaders, seg.ByteRange, taskLimiter, downloadedBytes)
		if err != nil {
			// Do not retry deterministic policy/size errors
			if strings.Contains(err.Error(), "exceeds maximum allowed size") ||
				strings.Contains(err.Error(), "ignored Range header") {
				return fmt.Errorf("segment %d failed: %w", seg.Index, err)
			}
			lastErr = err
			timer := time.NewTimer(time.Duration(attempt+1) * 500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}

		if seg.Key != nil && strings.EqualFold(seg.Key.Method, "AES-128") {
			keyBytes, kerr := getKey(seg.Key.URI)
			if kerr != nil {
				return kerr
			}
			iv := seg.Key.IV
			if len(iv) != 16 {
				iv = make([]byte, 16)
				binary.BigEndian.PutUint64(iv[8:], seg.SeqNum)
			}
			decrypted, derr := decryptAES128CBC(data, keyBytes, iv)
			if derr != nil {
				return fmt.Errorf("decrypt segment %d: %w", seg.Index, derr)
			}
			data = decrypted
		}

		segPath := filepath.Join(tmpDir, fmt.Sprintf("seg_%06d.ts", seg.Index))
		partPath := segPath + ".tmp"
		if err := os.WriteFile(partPath, data, 0o644); err != nil {
			return err
		}
		if err := os.Rename(partPath, segPath); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("segment %d failed: %w", seg.Index, lastErr)
}

func (e *Engine) fetchSegmentData(
	ctx context.Context,
	rawURL string,
	headers map[string]string,
	byteRange *hlsByteRange,
	taskLimiter *engine.SpeedLimiter,
	downloadedBytes *int64,
) ([]byte, error) {
	if byteRange != nil && byteRange.Length > maxSegmentBytes {
		return nil, fmt.Errorf("HLS byte-range segment length %d exceeds maximum allowed size (%d bytes)", byteRange.Length, maxSegmentBytes)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	client, defaultUA, _, _ := e.getConfig()
	httpengine.ApplyHeaders(req, headers, defaultUA)
	if byteRange != nil {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", byteRange.Offset, byteRange.Offset+byteRange.Length-1))
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	if byteRange != nil && resp.StatusCode == http.StatusOK {
		if byteRange.Offset > 0 || resp.ContentLength < 0 || resp.ContentLength > byteRange.Length {
			return nil, fmt.Errorf("server ignored Range header for EXT-X-BYTERANGE segment (HTTP 200)")
		}
	}

	limit := maxSegmentBytes
	if byteRange != nil && byteRange.Length < limit {
		limit = byteRange.Length
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("HLS segment size %d exceeds maximum allowed size (%d bytes)", resp.ContentLength, limit)
	}

	var buf bytes.Buffer
	tmp := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(tmp)
		if n > 0 {
			if int64(buf.Len())+int64(n) > limit {
				return nil, fmt.Errorf("HLS segment exceeds maximum allowed size (%d bytes)", limit)
			}
			if e.globalLimiter != nil {
				if err := e.globalLimiter.WaitN(ctx, n); err != nil {
					return nil, err
				}
			}
			if taskLimiter != nil {
				if err := taskLimiter.WaitN(ctx, n); err != nil {
					return nil, err
				}
			}
			buf.Write(tmp[:n])
			atomic.AddInt64(downloadedBytes, int64(n))
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, rerr
		}
	}
	return buf.Bytes(), nil
}

func (e *Engine) fetchBytes(ctx context.Context, rawURL string, headers map[string]string, byteRange *hlsByteRange) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, rawURL, err
	}
	client, defaultUA, _, _ := e.getConfig()
	httpengine.ApplyHeaders(req, headers, defaultUA)
	if byteRange != nil {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", byteRange.Offset, byteRange.Offset+byteRange.Length-1))
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, rawURL, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, rawURL, fmt.Errorf("HTTP %d %s", resp.StatusCode, resp.Status)
	}
	if byteRange != nil && resp.StatusCode == http.StatusOK {
		if byteRange.Offset > 0 || resp.ContentLength < 0 || resp.ContentLength > byteRange.Length {
			return nil, rawURL, fmt.Errorf("server ignored Range header for EXT-X-MAP BYTERANGE (HTTP 200)")
		}
	}

	limit := maxPlaylistBytes
	if byteRange != nil && byteRange.Length < limit {
		limit = byteRange.Length
	}
	if resp.ContentLength > limit {
		return nil, rawURL, fmt.Errorf("response size %d exceeds limit (%d bytes)", resp.ContentLength, limit)
	}

	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, finalURL, err
	}
	if int64(len(data)) > limit {
		return nil, finalURL, fmt.Errorf("response exceeds maximum allowed size (%d bytes)", limit)
	}
	return data, finalURL, nil
}

func (e *Engine) remuxWithFFmpeg(ctx context.Context, ffmpegPath, tmpDir string, totalSegs int, outPath string) error {
	listPath := filepath.Join(tmpDir, "concat.txt")
	var sb strings.Builder
	for i := 0; i < totalSegs; i++ {
		segPath := filepath.Join(tmpDir, fmt.Sprintf("seg_%06d.ts", i))
		escaped := strings.ReplaceAll(filepath.ToSlash(segPath), "'", "'\\''")
		sb.WriteString("file '")
		sb.WriteString(escaped)
		sb.WriteString("'\n")
	}
	if err := os.WriteFile(listPath, []byte(sb.String()), 0o644); err != nil {
		return err
	}

	// Attempt 1: with aac_adtstoasc bitstream filter (standard for TS -> MP4)
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "concat", "-safe", "0", "-i", listPath,
		"-c", "copy", "-bsf:a", "aac_adtstoasc",
		outPath,
	)
	configureHiddenCmd(cmd)
	if err := cmd.Run(); err == nil {
		return nil
	}

	// Attempt 2: plain stream copy (handles non-AAC audio / video-only streams)
	_ = os.Remove(outPath)
	cmd2 := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "concat", "-safe", "0", "-i", listPath,
		"-c", "copy",
		outPath,
	)
	configureHiddenCmd(cmd2)
	return cmd2.Run()
}

func concatSegments(tmpDir, initMapPath string, totalSegs int, outPath string) error {
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()

	if initMapPath != "" {
		in, err := os.Open(initMapPath)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		_ = in.Close()
		if err != nil {
			return err
		}
	}

	for i := 0; i < totalSegs; i++ {
		segPath := filepath.Join(tmpDir, fmt.Sprintf("seg_%06d.ts", i))
		in, err := os.Open(segPath)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		_ = in.Close()
		if err != nil {
			return err
		}
	}
	return out.Sync()
}

func decryptAES128CBC(ciphertext, key, iv []byte) ([]byte, error) {
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("ciphertext length %d not multiple of %d", len(ciphertext), aes.BlockSize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	mode := cipher.NewCBCDecrypter(block, iv)
	mode.CryptBlocks(plain, ciphertext)

	// Strict PKCS#7 unpadding validation — reject invalid keys or corrupted segments
	padLen := int(plain[len(plain)-1])
	if padLen <= 0 || padLen > aes.BlockSize || padLen > len(plain) {
		return nil, fmt.Errorf("invalid PKCS#7 padding length: %d", padLen)
	}
	for i := len(plain) - padLen; i < len(plain); i++ {
		if int(plain[i]) != padLen {
			return nil, fmt.Errorf("invalid PKCS#7 padding (wrong AES key or corrupted segment)")
		}
	}
	return plain[:len(plain)-padLen], nil
}

func parseByteRangeSpec(spec string) (length int64, offset int64, hasOffset bool, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, false, fmt.Errorf("empty byterange")
	}
	parts := strings.SplitN(spec, "@", 2)
	length, err = strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil || length <= 0 {
		return 0, 0, false, fmt.Errorf("invalid byterange length: %q", spec)
	}
	if len(parts) == 2 {
		offset, err = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil || offset < 0 {
			return 0, 0, false, fmt.Errorf("invalid byterange offset: %q", spec)
		}
		return length, offset, true, nil
	}
	return length, 0, false, nil
}

func parseM3U8(content, baseURLStr string) (*parsedPlaylist, error) {
	baseURL, err := url.Parse(baseURLStr)
	if err != nil {
		return nil, err
	}

	resolve := func(ref string) string {
		ref = strings.TrimSpace(ref)
		u, err := url.Parse(ref)
		if err != nil {
			return ref
		}
		return baseURL.ResolveReference(u).String()
	}

	pl := &parsedPlaylist{}
	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var currentKey *hlsKey
	var pendingDuration float64
	var pendingVariant *model.HLSVariantInfo
	var pendingByteRangeSpec string
	lastRangeEndByURI := make(map[string]int64)
	seqIdx := uint64(0)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			switch {
			case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
				val := strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")
				if v, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64); err == nil {
					pl.MediaSequence = v
				}
			case strings.HasPrefix(line, "#EXT-X-KEY:"):
				attrs := parseAttrList(strings.TrimPrefix(line, "#EXT-X-KEY:"))
				method := strings.ToUpper(attrs["METHOD"])
				if method == "NONE" || method == "" {
					currentKey = nil
				} else {
					k := &hlsKey{
						Method: method,
						URI:    resolve(attrs["URI"]),
					}
					if ivHex := strings.TrimPrefix(strings.ToLower(attrs["IV"]), "0x"); ivHex != "" {
						if b, err := hex.DecodeString(ivHex); err == nil && len(b) == 16 {
							k.IV = b
						}
					}
					currentKey = k
					pl.Encrypted = true
				}
			case strings.HasPrefix(line, "#EXT-X-MAP:"):
				attrs := parseAttrList(strings.TrimPrefix(line, "#EXT-X-MAP:"))
				if uri := attrs["URI"]; uri != "" {
					pl.InitMapURL = resolve(uri)
					if brSpec := attrs["BYTERANGE"]; brSpec != "" {
						length, offset, hasOffset, berr := parseByteRangeSpec(brSpec)
						if berr != nil {
							return nil, fmt.Errorf("invalid #EXT-X-MAP BYTERANGE: %w", berr)
						}
						if !hasOffset {
							offset = 0
						}
						pl.InitMapByteRange = &hlsByteRange{Offset: offset, Length: length}
					}
				}
			case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
				pendingByteRangeSpec = strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
			case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
				pl.IsMaster = true
				attrs := parseAttrList(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
				bw, _ := strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)
				res := attrs["RESOLUTION"]
				label := res
				if label == "" && bw > 0 {
					label = fmt.Sprintf("%d kbps", bw/1000)
				} else if label != "" && bw > 0 {
					label = fmt.Sprintf("%s (%d kbps)", res, bw/1000)
				}
				if label == "" {
					label = "Auto"
				}
				pendingVariant = &model.HLSVariantInfo{
					Bandwidth:  bw,
					Resolution: res,
					Label:      label,
				}
			case strings.HasPrefix(line, "#EXTINF:"):
				val := strings.TrimPrefix(line, "#EXTINF:")
				if comma := strings.Index(val, ","); comma >= 0 {
					val = val[:comma]
				}
				pendingDuration, _ = strconv.ParseFloat(strings.TrimSpace(val), 64)
			}
			continue
		}

		// Non-comment URI line
		fullURI := resolve(line)
		if pendingVariant != nil {
			pendingVariant.URL = fullURI
			pl.Variants = append(pl.Variants, *pendingVariant)
			pendingVariant = nil
			pendingByteRangeSpec = ""
			continue
		}
		if !pl.IsMaster {
			var keyCopy *hlsKey
			if currentKey != nil {
				kc := *currentKey
				keyCopy = &kc
			}
			var br *hlsByteRange
			if pendingByteRangeSpec != "" {
				length, offset, hasOffset, berr := parseByteRangeSpec(pendingByteRangeSpec)
				if berr != nil {
					return nil, fmt.Errorf("invalid #EXT-X-BYTERANGE on segment %d: %w", len(pl.Segments), berr)
				}
				if !hasOffset {
					prevEnd, ok := lastRangeEndByURI[fullURI]
					if !ok {
						return nil, fmt.Errorf("missing explicit offset on first #EXT-X-BYTERANGE for %s", fullURI)
					}
					offset = prevEnd
				}
				br = &hlsByteRange{Offset: offset, Length: length}
				lastRangeEndByURI[fullURI] = offset + length
				pendingByteRangeSpec = ""
			}
			pl.Segments = append(pl.Segments, hlsSegment{
				Index:     len(pl.Segments),
				SeqNum:    pl.MediaSequence + seqIdx,
				URL:       fullURI,
				Duration:  pendingDuration,
				Key:       keyCopy,
				ByteRange: br,
			})
			seqIdx++
			pendingDuration = 0
		}
	}

	if len(pl.Variants) > 1 {
		sort.Slice(pl.Variants, func(i, j int) bool {
			return pl.Variants[i].Bandwidth > pl.Variants[j].Bandwidth
		})
	}
	return pl, nil
}

func parseAttrList(s string) map[string]string {
	res := make(map[string]string)
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ',' || s[i] == ' ') {
			i++
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(s[i : i+eq])
		i += eq + 1
		if i >= len(s) {
			break
		}
		var val string
		if s[i] == '"' {
			i++
			start := i
			for i < len(s) && s[i] != '"' {
				i++
			}
			val = s[start:i]
			if i < len(s) {
				i++
			}
		} else {
			start := i
			for i < len(s) && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[start:i])
		}
		res[strings.ToUpper(key)] = val
	}
	return res
}
