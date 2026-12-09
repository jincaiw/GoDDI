// Browser suite for T003: switching language must re-render the mounted UI
// in place, without a navigation or a stale half-translated shell.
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

  await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
  await p.locator('input').nth(0).fill(USER);
  await p.locator('input').nth(1).fill(PASS);
  await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
  await p.waitForTimeout(1800);
  step('logged in', !p.url().includes('/login'));

  await p.goto(BASE + '/dashboard', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  // A marker on window survives Vue re-render but not a navigation. This is
  // the actual "no remount" assertion; a page reload would clear it.
  await p.evaluate(() => { window.__langSwitchMarker = 'same-document'; });
  const before = await p.locator('body').innerText();
  const button = p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first();
  step('language switcher present', (await button.count()) > 0);
  if ((await button.count()) === 0) {
    await b.close();
    process.exit(1);
  }
  await button.click();
  await p.waitForTimeout(400);
  const option = p.getByText('English', { exact: true }).first();
  if ((await option.count()) === 0) {
    await p.goto(BASE + '/dashboard', { waitUntil: 'networkidle' });
    await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
    await p.waitForTimeout(400);
  }
  const english = p.getByText('English', { exact: true }).first();
  step('English option rendered', (await english.count()) > 0);
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);

  const after = await p.locator('body').innerText();
  const sameDocument = await p.evaluate(() => window.__langSwitchMarker === 'same-document');
  step('no remount / no navigation', sameDocument, `url=${p.url()}`);
  step('language changed in place', before !== after && /[A-Za-z]/.test(after));
  step('no raw i18n keys after switch', !/\b(dashboard|common|route)\.[A-Za-z]/.test(after));
  step('no broken object label', !after.includes('[object Object]') && !after.includes('undefined'));
  step('text not truncated to empty shell', after.trim().length > 40, `chars=${after.trim().length}`);
  step('document language updated', (await p.locator('html').getAttribute('lang')) === 'en-US');

  // Switch back so the seeded fixture state is restored for later suites.
  await p.locator('button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const chinese = p.getByText('中文', { exact: true }).first();
  if (await chinese.count()) await chinese.click();
  await p.waitForTimeout(700);
  step('language restored', (await p.locator('html').getAttribute('lang')) === 'zh-CN');

  await p.screenshot({ path: shot('ui-language-switch.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})();
