//go:build windows

package tray

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"velodown/internal/util"
)

const (
	NativeHostName          = "com.velodown.host"
	coinitApartmentThreaded = 0x2
	coinitDisableOle1DDE    = 0x4
)

var (
	ole32DLL            = windows.NewLazySystemDLL("ole32.dll")
	procCoInitializeEx  = ole32DLL.NewProc("CoInitializeEx")
	procCoUninitialize  = ole32DLL.NewProc("CoUninitialize")
	procShellExecuteW   = shell32DLL.NewProc("ShellExecuteW")
	highRiskExts        = map[string]bool{
		".exe": true, ".msi": true, ".msp": true, ".msu": true, ".mst": true,
		".msix": true, ".msixbundle": true, ".appx": true, ".appxbundle": true, ".appinstaller": true,
		".bat": true, ".cmd": true, ".com": true,
		".ps1": true, ".ps2": true, ".psc1": true, ".ps1xml": true, ".psm1": true, ".psd1": true,
		".vbs": true, ".vbe": true, ".js": true, ".jse": true,
		".ws": true, ".wsf": true, ".wsh": true, ".scr": true, ".pif": true,
		".lnk": true, ".url": true, ".hta": true, ".reg": true,
		".dll": true, ".cpl": true, ".jar": true, ".jnlp": true,
		".chm": true, ".msc": true, ".sct": true, ".wsc": true,
		".scf": true, ".shb": true, ".shs": true, ".inf": true,
		".ins": true, ".isp": true, ".msh": true, ".msh1": true,
		".msh2": true, ".mshxml": true, ".vbp": true, ".vsto": true, ".xbap": true,
		".application": true, ".appref-ms": true, ".diagcab": true,
		".settingcontent-ms": true, ".search-ms": true, ".library-ms": true, ".rdp": true,
		".iso": true, ".img": true, ".vhd": true, ".vhdx": true,
		".py": true, ".pyw": true, ".rb": true, ".sh": true,
		".xll": true, ".xlam": true, ".xlsb": true, ".docm": true, ".xlsm": true,
		".pptm": true, ".ppam": true, ".sldm": true, ".dotm": true, ".xltm": true, ".potm": true,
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
	return util.NormalizeExtensionIDString(raw)
}

// IsHighRiskExecutable reports whether targetPath has a Windows executable, script,
// container image, shortcut, or macro-enabled extension that warrants confirmation.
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

// ManifestAllowsExtension reports whether a Native Messaging manifest grants access to extensionID.
// An empty extensionID imposes no origin restriction.
func ManifestAllowsExtension(m NativeHostManifest, extensionID string) bool {
	wantID := strings.ToLower(strings.TrimSpace(extensionID))
	if wantID == "" {
		return true
	}
	wantOrigin := "chrome-extension://" + wantID + "/"
	for _, orig := range m.AllowedOrigins {
		if strings.EqualFold(strings.TrimSpace(orig), wantOrigin) {
			return true
		}
	}
	return false
}

func resolveManifestPath(dataDir string) string {
	p := filepath.Join(dataDir, NativeHostName+".json")
	if abs, err := filepath.Abs(filepath.Clean(p)); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func deleteMatchingRegistryKeys(manifestPath string) {
	for _, regPath := range nativeHostRegPaths() {
		k, err := registry.OpenKey(registry.CURRENT_USER, regPath, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		val, _, verr := k.GetStringValue("")
		_ = k.Close()
		if verr == nil && strings.EqualFold(val, manifestPath) {
			_ = registry.DeleteKey(registry.CURRENT_USER, regPath)
		}
	}
}

// RemoveStaleNativeHostManifest deletes com.velodown.host.json (and matching HKCU registry keys)
// when unbinding or when an existing manifest belongs to a different extension ID than keepExtensionID.
func RemoveStaleNativeHostManifest(dataDir, keepExtensionID string) {
	manifestPath := resolveManifestPath(dataDir)
	keepID := strings.ToLower(strings.TrimSpace(keepExtensionID))
	if keepID == "" {
		_ = os.Remove(manifestPath)
		deleteMatchingRegistryKeys(manifestPath)
		return
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			deleteMatchingRegistryKeys(manifestPath)
		}
		return
	}
	var m NativeHostManifest
	if err := json.Unmarshal(data, &m); err != nil || !ManifestAllowsExtension(m, keepID) {
		_ = os.Remove(manifestPath)
		deleteMatchingRegistryKeys(manifestPath)
	}
}

// IsNativeHostInstalled checks whether Chrome or Edge HKCU registry entries point to an existing
// manifest & host binary, and verifies allowed_origins is non-empty and matches expectedExtID when provided.
func IsNativeHostInstalled(dataDir string, expectedExtID ...string) bool {
	manifestPath := resolveManifestPath(dataDir)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return false
	}
	var m NativeHostManifest
	if err := json.Unmarshal(data, &m); err != nil || m.Path == "" || len(m.AllowedOrigins) == 0 {
		return false
	}
	if len(expectedExtID) > 0 && !ManifestAllowsExtension(m, expectedExtID[0]) {
		return false
	}
	if _, err := os.Stat(m.Path); err != nil {
		return false
	}
	for _, regPath := range nativeHostRegPaths() {
		k, err := registry.OpenKey(registry.CURRENT_USER, regPath, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		val, _, err := k.GetStringValue("")
		_ = k.Close()
		if err == nil && strings.EqualFold(val, manifestPath) {
			return true
		}
	}
	return false
}

// InstallNativeHost atomically writes the Chrome/Edge Native Messaging manifest (using absolute paths)
// and registers it in HKCU (no admin required).
func InstallNativeHost(dataDir, extensionID string) (string, error) {
	normID, err := NormalizeExtensionID(extensionID)
	if err != nil {
		return "", err
	}

	hostBin := FindNativeHostBinary()
	if hostBin == "" {
		return "", fmt.Errorf("未找到 velodown-native-host.exe，请先完成项目构建")
	}
	if absBin, err := filepath.Abs(filepath.Clean(hostBin)); err == nil {
		hostBin = absBin
	}

	origin := "chrome-extension://" + normID + "/"

	manifest := NativeHostManifest{
		Name:           NativeHostName,
		Description:    "VeloDown Browser Takeover Native Messaging Host",
		Path:           hostBin,
		Type:           "stdio",
		AllowedOrigins: []string{origin},
	}

	manifestPath := resolveManifestPath(dataDir)
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	// Atomic write via temp file + rename (with brief Windows sharing-violation retry) so
	// concurrent local API readers never observe a 0-byte truncated manifest.
	tmpPath := manifestPath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0o644); err != nil {
		return "", fmt.Errorf("write manifest: %w", err)
	}
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		if renameErr = os.Rename(tmpPath, manifestPath); renameErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if renameErr != nil {
		_ = os.Remove(tmpPath)
		if err := os.WriteFile(manifestPath, raw, 0o644); err != nil {
			return "", fmt.Errorf("write manifest: %w", err)
		}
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

func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	// Release the OS process handle asynchronously so child handles never leak (AUD-09).
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

func shellExecuteErrorDesc(code uintptr) string {
	switch code {
	case 0:
		return "out of memory or resources"
	case 2:
		return "file not found"
	case 3:
		return "path not found"
	case 5:
		return "access denied"
	case 11:
		return "invalid or corrupt executable"
	case 26:
		return "sharing violation"
	case 27:
		return "file association incomplete or invalid"
	case 31:
		return "no default application associated with this file type"
	case 32:
		return "required DLL not found"
	default:
		return fmt.Sprintf("Win32 ShellExecuteW error code %d", code)
	}
}

func systemRootDir() string {
	for _, env := range []string{"SystemRoot", "WINDIR"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			if st, err := os.Stat(v); err == nil && st.IsDir() {
				return v
			}
		}
	}
	return `C:\Windows`
}

func systemExplorerPath() string {
	return filepath.Join(systemRootDir(), "explorer.exe")
}

func safeSystemWorkDir() string {
	sys32 := filepath.Join(systemRootDir(), "System32")
	if st, err := os.Stat(sys32); err == nil && st.IsDir() {
		return sys32
	}
	return systemRootDir()
}

// OpenDirectory strictly verifies the target (or its nearest existing ancestor when not yet created)
// is a directory rather than an executable/file before opening it in Windows Explorer (R14-08).
func OpenDirectory(dirPath string) error {
	trimmed := strings.TrimSpace(dirPath)
	if trimmed == "" {
		return fmt.Errorf("directory path is empty")
	}
	absDir, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return fmt.Errorf("resolve directory: %w", err)
	}
	if st, err := os.Stat(absDir); err == nil {
		if !st.IsDir() {
			return fmt.Errorf("保存目录路径无效（指向文件而非文件夹）：%s", absDir)
		}
		return OpenPath(absDir)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("无法访问目录：%s", absDir)
	}

	// Walk upward to the nearest existing directory (e.g. queued task whose category subfolder is not created yet).
	cur := absDir
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
		if st, err := os.Stat(cur); err == nil {
			if !st.IsDir() {
				return fmt.Errorf("保存目录父路径无效（指向文件而非文件夹）：%s", cur)
			}
			return OpenPath(cur)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("无法访问目录：%s", cur)
		}
	}
	return fmt.Errorf("directory not found: %s", absDir)
}

// RevealInExplorer opens anchored %SystemRoot%\explorer.exe and selects the target file (or active
// .vdlpart/.part partial file, or opens the nearest existing folder if not created yet) (R14-08).
func RevealInExplorer(targetPath string) error {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return fmt.Errorf("empty target path")
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return fmt.Errorf("resolve path: %w", err)
	}
	if strings.ContainsAny(absPath, "\"\r\n") {
		return fmt.Errorf("invalid path characters: %q", absPath)
	}
	for _, cand := range []string{absPath, absPath + ".vdlpart", absPath + ".part"} {
		if _, err := os.Stat(cand); err == nil {
			if strings.HasSuffix(cand, `\`) {
				return OpenDirectory(cand)
			}
			explorerExe := systemExplorerPath()
			if strings.ContainsAny(explorerExe, "\"\r\n") {
				return fmt.Errorf("invalid explorer path: %q", explorerExe)
			}
			cmd := exec.Command(explorerExe)
			cmd.Dir = safeSystemWorkDir()
			cmd.SysProcAttr = &syscall.SysProcAttr{
				CmdLine: fmt.Sprintf(`"%s" /select,"%s"`, explorerExe, cand),
			}
			return startDetached(cmd)
		}
	}
	return OpenDirectory(filepath.Dir(absPath))
}

// OpenPath launches a file or folder with the default Windows shell association using STA COM +
// ShellExecuteW so filenames containing '#', '%', commas, spaces, Unicode, and Win10/11 UWP/MSIX
// handlers open reliably, using %SystemRoot%\System32 as lpDirectory for files to prevent CWD DLL planting.
func OpenPath(targetPath string) error {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" {
		return fmt.Errorf("empty target path")
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return fmt.Errorf("resolve path: %w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return fmt.Errorf("file not found: %s", absPath)
	}
	workDir := safeSystemWorkDir()
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		hr, _, _ := procCoInitializeEx.Call(0, uintptr(coinitApartmentThreaded|coinitDisableOle1DDE))
		if hr == 0 || hr == 1 { // S_OK or S_FALSE
			defer procCoUninitialize.Call()
		}

		verbPtr, err := syscall.UTF16PtrFromString("open")
		if err != nil {
			errCh <- err
			return
		}
		filePtr, err := syscall.UTF16PtrFromString(absPath)
		if err != nil {
			errCh <- err
			return
		}
		dirPtr, err := syscall.UTF16PtrFromString(workDir)
		if err != nil {
			errCh <- err
			return
		}
		r, _, _ := procShellExecuteW.Call(
			0,
			uintptr(unsafe.Pointer(verbPtr)),
			uintptr(unsafe.Pointer(filePtr)),
			0,
			uintptr(unsafe.Pointer(dirPtr)),
			1, // SW_SHOWNORMAL
		)
		runtime.KeepAlive(verbPtr)
		runtime.KeepAlive(filePtr)
		runtime.KeepAlive(dirPtr)
		if r <= 32 {
			errCh <- fmt.Errorf("无法打开文件：%s", shellExecuteErrorDesc(r))
			return
		}
		errCh <- nil
	}()
	return <-errCh
}
