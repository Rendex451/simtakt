"use strict";

const workspace = {
  tabs: ['instances', 'projects', 'jobs', 'assets', 'snapshots', 'nodes', 'users'],
  stages: ['version', 'fetch', 'train', 'upload', 'playback'],
  assetPrefix: '',
  assetFiles: new Map(),
  runLoading: '',
  runView: ''
};

function workspaceRoute() {
  const [requested, id, stage] = location.hash.slice(1).split('/');
  const tab = workspace.tabs.includes(requested) && !projectElement('tab-' + requested).hidden &&
    projectElement('tab-' + requested).style.display !== 'none' ? requested : 'instances';
  return {
    tab,
    id: ['jobs', 'instances'].includes(tab) && /^[a-z0-9-]+$/.test(id || '') ? id : '',
    stage: workspace.stages.includes(stage) ? stage : ''
  };
}

function switchTab(name, reload = true) {
  history.pushState(null, '', '#' + name);
  renderWorkspaceRoute(reload);
}

function renderWorkspaceRoute(reload = true) {
  const route = workspaceRoute();
  state.tab = route.tab;
  for (const tab of workspace.tabs) {
    const button = projectElement('tab-' + tab);
    button.classList.toggle('active', tab === route.tab);
    if (tab === route.tab) button.setAttribute('aria-current', 'page');
    else button.removeAttribute('aria-current');
    projectElement('panel-' + tab).classList.toggle('active', tab === route.tab);
  }
  projectElement('section-path').textContent = projectElement('tab-' + route.tab).textContent + (route.id ? ' / ' + route.id : '');
  projectElement('run-detail').hidden = route.tab !== 'jobs' || !route.id;
  projectElement('run-list-view').hidden = route.tab === 'jobs' && !!route.id;
  if (route.tab === 'instances') {
    renderInstances();
    if (reload) refreshAll();
  }
  if (route.tab === 'jobs' && route.id) {
    projectElement('run-detail').textContent = 'Загрузка запуска…';
    workspace.runView = '';
    loadRun();
  }
  if (route.tab === 'jobs' && !route.id && reload) loadJobs();
  if (route.tab === 'projects' && reload) loadProjects();
  if (route.tab === 'snapshots' && reload) loadSnapshots();
  if (route.tab === 'nodes') {
    renderGpuNodes();
    if (reload) refreshAll();
  }
  if (route.tab === 'assets' && reload) loadAssetCatalog(workspace.assetPrefix);
  if (route.tab === 'users' && reload) loadUsers();
}

window.addEventListener('hashchange', () => { if (token()) renderWorkspaceRoute(); });

function runHref(id, stage) {
  return '#jobs/' + encodeURIComponent(id) + (stage ? '/' + stage : '');
}

function sessionHref(id) {
  return '#instances/' + encodeURIComponent(id);
}

function openRun(id, stage) {
  const href = runHref(id, stage);
  if (location.hash === href) renderWorkspaceRoute();
  else location.hash = href;
}

function openSession(id) {
  location.hash = sessionHref(id);
}

function startSnapshotSession(index) {
  const snapshot = state.snaps[index];
  if (!snapshot) return;
  switchTab('instances', false);
  toggleCreate(true, snapshot.snapshot_id);
}

function toggleCreate(show, snapshotID) {
  const form = projectElement('create-form');
  const open = show === undefined ? form.style.display === 'none' : show;
  form.style.display = open ? 'block' : 'none';
  if (!open) return;
  if (workspaceRoute().id) switchTab('instances', false);
  fillEnvSelect('f-env');
  projectElement('f-env').prepend(new Option('По умолчанию', ''));
  projectElement('f-env').value = '';
  fillNodeSelect('f-node');
  renderSessionSnapshotOptions(snapshotID);
  projectElement('f-name').focus();
  if (FEATURES.restore && !snapshotID) loadSnapshots();
}

function renderSessionSnapshotOptions(selected = projectElement('f-snapshot').value) {
  const select = projectElement('f-snapshot');
  select.replaceChildren(new Option('Пустая сцена', ''));
  if (FEATURES.restore) {
    for (const snapshot of state.snaps) {
      select.add(new Option(snapshot.name + (snapshot.has_scene ? '' : ' · конфигурация'), snapshot.snapshot_id));
    }
  }
  select.value = selected;
  if (select.selectedIndex < 0) select.value = '';
}

async function createInstance() {
  const submit = projectElement('create-btn');
  if (submit.disabled) return;
  const status = projectElement('create-status');
  const snapshotID = projectElement('f-snapshot').value;
  const snapshot = state.snaps.find(item => item.snapshot_id === snapshotID);
  const node = projectElement('f-node').value;
  const prefixes = parsePrefixes(projectElement('f-assets').value);
  const request = {
    name: projectElement('f-name').value.trim(),
    env: projectElement('f-env').value,
    node_id: node,
    gpu_id: node ? projectElement('f-gpu').value : '',
    restart: projectElement('f-restart').value,
    snapshot_id: snapshotID,
    assets: prefixes.length ? Array.from(new Set([...(snapshot?.assets || []), ...prefixes])) : []
  };
  if (!request.name && !snapshotID) request.name = 'isaac-sim-' + Date.now().toString(36);
  submit.disabled = true;
  status.textContent = 'Создаём сессию…';
  try {
    const response = await api('/instances', {method: 'POST', body: JSON.stringify(request)});
    if (!response.ok) throw new Error(await errText(response));
    const result = await response.json();
    const warning = response.headers.get('Warning');
    if (warning) toast(warning);
    projectElement('create-form').reset();
    toggleCreate(false);
    status.textContent = '';
    state.instances = state.instances.filter(item => item.id !== result.id).concat(result);
    openSession(result.id);
  } catch (error) {
    status.textContent = error.message;
  } finally {
    submit.disabled = false;
  }
}

function playbackForSession(id) {
  return projectState.playbacks.find(item => item.instance_id === id && item.status !== 'cancelled');
}

function renderInstances() {
  const detail = projectElement('session-detail');
  const list = projectElement('instances-list');
  const selected = workspaceRoute().tab === 'instances' && workspaceRoute().id;
  detail.hidden = !selected;
  list.hidden = !!selected;
  if (selected) {
    const instance = state.instances.find(item => item.id === selected);
    const session = instance ? instanceCard(instance) : '<div class="card">Сессия пока недоступна.</div>';
    const playback = playbackForSession(selected);
    detail.innerHTML = '<div class="section-hdr"><h2>Сессия ' + esc(selected) +
      '</h2><a class="text-link" href="#instances">Все сессии</a></div>' + session +
      (playback ? '<a class="text-link" href="' + runHref(playback.job_id, 'playback') + '">К запуску обучения</a>' : '');
    return;
  }
  const groups = [
    ['Самостоятельные сессии', state.instances.filter(item => !playbackForSession(item.id))],
    ['Просмотр обученных моделей', state.instances.filter(item => playbackForSession(item.id))]
  ];
  list.innerHTML = groups.map(([title, items]) => '<section class="node-group"><h2 class="section-hdr">' + title +
    '</h2>' + (items.map(instanceCard).join('') || '<p class="card meta">Сессий пока нет.</p>') + '</section>').join('');
}

function renderGpuNodes() {
  const view = projectElement('gpu-nodes');
  const cards = state.nodes.map(node => {
    const rows = (node.gpus || []).map(gpu => {
      const workloads = (gpu.workloads || []).map(item => {
        const isJob = item.kind === 'job';
        const href = isJob ? runHref(item.id) : sessionHref(item.id);
        return '<a class="text-link" href="' + href + '">' + esc(item.name || item.id) + '</a>';
      });
      return '<div class="gpu-row"><div><strong>GPU ' + esc(gpu.index) + ' · ' + esc(gpu.name) +
        '</strong><div class="meta run-subtitle">' + esc(gpu.uuid) + '</div></div><span>' +
        esc(gpu.memory_total_mb) + ' МиБ · ' +
        (gpu.state === 'active' ? esc(gpu.used_slots) + '/' + esc(gpu.slots) + ' слотов' : 'Недоступна') +
        '</span></div>' + (workloads.length ? '<div class="actions">' + workloads.join(' · ') + '</div>' : '');
    });
    return '<section class="card"><div class="section-hdr"><h2>' + esc(node.name) + '</h2><span class="badge badge-' +
      (node.ready ? 'ok">Готов' : 'error">Недоступен') + '</span></div>' +
      (rows.join('') || '<p class="meta">Карты не обнаружены.</p>') + '</section>';
  });
  view.innerHTML = cards.join('') || '<p class="card">GPU-узлы не обнаружены.</p>';
}

function runListRow(job) {
  return '<div class="run-list-row"><div><a class="text-link" href="' + runHref(job.id) + '">' + esc(job.name) +
    '</a><div class="meta run-subtitle">' + esc(job.id) + ' · ' + esc(job.owner) + ' · ' +
    esc(fmtTs(job.created_at)) + '</div></div><span class="badge badge-' +
    (JOB_BADGE[job.status] || 'stopped') + '">' + esc(jobStatusLabel(job.status)) + '</span></div>';
}

function renderProjectRuns() {
  const project = currentProject();
  const jobs = project ? state.jobs.filter(job => job.project_id === project.id) : [];
  projectElement('project-runs').innerHTML = '<div class="card">' + (jobs.map(runListRow).join('') ||
    '<p class="meta">У этого проекта пока нет запусков.</p>') + '</div>';
}

function jobStatusLabel(status) {
  return ({
    creating: 'Создаётся', fetching: 'Подготовка', running: 'Обучается', succeeded: 'Обучение завершено',
    checkpointed: 'Сохранение создано', stopped: 'Остановлен', failed: 'Ошибка'
  })[status] || status || 'Нет данных';
}

function runFields(fields) {
  return '<dl class="run-fields">' + Object.entries(fields).filter(([, value]) => value != null && value !== '')
    .map(([name, value]) => '<div><dt>' + esc(name) + '</dt><dd>' + esc(value) + '</dd></div>').join('') + '</dl>';
}

function containerState(container) {
  return ({
    pending: 'Ожидает', waiting: 'Ожидает', running: 'В работе', ready: 'В работе',
    completed: 'Готово', failed: 'Ошибка'
  })[container?.status] || 'Нет данных';
}

function describeRun(job, progress, playbacks) {
  const prep = progress.find(item => item.name === 'fetch');
  const train = progress.find(item => item.name === 'train');
  const upload = progress.find(item => item.name === 'upload');
  const playback = playbacks.find(item => item.status !== 'cancelled') || playbacks[0];
  const trainStarted = Boolean(job.started_at || train?.started_at || ['running', 'succeeded', 'checkpointed'].includes(job.status));
  const trainFailure = job.status === 'failed' && (trainStarted || job.reason?.startsWith('train:'));
  const fetchFailure = prep?.status === 'failed' || job.status === 'failed' && !trainFailure;
  const canView = !!job.project_version && job.artifacts_status === 'ready';
  return {
    version: {label: 'Версия проекта', status: job.project_version ? 'Зафиксирована' : 'Из архива', tone: 'ok'},
    fetch: {
      label: 'Подготовка', container: prep,
      status: fetchFailure ? 'Ошибка' : prep ? containerState(prep) : trainStarted ? 'Готово' : jobActive(job) ? 'Ожидает' : 'Нет данных',
      tone: fetchFailure ? 'error' : trainStarted || prep?.status === 'completed' ? 'ok' : 'starting',
      reason: fetchFailure ? job.reason || prep?.reason : prep?.reason
    },
    train: {
      label: 'Обучение', container: train,
      status: trainStarted || trainFailure ? jobStatusLabel(job.status) : fetchFailure ? 'Не запускалось' : 'Ожидает',
      tone: trainStarted || trainFailure ? JOB_BADGE[job.status] : '',
      reason: trainStarted || trainFailure ? job.reason : '',
      started: job.started_at, finished: job.finished_at
    },
    upload: {
      label: 'Артефакты', container: upload,
      status: ({ready: 'Доступны', failed: 'Ошибка выгрузки', uploading: 'Выгрузка', pending: 'Ожидают'})[job.artifacts_status] || 'Нет данных',
      tone: ({ready: 'ok', failed: 'error', uploading: 'starting'})[job.artifacts_status],
      reason: job.artifacts_reason
    },
    playback: {
      label: 'Просмотр в симуляторе',
      status: playback ? ({
        pending: 'Ожидает', creating: 'Создаётся', preparing: 'Подготовка', starting: 'Запускается', launching: 'Загрузка модели',
        running: 'Модель запущена', failed: 'Ошибка', cancelled: 'Завершён', cancelling: 'Завершается'
      })[playback.status] || playback.status : canView ? 'По запросу' : 'Недоступен',
      tone: playback?.status === 'failed' ? 'error' : playback?.status === 'running' ? 'ok' : '',
      canView
    }
  };
}

function defaultRunStage(job, stages) {
  if (stages.fetch.tone === 'error' || ['creating', 'fetching'].includes(job.status)) return 'fetch';
  if (job.status === 'running' || job.status === 'failed') return 'train';
  if (job.artifacts_status === 'failed' || job.finished_at) return 'upload';
  return 'train';
}

function stageDuration(stage) {
  const started = Date.parse(stage.container?.started_at || stage.started);
  const finished = Date.parse(stage.container?.finished_at || stage.finished);
  if (!Number.isFinite(started) || started < 0) return '—';
  if (Number.isFinite(finished) && finished >= started) return fmtDur((finished - started) / 1000);
  const running = ['running', 'ready'].includes(stage.container?.status) || stage.status === 'Обучается';
  return running ? fmtDur((Date.now() - started) / 1000) || '—' : '—';
}

async function loadRun(silent = false) {
  const route = workspaceRoute();
  if (route.tab !== 'jobs' || !route.id) return;
  const hash = location.hash;
  if (silent && workspace.runLoading === hash) return;
  const request = Symbol(hash);
  workspace.runRequest = request;
  workspace.runLoading = hash;
  const path = '/jobs/' + encodeURIComponent(route.id);
  const current = () => token() && location.hash === hash && workspace.runRequest === request;
  try {
    const [job, progress] = await Promise.all([
      projectJSON(path, {timeout: 10000}),
      projectJSON(path + '/progress', {timeout: 10000}).then(stages => ({stages}), error => ({stages: [], error: error.message}))
    ]);
    if (!current()) return;
    state.jobs = state.jobs.filter(item => item.id !== job.id).concat(job);
    const linked = job.project_version && (job.artifacts_status === 'ready' || route.stage === 'playback');
    let playbacks = [];
    let instances = [];
    let playbackError = '';
    if (linked) {
      try {
        const [operations, sessions] = await Promise.all([
          projectJSON('/playbacks', {timeout: 10000}), projectJSON('/instances', {timeout: 10000})
        ]);
        playbacks = operations.filter(item => item.job_id === job.id).sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at));
        instances = sessions.instances || [];
      } catch (error) {
        playbackError = error.message;
      }
    }
    if (!current()) return;
    const stages = describeRun(job, progress.stages, playbacks);
    const selected = route.stage || defaultRunStage(job, stages);
    renderRun(job, stages, selected, playbacks, instances, progress.error || playbackError, current);
  } catch (error) {
    if (current()) projectElement('run-detail').textContent = error.message;
  } finally {
    if (workspace.runRequest === request) workspace.runLoading = '';
  }
}

function renderRun(job, stages, selected, playbacks, instances, error, current) {
  const side = stages[selected];
  const path = '/jobs/' + encodeURIComponent(job.id);
  const nav = workspace.stages.map(key => '<a href="' + runHref(job.id, key) + '" data-tone="' +
    (stages[key].tone || '') + '"' + (key === selected ? ' aria-current="step"' : '') + '><b>' +
    stages[key].label + '</b><small>' + esc(stages[key].status) + '</small></a>').join('');
  const details = {
    version: {'Версия': job.project_version, 'Хеш кода': job.code_sha256, 'Команда': (job.command || []).join(' '), 'Seed': job.env_vars?.SEED},
    fetch: {'Контейнер': 'fetch', 'Ассеты': (job.assets || []).join('\n'), 'Датасеты': (job.datasets || []).join('\n')},
    train: {'Контейнер': 'train', 'Код выхода': job.exit_code, 'Нехватка памяти': job.oom_killed ? 'Да' : ''},
    upload: {'Контейнер': 'upload'},
    playback: {}
  };
  const id = esc(JSON.stringify(job.id));
  let controls = '';
  if (selected === 'version' && job.project_version) controls += '<button class="btn" onclick="repeatProjectJob(' + id + ')">Открыть версию проекта</button>';
  if (selected === 'upload' && job.artifacts_status === 'ready') {
    controls += '<button class="btn" onclick="openJobFiles(' + id + ')">Скачать файлы</button>';
    if (stages.playback.canView && canManageJob(job)) {
      controls += '<a class="btn btn-primary" href="' + runHref(job.id, 'playback') + '">Посмотреть в симуляторе</a>';
    }
  }
  if (selected === 'playback' && side.canView && canManageJob(job)) controls += '<button class="btn btn-primary" onclick="openPlayback(' + id + ')">Выбрать модель</button>';
  if (job.can_resume && canManageJob(job)) controls += '<button class="btn" onclick="resumeJob(' + id + ')">Продолжить обучение</button>';
  if (jobActive(job) && canManageJob(job) && !job.stop_requested) controls += '<button class="btn btn-danger" onclick="askStopJob(' + id + ')">Остановить</button>';
  if (job.can_delete && canManageJob(job)) controls += '<button class="btn btn-danger" onclick="askDeleteJob(' + id + ')">Удалить ресурсы</button>';
  const operationCards = selected === 'playback' ? playbacks.map(p => playbackCard(p, instances.find(i => i.id === p.instance_id))).join('') : '';
  const logs = ['fetch', 'train', 'upload'].includes(selected) && !job.resources_deleted;
  const markup = '<div class="section-hdr"><div><h1>' + esc(job.name) +
    '</h1><p class="meta run-subtitle">' + esc(job.id) + ' · ' + esc(job.owner) + ' · ' + esc(fmtTs(job.created_at)) +
    '</p></div><a class="text-link" href="#jobs">Все запуски</a></div>' +
    '<section class="card run-pipeline"><h2>Пайплайн обучения</h2><div class="stage-rail">' + nav + '</div></section>' +
    '<div class="run-columns"><section class="card"><div class="section-hdr"><h2>' + side.label +
    '</h2><span class="badge badge-' + (side.tone || 'stopped') + '">' + esc(side.status) + '</span></div>' +
    runFields({...details[selected], 'Длительность': stageDuration(side)}) +
    ([side.reason || side.container?.reason?.trim(), error].filter(Boolean).map(reason => '<p class="run-reason">' + esc(reason) + '</p>').join('')) +
    (logs ? '<pre id="run-log" class="logbox run-log" aria-label="Журнал этапа">Загрузка журналов…</pre>' :
      job.resources_deleted && ['fetch', 'train', 'upload'].includes(selected) ? '<p class="meta">Ресурсы запуска удалены. Журналы недоступны.</p>' : '') +
    '<div class="actions">' + controls + '</div></section><section class="card"><h2>Размещение</h2>' +
    runFields({'Узел': job.node_id, 'GPU': job.gpu_id, 'UUID карты': job.gpu_uuid, 'Образ': job.image_id || job.image,
      'Окружение': job.env}) + '<div class="actions"><a class="text-link" href="#nodes">Узлы и GPU</a>' +
    (job.resume_from ? '<a class="text-link" href="' + runHref(job.resume_from) + '">Исходный запуск ' + esc(job.resume_from) + '</a>' : '') +
    '</div></section></div>' + operationCards;
  if (markup !== workspace.runView) {
    const focus = document.activeElement?.getAttribute('href');
    projectElement('run-detail').innerHTML = markup;
    workspace.runView = markup;
    if (focus?.startsWith('#jobs/')) {
      [...projectElement('run-detail').querySelectorAll('a')].find(anchor => anchor.getAttribute('href') === focus)?.focus({preventScroll: true});
    }
  }
  if (logs) {
    api(path + '/logs?tail=50&container=' + selected, {timeout: 10000}).then(async response => {
      const text = response.ok ? (await response.text()).trim() || 'Журнал пока пуст.' : await errText(response);
      if (current() && projectElement('run-log')) projectElement('run-log').textContent = text;
    }).catch(error => {
      if (current() && projectElement('run-log')) projectElement('run-log').textContent = error.message;
    });
  }
}

async function loadAssetCatalog(prefix) {
  workspace.assetPrefix = prefix;
  const destination = projectElement('asset-destination');
  if (!destination.disabled) destination.value = prefix;
  const view = projectElement('asset-catalog');
  view.textContent = 'Загрузка каталога…';
  try {
    const listing = await projectJSON('/assets?prefix=' + encodeURIComponent(prefix));
    if (prefix !== workspace.assetPrefix) return;
    const parent = prefix.slice(0, -1).split('/').slice(0, -1).join('/');
    const folders = (listing.prefixes || []).map(folder => '<div class="catalog-row"><button class="btn" onclick="loadAssetCatalog(' +
      esc(JSON.stringify(folder)) + ')">' + esc(folder) + '</button></div>');
    const files = (listing.objects || []).map(item => '<div class="catalog-row"><code>' + esc(item.key) +
      '</code><span>' + esc(fmtBytes(item.size_bytes)) + '</span></div>');
    view.innerHTML = '<div class="section-hdr"><h2>' + esc(prefix || '/') + '</h2>' +
      (prefix ? '<button class="btn" onclick="loadAssetCatalog(' + esc(JSON.stringify(parent ? parent + '/' : '')) + ')">На уровень выше</button>' : '') +
      '</div>' + (folders.concat(files).join('') || '<p class="meta">Каталог пуст.</p>');
  } catch (error) {
    if (prefix === workspace.assetPrefix) view.textContent = error.message;
  }
}

function renderAssetQueue() {
  const paths = [...workspace.assetFiles.keys()];
  const roots = [...new Set(paths.map(path => path.split('/')[0]))];
  projectElement('asset-queue').textContent = paths.length ? `Файлов в очереди ${paths.length} · ${roots.join(', ')}` : '';
}

function selectAssets(input) {
  for (const file of input.files) workspace.assetFiles.set(file.webkitRelativePath || file.name, file);
  input.value = '';
  renderAssetQueue();
}

async function readDroppedAsset(entry, path, files) {
  const relative = path + entry.name;
  if (entry.isFile) {
    const file = await new Promise((resolve, reject) => entry.file(resolve, reject));
    files.set(relative, file);
  } else if (entry.isDirectory) {
    const reader = entry.createReader();
    while (true) {
      const entries = await new Promise((resolve, reject) => reader.readEntries(resolve, reject));
      if (!entries.length) break;
      for (const child of entries) await readDroppedAsset(child, relative + '/', files);
    }
  }
}

async function dropAssets(event) {
  event.preventDefault();
  const button = projectElement('asset-upload');
  if (button.disabled) return;
  const entries = [...event.dataTransfer.items].filter(item => item.kind === 'file').map(item => item.webkitGetAsEntry?.()).filter(Boolean);
  const files = new Map();
  button.disabled = true;
  try {
    if (entries.length) {
      for (const entry of entries) await readDroppedAsset(entry, '', files);
    } else {
      for (const file of event.dataTransfer.files) files.set(file.name, file);
    }
    for (const [path, file] of files) workspace.assetFiles.set(path, file);
    renderAssetQueue();
  } catch (error) {
    projectElement('asset-upload-status').textContent = 'Не удалось прочитать выбранные папки · ' + error.message;
  } finally {
    button.disabled = false;
  }
}

async function uploadAsset() {
  const destination = projectElement('asset-destination');
  const button = projectElement('asset-upload');
  if (button.disabled) return;
  const status = projectElement('asset-upload-status');
  const files = [...workspace.assetFiles];
  if (!files.length) {
    status.textContent = 'Выберите файл или папку.';
    return;
  }
  const path = destination.value.trim();
  const prefix = !path || path === '/' ? '' : path.endsWith('/') ? path : path + '/';
  const currentPrefix = workspace.assetPrefix;
  const controls = [button, destination, projectElement('asset-file'), projectElement('asset-folder'), projectElement('asset-clear')];
  controls.forEach(control => { control.disabled = true; });
  let uploaded = 0;
  let key = '';
  try {
    for (const [relative, file] of files) {
      key = prefix + relative;
      status.textContent = `Загрузка ${uploaded + 1} из ${files.length} · ${key}`;
      const response = await api('/assets/upload?key=' + encodeURIComponent(key), {
        method: 'PUT', headers: {'Content-Type': 'application/octet-stream'}, body: file
      });
      if (!response.ok) throw new Error(await errText(response));
      workspace.assetFiles.delete(relative);
      uploaded++;
    }
    status.textContent = files.length === 1 ? 'Файл загружен · ' + key : `Загружено файлов ${uploaded} из ${files.length}`;
  } catch (error) {
    const reason = error instanceof TypeError ? 'Соединение с SimTakt прервано' : error.message;
    status.textContent = `Загружено ${uploaded} из ${files.length}. Ошибка загрузки ${key} · ${reason}`;
  } finally {
    renderAssetQueue();
    if (uploaded && currentPrefix === workspace.assetPrefix) await loadAssetCatalog(prefix);
    controls.forEach(control => { control.disabled = false; });
    if (uploaded && workspace.assetPrefix === prefix) destination.value = prefix;
  }
}

if (token()) showApp();
