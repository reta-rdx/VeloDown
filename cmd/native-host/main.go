package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxNativeStdoutBytes = 1024 * 1024 // Chrome/Edge hard 1 MiB limit on Native Host stdout frames

type bridgeInfo struct {
	Port    int    `json:"port"`
	Token   string `json:"token"`
	ExePath string `json:"exePath"`
	Mode    string `json:"mode"`
}

type incomingMsg struct {
	Action string `json:"action"`
}

type outgoingMsg struct {
	OK      bool   `json:"ok"`
	Port    int    `json:"port,omitempty"`
	Token   string `json:"token,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Running bool   `json:"running,omitempty"`
	Error   string `json:"error,omitempty"`
}

func resolveBridgePath() string {
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		return filepath.Join(cfgDir, "VeloDown", "bridge.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".velodown", "bridge.json")
}

func loadBridgeInfoFromPath(p string) bridgeInfo {
	info := bridgeInfo{Port: 16888, Mode: "confirm"}
	for attempt := 0; attempt < 3; attempt++ {
		if data, err := os.ReadFile(p); err == nil && len(data) > 0 {
			var parsed bridgeInfo
			if json.Unmarshal(data, &parsed) == nil {
				if parsed.Port != 0 {
					info.Port = parsed.Port
				}
				if parsed.Token != "" {
					info.Token = parsed.Token
				}
				if parsed.ExePath != "" {
					info.ExePath = parsed.ExePath
				}
				if parsed.Mode != "" {
					info.Mode = parsed.Mode
				}
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if info.Port < 1024 || info.Port > 65535 {
		info.Port = 16888
	}
	if info.ExePath != "" {
		cleanExe := filepath.Clean(strings.TrimSpace(info.ExePath))
		if strings.HasPrefix(cleanExe, `\\`) ||
			strings.HasPrefix(cleanExe, "//") ||
			!filepath.IsAbs(cleanExe) ||
			!strings.EqualFold(filepath.Ext(cleanExe), ".exe") {
			info.ExePath = ""
		} else if st, err := os.Stat(cleanExe); err != nil || st.IsDir() {
			info.ExePath = ""
		} else {
			info.ExePath = cleanExe
		}
	}
	if info.ExePath == "" {
		if self, err := os.Executable(); err == nil {
			info.ExePath = filepath.Join(filepath.Dir(self), "velodown.exe")
		}
	}
	return info
}

func loadBridgeInfo() bridgeInfo {
	return loadBridgeInfoFromPath(resolveBridgePath())
}

func pingDesktop(port int) bool {
	client := &http.Client{
		Timeout: 800 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var payload struct {
		App     string `json:"app"`
		Running bool   `json:"running"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload); err != nil {
		return false
	}
	return payload.App == "VeloDown" && payload.Running
}

func readNativeMessage() ([]byte, error) {
	var length uint32
	if err := binary.Read(os.Stdin, binary.LittleEndian, &length); err != nil {
		return nil, err
	}
	if length == 0 || length > 10*1024*1024 {
		return nil, fmt.Errorf("invalid message length: %d", length)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(os.Stdin, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeNativeMessage(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	if len(data) > maxNativeStdoutBytes {
		data, err = json.Marshal(outgoingMsg{
			OK:    false,
			Error: "response exceeds native messaging 1 MiB frame limit",
		})
		if err != nil || len(data) > maxNativeStdoutBytes {
			return
		}
	}
	_ = binary.Write(os.Stdout, binary.LittleEndian, uint32(len(data)))
	_, _ = os.Stdout.Write(data)
}

func main() {
	raw, err := readNativeMessage()
	if err != nil {
		return
	}
	var req incomingMsg
	if err := json.Unmarshal(raw, &req); err != nil {
		writeNativeMessage(outgoingMsg{OK: false, Error: "invalid request json"})
		return
	}

	info := loadBridgeInfo()

	switch req.Action {
	case "config", "ping":
		writeNativeMessage(outgoingMsg{
			OK:      true,
			Port:    info.Port,
			Token:   info.Token,
			Mode:    info.Mode,
			Running: pingDesktop(info.Port),
		})
		return

	case "wake":
		if pingDesktop(info.Port) {
			writeNativeMessage(outgoingMsg{
				OK:      true,
				Port:    info.Port,
				Token:   info.Token,
				Mode:    info.Mode,
				Running: true,
			})
			return
		}

		// Launch VeloDown desktop executable detached
		if info.ExePath == "" {
			writeNativeMessage(outgoingMsg{OK: false, Error: "velodown.exe path unknown"})
			return
		}
		if _, err := os.Stat(info.ExePath); err != nil {
			writeNativeMessage(outgoingMsg{OK: false, Error: "velodown.exe not found: " + info.ExePath})
			return
		}
		if err := launchDesktopDetached(info.ExePath); err != nil {
			writeNativeMessage(outgoingMsg{OK: false, Error: "failed to launch VeloDown: " + err.Error()})
			return
		}

		// Wait up to 8 seconds for local API bridge to come online AND bridge.json to contain a token.
		deadline := time.Now().Add(8 * time.Second)
		pingReadyAt := time.Time{}
		for time.Now().Before(deadline) {
			time.Sleep(300 * time.Millisecond)
			info = loadBridgeInfo()
			if pingDesktop(info.Port) {
				if info.Token != "" {
					writeNativeMessage(outgoingMsg{
						OK:      true,
						Port:    info.Port,
						Token:   info.Token,
						Mode:    info.Mode,
						Running: true,
					})
					return
				}
				if pingReadyAt.IsZero() {
					pingReadyAt = time.Now()
				} else if time.Since(pingReadyAt) >= 1500*time.Millisecond {
					writeNativeMessage(outgoingMsg{
						OK:      true,
						Port:    info.Port,
						Token:   info.Token,
						Mode:    info.Mode,
						Running: true,
					})
					return
				}
			}
		}
		writeNativeMessage(outgoingMsg{OK: false, Error: "timed out waiting for VeloDown startup"})
	default:
		act := req.Action
		if runes := []rune(act); len(runes) > 64 {
			act = string(runes[:64]) + "..."
		}
		writeNativeMessage(outgoingMsg{OK: false, Error: "unknown action: " + act})
	}
}
