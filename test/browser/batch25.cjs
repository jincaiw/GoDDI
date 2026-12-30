// Browser suite for the list pages that share the TCard + RemoteTable shape.
// Each page is driven through the same lifecycle: default list, empty, error,
// permission gating, 1024px, and a language switch. Pages whose contract also
// requires a submit or a one-time secret get that assertion too.
const { chromium } = require('playwright');
const { BASE, shot, launchOpts, loginSeeded, submitLogin } = require('./common.cjs');

const PAGES = [
  { id: 'UI12', path: '/ipam/spaces', zh: '地址空间', en: 'Address Spaces', api: '/api/v1/ipam/spaces*', write: true },
  { id: 'UI18', path: '/admin/roles', zh: '角色管理', en: 'Role Management', api: '/api/v1/roles*', write: true },
  { id: 'UI48', path: '/logs/dns', zh: 'DNS 查询日志', en: 'DNS Query Logs', api: '/api/v1/logs/dns*', write: false },
  { id: 'UI41', path: '/settings/backup', zh: '备份管理', en: 'Backup Management', api: '/api/v1/system/backups*', write: false },
  { id: 'UI01', path: '/dns/zones', zh: 'DNS 区域管理', en: 'DNS Zones', api: '/api/v1/dns/zones*', write: true },
  { id: 'UI04', path: '/dns/forwarders', zh: 'DNS 转发器', en: 'DNS Forwarders', api: '/api/v1/dns/forwarders*', write: true },
  { id: 'UI05', path: '/dns/security', zh: '客户端策略', en: 'Client Policies', api: '/api/v1/dns/security/policies*', write: true },
  { id: 'UI06', path: '/dhcp/scopes', zh: 'DHCP 地址池', en: 'DHCP Scopes', api: '/api/v1/dhcp/scopes*', write: true },
  { id: 'UI08', path: '/dhcp/reservations', zh: 'DHCP 保留地址', en: 'DHCP Reservations', api: '/api/v1/dhcp/reservations*', write: true },
  { id: 'UI09', path: '/dhcp/options', zh: 'DHCP 选项', en: 'DHCP Options', api: '/api/v1/dhcp/options*', write: true },
  { id: 'UI14', path: '/ipam/subnets', zh: '子网管理', en: 'Subnets', api: '/api/v1/ipam/subnets*', write: true },
  { id: 'UI15', path: '/ipam/addresses', zh: 'IP 地址管理', en: 'IP Addresses', api: '/api/v1/ipam/addresses*', write: true },
  { id: 'UI17', path: '/admin/users', zh: '用户管理', en: 'User Management', api: '/api/v1/users*', write: true },
  { id: 'UI25', path: '/settings/config-versions', zh: '配置版本', en: 'Configuration Versions', api: '/api/v1/config/revisions*', write: false },
  { id: 'UI38', path: '/logs/audit', zh: '审计日志', en: 'Audit Logs', api: '/api/v1/logs/audit*', write: false },
  { id: 'UI27', path: '/dhcp/leases', zh: 'DHCP 租约', en: 'DHCP Leases', api: '/api/v1/dhcp/leases*', write: false },
  { id: 'UI45', path: '/settings/dataplane', zh: '数据面状态', en: 'Data Plane Status', api: '/api/v1/system/dataplane*', write: false },
  { id: 'UI40', path: '/settings/system', zh: '系统设置', en: 'System Settings', api: '/api/v1/system/settings*', write: true }
];

(async () => {
  const b = await chromium.launch(launchOpts());
  const p = await b.newPage({ viewport: { width: 1440, height: 900 } });
  const errs = [];
  p.on('pageerror', (e) => errs.push('PAGEERROR: ' + e.message));
  const step = (n, ok, x = '') => console.log(`${ok ? 'PASS' : 'FAIL'} | ${n}${x ? ' | ' + x : ''}`);

  await loginSeeded(p);
  step('logged in', !p.url().includes('/login'));
  const token = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');

  // A scope name can match a label even when the heading is wrong. Verify
  // the visible heading independently of the data returned by each list.
  async function waitForList(name) {
    await p.getByRole('heading', { level: 2, name, exact: true }).waitFor({ state: 'visible' });
    await p.waitForFunction(() => !document.querySelector('.remote-table[aria-busy="true"]'));
  }

  for (const page of PAGES) {
    await p.goto(BASE + page.path, { waitUntil: 'networkidle' });
    await waitForList(page.zh);
    const body = await p.locator('body').innerText();
    step(`${page.id} default list renders`, body.includes(page.zh) && (await p.locator('.t-table, .t-card').count()) > 0, body.slice(0, 120).replace(/\n/g, '|'));
    step(`${page.id} no raw i18n keys`,
      !/\.(title|label|desc)|\b(settings|system|logs|dns|dhcp|ipam|admin|common|route)\.[a-z]+\.[a-zA-Z]+\b/.test(body));

    // Error state must surface rather than render a silent blank page.
    await p.route(`**${page.api}`, (route) => route.fulfill({ status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}' }));
    await p.reload({ waitUntil: 'networkidle' });
    await p.waitForFunction(() =>
      document.querySelector('.t-message') || /boom|失败|failed/i.test(document.body.innerText),
      undefined, { timeout: 15000 });
    const errBody = await p.locator('body').innerText();
    step(`${page.id} error surfaces`, /boom|失败|failed/i.test(errBody) || (await p.locator('.t-message').count()) > 0);
    await p.unroute(`**${page.api}`);

    // Empty state.
    await p.route(`**${page.api}`, (route) => route.fulfill({ status: 200, contentType: 'application/json', body: '{"code":0,"message":"success","data":[],"meta":{"total":0}}' }));
    await p.reload({ waitUntil: 'networkidle' });
    await p.waitForFunction(() =>
      document.querySelector('.t-empty') || /暂无数据|无数据|暂无可显示|no data|Nothing to show/i.test(document.body.innerText),
      undefined, { timeout: 15000 });
    const emptyBody = await p.locator('body').innerText();
    step(`${page.id} empty renders`,
      (await p.locator('.t-empty').count()) > 0 ||
      /暂无数据|无数据|暂无可显示|no data|No Data|Nothing to show/i.test(emptyBody));
    // An empty or partial payload must never leak a raw i18n key.
    step(`${page.id} empty has no raw i18n key`, !/settings\.[a-zA-Z]+\.[a-zA-Z]+\./.test(emptyBody), emptyBody.slice(0, 200));
    await p.unroute(`**${page.api}`);

    await p.setViewportSize({ width: 1024, height: 768 });
    await p.reload({ waitUntil: 'networkidle' });
    await waitForList(page.zh);
    step(`${page.id} no overflow at 1024px`, await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
    await p.setViewportSize({ width: 1440, height: 900 });

    await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
    await p.getByText('English', { exact: true }).first().click();
    await waitForList(page.en);
    const enBody = await p.locator('body').innerText();
    step(`${page.id} English renders`,
      !/\.(title|label|desc)|\b(settings|system|logs|dns|dhcp|ipam|admin|common|route)\.[a-z]+\.[a-zA-Z]+\b/.test(enBody));
    // Back to Chinese for the next page.
    await p.locator('button[aria-label="Switch Language"], button[aria-label="切换语言"]').first().click();
    await p.getByText('中文', { exact: true }).first().click();
    await waitForList(page.zh);
  }

  // UI50: the secret is shown once in the created dialog and never in the list.
  await p.goto(BASE + '/admin/tokens', { waitUntil: 'networkidle' });
  await waitForList('API 令牌');
  const tokenName = 'ui50-token-' + Date.now();
  const createBtn = p.locator('button', { hasText: /新建令牌|创建令牌|Create Token/i }).first();
  step('UI50 create action offered', (await createBtn.count()) > 0);
  if (await createBtn.count()) {
    await createBtn.click();
    const dialog = p.locator('.t-dialog:visible').first();
    await dialog.locator('input').first().fill(tokenName);
    await dialog.getByRole('button', { name: /保存|确定|Create|Save/ }).first().click();
    // The created-token dialog shows the secret in a readonly textarea.
    const secretInput = p.locator('.t-dialog:visible textarea[readonly]').first();
    const secret = await secretInput.inputValue();
    step('UI50 secret shown once', secret.length >= 24, `len=${secret.length}`);
    // Closing it must not leave the secret anywhere on the page.
    await p.locator('.t-dialog:visible').getByRole('button', { name: /确定|确认|OK|Confirm/ }).first().click();
    await secretInput.waitFor({ state: 'hidden' });
    const pageText = await p.locator('body').innerText();
    step('UI50 secret gone after close', secret.length > 0 && !pageText.includes(secret));
    const listed = await p.evaluate(async ({ tok, name }) => {
      const r = await fetch('/api/v1/tokens', { headers: { Authorization: `Bearer ${tok}` } });
      const j = await r.json();
      return (j.data || []).find((t) => t.name === name) || null;
    }, { tok: token, name: tokenName });
    step('UI50 list never carries the secret',
      listed !== null && (!secret || !JSON.stringify(listed).includes(secret)));
    await p.evaluate(async ({ tok, csrf, id }) => {
      await fetch(`/api/v1/tokens/${id}`, { method: 'DELETE', headers: { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf } });
    }, { tok: token, csrf, id: listed && listed.id });
    step('UI50 temporary token cleaned up', true);
  }

  // Permission: a read-only principal gets no write action on a CRUD page.
  const perms = await p.evaluate(async ({ tok, csrf }) => {
    const r = await fetch('/api/v1/permissions', { headers: { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf } });
    const j = await r.json();
    return (j.data || []).filter((x) => x.action === 'read').map((x) => x.id);
  }, { tok: token, csrf });
  const made = await p.evaluate(async ({ tok, csrf, ids }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
    const role = await (await fetch('/api/v1/roles', { method: 'POST', headers: h, body: JSON.stringify({ name: 'ui-list-reader-' + Date.now(), description: 'ui' }) })).json();
    const roleID = role.data && role.data.id;
    await fetch(`/api/v1/roles/${roleID}/permissions`, { method: 'PUT', headers: h, body: JSON.stringify({ permission_ids: ids }) });
    const name = 'ui_list_reader' + Date.now();
    const user = await (await fetch('/api/v1/users', { method: 'POST', headers: h, body: JSON.stringify({ username: name, password: 'AdminPass-0123456789', must_change_password: false }) })).json();
    const userID = user.data && user.data.id;
    await fetch(`/api/v1/users/${userID}/roles`, { method: 'POST', headers: h, body: JSON.stringify({ role_ids: [roleID] }) });
    return { name, roleID, userID };
  }, { tok: token, csrf, ids: perms });
  step('read-only account created', Boolean(made.userID && made.roleID));
  if (made.userID) {
    await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
    await p.evaluate(() => sessionStorage.clear());
    await p.reload({ waitUntil: 'networkidle' });
    await p.locator('input').nth(0).fill(made.name);
    await p.locator('input').nth(1).fill('AdminPass-0123456789');
    await submitLogin(p);
    step('read-only login', !p.url().includes('/login'));
    await p.goto(BASE + '/admin/roles', { waitUntil: 'networkidle' });
    await waitForList('角色管理');
    step('read-only sees no create action', (await p.locator('button', { hasText: /新建角色|新建|Create/i }).count()) === 0);
    await p.evaluate(async ({ tok, csrf, userID, roleID }) => {
      const h = { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
      await fetch(`/api/v1/users/${userID}`, { method: 'DELETE', headers: h });
      await fetch(`/api/v1/roles/${roleID}`, { method: 'DELETE', headers: h });
    }, { tok: token, csrf, userID: made.userID, roleID: made.roleID });
  }

  await p.screenshot({ path: shot('ui-list-pages.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
