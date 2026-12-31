// Shared configuration for the GoDDI browser regression suites.
//
// Every value is overridable from the environment so this harness is not tied
// to one developer's machine. Run against an isolated server only; these suites
// create and delete test rows in the configured database.
const fs = require('fs');
const path = require('path');
const os = require('os');

// Fail with an actionable message rather than a bare MODULE_NOT_FOUND when a
// fresh checkout has not installed the harness dependencies yet.
try {
  require.resolve('playwright');
} catch (e) {
  console.error(
    'playwright is not resolvable. Install it for this harness:\n' +
    '  cd test/browser && npm install\n' +
    'or point NODE_PATH at an existing playwright installation.\n' +
    'See test/browser/README.md.'
  );
  process.exit(2);
}

const BASE = process.env.GODDI_BASE_URL || 'http://127.0.0.1:18080';
const USER = process.env.GODDI_ADMIN_USER || 'admin';
const PASS = process.env.GODDI_ADMIN_PASS || '';
const SHOT_DIR = process.env.GODDI_SHOT_DIR || path.join(os.tmpdir(), 'goddi-browser-shots');

// Resolve a Chromium/Chrome executable. Honour an explicit path first, then
// common Playwright cache layouts, then system browsers. Returning undefined
// lets Playwright use its own bundled browser when installed.
function chromiumPath() {
  if (process.env.GODDI_CHROMIUM) return process.env.GODDI_CHROMIUM;
  const home = os.homedir();
  const candidates = [
    path.join(home, 'Library/Caches/ms-playwright'),
    path.join(home, '.cache/ms-playwright'),
  ];
  for (const root of candidates) {
    if (!fs.existsSync(root)) continue;
    for (const dir of fs.readdirSync(root).sort().reverse()) {
      if (!dir.startsWith('chromium')) continue;
      const exe = path.join(root, dir, 'chrome-headless-shell-mac-arm64/chrome-headless-shell');
      const linux = path.join(root, dir, 'chrome-linux/headless_shell');
      const win = path.join(root, dir, 'chrome-win/headless_shell.exe');
      for (const p of [exe, linux, win]) {
        if (fs.existsSync(p)) return p;
      }
    }
  }
  for (const p of [
    '/usr/bin/chromium',
    '/usr/bin/google-chrome',
    '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  ]) {
    if (fs.existsSync(p)) return p;
  }
  return undefined; // Playwright's own managed browser
}

function shot(name) {
  fs.mkdirSync(SHOT_DIR, { recursive: true });
  return path.join(SHOT_DIR, name);
}

function launchOpts() {
  const opts = { headless: true, args: ['--no-sandbox'] };
  const exe = chromiumPath();
  if (exe) opts.executablePath = exe;
  return opts;
}

// On a loaded runner the login request may finish after a fixed delay.
// Require a real response, the SPA redirect and a mounted application shell.
async function submitLogin(page, submit = () => page.locator('button[type="submit"], .t-button--theme-primary').first().click()) {
  const [reply] = await Promise.all([
    page.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/v1/auth/login'),
    submit()
  ]);
  if (!reply.ok()) throw new Error('Sign-in failed with HTTP ' + reply.status());
  await page.waitForURL(url => url.origin === new URL(BASE).origin && !url.pathname.startsWith('/login'));
  await page.locator('.td-shell').first().waitFor({ state: 'visible' });
}

async function loginSeeded(page) {
  await page.goto(BASE + '/login', { waitUntil: 'networkidle' });
  await page.locator('input').nth(0).fill(USER);
  await page.locator('input').nth(1).fill(PASS);
  await submitLogin(page);
}

// --- Harness correctness helpers -------------------------------------------
//
// Four rounds of this project produced FALSE DEFECTS because the probe was
// wrong, not the app: an over-broad request interception also aborted /auth/me
// (redirecting to login), an address list was read without its space filter,
// a theme scheme was written to localStorage only to be overwritten by
// overrideThemeSettings, and a `.t-dialog__body` selector missed the real
// `.t-dialog__body__icon` node. These helpers make those mistakes loud.

/**
 * Fail unless a page is really showing application content. A probe that
 * silently lands on /login reports every feature as broken; assert first.
 */
async function assertAuthenticated(page, context = 'probe') {
  const url = page.url();
  if (url.includes('/login')) {
    throw new Error(`[${context}] landed on /login - the probe is unauthenticated, results are meaningless`);
  }
  const hasShell = await page.evaluate(() => Boolean(document.querySelector('.td-shell, .td-page')));
  if (!hasShell) throw new Error(`[${context}] no app shell rendered - page did not mount`);
}

/**
 * Abort only the listed API patterns. Intercepting a broad `**\/api\/**`
 * pattern also kills /auth/me and makes every page look like an error state.
 */
async function failOnly(page, patterns) {
  for (const pattern of patterns) {
    if (pattern === '**/api/**' || pattern === '**/api/v1/**') {
      throw new Error('failOnly refuses broad patterns: name the exact endpoint, e.g. **/api/v1/dns/zones**');
    }
    await page.route(pattern, route => route.abort());
  }
}

/**
 * Read a dialog by visibility, not by index. TDesign keeps hidden clones in
 * the DOM, so `.t-dialog` alone resolves several nodes and `.first()` may be
 * an invisible one. Returns the visible dialog locator.
 */
function visibleDialog(page) {
  return page.locator('.t-dialog:visible').first();
}

/** Full innerText of the single visible dialog, or null. */
async function visibleDialogText(page) {
  return page.evaluate(() => {
    const dialogs = [...document.querySelectorAll('.t-dialog')].filter(d => d.getBoundingClientRect().height > 0);
    return dialogs.length ? dialogs[0].innerText.replace(/\s+/g, ' ').trim() : null;
  });
}

/**
 * Read the RemoteTable error state. The alert carries `.remote-table-error`,
 * NOT `.t-alert--theme-error` - that guessed class does not exist and made
 * correct pages look broken in earlier rounds.
 */
async function remoteTableError(page, timeout = 6000) {
  const alert = page.locator('.remote-table-error').first();
  try {
    await alert.waitFor({ state: 'visible', timeout });
  } catch {
    return null;
  }
  const text = (await alert.innerText()).replace(/\s+/g, ' ').trim();
  const hasRetry = (await alert.locator('button').count()) > 0;
  return { text, hasRetry };
}

// Remove only the uniquely named token created by this isolated run. Check
// both the delete result and a fresh list, without logging a token value.
async function checkAndRemoveTestToken(page, name, secret) {
  return page.evaluate(async ({ name, secret }) => {
    const headers = {
      Authorization: 'Bearer ' + sessionStorage.getItem('token'),
      'X-CSRF-Token': sessionStorage.getItem('csrf_token') || ''
    };
    const list = async () => {
      const reply = await fetch('/api/v1/tokens', { headers, cache: 'no-store' });
      if (!reply.ok) throw new Error('Token list returned HTTP ' + reply.status);
      const { data } = await reply.json();
      if (!Array.isArray(data)) throw new Error('Expected a list of API tokens');
      return data;
    };
    const rows = (await list()).filter(t => t.name === name);
    if (rows.length !== 1 || !rows[0].id) return { redacted: false, removed: false };
    const redacted = Boolean(secret) && !JSON.stringify(rows[0]).includes(secret);
    const id = rows[0].id;
    const reply = await fetch('/api/v1/tokens/' + encodeURIComponent(id), { method: 'DELETE', headers });
    const removed = reply.ok && !(await list()).some(t => t.id === id);
    return { redacted, removed };
  }, { name, secret });
}

async function waitForExceptionPage(page, path) {
  const code = page.locator('.exception-wrap .exception-code');
  await code.waitFor({ state: 'visible' });
  if ((await code.innerText()).trim() !== path.slice(1)) throw new Error('Unexpected error page for ' + path);
  await page.locator('.exception-wrap .t-button').waitFor({ state: 'visible' });
}

// Navigation can finish before the first list fetch, especially when a
// route is lazy-loaded. Also wait for any secondary table on the page.
async function waitForRemoteTable(page) {
  await page.locator('.remote-table[aria-busy="false"] .t-table').first().waitFor({ state: 'visible' });
  await page.waitForFunction(() => !document.querySelector('.remote-table[aria-busy="true"]'));
}

// A route can finish navigating before its lazy view mounts. Wait for both
// the requested title and an actual table, then take one DOM snapshot.
async function checkSeededTable(page, step, path, title) {
  await page.goto(BASE + path, { waitUntil: 'domcontentloaded' });
  await page.locator('.t-table').first().waitFor({ state: 'visible' });
  await page.waitForFunction(value => document.body.innerText.includes(value), title);
  const { titled, tables, legacy } = await page.evaluate(value => ({
    titled: document.body.innerText.includes(value),
    tables: document.querySelectorAll('.t-table').length,
    legacy: document.querySelectorAll('.n-data-table, .n-modal, .n-form-item, .n-progress, .n-statistic, .n-tabs, .n-drawer').length
  }), title);
  step(path + ' renders TDesign', titled && tables > 0 && !legacy, `tables=${tables} naive=${legacy}`);
}

module.exports = {
  BASE,
  USER,
  PASS,
  SHOT_DIR,
  EXEC: chromiumPath(),
  shot,
  launchOpts,
  submitLogin,
  loginSeeded,
  checkSeededTable,
  checkAndRemoveTestToken,
  waitForRemoteTable,
  waitForExceptionPage,
  assertAuthenticated,
  failOnly,
  visibleDialog,
  visibleDialogText,
  remoteTableError
};