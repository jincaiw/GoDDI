// Browser suite for UI40 (/settings/license): the page renders the licence
// status the server reported, refuses to render an unknown status as a raw
// i18n key, gates the install action on permission, survives empty and error
// reads, fits 1024px, and translates on a language switch.
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts } = require('./common.cjs');

const STATUS_BODY = {
  enforcement: 'disabled', status: 'unlicensed', allow_writes: true,
  reason: 'licence enforcement is not configured on this deployment'
};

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

  await p.goto(BASE + '/settings/license', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  const body = await p.locator('body').innerText();
  step('UI40 page renders with server facts',
    /授权|License/i.test(body) && /未启用|Disabled/i.test(body) && /未授权|Unlicensed/i.test(body),
    body.slice(0, 200).replace(/\n/g, '|'));
  step('UI40 reason from the server is shown', /enforcement is not configured/i.test(body));
  step('UI40 install offered to a writer', (await p.locator('button', { hasText: /安装许可证|Install Licence/i }).count()) > 0);
  step('UI40 no raw i18n keys', !/settings\.license\.|statusValues\./.test(body));

  // Error state must surface, not render a silent blank page.
  await p.route('**/api/v1/system/license*', (route) => route.fulfill({ status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}' }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  const errBody = await p.locator('body').innerText();
  step('UI40 error surfaces', /boom|失败|failed/i.test(errBody) || (await p.locator('.t-message').count()) > 0);
  await p.unroute('**/api/v1/system/license*');

  // Unknown status must fall back to the raw value, never a raw i18n key.
  await p.route('**/api/v1/system/license*', (route) => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({ code: 0, message: 'success', data: { ...STATUS_BODY, status: 'suspended' } })
  }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  const unknownBody = await p.locator('body').innerText();
  step('UI40 unknown status shows raw value, not a raw key',
    /suspended/i.test(unknownBody) && !/statusValues\.|settings\.license\./.test(unknownBody));
  await p.unroute('**/api/v1/system/license*');

  await p.setViewportSize({ width: 1024, height: 768 });
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  step('UI40 no overflow at 1024px', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  await p.setViewportSize({ width: 1440, height: 900 });

  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const enBody = await p.locator('body').innerText();
  step('UI40 English renders', /License/i.test(enBody) && !/settings\.license\./.test(enBody));

  // Permission: a read-only principal gets no install action.
  const token = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');
  const perms = await p.evaluate(async ({ tok, csrf }) => {
    const r = await fetch('/api/v1/permissions', { headers: { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf } });
    const j = await r.json();
    return (j.data || []).filter((x) => x.action === 'read').map((x) => x.id);
  }, { tok: token, csrf });
  const made = await p.evaluate(async ({ tok, csrf, ids }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
    const role = await (await fetch('/api/v1/roles', { method: 'POST', headers: h, body: JSON.stringify({ name: 'ui40-reader-' + Date.now(), description: 'ui40' }) })).json();
    const roleID = role.data && role.data.id;
    await fetch(`/api/v1/roles/${roleID}/permissions`, { method: 'PUT', headers: h, body: JSON.stringify({ permission_ids: ids }) });
    const name = 'ui40_reader' + Date.now();
    const user = await (await fetch('/api/v1/users', { method: 'POST', headers: h, body: JSON.stringify({ username: name, password: 'AdminPass-0123456789', must_change_password: false }) })).json();
    const userID = user.data && user.data.id;
    await fetch(`/api/v1/users/${userID}/roles`, { method: 'POST', headers: h, body: JSON.stringify({ role_ids: [roleID] }) });
    return { name, roleID, userID };
  }, { tok: token, csrf, ids: perms });
  step('UI40 read-only account created', Boolean(made.userID && made.roleID));
  if (made.userID) {
    await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
    await p.evaluate(() => sessionStorage.clear());
    await p.reload({ waitUntil: 'networkidle' });
    await p.locator('input').nth(0).fill(made.name);
    await p.locator('input').nth(1).fill('AdminPass-0123456789');
    await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
    await p.waitForTimeout(1600);
    await p.goto(BASE + '/settings/license', { waitUntil: 'networkidle' });
    await p.waitForTimeout(1100);
    step('UI40 read-only sees no install action',
      (await p.locator('button', { hasText: /安装许可证|Install Licence/i }).count()) === 0);
    await p.evaluate(async ({ tok, csrf, userID, roleID }) => {
      const h = { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
      await fetch(`/api/v1/users/${userID}`, { method: 'DELETE', headers: h });
      await fetch(`/api/v1/roles/${roleID}`, { method: 'DELETE', headers: h });
    }, { tok: token, csrf, userID: made.userID, roleID: made.roleID });
  }

  await p.screenshot({ path: shot('ui-license.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
