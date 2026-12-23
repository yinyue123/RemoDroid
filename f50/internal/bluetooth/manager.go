package bluetooth

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const AutoConnectFile = "/etc/f50-bt/auto_connect"

var (
	MACRegex = regexp.MustCompile(`^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$`)
	ansiRe   = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
)

type AdapterInfo struct {
	Available    bool   `json:"available"`
	Name         string `json:"name"`
	Address      string `json:"address"`
	Powered      bool   `json:"powered"`
	Discovering  bool   `json:"discovering"`
	Discoverable bool   `json:"discoverable"`
	Pairable     bool   `json:"pairable"`
}

type DeviceInfo struct {
	MAC       string `json:"mac"`
	Name      string `json:"name"`
	Paired    bool   `json:"paired"`
	Trusted   bool   `json:"trusted"`
	Connected bool   `json:"connected"`
	RSSI      string `json:"rssi,omitempty"`
	Icon      string `json:"icon,omitempty"`
	HasAudio  bool   `json:"has_audio"`
}

// Manager wraps bluetoothctl for adapter state, BR/EDR discovery, auto-accept pairing, and auto-reconnect.
type Manager struct {
	mu           sync.Mutex
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	scanning     bool
	agentNotice  string
	noticeTime   time.Time
	autoConnMAC  string
	isAudioReady func() bool
	opMu         sync.Mutex
}

func (m *Manager) SetAudioReadyCheck(fn func() bool) {
	m.mu.Lock()
	m.isAudioReady = fn
	m.mu.Unlock()
}

func NewManager() *Manager {
	m := &Manager{}
	m.loadAutoConnect()
	go m.runSessionLoop()
	go m.autoReconnectLoop()
	return m
}

func (m *Manager) loadAutoConnect() {
	b, err := os.ReadFile(AutoConnectFile)
	if err == nil {
		mac := strings.ToUpper(strings.TrimSpace(string(b)))
		if MACRegex.MatchString(mac) {
			m.autoConnMAC = mac
		}
	}
}

func (m *Manager) SetAutoConnect(mac string) error {
	mac = strings.ToUpper(strings.TrimSpace(mac))
	if mac != "" && !MACRegex.MatchString(mac) {
		return fmt.Errorf("invalid MAC address")
	}
	if err := os.MkdirAll(filepath.Dir(AutoConnectFile), 0755); err != nil {
		return err
	}
	if mac == "" {
		_ = os.Remove(AutoConnectFile)
	} else {
		if err := os.WriteFile(AutoConnectFile, []byte(mac+"\n"), 0644); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.autoConnMAC = mac
	m.mu.Unlock()
	return nil
}

func (m *Manager) GetAutoConnect() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.autoConnMAC
}

func (m *Manager) SetNotice(msg string) {
	m.mu.Lock()
	m.agentNotice = msg
	m.noticeTime = time.Now()
	m.mu.Unlock()
}

func (m *Manager) GetNotice() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.agentNotice != "" && time.Since(m.noticeTime) > 90*time.Second {
		m.agentNotice = ""
	}
	return m.agentNotice
}

func (m *Manager) IsScanning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scanning
}

func (m *Manager) SendLine(line string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stdin == nil {
		return fmt.Errorf("bluetoothctl session not ready")
	}
	_, err := io.WriteString(m.stdin, line+"\n")
	return err
}

func (m *Manager) SetPower(on bool) error {
	if on {
		unblockBluetoothRfkill()
		if err := m.SendLine("power on"); err != nil {
			return err
		}
		_ = m.SendLine("pairable on")
		_ = m.SendLine("discoverable on")
		return nil
	}
	return m.SendLine("power off")
}

// unblockBluetoothRfkill clears any kernel rfkill soft-block on bluetooth adapters
// (e.g. Marlin3 hci0 created after btattach on boot starts soft-blocked).
func unblockBluetoothRfkill() {
	entries, err := filepath.Glob("/sys/class/rfkill/rfkill*")
	if err != nil {
		return
	}
	for _, dir := range entries {
		t, err := os.ReadFile(filepath.Join(dir, "type"))
		if err != nil || strings.TrimSpace(string(t)) != "bluetooth" {
			continue
		}
		softPath := filepath.Join(dir, "soft")
		if s, err := os.ReadFile(softPath); err == nil && strings.TrimSpace(string(s)) == "1" {
			if err := os.WriteFile(softPath, []byte("0\n"), 0644); err == nil {
				log.Printf("bluetooth: unblocked rfkill soft-block at %s", dir)
			}
		}
	}
}

func (m *Manager) SetScan(on bool) error {
	if on {
		_ = m.SendLine("discoverable on")
		_ = m.SendLine("pairable on")
		_ = m.SendLine("menu scan")
		_ = m.SendLine("transport bredr")
		_ = m.SendLine("back")
		if err := m.SendLine("scan on"); err != nil {
			return err
		}
	} else {
		if err := m.SendLine("scan off"); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.scanning = on
	m.mu.Unlock()
	return nil
}

func (m *Manager) PairAndConnect(mac string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	mac = strings.ToUpper(strings.TrimSpace(mac))
	if !MACRegex.MatchString(mac) {
		return fmt.Errorf("invalid MAC address")
	}
	m.SetNotice("Pairing with " + mac + "... Please confirm on the car screen if prompted.")
	_, _ = runCmd(5*time.Second, "bluetoothctl", "trust", mac)
	out, err := runCmd(35*time.Second, "bluetoothctl", "pair", mac)
	if err != nil && !strings.Contains(out, "AlreadyExists") {
		return fmt.Errorf("pair failed: %s", strings.TrimSpace(out))
	}
	_, _ = runCmd(5*time.Second, "bluetoothctl", "trust", mac)
	connOut, connErr := runCmd(20*time.Second, "bluetoothctl", "connect", mac)
	if connErr != nil {
		return fmt.Errorf("paired, but connect failed: %s", strings.TrimSpace(connOut))
	}
	m.SetNotice("Paired and connected to " + mac)
	return nil
}

func (m *Manager) Connect(mac string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	mac = strings.ToUpper(strings.TrimSpace(mac))
	if !MACRegex.MatchString(mac) {
		return fmt.Errorf("invalid MAC address")
	}
	_, _ = runCmd(5*time.Second, "bluetoothctl", "trust", mac)
	out, err := runCmd(20*time.Second, "bluetoothctl", "connect", mac)
	if err != nil {
		return fmt.Errorf("connect failed: %s", strings.TrimSpace(out))
	}
	m.SetNotice("Connected to " + mac)
	return nil
}

func (m *Manager) Disconnect(mac string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	mac = strings.ToUpper(strings.TrimSpace(mac))
	if !MACRegex.MatchString(mac) {
		return fmt.Errorf("invalid MAC address")
	}
	out, err := runCmd(10*time.Second, "bluetoothctl", "disconnect", mac)
	if err != nil {
		return fmt.Errorf("disconnect failed: %s", strings.TrimSpace(out))
	}
	m.SetNotice("Disconnected " + mac)
	return nil
}

func (m *Manager) Remove(mac string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	mac = strings.ToUpper(strings.TrimSpace(mac))
	if !MACRegex.MatchString(mac) {
		return fmt.Errorf("invalid MAC address")
	}
	if m.GetAutoConnect() == mac {
		_ = m.SetAutoConnect("")
	}
	out, err := runCmd(10*time.Second, "bluetoothctl", "remove", mac)
	if err != nil {
		return fmt.Errorf("remove failed: %s", strings.TrimSpace(out))
	}
	m.SetNotice("Removed " + mac)
	return nil
}

func (m *Manager) ClearUnpaired() int {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	removed := 0
	for _, d := range m.ListDevices() {
		if !d.Paired && !d.Connected {
			_, _ = runCmd(4*time.Second, "bluetoothctl", "remove", d.MAC)
			removed++
		}
	}
	m.SetNotice(fmt.Sprintf("Cleared %d unpaired devices.", removed))
	return removed
}

func (m *Manager) runSessionLoop() {
	for {
		m.runOneSession()
		time.Sleep(3 * time.Second)
	}
}

func (m *Manager) runOneSession() {
	cmd := exec.Command("bluetoothctl")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		log.Printf("bluetooth: stdin pipe error: %v", err)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("bluetooth: stdout pipe error: %v", err)
		return
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		log.Printf("bluetooth: start error: %v", err)
		return
	}

	m.mu.Lock()
	m.cmd = cmd
	m.stdin = stdin
	m.scanning = false
	m.mu.Unlock()

	time.Sleep(500 * time.Millisecond)
	unblockBluetoothRfkill()
	_ = m.SendLine("power on")
	_ = m.SendLine("pairable on")
	_ = m.SendLine("discoverable-timeout 0")
	_ = m.SendLine("discoverable on")
	_ = m.SendLine("agent DisplayYesNo")
	_ = m.SendLine("default-agent")

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(ansiRe.ReplaceAllString(scanner.Text(), ""))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "confirm passkey") ||
			strings.Contains(lower, "request confirmation") ||
			strings.Contains(lower, "authorize service") ||
			strings.Contains(lower, "(yes/no)") {
			log.Printf("bluetooth: auto-accepting prompt: %s", line)
			m.SetNotice("Auto-confirmed pairing: " + line)
			_ = m.SendLine("yes")
		} else if strings.Contains(lower, "discovery started") {
			m.mu.Lock()
			m.scanning = true
			m.mu.Unlock()
		} else if strings.Contains(lower, "discovery stopped") {
			m.mu.Lock()
			m.scanning = false
			m.mu.Unlock()
		} else if strings.Contains(lower, "pairing successful") {
			m.SetNotice("Pairing successful!")
		} else if strings.Contains(lower, "failed to pair") || strings.Contains(lower, "failed to connect") {
			m.SetNotice(line)
		}
	}

	_ = cmd.Wait()
	m.mu.Lock()
	m.stdin = nil
	m.cmd = nil
	m.scanning = false
	m.mu.Unlock()
}

func (m *Manager) autoReconnectLoop() {
	time.Sleep(3 * time.Second)
	for {
		unblockBluetoothRfkill()
		adapter := m.AdapterInfo()
		if adapter.Available && !adapter.Powered {
			_ = m.SetPower(true)
			time.Sleep(1 * time.Second)
		}
		mac := m.GetAutoConnect()
		if mac != "" {
			info := m.GetDeviceInfo(mac)
			m.mu.Lock()
			audioCheck := m.isAudioReady
			m.mu.Unlock()
			audioMissing := info.Connected && info.HasAudio && audioCheck != nil && !audioCheck()
			if info.Paired && (!info.Connected || audioMissing) {
				log.Printf("bluetooth: auto-reconnecting profiles to %s (acl=%v audioMissing=%v)", mac, info.Connected, audioMissing)
				_, _ = runCmd(15*time.Second, "bluetoothctl", "connect", mac)
			}
		}
		time.Sleep(15 * time.Second)
	}
}

func (m *Manager) AdapterInfo() AdapterInfo {
	out, err := runCmd(5*time.Second, "bluetoothctl", "show")
	if err != nil || strings.Contains(out, "No default controller available") {
		return AdapterInfo{Available: false}
	}
	info := AdapterInfo{Available: true}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Controller "):
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				info.Address = parts[1]
			}
		case strings.HasPrefix(line, "Name:"):
			info.Name = strings.TrimSpace(strings.TrimPrefix(line, "Name:"))
		case strings.HasPrefix(line, "Powered:"):
			info.Powered = strings.TrimSpace(strings.TrimPrefix(line, "Powered:")) == "yes"
		case strings.HasPrefix(line, "Discovering:"):
			info.Discovering = strings.TrimSpace(strings.TrimPrefix(line, "Discovering:")) == "yes"
		case strings.HasPrefix(line, "Discoverable:"):
			info.Discoverable = strings.TrimSpace(strings.TrimPrefix(line, "Discoverable:")) == "yes"
		case strings.HasPrefix(line, "Pairable:"):
			info.Pairable = strings.TrimSpace(strings.TrimPrefix(line, "Pairable:")) == "yes"
		}
	}
	return info
}

func (m *Manager) GetDeviceInfo(mac string) DeviceInfo {
	d := DeviceInfo{MAC: mac, Name: mac}
	out, err := runCmd(4*time.Second, "bluetoothctl", "info", mac)
	if err != nil {
		return d
	}
	inDevice := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Device ") {
			inDevice = true
			continue
		}
		if !inDevice {
			continue
		}
		switch {
		case strings.HasPrefix(line, "Name:"):
			d.Name = strings.TrimSpace(strings.TrimPrefix(line, "Name:"))
		case strings.HasPrefix(line, "Alias:") && d.Name == mac:
			d.Name = strings.TrimSpace(strings.TrimPrefix(line, "Alias:"))
		case strings.HasPrefix(line, "Paired:"):
			d.Paired = strings.TrimSpace(strings.TrimPrefix(line, "Paired:")) == "yes"
		case strings.HasPrefix(line, "Trusted:"):
			d.Trusted = strings.TrimSpace(strings.TrimPrefix(line, "Trusted:")) == "yes"
		case strings.HasPrefix(line, "Connected:"):
			d.Connected = strings.TrimSpace(strings.TrimPrefix(line, "Connected:")) == "yes"
		case strings.HasPrefix(line, "RSSI:"):
			d.RSSI = strings.TrimSpace(strings.TrimPrefix(line, "RSSI:"))
		case strings.HasPrefix(line, "Icon:"):
			d.Icon = strings.TrimSpace(strings.TrimPrefix(line, "Icon:"))
		case strings.Contains(line, "Audio Sink") || strings.Contains(line, "0000110b"):
			d.HasAudio = true
		}
	}
	return d
}

func (m *Manager) ListDevices() []DeviceInfo {
	out, err := runCmd(5*time.Second, "bluetoothctl", "devices")
	if err != nil {
		return []DeviceInfo{}
	}
	seen := map[string]bool{}
	var devices []DeviceInfo
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Device ") {
			continue
		}
		parts := strings.SplitN(line, " ", 3)
		if len(parts) < 2 || !MACRegex.MatchString(parts[1]) {
			continue
		}
		mac := strings.ToUpper(parts[1])
		if seen[mac] {
			continue
		}
		seen[mac] = true
		d := m.GetDeviceInfo(mac)
		if d.Name == mac && len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
			d.Name = strings.TrimSpace(parts[2])
		}
		devices = append(devices, d)
	}
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].Connected != devices[j].Connected {
			return devices[i].Connected
		}
		if devices[i].Paired != devices[j].Paired {
			return devices[i].Paired
		}
		if devices[i].HasAudio != devices[j].HasAudio {
			return devices[i].HasAudio
		}
		return strings.ToLower(devices[i].Name) < strings.ToLower(devices[j].Name)
	})
	return devices
}

func runCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return ansiRe.ReplaceAllString(out.String(), ""), err
}
