package util

import (
	"testing"

	"velodown/internal/model"
)

func TestFilenameExtraction(t *testing.T) {
	fn := FilenameFromHeadersOrURL(`attachment; filename*=UTF-8''%E6%B5%8B%E8%AF%95%E6%96%87%E4%BB%B6.zip`, "https://example.com/dl?id=1", "application/zip")
	if fn != "测试文件.zip" {
		t.Fatalf("expected 测试文件.zip, got %q", fn)
	}
	fn2 := FilenameFromHeadersOrURL("", "https://cdn.example.com/a/b/video_demo.mp4?token=abc", "video/mp4")
	if fn2 != "video_demo.mp4" {
		t.Fatalf("expected video_demo.mp4, got %q", fn2)
	}
	sanitized := SanitizeFilename(`../../evil:name*?.exe`)
	if sanitized != "evil_name__.exe" {
		t.Fatalf("unexpected sanitize result: %q", sanitized)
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
