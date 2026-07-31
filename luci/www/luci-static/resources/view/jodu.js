'use strict';
'require view';
'require rpc';
'require poll';

var callStatus = rpc.declare({ object: 'jodu', method: 'status' });
var callMessages = rpc.declare({ object: 'jodu', method: 'messages', params: [ 'limit' ] });
var callCalls = rpc.declare({ object: 'jodu', method: 'calls', params: [ 'limit' ] });
var callSendSMS = rpc.declare({ object: 'jodu', method: 'send_sms', params: [ 'to', 'body' ] });
var callControl = rpc.declare({ object: 'jodu', method: 'control', params: [ 'action' ] });
var callSetup = rpc.declare({
	object: 'jodu',
	method: 'setup',
	params: [ 'sip_ip', 'sip_port', 'odu_ip', 'odu_port', 'odu_user', 'odu_pass', 'sip_pass', 'force_regen' ]
});

function fmtTime(iso) {
	if (!iso) return '-';
	try {
		var d = new Date(iso);
		return isNaN(d.getTime()) ? String(iso) : d.toLocaleString();
	} catch (e) {
		return String(iso);
	}
}

return view.extend({
	load: function() {
		return Promise.all([
			callStatus(),
			callMessages(100).catch(function() { return { ok: false, messages: [] }; }),
			callCalls(50).catch(function() { return { ok: false, calls: [] }; })
		]);
	},

	render: function(data) {
		var st = data[0] || {};
		var msgRes = data[1] || {};
		var callRes = data[2] || {};

		var sipParts = (st.sip_listen || '192.168.5.1:5060').split(':');
		var oduHost = st.odu_host || 'root@192.168.3.1';
		var atIdx = oduHost.indexOf('@');
		var oduUser = atIdx > 0 ? oduHost.slice(0, atIdx) : 'root';
		var oduIP = atIdx >= 0 ? oduHost.slice(atIdx + 1) : oduHost;
		var showPass = false;

		var elSvc = E('strong', {});
		var elBoot = E('span', {});
		var elTunnel = E('strong', {});
		var elIms = E('strong', {});
		var elMsisdn = E('code', {});
		var elImsi = E('code', {});
		var elImei = E('code', {});
		var elSmsc = E('code', {});
		var elRam = E('span', {});
		var elDb = E('span', {});
		var elSip = E('code', {});
		var elPass = E('code', {});
		var elDevBody = E('tbody', {});
		var elMsgBody = E('tbody', {});
		var elCallBody = E('tbody', {});
		var elLogs = E('pre', { style: 'max-height:240px;overflow:auto;font-size:12px;' });
		var elMsg = E('div', { style: 'margin-top:10px;font-weight:bold;' }, '');
		var elSmsStatus = E('div', { style: 'margin-top:8px;font-weight:bold;' }, '');

		var btnTogglePass = E('button', {
			'class': 'cbi-button cbi-button-neutral',
			'style': 'margin-left:8px;',
			'click': function() {
				showPass = !showPass;
				elPass.textContent = !st.sip_pass ? '(not generated)' : (showPass ? st.sip_pass : '••••••••••••••••');
				btnTogglePass.textContent = showPass ? 'Hide' : 'Show';
			}
		}, 'Show');

		function renderDevices(devices) {
			elDevBody.innerHTML = '';
			if (!devices || !devices.length) {
				elDevBody.appendChild(E('tr', { 'class': 'tr' }, [
					E('td', { 'class': 'td', 'colspan': '4' }, 'No SIP devices currently registered')
				]));
				return;
			}
			devices.forEach(function(d) {
				elDevBody.appendChild(E('tr', { 'class': 'tr' }, [
					E('td', { 'class': 'td' }, d.username || 'phone'),
					E('td', { 'class': 'td' }, d.addr || '-'),
					E('td', { 'class': 'td' }, d.transport || 'udp'),
					E('td', { 'class': 'td' }, fmtTime(d.updated_at))
				]));
			});
		}

		function renderMessages(res) {
			elMsgBody.innerHTML = '';
			var list = (res && res.messages) ? res.messages : [];
			if (!list.length) {
				elMsgBody.appendChild(E('tr', { 'class': 'tr' }, [
					E('td', { 'class': 'td', 'colspan': '5' }, res && res.error ? res.error : 'No SMS messages saved yet')
				]));
				return;
			}
			list.slice().reverse().forEach(function(m) {
				elMsgBody.appendChild(E('tr', { 'class': 'tr' }, [
					E('td', { 'class': 'td', 'style': 'white-space:nowrap;' }, fmtTime(m.created_at)),
					E('td', { 'class': 'td' }, m.direction === 'out' ? 'OUT' : 'IN'),
					E('td', { 'class': 'td' }, E('code', {}, m.peer || '-')),
					E('td', { 'class': 'td', 'style': 'white-space:pre-wrap;word-break:break-word;' }, m.body || ''),
					E('td', { 'class': 'td' }, m.error ? (m.status + ': ' + m.error) : (m.status || '-'))
				]));
			});
		}

		function renderCalls(res) {
			elCallBody.innerHTML = '';
			var list = (res && res.calls) ? res.calls : [];
			if (!list.length) {
				elCallBody.appendChild(E('tr', { 'class': 'tr' }, [
					E('td', { 'class': 'td', 'colspan': '5' }, res && res.error ? res.error : 'No calls recorded yet')
				]));
				return;
			}
			list.forEach(function(c) {
				elCallBody.appendChild(E('tr', { 'class': 'tr' }, [
					E('td', { 'class': 'td', 'style': 'white-space:nowrap;' }, fmtTime(c.started_at)),
					E('td', { 'class': 'td' }, c.direction === 'out' ? 'OUT' : 'IN'),
					E('td', { 'class': 'td' }, E('code', {}, c.peer || '-')),
					E('td', { 'class': 'td' }, c.status || '-'),
					E('td', { 'class': 'td' }, c.reason || '-')
				]));
			});
		}

		function updateView(s) {
			st = s || {};
			var live = st.live || {};
			elSvc.textContent = st.running ? ('Running (PID ' + st.pid + ')') : 'Stopped';
			elBoot.textContent = st.enabled ? 'Enabled on boot' : 'Disabled on boot';
			elTunnel.textContent = live.tunnel_state ? (live.tunnel_state + (live.tunnel_reason ? (' (' + live.tunnel_reason + ')') : '')) : (st.running ? 'connecting' : 'stopped');
			elIms.textContent = live.ims_registered ? 'Registered' : (live.ims_error ? ('Error: ' + live.ims_error) : (st.ims || 'unknown'));
			elMsisdn.textContent = live.msisdn || '-';
			elImsi.textContent = live.imsi || '-';
			elImei.textContent = live.imei || '-';
			elSmsc.textContent = live.smsc || '-';
			elRam.textContent = st.ram_kb ? Math.round(Number(st.ram_kb) / 1024) + ' MB' : '-';
			elDb.textContent = st.db_kb ? st.db_kb + ' KB' : '-';
			elSip.textContent = (st.sip_listen || '-') + ' (UDP)';
			if (!showPass) elPass.textContent = st.sip_pass ? '••••••••••••••••' : '(not generated)';
			else elPass.textContent = st.sip_pass || '(not generated)';
			elLogs.textContent = st.logs || '(no logs yet)';
			renderDevices(live.devices || []);
		}

		updateView(st);
		renderMessages(msgRes);
		renderCalls(callRes);

		function refreshAll() {
			return Promise.all([
				callStatus().then(updateView),
				callMessages(100).then(renderMessages).catch(function() {}),
				callCalls(50).then(renderCalls).catch(function() {})
			]).catch(function() {});
		}

		poll.add(refreshAll, 5);

		function doCtrl(act) {
			elMsg.textContent = 'Running ' + act + '...';
			return callControl(act).then(function(res) {
				elMsg.textContent = res.ok ? res.message : ('Error: ' + res.error);
				return callStatus().then(updateView);
			});
		}

		var inSmsTo = E('input', { type: 'text', 'class': 'cbi-input-text', placeholder: 'e.g. 199 or +9198xxxxxxxx' });
		var inSmsBody = E('textarea', { 'class': 'cbi-input-textarea', rows: '3', style: 'width:100%;max-width:420px;', placeholder: 'Enter SMS text...' });
		var btnSendSms = E('button', {
			'class': 'cbi-button cbi-button-apply',
			'click': function() {
				var to = inSmsTo.value.trim();
				var body = inSmsBody.value;
				if (!to || !body) {
					elSmsStatus.textContent = 'Enter both recipient number and message.';
					return;
				}
				btnSendSms.disabled = true;
				elSmsStatus.textContent = 'Sending SMS...';
				callSendSMS(to, body).then(function(res) {
					btnSendSms.disabled = false;
					if (res && res.ok) {
						inSmsBody.value = '';
						elSmsStatus.textContent = 'SMS sent!';
						return callMessages(100).then(renderMessages);
					}
					elSmsStatus.textContent = 'Error: ' + ((res && res.error) || 'Failed to send SMS');
				}).catch(function(err) {
					btnSendSms.disabled = false;
					elSmsStatus.textContent = 'Error: ' + err.message;
				});
			}
		}, 'Send SMS');

		var inSipIp = E('input', { type: 'text', 'class': 'cbi-input-text', value: sipParts[0] || '192.168.5.1' });
		var inSipPort = E('input', { type: 'number', 'class': 'cbi-input-text', value: sipParts[1] || '5060' });
		var inOduIp = E('input', { type: 'text', 'class': 'cbi-input-text', value: oduIP || '192.168.3.1' });
		var inOduPort = E('input', { type: 'number', 'class': 'cbi-input-text', value: st.odu_port || '22' });
		var inOduUser = E('input', { type: 'text', 'class': 'cbi-input-text', value: oduUser || 'root' });
		var inOduPass = E('input', { type: 'password', 'class': 'cbi-input-text', placeholder: 'Leave empty if key already trusted' });
		var inCustomSipPass = E('input', { type: 'password', 'class': 'cbi-input-text', placeholder: 'Optional: leave empty to keep current' });
		var inForce = E('input', { type: 'checkbox' });

		var btnSetup = E('button', {
			'class': 'cbi-button cbi-button-apply',
			'click': function() {
				btnSetup.disabled = true;
				elMsg.textContent = 'Saving configuration & restarting service...';
				callSetup(
					inSipIp.value.trim(),
					inSipPort.value.trim(),
					inOduIp.value.trim(),
					inOduPort.value.trim(),
					inOduUser.value.trim(),
					inOduPass.value,
					inCustomSipPass.value,
					inForce.checked ? '1' : '0'
				).then(function(res) {
					btnSetup.disabled = false;
					inOduPass.value = '';
					inCustomSipPass.value = '';
					elMsg.textContent = res.ok ? res.message : ('Error: ' + res.error);
					return callStatus().then(updateView);
				}).catch(function(err) {
					btnSetup.disabled = false;
					elMsg.textContent = 'Error: ' + err.message;
				});
			}
		}, 'Save & Run Setup');

		return E('div', { 'class': 'cbi-map' }, [
			E('h2', {}, 'Jio VoWiFi Gateway (JODU51642)'),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'Live Status & Line Details'),
				E('table', { 'class': 'table' }, [
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'Service / Boot'), E('td', { 'class': 'td' }, [ elSvc, ' — ', elBoot ]) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'Carrier Tunnel (ePDG)'), E('td', { 'class': 'td' }, elTunnel) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'Jio IMS'), E('td', { 'class': 'td' }, elIms) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'Phone Number (MSISDN)'), E('td', { 'class': 'td' }, elMsisdn) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'IMSI / IMEI'), E('td', { 'class': 'td' }, [ elImsi, ' / ', elImei ]) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'SMSC'), E('td', { 'class': 'td' }, elSmsc) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'RAM / DB Size'), E('td', { 'class': 'td' }, [ elRam, ' / ', elDb ]) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'SIP Server'), E('td', { 'class': 'td' }, elSip) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'SIP Username / Codec / DTMF'), E('td', { 'class': 'td' }, E('code', {}, 'phone / PCMU / RFC 4733')) ]),
					E('tr', { 'class': 'tr' }, [ E('td', { 'class': 'td' }, 'SIP Password'), E('td', { 'class': 'td' }, [ elPass, btnTogglePass ]) ])
				]),
				E('div', { 'style': 'margin-top:10px;display:flex;gap:8px;flex-wrap:wrap;' }, [
					E('button', { 'class': 'cbi-button cbi-button-action', 'click': function() { doCtrl('start'); } }, 'Start'),
					E('button', { 'class': 'cbi-button cbi-button-action', 'click': function() { doCtrl('restart'); } }, 'Restart'),
					E('button', { 'class': 'cbi-button cbi-button-reset', 'click': function() { doCtrl('stop'); } }, 'Stop'),
					E('button', { 'class': 'cbi-button cbi-button-neutral', 'click': function() { doCtrl('enable'); } }, 'Enable Boot'),
					E('button', { 'class': 'cbi-button cbi-button-neutral', 'click': function() { doCtrl('disable'); } }, 'Disable Boot')
				])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'Connected LAN SIP Devices'),
				E('table', { 'class': 'table' }, [
					E('thead', {}, E('tr', { 'class': 'tr table-titles' }, [
						E('th', { 'class': 'th' }, 'User'),
						E('th', { 'class': 'th' }, 'LAN Address'),
						E('th', { 'class': 'th' }, 'Transport'),
						E('th', { 'class': 'th' }, 'Last Seen')
					])),
					elDevBody
				])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'Send SMS'),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'To Number'), E('div', { 'class': 'cbi-value-field' }, inSmsTo) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'Message'), E('div', { 'class': 'cbi-value-field' }, inSmsBody) ]),
				E('div', { 'style': 'margin-top:8px;' }, [ btnSendSms, elSmsStatus ])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, [
					'SMS Messages (Saved History) ',
					E('button', { 'class': 'cbi-button cbi-button-neutral', 'style': 'margin-left:8px;', 'click': function() { callMessages(100).then(renderMessages); } }, 'Refresh')
				]),
				E('div', { 'style': 'max-height:320px;overflow:auto;' }, [
					E('table', { 'class': 'table' }, [
						E('thead', {}, E('tr', { 'class': 'tr table-titles' }, [
							E('th', { 'class': 'th' }, 'Time'),
							E('th', { 'class': 'th' }, 'Dir'),
							E('th', { 'class': 'th' }, 'Number / Sender'),
							E('th', { 'class': 'th' }, 'Message'),
							E('th', { 'class': 'th' }, 'Status')
						])),
						elMsgBody
					])
				])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, [
					'Recent Calls ',
					E('button', { 'class': 'cbi-button cbi-button-neutral', 'style': 'margin-left:8px;', 'click': function() { callCalls(50).then(renderCalls); } }, 'Refresh')
				]),
				E('div', { 'style': 'max-height:240px;overflow:auto;' }, [
					E('table', { 'class': 'table' }, [
						E('thead', {}, E('tr', { 'class': 'tr table-titles' }, [
							E('th', { 'class': 'th' }, 'Time'),
							E('th', { 'class': 'th' }, 'Dir'),
							E('th', { 'class': 'th' }, 'Number / Peer'),
							E('th', { 'class': 'th' }, 'Status'),
							E('th', { 'class': 'th' }, 'Reason')
						])),
						elCallBody
					])
				])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'ODU, SIP & Gateway Configuration'),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'OpenWrt LAN SIP IP'), E('div', { 'class': 'cbi-value-field' }, inSipIp) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'SIP Port (UDP)'), E('div', { 'class': 'cbi-value-field' }, inSipPort) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'JODU51642 ODU IP'), E('div', { 'class': 'cbi-value-field' }, inOduIp) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'ODU SSH Port'), E('div', { 'class': 'cbi-value-field' }, inOduPort) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'ODU SSH User'), E('div', { 'class': 'cbi-value-field' }, inOduUser) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'ODU SSH Password'), E('div', { 'class': 'cbi-value-field' }, inOduPass) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'Custom SIP Password'), E('div', { 'class': 'cbi-value-field' }, inCustomSipPass) ]),
				E('div', { 'class': 'cbi-value' }, [ E('label', { 'class': 'cbi-value-title' }, 'Regenerate Keys/Pass'), E('div', { 'class': 'cbi-value-field' }, inForce) ]),
				E('div', { 'style': 'margin-top:10px;' }, [ btnSetup, elMsg ])
			]),

			E('div', { 'class': 'cbi-section' }, [
				E('h3', {}, 'Recent Logs'),
				elLogs
			])
		]);
	},

	handleSaveApply: null,
	handleSave: null,
	handleReset: null
});
