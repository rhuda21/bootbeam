'use strict';

const $ = (id) => document.getElementById(id);

// Remote access: the program prints a link with ?token=... ; remember it for this tab.
let TOKEN = new URLSearchParams(location.search).get('token') || '';
try {
  if (TOKEN) sessionStorage.setItem('tok', TOKEN);
  else TOKEN = sessionStorage.getItem('tok') || '';
} catch (e) { /* storage can be blocked */ }

let status = {}, images = [], clients = [], uploads = [];
let loaded = false, fetchError = '', stopping = false, offlineCount = 0, evtSource = null;

function showStopped(title, text) {
  if (stopping) return;
  stopping = true;
  try { if (evtSource) evtSource.close(); } catch (e) { /* already closed */ }
  $('stoppedTitle').textContent = title;
  $('stoppedText').textContent = text;
  $('stopped').hidden = false;
  $('stoppedBtn').onclick = () => { try { window.close(); } catch (e) { /* browser refused */ } };
  // Works for dashboards opened by Bootbeam's app window or by script. Normal
  // browser tabs may refuse to close, so the overlay above stays visible.
  setTimeout(() => { try { window.close(); } catch (e) { /* browser refused */ } }, 80);
}

// ---------- helpers ----------
function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const kid of kids.flat(Infinity)) if (kid != null && kid !== false) el.append(kid);
  return el;
}

function ico(name, cls) {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('class', 'ico' + (cls ? ' ' + cls : ''));
  svg.setAttribute('aria-hidden', 'true');
  const use = document.createElementNS(NS, 'use');
  use.setAttribute('href', '#i-' + name);
  svg.append(use);
  return svg;
}

function withToken(path) {
  if (!TOKEN) return path;
  return path + (path.includes('?') ? '&' : '?') + 'token=' + encodeURIComponent(TOKEN);
}

async function api(path, opts) {
  const res = await fetch(withToken(path), opts);
  if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
  return res.json();
}

const post = (path, body) => api(path, {
  method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}),
});
const patch = (path, body) => api(path, {
  method: 'PATCH', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}),
});

function toast(msg, bad) {
  const t = h('div', { class: 'toast' + (bad ? ' bad' : '') }, msg);
  $('toasts').append(t);
  setTimeout(() => t.remove(), bad ? 7000 : 3200);
}

function fmtSize(n) {
  n = Number(n) || 0;
  const u = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i > 1 ? n.toFixed(1) : Math.round(n)) + ' ' + u[i];
}
const fmtRate = (n) => fmtSize(n) + '/s';

function ago(iso) {
  const s = Math.max(0, Math.round((Date.now() - Date.parse(iso)) / 1000));
  if (s < 10) return 'just now';
  if (s < 60) return s + 's ago';
  if (s < 3600) return Math.round(s / 60) + ' min ago';
  if (s < 86400) return Math.round(s / 3600) + ' h ago';
  return Math.round(s / 86400) + ' d ago';
}

function dur(s) {
  s = Math.max(0, Math.round(s));
  if (s < 60) return s + 's';
  if (s < 3600) return Math.floor(s / 60) + 'm ' + String(s % 60).padStart(2, '0') + 's';
  return Math.floor(s / 3600) + 'h ' + String(Math.floor((s % 3600) / 60)).padStart(2, '0') + 'm';
}

function clock(iso) {
  try { return new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }); } catch (e) { return ''; }
}

function dayLabel(ms) {
  const d = new Date(ms), t = new Date();
  const same = (a, b) => a.toDateString() === b.toDateString();
  if (same(d, t)) return 'Today';
  const y = new Date(t); y.setDate(t.getDate() - 1);
  if (same(d, y)) return 'Yesterday';
  return d.toLocaleDateString([], { weekday: 'long', day: 'numeric', month: 'long' });
}

const STAGE_TEXT = {
  'Viewing the boot menu': 'Choosing what to boot',
  'Downloading the ISO': 'Reading the ISO',
};
const stageText = (s) => STAGE_TEXT[s] || s;

function isMAC(s) { return /^[0-9a-f]{2}(:[0-9a-f]{2}){5}$/.test(String(s || '').toLowerCase()); }
const imageByID = (id) => images.find((im) => im.id === id) || null;
const imageByName = (n) => images.find((im) => im.name === n) || null;
const diskByID = (id) => (status.disks || []).find((d) => d.id === id) || null;
const bootTargetByID = (id) => imageByID(id) || diskByID(id);
const ckey = (c) => c.mac || c.ip || '';
const serverIP = () => status.ip || (status.ips || [])[0] || 'this-computer';

// ---------- promise based confirm ----------
function ask(title, text, ok, danger) {
  return new Promise((resolve) => {
    $('askTitle').textContent = title;
    $('askText').replaceChildren(...String(text).split('\n\n').map((p) => h('p', {}, p)));
    const yes = $('askYes');
    yes.textContent = ok || 'OK';
    yes.value = 'yes';
    yes.className = 'btn' + (danger ? ' danger' : '');
    const d = $('askDialog');
    const done = () => { d.removeEventListener('close', done); resolve(d.returnValue === 'yes'); };
    d.addEventListener('close', done);
    d.returnValue = '';
    d.showModal();
  });
}
$('askNo').addEventListener('click', () => $('askDialog').close('no'));

// ---------- derived state ----------
function clientState(c) {
  const age = Math.max(0, (Date.now() - Date.parse(c.seen)) / 1000);
  return c.transfer ? 'busy' : age < 120 ? 'live' : 'idle';
}
function stagesOf(c) { return c.stages && c.stages.length ? c.stages : [{ name: c.status || 'Seen', at: c.seen }]; }
const currentStage = (c) => { const s = stagesOf(c); return s[s.length - 1]; };

function phaseOf(name) {
  if (/menu|^starting/i.test(name)) return 0;
  if (/download|loading/i.test(name)) return 1;
  if (/^booting/i.test(name)) return 2;
  return 3;
}
const PHASES = ['Menu', 'Loading', 'Booting', 'Running'];

const SUSE_INSTALLER = 'openSUSE installer';
// Distros without an automatic install (noLinuxAuto on the server).
const NO_AUTO = [SUSE_INSTALLER, 'MX Linux / antiX', 'Slax', 'Puppy Linux'];

// Where does an image read its files from right now?
function transport(im) {
  if (im.mode === 'none') return { kind: 'none', label: 'Not supported', detail: 'Bootbeam could not find a way to boot this ISO.' };
  if (im.pve) {
    if (im.useNfs && status.nfs) {
      return { kind: 'nfs', label: 'Bootbeam NFS share', detail: serverIP() + ':/' + im.id };
    }
    return { kind: 'ram', label: 'Whole ISO into RAM', detail: 'Bootbeam converts the Proxmox initrd and loads it with the whole ISO into RAM (give the computer at least 6 GB, or 8 GB with UEFI). BIOS and UEFI without Secure Boot.' };
  }
  if (im.distro === SUSE_INSTALLER && !status.nfs) return { kind: 'direct', label: 'Files over HTTP', detail: 'The NFS share is not running, so the installer reads its files and packages from the ISO over HTTP.' };
  if (im.nixLoop && !status.nfs) return { kind: 'nfs-off', label: 'Needs the NFS share', detail: status.running ? 'The NFS share is not running, and this image cannot start without it. See the NFS page.' : 'Turn the server on.' };
  if (im.distro === 'Slax') return { kind: 'direct', label: 'ISO over HTTP', detail: 'Slax reads the parts of the ISO it needs over HTTP while it runs. Nothing is copied into RAM as a whole.' };
  if (im.debLoop) return { kind: 'direct', label: 'NBD network disk (over HTTP)', detail: 'The installer reads the ISO on demand over HTTP as a network block device. Nothing is copied into RAM.' };
  if (im.mode === 'sanboot' && im.loadRam) return { kind: 'ram', label: 'Whole ISO into RAM', detail: 'The whole ISO is loaded into RAM and started with Syslinux memdisk (about the ISO size). BIOS only.' };
  if (im.mode === 'sanboot') return { kind: 'direct', label: 'Whole ISO over HTTP', detail: 'The ISO is attached as a virtual disc. Experimental, and slow on big images. If it fails, turn on Load ISO into RAM in Settings.' };
  if (im.mode === 'memdisk') return { kind: 'ram', label: 'Whole ISO into RAM', detail: 'Windows 2000/XP/2003 Setup has no SMB boot path, so Syslinux memdisk emulates the CD from RAM (about the ISO size).' };
  if (im.mode === 'wimboot' || im.mode === 'winnt32') {
    if (im.share) return { kind: 'smb', label: 'External SMB share', detail: im.share };
    if (status.winSMB) return { kind: 'smb', label: 'Windows file sharing', detail: 'Shared automatically by Windows' };
    if (status.smb) return { kind: 'smb', label: 'Bootbeam SMB share', detail: '\\\\' + serverIP() + '\\' + im.id };
    return { kind: 'smb-off', label: 'No share available', detail: status.running ? 'Port 445 is not available. See the SMB page.' : 'Turn the server on, or set an external share.' };
  }
  if (im.useNfs || (im.nfsArgs && !im.smbArgs)) {
    return status.nfs
      ? { kind: 'nfs', label: 'Bootbeam NFS share', detail: serverIP() + ':/' + im.id }
      : { kind: 'ram', label: im.archHook ? 'Root filesystem into RAM' : 'HTTP fallback', detail: im.archHook
        ? 'The NFS share is not running, so only the root filesystem image is downloaded over HTTP into RAM.'
        : 'The NFS share is not running, so the image will use its HTTP boot path (downloaded into RAM).' };
  }
  if (im.hook) return { kind: 'ram', label: 'Copied into RAM', detail: 'The whole ISO is downloaded over HTTP before booting.' };
  if (im.nfsArgs && !im.smbArgs) {
    return status.nfs
      ? { kind: 'nfs', label: 'Bootbeam NFS share', detail: serverIP() + ':/' + im.id }
      : { kind: 'ram', label: 'Copied into RAM', detail: 'The NFS share is not running, so the system image is downloaded into RAM.' };
  }
  if (!im.smbArgs && im.kernel !== 'casper/vmlinuz') return { kind: 'ram', label: 'Copied into RAM', detail: 'This image has no network-share boot option, so the ISO is downloaded over HTTP into RAM.' };
  if (status.winSMB) return { kind: 'smb', label: 'Windows file sharing', detail: 'Shared automatically by Windows' };
  if (status.smb) return { kind: 'smb', label: 'Bootbeam SMB share', detail: '\\\\' + serverIP() + '\\' + im.id };
  return { kind: 'ram', label: 'Copied into RAM', detail: 'The network share is not running, so the ISO is downloaded into RAM.' };
}

// Mirrors when the server actually starts each service.
function wantSMB() {
  return images.some((im) => !im.share && (im.mode === 'wimboot' || im.mode === 'winnt32' ||
    (im.mode === 'linux' && !im.hook && !im.useNfs && (im.smbArgs || im.kernel === 'casper/vmlinuz'))));
}
function wantNFS() { return images.some((im) => im.mode === 'linux' && im.nfsArgs && (im.useNfs || (im.kernel !== 'casper/vmlinuz' && !im.hook))); }

// ---------- live service status ----------
// The server sends one entry per service in status.services. Older servers did
// not, so fall back to the booleans they did send.
function serviceList() {
  if (Array.isArray(status.services) && status.services.length) return status.services;
  const legacy = (id, name, on, summary, detail) => ({ id, name, state: on ? 'on' : (status.running ? 'idle' : 'off'), summary, detail, stats: {} });
  return [
    legacy('dhcp', 'DHCP proxy', status.running, 'Tells PXE firmware which boot file to load.', ''),
    legacy('tftp', 'TFTP', status.running, 'Sends the small iPXE loader.', ''),
    legacy('http', 'HTTP', true, 'Serves the boot menu, ISO files, NBD network disk ranges and this page.', ''),
    legacy('smb', 'SMB', status.smb || status.winSMB, 'Windows install files, read-only.', ''),
    legacy('nfs', 'NFS', status.nfs, 'Linux live system files, read-only.', ''),
    legacy('iscsi', 'iSCSI', status.iscsi, 'ISO and virtual disk targets.', ''),
    legacy('agent', 'Remote helper', false, 'Screen and input from this dashboard.', ''),
  ];
}
const serviceByID = (id) => serviceList().find((s) => s.id === id) || null;
const svcTone = (s) => !s ? '' : s.state === 'on' ? 'ok' : s.state === 'error' ? 'bad' : s.state === 'idle' ? 'info' : '';
const svcDotTone = (s) => !s ? '' : s.state === 'on' ? 'ok' : s.state === 'error' ? 'bad' : '';
function svcStateText(s) {
  return { on: 'On', idle: 'Idle', off: 'Off', disabled: 'Turned off', error: 'Error' }[s.state] || s.state;
}
function realTime(v) { return v && !String(v).startsWith('0001-'); }
function svcTraffic(s) {
  const st = s.stats || {}, n = Number(st.requests) || 0, out = [];
  if (n) out.push(n.toLocaleString() + ' request' + (n === 1 ? '' : 's'));
  if (st.bytes) out.push(fmtSize(st.bytes) + ' sent');
  if (st.active) out.push(st.active + ' in flight');
  if (st.sessions) out.push(st.sessions + ' open');
  if (st.errors) out.push(st.errors + ' error' + (st.errors === 1 ? '' : 's'));
  return out.length ? out.join(' · ') : 'No traffic yet';
}
function svcLast(s) {
  const st = s.stats || {};
  if (!realTime(st.last)) return 'Not used yet';
  let out = ago(st.last);
  if (st.client) out += ' · ' + st.client;
  if (st.file) out += ' · ' + st.file;
  return out;
}
function svcBrief(s) {
  if (s.state === 'on' && (s.stats || {}).requests) return svcTraffic(s);
  return s.detail || s.summary || svcStateText(s);
}

function smbState() {
  const s = serviceByID('smb');
  if (s) {
    if (s.state === 'on') {
      return status.winSMB
        ? { tone: 'ok', badge: '', pill: 'Windows file sharing', title: 'Windows is sharing the files', text: 'Windows’ own file sharing serves each Windows image from a read-only share Bootbeam creates and removes for you.' }
        : { tone: 'ok', badge: '', pill: 'Running', title: 'Built-in SMB share is running', text: s.summary || ('Computers read install files from \\\\' + serverIP() + '\\<image> on port 445, read-only.') };
    }
    if (s.state === 'idle') return { tone: 'off', pill: 'Idle', title: 'SMB is idle – nothing needs it', text: s.detail || 'It starts by itself when you add an image that reads over SMB.' };
    if (s.state === 'disabled') return { tone: 'off', pill: 'Turned off', title: 'SMB is turned off', text: s.detail || 'It was turned off when Bootbeam started.' };
    if (s.state === 'error') return { tone: status.port445 === 'taken' ? 'warn' : 'bad', pill: 'Not running', title: 'SMB is not running', text: s.detail || 'An image needs the share but it did not start.' };
    return { tone: 'off', pill: 'Server off', title: 'SMB is off', text: s.detail || 'Turn the server on to start the file shares your images need.' };
  }
  if (status.winSMB) return { tone: 'ok', badge: '', pill: 'Windows file sharing', title: 'Windows is sharing the files', text: 'Windows’ own file sharing serves each Windows image from a read-only share Bootbeam creates and removes for you.' };
  if (status.smb) return { tone: 'ok', badge: '', pill: 'Running', title: 'Built-in SMB share is running', text: 'Computers read install files from \\\\' + serverIP() + '\\<image> on port 445. Access is read-only.' };
  if (!status.running) return { tone: 'off', pill: 'Server off', title: 'SMB is off', text: 'Turn the server on to start the file shares your images need.' };
  if (status.port445 === 'taken') return { tone: 'warn', pill: 'Port 445 busy', title: 'Port 445 is in use', text: 'Another program on this computer, usually Windows’ own file sharing, is using port 445, so Bootbeam cannot start its share.' };
  if (wantSMB()) return { tone: 'bad', pill: 'Not running', title: 'SMB should be running, but is not', text: 'An image needs the share but it did not start. Check the message at the top of the page, or restart the server.' };
  return { tone: 'off', pill: 'Idle', title: 'SMB is idle – nothing needs it', text: 'It starts by itself when you add a Windows installer or a Linux image that reads over SMB.' };
}
function httpState() {
  const s = serviceByID('http');
  if (s) {
    if (s.state === 'on') return { tone: 'ok', pill: 'Running', title: 'HTTP server is running', text: s.summary || 'Serves the boot menu, files taken out of images, whole-ISO range requests for NBD network disks, Windows PE files and this dashboard.' };
    if (s.state === 'disabled') return { tone: 'off', pill: 'Turned off', title: 'HTTP is turned off', text: s.detail || 'It was turned off when Bootbeam started.' };
    if (s.state === 'error') return { tone: 'bad', pill: 'Not running', title: 'HTTP should be running, but is not', text: s.detail || 'Check the message at the top of the page.' };
    return { tone: 'off', pill: 'Off', title: 'HTTP is off', text: s.detail || 'Turn Bootbeam on to start the web server.' };
  }
  return { tone: 'ok', pill: 'Running', title: 'HTTP server is running', text: 'Serves the boot menu, files taken out of images, whole-ISO range requests for NBD network disks, Windows PE files and this dashboard.' };
}
function httpListenAddrs() {
  const s = serviceByID('http') || {};
  if ((s.addrs || []).length) return s.addrs;
  const port = String(status.httpPort || ':8080').replace(/^:/, '');
  const ips = status.ips || [];
  return ips.length ? ips.map((ip) => ip + ':' + port) : ['localhost:' + port];
}
function nfsState() {
  const s = serviceByID('nfs');
  if (s) {
    if (s.state === 'on') return { tone: 'ok', pill: 'Running', title: 'Built-in NFS share is running', text: s.summary || ('Compatible Linux live images mount their system files from ' + serverIP() + ':/<image> instead of copying the ISO into RAM.') };
    if (s.state === 'idle') return { tone: 'off', pill: 'Idle', title: 'NFS is idle – nothing needs it', text: s.detail || 'Debian live-boot images use NFS automatically.' };
    if (s.state === 'disabled') return { tone: 'off', pill: 'Turned off', title: 'NFS is turned off', text: s.detail || 'It was turned off when Bootbeam started.' };
    if (s.state === 'error') return { tone: 'bad', pill: 'Not running', title: 'NFS should be running, but is not', text: s.detail || 'An image needs it but it did not start.' };
    return { tone: 'off', pill: 'Server off', title: 'NFS is off', text: s.detail || 'Turn the server on to start the file shares your images need.' };
  }
  if (status.nfs) return { tone: 'ok', pill: 'Running', title: 'Built-in NFS share is running', text: 'Compatible Linux live images mount their system files from ' + serverIP() + ':/<image> instead of copying the ISO into RAM.' };
  if (!status.running) return { tone: 'off', pill: 'Server off', title: 'NFS is off', text: 'Turn the server on to start the file shares your images need.' };
  if (wantNFS()) return { tone: 'bad', pill: 'Not running', title: 'NFS should be running, but is not', text: 'An image needs it but it did not start. It may have been turned off with -nfs off, or a port (111, 2049 or 20048) is taken.' };
  return { tone: 'off', pill: 'Idle', title: 'NFS is idle – nothing needs it', text: 'Debian live-boot images use NFS automatically. Casper images can use it when selected on the image.' };
}

// ---------- speed and activity tracking ----------
const speed = {};            // key -> {file, bytes, t, rate}
let totalHist = [];          // recent total throughput samples
let sysEvents = [];          // UI-detected events
let prevSnap = null;

function trackSpeed() {
  const now = Date.now();
  const seen = new Set();
  let total = 0;
  for (const c of clients) {
    const t = c.transfer, k = ckey(c);
    if (!t) continue;
    seen.add(k);
    const p = speed[k];
    if (p && p.file === t.file && t.bytes >= p.bytes) {
      const dt = (now - p.t) / 1000;
      if (dt >= 0.8) {
        const inst = (t.bytes - p.bytes) / dt;
        speed[k] = { file: t.file, bytes: t.bytes, t: now, rate: p.rate ? p.rate * 0.6 + inst * 0.4 : inst };
      }
    } else {
      speed[k] = { file: t.file, bytes: t.bytes, t: now, rate: 0 };
    }
    total += speed[k].rate || 0;
  }
  for (const k of Object.keys(speed)) if (!seen.has(k)) delete speed[k];
  totalHist.push(total);
  if (totalHist.length > 48) totalHist.shift();
}

function addSys(tone, icon, text, who) {
  sysEvents.unshift({ t: Date.now(), kind: 'system', tone, icon, text, who });
  if (sysEvents.length > 150) sysEvents.length = 150;
}

function detectChanges() {
  const snap = {
    running: !!status.running, winSMB: !!status.winSMB,
    services: new Map(serviceList().map((s) => [s.id, s.state])),
    images: new Map(images.map((i) => [i.id, i.name])),
    clients: new Set(clients.map(ckey)),
  };
  const p = prevSnap;
  prevSnap = snap;
  if (!p) return;
  if (snap.running !== p.running) addSys(snap.running ? 'ok' : '', 'power', snap.running ? 'Server turned on' : 'Server turned off', (status.ips || []).join(', '));
  const icons = { dhcp: 'power', tftp: 'upload', http: 'net', smb: 'folder', nfs: 'drive', iscsi: 'net', agent: 'screen' };
  for (const [id, state] of snap.services) {
    const before = p.services.get(id);
    if (before === undefined || before === state) continue;
    const s = serviceByID(id) || { name: id };
    if (state === 'error') {
      addSys('bad', 'alert', s.name + ' stopped working', s.detail || s.stats && s.stats.lastError || '');
    } else if (id === 'agent') {
      addSys(state === 'on' ? 'ok' : '', 'screen', state === 'on' ? 'Remote helper connected' : 'Remote helper disconnected', s.detail || '');
    } else if (state === 'on') {
      addSys('ok', icons[id] || 'power', s.name + ' started', (s.addrs || []).join(', '));
    } else if (before === 'on') {
      addSys('', icons[id] || 'power', s.name + ' stopped', s.detail || '');
    }
  }
  if (snap.winSMB !== p.winSMB) addSys('', 'folder', snap.winSMB ? 'Windows file sharing mode on' : 'Windows file sharing mode off');
  for (const [id, name] of snap.images) if (!p.images.has(id)) addSys('accent', 'disc', 'Image added', name);
  for (const [id, name] of p.images) if (!snap.images.has(id)) addSys('', 'trash', 'Image removed', name);
  for (const k of snap.clients) if (!p.clients.has(k)) addSys('accent', 'monitor', 'New computer seen', k);
}

function buildFeed() {
  const out = sysEvents.slice();
  for (const c of clients) {
    const k = ckey(c), who = c.ip || c.mac || 'Computer';
    stagesOf(c).forEach((s) => {
      const t = Date.parse(s.at);
      if (!isFinite(t)) return;
      out.push({ t, kind: 'computer', tone: /connected|copying|reading|booting/i.test(s.name) ? 'ok' : 'accent', icon: 'monitor', text: stageText(s.name), who: who + (c.image ? ' · ' + c.image : ''), href: '#/computers/' + encodeURIComponent(k) });
    });
  }
  out.sort((a, b) => b.t - a.t);
  return out.slice(0, 250);
}

function evNode(e) {
  const tag = e.href ? 'a' : 'div';
  return h(tag, { class: 'ev', href: e.href },
    h('span', { class: 'ib ' + (e.tone || '') }, ico(e.icon)),
    h('div', {}, h('div', { class: 'tx' }, e.text), e.who ? h('div', { class: 'who' }, e.who) : null),
    h('time', { title: new Date(e.t).toLocaleString() }, new Date(e.t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' })));
}

// ---------- small components ----------
function stateOf(c) { return { busy: ['accent', 'Working'], live: ['ok', 'Active'], idle: ['', 'Idle'] }[clientState(c)]; }
function statePill(c) {
  const [tone, text] = stateOf(c);
  return h('span', { class: 'pill ' + tone }, tone ? h('span', { class: 'dot' + (clientState(c) === 'busy' ? ' pulse' : '') }) : null, text);
}
function isWinClient(c) {
  const im = imageByName(c.image);
  return c.os === 'windows' || (im && (im.mode === 'wimboot' || im.mode === 'winnt32'));
}
function avatar(c, big) {
  const st = clientState(c);
  return h('div', { class: 'avatar ' + (st === 'busy' ? 'busy' : st === 'idle' ? 'idle' : isWinClient(c) ? 'win' : '') + (big ? ' lg' : '') },
    ico(isWinClient(c) ? 'win' : c.os === 'linux' ? 'term' : 'monitor'));
}
function pctOf(t) { return t && t.size > 0 ? Math.max(0, Math.min(100, Math.round((t.bytes / t.size) * 100))) : 0; }
function meter(c) {
  const t = c.transfer;
  if (!t) return null;
  return h('div', { class: 'meter busy' + (t.size > 0 ? '' : ' ind') }, h('i', { style: 'width:' + pctOf(t) + '%' }));
}
const cleanFile = (t) => String(t.file || '').replace(/^[\\/]+/, '') || 'files';
function eta(c) {
  const t = c.transfer, sp = speed[ckey(c)];
  if (!t || !(t.size > 0) || !sp || !(sp.rate > 1024)) return '';
  return dur((t.size - t.bytes) / sp.rate);
}
function emptyBox(icon, title, text) {
  return h('div', { class: 'empty' }, ico(icon), h('strong', {}, title), text);
}

// ---------- rail / header ----------
function renderRail() {
  $('power').checked = !!status.running;
  $('powerTop').checked = !!status.running;
  $('powerTopText').textContent = status.running ? 'Server on' : 'Server off';
  $('powerTitle').textContent = status.running ? 'Server on' : 'Server off';
  $('powerLine').replaceChildren(status.running
    ? h('span', {}, 'Listening on ', h('span', { class: 'mono' }, (status.ips || []).join(', ') || 'no connection'))
    : 'Turn it on to let other computers boot from this one.');

  const active = clients.filter((c) => clientState(c) !== 'idle').length;
  const setTag = (id, text, cls) => { const el = $(id); el.hidden = !text; el.textContent = text || ''; if (cls != null) el.className = 'tag ' + cls; };
  setTag('tagComputers', active ? String(active) : clients.length ? String(clients.length) : '', active ? 'hot' : '');
  setTag('tagImages', images.length ? String(images.length) : '', '');
  const sOn = status.smb || status.winSMB;
  const svcState = (id) => (serviceByID(id) || {}).state;
  setTag('tagDhcp', svcState('dhcp') === 'on' ? 'on' : svcState('dhcp') === 'error' ? '!' : '', svcState('dhcp') === 'on' ? 'hot' : 'warn');
  setTag('tagHttp', svcState('http') === 'on' ? 'on' : svcState('http') === 'error' ? '!' : '', svcState('http') === 'on' ? 'hot' : 'warn');
  setTag('tagSmb', sOn ? 'on' : svcState('smb') === 'error' ? '!' : '', sOn ? 'hot' : 'warn');
  setTag('tagNfs', status.nfs ? 'on' : svcState('nfs') === 'error' ? '!' : '', status.nfs ? 'hot' : 'warn');
  setTag('tagIscsi', status.iscsi ? 'on' : svcState('iscsi') === 'error' ? '!' : '', status.iscsi ? 'hot' : 'warn');
  setTag('tagStatus', serviceList().some((s) => s.state === 'error') ? '!' : '', 'warn');
  setTag('tagDisks', (status.disks || []).length ? 'on' : '', 'hot', String((status.disks || []).length));
  $('tagSettings').hidden = !status.error;

  const banner = $('banner');
  const msg = status.error || fetchError;
  banner.hidden = !msg;
  banner.replaceChildren(...(msg ? [ico('alert'), h('div', {}, msg)] : []));
}

// ---------- overview ----------
function spark() {
  const d = totalHist, w = 100, hh = 34, max = Math.max(1, ...d);
  if (d.length < 2) return null;
  const pts = d.map((v, i) => [(i / (d.length - 1)) * w, hh - 3 - (v / max) * (hh - 8)]);
  const line = pts.map((p) => p[0].toFixed(1) + ',' + p[1].toFixed(1)).join(' ');
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('class', 'spark'); svg.setAttribute('viewBox', `0 0 ${w} ${hh}`); svg.setAttribute('preserveAspectRatio', 'none');
  const path = document.createElementNS(NS, 'path');
  path.setAttribute('d', `M0,${hh} L${line.replace(/ /g, ' L')} L${w},${hh} Z`);
  const pl = document.createElementNS(NS, 'polyline');
  pl.setAttribute('points', line); pl.setAttribute('vector-effect', 'non-scaling-stroke');
  svg.append(path, pl);
  return svg;
}

function tile(k, v, s, cls, extra) {
  return h('div', { class: 'tile ' + (cls || '') }, h('div', { class: 'k' }, k), h('div', { class: 'v' }, v), h('div', { class: 's' }, s), extra);
}

function liveRow(c) {
  const t = c.transfer, sp = speed[ckey(c)], now = currentStage(c);
  return h('a', { class: 'crow', href: '#/computers/' + encodeURIComponent(ckey(c)) },
    avatar(c),
    h('div', { class: 'grow' },
      h('div', { class: 'nm' }, c.ip || c.mac || 'Computer', c.image ? h('span', { class: 'sub' }, '  ·  ' + c.image) : null),
      h('div', { class: 'sb' }, stageText(now.name),
        t && t.size > 0 ? '  ·  ' + pctOf(t) + '%' + (sp && sp.rate > 1024 ? '  ·  ' + fmtRate(sp.rate) : '') + (eta(c) ? '  ·  ' + eta(c) + ' left' : '') : ''),
      meter(c)),
    statePill(c));
}

function renderWizard() {
  const nb = bootTargetByID(status.nextBoot);
  const bootable = images.filter((i) => i.mode !== 'none');
  const seen = clients.length, active = clients.filter((c) => clientState(c) !== 'idle').length;
  const done = [!!status.running, !!nb || (images.length > 0 && seen > 0), seen > 0];
  const cur = status.running ? (images.length ? (seen ? 3 : 2) : 2) : 0;
  const step = (n, title, state, ...body) => h('li', { class: 'ws ' + state }, h('span', { class: 'wn' }, state === 'done' ? '\u2713' : String(n)),
    h('div', { class: 'wb' }, h('div', { class: 'wt' }, title), ...body));
  const st = (i) => (done[i] && i !== 1) || (i === 1 && images.length && (nb || seen)) ? 'done' : (i === Math.min(cur, 2) ? 'now' : '');
  const ips = (status.ips || []).join(', ');
  const s1 = step(1, status.running ? 'Server is on' : 'Turn the server on', st(0),
    h('div', { class: 'wrow' }, h('span', { class: 'sub' }, status.running ? 'Listening on ' + (ips || 'no connection') : 'Other computers can only boot while it is on.'),
      h('button', { class: 'btn sm ' + (status.running ? 'ghost' : ''), type: 'button', onclick: () => $('power').click() }, status.running ? 'Turn off' : 'Turn on')));
  const pick = bootable.slice(0, 5);
  const s2 = step(2, 'Choose what to boot', st(1),
    nb ? h('div', { class: 'wrow' }, h('span', {}, 'Next computer starts ', h('b', {}, nb.name)), h('button', { class: 'btn ghost sm', type: 'button', onclick: clearNextBoot }, 'Cancel'))
      : h('p', { class: 'sub' }, images.length ? 'Pick one to skip the menu, or leave it and each computer picks from the boot menu.' : 'Add an ISO first.'),
    pick.length ? table('minmax(0,1fr) 210px 80px auto', ['Image', 'Kind', 'Size', ''], pick.map((im) => [
      h('b', {}, im.name), KIND[im.mode] || '', fmtSize(im.size),
      h('button', { class: 'btn sm ' + (nb && nb.id === im.id ? 'on' : 'ghost'), type: 'button', onclick: () => setNextBoot(im) }, nb && nb.id === im.id ? 'Selected' : 'Boot next')])) : null,
    h('div', { class: 'wrow' }, h('a', { class: 'link small', href: '#/images' }, images.length > 5 ? 'See all ' + images.length + ' images' : 'Manage images'),
      h('a', { class: 'btn ghost sm', href: '#/images' }, 'Add ISO')));
  const s3 = step(3, active ? active + ' computer' + (active > 1 ? 's' : '') + ' booting' : 'Boot the computer', st(2),
    h('p', { class: 'sub' }, seen ? seen + ' seen so far. ' : '', 'Start it from its network, usually F12 or F8 at power-on. Your router is left alone.'));
  $('wiz').replaceChildren(s1, s2, s3);
}

function renderOverview() {
  const active = clients.filter((c) => clientState(c) !== 'idle');
  const busy = clients.filter((c) => clientState(c) === 'busy');
  const total = totalHist[totalHist.length - 1] || 0;
  const ready = images.filter((i) => ['linux', 'wimboot', 'winnt32', 'memdisk', 'sanboot'].includes(i.mode)).length;

  renderWizard();

  // live list or getting-started steps
  const live = clients.filter((c) => clientState(c) !== 'idle').sort((x, y) => (clientState(x) === 'busy' ? 0 : 1) - (clientState(y) === 'busy' ? 0 : 1));
  $('liveCount').textContent = live.length;
  if (live.length) {
    $('liveList').replaceChildren(...live.map(liveRow));
  } else {
    $('liveList').replaceChildren(h('p', { class: 'sub' }, clients.length ? 'No computer is active at the moment. ' + clients.length + ' seen earlier. Open Computers to see them.' : 'Nothing yet. Follow the steps above.'));
  }

  // feed
  const feed = buildFeed().slice(0, 7);
  $('recentFeed').replaceChildren(...(feed.length ? feed.map(evNode) : [h('p', { class: 'sub' }, 'Events appear here as they happen.')]));
}

// The strip across the top of every page: the server and each service as a lamp.
function renderLamps() {
  const bar = $('lampbar');
  if (!bar) return;
  const hrefFor = (id) => ({ smb: '#/smb', nfs: '#/nfs', iscsi: '#/iscsi', dhcp: '#/dhcp', http: '#/http', agent: '#/computers' }[id] || '#/status');
  const lamp = (s) => h('a', { class: 'lamp ' + (s.state === 'on' ? 'on' : s.state === 'error' ? 'bad' : s.state === 'idle' ? 'idle' : 'off'), href: hrefFor(s.id),
    title: s.name + ': ' + svcStateText(s) + (s.summary ? '. ' + s.summary : '') }, h('span', { class: 'led' }), s.name);
  const ips = (status.ips || []).join(', ');
  const nb = bootTargetByID(status.nextBoot);
  bar.replaceChildren(
    h('div', { class: 'lampstate ' + (status.running ? 'on' : 'off') },
      h('b', {}, status.running ? 'Server on' : 'Server off'),
      h('span', { class: 'sub' + (status.running ? ' mono' : '') }, status.running ? (ips || 'no network found') : '')),
    h('div', { class: 'lamps' }, ...serviceList().filter((s) => s.state !== 'disabled' || ['smb', 'nfs', 'iscsi'].includes(s.id)).map(lamp)),
    ...(nb ? [h('div', { class: 'lampnext', title: 'The next computer that network boots starts this image' }, 'Next boot: ', h('b', {}, nb.name))] : []));
}

// ---------- computers ----------
let selectedKey = '';
function renderComputers() {
  const q = $('cSearch').value.trim().toLowerCase();
  const order = { busy: 0, live: 1, idle: 2 };
  const list = clients.slice().sort((a, b) => order[clientState(a)] - order[clientState(b)] || Date.parse(b.seen) - Date.parse(a.seen))
    .filter((c) => !q || [c.ip, c.mac, c.image, c.arch].filter(Boolean).join(' ').toLowerCase().includes(q));

  let key = routeParts[1] ? decodeURIComponent(routeParts[1]) : '';
  const hasRoute = !!key && clients.some((c) => ckey(c) === key);
  if (!hasRoute) key = innerWidth > 980 && list[0] ? ckey(list[0]) : '';
  selectedKey = key;
  $('split').classList.toggle('detail', hasRoute);

  $('clist').replaceChildren(...(list.length ? list.map((c) => {
    const now = currentStage(c), t = c.transfer;
    return h('a', { class: 'crow' + (ckey(c) === key ? ' sel' : ''), href: '#/computers/' + encodeURIComponent(ckey(c)) },
      avatar(c),
      h('div', { class: 'grow' },
        h('div', { class: 'nm' }, c.ip || c.mac || 'Computer'),
        h('div', { class: 'sb' }, stageText(now.name) + (t && t.size > 0 ? ' · ' + pctOf(t) + '%' : '')),
        meter(c)),
      clientState(c) === 'idle' ? h('span', { class: 'faint small' }, ago(c.seen)) : statePill(c));
  }) : [clients.length ? h('p', { class: 'sub pad' }, 'No computer matches that search.')
    : emptyBox('monitor', 'No computers yet', 'Start the server, then boot a computer from its network (usually F12 at power-on).')]));

  const c = clients.find((x) => ckey(x) === key);
  $('cdetail').replaceChildren(c ? clientDetail(c) : emptyBox('monitor', clients.length ? 'Pick a computer' : 'Nothing to show yet', clients.length ? 'Choose one from the list to see everything about it.' : 'Computers show up here the moment they ask this server for a boot menu.'));
}

function clientDetail(c) {
  const st = clientState(c), stages = stagesOf(c), now = currentStage(c), ph = phaseOf(now.name);
  const im = imageByName(c.image);
  const sp = speed[ckey(c)], t = c.transfer;
  const attachedDisks = (status.disks || []).filter((disk) => disk.attached);
  const diskSelect = h('select', { disabled: !isMAC(c.mac) }, [
    h('option', { value: '' }, 'No assigned disk'),
    ...attachedDisks.map((disk) => h('option', { value: disk.id }, disk.name)),
  ]);
  diskSelect.value = c.assignedDisk || '';

  const stepper = h('div', { class: 'stepper' }, PHASES.map((p, i) => h('div', { class: 'st' + (i < ph || (i === ph && st === 'idle') ? ' done' : i === ph ? ' now' : '') }, p)));

  const xfer = t ? h('div', { class: 'xfer' },
    h('div', { class: 'row1' }, h('span', { class: 'fname mono' }, cleanFile(t)), h('b', { class: 'num' }, t.size > 0 ? pctOf(t) + '%' : '')),
    meter(c),
    h('div', { class: 'nums' },
      h('span', {}, 'Sent ', h('b', {}, fmtSize(t.bytes)), t.size > 0 ? ' of ' + fmtSize(t.size) : ''),
      sp && sp.rate > 1024 ? h('span', {}, 'Speed ', h('b', {}, fmtRate(sp.rate))) : null,
      eta(c) ? h('span', {}, 'Time left ', h('b', {}, eta(c))) : null,
      t.files > 1 ? h('span', {}, h('b', {}, String(t.files)), ' files') : null)) : null;

  const fw = c.arch ? c.arch : '–';
  const kv = [
    ['IP address', c.ip ? h('span', { class: 'mono' }, c.ip) : '–'],
    ['MAC address', c.mac ? h('span', { class: 'mono' }, c.mac) : '–'],
    ['Firmware', fw],
    ['Booting', im ? h('a', { class: 'link', href: '#/images' }, im.name) : c.image || 'Not chosen yet'],
    ['Last seen', h('span', {}, ago(c.seen), h('span', { class: 'sub' }, '  ·  ' + clock(c.seen)))],
    ['Helper', c.agent ? (c.os === 'linux' ? 'Linux live helper connected' : 'Windows PE helper connected') : 'Not connected'],
    ['Screen', c.screenW && c.screenH ? c.screenW + ' × ' + c.screenH : '–'],
    ['Reads files from', im ? transport(im).label : '–'],
  ];

  const tl = h('ol', { class: 'tl' }, stages.map((s, i) => {
    const last = i === stages.length - 1;
    const next = last ? null : Date.parse(stages[i + 1].at);
    const d = last ? (st === 'idle' ? '' : 'for ' + dur((Date.now() - Date.parse(s.at)) / 1000)) : dur((next - Date.parse(s.at)) / 1000);
    return h('li', { class: last && st !== 'idle' ? 'now' : 'past' },
      h('span', { class: 'pt' }), h('span', { class: 'tx' }, stageText(s.name)),
      h('span', { class: 'tm' }, clock(s.at), d ? h('span', { class: 'du' }, d) : null));
  }).reverse());

  const capNext = c.nextBoot && c.nextBoot.startsWith('capture:') ? imageByID(c.nextBoot.slice(8)) : null;
  const asg = c.assigned ? bootTargetByID(c.assigned) : null, nb = capNext ? { name: 'capture mode, using ' + capNext.name } : c.nextBoot ? bootTargetByID(c.nextBoot) : null;

  return h('div', { class: 'stack' },
    h('a', { class: 'btn ghost sm backlink', href: '#/computers' }, ico('back', 'sm'), 'All computers'),
    h('div', { class: 'card' },
      h('div', { class: 'dhead' }, avatar(c, true),
        h('div', { class: 'grow' }, h('h2', {}, c.ip || c.mac || 'Computer'), h('div', { class: 'sub' }, c.image ? 'Booting ' + c.image : 'Has not picked an image yet')),
        statePill(c),
        h('div', { class: 'dactions' },
          isMAC(c.mac) ? h('button', { class: 'btn ghost sm', type: 'button', onclick: () => openBoot(c) }, 'Boot…') : null,
          c.agent ? h('button', { class: 'btn sm', type: 'button', onclick: () => openScreen(c) }, ico('screen', 'sm'), 'Remote screen') : null)),
      h('div', { class: 'nowline' }, h('span', { class: 'big' }, stageText(now.name)), h('span', { class: 'sub' }, st === 'idle' ? 'Last activity ' + ago(now.at) : 'Since ' + clock(now.at))),
      stepper, xfer),
    c.capture ? capturePanel(c) : null,
    h('div', { class: 'card' }, h('div', { class: 'cardhead' }, h('h2', {}, 'Details')),
      h('dl', { class: 'kv' }, kv.map(([k, v]) => h('div', {}, h('dt', {}, k), h('dd', {}, v))))),
    h('div', { class: 'card' }, h('div', { class: 'cardhead' }, h('h2', {}, 'Boot choice')),
      asg ? h('p', {}, 'Always starts ', h('b', {}, asg.name), '.  ', h('button', { class: 'link', type: 'button', onclick: () => forgetClient(c) }, 'Forget'))
        : h('p', { class: 'sub' }, 'No remembered image. This computer shows the boot menu.'),
      nb ? h('p', {}, 'Next boot only: ', h('b', {}, nb.name)) : null),
      h('div', { class: 'card' }, h('div', { class: 'cardhead' }, h('h2', {}, 'Assigned iSCSI disk')),
        h('p', { class: 'sub' }, 'An assigned disk is the default SAN boot target for this computer. Use Boot… to start a Windows, Fedora or Rocky/AlmaLinux installer: Bootbeam attaches the disk, and the installer can install to it. The installed system needs Bootbeam running and a wired connection.'),
        h('div', { class: 'dactions' },
          h('label', { class: 'field' }, 'Disk', diskSelect),
          h('button', { class: 'btn ghost sm', type: 'button', disabled: !isMAC(c.mac), onclick: async () => {
            try {
              await post('/api/disk-assignment', { mac: c.mac, diskId: diskSelect.value });
              toast(diskSelect.value ? 'iSCSI disk assigned to this computer' : 'iSCSI disk assignment cleared');
              refresh();
            } catch (err) { toast(err.message, true); }
          } }, 'Save assignment')),
        h('p', { class: 'hint' }, 'Assignment is keyed by MAC and uses a persistent per-computer writable overlay. iSCSI has no authentication, so this is not an access-control boundary; use a trusted network.')),
    h('div', { class: 'card' }, h('div', { class: 'cardhead' }, h('h2', {}, 'Timeline'), h('span', { class: 'count' }, stages.length)), tl));
}

// ---------- capture ----------
const capDraft = {};
function capturePanel(c) {
  const cap = c.capture, run = cap.capture, key = c.mac;
  const d = capDraft[key] || (capDraft[key] = { disk: '', name: '' });
  const busy = run && (run.state === 'starting' || run.state === 'running');
  const disks = cap.disks || [];
  if (d.disk === '' && disks.length) d.disk = String(disks[0].n);
  const sel = h('select', { disabled: busy, onchange: (e) => { d.disk = e.target.value; } },
    disks.map((k) => h('option', { value: String(k.n) }, 'Disk ' + k.n + ' · ' + fmtSize(k.size) + (k.model ? ' · ' + k.model : '') + (k.bus ? ' (' + k.bus + ')' : ''))));
  sel.value = d.disk;
  const name = h('input', { type: 'text', maxlength: 80, placeholder: 'For example: Office PC base image', value: d.name, disabled: busy, oninput: (e) => { d.name = e.target.value; } });
  const go = h('button', { class: 'btn', type: 'button', disabled: busy || !disks.length, onclick: async () => {
    try {
      await post('/api/clients/' + encodeURIComponent(c.mac) + '/command', { type: 'capture', amount: Number(d.disk), text: d.name });
      toast('Capture started');
      refresh();
    } catch (err) { toast(err.message, true); }
  } }, 'Capture disk');
  const out = [];
  if (run && run.size > 0 && (busy || run.state === 'done')) {
    const pct = Math.min(100, Math.round(run.done * 100 / run.size));
    out.push(h('div', { class: 'xfer' },
      h('div', { class: 'row1' }, h('span', { class: 'fname' }, run.name), h('b', { class: 'num' }, pct + '%')),
      h('div', { class: 'meter' + (run.state === 'running' ? ' busy' : '') }, h('i', { style: 'width:' + pct + '%' })),
      h('div', { class: 'nums' },
        h('span', {}, 'Read ', h('b', {}, fmtSize(run.done)), ' of ', fmtSize(run.size)),
        h('span', {}, 'Sent ', h('b', {}, fmtSize(run.sent)), ' (blank areas are skipped)'))));
  }
  if (run && run.state === 'starting') out.push(h('p', { class: 'sub' }, 'Waiting for the computer to start reading…'));
  if (run && run.state === 'done') out.push(h('p', {}, 'Saved as the disk ', h('b', {}, run.name), '. ', h('a', { class: 'link', href: '#/images' }, 'Open Disks')));
  if (run && run.state === 'failed') out.push(h('div', { class: 'note warn' }, ico('alert', 'sm'), ' Capture failed: ' + (run.msg || 'unknown error')));
  if (busy) out.push(h('div', { class: 'dactions' }, h('button', { class: 'btn ghost sm', type: 'button', onclick: async () => {
    try { await post('/api/clients/' + encodeURIComponent(c.mac) + '/command', { type: 'capture-cancel' }); toast('Cancelling…'); } catch (err) { toast(err.message, true); }
  } }, 'Cancel capture')));
  return h('div', { class: 'card' }, h('div', { class: 'cardhead' }, h('h2', {}, 'Capture this computer\'s disk')),
    h('p', { class: 'sub' }, 'Copies the whole disk to a new virtual disk on this server. Nothing on this computer is changed. Other computers can then start from the copy over iSCSI.'),
    disks.length ? null : h('p', { class: 'sub' }, 'No disks were found. Windows PE may need a storage driver: add it on the Drivers page and boot capture mode again.'),
    h('div', { class: 'dactions' },
      h('label', { class: 'field' }, 'Disk to copy', sel),
      h('label', { class: 'field grow' }, 'Name of the new disk', name), go),
    ...out,
    h('p', { class: 'hint' }, 'Shut Windows down fully before capturing it (not hibernate or fast startup), and turn off BitLocker. The copy boots on the same kind of hardware; for different hardware, generalize the system with Sysprep first. The server needs free space for the whole disk size.'));
}

// ---------- images ----------
const KIND = { linux: 'Linux', wimboot: 'Windows installer', winnt32: 'Windows 2000/XP/2003 Setup', memdisk: 'Windows 2000/XP/2003 Setup from RAM', sanboot: 'Boots the ISO directly', none: 'Unsupported' };
let dragImageId = '', imageOrderSaving = false;

function imageKind(im) {
  if (im.mode === 'wimboot') return 'windows';
  if (im.mode === 'winnt32' || im.mode === 'memdisk') return 'xp';
  if (im.mode === 'linux') return 'linux';
  return 'other';
}
// The system family shown in the Variant column.
// Shown as "base system (how it boots)". The keys are the server's names, which
// stay as they are because saved images and the boot code use them.
const VARIANTS = {
  'Ubuntu / Mint': 'Ubuntu (casper)',
  'Debian Live / Kali': 'Debian (live-boot)',
  'Debian installer': 'Debian (installer)',
  'Fedora Live': 'Fedora (dracut)',
  'Fedora / RHEL family installer': 'Fedora (Anaconda)',
  'openSUSE Live': 'openSUSE (KIWI)',
  'openSUSE installer': 'openSUSE (YaST)',
  'Arch Linux': 'Arch (archiso)',
  'Arch-based live (Miso)': 'Arch (miso)',
  'ArchBang': 'ArchBang (archiso)',
  'MX Linux / antiX': 'MX Linux (antiX)',
  'NixOS': 'NixOS (systemd)',
  'Alpine Linux': 'Alpine (modloop)',
  'Puppy Linux': 'Puppy (initrd.gz)',
  'Slax': 'Slax (Live Kit)',
  'Proxmox VE': 'Proxmox VE (installer)',
};
function imageVariant(im) {
  const name = im.autoName || im.name || '';
  if (im.mode === 'wimboot') {
    const m = /windows (server \d{4}|vista|\d+(?:\.\d+)?)/i.exec(name);
    return 'Windows ' + (m ? m[1].replace(/^[a-z]/, (c) => c.toUpperCase()) + ' ' : '') + '(wimboot)';
  }
  if (im.mode === 'winnt32' || im.mode === 'memdisk') {
    const m = name.match(/\b(2000|XP|2003)\b/gi) || [];
    return 'Windows ' + (m.length === 1 ? m[0].toUpperCase() + ' ' : '') + '(winnt32)';
  }
  // openSUSE Leap 16 boots with the Fedora Live recipe.
  if (im.distro === 'Fedora Live' && /leap/i.test(name)) return 'openSUSE Leap (dracut)';
  return im.distro && im.distro !== 'Unrecognized' ? VARIANTS[im.distro] || im.distro : '';
}
function imageSourceKind(im) {
  const kind = transport(im).kind;
  return kind === 'smb-off' ? 'smb' : kind === 'nfs-off' ? 'nfs' : kind;
}
const imgF = { type: '', sort: 'menu' };
const openImages = new Set(); // image cards whose settings are open
const imageArch = (im) => im.arch === 'x86' || im.arch === 'amd64' || im.arch === 'arm64' ? im.arch : '';
const imageUsing = (im) => clients.filter((c) => c.image === im.name && clientState(c) !== 'idle').length;
const imageAuto = (im) => !!((im.unattend && im.unattend.on) || (im.linuxAuto && im.linuxAuto.on));
const imageNeedsAttention = (im) => im.mode === 'none' || im.mode === 'sanboot' || ['smb-off', 'nfs-off', 'none'].includes(transport(im).kind)
  || !!(status.secureBoot && im.sbOk === false);
function imgFilterValues() {
  return { q: ($('imgSearch').value || '').trim().toLowerCase(), type: imgF.type, arch: $('imgArch').value, source: $('imgSource').value, state: $('imgState').value };
}
function imgMatches(im, f, skipType) {
  if (!skipType && f.type) {
    const k = imageKind(im);
    if (f.type === 'windows' ? (k !== 'windows' && k !== 'xp') : k !== f.type) return false;
  }
  if (f.arch && imageArch(im) !== f.arch) return false;
  if (f.source && imageSourceKind(im) !== f.source) return false;
  if (f.state === 'use' && !imageUsing(im)) return false;
  if (f.state === 'auto' && !imageAuto(im)) return false;
  if (f.state === 'attention' && !imageNeedsAttention(im)) return false;
  if (!f.q) return true;
  const text = [im.name, im.distro, imageVariant(im), KIND[im.mode], im.arch, im.note, im.share, transport(im).label, im.id].filter(Boolean).join(' ').toLowerCase();
  return text.includes(f.q);
}
function filteredImages() {
  const f = imgFilterValues();
  const list = images.filter((im) => imgMatches(im, f));
  if (imgF.sort === 'name') list.sort((a, b) => a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: 'base' }));
  else if (imgF.sort === 'size') list.sort((a, b) => (b.size || 0) - (a.size || 0));
  return list;
}
function dropAfter(e, el) {
  const r = el.getBoundingClientRect();
  return e.clientY > r.top + r.height / 2;
}
function applyVisibleOrder(visibleIDs) {
  const byID = new Map(images.map((im) => [im.id, im]));
  const wanted = new Set(visibleIDs);
  const slots = [];
  images.forEach((im, i) => { if (wanted.has(im.id)) slots.push(i); });
  if (slots.length !== visibleIDs.length) return;
  const next = images.slice();
  slots.forEach((slot, i) => { next[slot] = byID.get(visibleIDs[i]); });
  saveImageOrder(next);
}
function reorderVisibleImages(dragID, targetID, after) {
  if (dragID === targetID) return;
  const visible = filteredImages().map((im) => im.id);
  if (!visible.includes(dragID) || !visible.includes(targetID)) return;
  const next = visible.filter((id) => id !== dragID);
  const at = next.indexOf(targetID);
  next.splice(at + (after ? 1 : 0), 0, dragID);
  applyVisibleOrder(next);
}
function moveImage(id, delta) {
  const visible = filteredImages().map((im) => im.id);
  const at = visible.indexOf(id), to = at + delta;
  if (at < 0 || to < 0 || to >= visible.length) return;
  [visible[at], visible[to]] = [visible[to], visible[at]];
  applyVisibleOrder(visible);
}
async function saveImageOrder(next) {
  if (imageOrderSaving) return;
  imageOrderSaving = true;
  const previous = images;
  images = next;
  renderImages();
  try {
    await post('/api/images/order', { ids: next.map((im) => im.id) });
    toast('Boot menu order updated');
  } catch (err) {
    images = previous;
    renderImages();
    toast(err.message, true);
  } finally {
    imageOrderSaving = false;
  }
}

const LINUX_METHOD_LABEL = { autoinstall: 'Ubuntu autoinstall', 'cloud-init': 'cloud-init', preseed: 'Debian preseed', kickstart: 'Kickstart' };
function linuxAutoMethod(im) {
  const la = im.linuxAuto || {}, m = (la.method || '').trim().toLowerCase();
  if (m && m !== 'auto') return m;
  const hint = [im.distro, im.autoName || im.name, im.kernel, im.args].join(' ').toLowerCase();
  if (im.kernel === 'casper/vmlinuz' || hint.includes('ubuntu') || hint.includes('mint')) return 'autoinstall';
  if ((im.args || '').includes('inst.repo=') || (hint.includes('installer') && (hint.includes('fedora') || hint.includes('rhel') || hint.includes('red hat') || hint.includes('centos') || hint.includes('alma') || hint.includes('rocky') || hint.includes('oracle linux')))) return 'kickstart';
  if (hint.includes('debian installer')) return 'preseed';
  return 'cloud-init';
}

function imageCard(im, pos, count, canOrder = true) {
  const win = im.mode === 'wimboot', xp = im.mode === 'winnt32', lin = im.mode === 'linux', setup = win || xp, u = im.unattend || null, la = im.linuxAuto || null, tr = transport(im);
  const using = imageUsing(im), variant = imageVariant(im);
  const isOpen = openImages.has(im.id);
  const modeBadge = im.mode === 'linux' ? null : win ? null : xp ? null : im.mode === 'memdisk' ? ['warn', 'Loads into RAM'] : im.mode === 'sanboot' ? (im.loadRam ? ['warn', 'Loads into RAM'] : ['warn', 'Experimental']) : ['bad', 'Not supported'];
  // With the server off, a missing share is not a fault yet, so it is not red.
  const trTone = { smb: 'info', nfs: 'info', ram: 'warn', direct: 'warn', 'smb-off': status.running ? 'bad' : '', 'nfs-off': status.running ? 'bad' : '', none: 'bad' }[tr.kind];
  const bitsText = im.arch === 'x86' ? '32-bit' : im.arch === 'amd64' ? '64-bit' : im.arch === 'arm64' ? 'ARM64' : null;
  const handle = h('span', {
    class: 'iconbtn imghandle', draggable: 'true', title: 'Drag to reorder in the boot menu', 'aria-hidden': 'true',
    ondragstart: (e) => {
      dragImageId = im.id;
      if (e.dataTransfer) {
        e.dataTransfer.effectAllowed = 'move';
        try { e.dataTransfer.setData('text/plain', im.id); } catch (_) { /* some browsers restrict custom drag data */ }
        try { e.dataTransfer.setDragImage(card, 24, 24); } catch (_) { /* optional */ }
      }
      e.stopPropagation();
      setTimeout(() => card.classList.add('dragging'), 0);
    },
    ondragend: () => {
      dragImageId = '';
      document.querySelectorAll('.img.dragging, .img.drop-before, .img.drop-after').forEach((el) => el.classList.remove('dragging', 'drop-before', 'drop-after'));
    },
  }, ico('menu'));
  const autoOn = win ? !!(u && u.on) : lin ? !!(la && la.on) : false;
  const autoText = win && u && u.on
    ? [u.version === '7' ? 'Windows 7' : 'Windows 10/11', u.computer, u.user && 'user ' + u.user, u.wipe && 'wipes disk 0'].filter(Boolean).join(', ')
    : lin && la && la.on ? [LINUX_METHOD_LABEL[linuxAutoMethod(im)] || linuxAutoMethod(im), la.hostname, la.user && 'user ' + la.user, la.shutdown === 'poweroff' && 'powers off'].filter(Boolean).join(', ') : '';
  const check = (label, title, checked, onchange) => h('label', { class: 'check', title },
    h('input', { type: 'checkbox', checked, onchange }), label);
  const patchBox = (body, onText, offText) => async (e) => {
    try { await patch('/api/images/' + im.id, body(e.target.checked)); if (onText) toast(e.target.checked ? onText : offText); } catch (err) { toast(err.message, true); }
    refresh();
  };
  const setRow = (label, ...kids) => [h('div', { class: 'setitem' + (label === 'Reads files from' ? ' full' : '') }, h('dt', {}, label), h('dd', {}, ...kids))];
  const settings = [];
  if (im.mode !== 'none') {
    settings.push(...setRow('Reads files from',
      h('span', { class: 'pill ' + (trTone || '') }, tr.label), h('span', { class: 'sub' }, tr.detail),
      setup ? h('button', { class: 'link', type: 'button', onclick: () => editShare(im) }, im.share ? 'Change share' : 'Use another share') : null));
  }
  if (setup) settings.push(...setRow('Windows PE', pePicker(im, true) || h('span', { class: 'sub' }, 'This image\u2019s own')));
  if (win || (lin && !im.pve && !NO_AUTO.includes(im.distro))) {
    settings.push(...setRow('Automatic install',
      h('button', { class: 'btn sm ' + (autoOn ? 'on' : 'ghost'), type: 'button', onclick: () => openInstall(im) }, autoOn ? 'On, change' : 'Set up'),
      autoText ? h('span', { class: 'sub' }, autoText) : null));
  }
  const opts = [];
  if (setup) opts.push(check('Use drivers', xp ? 'Add the driver folders chosen on the Drivers page to the Windows PE that runs winnt32. They are loaded into Windows PE only, not into the Windows 2000/XP/2003 installation itself.' : 'Add the driver folders chosen on the Drivers page to Windows PE and to the installed Windows.', !!im.drivers, patchBox((c) => ({ drivers: c }), 'Drivers will be used', 'Drivers turned off')));
  if (xp && ((im.arch || 'x86') === 'x86' || im.arch === 'amd64')) opts.push(check('Load the ISO\u2019s own drivers', 'Before Windows PE starts the network, unpack the network and storage drivers included on this Windows 2000/XP/2003 ISO into Windows PE and try them with drvload. The server packs them into a small cabinet that starts with Windows PE, so it works even when Windows PE has no working network driver. They stay in Windows PE only and are not installed into Windows. On 64-bit media, Windows PE loads only signed 64-bit drivers. Experimental.', !!im.xpDrivers, patchBox((c) => ({ xpDrivers: c }), 'ISO drivers will be tried in Windows PE', 'ISO drivers turned off')));
  if (win && /^windows 11/i.test(im.autoName || im.name)) opts.push(check('Bypass Windows 11 checks', 'Let Windows 11 Setup continue on a computer without TPM 2.0 or Secure Boot, or with too little memory, an unsupported processor or a small disk. Works for new installs, with or without Automatic install. Microsoft does not support Windows 11 on such computers.', !!im.bypassChecks, patchBox((c) => ({ bypassChecks: c }), 'Windows 11 checks will be skipped', 'Windows 11 checks are back on')));
  if (im.mode === 'sanboot' && !im.folder) opts.push(check('Load ISO into RAM', 'Download the whole ISO into RAM and start it with Syslinux memdisk instead of attaching it as a virtual disc. Needs about the ISO size in memory. BIOS only; not available with Secure Boot.', !!im.loadRam, patchBox((c) => ({ loadRam: c }), 'The ISO will be loaded into RAM', 'The ISO will be attached directly')));
  if (im.distro === 'Puppy Linux') opts.push(check('Copy to RAM', 'With enough memory, Puppy copies its files (about 1 GB) into RAM while it starts, and then runs without the network. Turn this off to start sooner and use less memory; Bootbeam must then stay on while Puppy runs.', !im.noRamCopy, patchBox((c) => ({ noRamCopy: !c }))));
  if (im.hookOk) opts.push(check('Copy ISO into RAM', 'Download the whole ISO into RAM first, instead of reading it over the network share.', !!im.hook && !im.useNfs, patchBox((c) => ({ hook: c }))));
  if (im.kernel === 'casper/vmlinuz' && im.nfsArgs) opts.push(check('Use NFS instead of SMB', 'Read the live system from Bootbeam\u2019s NFS export instead of SMB.', !!im.useNfs, patchBox((c) => ({ useNfs: c }))));
  if (opts.length) settings.push(...setRow('Options', ...opts));
  const card = h('article', {
    class: 'img' + (isOpen ? ' open' : '') + (status.secureBoot && im.sbOk === false ? ' sbno' : ''), 'data-image': im.id,
    ondragover: (e) => {
      if (!dragImageId || dragImageId === im.id) return;
      e.preventDefault(); e.stopPropagation();
      if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
      const after = dropAfter(e, card);
      card.classList.toggle('drop-after', after);
      card.classList.toggle('drop-before', !after);
    },
    ondragleave: (e) => {
      if (!card.contains(e.relatedTarget)) card.classList.remove('drop-before', 'drop-after');
    },
    ondrop: (e) => {
      if (!dragImageId || dragImageId === im.id) return;
      e.preventDefault(); e.stopPropagation();
      const after = dropAfter(e, card), source = dragImageId;
      dragImageId = '';
      card.classList.remove('drop-before', 'drop-after');
      reorderVisibleImages(source, im.id, after);
    },
  },
    h('div', { class: 'imgrow' },
      canOrder ? h('div', { class: 'ordertools' }, handle,
        h('button', { class: 'iconbtn imgmove up', type: 'button', title: 'Move earlier in the boot menu', 'aria-label': 'Move ' + im.name + ' earlier', disabled: pos <= 0, onclick: () => moveImage(im.id, -1) }, ico('chev')),
        h('button', { class: 'iconbtn imgmove', type: 'button', title: 'Move later in the boot menu', 'aria-label': 'Move ' + im.name + ' later', disabled: pos >= count - 1, onclick: () => moveImage(im.id, 1) }, ico('chev'))) : h('div', { class: 'ordertools' }),
      h('div', { class: 'grow cname' },
        h('div', { class: 'itile ' + (setup ? 'win' : im.mode === 'linux' ? 'lin' : '') }, ico(setup ? 'win' : im.mode === 'linux' ? 'penguin' : 'disc')),
        h('div', { class: 'nmbox' }, h('div', { class: 'nm' }, im.name), variant ? h('div', { class: 'meta sub nmvariant' }, variant) : null)),
      h('div', { class: 'cell ckind', 'data-label': 'Kind' }, KIND[im.mode] || 'Unknown'),
      h('div', { class: 'cell', 'data-label': 'Variant' }, variant || '\u2013'),
      h('div', { class: 'cell', 'data-label': 'Bits' }, bitsText || '\u2013'),
      h('div', { class: 'cell num', 'data-label': 'Size' }, fmtSize(im.size)),
      h('div', { class: 'cell', 'data-label': 'Reads from' }, im.mode !== 'none' ? h('span', { class: 'pill ' + (trTone || ''), title: tr.detail }, tr.label) : '\u2013'),
      h('div', { class: 'chips' },
        using ? h('span', { class: 'pill accent' }, h('span', { class: 'dot pulse' }), using + ' in use') : null,
        modeBadge ? h('span', { class: 'pill ' + modeBadge[0] }, modeBadge[1]) : null,
        im.folder ? h('span', { class: 'pill', title: 'An unpacked folder on this computer, not an ISO file' }, 'Folder') : null,
        status.secureBoot && im.sbOk === false ? h('span', { class: 'pill bad', title: im.sbWhy || '' }, 'Not with Secure Boot') : null,
        autoOn ? h('span', { class: 'pill ok' }, 'Automatic install') : null),
      h('div', { class: 'imgact' },
        h('button', { class: 'btn ghost sm boot', type: 'button', onclick: () => setNextBoot(im), title: 'Start this on the next computer that boots from the network' }, ico('play', 'sm'), 'Boot next'),
        h('button', { class: 'btn ghost sm', type: 'button', 'aria-expanded': String(isOpen), 'aria-controls': 'imgset-' + im.id,
          onclick: () => { if (openImages.has(im.id)) openImages.delete(im.id); else openImages.add(im.id); card.classList.toggle('open'); const o = openImages.has(im.id); card.querySelector('.imgset').hidden = !o; card.querySelector('[aria-expanded]').setAttribute('aria-expanded', String(o)); } },
          'Settings', ico('chev', 'sm')))),
    h('div', { class: 'imgset', id: 'imgset-' + im.id, hidden: !isOpen },
      settings.length ? h('dl', { class: 'setgrid' }, ...settings) : null,
      h('div', { class: 'setfoot' },
        im.note ? h('p', { class: 'sub imgnote' }, im.note + (variant ? ' ' + variant + '.' : '')) : h('span'),
        h('div', { class: 'imgact' }, h('button', { class: 'btn ghost sm', type: 'button', onclick: () => editName(im) }, 'Rename'),
          h('button', { class: 'btn ghost sm danger-text', type: 'button', onclick: () => removeImage(im) }, ico('trash', 'sm'), 'Remove image')))));
  return card;
}

// Windows 2000/XP/2003 media have no Windows PE of their own: Setup is started
// by the Windows PE of another installer image. Let the operator pick which.
// Windows Vista and later media use their own Windows PE.
function pePicker(im, bare) {
  if (im.mode !== 'winnt32') return null;
  const want = im.arch || 'x86';
  const bits = want === 'x86' ? '32-bit' : '64-bit';
  const opts = images.filter((x) => x.mode === 'wimboot' && x.arch === want && (x.wim || []).length && x.id !== im.id);
  if (!opts.length) {
    return h('span', { class: 'sub ml-auto' },
      'No ' + bits + ' Windows PE yet: add a ' + bits + ' Windows 7 installer image (Windows Vista/7/8/8.1 also work) to provide Windows PE.');
  }
  // Put the recommended PE first; keep the rest in their menu order.
  const ordered = opts.slice().sort((a, b) => Number(b.id === im.peRec) - Number(a.id === im.peRec));
  const optNodes = ordered.map((x) => h('option', { value: x.id }, x.name + (x.id === im.peRec ? ' (recommended)' : '')));
  const missing = !!im.peImage && !opts.some((x) => x.id === im.peImage);
  if (missing) optNodes.unshift(h('option', { value: im.peImage, disabled: true }, 'Missing Windows PE (pick another)'));
  const sel = h('select', {
    title: 'Which Windows PE starts winnt32.exe for this media. Windows 7 PE works best for old hardware' + (want === 'x86' ? '; the 32-bit version can load many old 32-bit drivers.' : '.'),
    onchange: async (e) => {
      try { await patch('/api/images/' + im.id, { peImage: e.target.value }); toast('Windows PE changed'); } catch (err) { toast(err.message, true); }
      refresh();
    },
  }, optNodes);
  sel.value = im.pe || im.peImage || im.peRec || ordered[0].id;
  const chosen = opts.find((x) => x.id === sel.value);
  const win7 = opts.find((x) => /windows 7/i.test(x.autoName || x.name || ''));
  let hint = '';
  if (missing || im.peErr) hint = im.peErr || 'The saved Windows PE is no longer installed. Pick another one.';
  else if (chosen && /windows 10|windows 11/i.test(chosen.name || '')) hint = 'Windows 10/11 PE cannot run winnt32. Use a Windows 7 PE.';
  else if (!win7) hint = 'Add a ' + bits + ' Windows 7 installer image for the best results on old hardware and with older drivers.';
  else if (chosen && chosen.id !== win7.id) hint = 'Windows 7 PE is recommended for old hardware and older drivers.';
  return [
    h('label', { class: 'sub' + (bare ? '' : ' ml-auto') }, bare ? '' : 'Windows PE from: ', sel),
    hint ? h('div', { class: 'sub', style: 'flex-basis:100%' }, hint) : null,
  ];
}

async function removeImage(im) {
  if (!await ask('Remove ' + im.name + '?', im.folder ? 'The folder stays where it is; Bootbeam just forgets it.' : im.linked ? 'The ISO file stays where it is; Bootbeam just forgets it.' : 'The copy stored by Bootbeam will be deleted.', 'Remove', true)) return;
  try { await api('/api/images/' + im.id, { method: 'DELETE' }); toast('Removed'); } catch (e) { toast(e.message, true); }
  refresh();
}

function renderImages() {
  // Replacing the cards mid-drag would cancel the browser drag.
  if (dragImageId) return;
  const f = imgFilterValues();
  const filtering = !!(f.q || f.type || f.arch || f.source || f.state);
  const shown = filteredImages();
  $('imgClearFilters').hidden = !filtering;
  $('imgCount').textContent = images.length
    ? (filtering ? shown.length + ' of ' + images.length + ' images' : images.length + (images.length === 1 ? ' image' : ' images'))
    : '';
  const canOrder = imgF.sort === 'menu';
  $('imgOrderHint').hidden = shown.length < 2 || !canOrder;
  // kind chips, each with the count it would show under the other filters
  const kinds = [['', 'All'], ['windows', 'Windows'], ['linux', 'Linux'], ['other', 'Other']];
  $('imgChips').replaceChildren(...kinds.map(([k, label]) => {
    const n = images.filter((im) => imgMatches(im, Object.assign({}, f, { type: k }))).length;
    return h('button', { class: 'segbtn' + (imgF.type === k ? ' on' : ''), type: 'button', 'aria-pressed': String(imgF.type === k),
      onclick: () => { imgF.type = k; renderImages(); } }, label, h('span', { class: 'n' }, String(n)));
  }));
  const rows = uploads.map((u) => h('div', { class: 'upl' }, h('div', { class: 'nm' }, u.name),
    h('div', { class: 'meter busy' }, h('i', { style: 'width:' + u.pct + '%' })), h('div', { class: 'sub' }, u.text)));
  shown.forEach((im, pos) => rows.push(imageCard(im, pos, shown.length, canOrder)));
  if (!images.length && !uploads.length) rows.push(emptyBox('disc', 'No images yet', 'Drop an ISO above to get started.'));
  else if (!shown.length && !uploads.length) rows.push(emptyBox('search', 'No images match these filters', 'Change the search or filters to see the other images.'));
  const list = $('images');
  list.classList.toggle('imglist', shown.length > 0);
  if (shown.length) rows.unshift(h('div', { class: 'imghead imgrow', 'aria-hidden': 'true' }, h('div'), h('div', {}, 'Name'), h('div', { class: 'ckind' }, 'Kind'), h('div', {}, 'Variant'), h('div', {}, 'Bits'), h('div', { class: 'num' }, 'Size'), h('div', {}, 'Reads from'), h('div', {}, 'Status'), h('div')));
  list.replaceChildren(...rows);
}

$('imgSearch').addEventListener('input', renderImages);
['imgArch', 'imgSource', 'imgState'].forEach((id) => $(id).addEventListener('change', renderImages));
$('imgSort').addEventListener('change', () => { imgF.sort = $('imgSort').value; renderImages(); });
$('imgClearFilters').addEventListener('click', () => {
  $('imgSearch').value = '';
  imgF.type = '';
  ['imgArch', 'imgSource', 'imgState'].forEach((id) => { $(id).value = ''; });
  renderImages();
});

function editName(im) {
  const detected = im.autoName || im.name;
  $('renameInput').value = im.name;
  $('renameInput').placeholder = detected;
  $('renameHint').textContent = 'Shown here and in the boot menu. Leave empty to use the detected name: ' + detected;
  $('renameDialog').dataset.id = im.id;
  $('renameDialog').showModal();
  $('renameInput').select();
}
$('renameCancel').addEventListener('click', () => $('renameDialog').close());
$('renameForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    await patch('/api/images/' + $('renameDialog').dataset.id, { name: $('renameInput').value });
    toast('Image renamed');
    $('renameDialog').close();
  } catch (err) { toast(err.message, true); }
  refresh();
});

async function editShare(im) {
  $('shareImage').textContent = im.name;
  $('shareName').value = im.share || '';
  $('shareUser').value = im.shareUser || '';
  $('sharePass').value = '';
  $('shareHint').textContent = 'Leave the path empty to use ' + (status.winSMB ? 'Windows’ own file sharing (automatic).' : 'the share built into Bootbeam.');
  $('shareDialog').dataset.id = im.id;
  $('shareDialog').showModal();
}
$('shareCancel').addEventListener('click', () => $('shareDialog').close());
$('shareForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const im = imageByID($('shareDialog').dataset.id);
  if (!im) return;
  const body = { share: $('shareName').value.trim() };
  if (body.share) {
    body.shareUser = $('shareUser').value.trim();
    const p = $('sharePass').value;
    body.sharePass = p === '' ? (im.sharePass || '') : p;
  }
  try { await patch('/api/images/' + im.id, body); toast('Install share updated'); $('shareDialog').close(); } catch (err) { toast(err.message, true); }
  refresh();
});

// ---------- SMB / NFS ----------
function heroCard(st, icon, extra) {
  const badgeCls = st.tone === 'ok' ? '' : st.tone === 'warn' ? 'warn' : st.tone === 'bad' ? 'bad' : 'off';
  const card = h('div', { class: 'statuscard' },
    h('div', { class: 'badge ' + badgeCls }, ico(icon)),
    h('div', { class: 'grow' }, h('h2', {}, st.title),
      h('div', { class: 'statusline' }, h('span', { class: 'pill ' + (st.tone === 'off' ? '' : st.tone) }, h('span', { class: 'dot' }), st.pill)),
      h('p', { class: 'sub' }, st.text)));
  return extra ? [card, extra] : [card];
}

function table(cols, head, rows) {
  const style = '--cols:' + cols;
  return h('div', { class: 'table' },
    h('div', { class: 'tr th', style }, head.map((x) => h('div', {}, x))),
    rows.map((r) => h('div', { class: 'tr', style }, r.map((cell, i) => h('div', { 'data-label': i && head[i] ? head[i] : null }, cell)))));
}

function usersTable(list, empty) {
  if (!list.length) return h('p', { class: 'sub' }, empty);
  return table('1fr 1fr 1.2fr', ['Computer', 'Image', 'Doing'], list.map((c) => {
    const t = c.transfer;
    return [h('a', { class: 'link mono', href: '#/computers/' + encodeURIComponent(ckey(c)) }, c.ip || c.mac),
      c.image || '–',
      h('div', {}, stageText(currentStage(c).name), t && t.size > 0 ? h('div', { class: 'meter busy' }, h('i', { style: 'width:' + pctOf(t) + '%' })) : null)];
  }));
}

function renderSMB() {
  const st = smbState(), ip = serverIP();
  const list = images.filter((im) => transport(im).kind === 'smb');
  const addr = status.smb ? 'Address  \\\\' + ip + '\\<image id>   ·   port 445   ·   read-only' : null;
  $('smbHero').replaceChildren(...heroCard(st, 'folder', addr ? h('code', { class: 'code' }, addr) : null));

  $('smbShareCount').textContent = list.length;
  $('smbShares').replaceChildren(list.length
    ? table('1.3fr 1fr', ['Share', 'Image'], list.map((im) => {
      const share = im.share || (status.winSMB ? 'Bootbeam-' + im.id : '\\\\' + ip + '\\' + im.id);
      return [h('span', { class: 'mono' }, share, im.share ? h('span', { class: 'pill info inl' }, 'external') : null), im.name];
    }))
    : h('p', { class: 'sub' }, st.tone === 'ok' ? 'No image is using a share right now.' : 'No shares are being served.'));

  const names = new Set(list.map((i) => i.name));
  const users = clients.filter((c) => clientState(c) !== 'idle' && names.has(c.image));
  $('smbUserCount').textContent = users.length;
  $('smbUsers').replaceChildren(usersTable(users, 'No computer is using SMB right now.'));

  // Windows only controls
  const box = $('smbWin');
  box.hidden = !status.windows;
  if (status.windows) {
    const parts = [h('div', { class: 'cardhead' }, h('h2', {}, 'Windows file sharing'))];
    parts.push(h('label', { class: 'check big' },
      h('input', { type: 'checkbox', checked: !!status.winSMB, onchange: (e) => toggleWinSMB(e.target.checked) }),
      'Let Windows share the install files'));
    parts.push(h('p', { class: 'hint' }, 'Uses Windows’ own SMB server instead of the built-in one. Bootbeam mounts each Windows ISO, creates a read-only share and a local account for WinPE. Windows will ask for administrator approval when needed.'));
    if (status.winSMB && status.winSMBUser) parts.push(h('p', { class: 'hint' }, 'Account for WinPE: ', h('b', { class: 'mono' }, status.winSMBUser), ' (created and managed by Bootbeam).'));
    if (!status.smb && !status.winSMB && status.port445 === 'taken') {
      parts.push(h('div', { class: 'notice' }, ico('alert'), h('div', {}, 'Windows file sharing is using port 445. ',
        h('button', { class: 'link', type: 'button', onclick: freePort445 }, 'Free port 445 (stops Windows file sharing)'))));
    } else if (!status.smb && status.serverStopped) {
      parts.push(h('div', { class: 'notice info' }, ico('info'), h('div', {}, status.running ? 'Bootbeam stopped Windows file sharing to use port 445. ' : 'Port 445 is free. Turn the server on to use the built-in share. ',
        h('button', { class: 'link', type: 'button', onclick: restoreServerService }, 'Turn file sharing back on'))));
    }
    box.replaceChildren(...parts);
  }
}

function renderNFS() {
  const st = nfsState(), ip = serverIP();
  const addr = status.nfs ? 'Export  ' + ip + ':/<image id>   ·   NFSv3   ·   read-only   ·   ports 111, 20048, 2049' : null;
  $('nfsHero').replaceChildren(...heroCard(st, 'share', addr ? h('code', { class: 'code' }, addr) : null));

  const ex = images.filter((im) => im.mode === 'linux' && !im.hook && im.nfsArgs);
  $('nfsExportCount').textContent = ex.length;
  $('nfsExports').replaceChildren(ex.length
    ? table('1.3fr 1fr', ['Export', 'Image'], ex.map((im) => [h('span', { class: 'mono' }, ip + ':/' + im.id), im.name]))
    : h('p', { class: 'sub' }, 'No image is set up to use NFS.'));

  const names = new Set(images.filter((im) => transport(im).kind === 'nfs').map((i) => i.name));
  const users = clients.filter((c) => clientState(c) !== 'idle' && names.has(c.image));
  $('nfsUserCount').textContent = users.length;
  $('nfsUsers').replaceChildren(usersTable(users, 'No computer is reading over NFS right now.'));
}

function renderHTTP() {
  const s = serviceByID('http') || { stats: {} };
  const st = httpState();
  const addrs = httpListenAddrs();
  const port = String(status.httpPort || ':8080').replace(/^:/, '');
  $('httpHero').replaceChildren(...heroCard(st, 'net', h('code', { class: 'code' }, addrs.join('   ·   '))));

  const stats = s.stats || {};
  const kv = [
    ['Requests', Number(stats.requests || 0).toLocaleString()],
    ['Data sent', fmtSize(Number(stats.bytes) || 0)],
    ['In flight now', String(stats.active || 0)],
    ['Errors', String(stats.errors || 0)],
    ['Last client', stats.client || '–'],
    ['Last request', realTime(stats.last) ? ago(stats.last) : 'Not used yet'],
    ['Last file', stats.file || '–'],
    ['Last error', stats.lastError || '–'],
  ];
  $('httpStats').replaceChildren(h('dl', { class: 'kv' }, kv.map(([k, v]) => h('div', {}, h('dt', {}, k), h('dd', {}, v)))));
  const pill = $('httpPill');
  const active = Number(stats.active) || 0;
  pill.className = 'pill ' + (active ? 'ok' : '');
  pill.replaceChildren(...(active ? [h('span', { class: 'dot' })] : []), active ? active + ' in flight' : (Number(stats.requests) ? 'Idle' : 'No traffic yet'));

  const addrParts = addrs.map((a) => h('code', { class: 'code' }, a));
  const ips = status.ips || [];
  if (ips.length && status.running) {
    addrParts.push(h('p', { class: 'sub' }, 'Boot files for PXE clients:'));
    addrParts.push(...ips.map((ip) => h('code', { class: 'code' }, 'http://' + ip + ':' + port + '/boot.ipxe')));
  } else {
    addrParts.push(h('p', { class: 'hint' }, status.running ? 'Select a network connection in Settings so PXE clients can reach the HTTP server.' : 'Turn the network boot server on to serve boot files to other computers.'));
  }
  addrParts.push(h('p', { class: 'hint' }, 'This dashboard: ', h('span', { class: 'mono' }, location.origin)));
  $('httpAddr').replaceChildren(...addrParts);

  const nbd = images.filter((im) => im.debLoop);
  $('httpNbdCount').textContent = nbd.length;
  const host = serverIP();
  $('httpNbd').replaceChildren(nbd.length
    ? table('1.3fr 1.5fr .8fr .8fr', ['Image', 'ISO URL', 'Size', 'In use'], nbd.map((im) => {
      const using = imageUsing(im);
      return [
        h('div', {}, h('b', {}, im.name), h('div', { class: 'sub' }, [im.arch === 'amd64' ? '64-bit' : im.arch === 'x86' ? '32-bit' : im.arch, im.folder ? 'Folder' : null].filter(Boolean).join(' · '))),
        h('span', { class: 'mono small' }, 'http://' + host + ':' + port + '/iso/' + im.id + '.iso'),
        fmtSize(im.size),
        using ? using + ' active' : '–',
      ];
    }))
    : h('p', { class: 'sub' }, 'No Debian or Kali installer image is using a network disk right now. Add one on Images; Bootbeam attaches it as /dev/nbd0 automatically.'));

  const overHTTP = images.map((im) => ({ im, tr: transport(im) })).filter((x) => x.im.mode !== 'none' && (x.tr.kind === 'direct' || x.tr.kind === 'ram'));
  $('httpImgCount').textContent = overHTTP.length;
  $('httpImages').replaceChildren(overHTTP.length
    ? table('1.2fr 1fr 1.5fr', ['Image', 'Reads over HTTP', 'Details'], overHTTP.map(({ im, tr }) => [
      h('b', {}, im.name),
      h('span', { class: 'pill ' + (tr.kind === 'direct' ? 'info' : 'warn') }, tr.label),
      h('span', { class: 'sub' }, tr.detail),
    ]))
    : h('p', { class: 'sub' }, 'No image is set to read over HTTP right now.'));
}

function renderISCSI() {
  const targets = status.iscsiTargets || [];
  const disks = status.disks || [];
  const ips = status.ips || [];
  const port = status.iscsiPort || '3260';
  const active = !!status.iscsi;
  const state = active
    ? { tone: 'ok', pill: 'Running', title: 'iSCSI target server is running', text: 'Targets are available over TCP ' + port + ' on the selected network connections.' }
    : status.running && targets.length
      ? { tone: 'warn', pill: 'Not running', title: 'iSCSI target server did not start', text: 'Check the message at the top of the page. The default port is TCP ' + port + '.' }
      : { tone: 'off', pill: 'Idle', title: 'iSCSI is idle', text: 'It starts with the network boot server when an ISO or virtual disk is registered.' };
  $('iscsiHero').replaceChildren(...heroCard(state, 'layers', active ? h('code', { class: 'code' }, 'TCP ' + port + ' · selected interfaces') : null));
  $('iscsiTargetCount').textContent = targets.length;
  $('iscsiTargets').replaceChildren(targets.length
    ? table('.6fr 1fr 1.5fr 1.6fr', ['Type', 'Image / disk', 'IQN', 'iPXE SAN URI'], targets.map((t) => {
      const uris = ips.map((ip) => 'iscsi:' + ip + (port === '3260' ? '::::' : '::' + port + '::') + t.iqn).join('\n');
      const disk = t.kind === 'disk-base' ? disks.find((d) => d.id === t.id) : null;
      const type = t.kind === 'disk-base' ? (disk ? diskFormatName(disk.format) : 'VHD') + ' base (read-only)' : 'ISO (read-only)';
      return [type, t.image, h('span', { class: 'mono' }, t.iqn), h('span', { class: 'mono pre' }, uris)];
    }))
    : h('p', { class: 'sub' }, 'Add an ISO or create a disk to make an iSCSI target.'));
}

function prettyMAC(hex) {
  return (String(hex || '').match(/../g) || []).join(':').toUpperCase();
}

function diskFormatName(format) {
  switch (format) {
    case 'vhd-fixed': return 'Fixed VHD';
    case 'vhd-dynamic': return 'Dynamic VHD';
    case 'vhdx-dynamic': return 'Dynamic VHDX';
    case 'vhdx-fixed': return 'Fixed VHDX';
    default: return 'Fixed VHD';
  }
}

function renderDisks() {
  const disks = status.disks || [], targets = status.iscsiTargets || [];
  $('iscsiDiskCount').textContent = disks.length;
  $('iscsiDisks').replaceChildren(disks.length
    ? table('1fr .6fr 1.4fr 1.4fr 1fr', ['Disk', 'Capacity', 'Base IQN (read-only)', 'Client overlays', 'Actions'], disks.map((disk) => {
      const target = targets.find((t) => t.id === disk.id);
      const ovs = disk.overlays || [];
      const changed = ovs.reduce((n, o) => n + (o.changedBytes || 0), 0);
      const layer = disk.attached
        ? (ovs.length ? ovs.length + (ovs.length === 1 ? ' overlay' : ' overlays') + ' · ' + fmtSize(changed) + ' changed' : 'None yet')
        : 'Detached';
      const boot = h('button', { class: 'btn ghost sm', type: 'button', onclick: () => setNextBoot(disk) }, 'Boot next');
      const resize = h('button', { class: 'btn ghost sm', type: 'button', onclick: () => resizeDisk(disk) }, 'Resize');
      const remove = h('button', { class: 'btn danger sm', type: 'button', onclick: () => removeDisk(disk) }, 'Delete');
      const attach = h('button', { class: 'btn ghost sm', type: 'button', onclick: () => toggleDisk(disk) }, disk.attached ? 'Detach' : 'Attach');
      const canResize = !disk.linked && !disk.attached && (!disk.format || disk.format === 'vhd-fixed');
      return [h('div', {}, h('b', {}, disk.name), h('div', { class: 'meta' }, disk.linked ? 'Linked ' + diskFormatName(disk.format) : 'Managed ' + diskFormatName(disk.format), disk.attached ? ' · shared base attached' : ' · detached')), fmtSize(disk.size),
        h('span', { class: 'mono' }, target ? target.iqn : '–'), h('span', { class: 'sub' }, layer),
        h('div', { class: 'dactions' }, attach, disk.attached ? boot : null, canResize ? resize : null, remove)];
    }))
    : h('p', { class: 'sub' }, 'No virtual disks yet. Create one above.'));

  const overlays = [];
  for (const disk of disks) for (const o of (disk.overlays || [])) overlays.push({ ...o, disk });
  $('overlayCount').textContent = overlays.length;
  // Assigned computers that have not written anything yet can be prepared too.
  for (const disk of disks) for (const o of (disk.assigned || [])) overlays.push({ ...o, disk, none: true });
  $('diskOverlays').replaceChildren(overlays.length
    ? table('1.1fr .9fr .8fr .9fr .8fr 1.5fr', ['Disk', 'Client MAC', 'Changes', 'Last written', 'Status', 'Actions'], overlays.map((o) => {
      const active = o.inUse || o.busy;
      const prepare = h('button', { class: 'btn ghost sm', type: 'button', disabled: active || !o.card,
        title: active ? 'Shut this computer down first.' : !o.card ? 'Start this computer from Bootbeam once, up to the boot menu, so Bootbeam learns its network card.' : 'Set up this computer\'s network card in the Windows on this disk',
        onclick: () => prepareOverlay(o) }, 'Prepare for this computer');
      const connState = o.none ? h('span', { class: 'pill' }, 'Not started yet') : o.busy ? h('span', { class: 'pill warn' }, 'Updating…')
        : o.inUse ? h('span', { class: 'pill info' }, 'Connected')
        : h('span', { class: 'pill' }, 'Disconnected');
      const canCommit = !active && !o.disk.linked && o.changedBlocks > 0;
      const commitTitle = o.disk.linked ? 'Linked disk images are read-only. Save is available for managed disks only.'
        : active ? (o.busy ? 'An overlay update is already running for this disk.' : 'Disconnect the client before saving this overlay.')
        : !o.changedBlocks ? 'This overlay has no changes to save.'
        : 'Copy these changed blocks into the base image and remove this overlay';
      const discardTitle = active ? 'Disconnect the client before discarding this overlay.' : 'Delete this overlay without changing the base image';
      return [
        h('div', {}, h('b', {}, o.disk.name), h('div', { class: 'meta' }, o.disk.linked ? 'Linked ' + diskFormatName(o.disk.format) : 'Managed ' + diskFormatName(o.disk.format))),
        h('div', {}, h('span', { class: 'mono' }, prettyMAC(o.mac)), o.card ? h('div', { class: 'meta' }, 'Card ' + o.card) : null),
        o.changedBytes ? fmtSize(o.changedBytes) : h('span', { class: 'sub' }, 'No changes yet'),
        h('span', { class: 'sub' }, o.none ? '–' : ago(o.modified)),
        connState,
        h('div', { class: 'dactions' }, prepare, ...(o.none ? [] : [
          h('button', { class: 'btn ghost sm', type: 'button', disabled: !canCommit, title: commitTitle, onclick: () => commitOverlay(o) }, 'Save to image'),
          h('button', { class: 'btn danger sm', type: 'button', disabled: active, title: discardTitle, onclick: () => discardOverlay(o) }, 'Discard')])),
      ];
    }))
    : h('p', { class: 'sub' }, disks.length
      ? 'No client overlays yet. One is created automatically when a computer boots a virtual disk.'
      : 'Create a virtual disk first.'));
}

async function prepareOverlay(o) {
  const ok = await ask('Prepare for this computer?',
    'This sets up the network card of ' + prettyMAC(o.mac) + ' in the Windows on "' + o.disk.name + '", so that Windows can start on this computer. It is for Windows Vista to Windows 11.\n\nOnly this computer\'s overlay changes. The base image and other computers stay as they are, and discarding the overlay undoes it.\n\nWindows must have been shut down normally before.',
    'Prepare');
  if (!ok) return;
  toast('Preparing Windows for this computer…');
  try {
    const r = await post('/api/disks/' + encodeURIComponent(o.disk.id) + '/overlays/' + encodeURIComponent(o.mac) + '/prepare', {});
    toast(r.ready ? 'Windows on this disk already knows this network card. Nothing was changed.' : 'Prepared with driver ' + r.driver + '. Start this computer from the disk now.');
  } catch (e) { toast(e.message, true); }
  refresh();
}

async function commitOverlay(o) {
  const mac = prettyMAC(o.mac);
  const ok = await ask('Save overlay into disk image?',
    'This copies ' + fmtSize(o.changedBytes) + ' of changes from ' + mac + ' into the base image "' + o.disk.name + '", then deletes the overlay. The next boot starts from the updated image.\n\nShut the computer down and disconnect it from the disk first. Saving is refused while any iSCSI client is using the disk.\n\nOther client overlays that remain keep their saved changes, but their unwritten blocks will come from the updated image.',
    'Save to image');
  if (!ok) return;
  toast('Saving overlay into image…');
  try {
    await post('/api/disks/' + encodeURIComponent(o.disk.id) + '/overlays/' + encodeURIComponent(o.mac) + '/commit', {});
    toast('Overlay saved into image; overlay removed');
  } catch (e) { toast(e.message, true); }
  refresh();
}

async function discardOverlay(o) {
  const mac = prettyMAC(o.mac);
  const ok = await ask('Discard client overlay?',
    'This deletes ' + fmtSize(o.changedBytes) + ' of changes from ' + mac + ' for "' + o.disk.name + '". The base image is not changed.',
    'Discard overlay', true);
  if (!ok) return;
  try {
    await api('/api/disks/' + encodeURIComponent(o.disk.id) + '/overlays/' + encodeURIComponent(o.mac), { method: 'DELETE' });
    toast('Client overlay discarded');
  } catch (e) { toast(e.message, true); }
  refresh();
}

async function resizeDisk(disk) {
  const oldGB = Math.ceil(disk.size / (1 << 30));
  const value = window.prompt('New capacity in GB (growth only)', String(oldGB));
  if (value == null) return;
  const sizeGb = Number(value);
  if (!Number.isInteger(sizeGb) || sizeGb <= oldGB || sizeGb > 2048) { toast('Choose a larger whole number of GB, up to 2048.', true); return; }
  try { await patch('/api/disks/' + encodeURIComponent(disk.id), { sizeGb }); toast('Disk expanded'); }
  catch (e) { toast(e.message, true); }
  refresh();
}

async function toggleDisk(disk) {
  try { await patch('/api/disks/' + encodeURIComponent(disk.id), { attached: !disk.attached }); toast(disk.attached ? 'Disk detached' : 'Disk attached'); }
  catch (e) { toast(e.message, true); }
  refresh();
}

async function removeDisk(disk) {
  const message = disk.linked ? 'This removes ' + disk.name + ' from Bootbeam and deletes its per-client overlays. The original disk image stays in place; changes stored in those overlays will be lost.' : 'This permanently deletes ' + disk.name + ' and all data on it.';
  if (!await ask(disk.linked ? 'Remove linked disk image?' : 'Delete virtual disk?', message, disk.linked ? 'Remove' : 'Delete disk', true)) return;
  try { await api('/api/disks/' + encodeURIComponent(disk.id), { method: 'DELETE' }); toast('Disk deleted'); }
  catch (e) { toast(e.message, true); }
  refresh();
}

async function freePort445() {
  if (!await ask('Stop Windows file sharing?', 'This stops the Server service and the SMB server drivers below it, to free port 445.\n\nFile and printer sharing on this computer will be unavailable until you turn it back on.', 'Stop sharing', true)) return;
  toast('Stopping Windows file sharing... this can take a minute while Windows shuts its services down.');
  try { await post('/api/smbport', { action: 'free' }); toast('Port 445 freed'); } catch (e) { toast(e.message, true); }
  refresh();
}
async function restoreServerService() {
  toast('Starting Windows file sharing...');
  try { await post('/api/smbport', { action: 'restore' }); toast('Windows file sharing is back on'); } catch (e) { toast(e.message, true); }
  refresh();
}
async function toggleWinSMB(on) {
  const ok = await ask(on ? 'Use Windows’ own file sharing?' : 'Turn Windows sharing mode off?',
    on ? 'Bootbeam will restart its network services, mount each Windows ISO as needed, create a read-only share, and create or reset its own local Windows account for Windows PE. Windows will ask for administrator approval if this operation needs it.\n\nWindows needs port 445, so Bootbeam’s built-in share is turned off. An install that is running right now will lose its connection.'
      : 'Bootbeam will remove the shares it made, dismount the ISOs it mounted, and restart its network services so the built-in share can use port 445 again.\n\nAn install that is running right now will lose its connection.',
    on ? 'Turn on' : 'Turn off');
  if (!ok) return refresh();
  toast(on ? 'Preparing Windows file sharing...' : 'Turning Windows sharing mode off... this can take a minute while Windows shuts its services down.');
  try { await post('/api/winsmb', { on }); toast(on ? 'Windows file sharing will serve the Windows images' : 'Windows sharing mode is off'); } catch (e) { toast(e.message, true); }
  refresh();
}

// ---------- activity ----------
let actFilter = 'all';
function renderActivity() {
  const ev = buildFeed().filter((e) => actFilter === 'all' || (actFilter === 'computers' ? e.kind === 'computer' : e.kind === 'system'));
  const out = []; let day = '';
  for (const e of ev) {
    const d = dayLabel(e.t);
    if (d !== day) { day = d; out.push(h('div', { class: 'day' }, d)); }
    out.push(evNode(e));
  }
  $('fullFeed').replaceChildren(...(out.length ? out : [emptyBox('activity', 'Nothing yet', 'Events appear here as computers boot and services change.')]));
}
$('actFilter').addEventListener('click', (e) => {
  const b = e.target.closest('button[data-f]');
  if (!b) return;
  actFilter = b.dataset.f;
  $('actFilter').querySelectorAll('button').forEach((x) => x.classList.toggle('on', x === b));
  renderActivity();
});

// ---------- settings ----------
function renderSettings() {
  const ifaces = status.ifaces || [];
  const sig = JSON.stringify(ifaces);
  const box = $('ifaces');
  if (box.dataset.sig !== sig) {
    box.dataset.sig = sig;
    box.replaceChildren(...ifaces.map((i) => h('label', { class: 'ifrow' },
      h('input', { type: 'checkbox', value: i.ip, checked: !!i.selected }),
      h('span', { class: 'grow' }, h('span', { class: 'nm' }, i.name)), h('span', { class: 'mono sub' }, i.ip))));
    if (!ifaces.length) box.append(h('p', { class: 'sub' }, 'No network connection found.'));
  }
  $('hint').textContent = !ifaces.length ? 'Connect this computer to a network to continue.'
    : status.running ? 'On the other computer, boot from its network (usually F12 or F8 at power-on) and pick the network card.'
      : 'Turn the server on, then boot another computer from its network.';

  const chips = Object.entries(status.ipxe || {});
  $('ipxe').replaceChildren(...(chips.length ? chips.map(([name, st]) => h('button', {
    class: 'pill ' + (st === 'missing' ? 'bad' : st === 'ready' || st === 'ok' ? 'ok' : 'warn') + (st === 'missing' ? ' click' : ''), type: 'button',
    title: st === 'missing' ? 'Download failed. Click to retry.' : '', onclick: () => { if (st === 'missing') { post('/api/ipxe/retry'); toast('Retrying download...'); } },
  }, h('span', { class: 'dot' }), name + ': ' + st)) : [h('span', { class: 'sub' }, 'Nothing to show yet.')]));

  const map = status.remember || {}, macs = Object.keys(map).sort();
  $('rememberCount').textContent = macs.length;
  $('rememberList').replaceChildren(...(macs.length ? macs.map((mac) => {
    const im = imageByID(map[mac]);
    return h('div', { class: 'lrow' }, h('div', { class: 'grow' }, h('div', { class: 'nm' }, im ? im.name : 'Deleted image'), h('div', { class: 'sub mono' }, mac)),
      h('button', { class: 'iconbtn', type: 'button', title: 'Forget this computer', 'aria-label': 'Forget ' + mac, onclick: async () => {
        try { await post('/api/boot', { mac, image: '', remember: true }); } catch (e) { toast(e.message, true); }
        refresh();
      } }, ico('x')));
  }) : [h('p', { class: 'sub' }, 'No computer is remembered yet. Use Boot… on a computer and tick Remember.')]));

  const kv = [['Address', h('span', { class: 'mono' }, location.host)], ['HTTP port', String(status.httpPort || '–').replace(/^:/, '')],
    ['Listening on', (status.ips || []).join(', ') || 'Not listening'], ['Access token', TOKEN ? 'In use for this tab' : 'Not needed (local)']];
  $('aboutKv').replaceChildren(...kv.map(([k, v]) => h('div', {}, h('dt', {}, k), h('dd', {}, v))));
  renderSecureBoot();
  renderUpdate();
}

// ---------- secure boot ----------
function renderSecureBoot() {
  const on = !!status.secureBoot, st = status.secureBootState || 'missing', pill = $('sbPill'), box = $('sbOn');
  if (!box) return;
  box.checked = on;
  pill.hidden = !on;
  pill.className = 'pill ' + (st === 'ready' ? 'ok' : st === 'downloading' ? 'warn' : 'bad');
  pill.textContent = st === 'ready' ? 'Signed loader present' : st === 'downloading' ? 'Downloading...' : 'Loader missing, using normal one';
}
$('sbOn').addEventListener('change', async (e) => {
  try { await post('/api/secureboot', { on: e.target.checked }); toast(e.target.checked ? 'Secure Boot loader on' : 'Secure Boot loader off'); } catch (err) { toast(err.message, true); }
  refresh();
});

// ---------- updates ----------
let upd = null;
async function loadUpdate() { try { upd = await api('/api/update'); } catch (e) { return; } renderUpdate(); }
function renderUpdate() {
  if (!upd) return;
  const pill = $('updPill'), link = $('updLink');
  let text = 'This is Bootbeam ' + upd.current + '. ';
  if (upd.error) text += upd.error + '.';
  else if (!upd.checked || upd.checked.startsWith('0001')) text += 'Not checked yet.';
  else if (upd.available) text += 'Version ' + upd.latest + ' is available.';
  else if (upd.current === 'dev') text += 'This is a development build, so it is not compared with releases. The newest release is ' + (upd.latest || 'unknown') + '.';
  else text += 'You have the newest version.';
  $('updText').textContent = text;
  pill.hidden = !upd.available; pill.className = 'pill warn'; pill.textContent = 'Update available';
  link.hidden = !upd.url; if (upd.url) link.href = upd.url;
  $('updAuto').checked = !!upd.auto;
  const tag = $('tagSettings'); if (tag) { tag.hidden = !upd.available; tag.textContent = '1'; }
}
$('updCheck').addEventListener('click', async () => {
  $('updCheck').disabled = true;
  try { upd = await post('/api/update/check', {}); renderUpdate(); } catch (e) { toast(e.message, true); }
  $('updCheck').disabled = false;
});
$('updAuto').addEventListener('change', async (e) => { try { upd = await post('/api/update', { auto: e.target.checked }); renderUpdate(); } catch (err) { toast(err.message, true); } });

$('ifaces').addEventListener('change', async () => {
  const ips = [...$('ifaces').querySelectorAll('input:checked')].map((x) => x.value);
  if (!ips.length) { toast('Pick at least one network connection', true); $('ifaces').dataset.sig = ''; return refresh(); }
  try { const r = await post('/api/config', { ips }); if (r.error) toast(r.error, true); } catch (err) { toast(err.message, true); }
  refresh();
});
// ---------- DHCP page ----------
$('dhcpMode').addEventListener('change', async () => {
  const mode = $('dhcpMode').value, previous = (status.dhcp && status.dhcp.mode) || status.dhcpMode || 'proxy';
  if (mode === previous) return;
  if (mode === 'server' && !await ask('Enable full DHCP?', 'Disable the router and any other DHCP server on the selected networks first. Multiple DHCP servers can give clients conflicting network settings.', 'Enable DHCP server', true)) {
    $('dhcpMode').value = previous;
    return;
  }
  await reloadDHCP({ mode }, mode === 'server' ? 'Full DHCP server enabled' : 'Switched to proxyDHCP');
});
$('dhcpForm').addEventListener('input', () => { dhcpDirty = true; });
$('dhcpForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const v = dhcpFormValues();
  if ((v.poolStart && !v.poolEnd) || (!v.poolStart && v.poolEnd)) {
    toast('Enter both the first and last pool address, or leave both empty for automatic.', true);
    return;
  }
  await reloadDHCP({ settings: v }, 'DHCP settings saved');
  $('dhcpDialog').close();
});
$('dhcpEdit').addEventListener('click', () => $('dhcpDialog').showModal());
$('dhcpCancel').addEventListener('click', () => $('dhcpDialog').close());
$('diskNew').addEventListener('click', () => $('diskDialog').showModal());
$('diskCancel').addEventListener('click', () => $('diskDialog').close());
$('dhcpReset').addEventListener('click', () => reloadDHCP({ settings: {} }, 'DHCP settings reset to automatic'));

// ---------- next boot / boot dialog ----------
async function setNextBoot(im) {
  try { await post('/api/boot', { image: im.id }); toast('The next computer that network boots will start ' + im.name); } catch (e) { toast(e.message, true); }
  refresh();
}
async function clearNextBoot() {
  try { await post('/api/boot', { image: '' }); toast('Back to the normal boot menu'); } catch (e) { toast(e.message, true); }
  refresh();
}

$('iscsiDiskForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const name = $('iscsiDiskName').value.trim(), sizeGb = Number($('iscsiDiskSize').value), path = $('iscsiDiskPath').value.trim();
  const format = $('iscsiDiskFormat') ? $('iscsiDiskFormat').value : 'vhd-fixed';
  try {
    await post('/api/disks', { name, sizeGb, path, format });
    toast(path ? 'Disk image added' : 'Virtual disk created (' + diskFormatName(format) + ')');
    $('iscsiDiskForm').reset();
    $('iscsiDiskSize').value = '32';
    $('diskDialog').close();
  } catch (err) { toast(err.message, true); }
  refresh();
});

let bootClient = null;
function updateBootInstall() {
  const im = imageByID($('bootImage').value);
  $('bootRemember').disabled = $('bootImage').value.startsWith('capture:');
  $('bootInstallRow').hidden = !(im && (im.mode === 'wimboot' || im.mode === 'linux'));
}
function openBoot(c) {
  bootClient = c;
  $('bootComputer').textContent = [c.ip, c.mac].filter(Boolean).join('  ·  ');
  const rows = [h('option', { value: '' }, 'Normal boot menu')];
  const availableImages = images.filter((im) => ['linux', 'sanboot', 'memdisk', 'wimboot', 'winnt32'].includes(im.mode));
  if (availableImages.length) rows.push(h('optgroup', { label: 'Images' }, availableImages.map((im) => h('option', { value: im.id }, im.name))));
  const capImages = images.filter((im) => im.mode === 'wimboot' && !im.folder);
  if (isMAC(c.mac) && capImages.length) rows.push(h('optgroup', { label: 'Capture this computer\'s disk (next boot only)' }, capImages.map((im) => h('option', { value: 'capture:' + im.id }, 'Capture using ' + im.name))));
  const availableDisks = status.disks || [];
  if (availableDisks.length) rows.push(h('optgroup', { label: 'iSCSI disks' }, availableDisks.map((disk) => h('option', { value: disk.id }, disk.name + ' (iSCSI)'))));
  $('bootImage').replaceChildren(...rows);
  $('bootImage').value = c.nextBoot || c.assigned || '';
  $('bootRemember').checked = !!c.assigned;
  $('bootForget').hidden = !c.assigned;
  updateBootInstall();
  $('bootDialog').showModal();
}
async function forgetClient(c) {
  try { await post('/api/boot', { mac: c.mac || '', image: '', remember: true }); toast('That computer will show the boot menu again'); } catch (e) { toast(e.message, true); }
  refresh();
}
$('bootImage').addEventListener('change', updateBootInstall);
$('bootInstall').addEventListener('click', () => { const im = imageByID($('bootImage').value); if (im) openInstall(im); });
$('bootCancel').addEventListener('click', () => $('bootDialog').close());
$('bootDialog').addEventListener('close', () => { bootClient = null; });
$('bootForget').addEventListener('click', async () => {
  if (!bootClient) return;
  try { await post('/api/boot', { mac: bootClient.mac || '', image: '', remember: true }); toast('Forgot the remembered image'); $('bootDialog').close(); } catch (err) { toast(err.message, true); }
  refresh();
});
$('bootForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!bootClient) return;
  const image = $('bootImage').value, capture = image.startsWith('capture:'), remember = $('bootRemember').checked && !capture;
  try {
    await post('/api/boot', { mac: bootClient.mac || '', image, remember });
    toast(capture ? 'That computer will start in capture mode next. Its disk page appears here once it is running.' : remember && image ? 'That computer will always start this image' : remember ? 'That computer will show the boot menu again' : image ? 'That computer will start the chosen image next' : 'That computer will show the boot menu');
    $('bootDialog').close();
  } catch (err) { toast(err.message, true); }
  refresh();
});

// ---------- add images ----------
$('pathBtn').addEventListener('click', async () => {
  const p = $('pathInput').value.trim();
  if (!p) return;
  try { const im = await post('/api/images', { path: p }); toast(im.name + ' added'); $('pathInput').value = ''; } catch (err) { toast(err.message, true); }
  refresh();
});
$('pathInput').addEventListener('keydown', (e) => { if (e.key === 'Enter') $('pathBtn').click(); });

function upload(file) {
  return new Promise((resolve) => {
    const u = { name: file.name, pct: 0, text: 'Uploading...' };
    uploads.push(u); renderImages();
    const finish = (err) => {
      uploads.splice(uploads.indexOf(u), 1);
      if (err) toast(`${file.name}: ${err}`, true); else toast(file.name + ' added');
      refresh(); resolve();
    };
    const xhr = new XMLHttpRequest();
    xhr.open('PUT', withToken('/api/upload?name=' + encodeURIComponent(file.name)));
    xhr.upload.onprogress = (e) => {
      if (!e.lengthComputable) return;
      u.pct = Math.round(e.loaded / e.total * 100);
      u.text = u.pct < 100 ? `Uploading... ${u.pct}% (${fmtSize(e.loaded)} of ${fmtSize(e.total)})` : 'Reading the image...';
      renderImages();
    };
    xhr.onload = () => finish(xhr.status < 300 ? null : (xhr.responseText.trim() || 'upload failed'));
    xhr.onerror = () => finish('upload failed (connection lost)');
    xhr.send(file);
  });
}
async function addFiles(files) {
  for (const f of files) {
    if (!/\.iso$/i.test(f.name)) { toast(f.name + ' is not an .iso file', true); continue; }
    await upload(f);
  }
}
const drop = $('drop'), input = $('file');
drop.addEventListener('click', () => input.click());
input.addEventListener('change', () => { addFiles([...input.files]); input.value = ''; });
// Dropping a file anywhere works; the veil shows where it will go.
let dragDepth = 0;
const hasFiles = (e) => e.dataTransfer && [...(e.dataTransfer.types || [])].includes('Files');
window.addEventListener('dragenter', (e) => { if (!hasFiles(e)) return; dragDepth++; $('dragveil').classList.add('on'); drop.classList.add('over'); });
window.addEventListener('dragleave', (e) => { if (!hasFiles(e)) return; if (--dragDepth <= 0) { dragDepth = 0; $('dragveil').classList.remove('on'); drop.classList.remove('over'); } });
window.addEventListener('dragover', (e) => e.preventDefault());
window.addEventListener('drop', (e) => {
  e.preventDefault(); dragDepth = 0;
  $('dragveil').classList.remove('on'); drop.classList.remove('over');
  if (!hasFiles(e)) return;
  if (location.hash.split('/')[1] !== 'images') location.hash = '#/images';
  addFiles([...e.dataTransfer.files]);
});

// ---------- automatic install ----------
const CURRENT_SYSTEM = 'Current system'; // saved as "current": the region of the computer running Bootbeam
let installTarget = null;
function openInstall(im) {
  installTarget = im;
  const linux = im.mode === 'linux';
  $('installImage').textContent = im.name + (linux ? ' · Linux' : ' · Windows');
  $('installWin').hidden = linux;
  $('installLinux').hidden = !linux;
  if (linux) {
    const l = im.linuxAuto || {};
    $('lOn').checked = !!l.on;
    $('lMethod').value = l.method || '';
    $('lHostname').value = l.hostname || '';
    $('lUser').value = l.user || '';
    $('lPassword').value = l.password || '';
    $('lSSHKey').value = l.sshKey || '';
    $('lLocale').value = l.locale || 'en_US.UTF-8';
    $('lKeyboard').value = l.keyboard || 'us';
    $('lTimeZone').value = l.timeZone || 'UTC';
    $('lDisk').value = l.disk || '';
    $('lMirror').value = l.mirror || '';
    $('lPackages').value = (l.packages || []).join(' ');
    $('lShutdown').value = l.shutdown || 'reboot';
  } else {
    const u = im.unattend || {};
    $('uOn').checked = !!u.on;
    $('uVersion').value = u.version || '';
    $('uIndex').value = u.index || '';
    $('uKey').value = u.productKey || '';
    $('uComputer').value = u.computer || '';
    const region = status.region || {};
    $('uLocale').value = u.locale === 'current' ? CURRENT_SYSTEM : u.locale || 'en-US';
    $('uTimeZone').value = u.timeZone === 'current' ? CURRENT_SYSTEM : u.timeZone || 'UTC';
    $('uCurrentRow').hidden = !region.locale;
    $('uCurrentText').textContent = [region.locale, region.timeZone].filter(Boolean).join(', ');
    $('uUser').value = u.user || '';
    $('uPassword').value = u.password || '';
    $('uWipe').checked = !!u.wipe;
  }
  syncInstall();
  if ($('bootDialog').open) $('bootDialog').close();
  $('installDialog').showModal();
}
function syncInstall() {
  if (!installTarget) return;
  if (installTarget.mode === 'linux') {
    $('installWin').classList.remove('off');
    $('installLinux').classList.toggle('off', !$('lOn').checked);
  } else {
    $('installWin').classList.toggle('off', !$('uOn').checked);
    $('installLinux').classList.remove('off');
  }
}
$('uOn').addEventListener('change', syncInstall);
$('uCurrent').addEventListener('click', () => {
  $('uLocale').value = CURRENT_SYSTEM;
  if ((status.region || {}).timeZone) $('uTimeZone').value = CURRENT_SYSTEM;
});
$('lOn').addEventListener('change', syncInstall);
$('uCancel').addEventListener('click', () => $('installDialog').close());
$('installDialog').addEventListener('close', () => { installTarget = null; });
$('installForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!installTarget) return;
  const linux = installTarget.mode === 'linux';
  let body;
  if (linux) {
    body = { linuxAuto: {
      on: $('lOn').checked, method: $('lMethod').value,
      hostname: $('lHostname').value.trim(), user: $('lUser').value.trim(),
      password: $('lPassword').value, sshKey: $('lSSHKey').value.trim(),
      locale: $('lLocale').value.trim(), keyboard: $('lKeyboard').value.trim(),
      timeZone: $('lTimeZone').value.trim(), disk: $('lDisk').value.trim(),
      mirror: $('lMirror').value.trim(), shutdown: $('lShutdown').value,
      packages: $('lPackages').value.split(/[\s,]+/).map((x) => x.trim()).filter(Boolean),
    } };
  } else {
    const index = Number($('uIndex').value.trim());
    body = { unattend: {
      on: $('uOn').checked, version: $('uVersion').value,
      index: Number.isFinite(index) ? Math.max(0, Math.trunc(index)) : 0,
      productKey: $('uKey').value.trim(), computer: $('uComputer').value.trim(),
      locale: $('uLocale').value.trim(), timeZone: $('uTimeZone').value.trim(),
      user: $('uUser').value.trim(), password: $('uPassword').value, wipe: $('uWipe').checked,
    } };
  }
  try {
    await patch('/api/images/' + installTarget.id, body);
    const on = linux ? body.linuxAuto.on : body.unattend.on;
    toast(on ? (linux ? 'The Linux installer will run on its own' : 'Windows Setup will run on its own') : (linux ? 'Automatic Linux install turned off' : 'Automatic install turned off'));
    $('installDialog').close();
  } catch (err) { toast(err.message, true); }
  refresh();
});

// ---------- remote screen ----------
let screenClient = null, screenTimer = null, screenURL = '', outputTimer = null;
const screenID = (c) => c && (c.mac || c.ip);

function openScreen(c) {
  screenClient = c;
  updateScreenMeta();
  $('screenImg').removeAttribute('src'); $('screenImg').hidden = true; $('screenEmpty').hidden = false;
  $('cmdOut').hidden = true; $('cmdOut').textContent = '';
  $('screenDialog').showModal();
  clearInterval(screenTimer);
  screenTimer = setInterval(screenTick, 800);
  screenTick();
}
function updateScreenMeta() {
  if (!screenClient) return;
  const bits = [screenClient.image || (screenClient.os === 'linux' ? 'Linux live system' : 'Windows PE')];
  if (screenClient.screenW && screenClient.screenH) bits.push(screenClient.screenW + ' × ' + screenClient.screenH);
  if (screenClient.ip) bits.push(screenClient.ip);
  $('screenMeta').textContent = bits.join('  ·  ');
  $('runCmd').placeholder = screenClient.os === 'linux' ? 'Run a command in the live system, for example: lsblk -f' : 'Run a command in Windows PE, for example: wpeutil reboot';
}
async function screenTick() {
  const id = screenID(screenClient);
  if (!id) return;
  try {
    const res = await fetch(withToken('/api/clients/' + encodeURIComponent(id) + '/screen?t=' + Date.now()), { cache: 'no-store' });
    if (res.status === 204 || !res.ok) return;
    const blob = await res.blob();
    if (!blob.size) return;
    const url = URL.createObjectURL(blob);
    const img = $('screenImg');
    img.src = url; img.hidden = false; $('screenEmpty').hidden = true;
    if (screenURL) URL.revokeObjectURL(screenURL);
    screenURL = url;
  } catch (e) { /* keep the last picture */ }
}
async function sendRemote(cmd) {
  const id = screenID(screenClient);
  if (!id) return null;
  try { return await post('/api/clients/' + encodeURIComponent(id) + '/command', cmd); } catch (e) { toast(e.message, true); return null; }
}
function remotePoint(e) {
  const img = $('screenImg');
  const w = (screenClient && screenClient.screenW) || img.naturalWidth;
  const hh = (screenClient && screenClient.screenH) || img.naturalHeight;
  const r = img.getBoundingClientRect();
  if (!w || !hh || !r.width || !r.height) return null;
  return { x: Math.round((e.clientX - r.left) * w / r.width), y: Math.round((e.clientY - r.top) * hh / r.height) };
}
$('screenImg').addEventListener('click', (e) => { const p = remotePoint(e); if (p) sendRemote({ type: 'click', x: p.x, y: p.y, button: 'left' }); });
$('screenImg').addEventListener('contextmenu', (e) => { e.preventDefault(); const p = remotePoint(e); if (p) sendRemote({ type: 'click', x: p.x, y: p.y, button: 'right' }); });
const remoteKeys = { Enter: 'enter', Escape: 'esc', Tab: 'tab', Backspace: 'backspace', Delete: 'delete', Insert: 'insert', ArrowUp: 'up', ArrowDown: 'down', ArrowLeft: 'left', ArrowRight: 'right', Home: 'home', End: 'end', PageUp: 'pageup', PageDown: 'pagedown', ' ': 'space' };
$('screenImg').addEventListener('keydown', (e) => {
  if (e.ctrlKey || e.altKey || e.metaKey) return;
  let key = remoteKeys[e.key];
  if (!key && /^F([1-9]|1[0-2])$/.test(e.key)) key = e.key.toLowerCase();
  if (key) { e.preventDefault(); sendRemote({ type: 'key', key }); return; }
  if (e.key.length === 1) { e.preventDefault(); sendRemote({ type: 'text', text: e.key }); }
});
$('sendTextBtn').addEventListener('click', async () => {
  const text = $('sendText').value;
  if (!text) return;
  if (await sendRemote({ type: 'text', text })) $('sendText').value = '';
});
$('sendText').addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); $('sendTextBtn').click(); } });
$('sendEnter').addEventListener('click', () => sendRemote({ type: 'key', key: 'enter' }));
$('sendEsc').addEventListener('click', () => sendRemote({ type: 'key', key: 'esc' }));
$('sendTab').addEventListener('click', () => sendRemote({ type: 'key', key: 'tab' }));
$('runBtn').addEventListener('click', async () => {
  const text = $('runCmd').value.trim();
  if (!text) return;
  const sent = await sendRemote({ type: 'run', text });
  if (!sent) return;
  $('runCmd').value = '';
  const out = $('cmdOut');
  out.hidden = false; out.textContent = '> ' + text + '\n(running...)';
  clearInterval(outputTimer);
  const started = Date.now();
  outputTimer = setInterval(async () => {
    const id = screenID(screenClient);
    if (!id) return clearInterval(outputTimer);
    try {
      const list = await api('/api/clients/' + encodeURIComponent(id) + '/output');
      const hit = (list || []).find((r) => r.id === sent.id);
      if (hit) { out.textContent = '> ' + text + '\n' + (hit.output || '(no output)'); clearInterval(outputTimer); }
      else if (Date.now() - started > 90000) { out.textContent = '> ' + text + '\n(no answer after 90 seconds; the helper may be busy)'; clearInterval(outputTimer); }
    } catch (e) { /* keep waiting */ }
  }, 900);
});
$('runCmd').addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); $('runBtn').click(); } });
$('screenClose').addEventListener('click', () => $('screenDialog').close());
$('screenDialog').addEventListener('close', () => {
  clearInterval(screenTimer); clearInterval(outputTimer);
  screenTimer = outputTimer = null; screenClient = null;
  if (screenURL) { URL.revokeObjectURL(screenURL); screenURL = ''; }
  $('screenImg').removeAttribute('src');
});

// ---------- power ----------
async function setPower(on) {
  try { const r = await post('/api/server', { action: on ? 'start' : 'stop' }); if (r.error) toast(r.error, true); } catch (err) { toast(err.message, true); }
  refresh();
}
$('power').addEventListener('change', (e) => setPower(e.target.checked));
$('powerTop').addEventListener('change', (e) => setPower(e.target.checked));
$('quitBtn').addEventListener('click', async () => {
  if (!await ask('Quit Bootbeam?', 'This stops all network boot services, quits the Bootbeam process and closes the Bootbeam dashboard window.', 'Quit Bootbeam', true)) return;
  $('quitBtn').disabled = true;
  try {
    await post('/api/quit');
    showStopped('Bootbeam has stopped', 'All network boot services are stopped. You can close this window.');
  } catch (err) {
    $('quitBtn').disabled = false;
    toast(err.message, true);
  }
});

$('resetConfirm').addEventListener('input', () => {
  $('resetGo').disabled = $('resetConfirm').value.trim() !== 'RESET';
});
$('resetCancel').addEventListener('click', () => $('resetDialog').close());
$('resetForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  if ($('resetConfirm').value.trim() !== 'RESET') return;
  $('resetGo').disabled = true;
  $('resetConfirm').disabled = true;
  try {
    await post('/api/reset', { confirm: 'RESET' });
    $('resetDialog').close();
    showStopped('Bootbeam has been reset', 'All Bootbeam data was erased. Start Bootbeam again for a fresh setup.');
  } catch (err) {
    $('resetConfirm').disabled = false;
    $('resetGo').disabled = $('resetConfirm').value.trim() !== 'RESET';
    toast(err.message, true);
  }
});
$('resetBtn').addEventListener('click', async () => {
  if (!await ask('Reset Bootbeam?', 'This stops all network services and permanently erases images, disks, overlays, drivers and saved settings.\n\nLinked ISO files and disk images outside the Bootbeam data folder are kept. Bootbeam stops when it finishes.', 'Continue', true)) return;
  $('resetConfirm').value = '';
  $('resetConfirm').disabled = false;
  $('resetGo').disabled = true;
  $('resetDialog').showModal();
  $('resetConfirm').focus();
});

// ---------- Drivers ----------
let drv = null;
async function loadDrivers() {
  try { drv = await api('/api/drivers'); } catch (e) { toast(e.message, true); return; }
  renderDrivers();
}
async function saveDrivers(all, selected) {
  try { drv = await post('/api/drivers', { all, selected }); } catch (e) { toast(e.message, true); return; }
  renderDrivers();
  refresh();
}
$('drvRescan').addEventListener('click', async () => { await loadDrivers(); toast('Folder scanned'); });

function renderDrivers() {
  $('drvHelp').textContent = 'Drivers are loaded into Windows PE (so the network card and disks work during Setup). For Windows Vista and later installers they are also added to the Windows that Setup installs through the answer file. For Windows 2000 / XP / 2003 they only load into the Windows PE that runs winnt32; they are not copied into the XP installation, so slipstream storage drivers into the XP ISO for text-mode Setup. On a Windows 2000/XP/2003 image you can also tick Load the ISO\u2019s own drivers on its card: the server packs the ISO\u2019s network and storage drivers into a small cabinet that starts with Windows PE, and Windows PE unpacks it and tries them with drvload before the network starts (not in the installed Windows). That uses about 30 MB of Windows PE\u2019s RAM during startup and does not need a working network driver in the PE already. On 64-bit XP/2003 media, 64-bit Windows PE still requires signed 64-bit drivers. Each folder needs at least one .inf file next to its .sys and .cat files. Windows PE only receives about ' + (drv ? Math.round(drv.limits.bytes / 1048576) : 96) + ' MB (' + (drv ? drv.limits.files : 48) + ' files) in total, so choose only what the computers need. Bootbeam reads whether each Windows image is 32-bit or 64-bit and writes the answer file to match, but it sends the same folders to every image, so keep 32-bit and 64-bit drivers in folders with different file names or turn them on only for the matching images.';
  if (!drv) { $('drvPick').replaceChildren(h('p', { class: 'sub' }, 'Loading…')); return; }
  const sets = drv.sets || [], chosen = new Set(drv.selected || []);
  $('drvCount').textContent = sets.length;
  const wasOpen = !!$('drvPick').querySelector('details[open]');
  const n = drv.all ? sets.length : chosen.size;
  const apply = (all, list) => saveDrivers(all, list);
  const names = () => sets.map((s) => s.name);
  const pick = [];
  pick.push(h('div', { class: 'sub mono' }, 'Folder: ' + drv.dir));
  if (!sets.length) {
    pick.push(emptyBox('chip', 'No driver folders yet', 'Create a folder for each driver inside the path above (for example Intel-NIC), copy the unpacked driver files into it, then press Rescan folder.'));
  } else {
    const all = h('input', { type: 'checkbox', checked: !!drv.all, onchange: (e) => (e.target.checked ? apply(true, names()) : apply(false, [])) });
    const rows = sets.map((s) => h('label', { class: 'check ddrow' },
      h('input', { type: 'checkbox', checked: drv.all || chosen.has(s.name), onchange: (e) => {
        const cur = new Set(drv.all ? names() : drv.selected);
        if (e.target.checked) cur.add(s.name); else cur.delete(s.name);
        apply(cur.size === sets.length, [...cur]);
      } }),
      h('span', { class: 'grow' }, h('b', {}, s.name), h('span', { class: 'meta' }, ' ' + s.infs + ' driver' + (s.infs === 1 ? '' : 's') + ' · ' + s.files + ' files · ' + fmtSize(s.size)))));
    const d = h('details', { class: 'ddown' },
      h('summary', { class: 'btn ghost ddsum' }, drv.all ? 'All driver folders (' + sets.length + ')' : n ? n + ' of ' + sets.length + ' selected' : 'None selected', ico('chev', 'sm')),
      h('div', { class: 'ddlist' }, h('label', { class: 'check ddrow ddall' }, all, h('span', { class: 'grow' }, h('b', {}, 'Select all'), h('span', { class: 'meta' }, ' includes folders you add later'))), rows));
    if (wasOpen) d.open = true;
    pick.push(d);
  }
  $('drvPick').replaceChildren(...pick);
  const p = drv.plan || { folders: 0, files: 0, bytes: 0, skipped: [] };
  const using = images.filter((im) => im.drivers).length, wins = images.filter((im) => im.mode === 'wimboot' || im.mode === 'winnt32').length;
  const out = [];
  if (sets.length) out.push(h('p', { class: 'sub' },
    n ? 'Will send ' + p.files + ' files from ' + p.folders + ' folder(s) (' + fmtSize(p.bytes) + ') to each Windows image that has Use drivers turned on. ' : 'Nothing selected, so Windows images get no extra drivers. ',
    wins ? using + ' of ' + wins + ' Windows image(s) use them.' : 'Add a Windows ISO to use them.'));
  for (const s of p.skipped || []) out.push(h('div', { class: 'note warn' }, ico('alert', 'sm'), ' Skipped ' + s));
  $('drvPlan').replaceChildren(...out);
  const tag = $('tagDrivers');
  tag.hidden = !n; tag.textContent = n;
}

// ---------- status ----------
function renderServices() {
  const list = serviceList();
  const on = list.filter((s) => s.state === 'on').length;
  const errors = list.filter((s) => s.state === 'error').length;
  const summary = $('svcSummary');
  summary.className = 'pill ' + (errors ? 'bad' : 'ok');
  summary.replaceChildren(h('span', { class: 'dot' }), on + ' of ' + list.length + ' running');

  const statePill = (s) => h('span', { class: 'pill ' + svcTone(s) },
    s.state === 'on' || s.state === 'idle' || s.state === 'error' ? h('span', { class: 'dot' }) : null,
    svcStateText(s));
  const rows = list.map((s) => [
    h('div', {},
      h('b', {}, s.name),
      s.summary ? h('div', { class: 'sub cellnote' }, s.summary) : null,
      s.detail && s.state !== 'on' ? h('div', { class: 'sub cellnote' }, s.detail) : null),
    statePill(s),
    h('div', {}, (s.addrs || []).length
      ? s.addrs.map((a) => h('div', { class: 'mono small' }, a))
      : h('span', { class: 'sub' }, s.state === 'on' ? 'Running' : '–')),
    h('div', {},
      svcTraffic(s),
      s.stats && s.stats.lastError ? h('div', { class: 'sub cellnote' }, 'Last error: ' + s.stats.lastError) : null),
    h('div', {}, svcLast(s)),
  ]);
  $('svcTable').replaceChildren(table('minmax(0,3fr) minmax(70px,.7fr) minmax(0,1.2fr) minmax(0,1fr) minmax(0,1fr)',
    ['Service', 'State', 'Listening on', 'Traffic', 'Last activity'], rows));
}

// ---------- dhcp ----------
let dhcpDirty = false;

function dhcpLeaseText(minutes) {
  const m = Number(minutes) || 0;
  if (!m) return '—';
  if (m % 1440 === 0) return (m / 1440) + (m === 1440 ? ' day' : ' days');
  if (m % 60 === 0) return (m / 60) + ' h';
  return m + ' min';
}

function dhcpFormValues() {
  return {
    poolStart: $('dhcpPoolStart').value.trim(),
    poolEnd: $('dhcpPoolEnd').value.trim(),
    gateway: $('dhcpGateway').value.trim(),
    dns: $('dhcpDns').value.trim(),
    domain: $('dhcpDomain').value.trim(),
    leaseMins: Math.max(0, Math.round(Number($('dhcpLeaseMins').value) || 0)),
  };
}

async function reloadDHCP(body, okMsg) {
  try {
    const r = await post('/api/dhcp', body);
    if (r.error) toast(r.error, true);
    else {
      if (okMsg) toast(okMsg);
      if (body && body.settings) {
        dhcpDirty = false;
        $('dhcpForm').dataset.sig = '';
      }
    }
  } catch (err) {
    toast(err.message, true);
  }
  refresh();
}

function renderDHCP() {
  const d = status.dhcp || {};
  const mode = d.mode || status.dhcpMode || 'proxy';
  const svc = serviceByID('dhcp') || {};
  const cfg = d.settings || {};
  const ifaces = d.interfaces || [];
  const custom = !!(cfg.poolStart || cfg.poolEnd || cfg.gateway || cfg.dns || cfg.domain || cfg.leaseMins);

  // hero: current mode and live state of the DHCP service
  const on = svc.state === 'on';
  const tone = svc.state === 'error' ? 'bad' : on ? 'ok' : 'off';
  const title = mode === 'server'
    ? (on ? 'Full DHCP server is leasing addresses' : 'Full DHCP server')
    : (on ? 'proxyDHCP is answering PXE boot requests' : 'proxyDHCP');
  const text = mode === 'server'
    ? 'Bootbeam hands out IP addresses, subnet mask, gateway, DNS and the PXE boot file' + (on && (status.ips || []).length ? ' on ' + status.ips.join(', ') : '') + '. Turn off any other DHCP server on these networks.'
    : 'Your router keeps assigning addresses. Bootbeam only tells PXE clients which boot file to load, so nothing else on the network changes.';
  $('dhcpHero').replaceChildren(...heroCard({ tone, pill: svc.state ? svcStateText(svc) : (mode === 'server' ? 'Full DHCP' : 'proxyDHCP'), title, text }, 'net', null));

  // mode select
  if (document.activeElement !== $('dhcpMode')) $('dhcpMode').value = mode;
  $('dhcpModeHint').textContent = mode === 'server'
    ? 'Full DHCP is selected: disable any router or other DHCP server on the selected networks. Addresses come from the pool and options below.'
    : 'ProxyDHCP is the default. Your router continues to assign client addresses.';

  // effective settings for each selected connection
  const pill = $('dhcpCustomPill');
  pill.textContent = custom ? 'Custom' : 'Automatic';
  pill.className = 'pill ' + (custom ? 'info' : '');
  $('dhcpIfaces').replaceChildren(...(ifaces.length ? [table('1.4fr 1.6fr .9fr 1.2fr .7fr',
    ['Connection / subnet', 'Pool', 'Gateway', 'DNS', 'Lease'], ifaces.map((v) => [
      h('div', {}, h('b', {}, v.name || 'Connection'), h('div', { class: 'sub mono small' }, v.ip),
        v.subnet ? h('div', { class: 'sub mono small' }, v.subnet) : null,
        v.error ? h('div', { class: 'sub err cellnote' }, v.error) : null),
      v.poolStart ? h('div', {},
        h('span', { class: 'mono' }, v.poolStart + ' – ' + v.poolEnd),
        v.auto ? h('span', { class: 'pill inl' }, 'auto') : null,
        v.domain ? h('div', { class: 'sub cellnote' }, 'domain ' + v.domain) : null) : h('span', { class: 'sub' }, '–'),
      v.gateway ? h('span', { class: 'mono' }, v.gateway) : h('span', { class: 'sub' }, 'None'),
      (v.dns || []).length ? h('span', { class: 'mono small' }, (v.dns || []).join(', ')) : h('span', { class: 'sub' }, 'None'),
      h('span', {}, dhcpLeaseText(v.leaseMins)),
    ]))] : [h('p', { class: 'sub' }, 'No network connection selected.')]));

  // form: fill from saved settings unless the user is editing
  const form = $('dhcpForm');
  const sig = JSON.stringify([mode, cfg]);
  if (!dhcpDirty && !form.contains(document.activeElement) && form.dataset.sig !== sig) {
    form.dataset.sig = sig;
    $('dhcpPoolStart').value = cfg.poolStart || '';
    $('dhcpPoolEnd').value = cfg.poolEnd || '';
    $('dhcpGateway').value = cfg.gateway || '';
    $('dhcpDns').value = cfg.dns || '';
    $('dhcpLeaseMins').value = cfg.leaseMins || '';
    $('dhcpDomain').value = cfg.domain || '';
  }

  // active leases
  const leases = d.leases || [];
  $('dhcpLeaseCount').textContent = leases.length;
  if (!leases.length) {
    $('dhcpLeases').replaceChildren(h('p', { class: 'sub' }, mode === 'server'
      ? (status.running ? 'No computer holds a lease right now.' : 'Turn the server on to start leasing addresses.')
      : 'Leases are only handed out in full DHCP mode.'));
    return;
  }
  $('dhcpLeases').replaceChildren(
    h('div', { class: 'dactions' },
      h('button', { class: 'btn ghost sm', type: 'button', onclick: () => reloadDHCP({ action: 'releaseAll' }, 'All leases released') }, 'Release all leases')),
    table('1.2fr 1.1fr 1.2fr 1.4fr .7fr', ['MAC address', 'IP address', 'Scope', 'Expires', ''], leases.map((l) => [
      h('span', { class: 'mono' }, l.mac),
      h('span', { class: 'mono' }, l.ip),
      h('span', { class: 'sub mono small' }, l.scope),
      h('div', {}, h('div', {}, new Date(l.expires).toLocaleString()),
        h('div', { class: 'sub small' }, (() => {
          const m = Math.max(0, Math.round((Date.parse(l.expires) - Date.now()) / 60000));
          return m < 1 ? 'in less than a minute' : 'in ' + dhcpLeaseText(m >= 1440 ? Math.round(m / 60) * 60 : m);
        })())),
      h('button', { class: 'btn ghost sm', type: 'button', onclick: () => reloadDHCP({ action: 'release', key: l.key }, 'Lease released') }, 'Release'),
    ])));
}

// ---------- mobile menu ----------
// On narrow screens the sidebar is a drawer. While it is open the page behind
// it is inert, so keyboard focus and screen readers stay inside the menu.
function setNav(open) {
  document.body.classList.toggle('navopen', open);
  $('menuBtn').setAttribute('aria-expanded', String(open));
  document.querySelector('.content').inert = open;
  document.querySelector('.topbar').inert = open;
  if (open) $('railClose').focus();
}
$('menuBtn').addEventListener('click', () => setNav(true));
$('railClose').addEventListener('click', () => { setNav(false); $('menuBtn').focus(); });
$('scrim').addEventListener('click', () => setNav(false));
$('nav').addEventListener('click', (e) => { if (e.target.closest('a')) setNav(false); });
document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && document.body.classList.contains('navopen')) setNav(false); });
matchMedia('(min-width: 861px)').addEventListener('change', (e) => { if (e.matches) setNav(false); });

// ---------- routing and rendering ----------
const VIEWS = {
  overview: ['Overview', renderOverview], computers: ['Computers', renderComputers], images: ['Images', renderImages],
  dhcp: ['DHCP', renderDHCP], http: ['HTTP', renderHTTP],
  drivers: ['Drivers', renderDrivers], smb: ['SMB', renderSMB], nfs: ['NFS', renderNFS], iscsi: ['iSCSI', renderISCSI], disks: ['Disks', renderDisks],
  status: ['Status', renderServices], activity: ['Activity', renderActivity], settings: ['Settings', renderSettings],
};
let view = 'overview', routeParts = [];

function route() {
  routeParts = location.hash.replace(/^#\/?/, '').split('/');
  view = VIEWS[routeParts[0]] ? routeParts[0] : 'overview';
  for (const name of Object.keys(VIEWS)) $('page-' + name).hidden = name !== view;
  document.querySelectorAll('#nav .navlink').forEach((a) => a.classList.toggle('active', a.dataset.view === view));
  setNav(false);
  document.title = (view === 'overview' ? '' : VIEWS[view][0] + ' - ') + 'Bootbeam';
  if (view === 'drivers') loadDrivers();
  if (loaded) renderAll();
  window.scrollTo(0, 0);
}

function renderAll() {
  renderRail();
  renderLamps();
  VIEWS[view][1]();
}
window.addEventListener('hashchange', route);
window.addEventListener('resize', () => { if (loaded && view === 'computers') renderComputers(); });
$('cSearch').addEventListener('input', renderComputers);

async function refresh() {
  if (stopping) return;
  try {
    const [freshStatus, freshImages, freshClients] = await Promise.all([api('/api/status'), api('/api/images'), api('/api/clients')]);
    status = freshStatus; clients = freshClients;
    // Keep the local order while a reorder is still being saved; a later poll
    // picks up the authoritative list from the server.
    if (!imageOrderSaving && !dragImageId) images = freshImages;
    fetchError = ''; loaded = true; offlineCount = 0;
    trackSpeed(); detectChanges();
  } catch (e) {
    fetchError = e.message;
    if (loaded && e instanceof TypeError) {
      offlineCount++;
      if (offlineCount >= 3) {
        showStopped('Connection to Bootbeam lost', 'Bootbeam may have stopped, or this dashboard cannot reach it. If you restarted Bootbeam, reload this page. Otherwise you can close this window.');
        return;
      }
    }
  }
  if (!loaded) { renderRail(); return; }
  renderAll();
  if (screenClient) {
    const live = clients.find((c) => c.mac && c.mac === screenClient.mac);
    if (live) { screenClient = live; updateScreenMeta(); }
  }
}

let pending = null;
function scheduleRefresh() { if (!stopping) { clearTimeout(pending); pending = setTimeout(refresh, 150); } }
try {
  evtSource = new EventSource(withToken('/api/events'));
  evtSource.onmessage = scheduleRefresh;
} catch (e) { /* polling still works */ }
// Poll as well: transfers move without any server event, and "active / idle" ages by itself.
setInterval(refresh, 2500);

route();
refresh();
loadDrivers();
loadUpdate();
