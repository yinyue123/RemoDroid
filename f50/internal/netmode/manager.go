package netmode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	HotspotConfigFile = "/etc/f50-bt/hotspot.json"
	APBackupFile      = "/etc/f50-bt/ap_backup.json"

	ModeCellular  = "cellular"
	ModeHotspot   = "hotspot"
	ModeSwitching = "switching"
)

type HotspotConfig struct {
	SSID     string `json:"ssid"`
	Password string `json:"password"`
	Band     string `json:"band"` // "auto", "5g", "2g"
}

type APBackup struct {
	Band     string `json:"band"`
	Channel  string `json:"channel"`
	HTMode   string `json:"htmode"`
	Channels string `json:"channels"`
}

type Status struct {
	Mode        string        `json:"mode"`
	Hotspot     HotspotConfig `json:"hotspot"`
	HotspotIP   string        `json:"hotspot_ip,omitempty"`
	HotspotGW   string        `json:"hotspot_gw,omitempty"`
	ActiveBand  string        `json:"active_band,omitempty"`
	LastMessage string        `json:"last_message,omitempty"`
}

type Manager struct {
	mu          sync.Mutex
	opMu        sync.Mutex
	mode        string
	cfg         HotspotConfig
	hotspotIP   string
	hotspotGW   string
	activeBand  string
	lastMessage string
	cancelOp    context.CancelFunc
	onNotify    func(msg string)
}

func NewManager(onNotify func(msg string)) *Manager {
	m := &Manager{
		mode: ModeCellular,
		cfg: HotspotConfig{
			Band: "auto",
		},
		onNotify: onNotify,
	}
	m.loadConfig()
	go m.bootRecoveryCheck()
	return m
}

func (m *Manager) notify(msg string) {
	m.mu.Lock()
	m.lastMessage = msg
	m.mu.Unlock()
	log.Printf("netmode: %s", msg)
	if m.onNotify != nil {
		m.onNotify(msg)
	}
}

func (m *Manager) loadConfig() {
	b, err := os.ReadFile(HotspotConfigFile)
	if err != nil {
		return
	}
	var cfg HotspotConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return
	}
	if cfg.Band != "5g" && cfg.Band != "2g" {
		cfg.Band = "auto"
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
}

func (m *Manager) SaveConfig(cfg HotspotConfig) error {
	cfg.SSID = strings.TrimSpace(cfg.SSID)
	if cfg.Band != "5g" && cfg.Band != "2g" {
		cfg.Band = "auto"
	}
	if err := os.MkdirAll(filepath.Dir(HotspotConfigFile), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(HotspotConfigFile, b, 0600); err != nil {
		return err
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
	m.notify("Saved phone hotspot config: " + cfg.SSID)
	return nil
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Status{
		Mode:        m.mode,
		Hotspot:     m.cfg,
		HotspotIP:   m.hotspotIP,
		HotspotGW:   m.hotspotGW,
		ActiveBand:  m.activeBand,
		LastMessage: m.lastMessage,
	}
}

func (m *Manager) Mode() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mode
}

// bootRecoveryCheck guarantees F50 always boots back into AP + Cellular mode
// so it can never be stranded in STA mode after an unexpected power loss.
func (m *Manager) bootRecoveryCheck() {
	time.Sleep(3 * time.Second)
	apDisabled, _ := runCmd(4*time.Second, "uci", "-q", "get", "wireless.ap0.disabled")
	staDisabled, _ := runCmd(4*time.Second, "uci", "-q", "get", "wireless.sta0.disabled")
	if strings.TrimSpace(apDisabled) == "1" || strings.TrimSpace(staDisabled) == "0" {
		log.Printf("netmode: boot recovery detected STA state; restoring AP + Cellular")
		_ = m.SwitchToCellular("boot recovery")
	}
}

// SwitchToHotspot switches wlan0 from AP to STA to connect to the configured phone hotspot.
// If it cannot obtain an IP before timeout, it automatically falls back to AP + Cellular.
func (m *Manager) SwitchToHotspot(reason string) error {
	return m.SwitchToHotspotWithRetries(reason, 1, 0)
}

// SwitchToHotspotWithRetries attempts to connect to the configured phone hotspot up to maxAttempts times,
// waiting retryDelay between failed attempts. Only after all attempts fail does it fall back to F50 Wi-Fi AP + Cellular.
func (m *Manager) SwitchToHotspotWithRetries(reason string, maxAttempts int, retryDelay time.Duration) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	m.cancelPending()

	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	cfg := m.cfg
	m.mu.Unlock()

	if cfg.SSID == "" {
		err := fmt.Errorf("phone hotspot SSID not configured")
		m.notify("Switch failed: " + err.Error())
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.cancelOp = cancel
	m.mode = ModeSwitching
	m.hotspotIP = ""
	m.hotspotGW = ""
	m.activeBand = ""
	m.mu.Unlock()
	defer func() {
		cancel()
		m.mu.Lock()
		m.cancelOp = nil
		m.mu.Unlock()
	}()

	m.notify(fmt.Sprintf("Switching to phone hotspot %q (%s)...", cfg.SSID, reason))

	m.ensureAPBackup()
	m.ensureWWANConfig()

	var bands []string
	var waitPerBand time.Duration
	switch cfg.Band {
	case "5g":
		bands = []string{"5g"}
		waitPerBand = 30 * time.Second
	case "2g":
		bands = []string{"2g"}
		waitPerBand = 30 * time.Second
	default:
		// iPhone 14 Plus defaults to 5GHz, or 2.4GHz if "Maximize Compatibility" is enabled.
		bands = []string{"5g", "2g"}
		waitPerBand = 20 * time.Second
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 1 && retryDelay > 0 {
			m.notify(fmt.Sprintf("Retrying phone hotspot %q (%d/%d) in %ds...", cfg.SSID, attempt, maxAttempts, int(retryDelay.Seconds())))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDelay):
			}
		}
		for _, band := range bands {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			m.notify(fmt.Sprintf("Connecting to %q on %s (%d/%d)...", cfg.SSID, strings.ToUpper(band), attempt, maxAttempts))
			if err := m.applySTAConfig(cfg, band); err != nil {
				log.Printf("netmode: apply STA (%s) error: %v", band, err)
				continue
			}
			ip, gw, ok := m.waitForWWAN(ctx, waitPerBand)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if ok {
				m.applyHotspotRoute(gw)
				m.mu.Lock()
				m.mode = ModeHotspot
				m.hotspotIP = ip
				m.hotspotGW = gw
				m.activeBand = band
				m.mu.Unlock()
				m.notify(fmt.Sprintf("Connected to phone hotspot %q (%s, IP %s)", cfg.SSID, strings.ToUpper(band), ip))
				return nil
			}
		}
	}

	// Failed to connect after all attempts -> restore AP + Cellular so user is never locked out.
	m.notify(fmt.Sprintf("Could not connect to %q after %d attempts; restoring F50 Wi-Fi AP & Cellular...", cfg.SSID, maxAttempts))
	_ = m.switchToCellularLocked("hotspot timeout fallback")
	return fmt.Errorf("failed to connect to hotspot %q after %d attempts", cfg.SSID, maxAttempts)
}

// SwitchToCellular stops STA mode, restores wlan0 AP (CMCC-ZTE), and routes via cellular (sipa_eth8).
func (m *Manager) SwitchToCellular(reason string) error {
	m.cancelPending()

	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.switchToCellularLocked(reason)
}

// HasInternet checks whether F50 currently has working outbound internet (preferring checkURL if provided).
func (m *Manager) HasInternet(checkURL string) bool {
	if checkURL != "" {
		hc := &http.Client{Timeout: 4 * time.Second}
		resp, err := hc.Get(checkURL)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode < 500 {
				return true
			}
		}
	}
	for _, addr := range []string{"223.5.5.5:53", "1.1.1.1:53"} {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

// ReconnectIfOffline checks internet reachability; if offline, it attempts to connect
// to the configured phone hotspot. Returns switched=true if hotspot connection succeeded.
func (m *Manager) ReconnectIfOffline(checkURL, reason string) (bool, error) {
	if m.HasInternet(checkURL) {
		m.notify("Internet is online (" + m.Mode() + "); reconnecting HQNode")
		return false, nil
	}
	m.notify("No internet detected (" + reason + "); attempting phone hotspot...")
	if err := m.SwitchToHotspot(reason); err != nil {
		return false, err
	}
	return true, nil
}

func (m *Manager) cancelPending() {
	m.mu.Lock()
	cancel := m.cancelOp
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) switchToCellularLocked(reason string) error {
	m.notify(fmt.Sprintf("Switching to Cellular & AP (%s)...", reason))

	_, _ = runCmd(5*time.Second, "ifdown", "wwan")
	_, _ = runCmd(4*time.Second, "uci", "-q", "set", "wireless.sta0.disabled=1")
	_, _ = runCmd(4*time.Second, "uci", "set", "wireless.ap0.disabled=0")

	backup := m.loadAPBackup()
	_, _ = runCmd(4*time.Second, "uci", "set", "wireless.radio0.band="+backup.Band)
	_, _ = runCmd(4*time.Second, "uci", "set", "wireless.radio0.channel="+backup.Channel)
	if backup.HTMode != "" {
		_, _ = runCmd(4*time.Second, "uci", "set", "wireless.radio0.htmode="+backup.HTMode)
	}
	if backup.Channels != "" {
		_, _ = runCmd(4*time.Second, "uci", "set", "wireless.radio0.channels="+backup.Channels)
	}
	_, _ = runCmd(4*time.Second, "uci", "commit", "wireless")
	_, _ = runCmd(12*time.Second, "wifi", "reload")

	m.restoreCellularRoute()

	m.mu.Lock()
	m.mode = ModeCellular
	m.hotspotIP = ""
	m.hotspotGW = ""
	m.activeBand = ""
	m.mu.Unlock()

	m.notify("Switched to Cellular network (AP active)")
	return nil
}

func (m *Manager) ensureAPBackup() {
	if _, err := os.Stat(APBackupFile); err == nil {
		return
	}
	band, _ := runCmd(3*time.Second, "uci", "-q", "get", "wireless.radio0.band")
	ch, _ := runCmd(3*time.Second, "uci", "-q", "get", "wireless.radio0.channel")
	ht, _ := runCmd(3*time.Second, "uci", "-q", "get", "wireless.radio0.htmode")
	chs, _ := runCmd(3*time.Second, "uci", "-q", "get", "wireless.radio0.channels")

	bkp := APBackup{
		Band:     defaultStr(strings.TrimSpace(band), "5g"),
		Channel:  defaultStr(strings.TrimSpace(ch), "36"),
		HTMode:   defaultStr(strings.TrimSpace(ht), "VHT80"),
		Channels: defaultStr(strings.TrimSpace(chs), "36 40 44 48 149 153 157 161 165"),
	}
	_ = os.MkdirAll(filepath.Dir(APBackupFile), 0755)
	if data, err := json.MarshalIndent(bkp, "", "  "); err == nil {
		_ = os.WriteFile(APBackupFile, data, 0644)
	}
}

func (m *Manager) loadAPBackup() APBackup {
	def := APBackup{
		Band:     "5g",
		Channel:  "36",
		HTMode:   "VHT80",
		Channels: "36 40 44 48 149 153 157 161 165",
	}
	b, err := os.ReadFile(APBackupFile)
	if err != nil {
		return def
	}
	var bkp APBackup
	if err := json.Unmarshal(b, &bkp); err != nil {
		return def
	}
	bkp.Band = defaultStr(bkp.Band, def.Band)
	bkp.Channel = defaultStr(bkp.Channel, def.Channel)
	bkp.HTMode = defaultStr(bkp.HTMode, def.HTMode)
	bkp.Channels = defaultStr(bkp.Channels, def.Channels)
	return bkp
}

func (m *Manager) ensureWWANConfig() {
	_, _ = runCmd(4*time.Second, "uci", "set", "network.wwan=interface")
	_, _ = runCmd(4*time.Second, "uci", "set", "network.wwan.proto=dhcp")
	_, _ = runCmd(4*time.Second, "uci", "set", "network.wwan.metric=5")
	_, _ = runCmd(4*time.Second, "uci", "commit", "network")

	// Ensure wwan is in firewall wan zone for NAT masquerading.
	out, _ := runCmd(4*time.Second, "uci", "-q", "get", "firewall.@zone[1].network")
	if !strings.Contains(" "+strings.TrimSpace(out)+" ", " wwan ") {
		_, _ = runCmd(4*time.Second, "uci", "add_list", "firewall.@zone[1].network=wwan")
		_, _ = runCmd(4*time.Second, "uci", "commit", "firewall")
		_, _ = runCmd(8*time.Second, "/etc/init.d/firewall", "reload")
	}
}

func (m *Manager) applySTAConfig(cfg HotspotConfig, band string) error {
	enc := "psk2"
	if cfg.Password == "" {
		enc = "none"
	}
	htmode := "VHT80"
	if band == "2g" {
		htmode = "HT20"
	}

	cmds := [][]string{
		{"uci", "set", "wireless.ap0.disabled=1"},
		{"uci", "set", "wireless.radio0.band=" + band},
		{"uci", "set", "wireless.radio0.channel=auto"},
		{"uci", "set", "wireless.radio0.htmode=" + htmode},
		{"uci", "-q", "delete", "wireless.radio0.channels"},
		{"uci", "set", "wireless.sta0=wifi-iface"},
		{"uci", "set", "wireless.sta0.device=radio0"},
		{"uci", "set", "wireless.sta0.network=wwan"},
		{"uci", "set", "wireless.sta0.mode=sta"},
		{"uci", "set", "wireless.sta0.ifname=wlan0"},
		{"uci", "set", "wireless.sta0.ssid=" + cfg.SSID},
		{"uci", "set", "wireless.sta0.encryption=" + enc},
		{"uci", "set", "wireless.sta0.disabled=0"},
	}
	if cfg.Password != "" {
		cmds = append(cmds, []string{"uci", "set", "wireless.sta0.key=" + cfg.Password})
	} else {
		cmds = append(cmds, []string{"uci", "-q", "delete", "wireless.sta0.key"})
	}
	cmds = append(cmds, []string{"uci", "commit", "wireless"})

	for _, c := range cmds {
		_, _ = runCmd(4*time.Second, c[0], c[1:]...)
	}

	_, _ = runCmd(10*time.Second, "wifi", "reload")
	_, _ = runCmd(6*time.Second, "ifup", "wwan")
	return nil
}

type wwanStatusJSON struct {
	Up          bool `json:"up"`
	IPv4Address []struct {
		Address string `json:"address"`
	} `json:"ipv4-address"`
	Route []struct {
		Target  string `json:"target"`
		Mask    int    `json:"mask"`
		Nexthop string `json:"nexthop"`
	} `json:"route"`
}

func (m *Manager) waitForWWAN(ctx context.Context, timeout time.Duration) (ip, gw string, ok bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", "", false
		}
		out, err := runCmd(3*time.Second, "ubus", "call", "network.interface.wwan", "status")
		if err == nil {
			var st wwanStatusJSON
			if json.Unmarshal([]byte(out), &st) == nil && st.Up && len(st.IPv4Address) > 0 {
				ip = st.IPv4Address[0].Address
				for _, r := range st.Route {
					if r.Target == "0.0.0.0" && r.Mask == 0 && r.Nexthop != "" {
						gw = r.Nexthop
						break
					}
				}
				if ip != "" && gw != "" {
					return ip, gw, true
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", "", false
		case <-time.After(1500 * time.Millisecond):
		}
	}
	return "", "", false
}

func (m *Manager) applyHotspotRoute(gw string) {
	// sipa_eth8 cellular default route has metric 0; move it aside so traffic uses wlan0 hotspot.
	_, _ = runCmd(3*time.Second, "ip", "route", "del", "default", "dev", "sipa_eth8")
	_, _ = runCmd(3*time.Second, "ip", "route", "replace", "default", "via", gw, "dev", "wlan0", "metric", "5")
	// Keep sipa_eth8 as lower-priority backup if interface is still UP.
	if out, err := runCmd(2*time.Second, "ip", "link", "show", "sipa_eth8"); err == nil && strings.Contains(out, "UP") {
		_, _ = runCmd(3*time.Second, "ip", "route", "add", "default", "dev", "sipa_eth8", "metric", "50")
	}
}

func (m *Manager) restoreCellularRoute() {
	_, _ = runCmd(3*time.Second, "ip", "route", "del", "default", "dev", "wlan0")
	_, _ = runCmd(3*time.Second, "ip", "route", "del", "default", "dev", "sipa_eth8", "metric", "50")
	if out, err := runCmd(2*time.Second, "ip", "link", "show", "sipa_eth8"); err == nil && strings.Contains(out, "UP") {
		_, _ = runCmd(3*time.Second, "ip", "route", "replace", "default", "dev", "sipa_eth8")
	} else {
		_, _ = runCmd(8*time.Second, "ifup", "wan")
	}
}

func defaultStr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func runCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}
