package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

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

func loadBridgeInfo() bridgeInfo {
	cfgDir, _ := os.UserConfigDir()
	p := filepath.Join(cfgDir, "VeloDown", "bridge.json")
	info := bridgeInfo{Port: 16888, Mode: "confirm"}
	if data, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(data, &info)
	}
	if info.Port == 0 {
		info.Port = 16888
	}
	if info.ExePath == "" {
		if self, err := os.Executable(); err == nil {
			info.ExePath = filepath.Join(filepath.Dir(self), "velodown.exe")
		}
	}
	return info
}

func pingDesktop(port int) bool {
	client := &http.Client{Timeout: 800 * time.Millisecond}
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
	_ = binary.Write(os.Stdout, binary.LittleEndian, uint32(len(data)))
	_, _ = os.Stdout.Write(data)
}

func main() {
	raw, err := readNativeMessage()
	if err != nil {
		return
	}
	var req incomingMsg
	_ = json.Unmarshal(raw, &req)

	info := loadBridgeInfo()

	switch req.Action {
	case "config":
		writeNativeMessage(outgoingMsg{
			OK:      true,
			Port:    info.Port,
			Token:   info.Token,
			Mode:    info.Mode,
			Running: pingDesktop(info.Port),
		})
		return

	case "wake", "ping", "":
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
		cmd := exec.Command(info.ExePath)
		cmd.Dir = filepath.Dir(info.ExePath)
		if err := cmd.Start(); err != nil {
			writeNativeMessage(outgoingMsg{OK: false, Error: "failed to launch VeloDown: " + err.Error()})
			return
		}
		_ = cmd.Process.Release()

		// Wait up to 8 seconds for local API bridge to come online
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(300 * time.Millisecond)
			info = loadBridgeInfo()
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
		}
		writeNativeMessage(outgoingMsg{OK: false, Error: "timed out waiting for VeloDown startup"})
	default:
		writeNativeMessage(outgoingMsg{OK: false, Error: "unknown action: " + req.Action})
	}
}
