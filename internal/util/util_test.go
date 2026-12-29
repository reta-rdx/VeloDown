package util

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"velodown/internal/model"
)

func TestFilenameExtraction(t *testing.T) {
	fn := FilenameFromHeadersOrURL(`attachment; filename*=UTF-8''%E6%B5%8B%E8%AF%95%E6%96%87%E4%BB%B6.zip`, "https://example.com/dl?id=1", "application/zip")
	if fn != "测试文件.zip" {
		t.Fatalf("expected 测试文件.zip, got %q", fn)
	}
	// R12-01: Bare Content-Disposition without filename/filename* must return empty from FilenameFromContentDisposition
	if got := FilenameFromContentDisposition("attachment"); got != "" {
		t.Fatalf("expected empty for bare attachment, got %q", got)
	}
	if got := FilenameFromContentDisposition("inline"); got != "" {
		t.Fatalf("expected empty for bare inline, got %q", got)
	}
	if got := FilenameFromContentDisposition(`attachment; filename="RealInstaller.exe"`); got != "RealInstaller.exe" {
		t.Fatalf("expected RealInstaller.exe, got %q", got)
	}
	// Global Pillar 2: Unicode case-expansion (Turkish İ U+0130) must NEVER panic in fallback parser
	turkishCD := "x=" + strings.Repeat("\u0130", 12) + "; filename=safe.zip"
	if got := FilenameFromContentDisposition(turkishCD); got != "safe.zip" {
		t.Fatalf("expected safe.zip without panic on Turkish İ header, got %q", got)
	}
	// RFC 5987 filename* must preserve literal '+' and must not double-unescape %2520
	if got := FilenameFromContentDisposition("attachment; filename*=UTF-8''C%2B%2B+Guide%2520v1.pdf"); got != "C+++Guide%20v1.pdf" {
		t.Fatalf("expected single PathUnescape preserving '+', got %q", got)
	}
	// BiDi RLO extension spoofing must be stripped
	if got := SanitizeFilename("invoice_\u202Efdp.exe"); got != "invoice_fdp.exe" {
		t.Fatalf("expected BiDi RLO stripped, got %q", got)
	}
	// Dynamic script URL with binary MIME should adopt real binary extension
	if got := FilenameFromHeadersOrURL("", "https://example.com/download.php?id=9", "application/zip"); got != "download.zip" {
		t.Fatalf("expected download.zip for download.php + application/zip, got %q", got)
	}
	// FinalizePartFileNoReplace must never overwrite an existing sibling file
	tmpDir := t.TempDir()
	existing := filepath.Join(tmpDir, "target.bin")
	part := existing + ".vdlpart"
	_ = os.WriteFile(existing, []byte("KEEP-ME"), 0o644)
	_ = os.WriteFile(part, []byte("NEW-DATA"), 0o644)
	finalPath, _, err := FinalizePartFileNoReplace(part, existing)
	if err != nil || filepath.Clean(finalPath) == filepath.Clean(existing) {
		t.Fatalf("expected FinalizePartFileNoReplace to allocate distinct path, got %q err=%v", finalPath, err)
	}
	kept, _ := os.ReadFile(existing)
	if string(kept) != "KEEP-ME" {
		t.Fatalf("existing file was overwritten: %q", string(kept))
	}
	fn2 := FilenameFromHeadersOrURL("", "https://cdn.example.com/a/b/video_demo.mp4?token=abc", "video/mp4")
	if fn2 != "video_demo.mp4" {
		t.Fatalf("expected video_demo.mp4, got %q", fn2)
	}
	sanitized := SanitizeFilename(`../../evil:name*?.exe`)
	if sanitized != "evil_name__.exe" {
		t.Fatalf("unexpected sanitize result: %q", sanitized)
	}
	// AUD-09: Multi-dot reserved DOS device names & trailing spaces before dot
	if got := SanitizeFilename("CON.tar.gz"); got != "_CON.tar.gz" {
		t.Fatalf("expected _CON.tar.gz, got %q", got)
	}
	if got := SanitizeFilename("NUL .txt"); got != "_NUL .txt" {
		t.Fatalf("expected _NUL .txt, got %q", got)
	}
	// AUD-14: Preserve literal '+' characters via PathUnescape instead of QueryUnescape
	if got := SanitizeFilename("C++_Guide+v2.pdf"); got != "C++_Guide+v2.pdf" {
		t.Fatalf("expected '+' preserved, got %q", got)
	}
	// AUD-14: Long extensions must not push filename length over 180 runes
	longName := "a." + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if got := SanitizeFilename(longName); len([]rune(got)) > 180 {
		t.Fatalf("expected sanitized length <= 180 runes, got %d", len([]rune(got)))
	}
}

func TestExpandBatchURLs(t *testing.T) {
	urls := ExpandBatchURLs("https://example.com/img_[001-003].jpg\nmagnet:?xt=urn:btih:1234567890abcdef")
	if len(urls) != 4 {
		t.Fatalf("expected 4 urls, got %d: %v", len(urls), urls)
	}
	if urls[0] != "https://example.com/img_001.jpg" || urls[2] != "https://example.com/img_003.jpg" {
		t.Fatalf("unexpected expansion: %v", urls)
	}
}

func TestDetectTaskType(t *testing.T) {
	if DetectTaskType("magnet:?xt=urn:btih:abc", "", false) != model.TaskTypeBT {
		t.Fatal("expected BT for magnet")
	}
	if DetectTaskType("https://example.com/live/index.m3u8?auth=1", "", false) != model.TaskTypeHLS {
		t.Fatal("expected HLS for m3u8")
	}
	if DetectTaskType("https://example.com/file.zip", "application/zip", false) != model.TaskTypeHTTP {
		t.Fatal("expected HTTP for zip")
	}
}

func TestIsSafeSubPath(t *testing.T) {
	base := t.TempDir()
	if IsSafeSubPath(base, base) {
		t.Fatal("base itself must not be considered a safe delete sub-path")
	}
	if IsSafeSubPath(base, filepath.Dir(base)) {
		t.Fatal("parent dir must not be a safe sub-path")
	}
	if IsSafeSubPath(base, filepath.Join(base, "..", "other")) {
		t.Fatal("traversal path must not be a safe sub-path")
	}
	if IsSafeSubPath(base, base+"-sibling") {
		t.Fatal("prefix-matching sibling dir must not be a safe sub-path")
	}
	if !IsSafeSubPath(base, filepath.Join(base, "file.bin")) {
		t.Fatal("direct child file must be a safe sub-path")
	}
	if !IsSafeSubPath(base, filepath.Join(base, "folder", "nested.bin")) {
		t.Fatal("nested child file must be a safe sub-path")
	}
}

func TestNormalizeProxyURL(t *testing.T) {
	validCases := map[string]string{
		"":                                      "",
		"   ":                                   "",
		"127.0.0.1:7890":                        "http://127.0.0.1:7890",
		"localhost:7890":                        "http://localhost:7890",
		"SOCKS5://127.0.0.1:1080":               "socks5://127.0.0.1:1080",
		"https://user:pass@proxy.example:8443": "https://user:pass@proxy.example:8443",
	}
	for in, want := range validCases {
		got, err := NormalizeProxyURL(in)
		if err != nil || got != want {
			t.Fatalf("NormalizeProxyURL(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}

	invalidCases := []string{
		"socks4://127.0.0.1:1080",
		"ftp://127.0.0.1:21",
		"http://",
		"http://:7890",
		"http://127.0.0.1:0",
		"http://127.0.0.1:70000",
		"http://127.0.0.1:abc",
		"http://127.0.0.1:7890 extra",
	}
	for _, bad := range invalidCases {
		if got, err := NormalizeProxyURL(bad); err == nil {
			t.Fatalf("expected error for invalid proxy %q, got %q", bad, got)
		}
	}
}

func TestRound13FilenameEdgeCasesAndPathContainment(t *testing.T) {
	// R13-17: Fallback Content-Disposition parser must prefer filename*= over filename= even with Unicode case expansion
	turkishCD := "x=" + strings.Repeat("\u0130", 8) + "; filename=fallback.zip; filename*=UTF-8''%E6%B5%8B%E8%AF%95.zip"
	if got := FilenameFromContentDisposition(turkishCD); got != "测试.zip" {
		t.Fatalf("expected filename*= to win over filename= in fallback parser, got %q", got)
	}

	// R13-17: Dot-only script name (/.php) with binary MIME must not produce dot-prefixed ".zip"
	if got := FilenameFromHeadersOrURL("", "https://example.com/.php", "application/zip"); got != "download.zip" {
		t.Fatalf("expected download.zip for /.php + application/zip, got %q", got)
	}

	// R13-17: Dynamic script extension replacement must still clamp final name to <=180 runes
	longScript := "https://example.com/" + strings.Repeat("a", 200) + ".php"
	if got := FilenameFromHeadersOrURL("", longScript, "application/zip"); len([]rune(got)) > 180 {
		t.Fatalf("expected final filename <=180 runes, got %d (%q)", len([]rune(got)), got)
	}

	// R13-11: Root-relative and drive-relative Windows targets must fail closed in IsSafeSubPath
	base := t.TempDir()
	for _, bad := range []string{`\evil.exe`, `C:evil.exe`, `D:foo\bar.bin`} {
		if IsSafeSubPath(base, bad) {
			t.Fatalf("expected IsSafeSubPath(%q, %q) = false", base, bad)
		}
	}

	// Self-Audit Defect 5: Truncation + TrimRight exposing reserved DOS device name must be escaped
	if got := SanitizeFilename("CON" + strings.Repeat(" ", 180) + "x"); got != "_CON" {
		t.Fatalf("expected _CON after truncation+trim, got %q", got)
	}

	// Self-Audit Follow-up: Volume GUID mount point targets must keep \\?\ prefix and fail closed
	for _, volTarget := range []string{`\\?\Volume{11111111-2222-3333-4444-555555555555}\`, `\??\Volume{11111111-2222-3333-4444-555555555555}\`} {
		norm := normalizeReadlinkTarget(volTarget)
		if !strings.HasPrefix(norm, `\\?\Volume{`) || !filepath.IsAbs(norm) {
			t.Fatalf("expected Volume GUID target %q to remain absolute extended path, got %q", volTarget, norm)
		}
		if lexicalStrictSubPath(`C:\Downloads`, norm+`payload.exe`) {
			t.Fatalf("expected Volume GUID target %q rejected by lexicalStrictSubPath", norm)
		}
	}
	if got := normalizeReadlinkTarget(`\??\C:\Outside`); got != `C:\Outside` {
		t.Fatalf("expected drive target stripped to C:\\Outside, got %q", got)
	}

	// Self-Audit Defect 1: Live Windows NTFS directory junctions must be resolved fail-closed
	// (blocking escape junctions while allowing legitimate junctions inside baseDir itself).
	if runtime.GOOS == "windows" {
		outside := t.TempDir()
		dlDir := t.TempDir()
		escapeJunc := filepath.Join(dlDir, "escape")
		if out, err := exec.Command("cmd", "/C", "mklink", "/J", escapeJunc, outside).CombinedOutput(); err == nil {
			defer os.Remove(escapeJunc)
			if IsSafeSubPath(dlDir, escapeJunc) {
				t.Fatalf("expected live NTFS escape junction rejected by IsSafeSubPath")
			}
			if IsSafeSubPath(dlDir, filepath.Join(escapeJunc, "payload.exe")) {
				t.Fatalf("expected non-existent child under live NTFS escape junction rejected by IsSafeSubPath")
			}
		} else {
			t.Logf("skipping junction escape check: %v (%s)", err, string(out))
		}

		realBase := t.TempDir()
		legitFile := filepath.Join(realBase, "existing.bin")
		_ = os.WriteFile(legitFile, []byte("ok"), 0o644)
		juncParent := t.TempDir()
		baseJunc := filepath.Join(juncParent, "downloads_link")
		if out, err := exec.Command("cmd", "/C", "mklink", "/J", baseJunc, realBase).CombinedOutput(); err == nil {
			defer os.Remove(baseJunc)
			if !IsSafeSubPath(baseJunc, filepath.Join(baseJunc, "existing.bin")) {
				t.Fatalf("expected existing file inside legitimate base NTFS junction to be allowed")
			}
		} else {
			t.Logf("skipping legitimate base junction check: %v (%s)", err, string(out))
		}
	}
}

func TestRound14BatchWildcardDoSReservedNamesUTF16AndHLSFilename(t *testing.T) {
	// R14-02: Non-URL wildcard lines must be rejected before range expansion (no 10^12 CPU spin).
	start := time.Now()
	if got := ExpandBatchURLs("not_a_url_[0-999999999999].zip"); len(got) != 0 {
		t.Fatalf("expected 0 URLs for invalid scheme wildcard, got %d", len(got))
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("ExpandBatchURLs spun too long on non-URL wildcard: %v", elapsed)
	}

	// R14-02: Near-MaxInt range with step > 1 must never overflow signed int into an infinite loop.
	maxUrls := ExpandBatchURLs("https://example.com/item_[9223372036854775806-9223372036854775807:2].bin")
	if len(maxUrls) != 1 || maxUrls[0] != "https://example.com/item_9223372036854775806.bin" {
		t.Fatalf("unexpected near-MaxInt expansion: %+v", maxUrls)
	}

	// R14-16: Reserved Windows console/clock/superscript device names and ADS stream syntax.
	for _, dev := range []string{"CONIN$", "conout$.txt", "CLOCK$", "COM\u00b9.log", "LPT\u00b3", "NUL:stream"} {
		if !IsReservedWindowsName(dev) {
			t.Fatalf("expected %q recognized as reserved Windows device name", dev)
		}
	}

	// R14-16: SanitizeFilename must cap UTF-16 code units <= 200 (multi-emoji) and UTF-8 bytes <= 200 (CJK).
	emojiName := SanitizeFilename(strings.Repeat("🎬", 180) + ".mp4")
	_, u16Len, bLen := stringFilenameMetrics(emojiName)
	if !strings.HasSuffix(emojiName, ".mp4") || u16Len > 200 || bLen > 200 {
		t.Fatalf("expected emoji filename <=200 UTF-16 & UTF-8 units with .mp4 suffix, got u16=%d bytes=%d %q", u16Len, bLen, emojiName)
	}
	cjkName := SanitizeFilename(strings.Repeat("测", 180) + ".mkv")
	_, cjkU16, cjkBytes := stringFilenameMetrics(cjkName)
	if !strings.HasSuffix(cjkName, ".mkv") || cjkU16 > 200 || cjkBytes > 200 {
		t.Fatalf("expected CJK filename <=200 UTF-16 & UTF-8 units with .mkv suffix, got u16=%d bytes=%d", cjkU16, cjkBytes)
	}

	// R14-17: NormalizeHLSFilename must preserve dotted titles while replacing known stream extensions.
	if got := NormalizeHLSFilename("Node.js Crash Course", `C:\ffmpeg.exe`); got != "Node.js Crash Course.mp4" {
		t.Fatalf("expected dotted title preserved as 'Node.js Crash Course.mp4', got %q", got)
	}
	if got := NormalizeHLSFilename("live_stream.m3u8", `C:\ffmpeg.exe`); got != "live_stream.mp4" {
		t.Fatalf("expected .m3u8 replaced with .mp4, got %q", got)
	}
	// Self-Audit Defect 5B: Placeholder/empty stems with .mp4 must normalize to video_<hex>.ts/.mp4.
	if got := NormalizeHLSFilename("download.mp4", ""); !strings.HasPrefix(got, "video_") || !strings.HasSuffix(got, ".ts") {
		t.Fatalf("expected download.mp4 without ffmpeg normalized to video_<hex>.ts, got %q", got)
	}
	if got := NormalizeHLSFilename(".mp4", `C:\ffmpeg.exe`); !strings.HasPrefix(got, "video_") || !strings.HasSuffix(got, ".mp4") {
		t.Fatalf("expected bare .mp4 normalized to video_<hex>.mp4, got %q", got)
	}
	// Self-Audit Defect 5A: Pathological zero-padding width must not OOM.
	if got := ExpandBatchURLs("https://example.com/[" + strings.Repeat("0", 50000) + "1-10].jpg"); len(got) != 0 {
		t.Fatalf("expected over-wide zero-padded wildcard rejected, got %d items", len(got))
	}
}

func TestRound17ExpandBatchPreservesMagnetRanges(t *testing.T) {
	// R17-02: Numeric [start-end] ranges inside magnet:? dn= titles must NEVER be expanded,
	// avoiding corrupted names, duplicate InfoHash failures, or exhausting the 500-URL cap.
	m1 := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Anime_[01-12]_1080p"
	m2 := "magnet:?xt=urn:btih:fedcba9876543210fedcba9876543210fedcba98&dn=Collection_[001-500]"
	input := m1 + "\n" + m2 + "\nhttps://example.com/ep_[01-02].mp4"
	got := ExpandBatchURLs(input)
	want := []string{
		m1,
		m2,
		"https://example.com/ep_01.mp4",
		"https://example.com/ep_02.mp4",
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d batch URLs, got %d: %v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("url[%d] mismatch:\ngot:  %q\nwant: %q", i, got[i], want[i])
		}
	}
}
