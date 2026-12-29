#!/usr/bin/env node
// Serves the built static demo under /demo/ and loads it in headless Chrome
// via CDP (Node 24 native WebSocket, zero extra dependencies) to catch bundle
// evaluation order, missing fixture, and runtime console/404 regressions.

import { spawn } from 'node:child_process';
import { existsSync, mkdtempSync, readFileSync, rmSync, statSync } from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const demoDir = path.resolve(process.argv[2] || path.join(here, '..', 'dist-demo'));

if (!existsSync(path.join(demoDir, 'index.html')) || !existsSync(path.join(demoDir, 'demo-fixtures.json'))) {
  console.error(`smoke-demo: missing index.html or demo-fixtures.json in ${demoDir}`);
  process.exit(1);
}

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.woff2': 'font/woff2',
  '.ico': 'image/x-icon',
};

function findChrome() {
  const candidates = [
    process.env.CHROME_BIN,
    '/usr/local/bin/chrome',
    '/usr/bin/google-chrome',
    '/usr/bin/chromium',
    '/usr/bin/chromium-browser',
  ].filter(Boolean);
  for (const bin of candidates) {
    if (existsSync(bin)) return bin;
  }
  throw new Error('No headless Chrome/Chromium binary found (set CHROME_BIN)');
}

const server = http.createServer((req, res) => {
  const u = new URL(req.url || '/', 'http://127.0.0.1');
  if (!u.pathname.startsWith('/demo/')) {
    res.writeHead(404);
    res.end('Not Found');
    return;
  }
  let rel = u.pathname.slice('/demo/'.length);
  if (!rel || rel.endsWith('/')) rel += 'index.html';
  const filePath = path.resolve(demoDir, rel);
  if (!filePath.startsWith(demoDir + path.sep) && filePath !== demoDir) {
    res.writeHead(403);
    res.end('Forbidden');
    return;
  }
  if (!existsSync(filePath) || !statSync(filePath).isFile()) {
    res.writeHead(404);
    res.end('Not Found');
    return;
  }
  const ext = path.extname(filePath).toLowerCase();
  res.writeHead(200, { 'Content-Type': MIME[ext] || 'application/octet-stream' });
  res.end(readFileSync(filePath));
});

await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
const { port } = server.address();
const demoUrl = `http://127.0.0.1:${port}/demo/`;

const chromeBin = findChrome();
const userDataDir = mkdtempSync(path.join(os.tmpdir(), 'fjord-smoke-'));
const chromeEnv = { ...process.env };
delete chromeEnv.DBUS_SESSION_BUS_ADDRESS;
const chrome = spawn(
  chromeBin,
  [
    '--headless=new',
    '--no-sandbox',
    '--disable-gpu',
    '--disable-dev-shm-usage',
    '--no-first-run',
    '--no-default-browser-check',
    '--disable-background-networking',
    '--disable-sync',
    '--disable-extensions',
    `--user-data-dir=${userDataDir}`,
    '--remote-debugging-port=0',
    'about:blank',
  ],
  { stdio: ['ignore', 'pipe', 'pipe'], env: chromeEnv },
);

let stderrBuf = '';
const activePortFile = path.join(userDataDir, 'DevToolsActivePort');
const wsUrl = await new Promise((resolve, reject) => {
  let settled = false;
  const finish = (err, val) => {
    if (settled) return;
    settled = true;
    clearTimeout(timer);
    clearInterval(poll);
    if (err) reject(err);
    else resolve(val);
  };
  const timer = setTimeout(() => finish(new Error(`Chrome DevTools did not start:\n${stderrBuf}`)), 45000);
  const poll = setInterval(() => {
    if (!existsSync(activePortFile)) return;
    const lines = readFileSync(activePortFile, 'utf8').trim().split(/\r?\n/);
    if (lines.length >= 2 && /^\d+$/.test(lines[0])) {
      finish(null, `ws://127.0.0.1:${lines[0]}${lines[1]}`);
    }
  }, 150);
  chrome.stderr.on('data', (chunk) => {
    stderrBuf += chunk.toString();
    const m = /DevTools listening on (ws:\/\/[^\s]+)/.exec(stderrBuf);
    if (m) finish(null, m[1]);
  });
  chrome.on('exit', (code) => {
    finish(new Error(`Chrome exited early (${code}):\n${stderrBuf}`));
  });
});

let failed = false;
try {
  const debugPort = new URL(wsUrl).port;
  const targets = await (await fetch(`http://127.0.0.1:${debugPort}/json/list`)).json();
  const pageTarget = targets.find((t) => t.type === 'page' && t.webSocketDebuggerUrl);
  if (!pageTarget) throw new Error('No Chrome page target found');

  const ws = new WebSocket(pageTarget.webSocketDebuggerUrl);
  await new Promise((resolve, reject) => {
    ws.addEventListener('open', resolve, { once: true });
    ws.addEventListener('error', reject, { once: true });
  });

  let nextId = 1;
  const pending = new Map();
  const errors = [];

  ws.addEventListener('message', (ev) => {
    const msg = JSON.parse(String(ev.data));
    if (msg.id && pending.has(msg.id)) {
      const { resolve, reject } = pending.get(msg.id);
      pending.delete(msg.id);
      if (msg.error) reject(new Error(msg.error.message));
      else resolve(msg.result);
      return;
    }
    if (msg.method === 'Runtime.exceptionThrown') {
      const d = msg.params?.exceptionDetails;
      errors.push(`exception: ${d?.exception?.description || d?.text || 'unknown'}`);
    } else if (msg.method === 'Runtime.consoleAPICalled' && msg.params?.type === 'error') {
      const text = (msg.params.args || []).map((a) => a.value ?? a.description ?? '').join(' ');
      errors.push(`console.error: ${text}`);
    } else if (msg.method === 'Network.responseReceived') {
      const r = msg.params?.response;
      if (r && r.status >= 400) {
        errors.push(`HTTP ${r.status} ${r.url}`);
      }
    }
  });

  const send = (method, params = {}) =>
    new Promise((resolve, reject) => {
      const id = nextId++;
      pending.set(id, { resolve, reject });
      ws.send(JSON.stringify({ id, method, params }));
    });

  await send('Page.enable');
  await send('Runtime.enable');
  await send('Network.enable');
  await send('Page.navigate', { url: demoUrl });

  const deadline = Date.now() + 12000;
  let bodyText = '';
  while (Date.now() < deadline) {
    const r = await send('Runtime.evaluate', {
      expression: 'document.body ? document.body.innerText : ""',
      returnByValue: true,
    });
    bodyText = String(r?.result?.value || '');
    if (bodyText.includes('fjord is not answering')) {
      errors.push('Rendered "fjord is not answering." instead of simulated host');
      break;
    }
    if (bodyText.includes('Simulated host') && bodyText.includes('Stacks') && bodyText.includes('AdGuard Home')) {
      break;
    }
    await new Promise((r) => setTimeout(r, 200));
  }

  if (!bodyText.includes('Simulated host')) {
    errors.push('Missing "Simulated host" demo banner');
  }
  if (!bodyText.includes('Stacks') || !bodyText.includes('AdGuard Home')) {
    errors.push(`Simulated dashboard did not render expected stacks; body=${JSON.stringify(bodyText.slice(0, 300))}`);
  }

  ws.close();
  if (errors.length > 0) {
    console.error('smoke-demo FAILED:');
    for (const e of errors) console.error('  -', e);
    failed = true;
  } else {
    console.log(`smoke-demo OK: ${demoUrl} rendered simulated stacks with 0 console/HTTP errors`);
  }
} finally {
  chrome.kill('SIGKILL');
  server.close();
  await new Promise((resolve) => {
    if (chrome.exitCode !== null || chrome.signalCode !== null) return resolve();
    const t = setTimeout(resolve, 1000);
    chrome.once('exit', () => {
      clearTimeout(t);
      resolve();
    });
  });
  try {
    rmSync(userDataDir, { recursive: true, force: true, maxRetries: 5, retryDelay: 50 });
  } catch {}
}

process.exit(failed ? 1 : 0);
