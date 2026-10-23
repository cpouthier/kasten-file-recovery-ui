'use strict';

// ---------- helpers ----------

const $ = (sel) => document.querySelector(sel);

const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

async function api(method, url, body) {
  const opts = { method, headers: {} };
  if (method !== 'GET') opts.headers['X-Requested-With'] = 'kasten-file-recovery-ui';
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(url, opts);
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

function humanBytes(n) {
  if (n == null) return '';
  if (n < 1024) return n + ' B';
  const u = ['KiB', 'MiB', 'GiB', 'TiB'];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
  return n.toFixed(n < 10 ? 1 : 0) + ' ' + u[i];
}

function fmtDate(s) {
  const d = new Date(s);
  if (isNaN(d)) return '';
  return d.toLocaleString(undefined, { year: 'numeric', month: 'short', day: '2-digit', hour: '2-digit', minute: '2-digit' });
}

function ago(s) {
  const sec = Math.round((Date.now() - new Date(s)) / 1000);
  if (sec < 60) return 'just now';
  const min = Math.round(sec / 60);
  if (min < 60) return min + ' min ago';
  const h = Math.round(min / 60);
  if (h < 48) return h + ' h ago';
  return Math.round(h / 24) + ' days ago';
}

function countdown(s) {
  const left = Math.max(0, Math.round((new Date(s) - Date.now()) / 1000));
  return Math.floor(left / 60) + ':' + String(left % 60).padStart(2, '0');
}

let toastTimer;
function toast(msg, isErr) {
  const t = $('#toast');
  t.textContent = msg;
  t.className = 'toast' + (isErr ? ' err' : '');
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.hidden = true; }, isErr ? 7000 : 3500);
}

const ICON = {
  dir: '<svg class="ico-dir" viewBox="0 0 24 24" fill="currentColor"><path d="M3 6.5A1.5 1.5 0 0 1 4.5 5h4.6l2 2h8.4A1.5 1.5 0 0 1 21 8.5v9a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 17.5z"/></svg>',
  file: '<svg class="ico-file" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7"><path d="M6 3h8l4 4v13a1 1 0 0 1-1 1H6a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1z"/><path d="M14 3v4h4"/></svg>',
  link: '<svg class="ico-link" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"><path d="M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1"/></svg>',
  disk: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><ellipse cx="12" cy="6" rx="8" ry="3"/><path d="M4 6v12c0 1.7 3.6 3 8 3s8-1.3 8-3V6"/><path d="M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3"/></svg>',
  download: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 4v11"/><path d="M7 10l5 5 5-5"/><path d="M5 20h14"/></svg>',
  restore: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M3 12a9 9 0 1 0 3-6.7"/><path d="M3 4v5h5"/></svg>',
  close: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M6 6l12 12M18 6L6 18"/></svg>',
  check: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"><path d="M5 12l5 5 9-10"/></svg>',
  auto: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="8"/><path d="M12 4a8 8 0 0 1 0 16z" fill="currentColor"/></svg>',
  light: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M2 12h2M20 12h2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/></svg>',
  dark: '<svg viewBox="0 0 24 24" fill="currentColor"><path d="M20 14.5A8 8 0 0 1 9.5 4a8 8 0 1 0 10.5 10.5z"/></svg>',
};

// ---------- state ----------

const S = {
  me: null,
  namespaces: [],
  nsFilter: '',
  ns: null,
  rps: [],
  rp: null,
  pvcs: null,
  sessions: [],
  current: null, // session id
  path: '/',
  entries: null,
  filesError: null,
  selected: new Set(),
  dialog: null, // restore dialog state
};

const ACTIVE = ['Starting', 'Processing', 'Resetting', 'Ready'];
const current = () => S.sessions.find((s) => s.id === S.current);

// ---------- theme ----------

const THEMES = ['auto', 'light', 'dark'];
function applyTheme(t) {
  if (t === 'auto') document.documentElement.removeAttribute('data-theme');
  else document.documentElement.setAttribute('data-theme', t);
  const b = $('#theme');
  b.innerHTML = ICON[t];
  b.title = 'Theme: ' + t;
}
let theme = 'auto';
try { theme = localStorage.getItem('kfr-theme') || 'auto'; } catch (e) { /* storage unavailable */ }
applyTheme(theme);
$('#theme').addEventListener('click', () => {
  theme = THEMES[(THEMES.indexOf(theme) + 1) % THEMES.length];
  try { localStorage.setItem('kfr-theme', theme); } catch (e) { /* ignore */ }
  applyTheme(theme);
});

// ---------- sidebar ----------

function renderNamespaces() {
  const list = $('#nsList');
  const f = S.nsFilter.toLowerCase();
  const items = S.namespaces.filter((n) => n.name.toLowerCase().includes(f));
  if (!S.namespaces.length) {
    list.innerHTML = '<li class="muted pad">No namespace with exported restore points.</li>';
    return;
  }
  list.innerHTML = items.map((n) => `
    <li class="item${n.name === S.ns && !S.current ? ' active' : ''}" data-act="ns" data-ns="${esc(n.name)}">
      <div class="item-main">
        <div class="item-name">${esc(n.name)}</div>
        <div class="item-sub">Latest export ${esc(ago(n.latest))}</div>
      </div>
      <span class="count" title="Exported restore points">${n.restorePoints}</span>
    </li>`).join('') || '<li class="muted pad">No match.</li>';
}

function stateBadge(s) {
  if (s.job && s.job.phase === 'Running') return '<span class="badge info"><span class="spin"></span>Restoring</span>';
  switch (s.state) {
    case 'Ready': return '<span class="badge ok">Ready</span>';
    case 'Failed': return '<span class="badge err">Failed</span>';
    case 'Expired': return '<span class="badge warn">Expired</span>';
    case 'Closed': return '<span class="badge">Closed</span>';
    default: return `<span class="badge info"><span class="spin"></span>${esc(s.state)}</span>`;
  }
}

function renderSessions() {
  const list = $('#sessList');
  if (!S.sessions.length) {
    list.innerHTML = '<li class="muted pad">No session. Pick a namespace, a restore point and a volume.</li>';
    return;
  }
  list.innerHTML = S.sessions.map((s) => `
    <li class="item${s.id === S.current ? ' active' : ''}" data-act="session" data-id="${esc(s.id)}">
      <div class="item-main">
        <div class="item-name">${esc(s.namespace)} / ${esc(s.pvc)}</div>
        <div class="item-sub">${esc(fmtDate(s.restorePointTime))}${s.state === 'Ready' && s.expiry ? ` · <span data-expiry="${esc(s.expiry)}">${countdown(s.expiry)}</span> left` : ''}</div>
      </div>
      ${stateBadge(s)}
    </li>`).join('');
}

// ---------- main views ----------

function renderMain() {
  const main = $('#main');
  const sess = current();
  if (sess) { main.innerHTML = sessionView(sess); return; }
  if (S.ns) { main.innerHTML = namespaceView(); return; }
  main.innerHTML = `
    <div class="empty">
      <h1>Restore files from Veeam Kasten exports</h1>
      <div class="muted">Browse the content of an exported volume without restoring the whole application, then download files or write them back to the live PVC.</div>
      <div class="steps">
        <div class="card"><div class="step-num">1</div><b>Pick a namespace</b><div class="muted">Only namespaces with exported restore points that carry volume data are listed.</div></div>
        <div class="card"><div class="step-num">2</div><b>Open a session</b><div class="muted">Choose a restore point and a volume. Veeam Kasten mounts it read-only in a File Recovery Session.</div></div>
        <div class="card"><div class="step-num">3</div><b>Recover files</b><div class="muted">Download files, or restore them in place or into a new folder of the live volume.</div></div>
      </div>
    </div>`;
}

function namespaceView() {
  const rps = S.rps.map((rp) => `
    <li class="rp${S.rp === rp.name ? ' active' : ''}" data-act="rp" data-rp="${esc(rp.name)}">
      <span class="dot"></span>
      <div class="item-main">
        <div class="rp-date">${esc(fmtDate(rp.time))} <span class="muted" style="font-weight:400">· ${esc(ago(rp.time))}</span></div>
        <div class="rp-meta">${esc(rp.name)}${rp.policy ? ' · policy ' + esc(rp.policy) : ''}${rp.exportProfile ? ' · ' + esc(rp.exportProfile) : ''}</div>
      </div>
    </li>`).join('');
  let pvcPanel;
  if (!S.rp) {
    pvcPanel = '<div class="card card-pad muted">Select a restore point to see its volumes.</div>';
  } else if (S.pvcs === null) {
    pvcPanel = '<div class="card card-pad muted"><span class="badge info"><span class="spin"></span>Loading volumes</span></div>';
  } else if (!S.pvcs.length) {
    pvcPanel = '<div class="card card-pad muted">This restore point has no volume.</div>';
  } else {
    pvcPanel = '<div class="card">' + S.pvcs.map((p) => `
      <div class="pvc">
        <div class="pvc-icon">${ICON.disk}</div>
        <div class="item-main">
          <div class="item-name"><b>${esc(p.name)}</b></div>
          <div class="item-sub">${esc([p.size, p.storageClass, p.volumeMode].filter(Boolean).join(' · '))}${p.exists ? '' : ' · <span style="color:var(--warn)">PVC deleted since the backup</span>'}</div>
        </div>
        <button class="btn primary sm" data-act="open" data-pvc="${esc(p.name)}">Browse files</button>
      </div>`).join('') + '</div>';
  }
  return `
    <h1>${esc(S.ns)}</h1>
    <div class="subtitle">${S.rps.length} exported restore point${S.rps.length > 1 ? 's' : ''}</div>
    <div class="grid-2">
      <div><h2>Restore points</h2><div class="card"><ul class="rp-list">${rps || '<li class="muted pad">Loading...</li>'}</ul></div></div>
      <div><h2>Volumes</h2>${pvcPanel}
        <div class="notice info" style="margin-top:14px">Opening a session asks Veeam Kasten to mount the exported volume read-only. Nothing changes in the application until you restore files.</div>
      </div>
    </div>`;
}

const STEPS = [
  ['ValidatedSpec', 'Request validated'],
  ['CreatedPod', 'Recovery pod started'],
  ['StartedSession', 'Volume mounted from the export'],
  ['CreatedService', 'SFTP service created'],
  ['IsActive', 'Session ready'],
];

function sessionView(s) {
  const head = `
    <div class="session-head">
      <div class="grow">
        <h1>${esc(s.namespace)} / ${esc(s.pvc)}</h1>
        <div class="kv">
          <span>Restore point <b>${esc(fmtDate(s.restorePointTime))}</b></span>
          <span class="hide-sm">${esc(s.restorePoint)}</span>
          ${s.state === 'Ready' && s.expiry ? `<span>Expires in <b data-expiry="${esc(s.expiry)}">${countdown(s.expiry)}</b></span>` : ''}
        </div>
      </div>
      ${stateBadge(s)}
      ${ACTIVE.includes(s.state) ? `<button class="btn" data-act="close">${ICON.close}Close session</button>` : `<button class="btn" data-act="dismiss">Dismiss</button>`}
    </div>`;

  if (s.state === 'Failed' || s.state === 'Expired' || s.state === 'Closed') {
    return head + `<div class="notice ${s.state === 'Failed' ? 'err' : 'warn'}">${esc(s.message || s.state)}</div>`;
  }
  if (s.state !== 'Ready') {
    const done = new Set(s.conditions.filter((c) => c.status === 'True').map((c) => c.type));
    let currentMarked = false;
    const items = STEPS.map(([type, label]) => {
      let cls = '';
      if (done.has(type)) cls = 'done';
      else if (!currentMarked) { cls = 'current'; currentMarked = true; }
      return `<li><span class="check ${cls}">${cls === 'done' ? ICON.check : cls === 'current' ? '<span class="spin"></span>' : ''}</span>${esc(label)}</li>`;
    }).join('');
    return head + `<div class="card card-pad" style="max-width:520px">
      <h2>Preparing the session</h2>
      <div class="muted" style="margin-bottom:8px">Veeam Kasten is mounting the volume from the export location. This usually takes one to three minutes.</div>
      <ul class="progress-steps">${items}</ul></div>`;
  }
  return head + browserView(s);
}

function crumbs() {
  const parts = S.path.split('/').filter(Boolean);
  let acc = '';
  const links = [`<a data-act="cd" data-path="/">${esc(current().pvc)}</a>`];
  for (const p of parts) {
    acc += '/' + p;
    links.push('<span class="sep">/</span>', `<a data-act="cd" data-path="${esc(acc)}">${esc(p)}</a>`);
  }
  return links.join('');
}

function browserView(s) {
  const running = s.job && s.job.phase === 'Running';
  const n = S.selected.size;
  let body;
  if (S.filesError) {
    body = `<div class="card-pad"><div class="notice err">${esc(S.filesError)}</div></div>`;
  } else if (S.entries === null) {
    body = '<div class="card-pad"><span class="badge info"><span class="spin"></span>Loading</span></div>';
  } else if (!S.entries.length) {
    body = '<div class="card-pad muted">Empty directory.</div>';
  } else {
    const all = S.entries.every((e) => S.selected.has(e.path));
    body = `<div class="table-wrap"><table class="files">
      <thead><tr>
        <th><input type="checkbox" data-act="selall" ${all ? 'checked' : ''} aria-label="Select all"></th>
        <th>Name</th><th class="num">Size</th><th>Modified</th><th class="hide-sm">Owner</th><th class="hide-sm">Mode</th><th></th>
      </tr></thead><tbody>
      ${S.entries.map((e) => `
        <tr class="${S.selected.has(e.path) ? 'sel' : ''}">
          <td>${e.type === 'other' ? '' : `<input type="checkbox" data-act="sel" data-path="${esc(e.path)}" ${S.selected.has(e.path) ? 'checked' : ''} aria-label="Select">`}</td>
          <td class="name"><span class="fname ${e.type}" ${e.type === 'dir' ? `data-act="cd" data-path="${esc(e.path)}"` : ''} title="${esc(e.name)}">${ICON[e.type] || ICON.file}<span>${esc(e.name)}</span>${e.link ? `<span class="muted">→ ${esc(e.link)}</span>` : ''}</span></td>
          <td class="num mono">${e.type === 'file' ? humanBytes(e.size) : ''}</td>
          <td class="mono">${esc(fmtDate(e.modTime))}</td>
          <td class="mono hide-sm">${e.uid}:${e.gid}</td>
          <td class="mono hide-sm">${esc(e.mode)}</td>
          <td>${e.type === 'file' || e.type === 'dir' ? `<a class="btn sm" href="${downloadURL(e.path)}" title="${e.type === 'dir' ? 'Download as .tar.gz' : 'Download'}">${ICON.download}</a>` : ''}</td>
        </tr>`).join('')}
      </tbody></table></div>`;
  }
  const jobNotice = s.job && !running && !S.dialog ? (s.job.phase === 'Succeeded'
    ? `<div class="notice ok">Last restore succeeded: ${s.job.files} file(s), ${humanBytes(s.job.bytes)} written to ${esc(s.job.destination)}.</div>`
    : `<div class="notice err">Last restore failed: ${esc(s.job.error)}</div>`) : '';
  return `${jobNotice}<div class="card">
    <div class="toolbar">
      <div class="crumbs">${crumbs()}</div>
      <span class="muted">${n ? n + ' selected' : ''}</span>
      ${n ? '<button class="btn sm" data-act="clearsel">Clear</button>' : ''}
      <button class="btn primary" data-act="restore" ${n && !running ? '' : 'disabled'}>${ICON.restore}Restore${n ? ' ' + n : ''}</button>
    </div>
    ${body}
  </div>
  <div class="muted" style="margin-top:10px;font-size:12.5px">Host key ${esc(s.hostKeyFingerprint || '')}</div>`;
}

function downloadURL(path) {
  return `/api/sessions/${encodeURIComponent(S.current)}/download?path=${encodeURIComponent(path)}`;
}

// ---------- restore dialog ----------

async function openRestore() {
  const s = current();
  S.dialog = { loading: true, paths: [...S.selected].sort(), destination: 'folder', method: null, confirm: false };
  renderDialog();
  $('#restoreDialog').showModal();
  try {
    const r = await api('GET', `/api/sessions/${encodeURIComponent(s.id)}/targets`);
    S.dialog.targets = r.targets;
    S.dialog.allowed = r.allowed;
    const opts = methodOptions(r.targets, S.dialog.paths);
    const first = opts.find((o) => !o.disabled);
    S.dialog.method = first ? first.key : null;
  } catch (e) {
    S.dialog.error = e.message;
  }
  S.dialog.loading = false;
  renderDialog();
}

// insideSubPath tells whether every selected path is visible through a
// mount of the volume with that subPath.
function insideSubPath(paths, subPath) {
  const sub = '/' + (subPath || '').replace(/^\/+|\/+$/g, '');
  if (sub === '/') return true;
  return paths.every((p) => p === sub || p.startsWith(sub + '/'));
}

function methodOptions(t, paths) {
  const opts = [];
  for (const m of t.execEnabled ? t.mounts : []) {
    const outside = !insideSubPath(paths, m.subPath);
    opts.push({
      key: `exec|${m.pod}|${m.container}|${m.mountPath}`,
      title: `Through the running pod ${m.pod}`,
      sub: `Streams the files into container <b>${esc(m.container)}</b> at <b>${esc(m.mountPath)}</b>${m.subPath ? ` (subPath ${esc(m.subPath)})` : ''}. No downtime, the container image must provide <code>tar</code>.`,
      disabled: m.readOnly || outside,
      note: m.readOnly ? 'Mounted read-only' : outside ? 'Selection outside of the subPath' : '',
    });
  }
  if (!t.helperEnabled) return opts;
  let sub;
  if (t.workload) {
    sub = `Scales ${esc(t.workload.kind)} <b>${esc(t.workload.name)}</b> from ${t.workload.replicas} to 0, writes the files from a temporary pod, then scales it back. Use it when the image has no <code>tar</code> or the volume is mounted read-only.`;
  } else {
    sub = 'The volume is not mounted by any pod, a temporary pod mounts it and writes the files.';
  }
  opts.push({
    key: 'helper',
    title: t.workload ? 'Stop the application and use a temporary pod' : 'Temporary pod',
    sub,
    disabled: !t.canHelper,
    note: t.canHelper ? '' : `Also mounted by ${t.otherPods.join(', ')}`,
  });
  return opts;
}

function renderDialog() {
  const d = S.dialog;
  const el = $('#restoreDialog');
  if (!d) return;
  const s = current();
  const job = s && s.job;
  if (d.started && job) { el.innerHTML = progressDialog(job); return; }

  const shown = d.paths.slice(0, 8).map(esc).join('\n') + (d.paths.length > 8 ? `\n... and ${d.paths.length - 8} more` : '');
  let body = `<div class="field-title" style="margin-top:4px">Selection</div><div class="paths" style="white-space:pre">${shown}</div>`;
  if (d.loading) {
    body += '<div style="margin:16px 0"><span class="badge info"><span class="spin"></span>Checking how the volume is mounted</span></div>';
  } else if (d.error) {
    body += `<div class="notice err">${esc(d.error)}</div>`;
  } else if (!d.targets.pvcExists) {
    body += `<div class="notice warn">PVC ${esc(s.pvc)} no longer exists in ${esc(s.namespace)}. Download the files instead, or restore the application with Veeam Kasten first.</div>`;
  } else if (!d.targets.execEnabled && !d.targets.helperEnabled) {
    body += '<div class="notice warn">Restoring to the volume is disabled on this installation, download the files instead.</div>';
  } else {
    if (!d.allowed) body += '<div class="notice err">You are not allowed to restore in this namespace (Veeam Kasten restore permission required).</div>';
    body += `<div class="field-title">Destination</div>
      ${option('dest', 'folder', d.destination === 'folder', 'Into a new folder', 'Creates <code>restored-&lt;date&gt;/</code> at the root of the mounted volume and keeps the original tree. The live files are not touched.')}
      ${option('dest', 'original', d.destination === 'original', 'Original location', 'Overwrites the live files with the backup version. Files that exist only in the live volume are kept.')}
      <div class="field-title">Method</div>
      ${methodOptions(d.targets, d.paths).map((o) => option('method', o.key, d.method === o.key, o.title + (o.note ? ` <span class="badge warn">${esc(o.note)}</span>` : ''), o.sub, o.disabled)).join('')}`;
    if (d.destination === 'original') {
      body += `<label class="notice warn" style="cursor:pointer"><input type="checkbox" data-act="confirm" ${d.confirm ? 'checked' : ''}> I understand that the selected files will be overwritten in the live volume. Applications that keep files open (databases) should be stopped first.</label>`;
    }
  }
  const can = !d.loading && !d.error && d.targets && d.targets.pvcExists && d.allowed && d.method && (d.destination === 'folder' || d.confirm);
  if (d.targets && !d.method && (d.targets.execEnabled || d.targets.helperEnabled) && d.targets.pvcExists) {
    body += '<div class="notice warn">No restore method is available for this volume right now.</div>';
  }
  el.innerHTML = `
    <div class="dialog-head"><h2>Restore ${d.paths.length} item${d.paths.length > 1 ? 's' : ''} to ${esc(s.pvc)}</h2></div>
    <div class="dialog-body">${body}</div>
    <div class="dialog-foot">
      <button class="btn" data-act="dlg-cancel">Cancel</button>
      <button class="btn primary" data-act="dlg-start" ${can ? '' : 'disabled'}>${ICON.restore}Restore</button>
    </div>`;
}

function option(group, value, checked, title, sub, disabled) {
  return `<label class="option${checked ? ' checked' : ''}${disabled ? ' disabled' : ''}">
    <input type="radio" name="${group}" value="${esc(value)}" data-act="${group}" ${checked ? 'checked' : ''} ${disabled ? 'disabled' : ''}>
    <div><div><b>${title}</b></div><div class="opt-sub">${sub}</div></div>
  </label>`;
}

function progressDialog(job) {
  const pct = job.totalBytes > 0 ? Math.min(100, Math.round(job.bytes / job.totalBytes * 100)) : (job.phase === 'Running' ? 0 : 100);
  let status;
  if (job.phase === 'Running') status = `<span class="badge info"><span class="spin"></span>${esc(job.step)}</span>`;
  else if (job.phase === 'Succeeded') status = '<div class="notice ok">Restore completed.</div>';
  else status = `<div class="notice err">${esc(job.error)}</div>`;
  return `
    <div class="dialog-head"><h2>${job.phase === 'Running' ? 'Restoring' : 'Restore ' + job.phase.toLowerCase()}</h2></div>
    <div class="dialog-body">
      ${status}
      <div class="bar"><div style="width:${pct}%"></div></div>
      <div class="muted">${job.files} / ${job.totalFiles} files · ${humanBytes(job.bytes)} / ${humanBytes(job.totalBytes)}${job.destination ? ' · ' + esc(job.destination) : ''}</div>
      <pre class="log">${esc(job.log.join('\n'))}</pre>
    </div>
    <div class="dialog-foot">
      <button class="btn${job.phase === 'Running' ? '' : ' primary'}" data-act="dlg-cancel" ${job.phase === 'Running' ? 'disabled' : ''}>Close</button>
    </div>`;
}

async function startRestore() {
  const d = S.dialog;
  const [kind, pod, container, mountPath] = d.method.split('|');
  const body = { paths: d.paths, destination: d.destination, method: kind };
  if (kind === 'exec') Object.assign(body, { pod, container, mountPath });
  try {
    const sess = await api('POST', `/api/sessions/${encodeURIComponent(S.current)}/restore`, body);
    d.started = true;
    upsertSession(sess);
    renderDialog();
  } catch (e) {
    toast(e.message, true);
  }
}

// ---------- data loading ----------

async function loadNamespaces() {
  try {
    S.namespaces = await api('GET', '/api/namespaces');
  } catch (e) {
    $('#nsList').innerHTML = `<li class="pad" style="color:var(--danger)">${esc(e.message)}</li>`;
    return;
  }
  renderNamespaces();
}

async function selectNamespace(ns) {
  S.ns = ns; S.rp = null; S.pvcs = null; S.rps = []; S.current = null;
  renderAll();
  try {
    S.rps = await api('GET', `/api/namespaces/${encodeURIComponent(ns)}/restorepoints`);
    if (S.rps.length) return selectRestorePoint(S.rps[0].name);
  } catch (e) { toast(e.message, true); }
  renderMain();
}

async function selectRestorePoint(rp) {
  S.rp = rp; S.pvcs = null;
  renderMain();
  try {
    const pvcs = await api('GET', `/api/namespaces/${encodeURIComponent(S.ns)}/restorepoints/${encodeURIComponent(rp)}/pvcs`);
    if (S.rp === rp) S.pvcs = pvcs;
  } catch (e) {
    S.pvcs = [];
    toast(e.message, true);
  }
  renderMain();
}

async function openSession(pvc) {
  try {
    const sess = await api('POST', '/api/sessions', { namespace: S.ns, restorePoint: S.rp, pvc });
    upsertSession(sess);
    selectSession(sess.id);
  } catch (e) { toast(e.message, true); }
}

function upsertSession(sess) {
  const i = S.sessions.findIndex((s) => s.id === sess.id);
  if (i >= 0) S.sessions[i] = sess; else S.sessions.unshift(sess);
}

function selectSession(id) {
  if (S.current !== id) { S.path = '/'; S.entries = null; S.filesError = null; S.selected.clear(); }
  S.current = id;
  renderAll();
  const s = current();
  if (s && s.state === 'Ready') loadFiles();
}

async function loadFiles() {
  const s = current();
  if (!s) return;
  const id = s.id, path = S.path;
  S.entries = null; S.filesError = null;
  renderMain();
  try {
    const entries = await api('GET', `/api/sessions/${encodeURIComponent(id)}/files?path=${encodeURIComponent(path)}`);
    if (S.current === id && S.path === path) S.entries = entries;
  } catch (e) {
    if (S.current === id) S.filesError = e.message;
  }
  renderMain();
}

async function refreshSessions() {
  let list;
  try { list = await api('GET', '/api/sessions'); } catch (e) { return; }
  const before = current();
  S.sessions = list;
  const after = current();
  renderSessions();
  if (S.dialog && S.dialog.started) renderDialog();
  if (!after) {
    if (before) { S.current = null; renderMain(); }
    return;
  }
  const changed = !before || before.state !== after.state || JSON.stringify(before.conditions) !== JSON.stringify(after.conditions)
    || (before.job && before.job.phase) !== (after.job && after.job.phase);
  if (changed) {
    if (after.state === 'Ready' && (!before || before.state !== 'Ready')) loadFiles();
    else renderMain();
  }
}

function renderAll() { renderNamespaces(); renderSessions(); renderMain(); }

// ---------- events ----------

$('#nsFilter').addEventListener('input', (e) => { S.nsFilter = e.target.value; renderNamespaces(); });

document.addEventListener('click', async (e) => {
  const el = e.target.closest('[data-act]');
  if (!el) return;
  const act = el.dataset.act;
  switch (act) {
    case 'ns': selectNamespace(el.dataset.ns); break;
    case 'rp': selectRestorePoint(el.dataset.rp); break;
    case 'open': el.disabled = true; await openSession(el.dataset.pvc); el.disabled = false; break;
    case 'session': selectSession(el.dataset.id); break;
    case 'cd': S.path = el.dataset.path; S.selected.clear(); loadFiles(); break;
    case 'clearsel': S.selected.clear(); renderMain(); break;
    case 'restore': openRestore(); break;
    case 'close':
      if (!confirm('Close this session? Veeam Kasten unmounts the volume.')) return;
      try {
        await api('DELETE', `/api/sessions/${encodeURIComponent(S.current)}`);
        S.sessions = S.sessions.filter((s) => s.id !== S.current);
        S.current = null;
        renderAll();
      } catch (err) { toast(err.message, true); }
      break;
    case 'dismiss':
      S.sessions = S.sessions.filter((s) => s.id !== S.current);
      S.current = null;
      renderAll();
      break;
    case 'dlg-cancel':
      $('#restoreDialog').close();
      break;
    case 'dlg-start': startRestore(); break;
  }
});

document.addEventListener('change', (e) => {
  const el = e.target;
  const act = el.dataset && el.dataset.act;
  if (act === 'sel') {
    if (el.checked) S.selected.add(el.dataset.path); else S.selected.delete(el.dataset.path);
    renderMain();
  } else if (act === 'selall') {
    for (const en of S.entries || []) {
      if (en.type === 'other') continue;
      if (el.checked) S.selected.add(en.path); else S.selected.delete(en.path);
    }
    renderMain();
  } else if (act === 'dest') {
    S.dialog.destination = el.value; S.dialog.confirm = false; renderDialog();
  } else if (act === 'method') {
    S.dialog.method = el.value; renderDialog();
  } else if (act === 'confirm') {
    S.dialog.confirm = el.checked; renderDialog();
  }
});

$('#restoreDialog').addEventListener('close', () => {
  const finished = S.dialog && S.dialog.started;
  S.dialog = null;
  if (finished) { S.selected.clear(); loadFiles(); } else renderMain();
});

setInterval(() => {
  document.querySelectorAll('[data-expiry]').forEach((el) => { el.textContent = countdown(el.dataset.expiry); });
}, 1000);
setInterval(refreshSessions, 2000);
setInterval(loadNamespaces, 60000);

(async function init() {
  try {
    S.me = await api('GET', '/api/me');
    if (S.me.clusterName) { $('#cluster').textContent = S.me.clusterName; $('#cluster').hidden = false; }
    if (S.me.authMode === 'oidc') { $('#user').textContent = S.me.identity.user; $('#user').hidden = false; }
    document.title = 'Kasten File Recovery' + (S.me.clusterName ? ' · ' + S.me.clusterName : '');
  } catch (e) { toast(e.message, true); }
  renderAll();
  await Promise.all([loadNamespaces(), refreshSessions()]);
})();
