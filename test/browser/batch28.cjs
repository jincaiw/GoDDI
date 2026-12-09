// Browser suite for UI44 (/tools/diagnostics, the frontend mapping of the
// contract's /system/diagnostics): the page asks the server to run its local
// diagnostics, shows the real job the server produced, refuses to invent a
// result before the first run, gates the run action on permission, survives an
// error read, fits 1024px and translates on a language switch.
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts } = require('./common.cjs');

(async () => {
  const b = await chromium.launch(launchOpts());
  const p = await b.newPage({ viewport: { width: 1440, height: 900 } });
  const errs = [];
  p.on('pageerror', (e) => errs.push('PAGEERROR: ' + e.message));
  const step = (n, ok, x = '') => console.log(`${ok ? 'PASS' : 'FAIL'} | ${n}${x ? ' | ' + x : ''}`);

  await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
  await p.locator('input').nth(0).fill(USER);
  await p.locator('input').nth(1).fill(PASS);
  await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
  await p.waitForTimeout(1800);
  step('logged in', !p.url().includes('/login'));

  await p.goto(BASE + '/tools/diagnostics', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  const before = await p.locator('body').innerText();
  step('UI44 empty state before the first run',
    /尚未运行|not been run/i.test(before) && !/goroutines/i.test(before),
    before.slice(0, 160).replace(/\n/g, '|'));
  step('UI44 run action offered to a writer', (await p.locator('button', { hasText: /运行诊断|Run diagnostics/i }).count()) > 0);
  step('UI44 no raw i18n keys', !/settings\.diagnostics\.|diagnostics\./.test(before));

  // A real run through the real API.
  await p.locator('button', { hasText: /运行诊断|Run diagnostics/i }).first().click();
  await p.waitForTimeout(2500);
  const after = await p.locator('body').innerText();
  step('UI44 real job reported',
    /committed/i.test(after) && /本地诊断|goroutines/i.test(after) && /任务 ID|Job ID/i.test(after),
    after.slice(0, 260).replace(/\n/g, '|'));
  step('UI44 summary is the server summary', /no remote node|data-plane probe/i.test(after));

  // Error state must surface rather than a silent blank page.
  await p.route('**/api/v2/system/diagnostics*', (route) => route.fulfill({ status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}' }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  await p.locator('button', { hasText: /运行诊断|Run diagnostics/i }).first().click().catch(() => {});
  await p.waitForTimeout(1200);
  const errBody = await p.locator('body').innerText();
  step('UI44 error surfaces', /boom|失败|failed/i.test(errBody) || (await p.locator('.t-message').count()) > 0);
  await p.unroute('**/api/v2/system/diagnostics*');

  await p.setViewportSize({ width: 1024, height: 768 });
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  step('UI44 no overflow at 1024px', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  await p.setViewportSize({ width: 1440, height: 900 });

  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const enBody = await p.locator('body').innerText();
  step('UI44 English renders', /Diagnostics|Run diagnostics/i.test(enBody) && !/settings\.diagnostics\./.test(enBody));

  // Permission: a read-only principal gets no run action.
  const token = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');
  const perms = await p.evaluate(async ({ tok, csrf }) => {
    const r = await fetch('/api/v1/permissions', { headers: { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf } });
    const j = await r.json();
    return (j.data || []).filter((x) => x.action === 'read').map((x) => x.id);
  }, { tok: token, csrf });
  const made = await p.evaluate(async ({ tok, csrf, ids }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
    const role = await (await fetch('/api/v1/roles', { method: 'POST', headers: h, body: JSON.stringify({ name: 'ui44-reader-' + Date.now(), description: 'ui44' }) })).json();
    const roleID = role.data && role.data.id;
    await fetch(`/api/v1/roles/${roleID}/permissions`, { method: 'PUT', headers: h, body: JSON.stringify({ permission_ids: ids }) });
    const name = 'ui44_reader' + Date.now();
    const user = await (await fetch('/api/v1/users', { method: 'POST', headers: h, body: JSON.stringify({ username: name, password: 'AdminPass-0123456789', must_change_password: false }) })).json();
    const userID = user.data && user.data.id;
    await fetch(`/api/v1/users/${userID}/roles`, { method: 'POST', headers: h, body: JSON.stringify({ role_ids: [roleID] }) });
    return { name, roleID, userID };
  }, { tok: token, csrf, ids: perms });
  step('UI44 read-only account created', Boolean(made.userID && made.roleID));
  if (made.userID) {
    await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
    await p.evaluate(() => sessionStorage.clear());
    await p.reload({ waitUntil: 'networkidle' });
    await p.locator('input').nth(0).fill(made.name);
    await p.locator('input').nth(1).fill('AdminPass-0123456789');
    await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
    await p.waitForTimeout(1600);
    await p.goto(BASE + '/tools/diagnostics', { waitUntil: 'networkidle' });
    await p.waitForTimeout(1100);
    step('UI44 read-only sees no run action',
      (await p.locator('button', { hasText: /运行诊断|Run diagnostics/i }).count()) === 0);
    await p.evaluate(async ({ tok, csrf, userID, roleID }) => {
      const h = { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
      await fetch(`/api/v1/users/${userID}`, { method: 'DELETE', headers: h });
      await fetch(`/api/v1/roles/${roleID}`, { method: 'DELETE', headers: h });
    }, { tok: token, csrf, userID: made.userID, roleID: made.roleID });
  }

  await p.screenshot({ path: shot('ui-diagnostics.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
