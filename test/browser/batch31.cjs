// Browser suite for UI49 (/dns/resolver, recursive resolver settings): the page
// reports the settings the server actually serves — recursion, DNSSEC
// validation in effect, the live cache size, serve-stale — and states that no
// resolver ACL is persisted rather than showing an invented network list.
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

  await p.goto(BASE + '/dns/resolver', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1300);
  const body = await p.locator('body').innerText();
  step('UI49 page renders', /递归配置|Resolver/i.test(body));
  step('UI49 recursion shown', /递归解析|Recursion/i.test(body));
  step('UI49 DNSSEC validation shown', /DNSSEC/i.test(body));
  step('UI49 cache entries shown', /缓存条数|Cache entries/i.test(body));
  step('UI49 serve-stale shown', /serve-stale/i.test(body));
  step('UI49 runtime ACL or explicit absence', /未持久化解析器 ACL|does not persist a resolver ACL|\d+\.\d+\.\d+\.\d+\/\d+|[a-f\d:]+::\/\d+/i.test(body));
  step('UI49 separates local DNS and validation state', /本机 DNS 服务|Local DNS service/i.test(body));
  step('UI49 no raw i18n keys', !/dns\.resolver\.|route\.dns_resolver/.test(body));
  step('UI49 no raw ISO timestamp', !/\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}/.test(body));

  // The values must come from the server: change what it reports and see the
  // page follow, rather than trusting a hard-coded screen.
  await p.route('**/api/v2/dns/resolver', (route) => route.fulfill({
    status: 200, headers: { 'X-GoDDI-Resolver-State': 'running','X-GoDDI-Anchor-Count':'0' }, contentType: 'application/json',
    body: JSON.stringify({
      enabled: false, allowedCidrs: [], dnssecValidation: false,
      cacheEntries: 4242, serveStale: false, revision: '7'
    })
  }));
  const respP = p.waitForResponse((r) => r.url().includes('/api/v2/dns/resolver') && r.status() === 200);
  await p.reload({ waitUntil: 'networkidle' });
  await respP;
  await p.waitForTimeout(700);
  const served = await p.locator('body').innerText();
  step('UI49 ACL absence stated for an empty list', /未持久化解析器 ACL|does not persist a resolver ACL/i.test(served));
  step('UI49 reports the served cache size', /4242/.test(served), served.slice(0, 160).replace(/\n/g, '|'));
  step('UI49 reports the served revision', /(^|\D)7(\D|$)/.test(served));
  await p.unroute('**/api/v2/dns/resolver');

  // Error state must surface, not render a blank page.
  await p.route('**/api/v2/dns/resolver', (route) => route.fulfill({
    status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}'
  }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(900);
  const errBody = await p.locator('body').innerText();
  step('UI49 error surfaces', /boom|失败|failed/i.test(errBody) || (await p.locator('.t-message').count()) > 0);
  await p.unroute('**/api/v2/dns/resolver');

  await p.setViewportSize({ width: 1024, height: 768 });
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(900);
  step('UI49 no overflow at 1024px', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  await p.setViewportSize({ width: 1440, height: 900 });

  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const enBody = await p.locator('body').innerText();
  step('UI49 English renders', /Resolver|Recursion/i.test(enBody) && !/dns\.resolver\./.test(enBody));

  await p.screenshot({ path: shot('ui-dns-resolver.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
