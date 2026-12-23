'use strict';
'require view';
'require rpc';
'require poll';
'require dom';

var callBluetoothStatus = rpc.declare({
	object: 'f50bt',
	method: 'status'
});

var callWifiInfo = rpc.declare({
	object: 'iwinfo',
	method: 'info',
	params: [ 'device' ]
});

function callStatus() {
	return Promise.all([ callBluetoothStatus(), callWifiInfo('wlan0').catch(function() { return null; }) ])
		.then(function(results) {
			var st = results[0] || {};
			st.apInfo = results[1];
			return st;
		});
}

var callPower = rpc.declare({
	object: 'f50bt',
	method: 'power',
	params: [ 'on' ]
});

var callScan = rpc.declare({
	object: 'f50bt',
	method: 'scan',
	params: [ 'on' ]
});

var callPair = rpc.declare({
	object: 'f50bt',
	method: 'pair',
	params: [ 'mac' ]
});

var callConnect = rpc.declare({
	object: 'f50bt',
	method: 'connect',
	params: [ 'mac' ]
});

var callDisconnect = rpc.declare({
	object: 'f50bt',
	method: 'disconnect',
	params: [ 'mac' ]
});

var callRemove = rpc.declare({
	object: 'f50bt',
	method: 'remove',
	params: [ 'mac' ]
});

var callClear = rpc.declare({
	object: 'f50bt',
	method: 'clear'
});

var callAutoConnect = rpc.declare({
	object: 'f50bt',
	method: 'autoconnect',
	params: [ 'mac' ]
});

var callVolume = rpc.declare({
	object: 'f50bt',
	method: 'volume',
	params: [ 'volume' ]
});

var callTestAudio = rpc.declare({
	object: 'f50bt',
	method: 'test_audio'
});

var callSetHotspot = rpc.declare({
	object: 'f50bt',
	method: 'set_hotspot',
	params: [ 'ssid', 'password', 'band' ]
});

var callSetNetworkMode = rpc.declare({
	object: 'f50bt',
	method: 'set_network_mode',
	params: [ 'mode' ]
});

var callSetHQNode = rpc.declare({
	object: 'f50bt',
	method: 'set_hqnode',
	params: [ 'enabled', 'server_url', 'token' ]
});

return view.extend({
	busy: false,
	lastState: null,
	showUnnamed: false,
	hotspotLoaded: false,
	hqnodeLoaded: false,

	isUnnamed: function(d) {
		if (!d.name) return true;
		var normName = d.name.toUpperCase().replace(/-/g, ':');
		return normName === (d.mac || '').toUpperCase();
	},

	load: function() {
		return callStatus().catch(function() { return {}; });
	},

	showBanner: function(msg, isError) {
		var el = document.getElementById('f50bt-notice');
		if (!el) return;
		if (!msg) {
			el.style.display = 'none';
			el.textContent = '';
			return;
		}
		el.style.display = 'block';
		el.className = 'alert-message ' + (isError ? 'danger' : 'info');
		el.textContent = msg;
	},

	runAction: function(promiseFn, pendingMsg) {
		var self = this;
		self.busy = true;
		if (pendingMsg) self.showBanner(pendingMsg, false);

		return promiseFn().then(function(res) {
			if (res && res.error) {
				self.showBanner(res.error, true);
			} else {
				self.showBanner('Done.', false);
			}
			return callStatus();
		}).then(function(st) {
			self.busy = false;
			if (st) self.updateView(st);
		}).catch(function(err) {
			self.busy = false;
			self.showBanner('Error: ' + (err.message || err), true);
		});
	},

	updateView: function(st) {
		if (!st || !st.adapter) return;
		this.lastState = st;

		var a = st.adapter;
		var statusEl = document.getElementById('f50bt-adapter-status');
		var addrEl = document.getElementById('f50bt-adapter-addr');
		var nameEl = document.getElementById('f50bt-adapter-name');
		var scanBtn = document.getElementById('f50bt-scan-btn');
		var powerBtn = document.getElementById('f50bt-power-btn');

		if (statusEl) {
			if (!a.available) {
				statusEl.textContent = 'Unavailable';
				statusEl.style.color = '#d9534f';
			} else if (!a.powered) {
				statusEl.textContent = 'Powered Off';
				statusEl.style.color = '#d9534f';
			} else if (st.scanning) {
				statusEl.textContent = 'Scanning...';
				statusEl.style.color = '#f0ad4e';
			} else {
				statusEl.textContent = a.discoverable ? 'Ready (Discoverable)' : 'Ready';
				statusEl.style.color = '#5cb85c';
			}
		}
		if (addrEl) addrEl.textContent = a.address || '-';
		if (nameEl) nameEl.textContent = a.name || '-';
		if (scanBtn) {
			scanBtn.textContent = st.scanning ? 'Stop Scan' : 'Start Scan';
			scanBtn.disabled = !a.available || !a.powered;
		}
		if (powerBtn) {
			powerBtn.textContent = a.powered ? 'Power Off' : 'Power On';
			powerBtn.disabled = !a.available;
		}

		if (st.agent_notice && !this.busy) {
			this.showBanner(st.agent_notice, false);
		}

		// A2DP Audio section
		var audio = st.audio || {};
		var sinkEl = document.getElementById('f50bt-audio-sink');
		var testBtn = document.getElementById('f50bt-test-btn');
		var volInput = document.getElementById('f50bt-vol-input');
		var volLabel = document.getElementById('f50bt-vol-label');

		if (sinkEl) {
			if (audio.bluez_sink) {
				sinkEl.textContent = 'Connected: ' + audio.bluez_sink;
				sinkEl.style.color = '#5cb85c';
			} else if (audio.registered) {
				sinkEl.textContent = 'A2DP Source Ready (waiting for device)';
				sinkEl.style.color = '';
			} else {
				sinkEl.textContent = 'A2DP Endpoint Not Registered';
				sinkEl.style.color = '#d9534f';
			}
		}
		if (testBtn) testBtn.disabled = !audio.bluez_sink;
		if (volInput && document.activeElement !== volInput && typeof audio.volume === 'number') {
			volInput.value = audio.volume;
			if (volLabel) volLabel.textContent = audio.volume + '%';
		}

		// Phone (HFP / PBAP) section
		var phone = st.phone || {};
		var phoneEl = document.getElementById('f50bt-phone-status');
		if (phoneEl) {
			if (phone.connected) {
				var ptxt = 'Connected (' + (phone.device_mac || 'car') + ')';
				if (phone.pbap_synced) ptxt += ' · Contacts Synced';
				if (phone.last_dialed) ptxt += ' · Last dial: ' + phone.last_dialed;
				phoneEl.textContent = ptxt;
				phoneEl.style.color = '#5cb85c';
			} else if (phone.registered) {
				phoneEl.textContent = 'Ready (HFP + PBAP Phonebook: 1001 Cellular Network / 1002 Phone Hotspot)';
				phoneEl.style.color = '';
			} else {
				phoneEl.textContent = 'Registering...';
				phoneEl.style.color = '#f0ad4e';
			}
		}

		// Network Switch (Phone Hotspot) section
		var net = st.network || {};
		var netModeEl = document.getElementById('f50bt-net-mode');
		var apEl = document.getElementById('f50bt-ap-channel');
		var ssidInput = document.getElementById('f50bt-hotspot-ssid');
		var passInput = document.getElementById('f50bt-hotspot-pass');
		var bandSelect = document.getElementById('f50bt-hotspot-band');

		if (netModeEl) {
			if (net.mode === 'hotspot') {
				netModeEl.textContent = 'Phone Hotspot (' + ((net.hotspot && net.hotspot.ssid) || '') +
					(net.hotspot_ip ? ', IP ' + net.hotspot_ip : '') +
					(net.active_band ? ', ' + net.active_band.toUpperCase() : '') + ')';
				netModeEl.style.color = '#5cb85c';
			} else if (net.mode === 'switching') {
				netModeEl.textContent = 'Switching... ' + (net.last_message || '');
				netModeEl.style.color = '#f0ad4e';
			} else {
				netModeEl.textContent = 'Cellular (1001)';
				netModeEl.style.color = '';
			}
		}
		if (apEl) {
			var wifi = st.apInfo || {};
			apEl.style.color = '';
			if (net.mode === 'hotspot') {
				apEl.textContent = 'Paused until you switch back to Cellular (1001)';
			} else if (net.mode === 'switching') {
				apEl.textContent = 'Switching…';
			} else if (wifi.mode !== 'Master' || !wifi.channel) {
				apEl.textContent = 'Target 5 GHz · Channel 149 · Waiting for AP';
			} else if (wifi.channel === 149 && wifi.frequency === 5745) {
				apEl.textContent = '5 GHz · Channel 149' + (wifi.htmode === 'VHT80' ? ' · 80 MHz' : '') + ' · Locked';
			} else {
				apEl.textContent = 'On channel ' + wifi.channel + ' · Switch to Cellular (1001) to restore channel 149';
				apEl.style.color = '#d9534f';
			}
		}
		if (!this.hotspotLoaded && net.hotspot) {
			if (ssidInput) ssidInput.value = net.hotspot.ssid || '';
			if (passInput) passInput.value = net.hotspot.password || '';
			if (bandSelect) bandSelect.value = net.hotspot.band || 'auto';
			this.hotspotLoaded = true;
		}

		// HQNode YouTube Music section
		var hq = st.hqnode || {};
		var hqStatusEl = document.getElementById('f50bt-hq-status');
		var hqEnInput = document.getElementById('f50bt-hq-enabled');
		var hqUrlInput = document.getElementById('f50bt-hq-url');
		var hqTokInput = document.getElementById('f50bt-hq-token');
		if (hqStatusEl) {
			if (!hq.enabled) {
				hqStatusEl.textContent = 'Disabled';
				hqStatusEl.style.color = '';
			} else if (hq.connected) {
				var txt = 'Connected (' + (hq.server_url || '') + ')';
				if (hq.title) txt += ' · ' + (hq.play_status || 'idle') + ': ' + hq.title;
				hqStatusEl.textContent = txt;
				hqStatusEl.style.color = '#5cb85c';
			} else {
				hqStatusEl.textContent = 'Disconnected' + (hq.last_error ? ' (' + hq.last_error + ')' : ' (reconnecting...)');
				hqStatusEl.style.color = '#f0ad4e';
			}
		}
		if (!this.hqnodeLoaded && st.hqnode) {
			if (hqEnInput) hqEnInput.checked = !!hq.enabled;
			if (hqUrlInput) hqUrlInput.value = hq.server_url || '';
			if (hqTokInput) hqTokInput.placeholder = hq.has_token ? 'Saved (leave blank to keep)' : 'HQNode access token';
			this.hqnodeLoaded = true;
		}

		// Devices table
		var tbody = document.getElementById('f50bt-devices-body');
		if (!tbody) return;

		var allDevices = st.devices || [];
		var devices = [];
		var hiddenCount = 0;
		for (var k = 0; k < allDevices.length; k++) {
			var dev = allDevices[k];
			if (!this.showUnnamed && !dev.paired && !dev.connected && this.isUnnamed(dev)) {
				hiddenCount++;
				continue;
			}
			devices.push(dev);
		}

		var hintEl = document.getElementById('f50bt-hidden-count');
		if (hintEl) {
			hintEl.textContent = hiddenCount > 0 ? ('(' + hiddenCount + ' unnamed hidden)') : '';
		}

		var rows = [];
		if (devices.length === 0) {
			rows.push(E('tr', { 'class': 'tr placeholder' }, [
				E('td', { 'class': 'td', 'colspan': '4' },
					st.scanning ? 'Scanning for Classic Bluetooth (BR/EDR) devices...' : 'No named devices found. Tap "Start Scan" or search for "F50-Audio" on your Tesla screen.')
			]));
		} else {
			for (var i = 0; i < devices.length; i++) {
				(function(d, self) {
					var isAuto = st.auto_connect_mac === d.mac;
					var statusParts = [];
					if (d.connected) statusParts.push('Connected');
					else if (d.paired) statusParts.push('Paired');
					else statusParts.push('Discovered');
					if (d.has_audio) statusParts.push('A2DP');
					if (isAuto) statusParts.push('Auto-Connect');
					if (d.rssi) statusParts.push('RSSI ' + d.rssi);

					var btns = [];
					if (!d.paired) {
						btns.push(E('button', {
							'class': 'btn cbi-button cbi-button-action',
							'click': function() {
								self.runAction(function() { return callPair(d.mac); },
									'Pairing with ' + d.name + '... Confirm on your car screen if prompted.');
							}
						}, 'Pair & Connect'));
					} else if (!d.connected) {
						btns.push(E('button', {
							'class': 'btn cbi-button cbi-button-apply',
							'click': function() {
								self.runAction(function() { return callConnect(d.mac); },
									'Connecting to ' + d.name + '...');
							}
						}, 'Connect'));
						btns.push(' ');
						btns.push(E('button', {
							'class': 'btn cbi-button',
							'click': function() {
								self.runAction(function() { return callAutoConnect(isAuto ? '' : d.mac); },
									isAuto ? 'Clearing Auto-Connect...' : 'Setting Auto-Connect...');
							}
						}, isAuto ? 'Unset Auto' : 'Auto-Connect'));
						btns.push(' ');
						btns.push(E('button', {
							'class': 'btn cbi-button cbi-button-remove',
							'click': function() {
								self.runAction(function() { return callRemove(d.mac); },
									'Removing ' + d.name + '...');
							}
						}, 'Remove'));
					} else {
						btns.push(E('button', {
							'class': 'btn cbi-button cbi-button-neutral',
							'click': function() {
								self.runAction(function() { return callDisconnect(d.mac); },
									'Disconnecting ' + d.name + '...');
							}
						}, 'Disconnect'));
						btns.push(' ');
						btns.push(E('button', {
							'class': 'btn cbi-button',
							'click': function() {
								self.runAction(function() { return callAutoConnect(isAuto ? '' : d.mac); },
									isAuto ? 'Clearing Auto-Connect...' : 'Setting Auto-Connect...');
							}
						}, isAuto ? 'Unset Auto' : 'Auto-Connect'));
						btns.push(' ');
						btns.push(E('button', {
							'class': 'btn cbi-button cbi-button-remove',
							'click': function() {
								self.runAction(function() { return callRemove(d.mac); },
									'Removing ' + d.name + '...');
							}
						}, 'Remove'));
					}

					rows.push(E('tr', { 'class': 'tr' }, [
						E('td', { 'class': 'td' }, E('strong', {}, d.name)),
						E('td', { 'class': 'td', 'style': 'font-family:monospace' }, d.mac),
						E('td', { 'class': 'td' }, statusParts.join(' · ')),
						E('td', { 'class': 'td right nowrap cbi-section-actions' }, btns)
					]));
				})(devices[i], this);
			}
		}

		dom.content(tbody, rows);
	},

	render: function(initialState) {
		var self = this;

		var viewNode = E('div', { 'class': 'cbi-map' }, [
			E('h2', {}, 'Bluetooth'),
			E('div', { 'class': 'cbi-map-descr' },
				'Manage Bluetooth A2DP audio connections on F50. Search for "F50-Audio" on your Tesla screen or click Start Scan below.'),

			E('div', { 'id': 'f50bt-notice', 'class': 'alert-message info', 'style': 'display:none;margin-bottom:12px;' }),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'Adapter'),
				E('div', { 'class': 'table' }, [
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left', 'style': 'width:30%' }, 'Status'),
						E('div', { 'class': 'td left' }, E('strong', { 'id': 'f50bt-adapter-status' }, 'Loading...'))
					]),
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left' }, 'Device Name'),
						E('div', { 'class': 'td left', 'id': 'f50bt-adapter-name' }, '-')
					]),
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left' }, 'MAC Address'),
						E('div', { 'class': 'td left', 'id': 'f50bt-adapter-addr', 'style': 'font-family:monospace' }, '-')
					]),
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left' }, 'Audio Output (A2DP)'),
						E('div', { 'class': 'td left', 'id': 'f50bt-audio-sink' }, '-')
					]),
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left' }, 'Phone Control (HFP/PBAP)'),
						E('div', { 'class': 'td left', 'id': 'f50bt-phone-status' }, '-')
					])
				]),
				E('div', { 'style': 'margin-top:12px;display:flex;gap:8px;flex-wrap:wrap;align-items:center;' }, [
					E('button', {
						'id': 'f50bt-scan-btn',
						'class': 'btn cbi-button cbi-button-action',
						'click': function() {
							var scanning = self.lastState && self.lastState.scanning;
							self.runAction(function() { return callScan(!scanning); },
								scanning ? 'Stopping scan...' : 'Scanning for Classic Bluetooth (BR/EDR) devices...');
						}
					}, 'Start Scan'),
					E('button', {
						'id': 'f50bt-power-btn',
						'class': 'btn cbi-button',
						'click': function() {
							var powered = self.lastState && self.lastState.adapter && self.lastState.adapter.powered;
							self.runAction(function() { return callPower(!powered); },
								powered ? 'Powering off Bluetooth...' : 'Powering on Bluetooth...');
						}
					}, 'Power Off'),
					E('button', {
						'id': 'f50bt-test-btn',
						'class': 'btn cbi-button cbi-button-positive',
						'disabled': true,
						'click': function() {
							self.runAction(function() { return callTestAudio(); }, 'Playing test chime over Bluetooth A2DP...');
						}
					}, 'Play Test Chime'),
					E('span', { 'style': 'margin-left:8px;' }, 'Volume: '),
					E('input', {
						'id': 'f50bt-vol-input',
						'type': 'range',
						'min': '0',
						'max': '100',
						'value': '80',
						'style': 'width:120px;vertical-align:middle;',
						'change': function(ev) {
							var v = parseInt(ev.target.value, 10);
							var lbl = document.getElementById('f50bt-vol-label');
							if (lbl) lbl.textContent = v + '%';
							callVolume(v);
						}
					}),
					E('span', { 'id': 'f50bt-vol-label' }, '80%')
				])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'Phone Hotspot & Car Dial Switch'),
				E('div', { 'class': 'cbi-section-descr', 'style': 'margin-bottom:10px;' },
					'Dial 1001 for the F50 hotspot or 1002 to use your phone’s hotspot. F50 Wi-Fi sharing pauses while using your phone and resumes on 1001, Bluetooth disconnect or timeout.'),
				E('table', { 'class': 'table' }, [
					E('tr', { 'class': 'tr' }, [
						E('td', { 'class': 'td left', 'style': 'width:34%' }, 'Current Network Mode'),
						E('td', { 'class': 'td left' }, E('strong', { 'id': 'f50bt-net-mode' }, 'Loading...'))
					]),
					E('tr', { 'class': 'tr' }, [
						E('td', { 'class': 'td left' }, 'F50 Wi-Fi Hotspot (Tesla)'),
						E('td', { 'class': 'td left' }, E('strong', { 'id': 'f50bt-ap-channel' }, 'Checking channel…'))
					]),
					E('tr', { 'class': 'tr' }, [
						E('td', { 'class': 'td left' }, 'Phone Hotspot SSID'),
						E('td', { 'class': 'td left' }, E('input', {
							'id': 'f50bt-hotspot-ssid',
							'type': 'text',
							'class': 'cbi-input-text',
							'placeholder': 'e.g. iPhone',
							'style': 'max-width:260px;width:100%;'
						}))
					]),
					E('tr', { 'class': 'tr' }, [
						E('td', { 'class': 'td left' }, 'Phone Hotspot Password'),
						E('td', { 'class': 'td left' }, E('input', {
							'id': 'f50bt-hotspot-pass',
							'type': 'password',
							'class': 'cbi-input-text',
							'placeholder': 'Hotspot Wi-Fi password',
							'style': 'max-width:260px;width:100%;'
						}))
					]),
					E('tr', { 'class': 'tr' }, [
						E('td', { 'class': 'td left' }, 'Phone Hotspot Band'),
						E('td', { 'class': 'td left' }, E('select', {
							'id': 'f50bt-hotspot-band',
							'title': 'Auto tries 5 GHz first, then 2.4 GHz',
							'class': 'cbi-input-select',
							'style': 'max-width:260px;width:100%;'
						}, [
							E('option', { 'value': 'auto' }, 'Auto'),
							E('option', { 'value': '5g' }, '5 GHz only'),
							E('option', { 'value': '2g' }, '2.4 GHz only')
						]))
					])
				]),
				E('div', { 'style': 'margin-top:12px;display:flex;gap:8px;flex-wrap:wrap;align-items:center;' }, [
					E('button', {
						'class': 'btn cbi-button cbi-button-save',
						'click': function() {
							var ssid = (document.getElementById('f50bt-hotspot-ssid') || {}).value || '';
							var pass = (document.getElementById('f50bt-hotspot-pass') || {}).value || '';
							var band = (document.getElementById('f50bt-hotspot-band') || {}).value || 'auto';
							self.runAction(function() { return callSetHotspot(ssid, pass, band); },
								'Saving phone hotspot configuration...');
						}
					}, 'Save Hotspot Config'),
					E('button', {
						'class': 'btn cbi-button cbi-button-action',
						'click': function() {
							self.runAction(function() { return callSetNetworkMode('cellular'); },
								'Switching to Cellular & AP (1001)...');
						}
					}, 'Switch to Cellular (1001)'),
					E('button', {
						'class': 'btn cbi-button cbi-button-positive',
						'click': function() {
							self.runAction(function() { return callSetNetworkMode('hotspot'); },
								'Switching to Phone Hotspot (1002)... F50 Wi-Fi AP will pause while connected.');
						}
					}, 'Switch to Phone Hotspot (1002)')
				])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'YouTube Music (HQNode Cast Receiver)'),
				E('div', { 'class': 'cbi-section-descr', 'style': 'margin-bottom:10px;' },
					'Connect F50 outbound to your HQNode server so you can cast YouTube Music directly from the web player to your car Bluetooth speakers.'),
				E('div', { 'class': 'table' }, [
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left', 'style': 'width:30%' }, 'Connection Status'),
						E('div', { 'class': 'td left' }, E('strong', { 'id': 'f50bt-hq-status' }, 'Loading...'))
					]),
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left' }, 'Enable HQNode'),
						E('div', { 'class': 'td left' }, E('label', {}, [
							E('input', { 'id': 'f50bt-hq-enabled', 'type': 'checkbox', 'style': 'margin-right:6px;' }),
							'Auto-connect to HQNode server'
						]))
					]),
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left' }, 'Server URL'),
						E('div', { 'class': 'td left' }, E('input', {
							'id': 'f50bt-hq-url',
							'type': 'text',
							'class': 'cbi-input-text',
							'placeholder': 'https://music.11100.top',
							'style': 'max-width:300px;width:100%;'
						}))
					]),
					E('div', { 'class': 'tr' }, [
						E('div', { 'class': 'td left' }, 'Access Token'),
						E('div', { 'class': 'td left' }, E('input', {
							'id': 'f50bt-hq-token',
							'type': 'password',
							'class': 'cbi-input-text',
							'placeholder': 'HQNode access token',
							'style': 'max-width:300px;width:100%;'
						}))
					])
				]),
				E('div', { 'style': 'margin-top:12px;display:flex;gap:8px;flex-wrap:wrap;align-items:center;' }, [
					E('button', {
						'class': 'btn cbi-button cbi-button-save',
						'click': function() {
							var en = !!(document.getElementById('f50bt-hq-enabled') || {}).checked;
							var u = (document.getElementById('f50bt-hq-url') || {}).value || '';
							var tok = (document.getElementById('f50bt-hq-token') || {}).value || '';
							self.runAction(function() { return callSetHQNode(en, u, tok); },
								'Saving HQNode settings and reconnecting...');
						}
					}, 'Save & Connect')
				])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('div', { 'style': 'display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:8px;margin-bottom:8px;' }, [
					E('h3', { 'style': 'margin:0;' }, 'Devices'),
					E('div', { 'style': 'display:flex;align-items:center;gap:10px;' }, [
						E('label', { 'style': 'font-size:0.9em;cursor:pointer;' }, [
							E('input', {
								'type': 'checkbox',
								'style': 'margin-right:4px;vertical-align:middle;',
								'change': function(ev) {
									self.showUnnamed = !!ev.target.checked;
									if (self.lastState) self.updateView(self.lastState);
								}
							}),
							'Show unnamed ',
							E('span', { 'id': 'f50bt-hidden-count', 'style': 'opacity:0.7;' }, '')
						]),
						E('button', {
							'class': 'btn cbi-button',
							'click': function() {
								self.runAction(function() { return callClear(); }, 'Clearing unpaired devices...');
							}
						}, 'Clear Unpaired')
					])
				]),
				E('table', { 'class': 'table cbi-section-table' }, [
					E('thead', {}, E('tr', { 'class': 'tr table-titles' }, [
						E('th', { 'class': 'th' }, 'Name'),
						E('th', { 'class': 'th' }, 'MAC Address'),
						E('th', { 'class': 'th' }, 'Status'),
						E('th', { 'class': 'th right' }, 'Actions')
					])),
					E('tbody', { 'id': 'f50bt-devices-body' })
				])
			])
		]);

		setTimeout(function() {
			if (initialState) self.updateView(initialState);
		}, 0);

		poll.add(function() {
			if (self.busy) return Promise.resolve();
			return callStatus().then(function(st) {
				if (st) self.updateView(st);
			}).catch(function() {});
		}, 3);

		return viewNode;
	},

	handleSaveApply: null,
	handleSave: null,
	handleReset: null
});
