package netmode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Give the manager an isolated OpenWrt command path. Only reads are simulated,
// so assertions cover the actual UCI arguments and reload order.
func fakeOpenWrt(t *testing.T) func() string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CMD_LOG", filepath.Join(dir, "commands"))
	t.Setenv("AP_CHANNEL", "149")
	t.Setenv("AP_CHANNELS", "149")
	t.Setenv("STA_DISABLED", "1")
	t.Setenv("FAIL_CMD", "")
	const script = `#!/bin/sh
cmd="${0##*/} $*"
case "$cmd" in
	"uci -q get wireless.ap0.mode") echo ap ;;
	"uci -q get wireless.ap0.disabled") echo 0 ;;
	"uci -q get wireless.sta0") echo wifi-iface ;;
	"uci -q get wireless.sta0.disabled") echo "$STA_DISABLED" ;;
	"uci -q get wireless.radio0.band") echo 5g ;;
	"uci -q get wireless.radio0.channel") echo "$AP_CHANNEL" ;;
	"uci -q get wireless.radio0.channels") echo "$AP_CHANNELS" ;;
	"uci -q get wireless.radio0.htmode") echo VHT80 ;;
	*) echo "$cmd" >> "$CMD_LOG" ;;
esac
[ "$cmd" != "$FAIL_CMD" ]
`
	for _, name := range []string{"uci", "wifi", "ifup", "ifdown", "ip"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return func() string {
		t.Helper()
		b, err := os.ReadFile(os.Getenv("CMD_LOG"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
}

const lockedAP = `uci set wireless.radio0.band=5g
uci set wireless.radio0.channel=149
uci set wireless.radio0.channels=149
uci set wireless.radio0.htmode=VHT80
uci commit wireless
wifi reload
`

func TestRecoverAP(t *testing.T) {
	for _, tc := range []struct {
		name, mode, channel, channels, want string
	}{
		{"already locked", ModeCellular, "149", "149", ""},
		{"legacy primary", ModeCellular, "36", "36 40 44 48 149 153 157 161 165", lockedAP},
		{"legacy channel list", ModeCellular, "149", "36 149", lockedAP},
		{"automatic", ModeCellular, "auto", "", lockedAP},
		{"phone connected during startup", ModeHotspot, "auto", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := fakeOpenWrt(t)
			t.Setenv("AP_CHANNEL", tc.channel)
			t.Setenv("AP_CHANNELS", tc.channels)
			m := Manager{mode: tc.mode}
			if err := m.recoverAP(); err != nil {
				t.Fatal(err)
			}
			if got := commands(); got != tc.want {
				t.Fatalf("unexpected radio changes: %q", got)
			}
		})
	}
}

func TestRestoreTeslaAP(t *testing.T) {
	for _, boot := range []bool{false, true} {
		commands := fakeOpenWrt(t)
		m := Manager{mode: ModeHotspot, activeBand: "2g"}
		var err error
		if boot {
			t.Setenv("STA_DISABLED", "0")
			m.mode = ModeCellular
			err = m.recoverAP()
		} else {
			err = m.SwitchToCellular("dial 1001")
		}
		if err != nil {
			t.Fatal(err)
		}
		want := "uci set wireless.sta0.disabled=1\nuci set wireless.ap0.disabled=0\n" + lockedAP
		if !strings.Contains(commands(), want) || m.Mode() != ModeCellular || m.Status().ActiveBand != "" {
			t.Fatalf("boot=%v: AP not restored: %s", boot, commands())
		}
	}
}

func TestAPLockFailure(t *testing.T) {
	commands := fakeOpenWrt(t)
	t.Setenv("FAIL_CMD", "uci set wireless.radio0.channel=149")
	m := Manager{mode: ModeHotspot}
	if err := m.SwitchToCellular("dial 1001"); err == nil || !strings.Contains(err.Error(), "radio0.channel") {
		t.Fatalf("expected channel error, got %v", err)
	}
	if strings.Contains(commands(), "commit") || strings.Contains(commands(), "wifi reload") {
		t.Fatalf("applied partial configuration: %s", commands())
	}
}

func TestPhoneHotspotClearsAPLock(t *testing.T) {
	commands := fakeOpenWrt(t)
	var m Manager
	if err := m.applySTAConfig(HotspotConfig{SSID: "phone"}, "2g"); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"wireless.radio0.band=2g", "wireless.radio0.channel=auto", "uci -q delete wireless.radio0.channels"} {
		if !strings.Contains(commands(), cmd) {
			t.Fatalf("missing %q in %s", cmd, commands())
		}
	}
}
