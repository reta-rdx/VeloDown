package btengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/dialer"
	"github.com/anacrolix/torrent/iplist"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/net/proxy"
	"golang.org/x/time/rate"

	"velodown/internal/engine"
	httpengine "velodown/internal/engine/http"
	"velodown/internal/model"
	"velodown/internal/util"
)

const maxTorrentFiles = 20000

type ProgressUpdate struct {
	InfoHash    string
	InfoHashV2  string
	Filename    string
	SaveDir     string
	FilePath    string
	TotalSize   int64
	Downloaded  int64
	Uploaded    int64
	Speed       int64
	UploadSpeed int64
	ETA         int64
	Peers        int
	Seeds        int
	Ratio        float64
	Files        []model.BTFile
	FilesUpdated bool
	Seeding      bool
}

type Callbacks struct {
	OnProgress           func(update ProgressUpdate)
	CheckDuplicateHashes func(v1, v2 string) error
}

type Config struct {
	DataDir               string
	ProxyURL              string
	DownloadLimit         int64
	UploadLimit           int64
	DownloadLimiter       *rate.Limiter // optional shared global download limiter
	StopSeedingOnComplete bool
	SeedRatioLimit        float64
	DisableDHT            bool // primarily for isolated local unit tests
	AllowLoopbackPeers    bool // strictly for isolated local unit tests; false in production
	ListenPort            int  // 0 = random
}

type Engine struct {
	mu             sync.Mutex
	cfg            Config
	client         *torrent.Client
	clientProxy    string
	defaultStorage storage.ClientImplCloser
	closingDone    chan struct{}
	dlLimit        *rate.Limiter
	ownsDlLimit    bool
	ulLimit        *rate.Limiter
	activeHashes   map[string]string // normalized infoHash key -> active taskID
}

func canonicalProxy(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if norm, err := util.NormalizeProxyURL(s); err == nil {
		return norm
	}
	return s
}

func New(cfg Config) *Engine {
	cfg.ProxyURL = canonicalProxy(cfg.ProxyURL)
	dl := cfg.DownloadLimiter
	ownsDl := false
	if dl == nil {
		dl = rate.NewLimiter(rate.Inf, engine.MinSharedLimiterBurst)
		ownsDl = true
	}
	ul := rate.NewLimiter(rate.Inf, engine.MinSharedLimiterBurst)
	e := &Engine{
		cfg:          cfg,
		dlLimit:      dl,
		ownsDlLimit:  ownsDl,
		ulLimit:      ul,
		activeHashes: make(map[string]string),
	}
	e.SetRateLimits(cfg.DownloadLimit, cfg.UploadLimit)
	return e
}

func (e *Engine) SetRateLimits(downBytesPerSec, upBytesPerSec int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	prevDown := e.cfg.DownloadLimit
	prevUp := e.cfg.UploadLimit
	e.cfg.DownloadLimit = downBytesPerSec
	e.cfg.UploadLimit = upBytesPerSec
	// Only mutate dlLimit when owned locally; shared global limiter is managed by SpeedLimiter.
	if e.ownsDlLimit {
		engine.UpdateRateLimit(e.dlLimit, prevDown, downBytesPerSec)
	}
	engine.UpdateRateLimit(e.ulLimit, prevUp, upBytesPerSec)
}

func (e *Engine) UpdateProxy(proxyURL string) {
	proxyURL = canonicalProxy(proxyURL)
	e.mu.Lock()
	e.cfg.ProxyURL = proxyURL
	// Close any idle cached client whose proxy setting differs from cfg.ProxyURL and track closingDone
	// so a concurrent ensureClient() waits for BoltDB lock release before reopening (R3-02 / R8-01).
	if len(e.activeHashes) == 0 && e.client != nil && e.clientProxy != proxyURL {
		cl := e.client
		ds := e.defaultStorage
		prevClosing := e.closingDone
		done := make(chan struct{})
		e.client = nil
		e.defaultStorage = nil
		e.clientProxy = ""
		e.closingDone = done
		e.mu.Unlock()

		go func() {
			defer func() {
				e.mu.Lock()
				if e.closingDone == done {
					e.closingDone = nil
				}
				e.mu.Unlock()
				close(done)
			}()
			if prevClosing != nil {
				<-prevClosing
			}
			cl.Close()
			if ds != nil {
				_ = ds.Close()
			}
		}()
		return
	}
	e.mu.Unlock()
}

func (e *Engine) UpdateSeedingPolicy(stopOnComplete bool, ratioLimit float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.StopSeedingOnComplete = stopOnComplete
	e.cfg.SeedRatioLimit = ratioLimit
}

// restrictedPeerBlocklist implements torrent/iplist.Ranger using the unified httpengine IP
// classifier so peers cannot target unspecified, link-local, NAT64-embedded, or (in production) loopback IPs.
type restrictedPeerBlocklist struct {
	allowLoopback bool
}

func (b restrictedPeerBlocklist) Lookup(ip net.IP) (iplist.Range, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return iplist.Range{}, true
	}
	if err := httpengine.CheckRestrictedIP(addr, b.allowLoopback); err != nil {
		return iplist.Range{First: ip, Last: ip, Description: err.Error()}, true
	}
	return iplist.Range{}, false
}

func (b restrictedPeerBlocklist) NumRanges() int { return 6 }

// restrictedUDPPacketConn blocks direct-mode UDP tracker packets destined for loopback,
// link-local, unspecified (0.0.0.0/8), multicast, broadcast, or DNS-rebound restricted IPs (R14-09).
type restrictedUDPPacketConn struct {
	net.PacketConn
	allowLoopback bool
}

func (c *restrictedUDPPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	switch a := addr.(type) {
	case *net.UDPAddr:
		nip, ok := netip.AddrFromSlice(a.IP)
		if !ok {
			return 0, fmt.Errorf("blocked UDP tracker invalid IP %v", addr)
		}
		if a.Zone != "" {
			nip = nip.WithZone(a.Zone)
		}
		if err := httpengine.CheckRestrictedIP(nip, c.allowLoopback); err != nil {
			return 0, err
		}
	default:
		if err := httpengine.ValidateDialTarget(addr.String(), c.allowLoopback); err != nil {
			return 0, err
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

func validateTrackerURL(raw string, proxyActive, allowLoopback bool) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return httpengine.ValidateHTTPTarget(u, allowLoopback) == nil
	case "udp", "udp4", "udp6":
		if proxyActive {
			return false
		}
		_, portStr, serr := net.SplitHostPort(u.Host)
		if serr != nil || portStr == "" {
			return false
		}
		p, perr := strconv.Atoi(portStr)
		if perr != nil || p < 1 || p > 65535 {
			return false
		}
		return httpengine.ValidateDialTarget(u.Host, allowLoopback) == nil
	default:
		return false
	}
}
// validatedPeerDialer enforces httpengine.ValidateDialTarget on every peer address before
// forwarding through an HTTP CONNECT or SOCKS5 proxy dialer.
type validatedPeerDialer struct {
	inner         dialer.T
	allowLoopback bool
}

func (d *validatedPeerDialer) DialerNetwork() string {
	return d.inner.DialerNetwork()
}

func (d *validatedPeerDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	if err := httpengine.ValidateDialTarget(addr, d.allowLoopback); err != nil {
		return nil, err
	}
	return d.inner.Dial(ctx, addr)
}

// sanitizeTorrentSpec enforces peer, source, webseed, and tracker isolation in BOTH direct and
// proxy modes so magnet x.pe= hostnames/non-canonical IPs and xs= metainfo merges can never
// bypass IPBlocklist or trigger unproxied UDP DNS queries.
func sanitizeTorrentSpec(spec *torrent.TorrentSpec, proxyActive, allowLoopback bool) {
	if spec == nil {
		return
	}
	if len(spec.PeerAddrs) > 0 {
		keepPeers := make([]string, 0, len(spec.PeerAddrs))
		for _, pa := range spec.PeerAddrs {
			if httpengine.ValidateDialTarget(pa, allowLoopback) != nil {
				continue
			}
			host, port, err := net.SplitHostPort(strings.TrimSpace(pa))
			if err != nil || port == "" {
				continue
			}
			addr, isIP, malformed := httpengine.ParseHostAddr(host)
			if malformed {
				continue
			}
			if isIP {
				// Canonicalize non-canonical IPv4 (e.g. 127.1) and verify via CheckRestrictedIP.
				if httpengine.CheckRestrictedIP(addr, allowLoopback) != nil {
					continue
				}
				keepPeers = append(keepPeers, net.JoinHostPort(addr.String(), port))
				continue
			}
			// Only allow hostname peers when proxied (validatedPeerDialer + proxy resolve remotely);
			// in direct mode, reject hostname StringAddrs that bypass anacrolix's IPBlocklist.
			if proxyActive {
				keepPeers = append(keepPeers, pa)
			}
		}
		spec.PeerAddrs = keepPeers
	}
	if len(spec.Sources) > 0 {
		keepSources := make([]string, 0, len(spec.Sources))
		for _, src := range spec.Sources {
			if u, err := url.Parse(strings.TrimSpace(src)); err == nil && httpengine.ValidateHTTPTarget(u, allowLoopback) == nil {
				keepSources = append(keepSources, src)
			}
		}
		spec.Sources = keepSources
	}
	if len(spec.Webseeds) > 0 {
		keepSeeds := make([]string, 0, len(spec.Webseeds))
		for _, ws := range spec.Webseeds {
			if u, err := url.Parse(strings.TrimSpace(ws)); err == nil && httpengine.ValidateHTTPTarget(u, allowLoopback) == nil {
				keepSeeds = append(keepSeeds, ws)
			}
		}
		spec.Webseeds = keepSeeds
	}
	if proxyActive {
		spec.DhtNodes = nil
	}
	if len(spec.Trackers) > 0 {
		filtered := make([][]string, 0, len(spec.Trackers))
		for _, tier := range spec.Trackers {
			var keep []string
			for _, tr := range tier {
				if validateTrackerURL(tr, proxyActive, allowLoopback) {
					keep = append(keep, tr)
				}
			}
			if len(keep) > 0 {
				filtered = append(filtered, keep)
			}
		}
		spec.Trackers = filtered
	}
}

func filterTorrentSpecForProxy(spec *torrent.TorrentSpec) {
	sanitizeTorrentSpec(spec, true, false)
}

// specInfoHashes extracts both BT v1 (40-hex) and BT v2 ("v2:<64-hex>") infohashes from a
// TorrentSpec (including BEP 52 hybrid torrents), rejecting any all-zero v2 btmh component so
// malformed hybrid magnets can never poison [20]byte{0} in cl.torrentsByShortHash (R14-12, R14-16).
func specInfoHashes(spec *torrent.TorrentSpec) (v1Key string, v2Key string, ok bool) {
	if spec == nil {
		return "", "", false
	}
	if !spec.InfoHash.IsZero() {
		v1Key = strings.ToLower(spec.InfoHash.HexString())
	}
	if spec.InfoHashV2.Ok {
		v2Hex := strings.ToLower(spec.InfoHashV2.Value.HexString())
		if strings.Trim(v2Hex, "0") == "" {
			return "", "", false
		}
		v2Key = "v2:" + v2Hex
	}
	return v1Key, v2Key, v1Key != "" || v2Key != ""
}

// specInfoHashKey returns the primary deduplication key (v1 if present, else v2).
func specInfoHashKey(spec *torrent.TorrentSpec) string {
	v1, v2, _ := specInfoHashes(spec)
	if v1 != "" {
		return v1
	}
	return v2
}

// ExtractInfoHashes extracts normalized v1 and v2 infohash keys (both non-empty for BEP 52 hybrid
// torrents/magnets) from raw .torrent bytes or a magnet URI. Returns ("", "") if invalid.
func ExtractInfoHashes(rawURL string, torrentData []byte) (v1Key string, v2Key string) {
	if len(torrentData) > 0 {
		mi, err := metainfo.Load(bytes.NewReader(torrentData))
		if err != nil || len(mi.InfoBytes) == 0 {
			return "", ""
		}
		if spec, err := torrent.TorrentSpecFromMetaInfoErr(mi); err == nil {
			if v1, v2, ok := specInfoHashes(spec); ok {
				return v1, v2
			}
		}
		return "", ""
	}
	trimmed := strings.TrimSpace(rawURL)
	if strings.HasPrefix(strings.ToLower(trimmed), "magnet:") {
		if spec, err := torrent.TorrentSpecFromMagnetUri(trimmed); err == nil {
			v1, v2, _ := specInfoHashes(spec)
			return v1, v2
		}
	}
	return "", ""
}

// ExtractInfoHash extracts the primary normalized v1 or v2 infohash key from raw torrent bytes or a magnet URI.
func ExtractInfoHash(rawURL string, torrentData []byte) string {
	v1, v2 := ExtractInfoHashes(rawURL, torrentData)
	if v1 != "" {
		return v1
	}
	return v2
}

// ExtractDisplayName extracts the best root display name from raw .torrent bytes without
// requiring custom filename overrides.
func ExtractDisplayName(torrentData []byte) string {
	if len(torrentData) == 0 {
		return ""
	}
	mi, err := metainfo.Load(bytes.NewReader(torrentData))
	if err != nil {
		return ""
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(info.BestName())
}

// isSafeTorrentPathComponent strictly rejects path traversal, drive/stream prefixes,
// Windows illegal characters, trailing dots/spaces (e.g. ".. "), DOS/console reserved device names,
// and overlong NTFS (>230 UTF-16 units) / POSIX (>230 UTF-8 bytes) path components (AUD-09 / R14-16).
func isSafeTorrentPathComponent(comp string) bool {
	if comp == "" || comp == "." || comp == ".." {
		return false
	}
	if strings.HasSuffix(comp, ".") || strings.HasSuffix(comp, " ") {
		return false
	}
	var utf16Units, utf8Bytes int
	for _, r := range comp {
		if util.IsUnsafeFilenameRune(r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return false
		}
		if r > 0xFFFF {
			utf16Units += 2
		} else {
			utf16Units++
		}
		utf8Bytes += utf8.RuneLen(r)
	}
	if utf16Units > 230 || utf8Bytes > 230 {
		return false
	}
	if filepath.VolumeName(comp) != "" {
		return false
	}
	if util.IsReservedWindowsName(comp) {
		return false
	}
	return true
}

// validateTorrentPaths verifies that the torrent's root name and every contained file path
// stay strictly inside saveDir without case-insensitive NTFS file/directory collisions (R14-16).
func validateTorrentPaths(saveDir string, info *metainfo.Info) (string, error) {
	if info == nil {
		return "", fmt.Errorf("torrent metadata is missing")
	}
	absSaveDir, err := filepath.Abs(filepath.Clean(saveDir))
	if err != nil {
		return "", fmt.Errorf("resolve save dir: %w", err)
	}

	rootName := info.BestName()
	if !isSafeTorrentPathComponent(rootName) {
		return "", fmt.Errorf("unsafe torrent root name: %q", rootName)
	}
	if info.Name != "" && !isSafeTorrentPathComponent(info.Name) {
		return "", fmt.Errorf("unsafe torrent name: %q", info.Name)
	}
	if info.NameUtf8 != "" && !isSafeTorrentPathComponent(info.NameUtf8) {
		return "", fmt.Errorf("unsafe torrent utf8 name: %q", info.NameUtf8)
	}

	targetPath := filepath.Join(absSaveDir, rootName)
	if !util.IsSafeSubPath(absSaveDir, targetPath) {
		return "", fmt.Errorf("torrent root escapes save directory: %q", rootName)
	}

	if info.IsDir() {
		files := info.UpvertedFiles()
		if len(files) > maxTorrentFiles {
			return "", fmt.Errorf("torrent contains %d files (exceeds maximum allowed %d)", len(files), maxTorrentFiles)
		}
		seenFiles := make(map[string]struct{}, len(files))
		seenPartFiles := make(map[string]struct{}, len(files))
		seenDirs := make(map[string]struct{}, len(files))
		for _, f := range files {
			for _, parts := range [][]string{f.Path, f.PathUtf8, f.BestPath()} {
				if len(parts) == 0 {
					continue
				}
				elems := make([]string, 0, len(parts)+2)
				elems = append(elems, absSaveDir, rootName)
				for _, part := range parts {
					if !isSafeTorrentPathComponent(part) {
						return "", fmt.Errorf("unsafe torrent file path component: %q", part)
					}
					elems = append(elems, part)
				}
				fullPath := filepath.Join(elems...)
				if !util.IsSafeSubPath(targetPath, fullPath) || !util.IsSafeSubPath(absSaveDir, fullPath) {
					return "", fmt.Errorf("torrent file escapes save directory: %q", strings.Join(parts, "/"))
				}
			}
			// BEP 47 padding files (attr 'p') are never materialized on disk by anacrolix/torrent and
			// legitimately share `.pad/<length>` paths across hybrid/aligned multi-file torrents.
			if strings.ContainsRune(f.Attr, 'p') {
				continue
			}
			// Enforce case-insensitive file/directory/.part distinctness across non-padding BestPath entries
			// so two files (or a file's `.part` and a sibling file/directory) never collide on Windows NTFS.
			bp := f.BestPath()
			if len(bp) == 0 {
				return "", fmt.Errorf("torrent contains empty file path")
			}
			lowerParts := make([]string, len(bp))
			for idx, p := range bp {
				lowerParts[idx] = strings.ToLower(p)
			}
			for d := 1; d < len(lowerParts); d++ {
				dirKey := strings.Join(lowerParts[:d], "/")
				if _, conflict := seenFiles[dirKey]; conflict {
					return "", fmt.Errorf("torrent file/directory case-insensitive collision on %q", dirKey)
				}
				if _, conflict := seenPartFiles[dirKey]; conflict {
					return "", fmt.Errorf("torrent .part/directory case-insensitive collision on %q", dirKey)
				}
				seenDirs[dirKey] = struct{}{}
			}
			fileKey := strings.Join(lowerParts, "/")
			partKey := fileKey + ".part"
			if _, conflict := seenFiles[fileKey]; conflict {
				return "", fmt.Errorf("duplicate case-insensitive torrent file path: %q", strings.Join(bp, "/"))
			}
			if _, conflict := seenDirs[fileKey]; conflict {
				return "", fmt.Errorf("torrent file/directory case-insensitive collision on %q", strings.Join(bp, "/"))
			}
			if _, conflict := seenFiles[partKey]; conflict {
				return "", fmt.Errorf("torrent file collides with sibling .part path: %q", strings.Join(bp, "/"))
			}
			if _, conflict := seenDirs[partKey]; conflict {
				return "", fmt.Errorf("torrent file .part collides with directory path: %q", strings.Join(bp, "/"))
			}
			if strings.HasSuffix(fileKey, ".part") {
				if _, conflict := seenFiles[strings.TrimSuffix(fileKey, ".part")]; conflict {
					return "", fmt.Errorf("torrent .part file collides with sibling file: %q", strings.Join(bp, "/"))
				}
			}
			seenFiles[fileKey] = struct{}{}
			seenPartFiles[partKey] = struct{}{}
		}
	}

	return targetPath, nil
}

// bufferedConn wraps a net.Conn with its bufio.Reader so any peer handshake bytes
// pre-buffered after the proxy's 200 Connection Established response are never lost (R3-02).
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// httpConnectDialer implements torrent/dialer.T over an HTTP or HTTPS CONNECT proxy so BT peer
// traffic never leaks direct IP or cleartext proxy credentials (AUD-08 / R3-02).
type httpConnectDialer struct {
	proxyAddr  string
	useTLS     bool
	serverName string
	authHdr    string
	base       *net.Dialer
}

func (d *httpConnectDialer) DialerNetwork() string {
	return "tcp"
}

func (d *httpConnectDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	rawConn, err := d.base.DialContext(ctx, "tcp", d.proxyAddr)
	if err != nil {
		return nil, err
	}

	conn := rawConn
	if d.useTLS {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: d.serverName,
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("HTTPS proxy TLS handshake failed: %w", err)
		}
		conn = tlsConn
	}

	// Abort CONNECT handshake promptly on deadline-less ctx cancel without racing live conn return.
	stopWatch := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	}

	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: addr},
		Host:   addr,
		Header: make(http.Header),
	}
	if d.authHdr != "" {
		req.Header.Set("Proxy-Authorization", d.authHdr)
	}
	if err := req.Write(conn); err != nil {
		stopWatch()
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		stopWatch()
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		stopWatch()
		_ = conn.Close()
		return nil, fmt.Errorf("proxy CONNECT failed: %s", resp.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	if !stopWatch() {
		// Context canceled right as handshake finished; callback already fired or is firing.
		_ = conn.Close()
		return nil, ctx.Err()
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

func (e *Engine) ensureClient() (*torrent.Client, error) {
	e.mu.Lock()
	for e.closingDone != nil {
		wait := e.closingDone
		e.mu.Unlock()
		<-wait
		e.mu.Lock()
	}
	defer e.mu.Unlock()
	return e.ensureClientLocked("")
}

func (e *Engine) ensureClientLocked(callerTaskID string) (*torrent.Client, error) {
	if e.client != nil {
		if e.clientProxy == e.cfg.ProxyURL {
			return e.client, nil
		}
		// Only block proxy client rebuild when ANOTHER task owns active hashes (R16-02).
		hasOtherActive := false
		for _, ownerID := range e.activeHashes {
			if callerTaskID == "" || ownerID != callerTaskID {
				hasOtherActive = true
				break
			}
		}
		if hasOtherActive {
			return nil, fmt.Errorf("BitTorrent proxy configuration changed while other torrents are active; pause active BT tasks before starting new ones")
		}
	}
	if e.client != nil {
		e.client.Close()
		e.client = nil
		e.clientProxy = ""
		if e.defaultStorage != nil {
			_ = e.defaultStorage.Close()
			e.defaultStorage = nil
		}
	}

	metaBase := filepath.Join(e.cfg.DataDir, "bt-client")
	if err := os.MkdirAll(metaBase, 0o755); err != nil {
		return nil, fmt.Errorf("create bt metadata dir: %w", err)
	}

	clientCfg := torrent.NewDefaultClientConfig()
	clientCfg.DataDir = metaBase
	clientCfg.ListenPort = e.cfg.ListenPort
	clientCfg.Seed = true
	clientCfg.NoDHT = e.cfg.DisableDHT
	clientCfg.DisableWebtorrent = true
	clientCfg.DownloadRateLimiter = e.dlLimit
	clientCfg.UploadRateLimiter = e.ulLimit
	clientCfg.IPBlocklist = restrictedPeerBlocklist{allowLoopback: e.cfg.AllowLoopbackPeers}
	clientCfg.MetainfoSourcesTimeout = 30 * time.Second

	var proxyDialer dialer.T
	proxyStr := strings.TrimSpace(e.cfg.ProxyURL)
	if proxyStr != "" {
		normProxy, err := util.NormalizeProxyURL(proxyStr)
		if err != nil || normProxy == "" {
			return nil, fmt.Errorf("invalid proxy URL for BitTorrent: %q", proxyStr)
		}
		proxyStr = normProxy
	}

	// Guard all BT internal HTTP traffic (HTTP trackers, WebSeeds, BEP 9 xs= metainfo sources)
	// against SSRF into loopback/link-local/unspecified ranges while honoring explicit ProxyURL
	// or system HTTP_PROXY/HTTPS_PROXY environment variables when ProxyURL is empty.
	restrictedProxy, restrictedDial := httpengine.NewRestrictedProxyAndDialer(proxyStr)
	restrictedHTTPClient := httpengine.NewRestrictedHTTPClient(proxyStr)
	clientCfg.HTTPProxy = restrictedProxy
	clientCfg.HTTPDialContext = restrictedDial
	clientCfg.TrackerDialContext = restrictedDial
	clientCfg.WebTransport = restrictedHTTPClient.Transport
	clientCfg.MetainfoSourcesClient = restrictedHTTPClient

	// Always sanitize BEP 9 xs= metainfo merges in BOTH direct and proxy modes so untrusted
	// remote .torrent sources can never inject loopback/restricted PeerAddrs, Webseeds, or UDP trackers.
	proxyActive := proxyStr != ""
	allowLoopbackPeers := e.cfg.AllowLoopbackPeers
	clientCfg.MetainfoSourcesMerger = func(t *torrent.Torrent, mi *metainfo.MetaInfo) error {
		spec, serr := torrent.TorrentSpecFromMetaInfoErr(mi)
		if serr != nil {
			return serr
		}
		sanitizeTorrentSpec(spec, proxyActive, allowLoopbackPeers)
		return t.MergeSpec(spec)
	}

	if proxyStr != "" {
		parsedProxy, err := url.Parse(proxyStr)
		if err != nil || parsedProxy.Host == "" {
			return nil, fmt.Errorf("invalid proxy URL for BitTorrent: %q", proxyStr)
		}
		// Prevent real-IP leakage over UDP DHT, uTP, UDP trackers, UPnP, direct peer dialers,
		// inbound TCP listeners, or BEP 9 xs= metainfo merges re-injecting UDP trackers.
		clientCfg.NoDHT = true
		clientCfg.DisableUTP = true
		clientCfg.DisableTCP = true
		clientCfg.NoDefaultPortForwarding = true
		clientCfg.AcceptPeerConnections = false
		clientCfg.DialForPeerConns = false
		clientCfg.TrackerListenPacket = func(string, string) (net.PacketConn, error) {
			return nil, errors.New("UDP trackers disabled while proxy is enabled")
		}

		scheme := strings.ToLower(parsedProxy.Scheme)
		proxyAddr := parsedProxy.Host
		if parsedProxy.Port() == "" {
			switch scheme {
			case "https":
				proxyAddr = net.JoinHostPort(parsedProxy.Hostname(), "443")
			case "http":
				proxyAddr = net.JoinHostPort(parsedProxy.Hostname(), "80")
			case "socks5", "socks5h":
				proxyAddr = net.JoinHostPort(parsedProxy.Hostname(), "1080")
			}
		}

		switch scheme {
		case "socks5", "socks5h":
			var auth *proxy.Auth
			if parsedProxy.User != nil {
				pw, _ := parsedProxy.User.Password()
				auth = &proxy.Auth{User: parsedProxy.User.Username(), Password: pw}
			}
			proxyDialer = &validatedPeerDialer{
				inner:         dialer.NewSocks5(proxyAddr, auth),
				allowLoopback: e.cfg.AllowLoopbackPeers,
			}
		case "http", "https":
			authHdr := ""
			if parsedProxy.User != nil {
				pw, _ := parsedProxy.User.Password()
				cred := base64.StdEncoding.EncodeToString([]byte(parsedProxy.User.Username() + ":" + pw))
				authHdr = "Basic " + cred
			}
			proxyDialer = &validatedPeerDialer{
				inner: &httpConnectDialer{
					proxyAddr:  proxyAddr,
					useTLS:     scheme == "https",
					serverName: parsedProxy.Hostname(),
					authHdr:    authHdr,
					base:       &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second},
				},
				allowLoopback: e.cfg.AllowLoopbackPeers,
			}
		default:
			return nil, fmt.Errorf("unsupported BitTorrent proxy scheme %q (use socks5:// or http(s)://)", parsedProxy.Scheme)
		}
	} else {
		// Direct mode: wrap UDP tracker sockets so send-time destination IPs are validated via
		// CheckRestrictedIP (blocking loopback, 0.0.0.0/8, link-local, multicast, and DNS rebinding) (R14-09).
		clientCfg.TrackerListenPacket = func(network, addr string) (net.PacketConn, error) {
			pc, err := net.ListenPacket(network, addr)
			if err != nil {
				return nil, err
			}
			return &restrictedUDPPacketConn{
				PacketConn:    pc,
				allowLoopback: allowLoopbackPeers,
			}, nil
		}
	}

	// Pure-Go file storage with Bolt piece completion (zero CGO) — fail explicitly if unavailable.
	pc, err := storage.NewBoltPieceCompletion(metaBase)
	if err != nil {
		return nil, fmt.Errorf("open bt client piece completion db: %w", err)
	}
	defStorage := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   metaBase,
		PieceCompletion: pc,
		DisableMmap:     true,
		KeepFileModes:   true,
	})
	clientCfg.DefaultStorage = defStorage

	var cl *torrent.Client
	maxAttempts := 1
	if e.cfg.ListenPort == 0 {
		maxAttempts = 5
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		cl, err = torrent.NewClient(clientCfg)
		if err == nil {
			break
		}
		// On Windows with Hyper-V/WSL2, an ephemeral TCP port may collide with a reserved UDP port range.
		if !strings.Contains(err.Error(), "subsequent listen") {
			break
		}
	}
	if err != nil {
		_ = defStorage.Close()
		return nil, fmt.Errorf("init bittorrent client: %w", err)
	}
	if proxyDialer != nil {
		cl.AddDialer(proxyDialer)
	}
	e.client = cl
	e.clientProxy = proxyStr
	e.defaultStorage = defStorage
	return cl, nil
}

func (e *Engine) Close() {
	e.mu.Lock()
	cl := e.client
	ds := e.defaultStorage
	closing := e.closingDone
	e.client = nil
	e.defaultStorage = nil
	e.clientProxy = ""
	e.mu.Unlock()
	if closing != nil {
		<-closing
	}
	if cl != nil {
		cl.Close()
	}
	if ds != nil {
		_ = ds.Close()
	}
}

func expandActiveHashKeys(keys []string) []string {
	var out []string
	for _, raw := range keys {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		out = append(out, k)
		// BEP 52: anacrolix/torrent indexes v2 torrents in cl.torrentsByShortHash by the first 20 bytes
		// (40 hex chars), so also reserve the truncated 40-hex key to block xt=urn:btih:<truncated-v2> collisions.
		if strings.HasPrefix(k, "v2:") && len(k) == 3+64 {
			out = append(out, k[3:43])
		}
	}
	return out
}

func (e *Engine) acquireClientForHashes(taskID string, keys []string) (
	cl *torrent.Client,
	activeProxy string,
	allowLoopback bool,
	registerExtra func(extraKeys ...string) error,
	release func(),
	err error,
) {
	expandedKeys := expandActiveHashKeys(keys)
	e.mu.Lock()
	for e.closingDone != nil {
		wait := e.closingDone
		e.mu.Unlock()
		<-wait
		e.mu.Lock()
	}

	// Verify no active task owns any of the v1/v2/short-v2 infohashes BEFORE initializing/returning client,
	// and hold activeHashes across ensureClientLocked so concurrent UpdateProxy can never close cl mid-setup (R14-16).
	for _, k := range expandedKeys {
		if ownerID, busy := e.activeHashes[k]; busy && ownerID != taskID {
			e.mu.Unlock()
			return nil, "", false, nil, nil, fmt.Errorf("duplicate BitTorrent infohash already active in another task (%s)", ownerID)
		}
	}

	var registered []string
	for _, k := range expandedKeys {
		if e.activeHashes[k] != taskID {
			e.activeHashes[k] = taskID
			registered = append(registered, k)
		}
	}

	cleanupLocked := func() {
		for _, k := range registered {
			if e.activeHashes[k] == taskID {
				delete(e.activeHashes, k)
			}
		}
	}

	cl, err = e.ensureClientLocked(taskID)
	if err != nil {
		cleanupLocked()
		e.mu.Unlock()
		return nil, "", false, nil, nil, err
	}
	activeProxy = e.clientProxy
	allowLoopback = e.cfg.AllowLoopbackPeers
	e.mu.Unlock()

	var regMu sync.Mutex
	registerExtra = func(extraKeys ...string) error {
		expandedExtra := expandActiveHashKeys(extraKeys)
		e.mu.Lock()
		defer e.mu.Unlock()
		regMu.Lock()
		defer regMu.Unlock()
		for _, k := range expandedExtra {
			if ownerID, busy := e.activeHashes[k]; busy && ownerID != taskID {
				return fmt.Errorf("duplicate BitTorrent infohash already active in another task (%s)", ownerID)
			}
		}
		for _, k := range expandedExtra {
			if e.activeHashes[k] != taskID {
				e.activeHashes[k] = taskID
				registered = append(registered, k)
			}
		}
		return nil
	}
	release = func() {
		e.mu.Lock()
		regMu.Lock()
		cleanupLocked()
		regMu.Unlock()
		e.mu.Unlock()
	}
	return cl, activeProxy, allowLoopback, registerExtra, release, nil
}

func chooseUniqueRoot(saveDir, rootName string, isDir bool, reservePartFile bool) (path string, name string, createdCleanupPath string, err error) {
	absSaveDir, aerr := filepath.Abs(filepath.Clean(saveDir))
	if aerr != nil {
		return "", "", "", aerr
	}
	exists := func(p string) bool {
		if _, err := os.Lstat(p); err == nil {
			return true
		}
		if _, err := os.Lstat(p + ".part"); err == nil {
			return true
		}
		if _, err := os.Lstat(p + ".vdlpart"); err == nil {
			return true
		}
		return false
	}
	tryClaim := func(candName string) (string, string, string, error) {
		p := filepath.Join(absSaveDir, candName)
		if exists(p) {
			return "", "", "", os.ErrExist
		}
		if isDir {
			if merr := os.Mkdir(p, 0o755); merr != nil {
				return "", "", "", merr
			}
			return p, candName, p, nil
		}
		if reservePartFile {
			partPath := p + ".part"
			f, oerr := os.OpenFile(partPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if oerr != nil {
				return "", "", "", oerr
			}
			_ = f.Close()
			return p, candName, partPath, nil
		}
		return p, candName, "", nil
	}

	if p, n, c, terr := tryClaim(rootName); terr == nil {
		return p, n, c, nil
	} else if !os.IsExist(terr) {
		return "", "", "", terr
	}

	var stem, ext string
	if isDir {
		stem = rootName
		ext = ""
	} else {
		ext = filepath.Ext(rootName)
		stem = strings.TrimSuffix(rootName, ext)
	}
	for i := 1; i < 10000; i++ {
		nextName := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if p, n, c, terr := tryClaim(nextName); terr == nil {
			return p, n, c, nil
		} else if !os.IsExist(terr) {
			return "", "", "", terr
		}
	}
	fallback := fmt.Sprintf("%s_%s%s", stem, util.RandomHex(3), ext)
	return tryClaim(fallback)
}

func (e *Engine) Download(ctx context.Context, task *model.Task, cb Callbacks) error {
	if err := os.MkdirAll(task.SaveDir, 0o755); err != nil {
		return fmt.Errorf("create save dir: %w", err)
	}

	var spec *torrent.TorrentSpec
	var err error
	if len(task.TorrentData) > 0 {
		mi, merr := metainfo.Load(bytes.NewReader(task.TorrentData))
		if merr != nil {
			return fmt.Errorf("parse .torrent file: %w", merr)
		}
		if info, ierr := mi.UnmarshalInfo(); ierr == nil {
			if _, verr := validateTorrentPaths(task.SaveDir, &info); verr != nil {
				return verr
			}
		}
		spec, err = torrent.TorrentSpecFromMetaInfoErr(mi)
		if err != nil {
			return fmt.Errorf("build torrent spec: %w", err)
		}
	} else if task.URL != "" {
		spec, err = torrent.TorrentSpecFromMagnetUri(task.URL)
		if err != nil {
			return fmt.Errorf("parse magnet uri: %w", err)
		}
	} else {
		return fmt.Errorf("no magnet uri or torrent file provided")
	}

	v1Key, v2Key, validHash := specInfoHashes(spec)
	if !validHash {
		return fmt.Errorf("invalid or empty BitTorrent infohash")
	}

	cl, activeProxy, allowLoopback, registerExtraHashes, releaseHashes, err := e.acquireClientForHashes(task.ID, []string{v1Key, v2Key})
	if err != nil {
		return err
	}
	defer releaseHashes()

	sanitizeTorrentSpec(spec, activeProxy != "", allowLoopback)

	// Defer opening disk storage until metadata arrives and passes path & collision checks (AUD-08).
	spec.DeferStorageOpen = true

	t, isNew, err := cl.AddTorrentSpec(spec)
	if err != nil {
		return fmt.Errorf("add torrent: %w", err)
	}
	if !isNew {
		return fmt.Errorf("torrent infohash is already active in client")
	}
	// Guarantee t.Drop() ALWAYS executes BEFORE taskStorage.Close() so piece completion BoltDB
	// is never closed while the torrent is still flushing final checkpoints (R3-01).
	var taskStorage storage.ClientImplCloser
	defer func() {
		t.Drop()
		if taskStorage != nil {
			_ = taskStorage.Close()
		}
	}()

	// Wait for torrent metadata (instant for .torrent, peer/DHT fetch for magnet)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.GotInfo():
	}

	// Once metadata arrives (especially for BEP 52 hybrid torrents started via single-protocol magnet),
	// extract both v1 and v2 infohashes and verify no duplicate task exists BEFORE opening storage (R14-12).
	if mi := t.Metainfo(); len(mi.InfoBytes) > 0 {
		if resolvedSpec, serr := torrent.TorrentSpecFromMetaInfoErr(&mi); serr == nil {
			rv1, rv2, _ := specInfoHashes(resolvedSpec)
			if rv1 != "" && v1Key == "" {
				v1Key = rv1
			}
			if rv2 != "" && v2Key == "" {
				v2Key = rv2
			}
		}
	}
	if v1Key == "" && v2Key == "" {
		if ih := t.InfoHash(); !ih.IsZero() {
			v1Key = strings.ToLower(ih.HexString())
		}
	}
	if err := registerExtraHashes(v1Key, v2Key); err != nil {
		return err
	}
	if cb.CheckDuplicateHashes != nil {
		if err := cb.CheckDuplicateHashes(v1Key, v2Key); err != nil {
			return err
		}
	}

	info := t.Info()
	saveDir := task.SaveDir
	// Deferred AutoCategorize: once real torrent metadata arrives, route fresh downloads into
	// <BaseSaveDir>/<category> rather than freezing them in "other" at AddTask time.
	if task.FilePath == "" && task.AutoCategorize && strings.TrimSpace(task.BaseSaveDir) != "" {
		sampleName := info.BestName()
		if info.IsDir() {
			// Pick largest file inside multi-file torrent to infer category accurately (e.g. Movie.mkv).
			var maxLen int64 = -1
			for _, f := range info.UpvertedFiles() {
				if f.Length > maxLen {
					maxLen = f.Length
					if bp := f.BestPath(); len(bp) > 0 {
						sampleName = bp[len(bp)-1]
					}
				}
			}
		}
		if cat := util.DetectCategory(sampleName, model.TaskTypeBT); cat != "" {
			saveDir = filepath.Join(task.BaseSaveDir, cat)
			if err := os.MkdirAll(saveDir, 0o755); err != nil {
				return fmt.Errorf("create categorized save dir: %w", err)
			}
		}
	}

	defaultTargetPath, err := validateTorrentPaths(saveDir, info)
	if err != nil {
		return err
	}

	// Determine non-colliding target path (reusing task.FilePath on resume, avoiding overwrite on fresh start).
	absSaveDir, _ := filepath.Abs(filepath.Clean(saveDir))
	origRootName := info.BestName()
	desiredRoot := origRootName
	if !info.IsDir() && task.CustomFilename && strings.TrimSpace(task.Filename) != "" {
		customName := util.SanitizeFilename(task.Filename)
		if isSafeTorrentPathComponent(customName) {
			desiredRoot = customName
		}
	}
	targetPath := defaultTargetPath
	chosenRoot := desiredRoot
	createdCleanupPath := ""
	storageOpened := false
	defer func() {
		// Clean up freshly claimed empty directory or reserved .part file if validation/OpenStorage/cancel aborts.
		if createdCleanupPath != "" && !storageOpened {
			_ = os.Remove(createdCleanupPath)
		}
	}()

	if task.FilePath != "" && util.IsSafeSubPath(absSaveDir, task.FilePath) {
		targetPath = filepath.Clean(task.FilePath)
		chosenRoot = filepath.Base(targetPath)
	} else {
		var cerr error
		targetPath, chosenRoot, createdCleanupPath, cerr = chooseUniqueRoot(absSaveDir, desiredRoot, info.IsDir(), info.TotalLength() > 0)
		if cerr != nil {
			return fmt.Errorf("reserve torrent destination: %w", cerr)
		}
	}
	if !util.IsSafeSubPath(absSaveDir, targetPath) {
		return fmt.Errorf("resolved torrent path escapes save directory: %q", targetPath)
	}

	// Dedicated per-task BoltDB piece completion inside DataDir so user's Downloads stays clean
	pcDir := filepath.Join(e.cfg.DataDir, "bt-pieces", task.ID)
	if err := os.MkdirAll(pcDir, 0o755); err != nil {
		return fmt.Errorf("create piece completion dir: %w", err)
	}
	pc, err := storage.NewBoltPieceCompletion(pcDir)
	if err != nil {
		return fmt.Errorf("open piece completion db: %w", err)
	}

	fileOpts := storage.NewFileClientOpts{
		ClientBaseDir:   absSaveDir,
		PieceCompletion: pc,
		DisableMmap:     true,
		KeepFileModes:   true,
	}
	if info.IsDir() {
		dirPath := targetPath
		fileOpts.TorrentDirMaker = func(baseDir string, _ *metainfo.Info, _ metainfo.Hash) string {
			return dirPath
		}
		fileOpts.FilePathMaker = func(opts storage.FilePathMakerOpts) string {
			return filepath.Join(opts.File.BestPath()...)
		}
	} else {
		// Always explicitly bind single-file torrents to chosenRoot so custom filenames or
		// collision suffixes NEVER diverge from task.FilePath.
		singleRel := chosenRoot
		fileOpts.FilePathMaker = func(opts storage.FilePathMakerOpts) string {
			return singleRel
		}
	}

	taskStorage = storage.NewFileOpts(fileOpts)

	// Verify every file's ACTUAL resolved destination path under targetPath BEFORE opening storage.
	if info.IsDir() {
		for _, f := range info.UpvertedFiles() {
			full := filepath.Join(append([]string{targetPath}, f.BestPath()...)...)
			if !util.IsSafeSubPath(targetPath, full) || !util.IsSafeSubPath(absSaveDir, full) {
				return fmt.Errorf("torrent file path escapes target directory: %q", strings.Join(f.BestPath(), "/"))
			}
		}
	}

	if err := t.OpenStorage(ctx, taskStorage); err != nil {
		return fmt.Errorf("open torrent storage: %w", err)
	}
	storageOpened = true

	t.DownloadAll()

	displayName := util.SanitizeFilename(chosenRoot)
	if displayName == "" {
		displayName = task.Filename
	}
	reportHash := v1Key
	if reportHash == "" {
		reportHash = v2Key
	}

	var filesSentOnce bool
	buildUpdate := func(dlSpeed, ulSpeed int64, seeding bool, refreshFiles bool) ProgressUpdate {
		total := t.Length()
		completed := t.BytesCompleted()
		stats := t.Stats()
		uploaded := stats.BytesWrittenData.Int64()

		var eta int64 = -1
		if !seeding && total > 0 && dlSpeed > 0 {
			rem := total - completed
			if rem < 0 {
				rem = 0
			}
			eta = rem / dlSpeed
		}
		var ratio float64
		if total > 0 {
			ratio = float64(uploaded) / float64(total)
		}

		// For large multi-file torrents (>200 files), only construct & attach per-file breakdown
		// on initial metadata, every ~2.5s refresh, or completion/seeding so intermediate 500ms
		// ticks do not copy and serialize thousands of BTFile entries (R11-10 / R16-03).
		tFiles := t.Files()
		var outFiles []model.BTFile
		filesUpdated := false
		if refreshFiles || !filesSentOnce || len(tFiles) <= 200 {
			outFiles = make([]model.BTFile, 0, len(tFiles))
			for i, f := range tFiles {
				outFiles = append(outFiles, model.BTFile{
					Index:      i,
					Path:       f.DisplayPath(),
					Size:       f.Length(),
					Downloaded: f.BytesCompleted(),
					Selected:   true,
				})
			}
			filesSentOnce = true
			filesUpdated = true
		}

		return ProgressUpdate{
			InfoHash:     reportHash,
			InfoHashV2:   v2Key,
			Filename:     displayName,
			SaveDir:      absSaveDir,
			FilePath:     targetPath,
			TotalSize:    total,
			Downloaded:   completed,
			Uploaded:     uploaded,
			Speed:        dlSpeed,
			UploadSpeed:  ulSpeed,
			ETA:          eta,
			Peers:        stats.ActivePeers,
			Seeds:        stats.ConnectedSeeders,
			Ratio:        ratio,
			Files:        outFiles,
			FilesUpdated: filesUpdated,
			Seeding:      seeding,
		}
	}

	if cb.OnProgress != nil {
		cb.OnProgress(buildUpdate(0, 0, false, true))
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	lastDl := t.BytesCompleted()
	initStats := t.Stats()
	lastUl := initStats.BytesWrittenData.Int64()
	lastTime := time.Now()
	motwWritten := false
	completedFilesSent := false
	tickCount := 0

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-ticker.C:
			tickCount++
			refreshFiles := tickCount%5 == 0
			dt := now.Sub(lastTime).Seconds()
			lastTime = now

			curDl := t.BytesCompleted()
			curStats := t.Stats()
			curUl := curStats.BytesWrittenData.Int64()
			var dlSpd, ulSpd int64
			if dt > 0 {
				if curDl >= lastDl {
					dlSpd = int64(float64(curDl-lastDl) / dt)
				}
				if curUl >= lastUl {
					ulSpd = int64(float64(curUl-lastUl) / dt)
				}
			}
			lastDl = curDl
			lastUl = curUl

			complete := t.Length() >= 0 && curDl >= t.Length()
			e.mu.Lock()
			stopOnComplete := e.cfg.StopSeedingOnComplete
			ratioLimit := e.cfg.SeedRatioLimit
			e.mu.Unlock()

			if complete {
				if !motwWritten {
					motwWritten = true
					_ = util.WriteMarkOfTheWeb(targetPath, "", task.Referer)
				}
				// Only rebuild the full BTFiles slice on the first completion transition or final
				// stop-seeding tick so steady seeding ticks on >200-file torrents reuse R16-03 omission (R17-01).
				total := t.Length()
				ratio := 0.0
				if total > 0 {
					ratio = float64(curUl) / float64(total)
				}
				willStopSeeding := stopOnComplete || (ratioLimit > 0 && (total <= 0 || ratio >= ratioLimit))
				needFiles := !completedFilesSent || willStopSeeding
				upd := buildUpdate(0, ulSpd, !willStopSeeding, needFiles)
				if needFiles {
					completedFilesSent = true
				}
				if willStopSeeding {
					if cb.OnProgress != nil {
						upd.Seeding = false
						upd.ETA = 0
						cb.OnProgress(upd)
					}
					return nil
				}
				if cb.OnProgress != nil {
					cb.OnProgress(upd)
				}
				continue
			}

			if cb.OnProgress != nil {
				cb.OnProgress(buildUpdate(dlSpd, ulSpd, false, refreshFiles))
			}
		}
	}
}
