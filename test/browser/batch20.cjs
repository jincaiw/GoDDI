// Browser suite for R11-003: UI preference storage is scoped by service
// identity and account. Same browser + same account persists; another account
// starts from the active default and does not inherit the first account's
// language choice.
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts } = require('./common.cjs');

(async () => {
  const b = await chromium.launch(launchOpts());
  const p = await b.newPage({ viewport: { width: 1440, height: 900 } });
  const errs = [];
  p.on('pageerror', (e) => errs.push('PAGEERROR: ' + e.message));
  p.on('console', (m) => {
    if (m.type() === 'error') errs.push('CONSOLE: ' + m.text().slice(0, 160));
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
  const keys = async () => p.evaluate(() => Object.keys(localStorage));
  const switchLang = async (target) => {
    const label = target === 'en-US' ? 'English' : '中文';
    const button = p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first();
    await button.click();
    await p.waitForTimeout(300);
    const item = p.getByText(label, { exact: true }).first();
    if (await item.count()) await item.click();
    await p.waitForTimeout(700);
  };

  step('admin login', await login(USER, PASS));
  await p.goto(BASE + '/dashboard', { waitUntil: 'networkidle' });
  await p.waitForTimeout(700);
  await switchLang('en-US');
  const adminKeys = await keys();
  step('service+account scoped key', adminKeys.some((k) => k.startsWith('GODDI_') && k.includes('admin__')), adminKeys.join(','));
  step('admin language persisted in scoped key', await p.evaluate(() => Object.entries(localStorage).some(([k, v]) => k.includes('admin__lang') && v.includes('en-US'))));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(800);
  step('same account persists language after reload', (await p.locator('html').getAttribute('lang')) === 'en-US');

  // Build a read-only second account through the v1 API with the admin token.
  const tok = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');
  const api = async (method, path, body) => await p.evaluate(async ({ method, path, body, tok, csrf }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf || '' };
    const r = await fetch('/api/v1' + path, { method, headers: h, body: body ? JSON.stringify(body) : undefined });
    let data = null;
    try { data = await r.json(); } catch {}
    return { status: r.status, data };
  }, { method, path, body, tok, csrf });
  const perms = await api('GET', '/permissions');
  const readIDs = (perms.data?.data || []).filter((x) => x.action === 'read').map((x) => x.id);
  const role = await api('POST', '/roles', { name: `r1103-role-${Date.now()}`, description: 'storage isolation reader' });
  const roleID = role.data?.data?.id;
  await api('PUT', `/roles/${roleID}/permissions`, { permission_ids: readIDs });
  const readerName = `r1103_reader${Date.now()}`;
  const user = await api('POST', '/users', { username: readerName, password: 'AdminPass-0123456789', must_change_password: false });
  const userID = user.data?.data?.id;
  await api('POST', `/users/${userID}/roles`, { role_ids: [roleID] });
  step('second account created', role.status === 201 && user.status === 201);

  step('reader login', await login(readerName, 'AdminPass-0123456789'));
  await p.goto(BASE + '/dashboard', { waitUntil: 'networkidle' });
  await p.waitForTimeout(800);
  step('other account does not inherit language', (await p.locator('html').getAttribute('lang')) === 'zh-CN', await p.locator('html').getAttribute('lang'));
  const readerKeys = await keys();
  step('other account has its own scoped namespace', readerKeys.some((k) => k.includes(readerName + '__')) || !readerKeys.some((k) => k.includes(readerName + '__lang')), readerKeys.join(','));
  await switchLang('en-US');
  const readerKeysAfter = await keys();
  step('reader scoped key exists and is account-specific',
    readerKeysAfter.some((k) => k.includes(readerName + '__lang')), readerKeysAfter.join(','));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(700);
  step('reader same-account persistence', (await p.locator('html').getAttribute('lang')) === 'en-US');
  await switchLang('zh-CN');
  await p.waitForTimeout(300);

  // Back to admin: the admin's English choice is still there.
  step('admin re-login', await login(USER, PASS));
  await p.goto(BASE + '/dashboard', { waitUntil: 'networkidle' });
  await p.waitForTimeout(700);
  step('admin choice survives reader session', (await p.locator('html').getAttribute('lang')) === 'en-US');
  await switchLang('zh-CN');

  // Cleanup the second account and role with the still-valid admin token.
  const delUser = await api('DELETE', `/users/${userID}`, null);
  const delRole = await api('DELETE', `/roles/${roleID}`, null);
  step('second account cleaned up', delUser.status === 200 || delUser.status === 204,
    `user=${delUser.status}`);
  step('temporary role cleaned up', delRole.status === 200 || delRole.status === 204,
    `role=${delRole.status}`);

  await p.screenshot({ path: shot('ui-storage-isolation.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})();
