package main

// indexHTML is the single-page UI served at /. Kept dependency-free (no CDN)
// so it works behind auth and offline.
const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>you-with-sub</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body {
    font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif;
    background: #0f1115; color: #e6e6e6; margin: 0; padding: 2rem 1rem;
    display: flex; justify-content: center;
  }
  .wrap { width: 100%; max-width: 680px; }
  h1 { font-size: 1.4rem; margin: 0 0 .25rem; }
  .sub { color: #8b93a7; margin: 0 0 1.5rem; font-size: .9rem; }
  label { display: block; font-size: .8rem; color: #aab2c5; margin: 1rem 0 .35rem; }
  input[type=text], select {
    width: 100%; padding: .65rem .75rem; border-radius: 8px;
    border: 1px solid #2a2f3a; background: #161922; color: #e6e6e6; font-size: 1rem;
  }
  .row { display: flex; gap: 1rem; flex-wrap: wrap; }
  .row > div { flex: 1; min-width: 160px; }
  .checks { display: flex; gap: 1.25rem; flex-wrap: wrap; margin-top: 1rem; }
  .checks label { display: flex; align-items: center; gap: .45rem; margin: 0; font-size: .9rem; color: #d6dbe6; }
  button {
    margin-top: 1.5rem; width: 100%; padding: .75rem; font-size: 1rem; font-weight: 600;
    border: 0; border-radius: 8px; background: #3b82f6; color: white; cursor: pointer;
  }
  button:disabled { background: #2a3550; color: #8b93a7; cursor: not-allowed; }
  .card { background: #141722; border: 1px solid #232838; border-radius: 12px; padding: 1.5rem; }
  .log {
    margin-top: 1.25rem; background: #0a0c10; border: 1px solid #232838; border-radius: 8px;
    padding: .75rem; height: 220px; overflow-y: auto; font-family: ui-monospace, Menlo, monospace;
    font-size: .78rem; white-space: pre-wrap; color: #9fb3c8; display: none;
  }
  .bar { height: 6px; background: #232838; border-radius: 4px; margin-top: 1rem; overflow: hidden; display: none; }
  .bar > div { height: 100%; width: 0; background: #3b82f6; transition: width .3s; }
  .status { margin-top: 1rem; font-size: .9rem; min-height: 1.2em; }
  .ok { color: #4ade80; } .err { color: #f87171; }
  a.dl { display: inline-block; margin-top: 1rem; color: #3b82f6; font-weight: 600; }
  details { margin-top: 2rem; font-size: .85rem; color: #8b93a7; }
  summary { cursor: pointer; }
  .cookie-row { display: flex; gap: .5rem; align-items: center; margin-top: .5rem; }
  .pill { font-size: .72rem; padding: .15rem .5rem; border-radius: 999px; }
  .pill.on { background: #14331f; color: #4ade80; } .pill.off { background: #331414; color: #f87171; }
</style>
</head>
<body>
<div class="wrap">
  <h1>you-with-sub</h1>
  <p class="sub">Download a YouTube video with embedded subtitles, QuickTime-compatible MP4.</p>

  <div class="card">
    <label for="url">YouTube URL</label>
    <input type="text" id="url" placeholder="https://www.youtube.com/watch?v=..." autofocus>

    <div class="row">
      <div>
        <label for="lang">Subtitle language</label>
        <select id="lang">
          <option value="iw" selected>Hebrew (iw)</option>
          <option value="en">English (en)</option>
          <option value="ar">Arabic (ar)</option>
          <option value="ru">Russian (ru)</option>
          <option value="es">Spanish (es)</option>
          <option value="fr">French (fr)</option>
        </select>
      </div>
      <div>
        <label for="quality">Quality</label>
        <select id="quality">
          <option value="1080">1080p (largest)</option>
          <option value="720" selected>720p (recommended)</option>
          <option value="480">480p (smallest)</option>
          <option value="best">Best available</option>
        </select>
      </div>
    </div>

    <div class="checks">
      <label><input type="checkbox" id="burnIn"> Burn-in subtitles (always visible)</label>
      <label><input type="checkbox" id="noSubs"> No subtitles</label>
      <label><input type="checkbox" id="keepCodec"> Keep original codec</label>
    </div>

    <button id="go">Download</button>

    <div class="bar" id="bar"><div id="barfill"></div></div>
    <div class="status" id="status"></div>
    <div class="log" id="log"></div>
  </div>

  <details>
    <summary>Cookies (fixes "429" / "confirm you're not a bot")</summary>
    <p>Export <code>cookies.txt</code> from a browser where you're logged into YouTube
       (use the "Get cookies.txt LOCALLY" extension), then upload it here. Server IPs
       get rate-limited without it, and cookies expire - re-upload when downloads start failing.</p>
    <div class="cookie-row">
      <input type="file" id="cookieFile" accept=".txt">
      <button id="uploadCookies" style="margin:0; width:auto; padding:.5rem 1rem;">Upload</button>
      <span class="pill off" id="cookiePill">checking...</span>
    </div>
  </details>
</div>

<script>
const $ = id => document.getElementById(id);
const logEl = $('log'), statusEl = $('status'), bar = $('bar'), barfill = $('barfill');
const pctRe = /\[download\]\s+([\d.]+)%/;

function addLog(line) {
  logEl.style.display = 'block';
  logEl.textContent += line + '\n';
  logEl.scrollTop = logEl.scrollHeight;
  const m = line.match(pctRe);
  if (m) { bar.style.display = 'block'; barfill.style.width = m[1] + '%'; }
}

$('go').addEventListener('click', async () => {
  const url = $('url').value.trim();
  if (!url) { statusEl.textContent = 'Enter a URL.'; statusEl.className = 'status err'; return; }

  $('go').disabled = true;
  logEl.textContent = ''; logEl.style.display = 'none';
  bar.style.display = 'none'; barfill.style.width = '0';
  statusEl.textContent = 'Starting...'; statusEl.className = 'status';

  const body = new URLSearchParams({
    url,
    lang: $('lang').value,
    quality: $('quality').value,
    burnIn: $('burnIn').checked,
    noSubs: $('noSubs').checked,
    keepCodec: $('keepCodec').checked,
  });

  let id;
  try {
    const res = await fetch('/api/jobs', { method: 'POST', body });
    if (!res.ok) throw new Error(await res.text());
    id = (await res.json()).id;
  } catch (e) {
    statusEl.textContent = 'Failed to start: ' + e.message; statusEl.className = 'status err';
    $('go').disabled = false; return;
  }

  statusEl.textContent = 'Downloading...';
  const es = new EventSource('/api/jobs/' + id + '/events');
  es.addEventListener('progress', e => addLog(e.data.replace(/\\n/g, '\n')));
  es.addEventListener('done', e => {
    es.close();
    bar.style.display = 'block'; barfill.style.width = '100%';
    statusEl.innerHTML = 'Done. <a class="dl" href="' + e.data + '">Download the file</a>';
    statusEl.className = 'status ok';
    window.location = e.data;
    $('go').disabled = false;
  });
  es.addEventListener('error', e => {
    es.close();
    statusEl.textContent = 'Error: ' + (e.data || 'connection lost'); statusEl.className = 'status err';
    $('go').disabled = false;
  });
});

async function refreshCookieStatus() {
  try {
    const r = await fetch('/api/cookies');
    const j = await r.json();
    const pill = $('cookiePill');
    if (j.present) { pill.textContent = 'cookies loaded'; pill.className = 'pill on'; }
    else { pill.textContent = 'no cookies'; pill.className = 'pill off'; }
  } catch (e) {}
}

$('uploadCookies').addEventListener('click', async () => {
  const f = $('cookieFile').files[0];
  if (!f) { return; }
  const fd = new FormData(); fd.append('cookies', f);
  const r = await fetch('/api/cookies', { method: 'POST', body: fd });
  if (r.ok) { refreshCookieStatus(); }
});

refreshCookieStatus();
</script>
</body>
</html>`
