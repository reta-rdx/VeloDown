//go:build windows

package tray

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestNormalizeExtensionID(t *testing.T) {
	validID := "abcdefghijklmnopabcdefghijklmnop"
	got, err := NormalizeExtensionID(validID)
	if err != nil || got != validID {
		t.Fatalf("expected valid id %q, got %q err=%v", validID, got, err)
	}

	got2, err := NormalizeExtensionID("chrome-extension://" + validID + "/")
	if err != nil || got2 != validID {
		t.Fatalf("expected prefix-stripped id %q, got %q err=%v", validID, got2, err)
	}

	for _, bad := range []string{
		"",
		"short",
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", // outside a-p
		"abcdefghijklmnopabcdefghijklmnop/../../evil",
		"12345678901234567890123456789012",
	} {
		if _, err := NormalizeExtensionID(bad); err == nil {
			t.Fatalf("expected error for invalid extension ID %q", bad)
		}
	}
}

func TestIsHighRiskExecutable(t *testing.T) {
	for _, risky := range []string{
		"setup.exe", "patch.MSI", "run.bat", "script.ps1", "shortcut.lnk", "macro.vbs",
		"link.url", "help.chm", "console.msc", "scriptlet.sct", "disk.iso", "vm.vhdx", "tool.py", "report.docm",
		"pkg.msix", "bundle.msixbundle", "app.appinstaller", "launch.jnlp", "remote.rdp", "sheet.xlsb", "find.search-ms",
	} {
		if !IsHighRiskExecutable(risky) {
			t.Fatalf("expected %q to be high-risk executable", risky)
		}
	}
	for _, safe := range []string{"movie.mp4", "archive.zip", "book.pdf", "song.flac"} {
		if IsHighRiskExecutable(safe) {
			t.Fatalf("expected %q not to be flagged as high-risk executable", safe)
		}
	}
}

func TestTrayStartTooltipAndStopNoDeadlock(t *testing.T) {
	tr := Start(t.TempDir(), Actions{})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				tr.UpdateTooltip("VeloDown - testing concurrent tooltip")
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		tr.Stop()
		tr.Stop() // idempotent second Stop must also never hang
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("tray.Stop deadlocked under concurrent UpdateTooltip calls")
	}
	wg.Wait()
}

func TestIsNativeHostInstalledRequiresNonEmptyOrigins(t *testing.T) {
	dir := t.TempDir()
	hostExe := filepath.Join(dir, "velodown-native-host.exe")
	_ = os.WriteFile(hostExe, []byte("stub"), 0o644)
	manifest := filepath.Join(dir, NativeHostName+".json")
	_ = os.WriteFile(manifest, []byte(`{"name":"com.velodown.host","path":"`+filepath.ToSlash(hostExe)+`","type":"stdio","allowed_origins":[]}`), 0o644)
	if IsNativeHostInstalled(dir, "") {
		t.Fatal("expected IsNativeHostInstalled=false when allowed_origins is empty")
	}
}

func TestRound14OpenDirectoryRejectsFilesAndCopyUTF16Surrogates(t *testing.T) {
	// R14-08: OpenDirectory must refuse regular files so SaveDir pointing at an executable never runs it.
	dir := t.TempDir()
	exeFile := filepath.Join(dir, "planted.bat")
	if err := os.WriteFile(exeFile, []byte("@echo off\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := OpenDirectory(exeFile); err == nil {
		t.Fatal("expected OpenDirectory on a regular file to fail closed without launching")
	}
	if err := OpenDirectory(filepath.Join(exeFile, "subdir")); err == nil {
		t.Fatal("expected OpenDirectory under a file ancestor to fail closed")
	}
	if err := RevealInExplorer("   "); err == nil {
		t.Fatal("expected RevealInExplorer on empty string to fail closed")
	}
	if err := OpenPath(""); err == nil {
		t.Fatal("expected OpenPath on empty string to fail closed")
	}

	// R14-23: copyUTF16 must strip NUL runes and never leave an unpaired UTF-16 high surrogate at truncation boundary.
	var buf [6]uint16 // 5 usable code units + 1 NUL terminator
	// "abcd" = 4 units, leaving 1 unit before NUL; "🎬" requires 2 units (surrogate pair) -> must not split!
	copyUTF16(buf[:], "a\x00bcd🎬")
	for idx, u := range buf {
		if u >= 0xD800 && u <= 0xDBFF {
			if idx+1 >= len(buf) || buf[idx+1] < 0xDC00 || buf[idx+1] > 0xDFFF {
				t.Fatalf("unpaired UTF-16 high surrogate 0x%X at index %d in %v", u, idx, buf)
			}
		}
	}
	if buf[4] != 0 || buf[5] != 0 {
		t.Fatalf("expected truncated surrogate omitted cleanly, got %v", buf)
	}
}
