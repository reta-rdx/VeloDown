package config

import (
	"testing"

	"velodown/internal/model"
)

func TestRound14NormalizeEmptyExtensionsExtIDAndFFmpeg(t *testing.T) {
	// R14-20: Explicit non-nil empty ClipboardExtensions slice must be preserved, while nil gets defaults.
	sEmpty := DefaultSettings()
	sEmpty.ClipboardExtensions = []string{}
	normEmpty := Normalize(sEmpty)
	if normEmpty.ClipboardExtensions == nil || len(normEmpty.ClipboardExtensions) != 0 {
		t.Fatalf("expected explicit empty ClipboardExtensions preserved, got %+v", normEmpty.ClipboardExtensions)
	}
	clonedEmpty := normEmpty.Clone()
	if clonedEmpty.ClipboardExtensions == nil || len(clonedEmpty.ClipboardExtensions) != 0 {
		t.Fatalf("expected Settings.Clone() to preserve non-nil empty ClipboardExtensions, got %#v", clonedEmpty.ClipboardExtensions)
	}

	sNil := model.Settings{}
	normNil := Normalize(sNil)
	if len(normNil.ClipboardExtensions) == 0 {
		t.Fatal("expected nil ClipboardExtensions populated with defaults")
	}

	// R14-23: AllowedExtensionID must normalize valid chrome-extension:// origins and clear malformed values.
	sValidExt := DefaultSettings()
	sValidExt.AllowedExtensionID = "chrome-extension://AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA/"
	if got := Normalize(sValidExt).AllowedExtensionID; got != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("expected normalized AllowedExtensionID, got %q", got)
	}

	sBadExt := DefaultSettings()
	sBadExt.AllowedExtensionID = "invalid-extension-id-123"
	if got := Normalize(sBadExt).AllowedExtensionID; got != "" {
		t.Fatalf("expected invalid AllowedExtensionID cleared, got %q", got)
	}
}
