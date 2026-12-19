'use strict';

const form = document.querySelector('#upload');
const username = document.querySelector('#username');
const password = document.querySelector('#password');
const video = document.querySelector('#video');
const folder = document.querySelector('#folder');
const pickFiles = document.querySelector('#pick-files');
const pickFolder = document.querySelector('#pick-folder');
const dropZone = document.querySelector('#drop-zone');
const clear = document.querySelector('#clear-queue');
const selection = document.querySelector('#selection');
const count = document.querySelector('#count');
const queueList = document.querySelector('#queue');
const button = document.querySelector('#submit');
const transfer = document.querySelector('#transfer');
const progress = document.querySelector('#progress');
const bytes = document.querySelector('#bytes');
const status = document.querySelector('#status');
const storage = document.querySelector('#storage');
const lastUpload = document.querySelector('#last-upload');
const historyKey = 'shared-media:last-upload';
const uploadTime = new Intl.DateTimeFormat(undefined, {dateStyle: 'medium', timeStyle: 'short'});
const sizeFormat = new Intl.NumberFormat(undefined, {maximumFractionDigits: 1});
const extensions = new Set(video.accept.split(','));
const maxBytes = 12 * 1024 ** 3;
const queue = new Map();
let pending = 0;
let available = false;
let uploading = false;

function showLastUpload({name, time}) {
  lastUpload.textContent = `Last upload in this browser: ${name} · ${uploadTime.format(time)}`;
}

try {
  const last = JSON.parse(localStorage.getItem(historyKey));
  if (last) showLastUpload(last);
} catch {
  // Uploads still work when browser storage is unavailable.
}

function formatSize(bytes) {
  if (bytes < 1024) return `${bytes} B`;
  const unit = Math.min(3, Math.floor(Math.log2(bytes) / 10));
  return `${sizeFormat.format(bytes / 1024 ** unit)} ${['B', 'KiB', 'MiB', 'GiB'][unit]}`;
}

function setStatus(message, state) {
  status.textContent = message;
  status.dataset.state = state;
  status.hidden = !message;
}

function showProgress(sent, total) {
  const percent = 100 * sent / total;
  progress.value = percent;
  bytes.textContent = `${Math.floor(percent)}% · ${formatSize(sent)} of ${formatSize(total)}`;
}

function updateControls(skipped = 0) {
  button.disabled = !available || uploading || pending === 0;
  clear.disabled = uploading || queue.size === 0;
  pickFiles.disabled = pickFolder.disabled = username.disabled = password.disabled = uploading;
  count.textContent = pending;
  queueList.hidden = queue.size === 0;
  selection.textContent = skipped
    ? `${pending} queued. Skipped ${skipped} duplicate, empty, hidden, oversized, or unsupported ${skipped === 1 ? 'file' : 'files'}.`
    : pending === 0 ? (queue.size ? 'No videos waiting.' : 'No videos queued yet.')
      : `${pending} ${pending === 1 ? 'video' : 'videos'} ready to upload.`;
}

function addFiles(files) {
  if (uploading) return;
  let skipped = 0;
  const rows = document.createDocumentFragment();
  for (const file of files) {
    const path = file.webkitRelativePath || file.name;
    const extension = file.name.slice(file.name.lastIndexOf('.')).toLowerCase();
    if (!extensions.has(extension) || !file.size || file.size > maxBytes ||
        path.split('/').some(part => part.startsWith('.')) || queue.has(path)) {
      skipped++;
      continue;
    }
    const row = document.createElement('li');
    const name = document.createElement('span');
    name.className = 'queue-name';
    name.textContent = path;
    const result = document.createElement('span');
    result.className = 'queue-result';
    result.textContent = `Queued · ${formatSize(file.size)}`;
    row.append(name, result);
    rows.append(row);
    queue.set(path, {file, result});
    pending++;
  }
  queueList.append(rows);
  updateControls(skipped);
}

for (const [picker, input] of [[pickFiles, video], [pickFolder, folder]]) {
  picker.addEventListener('click', () => input.click());
  input.addEventListener('change', () => {
    addFiles(input.files);
    input.value = '';
  });
}
pickFolder.hidden = !('webkitdirectory' in folder);
dropZone.addEventListener('dragover', event => {
  event.preventDefault();
  event.dataTransfer.dropEffect = uploading ? 'none' : 'copy';
  if (!uploading) dropZone.dataset.active = '';
});
dropZone.addEventListener('dragleave', event => {
  if (!dropZone.contains(event.relatedTarget)) delete dropZone.dataset.active;
});
dropZone.addEventListener('drop', event => {
  event.preventDefault();
  delete dropZone.dataset.active;
  addFiles(event.dataTransfer.files);
});
clear.addEventListener('click', () => {
  queue.clear();
  queueList.replaceChildren();
  pending = 0;
  setStatus('', '');
  updateControls();
});

async function monitorStorage() {
  let message = 'Uploader unreachable';
  try {
    const response = await fetch('/upload/api/storage', {signal: AbortSignal.timeout(6000)});
    available = response.status === 204;
    message = available ? 'Storage online' : response.status === 503 ? 'Storage offline' : 'Storage unavailable';
  } catch {
    available = false;
  }
  storage.textContent = message;
  storage.dataset.state = available ? 'online' : 'offline';
  button.disabled = !available || uploading || pending === 0;
  setTimeout(monitorStorage, 15000);
}
monitorStorage();

function uploadFile(file, path, authorization, label) {
  showProgress(0, file.size);
  transfer.hidden = false;
  setStatus(`${label} · Uploading…`, 'active');
  return new Promise(resolve => {
    const req = new XMLHttpRequest();
    req.open('POST', '/upload/api/videos');
    req.setRequestHeader('Authorization', authorization);
    req.setRequestHeader('X-Filename', encodeURIComponent(path));
    req.setRequestHeader('Content-Type', 'application/octet-stream');
    req.responseType = 'json';
    req.upload.onprogress = event => {
      if (event.lengthComputable) showProgress(event.loaded, event.total);
    };
    req.upload.onload = () => {
      progress.removeAttribute('value');
      bytes.textContent = `${formatSize(file.size)} sent`;
      setStatus(`${label} · Checking and saving the video…`, 'active');
    };
    req.onload = () => resolve({code: req.status, message: req.response?.error || `Upload failed (HTTP ${req.status}).`});
    req.onerror = req.onabort = () => resolve({code: 0, message: 'Connection lost. Check Jellyfin before retrying.'});
    req.send(file);
  });
}

function rememberUpload(name) {
  const last = {name, time: Date.now()};
  showLastUpload(last);
  try {
    localStorage.setItem(historyKey, JSON.stringify(last));
  } catch {
    // A completed upload does not depend on browser storage.
  }
}

function warnBeforeLeaving(event) {
  event.preventDefault();
  event.returnValue = true;
}

form.addEventListener('submit', async event => {
  event.preventDefault();
  if (button.disabled) return;
  const credentials = new TextEncoder().encode(`${username.value.trim()}:${password.value}`);
  const authorization = 'Basic ' + btoa(Array.from(credentials, byte => String.fromCharCode(byte)).join(''));
  const total = pending;
  let uploaded = 0;
  let failed = 0;
  let paused = '';
  uploading = true;
  updateControls();
  window.addEventListener('beforeunload', warnBeforeLeaving);
  try {
    for (const [path, item] of queue) {
      if (!item.file) continue;
      if (!available) {
        paused = 'Media storage is unavailable.';
        break;
      }
      item.result.dataset.state = 'active';
      item.result.textContent = 'Uploading…';
      const label = `Video ${uploaded + failed + 1} of ${total}`;
      const {code, message} = await uploadFile(item.file, path, authorization, label);
      if (code === 201) {
        uploaded++;
        item.result.dataset.state = 'done';
        item.result.textContent = 'Uploaded';
        rememberUpload(path);
      } else if (!code || code === 401 || code === 403 || code === 429 || code >= 500) {
        item.result.dataset.state = 'paused';
        item.result.textContent = `Queued — ${message}`;
        paused = message;
        break;
      } else {
        failed++;
        item.result.dataset.state = 'failed';
        item.result.textContent = `Not uploaded — ${message}`;
      }
      item.file = null;
      pending--;
    }
  } finally {
    window.removeEventListener('beforeunload', warnBeforeLeaving);
    uploading = false;
    transfer.hidden = true;
    const summary = `${uploaded} uploaded · ${failed} failed.`;
    setStatus(summary + (paused ? ` Paused: ${paused}` : uploaded ? ' Videos appear in Jellyfin after its library scan.' : ''),
      paused ? 'paused' : failed ? 'failed' : 'done');
    updateControls();
  }
});
