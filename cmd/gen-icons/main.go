package main

import (
	"fmt"
	"os"
	"path/filepath"

	"velodown/internal/tray"
)

func main() {
	targets := []struct {
		path string
		size int
	}{
		{"build/appicon.png", 512},
		{"extension/icons/icon16.png", 16},
		{"extension/icons/icon48.png", 48},
		{"extension/icons/icon128.png", 128},
	}

	for _, t := range targets {
		if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
			panic(err)
		}
		if err := os.WriteFile(t.path, tray.RenderAppIconPNG(t.size), 0o644); err != nil {
			panic(err)
		}
		fmt.Printf("generated %s (%dx%d)\n", t.path, t.size, t.size)
	}
}
