// Browser suite for R6-056: at 1024px the HA page must remain readable in both
// languages while showing degraded/fenced/stale facts. State is never conveyed
// by colour alone, the page does not overflow, and no destructive action is
// offered on this read-only page.
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts } = require('./common.cjs');

(async () => {
  const b = await chromium.launch(launchOpts());
  const p = await b.newPage({ viewport: { width: 1024, height: 768 } });
  const errs = [];
  p.on('pageerror', (e) => errs.push('PAGEERROR: ' + e.message));
  p.on('console', (m) => {
    if (m.type() === 'error') errs.push('CONSOLE: ' + m.text().slice(0, 160));
  });
  const step = (n, ok, x = '') => console.log(`${ok ? 'PASS' : 'FAIL'} | ${n}${x ? ' | ' + x : ''}`);

  let haState = 'primary-degraded';
  let replication = { enabled: true, role: 'follower', source: 'n1', expected_version: 7, applied_version: 6, applied_rows: 3, last_error: 'stale', synced_at: '2026-11-01T08:30:00Z', healthy: false };
  await p.route('**/api/v1/dhcp/ha', (route) => route.fulfill({
    contentType: 'application/json',
    body: JSON.stringify({ code: 0, message: 'success', data: {
      ha_enabled: true, node_id: 'node-a', configured_role: 'primary',
      role_in_force: 'primary', state: haState, redundant: false, promising: false,
      sequence: 10, acknowledged_sequence: 9, peer_applied_sequence: 8,
      peer_applied_facts_sequence: 7, peer_last_seen: '2026-11-01T08:30:00Z'
    } })
  }));
  await p.route('**/api/v1/cluster/config-replication', (route) => route.fulfill({
    contentType: 'application/json',
    body: JSON.stringify({ code: 0, message: 'success', data: replication })
  }));

  await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
  await p.locator('input').nth(0).fill(USER);
  await p.locator('input').nth(1).fill(PASS);
  await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
  await p.waitForTimeout(1800);
  step('logged in', !p.url().includes('/login'));

  await p.goto(BASE + '/dhcp/ha', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  await p.evaluate(() => { window.__r6056Marker = 'same-document'; });
  const degraded = await p.locator('body').innerText();
  step('degraded state is text, not colour only', /degraded|降级/i.test(degraded), degraded.slice(0, 200));
  step('stale replication warning visible', /stale|滞后|陈旧/i.test(degraded));
  step('no horizontal overflow at 1024px', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  step('no destructive action offered', (await p.locator('button', { hasText: /takeover|execute|delete|接管|执行|删除/i }).count()) === 0);

  const button = p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first();
  await button.click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const englishBody = await p.locator('body').innerText();
  step('language switch keeps the page mounted', await p.evaluate(() => window.__r6056Marker === 'same-document'));
  step('English state text visible', /degraded/i.test(englishBody));
  step('no raw i18n keys', !/haStatus\.|route\.|common\./.test(englishBody));
  step('no overflow after language switch', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));

  haState = 'fenced';
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  const fenced = await p.locator('body').innerText();
  step('fenced state is text, not colour only', /fenced|隔离/i.test(fenced), fenced.slice(0, 200));
  step('fenced state keeps no destructive action', (await p.locator('button', { hasText: /takeover|execute|delete|接管|执行|删除/i }).count()) === 0);

  await p.screenshot({ path: shot('ui-r6-056-ha-1024.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
