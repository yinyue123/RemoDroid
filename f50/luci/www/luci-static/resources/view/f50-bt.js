'use strict';
'require view';
'require rpc';
'require poll';
'require dom';

var callStatus = rpc.declare({
	object: 'f50bt',
	method: 'status'
});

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

return view.extend({
	busy: false,
	lastState: null,
	showUnnamed: false,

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
