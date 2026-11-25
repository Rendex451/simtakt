"use strict";

var projectState = { projects: [], launch: null, playbackJob: null, playbacks: [], assetListing: null, assetTarget: null };

function projectElement(id) {
  return document.getElementById(id);
}

async function projectJSON(path, options) {
  var res = await api(path, options);
  if (!res.ok) throw new Error(await errText(res));
  return res.json();
}

function currentProject() {
  var id = projectElement('project-select').value;
  return projectState.projects.find(function(p) { return p.id === id; });
}

function currentProjectVersion() {
  var p = currentProject();
  if (!p) return null;
  var id = projectElement('project-version').value;
  return p.versions.find(function(v) { return v.id === id; });
}

async function loadProjects(selectedID, selectedVersion) {
  var selected = selectedID || projectElement('project-select').value;
  var version = selectedVersion || projectElement('project-version').value;
  try {
    projectState.projects = await projectJSON('/projects');
    projectElement('project-select').innerHTML = projectState.projects.map(function(p) {
      return '<option value="' + p.id + '">' + esc(p.name) + ' · ' + esc(p.owner) + '</option>';
    }).join('');
    if (selected) projectElement('project-select').value = selected;
    if (!projectElement('project-select').value && projectState.projects.length) {
      projectElement('project-select').value = projectState.projects[0].id;
    }
    selectProject(version);
    await loadJobs(true);
  } catch (e) {
    projectElement('project-status').textContent = e.message;
  }
}

function selectProject(version) {
  var p = currentProject();
  projectElement('project-version').innerHTML = p ? p.versions.map(function(v) {
    return '<option value="' + v.id + '">' + esc(fmtTs(v.created_at)) + ' · ' + v.id.slice(0, 10) + '</option>';
  }).join('') : '';
  if (typeof version === 'string' && p && p.versions.some(function(v) { return v.id === version; })) {
    projectElement('project-version').value = version;
  }
  selectProjectVersion();
  renderProjectRuns();
}

function selectProjectVersion() {
  var v = currentProjectVersion();
  var p = currentProject();
  projectElement('project-code').value = '';
  projectElement('project-manifest').value = v ? JSON.stringify(v.manifest, null, 2) : '';
  readProjectConfiguration();
  projectElement('project-version-info').textContent = v ?
    'Code ' + v.code_sha256 + ' · Pinned input files ' + v.inputs.length : 'Upload code to publish the first version.';
  projectElement('project-launch-btn').disabled = !v || !canManageProject(p);
  projectElement('project-save-btn').disabled = !p || !canManageProject(p);
}

function canManageProject(p) {
  return state.role === 'admin' || p.owner === localStorage.getItem('username');
}

async function createProject(useTemplate) {
  var name = projectElement('project-name').value.trim() || (useTemplate ? 'cartpole' : '');
  if (!name) { toast('Enter a project name', true); return; }
  projectElement('project-template-btn').disabled = true;
  projectElement('project-empty-btn').disabled = true;
  projectElement('project-status').textContent = 'Creating project…';
  try {
    var p = await projectJSON('/projects', { method: 'POST', body: JSON.stringify({ name: name }) });
    await loadProjects(p.id);
    if (useTemplate) {
      var template = await projectJSON('/projects/templates/cartpole');
      var res = await api('/projects/templates/cartpole/code');
      if (!res.ok) throw new Error(await errText(res));
      var archive = await res.blob();
      projectElement('project-manifest').value = JSON.stringify(template.configuration, null, 2);
      readProjectConfiguration();
      await publishProjectVersion(p.id, archive, projectElement('project-manifest').value, '');
    } else {
      projectElement('project-status').textContent = 'Project created. Upload an archive containing aura.yaml.';
    }
  } catch (e) {
    projectElement('project-status').textContent = e.message;
  } finally {
    projectElement('project-template-btn').disabled = false;
    projectElement('project-empty-btn').disabled = false;
  }
}

async function publishProjectVersion(id, code, manifest, sha) {
  var body = new FormData();
  body.append('spec', manifest);
  if (code) body.append('code', code, 'code.tar.gz');
  if (sha) body.append('code_sha256', sha);
  projectElement('project-status').textContent = 'Validating code and copying pinned input files…';
  var v = await projectJSON('/projects/' + id + '/versions', { method: 'POST', body: body });
  await loadProjects(id, v.id);
  projectElement('project-status').textContent = 'Version saved. You can start training.';
  return v;
}

async function saveProjectVersion() {
  var p = currentProject();
  var v = currentProjectVersion();
  if (!p) { toast('Create a project first', true); return; }
  var file = projectElement('project-code').files[0];
  if (file && file.size > 104857600) { toast('Archive exceeds 100 MiB', true); return; }
  if (!file && !v) { toast('Select a code archive', true); return; }
  projectElement('project-save-btn').disabled = true;
  try {
    await publishProjectVersion(p.id, file, projectElement('project-manifest').value, file ? '' : v.code_sha256);
  } catch (e) {
    projectElement('project-status').textContent = e.message;
  } finally {
    projectElement('project-save-btn').disabled = false;
  }
}

function openProjectLaunch(resumeID) {
  var p = currentProject();
  var v = currentProjectVersion();
  if (!p || !v) { toast('Save a project version first', true); return; }
  projectState.launch = { project: p, version: v };
  projectElement('pr-name').value = p.name;
  projectElement('pr-env').value = 'dev';
  projectElement('pr-env').querySelector('[value="prod"]').disabled = state.role !== 'admin';
  fillNodeSelect('pr-node');
  projectElement('pr-resume').innerHTML = '<option value="">Start from scratch</option>' + state.jobs.filter(function(j) {
    return j.project_id === p.id && j.code_sha256 === v.code_sha256 && j.can_resume;
  }).map(function(j) {
    return '<option value="' + j.id + '">' + esc(j.name) + ' · ' + j.id + '</option>';
  }).join('');
  if (typeof resumeID === 'string') projectElement('pr-resume').value = resumeID;
  projectElement('pr-summary').textContent = 'Version ' + v.id + '\nCommand ' + v.manifest.command.join(' ') + '\nSeed ' + v.manifest.seed;
  openModal('project-launch-modal');
}

async function launchProjectVersion() {
  var launch = projectState.launch;
  if (!launch) return;
  projectElement('pr-submit').disabled = true;
  try {
    var j = await projectJSON('/projects/' + launch.project.id + '/versions/' + launch.version.id + '/jobs', {
      method: 'POST',
      body: JSON.stringify({
        name: projectElement('pr-name').value.trim(),
        env: projectElement('pr-env').value,
        node_id: projectElement('pr-node').value,
        gpu_id: projectElement('pr-gpu').value,
        resume_from: projectElement('pr-resume').value
      })
    });
    closeModal('project-launch-modal');
    toast('Training ' + j.id + ' started');
    openRun(j.id);
  } catch (e) {
    toast(e.message, true);
  } finally {
    projectElement('pr-submit').disabled = false;
  }
}

async function resumeProjectJob(j) {
  switchTab('projects', false);
  await loadProjects(j.project_id, j.project_version);
  openProjectLaunch(j.id);
}

async function repeatProjectJob(id) {
  var j = jobById(id);
  if (!j) return;
  switchTab('projects', false);
  await loadProjects(j.project_id, j.project_version);
  projectElement('project-status').textContent = 'Train the selected version to repeat it, or edit the configuration and save a new version.';
}

async function downloadProjectCode() {
  var p = currentProject();
  var v = currentProjectVersion();
  if (!p || !v) return;
  try {
    var result = await projectJSON('/projects/' + p.id + '/versions/' + v.id + '/code');
    var link = document.createElement('a');
    link.href = result.url;
    link.download = p.name + '.tar.gz';
    link.click();
  } catch (e) { toast(e.message, true); }
}

async function browseProjectAssets(prefix, target) {
  if (target) projectState.assetTarget = target;
  else if (!document.getElementById('project-assets-modal').classList.contains('open')) projectState.assetTarget = 'project-assets';
  projectElement('project-asset-prefix').value = prefix;
  projectElement('project-asset-list').textContent = 'Loading…';
  openModal('project-assets-modal');
  try {
    var listing = await projectJSON('/assets?prefix=' + encodeURIComponent(prefix));
    if (projectElement('project-asset-prefix').value !== prefix) return;
    projectState.assetListing = listing;
    renderProjectAssets();
  } catch (e) {
    if (projectElement('project-asset-prefix').value === prefix) projectElement('project-asset-list').textContent = e.message;
  }
}

function renderProjectAssets() {
  var listing = projectState.assetListing;
  if (!listing) return;
  var filter = projectElement('project-asset-filter').value.toLowerCase();
  var html = '<button class="btn btn-sm" onclick="browseProjectAssets(\'\')">Root</button>';
  listing.prefixes.filter(function(p) { return p.toLowerCase().includes(filter); }).forEach(function(p) {
    html += '<div class="card-row" style="margin-top:10px"><span class="mono" style="flex:1">' + esc(p) + '</span>';
    html += '<button class="btn btn-sm" onclick="browseProjectAssets(' + esc(JSON.stringify(p)) + ')">Open</button>';
    html += '<button class="btn btn-sm" onclick="addProjectAsset(' + esc(JSON.stringify(p)) + ')">Add prefix</button></div>';
  });
  listing.objects.filter(function(o) { return o.key.toLowerCase().includes(filter); }).forEach(function(o) {
    html += '<div class="meta mono">' + esc(o.key) + ' · ' + o.size_bytes + ' bytes</div>';
  });
  projectElement('project-asset-list').innerHTML = html;
}

function addProjectAsset(prefix) {
  if (projectState.assetTarget === 'f-assets') {
    var field = projectElement('f-assets');
    field.value = Array.from(new Set(parsePrefixes(field.value).concat(prefix))).join('\n');
    toast('Каталог добавлен к сессии');
    return;
  }
  try {
    var manifest = JSON.parse(projectElement('project-manifest').value);
    manifest.assets = manifest.assets || [];
    if (!manifest.assets.includes(prefix)) manifest.assets.push(prefix);
    projectElement('project-manifest').value = JSON.stringify(manifest, null, 2);
    readProjectConfiguration();
    toast('Asset prefix added. Save a new version to apply.');
  } catch (e) { toast('Use JSON syntax in the configuration editor to select assets from the catalog.', true); }
}

async function openPlayback(id) {
  projectState.playbackJob = id;
  projectElement('playback-message').textContent = 'Loading training saves…';
  projectElement('playback-checkpoint').innerHTML = '';
  projectElement('playback-replace').checked = false;
  projectElement('playback-submit').disabled = true;
  openModal('playback-modal');
  try {
    var files = await projectJSON('/jobs/' + id + '/files');
    var saves = (files.files || files).filter(function(f) { return f.key === 'model_final.pt'; });
    projectElement('playback-checkpoint').innerHTML = saves.map(function(f) {
      return '<option value="' + esc(f.key) + '">' + esc(f.key) + ' · ' + f.size_bytes + ' bytes</option>';
    }).join('');
    var sessions = await projectJSON('/instances');
    var mine = (sessions.instances || []).filter(function(i) {
      return i.status === 'ready' && (i.owner === localStorage.getItem('username') || state.role === 'admin');
    });
    projectElement('playback-instance').innerHTML = '<option value="">New session with pinned project assets</option>' + mine.map(function(i) {
      return '<option value="' + i.id + '">' + esc(i.name) + ' · ' + i.id + '</option>';
    }).join('');
    projectElement('playback-message').textContent = saves.length ? 'The Cartpole adapter supports model_final.pt and its exported actor.' : 'No supported training save is available.';
    projectElement('playback-submit').disabled = !saves.length;
  } catch (e) { projectElement('playback-message').textContent = e.message; }
}

async function submitPlayback() {
  projectElement('playback-submit').disabled = true;
  try {
    var p = await projectJSON('/jobs/' + projectState.playbackJob + '/playbacks', {
      method: 'POST', body: JSON.stringify({
        checkpoint: projectElement('playback-checkpoint').value,
        instance_id: projectElement('playback-instance').value,
        replace_scene: projectElement('playback-replace').checked
      })
    });
    closeModal('playback-modal');
    openRun(p.job_id, 'playback');
    toast('Playback ' + p.id.slice(0, 10) + ' accepted');
  } catch (e) { projectElement('playback-message').textContent = e.message; }
  finally { projectElement('playback-submit').disabled = false; }
}

async function loadPlaybacks() {
  try {
    projectState.playbacks = (await projectJSON('/playbacks', {timeout: 10000})) || [];
  } catch (e) {
    console.warn('Playback list:', e.message);
  }
}

function playbackCard(p, i) {
  var html = '<div class="card"><div class="inst-name">' + esc(p.checkpoint) + '</div>';
  html += '<div class="meta">' + esc(p.status) + ' · training ' + esc(p.job_id) + '</div>';
  html += '<div class="meta">Project version ' + esc(p.project_version) + '</div>';
  html += '<div class="meta">Session ' + esc(p.instance_id) + (i ? ' · ' + esc(i.status) : '') + '</div>';
  if (p.reason) html += '<div class="meta" style="white-space:pre-wrap">' + esc(p.reason) + '</div>';
  if (i && i.status === 'ready' && i.stream_address) {
    html += '<div class="meta">Streaming Client address <span class="mono">' + esc(i.stream_address) + '</span></div>';
    html += '<button class="btn btn-sm" onclick="copyText(' + esc(JSON.stringify(i.stream_address)) + ')">Copy stream address</button>';
  }
  if (i) html += '<button class="btn btn-sm" onclick="showLogs(\'/instances/' + p.instance_id + '\',\'Playback\')">Session logs</button>';
  var manage = state.role === 'admin' || p.owner === localStorage.getItem('username');
  if (manage && p.created_instance && p.status !== 'cancelled' && p.status !== 'cancelling') {
    html += '<button class="btn btn-sm" onclick="cancelProjectPlayback(\'' + p.id + '\',true)">Keep session and release operation</button>';
  }
  if (manage && p.status !== 'cancelled') {
    html += '<button class="btn btn-sm btn-danger" onclick="cancelProjectPlayback(\'' + p.id + '\')">' + (p.created_instance ? 'Stop and remove session' : 'Release playback operation') + '</button>';
  }
  if (i) html += ' <a class="text-link" href="' + sessionHref(i.id) + '">Открыть сессию</a>';
  return html + '</div>';
}

async function cancelProjectPlayback(id, keep) {
  try {
    await projectJSON('/playbacks/' + id + (keep ? '?keep_instance=true' : ''), { method: 'DELETE' });
    await loadRun();
  } catch (e) { toast(e.message, true); }
}

async function loadDiagnostics() {
  try {
    var result = await projectJSON('/diagnostics');
    projectElement('project-diagnostics').textContent = JSON.stringify(result, null, 2);
  } catch (e) { projectElement('project-diagnostics').textContent = e.message; }
}

async function loadWorkloadProgress(path) {
  try {
    var stages = await projectJSON(path + '/progress');
    projectElement('logs-progress').textContent = stages.map(function(s) {
      return s.name + ' · ' + s.status + (s.started_at ? ' · ' + fmtTs(s.started_at) : '') + (s.reason ? '\n' + s.reason : '');
    }).join('\n');
  } catch (e) { projectElement('logs-progress').textContent = e.message; }
}

function readProjectConfiguration() {
  var text = projectElement('project-manifest').value;
  try {
    var config = text ? JSON.parse(text) : {};
    projectElement('project-command').value = (config.command || []).map(function(arg) {
      return /^[A-Za-z0-9_./:=+-]+$/.test(arg) ? arg : JSON.stringify(arg);
    }).join(' ');
    projectElement('project-seed').value = config.seed == null ? '' : config.seed;
    projectElement('project-assets').value = (config.assets || []).join('\n');
    ['project-command', 'project-seed', 'project-assets'].forEach(function(id) { projectElement(id).disabled = !text; });
  } catch (e) {
    ['project-command', 'project-seed', 'project-assets'].forEach(function(id) { projectElement(id).disabled = true; });
    projectElement('project-status').textContent = 'YAML configuration will be validated when saving. JSON configuration enables the parameter fields.';
  }
}

function updateProjectConfiguration() {
  try {
    var config = JSON.parse(projectElement('project-manifest').value);
    config.command = splitArgs(projectElement('project-command').value);
    config.seed = Number(projectElement('project-seed').value);
    config.assets = parsePrefixes(projectElement('project-assets').value);
    projectElement('project-manifest').value = JSON.stringify(config, null, 2);
    projectElement('project-status').textContent = 'Parameters changed. Save a new version to use them in training.';
  } catch (e) { projectElement('project-status').textContent = e.message; }
}
