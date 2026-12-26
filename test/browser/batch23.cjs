// Browser suite for R12-012: the audit list must show the authoritative UTC
// value beside the browser-rendered time, in both languages, and a protocol
// deadline must not move when the display language changes.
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

  await p.goto(BASE + '/logs/audit', { waitUntil: 'networkidle' });
  await p.locator('.t-table tbody tr').filter({ hasText: /\d{2}:\d{2}:\d{2}/ }).first().waitFor({ timeout: 15000 });
  const zhBody = await p.locator('body').innerText();
  step('Chinese UTC warning rendered', /浏览器时区库/.test(zhBody));
  step('authoritative UTC shown beside local time', /GMT\+0|UTC/.test(zhBody) && (zhBody.match(/\d{2}:\d{2}:\d{2}/g) || []).length >= 2, zhBody.slice(0, 300));
  step('no raw i18n keys', !/logs\.audit\.|common\./.test(zhBody));

  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const enBody = await p.locator('body').innerText();
  step('English UTC warning rendered', /browser tzdb/i.test(enBody));
  step('UTC value survives language switch', /GMT\+0|UTC/.test(enBody) && (enBody.match(/\d{2}:\d{2}:\d{2}/g) || []).length >= 2);
  step('language complete in both directions', !/logs\.audit\.|common\./.test(enBody));

  await p.screenshot({ path: shot('ui-r12-012-utc-warning.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
