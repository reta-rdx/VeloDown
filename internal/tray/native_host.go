//go:build windows

package tray

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const NativeHostName = "com.velodown.host"

var (
	chromeExtensionIDRe = regexp.MustCompile(`^[a-p]{32}$`)
	highRiskExts        = map[string]bool{
		".exe": true, ".msi": true, ".msp": true, ".bat": true, ".cmd": true,
		".com": true, ".ps1": true, ".vbs": true, ".vbe": true, ".js": true,
		".jse": true, ".wsf": true, ".wsh": true, ".scr": true, ".pif": true,
		".lnk": true, ".hta": true, ".reg": true, ".dll": true, ".cpl": true,
		".jar": true,
	}
)

type NativeHostManifest struct {
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Path           string   `json:"path"`
	Type           string   `json:"type"`
	AllowedOrigins []string `json:"allowed_origins"`
}

func nativeHostRegPaths() []string {
	return []string{
		`Software\Google\Chrome\NativeMessagingHosts\` + NativeHostName,
		`Software\Microsoft\Edge\NativeMessagingHosts\` + NativeHostName,
	}
}

// NormalizeExtensionID validates and normalizes a Chrome/Edge extension ID (32 lowercase a-p chars).
func NormalizeExtensionID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", fmt.Errorf("请先输入 Chrome/Edge 扩展程序 ID（在 chrome://extensions 页面可一键复制）")
	}
	lower := strings.ToLower(id)
	lower = strings.TrimPrefix(lower, "chrome-extension://")
	lower = strings.Trim(lower, "/")
	if !chromeExtensionIDRe.MatchString(lower) {
		return "", fmt.Errorf("扩展程序 ID 格式无效：应为 32 位小写字母（a-p），当前为 %q", id)
	}
	return lower, nil
}

// IsHighRiskExecutable reports whether targetPath has a Windows executable or script extension.
func IsHighRiskExecutable(targetPath string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(targetPath)))
	return highRiskExts[ext]
}

// FindNativeHostBinary locates velodown-native-host.exe next to the running binary or in build/bin.
func FindNativeHostBinary() string {
	exe, err := os.Executable()
	if err == nil {
		dir := filepath.Dir(exe)
		candidates := []string{
			filepath.Join(dir, "velodown-native-host.exe"),
			filepath.Join(dir, "build", "bin", "velodown-native-host.exe"),
		}
		for _, c := range candidates {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				return c
			}
		}
	}
	if wd, err := os.Getwd(); err == nil {
		c := filepath.Join(wd, "build", "bin", "velodown-native-host.exe")
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// IsNativeHostInstalled checks whether HKCU registry entries point to an existing manifest & host binary.
func IsNativeHostInstalled(dataDir string) bool {
	manifestPath := filepath.Join(dataDir, NativeHostName+".json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return false
	}
	var m NativeHostManifest
	if err := json.Unmarshal(data, &m); err != nil || m.Path == "" {
		return false
	}
	if _, err := os.Stat(m.Path); err != nil {
		return false
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, nativeHostRegPaths()[0], registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	val, _, err := k.GetStringValue("")
	return err == nil && strings.EqualFold(val, manifestPath)
}

// InstallNativeHost writes the Chrome/Edge Native Messaging manifest and registers it in HKCU (no admin required).
func InstallNativeHost(dataDir, extensionID string) (string, error) {
	normID, err := NormalizeExtensionID(extensionID)
	if err != nil {
		return "", err
	}

	hostBin := FindNativeHostBinary()
	if hostBin == "" {
		return "", fmt.Errorf("未找到 velodown-native-host.exe，请先完成项目构建")
	}

	origin := "chrome-extension://" + normID + "/"

	manifest := NativeHostManifest{
		Name:           NativeHostName,
		Description:    "VeloDown Browser Takeover Native Messaging Host",
		Path:           hostBin,
		Type:           "stdio",
		AllowedOrigins: []string{origin},
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", err
	}
	manifestPath := filepath.Join(dataDir, NativeHostName+".json")
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(manifestPath, raw, 0o644); err != nil {
		return "", fmt.Errorf("write manifest: %w", err)
	}

	for _, regPath := range nativeHostRegPaths() {
		k, _, err := registry.CreateKey(registry.CURRENT_USER, regPath, registry.SET_VALUE)
		if err != nil {
			return "", fmt.Errorf("register %s: %w", regPath, err)
		}
		err = k.SetStringValue("", manifestPath)
		_ = k.Close()
		if err != nil {
			return "", fmt.Errorf("set registry value %s: %w", regPath, err)
		}
	}

	return manifestPath, nil
}

// RevealInExplorer opens Windows Explorer and selects the file (or opens the folder if missing).
func RevealInExplorer(targetPath string) error {
	targetPath = filepath.Clean(targetPath)
	if _, err := os.Stat(targetPath); err == nil {
		return exec.Command("explorer.exe", "/select,", targetPath).Start()
	}
	dir := filepath.Dir(targetPath)
	if _, err := os.Stat(dir); err == nil {
		return exec.Command("explorer.exe", dir).Start()
	}
	return fmt.Errorf("path not found: %s", targetPath)
}

// OpenPath launches a file or folder with the default Windows handler.
func OpenPath(targetPath string) error {
	targetPath = filepath.Clean(targetPath)
	if _, err := os.Stat(targetPath); err != nil {
		return fmt.Errorf("file not found: %s", targetPath)
	}
	return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", targetPath).Start()
}
