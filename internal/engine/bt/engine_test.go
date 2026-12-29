package btengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	httpengine "velodown/internal/engine/http"
	"velodown/internal/model"
)

func TestValidateTorrentPathsTraversal(t *testing.T) {
	saveDir := t.TempDir()

	badCases := []struct {
		name string
		info metainfo.Info
	}{
		{name: "empty name", info: metainfo.Info{Name: ""}},
		{name: "dot", info: metainfo.Info{Name: "."}},
		{name: "dotdot", info: metainfo.Info{Name: ".."}},
		{name: "slash escape", info: metainfo.Info{Name: "../escape.bin"}},
		{name: "backslash escape", info: metainfo.Info{Name: `..\escape.bin`}},
		{name: "utf8 escape", info: metainfo.Info{Name: "ok", NameUtf8: ".."}},
		{name: "drive colon", info: metainfo.Info{Name: "C:evil.exe"}},
		{name: "trailing space", info: metainfo.Info{Name: "evil "}},
		{name: "trailing dot", info: metainfo.Info{Name: "evil."}},
		{name: "dotdot space", info: metainfo.Info{Name: ".. "}},
		{name: "reserved CON.tar.gz", info: metainfo.Info{Name: "CON.tar.gz"}},
		{name: "reserved NUL space", info: metainfo.Info{Name: "NUL .txt"}},
		{name: "illegal wildcard", info: metainfo.Info{Name: "bad*name.bin"}},
		{
			name: "multi-file path traversal",
			info: metainfo.Info{
				Name: "legit-folder",
				Files: []metainfo.FileInfo{
					{Path: []string{"sub", "..", "..", "evil.exe"}},
				},
			},
		},
		{
			name: "multi-file utf8 path traversal",
			info: metainfo.Info{
				Name: "legit-folder",
				Files: []metainfo.FileInfo{
					{Path: []string{"ok.txt"}, PathUtf8: []string{"..", "evil.txt"}},
				},
			},
		},
	}

	for _, tc := range badCases {
		if _, err := validateTorrentPaths(saveDir, &tc.info); err == nil {
			t.Fatalf("expected error for malicious torrent metadata (%s), got nil", tc.name)
		}
	}

	goodInfo := metainfo.Info{
		Name: "Ubuntu-ISO",
		Files: []metainfo.FileInfo{
			{Path: []string{"subdir", "ubuntu.iso"}},
		},
	}
	target, err := validateTorrentPaths(saveDir, &goodInfo)
	if err != nil {
		t.Fatalf("expected valid torrent metadata to pass, got error: %v", err)
	}
	if !strings.HasSuffix(target, "Ubuntu-ISO") {
		t.Fatalf("unexpected validated target path: %q", target)
	}
}

func TestLocalBitTorrentDownload(t *testing.T) {
	seedDir := t.TempDir()
	leechDir := t.TempDir()
	dataDir := t.TempDir()

	// Create 256 KB random file to seed
	payload := make([]byte, 256*1024)
	_, _ = rand.Read(payload)
	expectedHash := sha256.Sum256(payload)
	seedFile := filepath.Join(seedDir, "sample.bin")
	if err := os.WriteFile(seedFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	// Build .torrent metainfo
	info := metainfo.Info{PieceLength: 32 * 1024}
	if err := info.BuildFromFilePath(seedFile); err != nil {
		t.Fatalf("build metainfo: %v", err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var torrentBuf bytes.Buffer
	if err := mi.Write(&torrentBuf); err != nil {
		t.Fatal(err)
	}

	// Start local seeder
	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = seedDir
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.DisableWebtorrent = true
	seedCfg.ListenPort = 0
	seedStorage := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: seedDir,
		DisableMmap:   true,
		KeepFileModes: true,
	})
	seedCfg.DefaultStorage = seedStorage
	seeder, err := torrent.NewClient(seedCfg)
	if err != nil {
		_ = seedStorage.Close()
		t.Fatalf("seeder client: %v", err)
	}
	defer func() {
		seeder.Close()
		_ = seedStorage.Close()
	}()

	seedTorrent, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatalf("add seed torrent: %v", err)
	}
	<-seedTorrent.GotInfo()

	// Start our BT engine pointing directly at local seeder via magnet + x.pe peer hint
	eng := New(Config{
		DataDir:               dataDir,
		StopSeedingOnComplete: true,
		DisableDHT:            true,
		AllowLoopbackPeers:    true,
		ListenPort:            0,
	})
	defer eng.Close()

	seederPort := seeder.LocalPort()
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=sample.bin&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), seederPort)

	task := &model.Task{
		ID:       "bt-test-1",
		Type:     model.TaskTypeBT,
		URL:      magnet,
		Filename: "sample.bin",
		SaveDir:  leechDir,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var outPath string
	if err := eng.Download(ctx, task, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("BT download failed: %v", err)
	}

	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read downloaded torrent file: %v", err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatalf("BT downloaded file SHA-256 mismatch")
	}

	if runtime.GOOS == "windows" {
		if ads, err := os.ReadFile(outPath + ":Zone.Identifier"); err == nil {
			if !strings.Contains(string(ads), "ZoneId=3") {
				t.Fatalf("expected ZoneId=3 in BT MoTW ADS, got %q", string(ads))
			}
		}
	}
}

func TestExtractInfoHashV2Distinct(t *testing.T) {
	// AUD-08: Distinct BT v2 magnets must not collide on an all-zero v1 InfoHash
	m1 := "magnet:?xt=urn:btmh:1220aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&dn=one"
	m2 := "magnet:?xt=urn:btmh:1220bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb&dn=two"
	h1 := ExtractInfoHash(m1, nil)
	h2 := ExtractInfoHash(m2, nil)
	if h1 == "" || h2 == "" || !strings.HasPrefix(h1, "v2:") || !strings.HasPrefix(h2, "v2:") || h1 == h2 {
		t.Fatalf("expected distinct non-empty v2 infohashes, got h1=%q h2=%q", h1, h2)
	}
}

func TestMultiFileTorrentNoDoubleNestingAndCleanDrop(t *testing.T) {
	// R3-01: Verify multi-file torrent lands directly in SaveDir/Album/sub/track.bin (NOT Album/Album/sub/track.bin),
	// and when SaveDir/Album already exists, lands in SaveDir/Album (1)/sub/track.bin with clean defer order.
	seedRoot := t.TempDir()
	albumDir := filepath.Join(seedRoot, "Album")
	subDir := filepath.Join(albumDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 128*1024)
	_, _ = rand.Read(payload)
	expectedHash := sha256.Sum256(payload)
	if err := os.WriteFile(filepath.Join(subDir, "track.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	info := metainfo.Info{PieceLength: 32 * 1024}
	if err := info.BuildFromFilePath(albumDir); err != nil {
		t.Fatalf("build multi-file metainfo: %v", err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}

	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = seedRoot
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.DisableWebtorrent = true
	seedCfg.ListenPort = 0
	seedStorage := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: seedRoot,
		DisableMmap:   true,
		KeepFileModes: true,
	})
	seedCfg.DefaultStorage = seedStorage
	seeder, err := torrent.NewClient(seedCfg)
	if err != nil {
		_ = seedStorage.Close()
		t.Fatalf("seeder client: %v", err)
	}
	defer func() {
		seeder.Close()
		_ = seedStorage.Close()
	}()
	seedTorrent, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatal(err)
	}
	<-seedTorrent.GotInfo()

	leechDir := t.TempDir()
	// Pre-create an unrelated existing "Album" folder to also exercise collision suffix "Album (1)"
	if err := os.MkdirAll(filepath.Join(leechDir, "Album"), 0o755); err != nil {
		t.Fatal(err)
	}

	eng := New(Config{
		DataDir:               t.TempDir(),
		StopSeedingOnComplete: true,
		DisableDHT:            true,
		AllowLoopbackPeers:    true,
		ListenPort:            0,
	})
	defer eng.Close()

	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=Album&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), seeder.LocalPort())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var outPath string
	if err := eng.Download(ctx, &model.Task{
		ID:       "bt-multi-1",
		Type:     model.TaskTypeBT,
		URL:      magnet,
		Filename: "Album",
		SaveDir:  leechDir,
	}, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("multi-file BT download failed: %v", err)
	}

	expectedDir := filepath.Join(leechDir, "Album (1)")
	if filepath.Clean(outPath) != filepath.Clean(expectedDir) {
		t.Fatalf("expected target dir %q, got %q", expectedDir, outPath)
	}
	directFile := filepath.Join(expectedDir, "sub", "track.bin")
	nestedFile := filepath.Join(expectedDir, "Album", "sub", "track.bin")
	if _, err := os.Stat(nestedFile); err == nil {
		t.Fatalf("detected double-nested directory bug at %q", nestedFile)
	}
	got, err := os.ReadFile(directFile)
	if err != nil {
		t.Fatalf("expected file directly at %q, err=%v", directFile, err)
	}
	if sha256.Sum256(got) != expectedHash {
		t.Fatal("multi-file BT downloaded content SHA-256 mismatch")
	}
}

func TestHTTPConnectDialerBufferedHandshakeAndTLS(t *testing.T) {
	// R3-02: Coalesced bytes sent immediately after HTTP 200 Connection Established must not be dropped.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		req, err := http.ReadRequest(br)
		if err != nil || req.Method != http.MethodConnect {
			return
		}
		// Write HTTP 200 response AND initial peer handshake bytes in one coalesced TCP write.
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\nPEER-HANDSHAKE-OK"))
	}()

	d := &httpConnectDialer{
		proxyAddr: ln.Addr().String(),
		authHdr:   "Basic dXNlcjpwYXNz",
		base:      &net.Dialer{Timeout: 5 * time.Second},
	}
	c, err := d.Dial(context.Background(), "peer.example:6881")
	if err != nil {
		t.Fatalf("httpConnectDialer.Dial failed: %v", err)
	}
	defer c.Close()

	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read coalesced bytes: %v", err)
	}
	if string(got) != "PEER-HANDSHAKE-OK" {
		t.Fatalf("coalesced handshake bytes lost or corrupted: got %q", string(got))
	}

	// R3-02: useTLS=true must initiate TLS handshake and MUST NOT send plaintext Proxy-Authorization
	plainLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer plainLn.Close()

	rawRecvd := make(chan []byte, 1)
	go func() {
		conn, err := plainLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 256)
		n, _ := conn.Read(buf)
		rawRecvd <- append([]byte(nil), buf[:n]...)
		// Respond with non-TLS bytes so TLS handshake fails immediately
		_, _ = conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
	}()

	tlsDialer := &httpConnectDialer{
		proxyAddr:  plainLn.Addr().String(),
		useTLS:     true,
		serverName: "proxy.example.com",
		authHdr:    "Basic c2VjcmV0OnBhc3M=",
		base:       &net.Dialer{Timeout: 5 * time.Second},
	}
	if conn, err := tlsDialer.Dial(context.Background(), "peer.example:6881"); err == nil {
		_ = conn.Close()
		t.Fatal("expected HTTPS proxy dial against plain TCP listener to fail TLS handshake")
	}
	firstBytes := <-rawRecvd
	if strings.Contains(string(firstBytes), "CONNECT") || strings.Contains(string(firstBytes), "c2VjcmV0") {
		t.Fatalf("HTTPS proxy sent plaintext CONNECT or credentials before TLS handshake: %q", string(firstBytes))
	}
}

func TestUpdateProxyRapidSwitchNoBoltDBLockRace(t *testing.T) {
	// R3-02: Rapid UpdateProxy followed immediately by ensureClient() must wait for BoltDB close cleanly.
	eng := New(Config{
		DataDir:    t.TempDir(),
		DisableDHT: true,
		ListenPort: 0,
	})
	defer eng.Close()

	if _, err := eng.ensureClient(); err != nil {
		t.Fatalf("initial ensureClient failed: %v", err)
	}
	eng.UpdateProxy("socks5://127.0.0.1:1080")
	if _, err := eng.ensureClient(); err != nil {
		t.Fatalf("ensureClient after UpdateProxy failed (possible BoltDB lock race): %v", err)
	}
	eng.UpdateProxy("")
	if _, err := eng.ensureClient(); err != nil {
		t.Fatalf("ensureClient after clearing proxy failed: %v", err)
	}

	// R7-02: If a torrent is currently active under the old proxy policy and UpdateProxy changes
	// cfg.ProxyURL, ensureClient() MUST refuse to silently attach new tasks to the stale unproxied client.
	if _, err := eng.ensureClient(); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.activeHashes["0123456789abcdef0123456789abcdef01234567"] = "active-bt-1"
	eng.mu.Unlock()

	eng.UpdateProxy("socks5://127.0.0.1:1080")
	if _, err := eng.ensureClient(); err == nil {
		t.Fatal("expected ensureClient to reject new task attachment while active torrent still holds old unproxied client")
	}

	// Once the active torrent finishes/pauses and releases activeHashes, ensureClient rebuilds cleanly
	eng.mu.Lock()
	delete(eng.activeHashes, "0123456789abcdef0123456789abcdef01234567")
	eng.mu.Unlock()
	// R8-01: Calling UpdateProxy again with the same target proxy after activeHashes drains must
	// idempotently close the mismatched idle client immediately.
	eng.UpdateProxy("socks5://127.0.0.1:1080")
	if _, err := eng.ensureClient(); err != nil {
		t.Fatalf("expected ensureClient to rebuild with new proxy after activeHashes drained: %v", err)
	}
}

func TestBTInternalHTTPSSRFGuardAndEnvProxySupport(t *testing.T) {
	// R9-01: Verify BT engine's internal HTTP paths (WebSeeds, BEP 9 xs= sources, HTTP trackers)
	// block loopback/link-local/unspecified targets and honor system HTTP_PROXY when ProxyURL == "".
	var victimHits int32
	victimSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&victimHits, 1)
		_, _ = w.Write([]byte("local-secret"))
	}))
	defer victimSrv.Close()

	var proxyHits int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		_, _ = w.Write([]byte("proxied-tracker-ok"))
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	eng := New(Config{
		DataDir:    t.TempDir(),
		ProxyURL:   "",
		DisableDHT: true,
		ListenPort: 0,
	})
	defer eng.Close()

	// Exercise the restricted HTTP client & proxy/dialer wired by ensureClient
	if _, err := eng.ensureClient(); err != nil {
		t.Fatalf("ensureClient failed: %v", err)
	}

	// Verify restricted client blocks loopback & link-local (both direct and via HTTP_PROXY)
	// and routes public URLs through system HTTP_PROXY.
	proxyFunc, dialFn := buildTestBTHTTPFuncs("")
	hc := &http.Client{
		Transport: &http.Transport{
			Proxy:       proxyFunc,
			DialContext: dialFn,
		},
	}
	for _, blocked := range []string{
		victimSrv.URL + "/internal",
		"http://localhost:16888/api/ping",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/",
		"http://[fe80::1%2513]/meta",
	} {
		req, _ := http.NewRequest(http.MethodGet, blocked, nil)
		if resp, err := hc.Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected BT internal HTTP to block %q", blocked)
		}
	}
	if atomic.LoadInt32(&victimHits) != 0 {
		t.Fatalf("local loopback victim was hit %d times!", victimHits)
	}

	pubReq, _ := http.NewRequest(http.MethodGet, "http://tracker.public.invalid/announce", nil)
	resp, err := hc.Do(pubReq)
	if err != nil {
		t.Fatalf("expected BT internal HTTP to route public tracker through system HTTP_PROXY, got %v", err)
	}
	_ = resp.Body.Close()
	if atomic.LoadInt32(&proxyHits) != 1 {
		t.Fatalf("expected 1 hit on system HTTP_PROXY, got %d", proxyHits)
	}
}

func buildTestBTHTTPFuncs(proxyURL string) (
	func(*http.Request) (*url.URL, error),
	func(context.Context, string, string) (net.Conn, error),
) {
	return httpengine.NewRestrictedProxyAndDialer(proxyURL)
}

func TestBTGlobalProxySpecFilterBlocklistAndBiDi(t *testing.T) {
	// 1. filterTorrentSpecForProxy must strip DHT nodes, UDP trackers, restricted PeerAddrs, and unsafe Sources.
	spec := &torrent.TorrentSpec{
		Trackers: [][]string{
			{"udp://tracker.evil.test:6969/announce", "https://tracker.legit.example/announce", "http://127.1:16888/announce"},
		},
		PeerAddrs: []string{"127.0.0.1:16888", "0x7f000001:6881", "169.254.169.254:80", "93.184.216.34:51413"},
		Sources:   []string{"http://127.0.0.1:16888/x.torrent", "https://cdn.legit.example/x.torrent"},
	}
	filterTorrentSpecForProxy(spec)
	if len(spec.Trackers) != 1 || len(spec.Trackers[0]) != 1 || spec.Trackers[0][0] != "https://tracker.legit.example/announce" {
		t.Fatalf("unexpected filtered trackers: %+v", spec.Trackers)
	}
	if len(spec.PeerAddrs) != 1 || spec.PeerAddrs[0] != "93.184.216.34:51413" {
		t.Fatalf("unexpected filtered PeerAddrs: %+v", spec.PeerAddrs)
	}
	if len(spec.Sources) != 1 || spec.Sources[0] != "https://cdn.legit.example/x.torrent" {
		t.Fatalf("unexpected filtered Sources: %+v", spec.Sources)
	}

	// 2. Production restrictedPeerBlocklist must block loopback, link-local, unspecified while allowing public IPs.
	bl := restrictedPeerBlocklist{allowLoopback: false}
	for _, blocked := range []string{"127.0.0.1", "169.254.169.254", "0.0.0.0", "::1", "fe80::1"} {
		if _, hit := bl.Lookup(net.ParseIP(blocked)); !hit {
			t.Fatalf("expected IPBlocklist to block %s", blocked)
		}
	}
	if _, hit := bl.Lookup(net.ParseIP("93.184.216.34")); hit {
		t.Fatal("expected public peer IP to be allowed by IPBlocklist")
	}

	// 3. BiDi RLO extension spoofing must be rejected in torrent path components.
	if isSafeTorrentPathComponent("invoice_\u202Efdp.exe") {
		t.Fatal("expected BiDi RLO torrent filename rejected")
	}
}

func TestRound13BTDirectSpecSanitizeSingleFileCustomNameAndDisplayName(t *testing.T) {
	// R13-10: Direct-mode sanitizeTorrentSpec must strip hostname x.pe=, non-canonical loopback IPs,
	// and restricted Sources/Webseeds while preserving valid public IP peers.
	directSpec := &torrent.TorrentSpec{
		PeerAddrs: []string{"localhost:6881", "internal.corp:6881", "127.1:6881", "93.184.216.34:51413"},
		Sources:   []string{"http://127.0.0.1:16888/leak.torrent", "https://cdn.example.com/ok.torrent"},
		Webseeds:  []string{"http://169.254.169.254/latest", "https://cdn.example.com/file.bin"},
	}
	sanitizeTorrentSpec(directSpec, false, false)
	if len(directSpec.PeerAddrs) != 1 || directSpec.PeerAddrs[0] != "93.184.216.34:51413" {
		t.Fatalf("expected direct-mode PeerAddrs filtered to only public IP, got %+v", directSpec.PeerAddrs)
	}
	if len(directSpec.Sources) != 1 || directSpec.Sources[0] != "https://cdn.example.com/ok.torrent" {
		t.Fatalf("unexpected direct-mode Sources: %+v", directSpec.Sources)
	}
	if len(directSpec.Webseeds) != 1 || directSpec.Webseeds[0] != "https://cdn.example.com/file.bin" {
		t.Fatalf("unexpected direct-mode Webseeds: %+v", directSpec.Webseeds)
	}

	// R13-10: restrictedPeerBlocklist must block NAT64 and IPv4-mapped loopback peers.
	bl := restrictedPeerBlocklist{allowLoopback: false}
	for _, blocked := range []string{"64:ff9b::127.0.0.1", "::ffff:127.0.0.1", "::"} {
		if _, hit := bl.Lookup(net.ParseIP(blocked)); !hit {
			t.Fatalf("expected restrictedPeerBlocklist to block %s", blocked)
		}
	}

	// R13-03: Single-file torrent with CustomFilename=true must write to chosenRoot via FilePathMaker,
	// and ExtractDisplayName must return the original file name including extension.
	seedDir := t.TempDir()
	payload := make([]byte, 64*1024)
	_, _ = rand.Read(payload)
	expectedHash := sha256.Sum256(payload)
	seedFile := filepath.Join(seedDir, "archive.iso")
	if err := os.WriteFile(seedFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 16 * 1024}
	if err := info.BuildFromFilePath(seedFile); err != nil {
		t.Fatal(err)
	}
	infoBytes, _ := bencode.Marshal(info)
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var torrentBuf bytes.Buffer
	_ = mi.Write(&torrentBuf)

	if dn := ExtractDisplayName(torrentBuf.Bytes()); dn != "archive.iso" {
		t.Fatalf("expected ExtractDisplayName=archive.iso, got %q", dn)
	}

	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = seedDir
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.DisableWebtorrent = true
	seedCfg.ListenPort = 0
	seedStorage := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: seedDir, DisableMmap: true})
	seedCfg.DefaultStorage = seedStorage
	seeder, err := torrent.NewClient(seedCfg)
	if err != nil {
		_ = seedStorage.Close()
		t.Fatal(err)
	}
	defer func() {
		seeder.Close()
		_ = seedStorage.Close()
	}()
	st, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()

	eng := New(Config{
		DataDir:               t.TempDir(),
		StopSeedingOnComplete: true,
		DisableDHT:            true,
		AllowLoopbackPeers:    true,
	})
	defer eng.Close()

	leechDir := t.TempDir()
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), seeder.LocalPort())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var outPath string
	if err := eng.Download(ctx, &model.Task{
		ID:             "r13-bt-custom-single",
		Type:           model.TaskTypeBT,
		URL:            magnet,
		Filename:       "renamed_release.iso",
		CustomFilename: true,
		SaveDir:        leechDir,
	}, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.FilePath != "" {
				outPath = u.FilePath
			}
		},
	}); err != nil {
		t.Fatalf("custom-named single-file BT download failed: %v", err)
	}
	wantPath := filepath.Join(leechDir, "renamed_release.iso")
	if filepath.Clean(outPath) != filepath.Clean(wantPath) {
		t.Fatalf("expected single-file BT written to %q, got %q", wantPath, outPath)
	}
	got, err := os.ReadFile(wantPath)
	if err != nil || sha256.Sum256(got) != expectedHash {
		t.Fatalf("single-file BT custom output mismatch: err=%v", err)
	}
}

func TestRound14BTLowRateBurstDirectUDPTrackerFilterAndCaseCollision(t *testing.T) {
	// R14-09: Direct-mode sanitizeTorrentSpec must filter loopback, 0.0.0.0/8, and multicast UDP trackers.
	spec := &torrent.TorrentSpec{
		Trackers: [][]string{{
			"udp://127.0.0.1:6969/announce",
			"udp://0.0.0.1:6969/announce",
			"udp://239.255.255.250:1900/announce",
			"udp://[::ffff:0:127.0.0.1]:6969/announce",
		}},
	}
	sanitizeTorrentSpec(spec, false, false)
	if len(spec.Trackers) != 0 {
		t.Fatalf("expected restricted UDP trackers stripped in direct mode, got %+v", spec.Trackers)
	}

	// R14-16: Case-insensitive Windows file collision inside multi-file torrent must be rejected.
	if runtime.GOOS == "windows" {
		collisionInfo := metainfo.Info{
			Name: "Pack",
			Files: []metainfo.FileInfo{
				{Path: []string{"Docs", "Readme.txt"}, Length: 10},
				{Path: []string{"docs", "readme.TXT"}, Length: 12},
			},
		}
		if _, err := validateTorrentPaths(t.TempDir(), &collisionInfo); err == nil {
			t.Fatal("expected case-insensitive duplicate file path rejected on Windows")
		}
		// Self-Audit Defect 4B: File .part vs directory collision (SUB -> SUB.part vs sub.part/a.txt) must be rejected.
		partDirCollision := metainfo.Info{
			Name: "PackPartDir",
			Files: []metainfo.FileInfo{
				{Path: []string{"SUB"}, Length: 10},
				{Path: []string{"sub.part", "a.txt"}, Length: 12},
			},
		}
		if _, err := validateTorrentPaths(t.TempDir(), &partDirCollision); err == nil {
			t.Fatal("expected file .part vs directory collision rejected")
		}
	}
	// Self-Audit Defect 4B: BEP 47 padding files sharing .pad/16384 must be allowed.
	padInfo := metainfo.Info{
		Name: "PaddedPack",
		Files: []metainfo.FileInfo{
			{Path: []string{"a.bin"}, Length: 100},
			{Path: []string{".pad", "16384"}, Length: 16284, ExtendedFileAttrs: metainfo.ExtendedFileAttrs{Attr: "p"}},
			{Path: []string{"b.bin"}, Length: 200},
			{Path: []string{".pad", "16384"}, Length: 16184, ExtendedFileAttrs: metainfo.ExtendedFileAttrs{Attr: "p"}},
		},
	}
	if _, err := validateTorrentPaths(t.TempDir(), &padInfo); err != nil {
		t.Fatalf("expected BEP 47 shared .pad entries allowed, got %v", err)
	}

	// R14-16 & Self-Audit Defect 4A: All-zero v2 magnet (standalone OR hybrid with valid v1) must be rejected.
	zeroV2Magnet := "magnet:?xt=urn:btmh:1220" + strings.Repeat("0", 64)
	if v1, v2 := ExtractInfoHashes(zeroV2Magnet, nil); v1 != "" || v2 != "" {
		t.Fatalf("expected all-zero v2 magnet rejected, got v1=%q v2=%q", v1, v2)
	}
	hybridZeroV2 := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&xt=urn:btmh:1220" + strings.Repeat("0", 64)
	if v1, v2 := ExtractInfoHashes(hybridZeroV2, nil); v1 != "" || v2 != "" {
		t.Fatalf("expected hybrid magnet with all-zero v2 btmh rejected, got v1=%q v2=%q", v1, v2)
	}

	// R14-01: End-to-end BT download with low 16 KB/s download & upload limits must NOT panic or stall
	// on anacrolix/torrent's 128 KiB read buffer or peer upload request chunks.
	payload := bytes.Repeat([]byte("LOW-LIMIT-BT-CHUNK"), 512) // ~9 KiB
	seedDir := t.TempDir()
	srcFile := filepath.Join(seedDir, "lowrate.bin")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 16384}
	if err := info.BuildFromFilePath(srcFile); err != nil {
		t.Fatal(err)
	}
	var mi metainfo.MetaInfo
	mi.InfoBytes, _ = bencode.Marshal(info)

	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = seedDir
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.DisableWebtorrent = true
	seedCfg.ListenPort = 0
	seedStorage := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: seedDir, DisableMmap: true})
	seedCfg.DefaultStorage = seedStorage
	seeder, err := torrent.NewClient(seedCfg)
	if err != nil {
		_ = seedStorage.Close()
		t.Fatal(err)
	}
	defer func() {
		seeder.Close()
		_ = seedStorage.Close()
	}()
	st, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()

	eng := New(Config{
		DataDir:               t.TempDir(),
		DownloadLimit:         16 * 1024, // 16 KB/s (< 128 KiB buffer!)
		UploadLimit:           16 * 1024, // 16 KB/s (< 1 MiB peer request!)
		StopSeedingOnComplete: true,
		DisableDHT:            true,
		AllowLoopbackPeers:    true,
	})
	defer eng.Close()

	leechDir := t.TempDir()
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), seeder.LocalPort())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := eng.Download(ctx, &model.Task{
		ID:       "r14-bt-low-limit",
		Type:     model.TaskTypeBT,
		URL:      magnet,
		Filename: "lowrate.bin",
		SaveDir:  leechDir,
	}, Callbacks{}); err != nil {
		t.Fatalf("low-rate BT download failed (burst regression!): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(leechDir, "lowrate.bin"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("low-rate BT output mismatch: len=%d err=%v", len(got), err)
	}
}

func TestRound15BTV2CanonicalHashZeroByteSeedingAndUploadDebtReset(t *testing.T) {
	// R15-05 & R15-07: Pure BEP 52 v2 zero-byte torrent with StopSeedingOnComplete=false and SeedRatioLimit=1.0
	// must (1) preserve canonical "v2:<64-hex>" InfoHash (never overwriting with truncated 40-hex short hash),
	// and (2) finish immediately instead of seeding infinitely at ratio 0.0.
	pureV2Torrent := []byte("d4:infod9:file treed9:empty.txtd0:d6:lengthi0eeee12:meta versioni2e4:name9:empty.txt12:piece lengthi16384eee")
	expV1, expV2 := ExtractInfoHashes("", pureV2Torrent)
	if expV1 != "" || !strings.HasPrefix(expV2, "v2:") || len(expV2) != 3+64 {
		t.Fatalf("expected pure v2 torrent infohash, got v1=%q v2=%q", expV1, expV2)
	}

	eng := New(Config{
		DataDir:               t.TempDir(),
		UploadLimit:           4 * 1024,
		StopSeedingOnComplete: false,
		SeedRatioLimit:        1.0,
		DisableDHT:            true,
		AllowLoopbackPeers:    true,
	})
	defer eng.Close()

	// R15-07: Verify raising BT upload limit clears negative token debt on eng.ulLimit.
	res := eng.ulLimit.ReserveN(time.Now(), 512*1024)
	if !res.OK() || res.Delay() < 30*time.Second {
		t.Fatalf("expected initial upload debt at 4 KB/s, ok=%v delay=%v", res.OK(), res.Delay())
	}
	eng.SetRateLimits(0, 256*1024)
	afterRaise := eng.ulLimit.ReserveN(time.Now(), 16*1024)
	if !afterRaise.OK() || afterRaise.Delay() > 200*time.Millisecond {
		t.Fatalf("expected upload limiter debt cleared after SetRateLimits raise, ok=%v delay=%v", afterRaise.OK(), afterRaise.Delay())
	}

	var lastHash, lastHashV2 string
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	err := eng.Download(ctx, &model.Task{
		ID:          "r15-bt-purev2-zero",
		Type:        model.TaskTypeBT,
		Filename:    "empty.txt",
		SaveDir:     t.TempDir(),
		TorrentData: pureV2Torrent,
	}, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if u.InfoHash != "" {
				lastHash = u.InfoHash
			}
			if u.InfoHashV2 != "" {
				lastHashV2 = u.InfoHashV2
			}
		},
	})
	if err != nil {
		t.Fatalf("pure-v2 zero-byte torrent with SeedRatioLimit=1.0 failed or hung in infinite seeding: %v", err)
	}
	if lastHash != expV2 || lastHashV2 != expV2 {
		t.Fatalf("pure-v2 InfoHash was polluted! got InfoHash=%q InfoHashV2=%q want %q", lastHash, lastHashV2, expV2)
	}
}

func TestRound16BTProxyRebuildDoesNotSelfBlockActiveCaller(t *testing.T) {
	// R16-02: Calling UpdateProxy while a BT task is active (leaving e.client on the old proxy
	// until the active task finishes) must NOT cause the next Download/acquireClientForHashes
	// to self-block on its own just-registered hash inside ensureClientLocked.
	eng := New(Config{
		DataDir:               t.TempDir(),
		StopSeedingOnComplete: true,
		DisableDHT:            true,
		AllowLoopbackPeers:    true,
	})
	defer eng.Close()

	hashA := "0123456789abcdef0123456789abcdef01234567"
	hashB := "fedcba9876543210fedcba9876543210fedcba98"

	_, activeProxyA, _, _, releaseA, err := eng.acquireClientForHashes("task-a", []string{hashA})
	if err != nil {
		t.Fatalf("initial acquireClientForHashes failed: %v", err)
	}
	if activeProxyA != "" {
		t.Fatalf("expected initial direct clientProxy \"\", got %q", activeProxyA)
	}

	// Switch proxy while task-a is still active (UpdateProxy records cfg.ProxyURL without closing active client).
	eng.UpdateProxy("http://127.0.0.1:17890")

	// While task-a is still active, a second task MUST still be rejected to avoid closing task-a's client.
	if _, _, _, _, _, err := eng.acquireClientForHashes("task-b", []string{hashB}); err == nil {
		t.Fatal("expected acquireClientForHashes to reject proxy rebuild while another task is still active")
	}

	// Once task-a exits (without calling UpdateProxy a second time), task-b MUST rebuild e.client cleanly.
	releaseA()
	_, activeProxyB, _, _, releaseB, err := eng.acquireClientForHashes("task-b", []string{hashB})
	if err != nil {
		t.Fatalf("expected acquireClientForHashes to rebuild client on new proxy after task-a released, got: %v", err)
	}
	defer releaseB()
	if activeProxyB != "http://127.0.0.1:17890" {
		t.Fatalf("expected rebuilt clientProxy %q, got %q", "http://127.0.0.1:17890", activeProxyB)
	}
}

func TestRound17BTSeedingDoesNotRebuildLargeFilesEveryTick(t *testing.T) {
	// R17-01: On a >200-file BT torrent with StopSeedingOnComplete=false, only the initial
	// completion transition tick may set FilesUpdated=true; subsequent steady seeding ticks
	// must emit FilesUpdated=false (nil Files) so R16-03 omission holds during seeding.
	seedBase := t.TempDir()
	packDir := filepath.Join(seedBase, "LargeSeedPack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const numFiles = 205
	for i := 0; i < numFiles; i++ {
		p := filepath.Join(packDir, fmt.Sprintf("f_%03d.bin", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("payload-%03d-----", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	info := metainfo.Info{PieceLength: 16384}
	if err := info.BuildFromFilePath(packDir); err != nil {
		t.Fatal(err)
	}
	var mi metainfo.MetaInfo
	mi.InfoBytes, _ = bencode.Marshal(info)

	seedCfg := torrent.NewDefaultClientConfig()
	seedCfg.DataDir = seedBase
	seedCfg.Seed = true
	seedCfg.NoDHT = true
	seedCfg.DisableUTP = true
	seedCfg.DisableWebtorrent = true
	seedCfg.ListenPort = 0
	seedStorage := storage.NewFileOpts(storage.NewFileClientOpts{ClientBaseDir: seedBase, DisableMmap: true})
	seedCfg.DefaultStorage = seedStorage
	seeder, err := torrent.NewClient(seedCfg)
	if err != nil {
		_ = seedStorage.Close()
		t.Fatal(err)
	}
	defer func() {
		seeder.Close()
		_ = seedStorage.Close()
	}()
	st, err := seeder.AddTorrent(&mi)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()

	eng := New(Config{
		DataDir:               t.TempDir(),
		StopSeedingOnComplete: false,
		SeedRatioLimit:        0,
		DisableDHT:            true,
		AllowLoopbackPeers:    true,
	})
	defer eng.Close()

	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&x.pe=127.0.0.1:%d", mi.HashInfoBytes().HexString(), seeder.LocalPort())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var mu sync.Mutex
	var seedingUpdates []ProgressUpdate
	dlErr := eng.Download(ctx, &model.Task{
		ID:       "r17-large-seed",
		Type:     model.TaskTypeBT,
		URL:      magnet,
		Filename: "LargeSeedPack",
		SaveDir:  t.TempDir(),
	}, Callbacks{
		OnProgress: func(u ProgressUpdate) {
			if !u.Seeding {
				return
			}
			mu.Lock()
			seedingUpdates = append(seedingUpdates, u)
			count := len(seedingUpdates)
			mu.Unlock()
			if count >= 3 {
				cancel()
			}
		},
	})
	if dlErr != nil && dlErr != context.Canceled {
		t.Fatalf("seeding BT download failed unexpectedly: %v", dlErr)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seedingUpdates) < 3 {
		t.Fatalf("expected at least 3 seeding ticks, got %d", len(seedingUpdates))
	}
	if !seedingUpdates[0].FilesUpdated || len(seedingUpdates[0].Files) != numFiles {
		t.Fatalf("expected first seeding tick to send all %d files, got updated=%v len=%d", numFiles, seedingUpdates[0].FilesUpdated, len(seedingUpdates[0].Files))
	}
	for i := 1; i < len(seedingUpdates); i++ {
		if seedingUpdates[i].FilesUpdated || len(seedingUpdates[i].Files) != 0 {
			t.Fatalf("expected steady seeding tick %d to omit BTFiles, got updated=%v len=%d", i, seedingUpdates[i].FilesUpdated, len(seedingUpdates[i].Files))
		}
	}
}
