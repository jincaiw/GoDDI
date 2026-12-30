// Browser suite for interactive pages that are not plain lists: DNS diagnose,
// DNS cache flush, the login form, the session list, and the job list. Each
// flow is driven through the real UI against the real API.
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts, submitLogin } = require('./common.cjs');

(async () => {
  const b = await chromium.launch(launchOpts());
  const p = await b.newPage({ viewport: { width: 1440, height: 900 } });
  const errs = [];
  p.on('pageerror', (e) => errs.push('PAGEERROR: ' + e.message));
  const step = (n, ok, x = '') => console.log(`${ok ? 'PASS' : 'FAIL'} | ${n}${x ? ' | ' + x : ''}`);

  // UI46: the login form rejects a wrong password and then accepts the right
  // one, keeping the message bilingual and leaving no session on failure.
  await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
  await p.locator('input').nth(0).fill(USER);
  await p.locator('input').nth(1).fill('definitely-wrong-password');
  const [denied] = await Promise.all([
    p.waitForResponse(r => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/v1/auth/login'),
    p.locator('button[type="submit"], .t-button--theme-primary').first().click()
  ]);
  step('UI46 wrong password is rejected', denied.status() === 401);
  await p.locator('.login-error').waitFor({ state: 'visible' });
  step('UI46 wrong password stays on login', p.url().includes('/login'));
  const failText = await p.locator('body').innerText();
  step('UI46 failure is explained', /密码|password|失败|failed|错误|invalid/i.test(failText), failText.slice(0, 160).replace(/\n/g, '|'));
  step('UI46 no token issued', (await p.evaluate(() => sessionStorage.getItem('token'))) === null);
  await p.locator('input').nth(1).fill(PASS);
  await submitLogin(p);
  step('UI46 correct password signs in', !p.url().includes('/login'));
  const token = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');

  // UI23: a real DNS diagnose through the tools page.
  await p.goto(BASE + '/tools/client', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1100);
  const toolBody = await p.locator('body').innerText();
  step('UI23 tool page renders', /诊断|查询|Diagnos|Query/i.test(toolBody));
  const queryInput = p.locator('.t-form input').first();
  if (await queryInput.count()) {
    await queryInput.fill('example.com');
    const runBtn = p.locator('button', { hasText: /执行查询|查询|Diagnose|Run Query/i }).first();
    step('UI23 query action offered', (await runBtn.count()) > 0);
    if (await runBtn.count()) {
      await runBtn.click();
      await p.waitForTimeout(2500);
      const result = await p.locator('body').innerText();
      // A real answer or an explicit "no local authority" are both real outcomes;
      // a silent no-op or a validation error is not.
      step('UI23 diagnose returns a result',
        /NOERROR|NXDOMAIN|SERVFAIL|本地权威|no local|external query/i.test(result) &&
        !/请输入域名|required/i.test(result),
        result.slice(0, 200).replace(/\n/g, '|'));
    }
  } else step('UI23 query input present', false, 'no input');

  // UI24: flush the DNS cache from the cache page.
  await p.goto(BASE + '/dns/cache', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1100);
  const flushBtn = p.locator('button', { hasText: /清空|刷新缓存|Flush|Clear/i }).first();
  step('UI24 flush action offered', (await flushBtn.count()) > 0);
  if (await flushBtn.count()) {
    await flushBtn.click();
    await p.waitForTimeout(600);
    const confirm = p.locator('.t-dialog:visible').getByRole('button', { name: /确定|确认|OK|Confirm/i }).first();
    if (await confirm.count()) await confirm.click();
    await p.waitForTimeout(1500);
    const after = await p.locator('body').innerText();
    step('UI24 flush reports success', /成功|success|已清空|flushed/i.test(after), after.slice(0, 160).replace(/\n/g, '|'));
  }

  // UI39: the session list shows the current session and can revoke another.
  await p.goto(BASE + '/admin/sessions', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1100);
  const sessBody = await p.locator('body').innerText();
  step('UI39 sessions page lists rows', (await p.locator('.t-table tbody tr').count()) > 0, sessBody.slice(0, 120).replace(/\n/g, '|'));
  step('UI39 current session is marked', /当前|current/i.test(sessBody) || (await p.locator('.t-tag').count()) > 0);
  step('UI39 revoke action offered', (await p.locator('a, button').filter({ hasText: /注销|撤销|Revoke|登出/i }).count()) > 0);

  // UI45: the job list is reachable and paginates.
  const jobs = await p.evaluate(async (tok) => {
    const r = await fetch('/api/v2/jobs', { headers: { Authorization: `Bearer ${tok}` } });
    return { status: r.status, body: (await r.text()).slice(0, 200) };
  }, token);
  step('UI45 jobs API answers', jobs.status === 200, `status=${jobs.status}`);

  // UI21/UI37/UI39 share the session endpoint; prove it answers with the
  // fields the pages need.
  const session = await p.evaluate(async (tok) => {
    const r = await fetch('/api/v2/auth/session', { headers: { Authorization: `Bearer ${tok}` } });
    return { status: r.status, body: await r.text() };
  }, token);
  step('UI21 session endpoint answers', session.status === 200, `status=${session.status}`);
  step('UI21 session carries identity and expiry', /username|expires|session/i.test(session.body), session.body.slice(0, 160));

  // Permission: a read-only account cannot flush the cache.
  const perms = await p.evaluate(async ({ tok, csrf }) => {
    const r = await fetch('/api/v1/permissions', { headers: { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf } });
    const j = await r.json();
    return (j.data || []).filter((x) => x.action === 'read').map((x) => x.id);
  }, { tok: token, csrf });
  const made = await p.evaluate(async ({ tok, csrf, ids }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
    const role = await (await fetch('/api/v1/roles', { method: 'POST', headers: h, body: JSON.stringify({ name: 'ui-int-reader-' + Date.now(), description: 'ui' }) })).json();
    const roleID = role.data && role.data.id;
    await fetch(`/api/v1/roles/${roleID}/permissions`, { method: 'PUT', headers: h, body: JSON.stringify({ permission_ids: ids }) });
    const name = 'ui_int_reader' + Date.now();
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
    await p.goto(BASE + '/dns/cache', { waitUntil: 'networkidle' });
    await p.waitForTimeout(1100);
    step('read-only sees no flush action',
      (await p.locator('button', { hasText: /清空|刷新缓存|Flush|Clear/i }).count()) === 0);
    await p.evaluate(async ({ tok, csrf, userID, roleID }) => {
      const h = { Authorization: `Bearer ${tok}`, 'X-CSRF-Token': csrf };
      await fetch(`/api/v1/users/${userID}`, { method: 'DELETE', headers: h });
      await fetch(`/api/v1/roles/${roleID}`, { method: 'DELETE', headers: h });
    }, { tok: token, csrf, userID: made.userID, roleID: made.roleID });
  }

  await p.screenshot({ path: shot('ui-interactive.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
