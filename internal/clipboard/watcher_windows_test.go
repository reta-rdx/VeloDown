//go:build windows

package clipboard

import "testing"

func TestExtractDownloadableURLsMagnetAndExtensions(t *testing.T) {
	exts := map[string]bool{".zip": true, ".mp4": true}
	input := `
https://example.com/page/about
magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=first
magnet:?dn=Ubuntu_ISO&tr=udp://tracker.example:1337&xt=urn:btih:fedcba9876543210fedcba9876543210fedcba98
magnet:?dn=missing_hash_only
https://cdn.example.com/archive.zip?token=1
https://video.example.com/live/index.m3u8
`
	got := extractDownloadableURLs(input, exts)
	if len(got) != 4 {
		t.Fatalf("expected 4 matched downloadable URLs, got %d: %v", len(got), got)
	}
	if got[0] != "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=first" {
		t.Fatalf("unexpected first match: %q", got[0])
	}
	if got[1] != "magnet:?dn=Ubuntu_ISO&tr=udp://tracker.example:1337&xt=urn:btih:fedcba9876543210fedcba9876543210fedcba98" {
		t.Fatalf("expected dn-first magnet link matched (R6-06), got %q", got[1])
	}
}

func TestIgnoreTextSuppressesSelfCopy(t *testing.T) {
	// R11-08: IgnoreText must pre-populate lastText so self-copied URLs do not re-trigger prompts.
	w := NewWatcher(true, []string{".zip"}, nil)
	w.IgnoreText("  https://example.com/archive.zip \r\n")
	w.mu.RLock()
	got := w.lastText
	w.mu.RUnlock()
	if got != "https://example.com/archive.zip" {
		t.Fatalf("expected trimmed lastText, got %q", got)
	}
}

func TestRound15ClipboardMultiDotStrictMagnetAndValidHashes(t *testing.T) {
	// R15-08: Support multi-dot extensions (.tar.gz / .tar.xz) and reject malformed magnet strings.
	exts := map[string]bool{".tar.gz": true, ".tar.xz": true}
	input := `
https://example.com/release-1.0.tar.gz?sig=abc
https://example.com/source.tar.xz
https://example.com/just.gz
magnet:?dn=fake&foo=xt=urn:invalid
magnet:?xt=urn:btih:not-a-valid-hex-hash
magnet:?xt=urn:btih:ABCDEFGHIJKLMNOPQRSTUVWXYZ234567&dn=base32ok
magnet:?xt=urn:btmh:1220aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&dn=v2ok
`
	got := extractDownloadableURLs(input, exts)
	if len(got) != 4 {
		t.Fatalf("expected 4 valid matches (2 multi-dot + base32 btih + v2 btmh), got %d: %v", len(got), got)
	}
}
