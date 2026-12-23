#!/usr/bin/env bash
set -euo pipefail

TARGET="${1:-root@192.168.77.1}"
ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
BUILD_OUT="/tmp/f50-bt-arm64"

SSH_OPTS=(-o ConnectTimeout=10)
TARGET_HOST="${TARGET#*@}"
if [[ "$TARGET_HOST" == 100.100.* || "$TARGET_HOST" == "f50" ]] && command -v tailscale >/dev/null 2>&1; then
	SSH_OPTS+=(-o "ProxyCommand=tailscale nc %h %p")
fi

echo "Building f50-bt for linux/arm64..."
(cd "$ROOT_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o "$BUILD_OUT" ./cmd/f50-bt)

echo "Deploying binary, LuCI files, and init scripts to $TARGET..."
ssh "${SSH_OPTS[@]}" "$TARGET" "/etc/init.d/f50-bt stop 2>/dev/null || true"
scp "${SSH_OPTS[@]}" -O "$BUILD_OUT" "$TARGET:/usr/bin/f50-bt"
tar -C "$ROOT_DIR/luci" -cf - . | ssh "${SSH_OPTS[@]}" "$TARGET" "tar -C / -xf -"
tar -C "$ROOT_DIR/scripts/init.d" -cf - . | ssh "${SSH_OPTS[@]}" "$TARGET" "tar -C /etc/init.d -xf -"

ssh "${SSH_OPTS[@]}" "$TARGET" '
chmod +x /usr/bin/f50-bt /usr/libexec/rpcd/f50bt /etc/init.d/f50-bt /etc/init.d/mu300-bluetooth
if [ -f /etc/bluetooth/main.conf ]; then
	if ! grep -q "^Class = 0x5a020c" /etc/bluetooth/main.conf; then
		sed -i "s/^Class = .*/Class = 0x5a020c/" /etc/bluetooth/main.conf
		if ! grep -q "^Class = 0x5a020c" /etc/bluetooth/main.conf; then
			sed -i "/^\[General\]/a Class = 0x5a020c" /etc/bluetooth/main.conf
		fi
		/etc/init.d/bluetoothd restart 2>/dev/null || true
		sleep 2
	fi
fi
if [ -f /usr/lib/firmware/bt_configure_pskey.ini ] && grep -q "g_sys_sco_transmit_mode = 0" /usr/lib/firmware/bt_configure_pskey.ini; then
	cp -n /usr/lib/firmware/bt_configure_pskey.ini /usr/lib/firmware/bt_configure_pskey.ini.bak
	sed -i "s/g_sys_sco_transmit_mode = 0/g_sys_sco_transmit_mode = 1/" /usr/lib/firmware/bt_configure_pskey.ini
	/etc/init.d/mu300-bluetooth restart 2>/dev/null || true
	sleep 5
fi
if [ -f /etc/init.d/bluetoothd ] && ! grep -q "procd_set_param respawn" /etc/init.d/bluetoothd; then
	sed -i "/procd_set_param command/a \\	procd_set_param respawn 3600 5 0" /etc/init.d/bluetoothd
	/etc/init.d/bluetoothd restart 2>/dev/null || true
	sleep 2
fi
rm -rf /tmp/luci-indexcache* /tmp/luci-modulecache/
/etc/init.d/f50-bt enable
/etc/init.d/f50-bt restart
/etc/init.d/rpcd restart
/etc/init.d/uhttpd restart
sleep 2
ubus call f50bt status
'
rm -f "$BUILD_OUT"
echo "Deploy complete."
