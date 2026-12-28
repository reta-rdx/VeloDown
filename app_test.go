package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFilterCLIArgs(t *testing.T) {
	dir := t.TempDir()
	torrentFile := filepath.Join(dir, "sample.torrent")
	if err := os.WriteFile(torrentFile, []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := filterCLIArgs([]string{
		"--minimized",
		"-dev",
		"not-a-url",
		filepath.Join(dir, "missing.torrent"),
		"https://example.com/file.zip",
		"magnet:?xt=urn:btih:0123456789abcdef",
		torrentFile,
	})
	if len(got) != 3 {
		t.Fatalf("expected 3 valid CLI args, got %d: %v", len(got), got)
	}
	if got[0] != "https://example.com/file.zip" || got[1] != "magnet:?xt=urn:btih:0123456789abcdef" || got[2] != torrentFile {
		t.Fatalf("unexpected filtered CLI args: %v", got)
	}
}
