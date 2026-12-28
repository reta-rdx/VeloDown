//go:build windows

package tray

import "testing"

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
	for _, risky := range []string{"setup.exe", "patch.MSI", "run.bat", "script.ps1", "shortcut.lnk", "macro.vbs"} {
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
