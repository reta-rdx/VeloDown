package hlsengine

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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
	maxPlaylistBytes int64 = 16 * 1024 * 1024  // 16 MB max for playlists / init maps
	maxSegmentBytes  int64 = 128 * 1024 * 1024 // 128 MB max per HLS media segment
	maxAESKeyBytes   int64 = 16                // AES-128 keys are strictly 16 bytes
	maxHLSSegments         = 50000             // upper bound against playlist DoS
	maxHLSVariants         = 256               // upper bound on master variants
	maxHLSKeys             = 1024              // upper bound on unique key URIs cached per task
)

// ErrInvalidPlaylist indicates a response body is not a valid HLS M3U8 playlist (R16-01).
var ErrInvalidPlaylist = errors.New("invalid m3u8 playlist")

var errHLSResponseTooLarge = errors.New("HLS response exceeds maximum allowed size")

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
	proxyURL      string
	defaultUA     string
	ffmpegPath    string
	globalLimiter *engine.SpeedLimiter
}

func New(proxyURL, defaultUA, ffmpegPath string, globalLimiter *engine.SpeedLimiter) *Engine {
	return &Engine{
		proxyURL:      strings.TrimSpace(proxyURL),
		defaultUA:     defaultUA,
		ffmpegPath:    ffmpegPath,
		globalLimiter: globalLimiter,
	}
}

func (e *Engine) UpdateConfig(proxyURL, defaultUA, ffmpegPath string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.proxyURL = strings.TrimSpace(proxyURL)
	e.defaultUA = defaultUA
	e.ffmpegPath = ffmpegPath
}

func (e *Engine) getConfig() (defaultUA, ffmpegPath, proxyURL string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.defaultUA, e.ffmpegPath, e.proxyURL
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

type hlsInitMap struct {
	URL       string
	ByteRange *hlsByteRange
	Key       *hlsKey
	SeqNum    uint64
	seqOffset uint64
}

func (m *hlsInitMap) cacheKey() string {
	if m == nil {
		return ""
	}
	base := m.URL
	if m.ByteRange != nil {
		base = fmt.Sprintf("%s@%d:%d", m.URL, m.ByteRange.Offset, m.ByteRange.Length)
	}
	if m.Key != nil {
		base = fmt.Sprintf("%s|k=%s|iv=%x|seq=%d", base, m.Key.URI, m.Key.IV, m.SeqNum)
	}
	return base
}

type hlsSegment struct {
	Index     int
	SeqNum    uint64
	seqOffset uint64
	URL       string
	Duration  float64
	Key       *hlsKey
	ByteRange *hlsByteRange
	InitMap   *hlsInitMap
}

type parsedPlaylist struct {
	IsMaster         bool
	Variants         []model.HLSVariantInfo
	Segments         []hlsSegment
	InitMapURL       string
	InitMapByteRange *hlsByteRange
	InitMapKey       *hlsKey
	MediaSequence    uint64
	Encrypted        bool
}

type hlsResumeManifest struct {
	Fingerprint string `json:"fingerprint"`
}

// validateURLPolicy enforces the unified httpengine SSRF/scheme/IP policy (including non-canonical
// IPv4 forms, NAT64, zoned IPv6, and exact-origin loopback pinning).
func validateURLPolicy(u *url.URL, allowedLoopbackOrigin *url.URL) error {
	if u == nil {
		return fmt.Errorf("%w: empty HLS URL", httpengine.ErrBlockedTarget)
	}
	allowLoopback := allowedLoopbackOrigin != nil && httpengine.SameOrigin(allowedLoopbackOrigin, u)
	if err := httpengine.ValidateHTTPTarget(u, allowLoopback); err != nil {
		return fmt.Errorf("blocked HLS request: %w", err)
	}
	return nil
}

// ValidateRedirectHandoff validates that an HTTP->HLS auto-handoff targetURL does not
// escape into loopback, link-local, or unspecified addresses when origRawURL was not loopback.
func ValidateRedirectHandoff(origRawURL, targetRawURL string) error {
	origURL, err := url.Parse(strings.TrimSpace(origRawURL))
	if err != nil {
		return fmt.Errorf("invalid original URL: %w", err)
	}
	targetURL, err := url.Parse(strings.TrimSpace(targetRawURL))
	if err != nil {
		return fmt.Errorf("invalid HLS handoff URL: %w", err)
	}
	var allowedLoopback *url.URL
	if httpengine.IsLoopbackHost(origURL.Hostname()) {
		allowedLoopback = origURL
	}
	return validateURLPolicy(targetURL, allowedLoopback)
}

func parseValidProxyURL(raw string) *url.URL {
	norm, err := util.NormalizeProxyURL(raw)
	if err != nil || norm == "" {
		return nil
	}
	parsed, err := url.Parse(norm)
	if err != nil || parsed.Host == "" {
		return nil
	}
	return parsed
}

// validateSubURL statically validates playlist-embedded sub-URLs before issuing requests.
// Live DNS resolution & IP validation happen once per TCP dial inside httpengine's fail-closed
// DialContext, eliminating per-segment DNS storms while preventing DNS rebinding.
func validateSubURL(_ context.Context, originURL *url.URL, rawSubURL, _ string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawSubURL))
	if err != nil {
		return nil, fmt.Errorf("invalid HLS sub-URL: %w", err)
	}
	var allowedLoopback *url.URL
	if originURL != nil && httpengine.IsLoopbackHost(originURL.Hostname()) {
		allowedLoopback = originURL
	}
	if err := validateURLPolicy(u, allowedLoopback); err != nil {
		return nil, err
	}
	return u, nil
}

// newScopedClient delegates to the unified httpengine.NewScopedHTTPClient with strict
// exact-origin loopback pinning so HLS shares 100% of HTTP's SSRF, Happy Eyeballs,
// per-request proxy state, fail-closed proxy, and taint-aware redirect protections.
func newScopedClient(proxyURL string, initialOrigin *url.URL) (*http.Client, func()) {
	var allowedLoopback *url.URL
	if initialOrigin != nil && httpengine.IsLoopbackHost(initialOrigin.Hostname()) {
		allowedLoopback = initialOrigin
	}
	return httpengine.NewScopedHTTPClient(httpengine.ClientOptions{
		ProxyURL:             proxyURL,
		ForbidLoopback:       allowedLoopback == nil,
		PinnedLoopbackOrigin: allowedLoopback,
	})
}

func computePlaylistFingerprint(finalURL, variant string, segs []hlsSegment) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d", finalURL, variant, len(segs))
	if len(segs) > 0 {
		first := segs[0]
		last := segs[len(segs)-1]
		fmt.Fprintf(h, "|%d:%s", first.SeqNum, first.URL)
		if first.ByteRange != nil {
			fmt.Fprintf(h, "@%d:%d", first.ByteRange.Offset, first.ByteRange.Length)
		}
		fmt.Fprintf(h, "|%d:%s", last.SeqNum, last.URL)
		if last.ByteRange != nil {
			fmt.Fprintf(h, "@%d:%d", last.ByteRange.Offset, last.ByteRange.Length)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func reconcileResumeManifest(tmpDir, fingerprint string) {
	manifestPath := filepath.Join(tmpDir, "manifest.json")
	if raw, err := os.ReadFile(manifestPath); err == nil {
		var m hlsResumeManifest
		if json.Unmarshal(raw, &m) == nil && m.Fingerprint != "" && m.Fingerprint != fingerprint {
			// Playlist or selected variant changed since pause — purge stale cached segments.
			if entries, derr := os.ReadDir(tmpDir); derr == nil {
				for _, ent := range entries {
					name := ent.Name()
					if strings.HasPrefix(name, "seg_") || strings.HasPrefix(name, "init") || name == "concat.txt" || name == "remuxed.mp4" {
						_ = os.Remove(filepath.Join(tmpDir, name))
					}
				}
			}
		}
	}
	if data, err := json.Marshal(hlsResumeManifest{Fingerprint: fingerprint}); err == nil {
		_ = os.WriteFile(manifestPath, data, 0o644)
	}
}

// Probe fetches and parses an m3u8 playlist to discover variants or segment counts.
func (e *Engine) Probe(ctx context.Context, playlistURL string, headers map[string]string) (*model.ProbeResult, error) {
	initialOrigin, err := url.Parse(strings.TrimSpace(playlistURL))
	if err != nil {
		return nil, fmt.Errorf("invalid playlist url: %w", err)
	}
	var allowedLoopback *url.URL
	if httpengine.IsLoopbackHost(initialOrigin.Hostname()) {
		allowedLoopback = initialOrigin
	}
	if err := validateURLPolicy(initialOrigin, allowedLoopback); err != nil {
		return nil, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	defaultUA, ffmpegPath, proxyURL := e.getConfig()
	client, cleanup := newScopedClient(proxyURL, initialOrigin)
	defer cleanup()

	body, finalURL, taintLevel, err := e.fetchBytesWithRetryTaint(probeCtx, client, defaultUA, playlistURL, headers, nil, maxPlaylistBytes, nil)
	if err != nil {
		if errors.Is(err, errHLSResponseTooLarge) {
			return nil, fmt.Errorf("%w: %w", ErrInvalidPlaylist, err)
		}
		return nil, err
	}
	pl, err := parseM3U8(string(body), finalURL)
	if err != nil {
		return nil, err
	}
	if len(pl.Variants) == 0 && len(pl.Segments) == 0 {
		return nil, fmt.Errorf("%w: playlist contains 0 variants and 0 media segments", ErrInvalidPlaylist)
	}

	rawName := util.FilenameFromHeadersOrURL("", finalURL, "video/mp4")
	name := util.NormalizeHLSFilename(rawName, ffmpegPath)

	return &model.ProbeResult{
		URL:                playlistURL,
		FinalURL:           finalURL,
		RedirectTainted:    taintLevel > 0,
		RedirectTaintLevel: taintLevel,
		Type:               model.TaskTypeHLS,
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

	// Anchor credential origin AND SSRF loopback allowlist strictly to initial task.URL,
	// NEVER to a redirected finalURL.
	credOriginURL, err := url.Parse(strings.TrimSpace(task.URL))
	if err != nil {
		return fmt.Errorf("parse playlist origin url: %w", err)
	}
	var allowedLoopback *url.URL
	if httpengine.IsLoopbackHost(credOriginURL.Hostname()) {
		allowedLoopback = credOriginURL
	}
	if err := validateURLPolicy(credOriginURL, allowedLoopback); err != nil {
		return err
	}

	defaultUA, _, proxyURL := e.getConfig()
	client, cleanup := newScopedClient(proxyURL, credOriginURL)
	defer cleanup()

	playlistTarget := task.URL
	taintLevel := httpengine.EffectiveTaintLevel(task.RedirectTainted, task.RedirectTaintLevel)
	if task.FinalURL != "" && task.FinalURL != task.URL {
		// Validate stored FinalURL against initial origin before using it; fall back to task.URL if disallowed.
		if fu, ferr := url.Parse(task.FinalURL); ferr == nil && validateURLPolicy(fu, allowedLoopback) == nil {
			playlistTarget = task.FinalURL
		} else {
			taintLevel = httpengine.RedirectTaintNone
		}
	}
	playlistHeaders := httpengine.ScopeHeadersForRedirectLevel(task.URL, playlistTarget, taintLevel, task.Headers)

	body, finalURL, hopTaintLevel, err := e.fetchBytesWithRetryTaint(ctx, client, defaultUA, playlistTarget, playlistHeaders, nil, maxPlaylistBytes, taskLimiter)
	if err != nil {
		return fmt.Errorf("fetch m3u8 playlist: %w", err)
	}
	if hopTaintLevel > taintLevel {
		taintLevel = hopTaintLevel
	}
	// If the playlist was reached via a cross-origin or tainted redirect chain, scope task.Headers
	// strictly to the playlist's taint level so a third-party playlist author cannot re-attach victim
	// cookies/tokens to sub-requests, while subdomain -> parent domain 1-hop redirects keep domain Cookies
	// and HTTPS -> HTTP -> HTTPS downgrade bounces strip Referer (R14-06).
	effectiveTaskHeaders := httpengine.ScopeHeadersForRedirectLevel(task.URL, finalURL, taintLevel, task.Headers)

	pl, err := parseM3U8(string(body), finalURL)
	if err != nil {
		return fmt.Errorf("parse m3u8: %w", err)
	}

	selectedVariant := ""
	if pl.IsMaster {
		if len(pl.Variants) == 0 {
			return fmt.Errorf("master playlist has no variants")
		}
		best := pl.Variants[0]
		for _, v := range pl.Variants[1:] {
			if v.Bandwidth > best.Bandwidth {
				best = v
			}
		}
		selectedVariant = best.Label
		subURL, err := validateSubURL(ctx, credOriginURL, best.URL, proxyURL)
		if err != nil {
			return fmt.Errorf("validate variant playlist url: %w", err)
		}
		subHeaders := httpengine.ScopeHeadersForSubRequest(credOriginURL, subURL, effectiveTaskHeaders)
		subBody, subFinal, subTaintLevel, err := e.fetchBytesWithRetryTaint(ctx, client, defaultUA, subURL.String(), subHeaders, nil, maxPlaylistBytes, taskLimiter)
		if err != nil {
			return fmt.Errorf("fetch variant playlist: %w", err)
		}
		if subTaintLevel > taintLevel {
			taintLevel = subTaintLevel
		}
		effectiveTaskHeaders = httpengine.ScopeHeadersForRedirectLevel(task.URL, subFinal, taintLevel, effectiveTaskHeaders)
		pl, err = parseM3U8(string(subBody), subFinal)
		if err != nil {
			return fmt.Errorf("parse variant playlist: %w", err)
		}
		finalURL = subFinal
	}

	if len(pl.Segments) == 0 {
		return fmt.Errorf("playlist contains 0 media segments")
	}

	if err := os.MkdirAll(task.SaveDir, 0o755); err != nil {
		return fmt.Errorf("create save dir: %w", err)
	}

	tmpDir := filepath.Join(task.SaveDir, ".vdl_hls_"+task.ID)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return fmt.Errorf("create hls temp dir: %w", err)
	}

	// Bind cached segments to this exact playlist/variant/segment sequence to prevent mixed-stream corruption.
	reconcileResumeManifest(tmpDir, computePlaylistFingerprint(finalURL, selectedVariant, pl.Segments))

	// Deduplicated AES-128 key cache (singleflight prevents thundering herd across concurrent workers).
	type keyCall struct {
		done chan struct{}
		key  []byte
		err  error
	}
	var keyMu sync.Mutex
	keyCache := make(map[string][]byte)
	keyInFlight := make(map[string]*keyCall)

	getKey := func(reqCtx context.Context, uri string) ([]byte, error) {
		keyMu.Lock()
		if k, ok := keyCache[uri]; ok {
			keyMu.Unlock()
			return k, nil
		}
		if call, ok := keyInFlight[uri]; ok {
			keyMu.Unlock()
			select {
			case <-call.done:
				return call.key, call.err
			case <-reqCtx.Done():
				return nil, reqCtx.Err()
			}
		}
		if len(keyCache)+len(keyInFlight) >= maxHLSKeys {
			keyMu.Unlock()
			return nil, fmt.Errorf("playlist exceeds maximum unique AES-128 keys (%d)", maxHLSKeys)
		}
		call := &keyCall{done: make(chan struct{})}
		keyInFlight[uri] = call
		keyMu.Unlock()

		var fetched []byte
		var fetchErr error
		func() {
			defer func() {
				keyMu.Lock()
				delete(keyInFlight, uri)
				if fetchErr == nil {
					keyCache[uri] = fetched
				}
				call.key = fetched
				call.err = fetchErr
				close(call.done)
				keyMu.Unlock()
			}()
			curUA, _, _ := e.getConfig()
			keyURL, verr := validateSubURL(reqCtx, credOriginURL, uri, proxyURL)
			if verr != nil {
				fetchErr = fmt.Errorf("validate AES-128 key url %s: %w", uri, verr)
				return
			}
			keyHeaders := httpengine.ScopeHeadersForSubRequest(credOriginURL, keyURL, effectiveTaskHeaders)
			data, _, err := e.fetchBytesWithRetry(reqCtx, client, curUA, keyURL.String(), keyHeaders, nil, maxAESKeyBytes, taskLimiter)
			if err != nil {
				fetchErr = fmt.Errorf("fetch AES-128 key %s: %w", uri, err)
				return
			}
			if len(data) != int(maxAESKeyBytes) {
				fetchErr = fmt.Errorf("invalid AES-128 key length: %d", len(data))
				return
			}
			fetched = data
		}()
		return fetched, fetchErr
	}

	// Download (and decrypt if preceded by EXT-X-KEY) all unique fMP4 EXT-X-MAP init sections.
	initMapPaths := make(map[string]string) // initMap.cacheKey() -> local file path
	uniqueInitMaps := make([]*hlsInitMap, 0, 2)
	for _, seg := range pl.Segments {
		if seg.InitMap == nil {
			continue
		}
		ck := seg.InitMap.cacheKey()
		if _, exists := initMapPaths[ck]; !exists {
			idx := len(uniqueInitMaps)
			uniqueInitMaps = append(uniqueInitMaps, seg.InitMap)
			fileName := "init.mp4"
			if idx > 0 {
				fileName = fmt.Sprintf("init_%d.mp4", idx)
			}
			initMapPaths[ck] = filepath.Join(tmpDir, fileName)
		}
	}

	for _, im := range uniqueInitMaps {
		localPath := initMapPaths[im.cacheKey()]
		if st, err := os.Stat(localPath); err == nil && st.Size() > 0 {
			continue
		}
		mapURL, verr := validateSubURL(ctx, credOriginURL, im.URL, proxyURL)
		if verr != nil {
			return fmt.Errorf("validate init map url: %w", verr)
		}
		mapHeaders := httpengine.ScopeHeadersForSubRequest(credOriginURL, mapURL, effectiveTaskHeaders)
		initData, _, err := e.fetchBytesWithRetry(ctx, client, defaultUA, mapURL.String(), mapHeaders, im.ByteRange, maxPlaylistBytes, taskLimiter)
		if err != nil {
			return fmt.Errorf("download init map: %w", err)
		}
		if im.Key != nil {
			if !strings.EqualFold(im.Key.Method, "AES-128") {
				return fmt.Errorf("init map uses unsupported HLS encryption method %q", im.Key.Method)
			}
			keyBytes, kerr := getKey(ctx, im.Key.URI)
			if kerr != nil {
				return kerr
			}
			iv := im.Key.IV
			if len(iv) != 16 {
				iv = make([]byte, 16)
				binary.BigEndian.PutUint64(iv[8:], im.SeqNum)
			}
			decrypted, derr := decryptAES128CBC(initData, keyBytes, iv)
			if derr != nil {
				return fmt.Errorf("decrypt init map: %w", derr)
			}
			initData = decrypted
		}
		tmpInit := localPath + ".tmp"
		if err := os.WriteFile(tmpInit, initData, 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmpInit, localPath); err != nil {
			_ = os.Remove(tmpInit)
			return err
		}
	}

	hasInitMaps := len(uniqueInitMaps) > 0
	singleInitPath := ""
	if len(uniqueInitMaps) == 1 {
		singleInitPath = initMapPaths[uniqueInitMaps[0].cacheKey()]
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
		if dlBytes < 0 {
			dlBytes = 0
		}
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

	// Stream job dispatch instead of allocating a len(pending)-sized channel upfront.
	jobs := make(chan hlsSegment, concurrency*2)
	go func() {
		defer close(jobs)
		for _, seg := range pending {
			select {
			case jobs <- seg:
			case <-dlCtx.Done():
				return
			}
		}
	}()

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
				err := e.downloadSegment(dlCtx, client, proxyURL, credOriginURL, seg, effectiveTaskHeaders, tmpDir, getKey, taskLimiter, &downloadedBytes)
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

	emitProgress(0, true, task.FilePath, task.Filename)

	outName := task.Filename
	if outName == "" {
		outName = "video_" + task.ID + ".mp4"
	}
	stem, _ := util.StripKnownHLSExtension(outName)
	if stem == "" {
		stem = "video_" + task.ID
	}

	var finalPath string
	var finalName string
	_, ffmpegPath, _ := e.getConfig()

	if ffmpegPath != "" && !hasInitMaps {
		targetName := stem + ".mp4"
		if strings.EqualFold(filepath.Ext(outName), ".mp4") {
			targetName = outName
		}
		tmpRemux := filepath.Join(tmpDir, "remuxed.mp4")
		if err := e.remuxWithFFmpeg(ctx, ffmpegPath, tmpDir, totalSegs, tmpRemux); err == nil {
			if ctx.Err() != nil {
				_ = os.Remove(tmpRemux)
				return ctx.Err()
			}
			claimedPath, _, claimFile, cerr := util.CreateUniquePartFile(task.SaveDir, targetName)
			if cerr != nil {
				_ = os.Remove(tmpRemux)
				return fmt.Errorf("reserve hls output path: %w", cerr)
			}
			claimPart := claimedPath + ".vdlpart"
			_ = claimFile.Close()
			finalPath, finalName, rerr := util.FinalizePartFileNoReplace(tmpRemux, claimedPath)
			_ = os.Remove(claimPart)
			if rerr != nil {
				_ = os.Remove(tmpRemux)
				return fmt.Errorf("finalize remuxed hls file: %w", rerr)
			}
			_ = os.RemoveAll(tmpDir)
			_ = util.WriteMarkOfTheWeb(finalPath, finalURL, task.Referer)
			if st, err := os.Stat(finalPath); err == nil {
				atomic.StoreInt64(&downloadedBytes, st.Size())
			}
			emitProgress(0, false, finalPath, finalName)
			return nil
		}
		_ = os.Remove(tmpRemux)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	// Fallback / fMP4 direct concatenation (cancel-aware, multi-init-aware, atomically finalized without overwrite).
	fallbackExt := ".ts"
	if hasInitMaps {
		fallbackExt = ".mp4"
	}
	claimedPath, claimedName, partFile, cerr := util.CreateUniquePartFile(task.SaveDir, stem+fallbackExt)
	if cerr != nil {
		return fmt.Errorf("reserve hls concat file: %w", cerr)
	}
	finalPath, finalName = claimedPath, claimedName

	var concatErr error
	if len(uniqueInitMaps) > 1 {
		finalPath, finalName, concatErr = concatMultiInitSegmentsIntoFile(ctx, tmpDir, pl.Segments, initMapPaths, partFile, claimedPath+".vdlpart", claimedPath)
	} else {
		finalPath, finalName, concatErr = concatSegmentsIntoFileNoReplace(ctx, tmpDir, singleInitPath, totalSegs, partFile, claimedPath+".vdlpart", claimedPath)
	}
	if concatErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("merge hls segments: %w", concatErr)
	}
	_ = os.RemoveAll(tmpDir)
	_ = util.WriteMarkOfTheWeb(finalPath, finalURL, task.Referer)
	if st, err := os.Stat(finalPath); err == nil {
		atomic.StoreInt64(&downloadedBytes, st.Size())
	}
	emitProgress(0, false, finalPath, finalName)
	return nil
}

// streamingCBCDecrypter decrypts an AES-128-CBC stream into dst with ZERO per-Write heap allocations,
// holding back the last full 16-byte ciphertext block until Flush() verifies strict PKCS#7 padding.
type streamingCBCDecrypter struct {
	mode       cipher.BlockMode
	dst        io.Writer
	pending    [aes.BlockSize]byte
	pendingLen int
	hasHeld    bool
	held       [aes.BlockSize]byte
	scratch    []byte
	err        error
}

func newStreamingCBCDecrypter(dst io.Writer, key, iv []byte) (*streamingCBCDecrypter, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("invalid AES-128 IV length: %d", len(iv))
	}
	return &streamingCBCDecrypter{
		mode:    cipher.NewCBCDecrypter(block, iv),
		dst:     dst,
		scratch: make([]byte, 64*1024),
	}, nil
}

func (d *streamingCBCDecrypter) Write(p []byte) (int, error) {
	if d.err != nil {
		return 0, d.err
	}
	totalIn := len(p)
	if totalIn == 0 {
		return 0, nil
	}

	outPos := 0
	flushScratch := func() error {
		if outPos == 0 {
			return nil
		}
		if _, err := d.dst.Write(d.scratch[:outPos]); err != nil {
			d.err = err
			return err
		}
		outPos = 0
		return nil
	}
	pushHeldAndSwap := func(nextBlk []byte) error {
		if d.hasHeld {
			if outPos+aes.BlockSize > len(d.scratch) {
				if err := flushScratch(); err != nil {
					return err
				}
			}
			d.mode.CryptBlocks(d.scratch[outPos:outPos+aes.BlockSize], d.held[:])
			outPos += aes.BlockSize
		}
		copy(d.held[:], nextBlk[:aes.BlockSize])
		d.hasHeld = true
		return nil
	}

	// 1. Complete any partial bridge block in d.pending without allocating.
	if d.pendingLen > 0 {
		need := aes.BlockSize - d.pendingLen
		if len(p) < need {
			copy(d.pending[d.pendingLen:], p)
			d.pendingLen += len(p)
			return totalIn, nil
		}
		copy(d.pending[d.pendingLen:], p[:need])
		p = p[need:]
		d.pendingLen = 0
		if err := pushHeldAndSwap(d.pending[:]); err != nil {
			return 0, err
		}
	}

	// 2. Process full aligned blocks directly from p into pre-allocated d.scratch.
	if len(p) >= aes.BlockSize {
		if len(p) < 2*aes.BlockSize {
			if err := pushHeldAndSwap(p[:aes.BlockSize]); err != nil {
				return 0, err
			}
			p = p[aes.BlockSize:]
		} else {
			if d.hasHeld {
				if outPos+aes.BlockSize > len(d.scratch) {
					if err := flushScratch(); err != nil {
						return 0, err
					}
				}
				d.mode.CryptBlocks(d.scratch[outPos:outPos+aes.BlockSize], d.held[:])
				outPos += aes.BlockSize
				d.hasHeld = false
			}
			fullBytes := (len(p) / aes.BlockSize) * aes.BlockSize
			decryptLen := fullBytes - aes.BlockSize
			for off := 0; off < decryptLen; {
				avail := ((len(d.scratch) - outPos) / aes.BlockSize) * aes.BlockSize
				if avail == 0 {
					if err := flushScratch(); err != nil {
						return 0, err
					}
					avail = (len(d.scratch) / aes.BlockSize) * aes.BlockSize
				}
				n := decryptLen - off
				if n > avail {
					n = avail
				}
				d.mode.CryptBlocks(d.scratch[outPos:outPos+n], p[off:off+n])
				outPos += n
				off += n
			}
			copy(d.held[:], p[decryptLen:fullBytes])
			d.hasHeld = true
			p = p[fullBytes:]
		}
	}

	if err := flushScratch(); err != nil {
		return 0, err
	}
	if len(p) > 0 {
		d.pendingLen = copy(d.pending[:], p)
	}
	return totalIn, nil
}

func (d *streamingCBCDecrypter) Flush() error {
	if d.err != nil {
		return d.err
	}
	if d.pendingLen != 0 || !d.hasHeld {
		return fmt.Errorf("ciphertext length not multiple of %d", aes.BlockSize)
	}
	var out [aes.BlockSize]byte
	d.mode.CryptBlocks(out[:], d.held[:])
	d.hasHeld = false

	padLen := int(out[aes.BlockSize-1])
	if padLen <= 0 || padLen > aes.BlockSize {
		return fmt.Errorf("invalid PKCS#7 padding length: %d", padLen)
	}
	for i := aes.BlockSize - padLen; i < aes.BlockSize; i++ {
		if int(out[i]) != padLen {
			return fmt.Errorf("invalid PKCS#7 padding (wrong AES key or corrupted segment)")
		}
	}
	unpadded := out[:aes.BlockSize-padLen]
	if len(unpadded) > 0 {
		if _, err := d.dst.Write(unpadded); err != nil {
			d.err = err
			return err
		}
	}
	return nil
}

var errHLSNonRetryable = errors.New("non-retryable HLS error")

func (e *Engine) downloadSegment(
	ctx context.Context,
	client *http.Client,
	clientProxyURL string,
	credOriginURL *url.URL,
	seg hlsSegment,
	headers map[string]string,
	tmpDir string,
	getKey func(ctx context.Context, uri string) ([]byte, error),
	taskLimiter *engine.SpeedLimiter,
	downloadedBytes *int64,
) error {
	defaultUA, _, _ := e.getConfig()
	segURL, verr := validateSubURL(ctx, credOriginURL, seg.URL, clientProxyURL)
	if verr != nil {
		return fmt.Errorf("segment %d blocked: %w", seg.Index, verr)
	}
	scopedHeaders := httpengine.ScopeHeadersForSubRequest(credOriginURL, segURL, headers)

	var keyBytes, iv []byte
	if seg.Key != nil {
		if !strings.EqualFold(seg.Key.Method, "AES-128") {
			return fmt.Errorf("segment %d uses unsupported HLS encryption method %q", seg.Index, seg.Key.Method)
		}
		var kerr error
		keyBytes, kerr = getKey(ctx, seg.Key.URI)
		if kerr != nil {
			return kerr
		}
		iv = seg.Key.IV
		if len(iv) != 16 {
			iv = make([]byte, 16)
			binary.BigEndian.PutUint64(iv[8:], seg.SeqNum)
		}
	}

	segPath := filepath.Join(tmpDir, fmt.Sprintf("seg_%06d.ts", seg.Index))
	partPath := segPath + ".tmp"

	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		retryAfter, err := e.streamSegmentToFile(ctx, client, defaultUA, segURL.String(), scopedHeaders, seg.ByteRange, keyBytes, iv, partPath, taskLimiter, downloadedBytes)
		if err != nil {
			_ = os.Remove(partPath)
			if errors.Is(err, errHLSNonRetryable) || httpengine.IsNonRetryableNetError(err) {
				return fmt.Errorf("segment %d failed: %w", seg.Index, err)
			}
			lastErr = err
			if attempt < 3 {
				if berr := engine.BackoffSleep(ctx, attempt, retryAfter); berr != nil {
					return berr
				}
			}
			continue
		}
		if err := os.Rename(partPath, segPath); err != nil {
			_ = os.Remove(partPath)
			return err
		}
		return nil
	}
	return fmt.Errorf("segment %d failed: %w", seg.Index, lastErr)
}

func (e *Engine) streamSegmentToFile(
	ctx context.Context,
	client *http.Client,
	defaultUA string,
	rawURL string,
	headers map[string]string,
	byteRange *hlsByteRange,
	keyBytes, iv []byte,
	partPath string,
	taskLimiter *engine.SpeedLimiter,
	downloadedBytes *int64,
) (time.Duration, error) {
	if byteRange != nil && byteRange.Length > maxSegmentBytes {
		return 0, fmt.Errorf("%w: HLS byte-range segment length %d exceeds maximum allowed size (%d bytes)", errHLSNonRetryable, byteRange.Length, maxSegmentBytes)
	}

	outFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, fmt.Errorf("%w: create segment file: %v", errHLSNonRetryable, err)
	}
	fileClosed := false
	closeOut := func() {
		if !fileClosed {
			fileClosed = true
			_ = outFile.Close()
		}
	}
	defer closeOut()

	var writer io.Writer = outFile
	var decrypter *streamingCBCDecrypter
	if len(keyBytes) > 0 {
		decrypter, err = newStreamingCBCDecrypter(outFile, keyBytes, iv)
		if err != nil {
			return 0, fmt.Errorf("%w: %v", errHLSNonRetryable, err)
		}
		writer = decrypter
	}

	var attemptBytes int64
	rollback := func() {
		if attemptBytes > 0 {
			atomic.AddInt64(downloadedBytes, -attemptBytes)
			attemptBytes = 0
		}
	}

	limit := maxSegmentBytes
	if byteRange != nil && byteRange.Length < limit {
		limit = byteRange.Length
	}
	curOffset := int64(0)
	rangeEnd := int64(-1)
	if byteRange != nil {
		curOffset = byteRange.Offset
		rangeEnd = byteRange.Offset + byteRange.Length - 1
	}

	tmp := make([]byte, 64*1024)
	tinyChunks := 0

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			rollback()
			return 0, fmt.Errorf("%w: %v", errHLSNonRetryable, err)
		}
		httpengine.ApplyHeaders(req, headers, defaultUA)
		if byteRange != nil {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", curOffset, rangeEnd))
		}

		resp, err := client.Do(req)
		if err != nil {
			rollback()
			return 0, err
		}

		retryAfter, chunkRead, nextOffset, done, serr := func() (time.Duration, int64, int64, bool, error) {
			defer resp.Body.Close()

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				ra, _ := engine.ParseRetryAfter(resp.Header)
				if !engine.IsRetryableHTTPStatus(resp.StatusCode) {
					return 0, 0, curOffset, true, fmt.Errorf("%w: HTTP %d", errHLSNonRetryable, resp.StatusCode)
				}
				return ra, 0, curOffset, true, fmt.Errorf("HTTP %d", resp.StatusCode)
			}

			chunkExpected := int64(-1)
			chunkEnd := rangeEnd
			if byteRange != nil {
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
					return 0, 0, curOffset, true, fmt.Errorf("%w: unexpected HTTP %d for EXT-X-BYTERANGE", errHLSNonRetryable, resp.StatusCode)
				}
				if resp.StatusCode == http.StatusOK {
					if curOffset > 0 || byteRange.Offset > 0 || resp.ContentLength < 0 || resp.ContentLength != byteRange.Length {
						return 0, 0, curOffset, true, fmt.Errorf("%w: server ignored Range header for EXT-X-BYTERANGE segment (HTTP 200)", errHLSNonRetryable)
					}
					chunkExpected = byteRange.Length
				} else {
					crStart, crEnd, _, crOK := httpengine.ParseContentRange(resp.Header.Get("Content-Range"))
					if !crOK || crStart != curOffset || crEnd < curOffset || crEnd > rangeEnd {
						return 0, 0, curOffset, true, fmt.Errorf("%w: unexpected Content-Range %q for EXT-X-BYTERANGE %d-%d", errHLSNonRetryable, resp.Header.Get("Content-Range"), curOffset, rangeEnd)
					}
					chunkEnd = crEnd
					chunkExpected = crEnd - curOffset + 1
				}
			}

			remLimit := limit - attemptBytes
			if resp.ContentLength > remLimit {
				return 0, 0, curOffset, true, fmt.Errorf("%w: HLS segment size %d exceeds maximum allowed size (%d bytes)", errHLSNonRetryable, resp.ContentLength, limit)
			}

			var readThisResp int64
			for {
				n, rerr := resp.Body.Read(tmp)
				if n > 0 {
					if attemptBytes+int64(n) > limit {
						return 0, readThisResp, curOffset, true, fmt.Errorf("%w: HLS segment exceeds maximum allowed size (%d bytes)", errHLSNonRetryable, limit)
					}
					if taskLimiter != nil {
						if err := taskLimiter.WaitN(ctx, n); err != nil {
							return 0, readThisResp, curOffset, true, err
						}
					}
					if e.globalLimiter != nil {
						if err := e.globalLimiter.WaitN(ctx, n); err != nil {
							return 0, readThisResp, curOffset, true, err
						}
					}
					if _, werr := writer.Write(tmp[:n]); werr != nil {
						return 0, readThisResp, curOffset, true, fmt.Errorf("%w: write segment: %v", errHLSNonRetryable, werr)
					}
					readThisResp += int64(n)
					attemptBytes += int64(n)
					atomic.AddInt64(downloadedBytes, int64(n))
				}
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						break
					}
					return 0, readThisResp, curOffset, true, rerr
				}
			}

			if chunkExpected >= 0 && readThisResp != chunkExpected {
				return 0, readThisResp, curOffset, true, fmt.Errorf("short EXT-X-BYTERANGE chunk: got %d bytes, want %d", readThisResp, chunkExpected)
			}
			if byteRange != nil && resp.StatusCode == http.StatusPartialContent && chunkEnd < rangeEnd {
				return 0, readThisResp, chunkEnd + 1, false, nil
			}
			return 0, readThisResp, rangeEnd + 1, true, nil
		}()
		if serr != nil {
			rollback()
			return retryAfter, serr
		}
		if done {
			break
		}
		// Server legally capped this 206 chunk below rangeEnd; guard against micro-chunk tarpits.
		if chunkRead < 16*1024 {
			tinyChunks++
			if tinyChunks > 20 {
				rollback()
				return 0, fmt.Errorf("%w: too many tiny 206 chunks for EXT-X-BYTERANGE", errHLSNonRetryable)
			}
		} else {
			tinyChunks = 0
		}
		curOffset = nextOffset
	}

	if attemptBytes == 0 {
		return 0, fmt.Errorf("empty HLS media segment (0 bytes)")
	}
	if byteRange != nil && attemptBytes != byteRange.Length {
		rollback()
		return 0, fmt.Errorf("short EXT-X-BYTERANGE segment: got %d bytes, want %d", attemptBytes, byteRange.Length)
	}
	if decrypter != nil {
		if err := decrypter.Flush(); err != nil {
			rollback()
			return 0, fmt.Errorf("%w: decrypt segment: %v", errHLSNonRetryable, err)
		}
	}
	if err := outFile.Close(); err != nil {
		fileClosed = true
		rollback()
		return 0, fmt.Errorf("%w: close segment: %v", errHLSNonRetryable, err)
	}
	fileClosed = true
	return 0, nil
}

func (e *Engine) fetchBytesWithRetry(
	ctx context.Context,
	client *http.Client,
	defaultUA string,
	rawURL string,
	headers map[string]string,
	byteRange *hlsByteRange,
	maxLimit int64,
	taskLimiter *engine.SpeedLimiter,
) ([]byte, string, error) {
	data, finalURL, _, err := e.fetchBytesWithRetryTaint(ctx, client, defaultUA, rawURL, headers, byteRange, maxLimit, taskLimiter)
	return data, finalURL, err
}

func (e *Engine) fetchBytesWithRetryTaint(
	ctx context.Context,
	client *http.Client,
	defaultUA string,
	rawURL string,
	headers map[string]string,
	byteRange *hlsByteRange,
	maxLimit int64,
	taskLimiter *engine.SpeedLimiter,
) ([]byte, string, int, error) {
	var lastErr error
	var lastURL = rawURL
	var lastTaintLevel int
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return nil, lastURL, lastTaintLevel, ctx.Err()
		}
		data, finalURL, taintLevel, retryAfter, err := e.fetchBytesOnce(ctx, client, defaultUA, rawURL, headers, byteRange, maxLimit, taskLimiter)
		lastURL = finalURL
		lastTaintLevel = taintLevel
		if err == nil {
			return data, finalURL, taintLevel, nil
		}
		if errors.Is(err, errHLSNonRetryable) || httpengine.IsNonRetryableNetError(err) {
			return nil, finalURL, taintLevel, err
		}
		lastErr = err
		if attempt < 2 {
			if berr := engine.BackoffSleep(ctx, attempt, retryAfter); berr != nil {
				return nil, finalURL, taintLevel, berr
			}
		}
	}
	return nil, lastURL, lastTaintLevel, lastErr
}

func (e *Engine) fetchBytesOnce(
	ctx context.Context,
	client *http.Client,
	defaultUA string,
	rawURL string,
	headers map[string]string,
	byteRange *hlsByteRange,
	maxLimit int64,
	taskLimiter *engine.SpeedLimiter,
) ([]byte, string, int, time.Duration, error) {
	limit := maxLimit
	if limit <= 0 {
		limit = maxPlaylistBytes
	}
	if byteRange != nil {
		if byteRange.Length > limit {
			return nil, rawURL, 0, 0, fmt.Errorf("%w: EXT-X-MAP BYTERANGE length %d exceeds limit (%d bytes)", errHLSNonRetryable, byteRange.Length, limit)
		}
		limit = byteRange.Length
	}

	curOffset := int64(0)
	rangeEnd := int64(-1)
	if byteRange != nil {
		curOffset = byteRange.Offset
		rangeEnd = byteRange.Offset + byteRange.Length - 1
	}

	var out []byte
	finalURL := rawURL
	maxTaintLevel := 0
	tinyChunks := 0

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, rawURL, maxTaintLevel, 0, fmt.Errorf("%w: %v", errHLSNonRetryable, err)
		}
		httpengine.ApplyHeaders(req, headers, defaultUA)
		if byteRange != nil {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", curOffset, rangeEnd))
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, rawURL, maxTaintLevel, 0, err
		}
		if lvl := httpengine.ResponseRedirectTaintLevel(resp); lvl > maxTaintLevel {
			maxTaintLevel = lvl
		}

		chunkData, reqFinalURL, retryAfter, nextOffset, done, ferr := func() ([]byte, string, time.Duration, int64, bool, error) {
			defer resp.Body.Close()

			fURL := rawURL
			if resp.Request != nil && resp.Request.URL != nil {
				fURL = resp.Request.URL.String()
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				ra, _ := engine.ParseRetryAfter(resp.Header)
				if !engine.IsRetryableHTTPStatus(resp.StatusCode) {
					return nil, fURL, 0, curOffset, true, fmt.Errorf("%w: HTTP %d %s", errHLSNonRetryable, resp.StatusCode, resp.Status)
				}
				return nil, fURL, ra, curOffset, true, fmt.Errorf("HTTP %d %s", resp.StatusCode, resp.Status)
			}

			chunkExpected := int64(-1)
			chunkEnd := rangeEnd
			if byteRange != nil {
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
					return nil, fURL, 0, curOffset, true, fmt.Errorf("%w: unexpected HTTP %d for EXT-X-MAP BYTERANGE", errHLSNonRetryable, resp.StatusCode)
				}
				if resp.StatusCode == http.StatusOK {
					if curOffset > 0 || byteRange.Offset > 0 || resp.ContentLength < 0 || resp.ContentLength != byteRange.Length {
						return nil, fURL, 0, curOffset, true, fmt.Errorf("%w: server ignored Range header for EXT-X-MAP BYTERANGE (HTTP 200)", errHLSNonRetryable)
					}
					chunkExpected = byteRange.Length
				} else {
					crStart, crEnd, _, crOK := httpengine.ParseContentRange(resp.Header.Get("Content-Range"))
					if !crOK || crStart != curOffset || crEnd < curOffset || crEnd > rangeEnd {
						return nil, fURL, 0, curOffset, true, fmt.Errorf("%w: unexpected Content-Range %q for EXT-X-MAP BYTERANGE", errHLSNonRetryable, resp.Header.Get("Content-Range"))
					}
					chunkEnd = crEnd
					chunkExpected = crEnd - curOffset + 1
				}
			}

			remLimit := limit - int64(len(out))
			if resp.ContentLength > remLimit {
				return nil, fURL, 0, curOffset, true, fmt.Errorf("%w: %w: response size %d exceeds limit (%d bytes)", errHLSNonRetryable, errHLSResponseTooLarge, resp.ContentLength, limit)
			}
			data, rerr := io.ReadAll(io.LimitReader(resp.Body, remLimit+1))
			if rerr != nil {
				return nil, fURL, 0, curOffset, true, rerr
			}
			if int64(len(data)) > remLimit {
				return nil, fURL, 0, curOffset, true, fmt.Errorf("%w: %w: response exceeds maximum allowed size (%d bytes)", errHLSNonRetryable, errHLSResponseTooLarge, limit)
			}
			if chunkExpected >= 0 && int64(len(data)) != chunkExpected {
				return nil, fURL, 0, curOffset, true, fmt.Errorf("short EXT-X-MAP BYTERANGE response: got %d bytes, want %d", len(data), chunkExpected)
			}
			if len(data) > 0 {
				if taskLimiter != nil {
					if err := taskLimiter.WaitN(ctx, len(data)); err != nil {
						return nil, fURL, 0, curOffset, true, err
					}
				}
				if e.globalLimiter != nil {
					if err := e.globalLimiter.WaitN(ctx, len(data)); err != nil {
						return nil, fURL, 0, curOffset, true, err
					}
				}
			}
			if byteRange != nil && resp.StatusCode == http.StatusPartialContent && chunkEnd < rangeEnd {
				return data, fURL, 0, chunkEnd + 1, false, nil
			}
			return data, fURL, 0, rangeEnd + 1, true, nil
		}()

		finalURL = reqFinalURL
		if ferr != nil {
			return nil, finalURL, maxTaintLevel, retryAfter, ferr
		}
		out = append(out, chunkData...)
		if done {
			break
		}
		if len(chunkData) < 16*1024 {
			tinyChunks++
			if tinyChunks > 20 {
				return nil, finalURL, maxTaintLevel, 0, fmt.Errorf("%w: too many tiny 206 chunks for EXT-X-MAP BYTERANGE", errHLSNonRetryable)
			}
		} else {
			tinyChunks = 0
		}
		curOffset = nextOffset
	}

	if byteRange != nil && int64(len(out)) != byteRange.Length {
		return nil, finalURL, maxTaintLevel, 0, fmt.Errorf("short EXT-X-MAP BYTERANGE: got %d bytes, want %d", len(out), byteRange.Length)
	}
	return out, finalURL, maxTaintLevel, 0, nil
}

func (e *Engine) remuxWithFFmpeg(ctx context.Context, ffmpegPath, tmpDir string, totalSegs int, outPath string) error {
	absTmpDir, err := filepath.Abs(filepath.Clean(tmpDir))
	if err != nil {
		return err
	}
	absOutPath, err := filepath.Abs(filepath.Clean(outPath))
	if err != nil {
		return err
	}
	listPath := filepath.Join(absTmpDir, "concat.txt")
	var sb strings.Builder
	for i := 0; i < totalSegs; i++ {
		fmt.Fprintf(&sb, "file 'seg_%06d.ts'\n", i)
	}
	if err := os.WriteFile(listPath, []byte(sb.String()), 0o644); err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "concat", "-safe", "1", "-i", listPath,
		"-c", "copy", "-bsf:a", "aac_adtstoasc",
		absOutPath,
	)
	configureHiddenCmd(cmd)
	if err := cmd.Run(); err == nil {
		return nil
	}
	if ctx.Err() != nil {
		_ = os.Remove(absOutPath)
		return ctx.Err()
	}

	_ = os.Remove(absOutPath)
	cmd2 := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "concat", "-safe", "1", "-i", listPath,
		"-c", "copy",
		absOutPath,
	)
	configureHiddenCmd(cmd2)
	return cmd2.Run()
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			return rerr
		}
	}
}

func concatSegments(ctx context.Context, tmpDir, initMapPath string, totalSegs int, outPath string) error {
	tmpOut := outPath + ".vdlpart"
	out, err := os.OpenFile(tmpOut, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, _, err = concatSegmentsIntoFileNoReplace(ctx, tmpDir, initMapPath, totalSegs, out, tmpOut, outPath)
	return err
}

func concatSegmentsIntoFileNoReplace(ctx context.Context, tmpDir, initMapPath string, totalSegs int, out *os.File, tmpOut, outPath string) (string, string, error) {
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmpOut)
	}

	buf := make([]byte, 64*1024)

	if initMapPath != "" {
		in, err := os.Open(initMapPath)
		if err != nil {
			cleanup()
			return "", "", err
		}
		err = copyWithContext(ctx, out, in, buf)
		_ = in.Close()
		if err != nil {
			cleanup()
			return "", "", err
		}
	}

	for i := 0; i < totalSegs; i++ {
		if err := ctx.Err(); err != nil {
			cleanup()
			return "", "", err
		}
		segPath := filepath.Join(tmpDir, fmt.Sprintf("seg_%06d.ts", i))
		in, err := os.Open(segPath)
		if err != nil {
			cleanup()
			return "", "", err
		}
		err = copyWithContext(ctx, out, in, buf)
		_ = in.Close()
		if err != nil {
			cleanup()
			return "", "", err
		}
	}

	if err := ctx.Err(); err != nil {
		cleanup()
		return "", "", err
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return "", "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpOut)
		return "", "", err
	}
	finalPath, finalName, err := util.FinalizePartFileNoReplace(tmpOut, outPath)
	if err != nil {
		_ = os.Remove(tmpOut)
		return "", "", err
	}
	return finalPath, finalName, nil
}

func concatMultiInitSegmentsIntoFile(ctx context.Context, tmpDir string, segs []hlsSegment, initMapPaths map[string]string, out *os.File, tmpOut, outPath string) (string, string, error) {
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmpOut)
	}

	buf := make([]byte, 64*1024)
	lastInitKey := ""
	for _, seg := range segs {
		if err := ctx.Err(); err != nil {
			cleanup()
			return "", "", err
		}
		if seg.InitMap != nil {
			ck := seg.InitMap.cacheKey()
			if ck != lastInitKey {
				lastInitKey = ck
				if p := initMapPaths[ck]; p != "" {
					in, err := os.Open(p)
					if err != nil {
						cleanup()
						return "", "", err
					}
					err = copyWithContext(ctx, out, in, buf)
					_ = in.Close()
					if err != nil {
						cleanup()
						return "", "", err
					}
				}
			}
		}
		segPath := filepath.Join(tmpDir, fmt.Sprintf("seg_%06d.ts", seg.Index))
		in, err := os.Open(segPath)
		if err != nil {
			cleanup()
			return "", "", err
		}
		err = copyWithContext(ctx, out, in, buf)
		_ = in.Close()
		if err != nil {
			cleanup()
			return "", "", err
		}
	}

	if err := ctx.Err(); err != nil {
		cleanup()
		return "", "", err
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return "", "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpOut)
		return "", "", err
	}
	finalPath, finalName, err := util.FinalizePartFileNoReplace(tmpOut, outPath)
	if err != nil {
		_ = os.Remove(tmpOut)
		return "", "", err
	}
	return finalPath, finalName, nil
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

func parseHexIV(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "0x") {
		lower = lower[2:]
	}
	if len(lower) == 0 || len(lower) > 32 {
		return nil, fmt.Errorf("invalid HLS IV length: %q", raw)
	}
	padded := strings.Repeat("0", 32-len(lower)) + lower
	b, err := hex.DecodeString(padded)
	if err != nil || len(b) != 16 {
		return nil, fmt.Errorf("invalid HLS IV hex %q", raw)
	}
	return b, nil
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
		if offset > math.MaxInt64-length {
			return 0, 0, false, fmt.Errorf("byterange offset+length overflow: %q", spec)
		}
		return length, offset, true, nil
	}
	return length, 0, false, nil
}

func parseM3U8(content, baseURLStr string) (*parsedPlaylist, error) {
	// Strip UTF-8 BOM so line 1 "\xef\xbb\xbf#EXTM3U" is never misparsed as Segment 0 (shifting AES IVs).
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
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
	var currentInitMap *hlsInitMap
	var allInitMaps []*hlsInitMap
	var sawHeader bool
	var hasPendingExtInf bool
	var sawUnsupportedDRMKey bool
	var keyGroupConsumed bool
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
		if !sawHeader {
			if line != "#EXTM3U" {
				return nil, fmt.Errorf("%w: missing #EXTM3U header", ErrInvalidPlaylist)
			}
			sawHeader = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			switch {
			case line == "#EXT-X-DISCONTINUITY":
				keyGroupConsumed = true
			case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
				val := strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")
				if v, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64); err == nil {
					pl.MediaSequence = v
				}
			case strings.HasPrefix(line, "#EXT-X-KEY:"):
				// A new #EXT-X-KEY block after segments/maps consumed the prior key group starts a fresh key rotation
				// so a subsequent DRM-only key group cannot inherit a stale pre-roll identity AES-128 key.
				if keyGroupConsumed {
					currentKey = nil
					sawUnsupportedDRMKey = false
					keyGroupConsumed = false
				}
				attrs := parseAttrList(strings.TrimPrefix(line, "#EXT-X-KEY:"))
				method := strings.ToUpper(strings.TrimSpace(attrs["METHOD"]))
				keyFormat := strings.TrimSpace(attrs["KEYFORMAT"])
				if keyFormat != "" && !strings.EqualFold(keyFormat, "identity") {
					// Skip non-identity DRM key tags (e.g. FairPlay/Widevine) without clobbering a
					// sibling KEYFORMAT="identity" AES-128 tag; fail only if segments lack an identity key (R14-17).
					if method != "NONE" && method != "" {
						sawUnsupportedDRMKey = true
					}
					continue
				}
				if method == "NONE" || method == "" {
					currentKey = nil
					sawUnsupportedDRMKey = false
				} else if method != "AES-128" {
					return nil, fmt.Errorf("unsupported HLS encryption method %q (only AES-128 is supported)", method)
				} else {
					uri := strings.TrimSpace(attrs["URI"])
					if uri == "" {
						return nil, fmt.Errorf("HLS AES-128 key missing URI")
					}
					iv, ivErr := parseHexIV(attrs["IV"])
					if ivErr != nil {
						return nil, ivErr
					}
					currentKey = &hlsKey{
						Method: method,
						URI:    resolve(uri),
						IV:     iv,
					}
					pl.Encrypted = true
				}
			case strings.HasPrefix(line, "#EXT-X-MAP:"):
				attrs := parseAttrList(strings.TrimPrefix(line, "#EXT-X-MAP:"))
				if uri := attrs["URI"]; uri != "" {
					var br *hlsByteRange
					if brSpec := attrs["BYTERANGE"]; brSpec != "" {
						length, offset, hasOffset, berr := parseByteRangeSpec(brSpec)
						if berr != nil {
							return nil, fmt.Errorf("invalid #EXT-X-MAP BYTERANGE: %w", berr)
						}
						if !hasOffset {
							offset = 0
						}
						br = &hlsByteRange{Offset: offset, Length: length}
					}
					var keyCopy *hlsKey
					if currentKey != nil {
						kc := *currentKey
						keyCopy = &kc
						keyGroupConsumed = true
					} else if sawUnsupportedDRMKey {
						return nil, fmt.Errorf("unsupported HLS DRM keyformat on #EXT-X-MAP (only KEYFORMAT=\"identity\" AES-128 is supported)")
					}
					im := &hlsInitMap{
						URL:       resolve(uri),
						ByteRange: br,
						Key:       keyCopy,
						seqOffset: seqIdx,
					}
					allInitMaps = append(allInitMaps, im)
					currentInitMap = im
					// Keep top-level fields populated for backwards compatibility with callers/tests.
					pl.InitMapURL = im.URL
					pl.InitMapByteRange = im.ByteRange
					pl.InitMapKey = im.Key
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
				hasPendingExtInf = true
			}
			continue
		}

		// Non-comment URI line
		fullURI := resolve(line)
		if pendingVariant != nil {
			if len(pl.Variants) >= maxHLSVariants {
				return nil, fmt.Errorf("master playlist exceeds maximum allowed variants (%d)", maxHLSVariants)
			}
			pendingVariant.URL = fullURI
			pl.Variants = append(pl.Variants, *pendingVariant)
			pendingVariant = nil
			pendingByteRangeSpec = ""
			hasPendingExtInf = false
			continue
		}
		if !pl.IsMaster {
			if !hasPendingExtInf {
				return nil, fmt.Errorf("%w: unexpected URI line without #EXTINF", ErrInvalidPlaylist)
			}
			if len(pl.Segments) >= maxHLSSegments {
				return nil, fmt.Errorf("media playlist exceeds maximum allowed segments (%d)", maxHLSSegments)
			}
			var keyCopy *hlsKey
			if currentKey != nil {
				kc := *currentKey
				keyCopy = &kc
				keyGroupConsumed = true
			} else if sawUnsupportedDRMKey {
				return nil, fmt.Errorf("unsupported HLS DRM keyformat (only KEYFORMAT=\"identity\" AES-128 is supported)")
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
				if offset > math.MaxInt64-length {
					return nil, fmt.Errorf("byterange overflow on segment %d", len(pl.Segments))
				}
				br = &hlsByteRange{Offset: offset, Length: length}
				lastRangeEndByURI[fullURI] = offset + length
				pendingByteRangeSpec = ""
			}
			pl.Segments = append(pl.Segments, hlsSegment{
				Index:     len(pl.Segments),
				seqOffset: seqIdx,
				URL:       fullURI,
				Duration:  pendingDuration,
				Key:       keyCopy,
				ByteRange: br,
				InitMap:   currentInitMap,
			})
			seqIdx++
			pendingDuration = 0
			hasPendingExtInf = false
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan m3u8 playlist: %w", err)
	}
	if !sawHeader {
		return nil, fmt.Errorf("%w: missing #EXTM3U header", ErrInvalidPlaylist)
	}

	// Backfill final MediaSequence into every InitMap and Segment AFTER scanning finishes so an
	// #EXT-X-MAP appearing above #EXT-X-MEDIA-SEQUENCE receives the exact implicit AES-128 IV (R14-10).
	for _, im := range allInitMaps {
		im.SeqNum = pl.MediaSequence + im.seqOffset
	}
	for i := range pl.Segments {
		pl.Segments[i].SeqNum = pl.MediaSequence + pl.Segments[i].seqOffset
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
