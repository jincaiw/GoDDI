// Browser suite for UI32 (/cluster, 双机运行): the page reports the cluster
// status the node actually serves — role, watermarks, peer, fence — and states
// that the inventory endpoints are not mounted in this release rather than
// rendering empty tables that would claim "the cluster has no nodes".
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

  await p.goto(BASE + '/cluster', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1300);
  const body = await p.locator('body').innerText();
  step('UI32 page renders', /双机运行|Cluster/i.test(body));
  step('UI32 role shown', /角色|Role/i.test(body));
  step('UI32 solo reported', /单机|Solo/i.test(body), body.slice(0, 200).replace(/\n/g, '|'));
  step('UI32 watermark shown', /水位|watermark/i.test(body));
  step('UI32 no peer on a solo node', /单机（无对端）|Solo \(no peer\)/i.test(body));
  step('UI32 fence state shown', /围栏|Fence/i.test(body));
  step('UI32 inventory absence stated', /未挂载节点清单|does not mount the node inventory/i.test(body));
  step('UI32 no raw i18n keys', !/cluster\.status\.|roles\.|fences\.|configs\./.test(body));
  step('UI32 no raw ISO timestamp', !/\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}/.test(body));

  // The values must come from the server: a paired report must move the page.
  await p.route('**/api/v2/cluster/status', (route) => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      role: 'primary', state: 'degraded', epoch: '7',
      local: { leaseSeq: '41', factsSeq: '88', leaseHash: 'a'.repeat(64), factsHash: 'b'.repeat(64) },
      peer: { leaseSeq: '40', factsSeq: '87', leaseHash: 'c'.repeat(64), factsHash: 'd'.repeat(64), address: '10.9.9.9' },
      canBind: false, observedAt: '2026-01-01T00:00:00Z',
      ownerProof: 'proof-7', fenceState: 'active', configState: 'stale'
    })
  }));
  const respP = p.waitForResponse((r) => r.url().includes('/api/v2/cluster/status') && r.status() === 200);
  await p.reload({ waitUntil: 'networkidle' });
  await respP;
  await p.waitForTimeout(700);
  const served = await p.locator('body').innerText();
  step('UI32 reports the served epoch', /7/.test(served), served.slice(0, 200).replace(/\n/g, '|'));
  step('UI32 degraded renders as a known value', /降级|Degraded/i.test(served));
  step('UI32 peer watermark appears', /c{6,}/.test(served.replace(/\s/g, '')));
  step('UI32 blocked bind renders', /已阻止|Blocked/i.test(served));
  await p.unroute('**/api/v2/cluster/status');

  // Error state must surface, not render a blank page.
  await p.route('**/api/v2/cluster/status', (route) => route.fulfill({
    status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}'
  }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(900);
  const errBody = await p.locator('body').innerText();
  step('UI32 error surfaces', /boom|失败|failed/i.test(errBody) || (await p.locator('.t-message').count()) > 0);
  await p.unroute('**/api/v2/cluster/status');

  await p.setViewportSize({ width: 1024, height: 768 });
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(900);
  step('UI32 no overflow at 1024px', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  await p.setViewportSize({ width: 1440, height: 900 });

  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const enBody = await p.locator('body').innerText();
  step('UI32 English renders', /Cluster|Role|Fence/i.test(enBody) && !/cluster\.status\./.test(enBody));

  await p.screenshot({ path: shot('ui-cluster-status.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
