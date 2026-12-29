// Real API and UI checks for the read-only DDI tools and reviewed CSV writes.
// Run last on the disposable seeded CI database, just like the other batches.
const assert = require('node:assert/strict');
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts } = require('./common.cjs');

(async () => {
  const browser = await chromium.launch(launchOpts());
  const p = await browser.newPage({ viewport: { width: 1440, height: 960 } });
  const errors = [];
  p.on('pageerror', e => errors.push(e.message));
  p.setDefaultTimeout(12000);
  const pass = name => console.log('PASS | DDI | ' + name);
  const goto = path => p.goto(BASE + path, { waitUntil: 'networkidle' });
  async function capture(name, target = p.locator('body')) {
    await p.evaluate(() => document.fonts.ready);
    await p.waitForTimeout(350);
    const text = await target.innerText();
    assert.doesNotMatch(text, /\bddi\.[\w.]+|\bperm\.(?:action|resource)\.|\d{4}-\d\d-\d\dT\d\d:\d\d:/);
    assert(await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), 'page overflow ' + name);
    await p.screenshot({ path: shot('ddi-' + name + '.png'), animations: 'disabled' });
    pass(name);
  }
  const api = (url, body) => p.evaluate(async ({ url, body }) => {
    const res = await fetch('/api/v1' + url, {
      method: body ? 'POST' : 'GET',
      headers: {
        Accept: 'application/json', 'Content-Type': 'application/json',
        Authorization: 'Bearer ' + sessionStorage.getItem('token'),
        'X-CSRF-Token': sessionStorage.getItem('csrf_token') || ''
      },
      body: body ? JSON.stringify(body) : undefined
    });
    if (!res.ok) throw new Error(url + ' returned ' + res.status);
    return (await res.json()).data;
  }, { url, body });
  try {
    await goto('/login');
    await p.locator('input').nth(0).fill(USER);
    await p.locator('input').nth(1).fill(PASS);
    await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
    await p.waitForURL(url => !url.pathname.includes('login'));
    assert.equal((await api('/auth/oidc')).enabled, false);
    const slug = 'ui33-' + Date.now();
    const space = await api('/ipam/spaces', { name: slug });
    const subnet = await api('/ipam/subnets', { space_id: space.id, name: 'IPv6 Lab', cidr: '2001:db8:33::/64' });
    const v4 = await api('/ipam/subnets', { space_id: space.id, name: 'Printer LAN', cidr: '198.51.100.0/24' });
    await api('/ipam/addresses/allocate', { subnet_id: subnet.id, ip_address: '2001:db8:33::3', hostname: 'dual-stack-client' });
    const hits = await api('/ipam/addresses?space_id=' + space.id + '&search=2001%3A0db8%3A0033%3A0%3A0%3A0%3A0%3A3');
    assert.equal(hits.length, 1);
    assert.equal(hits[0].ip_address, '2001:db8:33::3');
    assert.equal(hits[0].space_id, space.id);
    pass('exact IPv6 search and address space');

    await goto('/ipam/subnets');
    await p.getByTestId('ipv6-open').click();
    const explorer = p.getByTestId('ipv6-explorer');
    await explorer.getByText('2001:db8:33::/64', { exact: true }).first().waitFor();
    await explorer.getByText('255', { exact: true }).waitFor();
    assert.equal(await explorer.locator('.samples code').count(), 8);
    assert.equal(await explorer.locator('.samples code').first().innerText(), '2001:db8:33:0:100::/72');
    await capture('ipv6-tree', explorer);
    await p.setViewportSize({ width: 1024, height: 800 });
    await capture('ipv6-1024', explorer);
    await p.setViewportSize({ width: 390, height: 844 });
    const openDrawer = p.locator('.t-drawer:visible').filter({ has: explorer });
    const close = openDrawer.getByRole('button', { name: /^(关闭|Close)$/i });
    const bounds = await close.boundingBox();
    assert(bounds && bounds.x >= 0 && bounds.x + bounds.width <= 391, 'drawer close must stay in view');
    const fits = await explorer.evaluate(node => node.scrollWidth <= node.clientWidth + 1);
    await capture('ipv6-390', explorer);
    assert(fits, 'IPv6 controls overflow at phone width');
    await close.click();
    await explorer.waitFor({ state: 'hidden' });
    await p.setViewportSize({ width: 1440, height: 960 });

    // Re-check an unchanged plan, then invalidate it without creating anything.
    await p.getByRole('button', { name: /分支网段预览|Branch subnet preview/ }).click();
    const branch = p.locator('.t-drawer:visible').filter({ has: p.locator('.branch-grid') });
    await branch.locator('.t-select').first().click();
    await p.locator('.t-select__list .t-option:visible, .t-select-option:visible').filter({ hasText: slug }).first().click();
    await branch.locator('.t-form__item').nth(3).locator('input').fill('Branch 33');
    await branch.getByPlaceholder('192.0.2.0/24', { exact: true }).fill('192.0.2.0/24');
    await branch.getByPlaceholder('192.0.2.1', { exact: true }).fill('192.0.2.1');
    const exclude = branch.getByPlaceholder('192.0.2.2-192.0.2.10, 192.0.2.254');
    await exclude.fill('192.0.2.2-192.0.2.10, 192.0.2.254');
    await branch.getByRole('button', { name: /生成预览|^Preview$/ }).click();
    const result = branch.locator('section[aria-live]');
    await result.getByText('192.0.2.11 – 192.0.2.253', { exact: true }).waitFor();
    const digest = await result.locator('code').innerText();
    await branch.getByRole('button', { name: /重新核对|Check again/ }).click();
    await result.getByText(/已核对，预览仍有效|Preview still valid/).waitFor();
    assert.equal(await result.locator('code').innerText(), digest);
    await result.scrollIntoViewIfNeeded();
    await capture('branch-plan', branch);
    await exclude.fill('192.0.2.11');
    await result.waitFor({ state: 'hidden' });
    assert(!(await api('/ipam/subnets?space_id=' + space.id)).some(s => s.cidr === '192.0.2.0/24'));
    pass('branch plan is read-only and invalidates on edit');

    await goto('/dhcp/leases');
    await p.getByTestId('ipv6-open').click();
    await explorer.locator('.support').waitFor();
    assert.match(await explorer.locator('.source').innerText(), /未启用|无法读取|disabled|no local/i);
    assert.equal(await explorer.locator('.metrics').count(), 0);
    await capture('dhcpv6-status', explorer);
    await close.focus();
    await p.keyboard.press('Enter');
    await explorer.waitFor({ state: 'hidden' });
    pass('keyboard and pointer closure');

    await goto('/admin/users');
    await p.getByText(/^(查看权限|View access)$/).first().click();
    const preview = p.getByTestId('access-preview');
    await preview.locator('table').first().waitFor();
    const matrix = await preview.innerText();
    for (const module of ['DNS', 'DHCP', 'IPAM']) assert(matrix.includes(module));
    await capture('permissions', preview);

    await goto('/ipam/spaces');
    await p.getByRole('button', { name: /资产核对|Asset reconciliation/ }).click();
    const inventory = p.locator('.t-drawer:visible').filter({ hasText: /资产核对|Asset reconciliation/ }).first();
    await inventory.locator('.t-select').nth(1).click();
    await p.locator('.t-select__list .t-option:visible, .t-select-option:visible').filter({ hasText: slug }).first().click();
    const addressSearch = inventory.getByPlaceholder(/精确 IP 地址|Exact IP address/);
    await addressSearch.fill('2001:db8:33::3');
    await addressSearch.press('Enter');
    const planned = inventory.locator('article').filter({ hasText: '2001:db8:33::3' });
    await planned.getByText(/暂无近期占用证据|No recent occupancy evidence/).waitFor();
    assert((await planned.innerText()).includes('dual-stack-client'));
    await planned.getByRole('button', { name: /复核|^Review$/ }).click();
    const decision = p.locator('.t-dialog:visible').filter({ hasText: '2001:db8:33::3' });
    await decision.locator('.t-form__item').nth(1).locator('input').fill('Campus IT');
    await decision.locator('.t-form__item').nth(2).locator('input').fill('Confirm with the site contact');
    await decision.locator('.t-dialog__footer .t-button--theme-primary').click();
    await planned.getByText(/Campus IT/).waitFor();
    await planned.getByText(/暂无近期占用证据|No recent occupancy evidence/).waitFor();
    const afterReview = await api('/ipam/addresses?space_id=' + space.id + '&search=2001%3Adb8%3A33%3A%3A3');
    assert.equal(afterReview[0].id, hits[0].id);
    assert.equal(afterReview[0].owner, hits[0].owner);
    assert.equal(afterReview[0].status, hits[0].status);
    await capture('inventory', inventory);
    await goto('/dhcp/scopes');
    await p.getByRole('button', { name: /地址池告警|Pool alerts/ }).click();
    const incidents = p.locator('.t-drawer:visible').filter({ hasText: /地址池告警|Pool alerts/ }).first();
    await incidents.waitFor();
    await capture('pool-alerts', incidents);

    await goto('/ipam/addresses');
    await p.getByRole('button', { name: /迁移向导|Migration wizard/ }).click();
    const wizard = p.locator('.t-drawer:visible').filter({ hasText: /迁移向导|Migration wizard/ }).first();
    await wizard.locator('input[type=file]:enabled').waitFor({ state: 'attached' });
    const csv = 'space_id,subnet_id,ip_address,hostname,owner\n' + space.id + ',' + v4.id + ',198.51.100.32,printer-33,Studio\n';
    await wizard.locator('input[type=file]').setInputFiles({ name: 'studio.csv', mimeType: 'text/csv', buffer: Buffer.from(csv) });
    await wizard.getByRole('button', { name: /校验并预览|Review batch/ }).click();
    const confirm = wizard.getByRole('button', { name: /确认新增|Create reviewed rows/ });
    await confirm.waitFor();
    const list = () => api('/ipam/addresses?space_id=' + space.id + '&search=198.51.100.32');
    const before = await list();
    assert.equal(before.length, 1);
    assert.equal(before[0].status, 'available', 'preview changed a prefilled address');
    assert(!before[0].hostname, 'preview persisted a hostname');
    await capture('csv-review', wizard);
    await confirm.click();
    await wizard.getByText(/已写入控制库|Committed to control database/).first().waitFor();
    const rows = await list();
    assert.equal(rows.length, 1);
    assert.equal(rows[0].id, before[0].id);
    assert.equal(rows[0].status, 'used');
    assert.equal(rows[0].hostname, 'printer-33');
    assert.equal(rows[0].space_id, space.id);
    await capture('csv-receipt', wizard);
    const backup = await api('/system/backups', { description: slug + '-snapshot', type: 'full' });
    await goto('/settings/backup');
    const checks = p.locator('.checks article');
    await checks.first().waitFor();
    assert.equal(await checks.count(), 6);
    await capture('host-readiness', p.locator('.checks').first());
    const snapshot = p.locator('tr').filter({ hasText: slug + '-snapshot' });
    await snapshot.getByText(/范围与演练|^Inspect$/).first().click();
    const evidence = p.locator('.t-drawer:visible').filter({ has: p.locator('.details') });
    const coverage = () => api('/system/backups/' + backup.id + '/coverage');
    const fresh = await coverage();
    assert.equal(fresh.checksum, 'verified');
    assert(!fresh.last);
    await evidence.getByRole('button', { name: /运行隔离演练|Run isolated rehearsal/ }).click();
    const receipt = evidence.locator('.details [role=status]');
    await receipt.waitFor();
    const checked = await coverage();
    assert.equal(checked.digest, fresh.digest);
    assert.equal(checked.last?.status, 'passed');
    assert((await receipt.innerText()).includes(checked.last.id));
    assert((await receipt.innerText()).includes(checked.last.duration_ms + ' ms'));
    await capture('restore-rehearsal', evidence);
    assert.deepEqual(errors, []);
  } catch (e) {
    await p.screenshot({ path: shot('ddi-triage.png'), animations: 'disabled' }).catch(() => {});
    throw e;
  } finally {
    await browser.close();
  }
})().catch(error => { console.error('FAIL | DDI | ' + error.message); process.exitCode = 1; });
