const initialTab = ['queue', 'library', 'wrapper'].includes(location.pathname.slice(1)) ? location.pathname.slice(1) : 'queue';
const state = {
  tab: initialTab,
  snapshot: null,
  jobs: new Map(),
  log: [],
  seq: 0,
  ws: null,
  stats: null,
  addForm: {urls: '', codec: 'alac', language: '', force: false},
  enqueueingJobs: false,
  enqueueMessage: '',
  activeHasMore: false,
  activeAfterId: '',
  history: [],
  historyHasMore: false,
  historyBeforeId: '',
  historyLoaded: false,
  historyPending: new Set(),
};

const app = document.getElementById('app');
const activeStatuses = new Set(['queued', 'waiting', 'running']);
const esc = value => String(value ?? '').replace(/[&<>"']/g, char => ({'&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'}[char]));
const number = value => new Intl.NumberFormat().format(value || 0);
const bytes = value => {
  if (value == null) return 'unknown';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let size = Number(value), unit = 0;
  while (size >= 1024 && unit < units.length - 1) { size /= 1024; unit++; }
  return `${size.toFixed(size >= 10 || unit === 0 ? 0 : 1)} ${units[unit]}`;
};

async function api(path, options = {}) {
  if (options.body && !options.headers) options.headers = {'Content-Type': 'application/json'};
  const response = await fetch(path, {credentials: 'same-origin', ...options});
  if (response.status === 401) {
    location.href = '/login';
    throw new Error('unauthorized');
  }
  const text = await response.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = text; }
  if (!response.ok) {
    const error = new Error((data && data.detail) || response.statusText);
    error.data = data;
    throw error;
  }
  return data;
}
const post = (path, body) => api(path, {method: 'POST', body: body == null ? null : JSON.stringify(body)});
const del = path => api(path, {method: 'DELETE'});

function renderShell() {
  app.innerHTML = `
    <header class="bar"><div class="bar-inner">
      <a class="brand" href="/">amd-hub</a>
      <nav class="tabs">
        <button data-tab="queue">Queue</button>
        <button data-tab="library">Library</button>
        <button data-tab="wrapper">Wrapper</button>
      </nav>
      <form class="logout" method="post" action="/logout"><button>Log out</button></form>
    </div></header>
    <div id="health"></div>
    <main class="wrap" id="main"></main>`;
  for (const button of app.querySelectorAll('[data-tab]')) {
    button.onclick = () => {
      state.tab = button.dataset.tab;
      history.replaceState(null, '', state.tab === 'queue' ? '/queue' : `/${state.tab}`);
      render();
    };
  }
  render();
}

function render() {
  for (const button of app.querySelectorAll('[data-tab]')) button.classList.toggle('active', button.dataset.tab === state.tab);
  if (state.tab === 'library') renderLibrary();
  else if (state.tab === 'wrapper') renderWrapper();
  else renderQueue();
}

function summaryCards(counts) {
  const throughput = state.stats?.throughput || {};
  const disk = state.stats?.disk;
  const library = state.stats?.library || {};
  const running = counts.running || 0;
  const queued = (counts.queued || 0) + (counts.waiting || 0);
  const done = counts.done || 0;
  const failed = counts.failed || 0;
  const skipped = counts.skipped || 0;
  return `
    <div class="card"><span class="muted">queue</span><b>${number(running)}</b><div class="card-detail">running · ${number(queued)} waiting</div></div>
    <div class="card"><span class="muted">results</span><b>${number(done)}</b><div class="card-detail">done · ${number(failed)} failed · ${number(skipped)} skipped</div></div>
    <div class="card"><span class="muted">throughput</span><b>${number(throughput.done_5m)}<span class="card-sub">/${number(throughput.processed_5m)}</span></b><div class="card-detail">done/processed · 5 min</div></div>
    <div class="card"><span class="muted">capacity</span><b>${disk ? bytes(disk.free) : 'unknown'}</b><div class="card-detail">free · ${library.scanning ? 'scanning library' : `${number(library.albums)} albums`}</div></div>`;
}

function progressText(job) {
  const hasProgress = typeof job.progress === 'number' && Number.isFinite(job.progress);
  const progress = hasProgress ? job.progress : 0;
  if (!hasProgress) {
    if (job.status === 'queued') return 'waiting in queue';
    if (job.status === 'waiting') return 'waiting for wrapper';
    if (job.status === 'running') return job.bytes_done ? `${bytes(job.bytes_done)} downloaded` : 'starting download';
    return '';
  }
  const parts = [`${Math.round(progress * 100)}%`];
  if (job.bytes_total) parts.push(`${bytes(job.bytes_done || 0)} / ${bytes(job.bytes_total)}`);
  else if (job.bytes_done) parts.push(`${bytes(job.bytes_done)} downloaded`);
  if (job.status === 'running' && progress > 0.01 && job.started_at) {
    const elapsed = Date.now() - Date.parse(job.started_at);
    if (Number.isFinite(elapsed) && elapsed > 0) {
      const remaining = elapsed * (1 - progress) / progress;
      parts.push(`ETA ${Math.max(1, Math.round(remaining / 60000))} min`);
    }
  }
  return parts.join(' · ');
}

function jobMeta(job) {
  return [job.adam_id ? `adam ${job.adam_id}` : '', job.url_type || '', job.language || '']
    .filter(Boolean)
    .join(' · ');
}

function jobRow(job) {
  const active = activeStatuses.has(job.status);
  const terminal = !active;
  const hasProgress = typeof job.progress === 'number' && Number.isFinite(job.progress);
  const showProgressBar = hasProgress || job.status === 'running';
  const detail = `${job.skip_reason ? `<div class="warn small">${esc(job.skip_reason)}</div>` : ''}${job.error ? `<div class="bad small">${esc(job.error)}</div>` : ''}`;
  const text = progressText(job);
  return `<tr id="job-${job.id}" class="${esc(job.status)}">
    <td>${job.id}</td>
    <td class="track-cell"><span class="track-title" title="${esc(job.url)}">${esc(job.title || job.adam_id || job.url)}</span><div class="track-meta">${esc(jobMeta(job))}</div>${detail}</td>
    <td><span class="status-badge status-${esc(job.status)}">${esc(job.status)}</span></td>
    <td>${esc(job.codec)}</td>
    <td class="progress-cell">${showProgressBar ? `<progress max="1" ${hasProgress ? `value="${job.progress}"` : ''}></progress>` : ''}${text ? `<div class="progress-text">${text}</div>` : ''}</td>
    <td class="actions">
      ${terminal ? `<button data-retry="${job.id}">Retry</button>` : ''}
      ${job.status === 'queued' || job.status === 'waiting' ? `<button data-cancel="${job.id}">Cancel</button><button data-cancel-batch="${esc(job.url)}" title="Cancel all jobs for this parent URL">Batch</button>` : ''}
    </td>
  </tr>`;
}

function jobsTable(jobs, emptyText) {
  if (!jobs.length) return `<tr><td colspan="6" class="muted">${esc(emptyText)}</td></tr>`;
  return jobs.map(jobRow).join('');
}

function syncAddForm() {
  state.addForm = {
    urls: document.getElementById('urls').value,
    codec: document.getElementById('codec').value,
    language: document.getElementById('language').value,
    force: document.getElementById('force').checked,
  };
}

function restoreAddForm() {
  document.getElementById('urls').value = state.addForm.urls;
  document.getElementById('codec').value = state.addForm.codec;
  document.getElementById('language').value = state.addForm.language;
  document.getElementById('force').checked = state.addForm.force;
  for (const element of ['urls', 'codec', 'language', 'force'].map(id => document.getElementById(id))) element.oninput = syncAddForm;
}

function renderQueue() {
  const snapshot = state.snapshot || {};
  const counts = snapshot.counts || {};
  const jobs = [...state.jobs.values()].sort((a, b) => a.id - b.id);
  const active = jobs.filter(job => activeStatuses.has(job.status));
  const terminal = jobs.filter(job => !activeStatuses.has(job.status));
  document.getElementById('main').innerHTML = `
    <section class="grid cards">${summaryCards(counts)}</section>
    <section class="panel stack mt">
      <h2>Add downloads</h2>
      <form id="add-form" class="add-form">
        <textarea id="urls" placeholder="Apple Music URLs, one per line" ${state.enqueueingJobs ? 'disabled' : ''}></textarea>
        <div class="form-side">
          <label class="field"><span>Codec</span><select id="codec" ${state.enqueueingJobs ? 'disabled' : ''}><option>alac</option><option>aac</option><option>aac-legacy</option><option>ec3</option><option>ac3</option><option>aac-binaural</option><option>aac-downmix</option></select></label>
          <label class="field"><span>Language</span><input id="language" placeholder="auto" ${state.enqueueingJobs ? 'disabled' : ''}></label>
          <label class="check-field"><input id="force" type="checkbox" ${state.enqueueingJobs ? 'disabled' : ''}> force existing files</label>
          <button class="primary queue-submit" ${state.enqueueingJobs ? 'disabled' : ''}>${state.enqueueingJobs ? 'Queueing…' : 'Queue downloads'}</button>
        </div>
        <div class="queue-actions">
          <button type="button" id="pause">${snapshot.queue_paused ? 'Resume queue' : 'Pause queue'}</button>
          <button type="button" id="requeue-failed">Requeue failed</button>
          <button type="button" id="clearf">Clear finished</button>
          <button type="button" id="clearp">Clear pending</button>
        </div>
        <div class="export-links">
          <span>Export</span>
          <a href="/api/jobs/export?kind=queue&format=csv">queue CSV</a>
          <a href="/api/jobs/export?kind=queue&format=json">queue JSON</a>
          <a href="/api/jobs/export?kind=history&format=csv">history CSV</a>
          <a href="/api/jobs/export?kind=history&format=json">history JSON</a>
        </div>
        <div class="muted field-wide" id="enqueue-result">${esc(state.enqueueMessage)}</div>
      </form>
    </section>
    <section class="panel mt">
      <div class="panel-heading"><h2>Active jobs</h2><div class="row">${state.activeHasMore ? '<button id="more-active">Load more active</button>' : ''}</div></div>
      <div class="table-shell"><table class="jobs-table"><thead><tr><th>ID</th><th>Track</th><th>Status</th><th>Codec</th><th>Progress</th><th></th></tr></thead><tbody id="active-body">${jobsTable(active, 'No active jobs')}</tbody></table></div>
    </section>
    <section class="panel mt">
      <div class="panel-heading"><h2>Terminal history</h2><div class="row"><button id="load-history">${state.historyLoaded ? 'Reload history' : 'Load history'}</button>${state.historyHasMore ? '<button id="more-history">Load older</button>' : ''}</div></div>
      <div class="table-shell"><table class="jobs-table"><thead><tr><th>ID</th><th>Track</th><th>Status</th><th>Codec</th><th>Progress</th><th></th></tr></thead><tbody id="history-body">${jobsTable(state.history.length ? state.history : terminal, state.historyLoaded ? 'No terminal history' : 'Recent terminal jobs appear here')}</tbody></table></div>
    </section>
    <section class="panel mt"><h2>Log</h2><div class="log">${state.log.map(line => `<div>${esc(line)}</div>`).join('')}</div></section>`;

  restoreAddForm();
  document.getElementById('add-form').onsubmit = submitJobs;
  document.getElementById('pause').onclick = () => post(snapshot.queue_paused ? '/api/jobs/resume' : '/api/jobs/pause').then(loadSnapshot).catch(showError);
  document.getElementById('requeue-failed').onclick = () => post('/api/jobs/requeue', {scope: 'failed'}).then(loadSnapshot).catch(showError);
  document.getElementById('clearf').onclick = () => del('/api/jobs/finished').then(loadSnapshot).catch(showError);
  document.getElementById('clearp').onclick = () => del('/api/jobs/pending').then(loadSnapshot).catch(showError);
  document.getElementById('load-history').onclick = () => loadHistory(true).catch(showError);
  const moreActive = document.getElementById('more-active');
  if (moreActive) moreActive.onclick = () => loadMoreActive().catch(showError);
  const moreHistory = document.getElementById('more-history');
  if (moreHistory) moreHistory.onclick = () => loadHistory(false).catch(showError);
  for (const body of [document.getElementById('active-body'), document.getElementById('history-body')]) {
    if (body) body.onclick = jobAction;
  }
}

function jobAction(event) {
  const button = event.target.closest('button');
  if (!button) return;
  if (button.dataset.retry) post(`/api/jobs/${button.dataset.retry}/retry`).catch(showError);
  else if (button.dataset.cancel) del(`/api/jobs/${button.dataset.cancel}`).catch(showError);
  else if (button.dataset.cancelBatch) post('/api/jobs/cancel', {parent_url: button.dataset.cancelBatch}).then(loadSnapshot).catch(showError);
}

function updateJobRow(job) {
  const row = document.getElementById(`job-${job.id}`);
  if (!row) return false;
  const template = document.createElement('template');
  template.innerHTML = jobRow(job).trim();
  row.replaceWith(template.content.firstChild);
  return true;
}

function appendLogLine(line) {
  const log = document.querySelector('#main .log');
  if (!log) return;
  const row = document.createElement('div');
  row.textContent = line;
  log.appendChild(row);
  while (log.childElementCount > 200) log.firstElementChild.remove();
  log.scrollTop = log.scrollHeight;
}

let queueRenderTimer = null;
function scheduleQueueRender() {
  if (state.tab !== 'queue' || queueRenderTimer) return;
  queueRenderTimer = setTimeout(() => {
    queueRenderTimer = null;
    if (state.tab === 'queue') renderQueue();
  }, 100);
}

const JOB_URL_BATCH_SIZE = 500;
const JOB_REQUEST_BATCH_BYTES = 120 * 1024;

function textBytes(value) {
  return new TextEncoder().encode(value).length;
}

function jobsBody(urls, settings) {
  return {urls, codec: settings.codec, language: settings.language, force: settings.force};
}

function splitJobBatches(urls, settings) {
  const baseBytes = textBytes(JSON.stringify(jobsBody([], settings)));
  const batches = [];
  let batch = [];
  let batchBytes = baseBytes;
  for (const url of urls) {
    const urlBytes = textBytes(JSON.stringify(url)) + 1;
    if (batch.length && (batch.length >= JOB_URL_BATCH_SIZE || batchBytes + urlBytes > JOB_REQUEST_BATCH_BYTES)) {
      batches.push(batch);
      batch = [];
      batchBytes = baseBytes;
    }
    batch.push(url);
    batchBytes += urlBytes;
  }
  if (batch.length) batches.push(batch);
  return batches;
}

function updateEnqueueMessage(message) {
  state.enqueueMessage = message;
  const element = document.getElementById('enqueue-result');
  if (element) element.textContent = message;
}

async function postJobsBatch(urls, settings) {
  try {
    return await post('/api/jobs', jobsBody(urls, settings));
  } catch (error) {
    if (error.data && Array.isArray(error.data.problems)) return error.data;
    throw error;
  }
}

async function submitJobs(event) {
  event.preventDefault();
  if (state.enqueueingJobs) return;
  syncAddForm();
  const urls = state.addForm.urls.split('\n').map(value => value.trim()).filter(Boolean);
  if (!urls.length) return;

  const settings = {codec: state.addForm.codec, language: state.addForm.language, force: state.addForm.force};
  const batches = splitJobBatches(urls, settings);
  const totals = {created: 0, deduplicated: 0, rejected: 0, problems: 0};
  const problemURLs = new Set();
  const problemDetails = [];
  state.enqueueingJobs = true;
  const submit = document.querySelector('.queue-submit');
  if (submit) submit.disabled = true;

  try {
    for (const [index, batch] of batches.entries()) {
      updateEnqueueMessage(`queueing batch ${index + 1}/${batches.length} (${batch.length} URLs)…`);
      const result = await postJobsBatch(batch, settings);
      totals.created += result.created?.length || 0;
      totals.deduplicated += result.deduplicated?.length || 0;
      totals.rejected += result.rejected?.length || 0;
      const problems = result.problems || [];
      totals.problems += problems.length;
      for (const problem of problems) {
        if (problem.url) problemURLs.add(problem.url);
        if (problem.detail && !problemDetails.includes(problem.detail)) problemDetails.push(problem.detail);
      }
    }
    state.addForm.urls = problemURLs.size ? [...problemURLs].join('\n') : '';
    const problemSummary = totals.problems ? `; ${totals.problems} problem URL(s) kept below${problemDetails.length ? `; first problem: ${problemDetails[0]}` : ''}` : '';
    updateEnqueueMessage(`created ${totals.created}, deduplicated ${totals.deduplicated}, rejected ${totals.rejected}${problemSummary}`);
  } catch (error) {
    updateEnqueueMessage(`stopped after created ${totals.created}, deduplicated ${totals.deduplicated}, rejected ${totals.rejected}: ${error.message || error}`);
    showError(error);
  } finally {
    state.enqueueingJobs = false;
    if (state.tab === 'queue') renderQueue();
  }
}

function showError(error) {
  alert(error.message || error);
}

async function loadMoreActive() {
  if (!state.activeAfterId) return;
  const page = await api(`/api/jobs/active?after_id=${encodeURIComponent(state.activeAfterId)}&limit=500`);
  for (const job of page.jobs || []) state.jobs.set(job.id, job);
  state.activeHasMore = Boolean(page.has_more);
  state.activeAfterId = page.after_id || '';
  renderQueue();
}

async function loadHistory(reset) {
  if (reset) {
    state.history = [];
    state.historyBeforeId = '';
  }
  const query = state.historyBeforeId ? `?before_id=${encodeURIComponent(state.historyBeforeId)}&limit=100` : '?limit=100';
  const page = await api(`/api/jobs/history${query}`);
  const seen = new Set(state.history.map(job => job.id));
  for (const job of page.jobs || []) if (!seen.has(job.id)) state.history.push(job);
  state.history.sort((a, b) => b.id - a.id);
  state.historyHasMore = Boolean(page.has_more);
  state.historyBeforeId = page.before_id || '';
  state.historyLoaded = true;
  renderQueue();
}

async function renderLibrary() {
  const main = document.getElementById('main');
  main.innerHTML = '<div class="panel">Loading library…</div>';
  try {
    const query = sessionStorage.getItem('libq') || '';
    const [albums, duplicates] = await Promise.all([
      api(`/api/library/albums?q=${encodeURIComponent(query)}`),
      api('/api/library/duplicates'),
    ]);
    main.innerHTML = `
      <section class="panel stack">
        <div class="row"><input id="libq" class="grow" placeholder="Search artist, album or path" value="${esc(query)}"><button id="scan">Rescan</button></div>
        <div class="muted">${number(albums.total_albums)} albums · ${(albums.degraded_roots || []).length} degraded roots · ${(albums.artists || []).length} artists</div>
        <div class="albums"><table><thead><tr><th>Artist</th><th>Album</th><th>Tracks</th><th>Path</th></tr></thead><tbody>
          ${(albums.albums || []).map(album => `<tr><td>${esc(album.artist)}</td><td>${esc(album.name)}</td><td>${album.tracks}</td><td class="small">${esc(album.path)}</td></tr>`).join('')}
        </tbody></table></div>
      </section>
      <section class="panel mt">
        <h2>Duplicate candidates (${duplicates.candidate_count})</h2>
        <p class="muted small">${esc(duplicates.warning)}</p>
        <table><tbody>${(duplicates.candidates || []).map(candidate => `<tr><td>${esc(candidate.album_name)}</td><td>${esc(candidate.track_name)}</td><td>${(candidate.directories || []).map(directory => `<div class="small">${esc(directory.path)}</div>`).join('')}</td></tr>`).join('')}</tbody></table>
      </section>`;
    const input = document.getElementById('libq');
    input.oninput = () => {
      sessionStorage.setItem('libq', input.value);
      clearTimeout(input.searchTimer);
      input.searchTimer = setTimeout(renderLibrary, 300);
    };
    document.getElementById('scan').onclick = async () => {
      await post('/api/library/scan');
      renderLibrary();
    };
  } catch (error) {
    main.innerHTML = `<div class="panel bad">${esc(error.message)}</div>`;
  }
}

async function renderWrapper() {
  const main = document.getElementById('main');
  main.innerHTML = '<div class="panel">Loading wrapper…</div>';
  try {
    const [status, lanes] = await Promise.all([api('/api/status'), api('/api/wrapper/lanes')]);
    const wrapper = status.wrapper;
    const laneHtml = (lanes.lanes || []).map(lane => `<div class="lane">
      <div><b>${esc(lane.id)}</b> <span class="pill">${lane.ready ? 'ready' : esc(lane.problem || 'not ready')}</span></div>
      <div class="muted small">port ${lane.port} · device ${esc(lane.device_id || 'default')} ${lane.reason ? `· ${esc(lane.reason)}` : ''}</div>
      ${lane.detail ? `<div class="warn small">${esc(lane.detail)}</div>` : ''}
      <div class="row"><button data-lane-action="start" data-lane="${lane.index}">Start</button><button data-lane-action="stop" data-lane="${lane.index}">Stop</button><button data-lane-action="restart" data-lane="${lane.index}">Restart</button></div>
      <form class="row" data-lane-form="${lane.index}"><input name="username" autocomplete="username" placeholder="Apple ID"><input name="password" type="password" autocomplete="current-password" placeholder="Password"><button>Log in</button></form>
    </div>`).join('');
    main.innerHTML = `
      <section class="panel stack">
        <div class="row"><h2 class="grow">Wrapper</h2><button id="wstart">Start all</button><button id="wstop">Stop all</button><button id="wrestart">Restart all</button></div>
        <div>${wrapper.ready ? '<span class="ok">ready</span>' : `<span class="warn">${esc(wrapper.problem || 'not ready')}</span>`} <span class="muted">${esc((wrapper.regions || []).join(', '))}</span></div>
        ${wrapper.detail ? `<div class="warn">${esc(wrapper.detail)}</div>` : ''}
        <div class="muted">pool ${status.pool.ripping}/${status.pool.limit} · queue paused: ${status.queue_paused ? 'yes' : 'no'}</div>
        <form id="login" class="row"><input id="user" autocomplete="username" placeholder="Apple ID"><input id="pass" type="password" autocomplete="current-password" placeholder="Password"><button>Log in lane 0</button></form>
        <form id="twofa" class="row"><input id="code" inputmode="numeric" placeholder="2FA code"><button>Submit lane 0 2FA</button></form>
      </section>
      <section class="panel mt"><h2>Lanes</h2>${laneHtml}</section>`;

    document.getElementById('wstart').onclick = () => post('/api/wrapper/start').then(renderWrapper).catch(showError);
    document.getElementById('wstop').onclick = () => post('/api/wrapper/stop').then(renderWrapper).catch(showError);
    document.getElementById('wrestart').onclick = () => post('/api/wrapper/restart').then(renderWrapper).catch(showError);
    document.getElementById('login').onsubmit = submitLaneZeroLogin;
    document.getElementById('twofa').onsubmit = async event => {
      event.preventDefault();
      try {
        await post('/api/wrapper/login/2fa', {code: document.getElementById('code').value});
        renderWrapper();
      } catch (error) { showError(error); }
    };
    for (const button of document.querySelectorAll('[data-lane-action]')) button.onclick = () => post(`/api/wrapper/lanes/${button.dataset.lane}/${button.dataset.laneAction}`).then(renderWrapper).catch(showError);
    for (const form of document.querySelectorAll('[data-lane-form]')) form.onsubmit = submitLaneLogin;
  } catch (error) {
    main.innerHTML = `<div class="panel bad">${esc(error.message)}</div>`;
  }
}

async function submitLaneZeroLogin(event) {
  event.preventDefault();
  const username = document.getElementById('user').value;
  const password = document.getElementById('pass').value;
  if (!username.trim() || !password) {
    alert('Apple ID and password are required');
    return;
  }
  try {
    const result = await post('/api/wrapper/login', {username, password});
    alert(result.challenge_id ? '2FA required' : 'login finished');
    renderWrapper();
  } catch (error) { showError(error); }
}

async function submitLaneLogin(event) {
  event.preventDefault();
  const form = event.currentTarget;
  const lane = form.dataset.laneForm;
  const data = new FormData(form);
  const username = String(data.get('username') || '');
  const password = String(data.get('password') || '');
  if (!username.trim() || !password) {
    alert('Apple ID and password are required');
    return;
  }
  try {
    const result = await post(`/api/wrapper/lanes/${lane}/login`, {username, password});
    if (result.challenge_id) {
      const code = prompt('2FA code');
      if (code) await post(`/api/wrapper/lanes/${lane}/login/2fa`, {code});
    }
    renderWrapper();
  } catch (error) { showError(error); }
}

function applySnapshot(snapshot) {
  state.snapshot = snapshot;
  state.jobs.clear();
  for (const job of snapshot.jobs || []) state.jobs.set(job.id, job);
  const logLines = Array.isArray(snapshot.log) ? snapshot.log : (snapshot.log?.lines || []);
  state.log = logLines.map(entry => entry.line || entry);
  state.activeHasMore = Boolean(snapshot.active_has_more);
  state.activeAfterId = snapshot.active_after_id || '';
  state.historyHasMore = Boolean(snapshot.history_has_more);
  state.historyBeforeId = snapshot.history_before_id || '';
  state.historyLoaded = false;
  state.history = [];
  state.historyPending.clear();
  if (state.tab === 'queue') render();
}

function applyFrame(frame) {
  if (frame.kind === 'job' && frame.job) {
    frame.previousStatus = state.jobs.get(frame.job.id)?.status;
    state.jobs.set(frame.job.id, frame.job);
    if (state.historyLoaded) {
      const index = state.history.findIndex(job => job.id === frame.job.id);
      if (activeStatuses.has(frame.job.status)) {
        if (index >= 0) {
          state.history.splice(index, 1);
          state.historyPending.add(frame.job.id);
        }
      } else if (index >= 0) {
        state.history[index] = frame.job;
        state.historyPending.delete(frame.job.id);
      } else {
        const wasPending = state.historyPending.delete(frame.job.id);
        if (wasPending || !state.history.length || frame.job.id > state.history[state.history.length - 1].id || !state.historyHasMore) {
          state.history.push(frame.job);
          state.history.sort((a, b) => b.id - a.id);
        }
      }
    }
  }
  if (frame.kind === 'deleted') {
    for (const id of frame.ids || []) {
      state.jobs.delete(id);
      state.history = state.history.filter(job => job.id !== id);
      state.historyPending.delete(id);
    }
  }
  if (frame.kind === 'log') {
    state.log.push(frame.line);
    state.seq = frame.seq || state.seq;
    if (state.log.length > 200) state.log.shift();
  }
  if (frame.kind === 'queue-control' && state.snapshot) state.snapshot.queue_paused = frame.paused;
  if (frame.kind === 'batch') loadSnapshot();
  if (state.tab !== 'queue') return;
  if (frame.kind === 'job' && frame.job) {
    const previous = frame.previousStatus;
    if (previous === frame.job.status && updateJobRow(frame.job)) return;
    if (previous !== undefined) scheduleQueueRender();
    return;
  }
  if (frame.kind === 'log') {
    appendLogLine(frame.line);
    return;
  }
  scheduleQueueRender();
}

function connect() {
  const protocol = location.protocol === 'https:' ? 'wss' : 'ws';
  state.ws = new WebSocket(`${protocol}://${location.host}/api/jobs/ws`);
  state.ws.onmessage = event => {
    const frame = JSON.parse(event.data);
    if (frame.kind === 'snapshot') applySnapshot(frame);
    else if (frame.kind !== 'heartbeat') applyFrame(frame);
  };
  state.ws.onclose = () => setTimeout(connect, 2000);
}

async function loadSnapshot() {
  try {
    const snapshot = await api('/api/jobs');
    snapshot.kind = 'snapshot';
    snapshot.queue_paused = state.snapshot?.queue_paused;
    snapshot.log = {lines: state.log.map(line => ({line}))};
    applySnapshot(snapshot);
  } catch {}
}

async function loadStats() {
  try {
    state.stats = await api('/api/stats');
    if (state.tab === 'queue') {
      const cards = document.querySelector('.grid.cards');
      if (cards) {
        const snapshot = state.snapshot || {};
        cards.innerHTML = summaryCards(snapshot.counts || {});
      }
    }
  } catch {}
}

async function health() {
  try {
    const status = await api('/api/status');
    const element = document.getElementById('health');
    element.innerHTML = status.wrapper.ready ? '' : `<div class="banner">${esc(status.wrapper.detail || 'wrapper is not ready')}</div>`;
  } catch {}
}

renderShell();
connect();
loadSnapshot();
loadStats();
health();
setInterval(() => { loadStats(); health(); }, 10000);
