// Browser suite for the /settings/system page (UI47): default list, empty and
// error handling, real submit, permission gating, narrow viewport and a
// language switch.
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts } = require('./common.cjs');

(async () => {
  const b = await chromium.launch(launchOpts());
  const p = await b.newPage({ viewport: { width: 1440, height: 900 } });
  const errs = [];
  p.on('pageerror', (e) => errs.push('PAGEERROR: ' + e.message));
  p.on('console', (m) => {
    if (m.type() === 'error' && !/401|403|500/.test(m.text())) errs.push('CONSOLE: ' + m.text().slice(0, 160));
  });
  const step = (n, ok, x = '') => console.log(`${ok ? 'PASS' : 'FAIL'} | ${n}${x ? ' | ' + x : ''}`);

  const login = async (name, pass) => {
    await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
    await p.evaluate(() => sessionStorage.clear());
    await p.reload({ waitUntil: 'networkidle' });
    await p.locator('input').nth(0).fill(name);
    await p.locator('input').nth(1).fill(pass);
    await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
    await p.waitForTimeout(1600);
    return !p.url().includes('/login');
  };

  step('admin login', await login(USER, PASS));
  await p.goto(BASE + '/settings/system', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  const body = await p.locator('body').innerText();
  step('settings list renders by default', (await p.locator('.t-card').count()) > 1 && /设置|Settings/i.test(body), body.slice(0, 160));
  step('save offered to a writer', (await p.locator('button', { hasText: /^保存$|^Save$/ }).count()) > 0);

  // A real submit round-trip. The assertion does not assume the API order
  // equals the render order: it snapshots every setting, submits through the
  // UI, and proves exactly one key changed to the submitted value.
  const token = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');
  const snapshot = async () => p.evaluate(async (tok) => {
    const r = await fetch('/api/v1/system/settings', { headers: { Authorization: `Bearer ${tok}` } });
    const j = await r.json();
    const map = {};
    for (const s of (j.data || [])) map[s.key] = String(s.value);
    return map;
  }, token);
  const before = await snapshot();
  const numeric = p.locator('.t-input-number input').first();
  if (await numeric.count()) {
    const row = p.locator('.setting-row', { has: numeric }).first();
    const original = await numeric.inputValue();
    const probe = String(Number(original) + 1);
    await numeric.fill(probe);
    await row.getByRole('button', { name: /^保存$|^Save$/ }).first().click();
    await p.waitForTimeout(1200);
    const after = await snapshot();
    const changed = Object.keys(after).filter((k) => after[k] !== before[k]);
    step('submit persists through the real API', changed.length === 1 && after[changed[0]] === probe,
      `changed=${JSON.stringify(changed)} value=${changed.length ? after[changed[0]] : 'none'}`);
    await numeric.fill(original);
    await row.getByRole('button', { name: /^保存$|^Save$/ }).first().click();
    await p.waitForTimeout(1200);
    const restored = await snapshot();
    step('original value restored', JSON.stringify(restored) === JSON.stringify(before));
  } else step('numeric setting present', false, 'none found');

  // Error state: a failing read must surface, not render a blank page.
  await p.route('**/api/v1/system/settings*', (route) => route.fulfill({ status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}' }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  const errBody = await p.locator('body').innerText();
  step('error state surfaces', /boom|失败|failed/i.test(errBody) || (await p.locator('.t-message').count()) > 0, errBody.slice(0, 160));
  await p.unroute('**/api/v1/system/settings*');

  // Empty state.
  await p.route('**/api/v1/system/settings*', (route) => route.fulfill({ status: 200, contentType: 'application/json', body: '{"code":0,"message":"success","data":[]}' }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.locator('.t-empty').first().waitFor({ state: 'visible', timeout: 10000 });
  step('empty state renders', (await p.locator('.t-empty').count()) > 0);
  await p.unroute('**/api/v1/system/settings*');

  // Narrow viewport plus language switch on the real list.
  await p.setViewportSize({ width: 1024, height: 768 });
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  step('no horizontal overflow at 1024px', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const enBody = await p.locator('body').innerText();
  step('language switch translates the page', /Settings|Save/i.test(enBody));
  step('no raw i18n keys', !/settings\.(items|title)|common\./.test(enBody));

  // Permission: a reader gets no save button.
  const perms = await p.evaluate(async ({ tok, csrf }) => {
    const r = await fetch('/api/v1/permissions', { headers: { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf } });
    const j = await r.json();
    return (j.data || []).filter((x) => x.action === 'read').map((x) => x.id);
  }, { tok: token, csrf });
  const made = await p.evaluate(async ({ tok, csrf, ids }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
    const role = await (await fetch('/api/v1/roles', { method: 'POST', headers: h, body: JSON.stringify({ name: 'ui47-reader-' + Date.now(), description: 'ui47' }) })).json();
    const roleID = role.data && role.data.id;
    await fetch(`/api/v1/roles/${roleID}/permissions`, { method: 'PUT', headers: h, body: JSON.stringify({ permission_ids: ids }) });
    const name = 'ui47_reader' + Date.now();
    const user = await (await fetch('/api/v1/users', { method: 'POST', headers: h, body: JSON.stringify({ username: name, password: 'AdminPass-0123456789', must_change_password: false }) })).json();
    const userID = user.data && user.data.id;
    await fetch(`/api/v1/users/${userID}/roles`, { method: 'POST', headers: h, body: JSON.stringify({ role_ids: [roleID] }) });
    return { name, roleID, userID };
  }, { tok: token, csrf, ids: perms });
  step('reader account created', Boolean(made.userID && made.roleID));
  step('reader login', await login(made.name, 'AdminPass-0123456789'));
  await p.goto(BASE + '/settings/system', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  step('reader sees no save action', (await p.locator('button', { hasText: /^保存$|^Save$/ }).count()) === 0);

  await p.evaluate(async ({ tok, csrf, userID, roleID }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
    await fetch(`/api/v1/users/${userID}`, { method: 'DELETE', headers: h });
    await fetch(`/api/v1/roles/${roleID}`, { method: 'DELETE', headers: h });
  }, { tok: token, csrf, userID: made.userID, roleID: made.roleID });

  await p.screenshot({ path: shot('ui-settings-system.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
