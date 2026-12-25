// Records a web page in real time to an MP4, using headless Chrome and ffmpeg.
// No npm packages: Node 22+ has a WebSocket client built in.
//
//   node bench/record.mjs <url> <seconds> <out.mp4> [fps=5] [width=1600] [height=900]
//
// Each frame is a screenshot with its capture time; ffmpeg shows every frame
// for exactly as long as it was on screen, so the video plays in real time.
import { spawn, execFileSync } from 'node:child_process';
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const [url, seconds, out, fps = '5', width = '1600', height = '900'] = process.argv.slice(2);
if (!url || !seconds || !out) {
  console.error('usage: node bench/record.mjs <url> <seconds> <out.mp4> [fps] [width] [height]');
  process.exit(2);
}
const CHROME = process.env.CHROME || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const port = 9333 + Math.floor(Math.random() * 500);
const profile = mkdtempSync(join(tmpdir(), 'rec-profile-'));
const frames = mkdtempSync(join(tmpdir(), 'rec-frames-'));
const chrome = spawn(CHROME, ['--headless=new', `--remote-debugging-port=${port}`, `--user-data-dir=${profile}`,
  '--hide-scrollbars', '--disable-gpu', `--window-size=${width},${height}`, 'about:blank'], { stdio: 'ignore' });

const sleep = ms => new Promise(r => setTimeout(r, ms));
let pageWs;
for (let i = 0; i < 50 && !pageWs; i++) {
  await sleep(200);
  try {
    const list = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json();
    pageWs = list.find(t => t.type === 'page')?.webSocketDebuggerUrl;
  } catch { /* not up yet */ }
}
if (!pageWs) { console.error('chrome did not start'); chrome.kill(); process.exit(1); }

const ws = new WebSocket(pageWs);
await new Promise((res, rej) => { ws.onopen = res; ws.onerror = rej; });
let id = 0;
const waiting = new Map();
ws.onmessage = e => { const m = JSON.parse(e.data); if (m.id && waiting.has(m.id)) { waiting.get(m.id)(m); waiting.delete(m.id); } };
const send = (method, params = {}) => new Promise(res => { const n = ++id; waiting.set(n, res); ws.send(JSON.stringify({ id: n, method, params })); });

await send('Emulation.setDeviceMetricsOverride', { width: +width, height: +height, deviceScaleFactor: 1, mobile: false });
await send('Page.enable');
await send('Page.navigate', { url });
await sleep(1500);

const interval = 1000 / +fps, start = Date.now(), end = start + +seconds * 1000;
const list = [];
let n = 0;
while (Date.now() < end) {
  const shotAt = Date.now();
  const r = await send('Page.captureScreenshot', { format: 'jpeg', quality: 85 });
  const file = join(frames, `f${String(n++).padStart(6, '0')}.jpg`);
  writeFileSync(file, Buffer.from(r.result.data, 'base64'));
  list.push({ file, at: shotAt });
  const wait = start + n * interval - Date.now();
  if (wait > 0) await sleep(wait);
}
ws.close();
chrome.kill();

// concat list: each frame lasts until the next one was taken.
let concat = '';
list.forEach((f, i) => {
  const next = i + 1 < list.length ? list[i + 1].at : f.at + interval;
  concat += `file '${f.file}'\nduration ${((next - f.at) / 1000).toFixed(3)}\n`;
});
concat += `file '${list[list.length - 1].file}'\n`;
const listFile = join(frames, 'list.txt');
writeFileSync(listFile, concat);
execFileSync('ffmpeg', ['-y', '-loglevel', 'error', '-f', 'concat', '-safe', '0', '-i', listFile,
  '-vf', `fps=${fps},format=yuv420p`, '-c:v', 'libx264', '-preset', 'medium', '-crf', '20', '-movflags', '+faststart', out]);
rmSync(frames, { recursive: true, force: true });
rmSync(profile, { recursive: true, force: true });
console.log(`recorded ${list.length} frames over ${((Date.now() - start) / 1000).toFixed(1)}s → ${out}`);
