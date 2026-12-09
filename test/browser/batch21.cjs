// Browser suite for T137: switching language on a mounted table/form updates
// columns, enum labels and validation messages together, without translating
// user data or remounting the page.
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

  const dialog = () => p.getByRole('dialog', { name: /新建区域|Create Zone/ });
  const openAndValidate = async () => {
    const create = p.locator('button', { hasText: /新建区域|Create Zone/ }).first();
    await create.click();
    await p.waitForTimeout(500);
    const labels = await dialog().innerText();
    await dialog().getByRole('button', { name: /保存|Save/ }).first().click();
    await p.waitForTimeout(500);
    const validation = await dialog().innerText();
    await p.keyboard.press('Escape');
    await p.waitForTimeout(300);
    return { labels, validation };
  };

  await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
  await p.locator('input').nth(0).fill(USER);
  await p.locator('input').nth(1).fill(PASS);
  await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
  await p.waitForTimeout(1800);
  step('logged in', !p.url().includes('/login'));

  await p.goto(BASE + '/dns/zones', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  await p.evaluate(() => { window.__t137Marker = 'same-document'; });
  const expandMenu = p.getByRole('button', { name: '展开菜单', exact: true });
  if (await expandMenu.isVisible()) await expandMenu.click();
  await p.waitForTimeout(300);
  const beforeBody = await p.locator('body').innerText();
  const beforeHeaders = await p.locator('.t-table th').allInnerTexts();
  const beforeTitle = await p.title();
  const beforeMenu = await p.locator('.td-aside').innerText();
  const before = await openAndValidate();
  const beforeOptions = await (async () => {
    const create = p.locator('button', { hasText: /新建区域|Create Zone/ }).first();
    await create.click();
    await p.waitForTimeout(400);
    await dialog().locator('.t-select').first().click();
    await p.waitForTimeout(300);
    const options = await p.locator('.t-select__list .t-option, .t-select-option').allInnerTexts();
    await p.keyboard.press('Escape');
    await p.waitForTimeout(200);
    await p.keyboard.press('Escape');
    return options;
  })();

  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);

  const afterHeaders = await p.locator('.t-table th').allInnerTexts();
  const afterTitle = await p.title();
  const afterMenu = await p.locator('.td-aside').innerText();
  const after = await openAndValidate();
  const afterOptions = await (async () => {
    const create = p.locator('button', { hasText: /新建区域|Create Zone/ }).first();
    await create.click();
    await p.waitForTimeout(400);
    await dialog().locator('.t-select').first().click();
    await p.waitForTimeout(300);
    const options = await p.locator('.t-select__list .t-option, .t-select-option').allInnerTexts();
    await p.keyboard.press('Escape');
    await p.waitForTimeout(200);
    await p.keyboard.press('Escape');
    return options;
  })();
  const sameDocument = await p.evaluate(() => window.__t137Marker === 'same-document');
  step('no remount', sameDocument);
  step('columns retranslated', beforeHeaders.join('|') !== afterHeaders.join('|') && afterHeaders.some((x) => /Zone Name|Zone Type/.test(x)), afterHeaders.join('|'));
  step('form labels retranslated', before.labels !== after.labels && /Zone Name|Zone Type/.test(after.labels));
  step('validation retranslated', before.validation !== after.validation && /required/i.test(after.validation), after.validation.slice(0, 240));
  step('user data not translated', beforeBody.includes('demo.test') && (await p.locator('body').innerText()).includes('demo.test'));
  step('no raw i18n keys', !/dns\.zones\.|common\./.test((await p.locator('body').innerText()) + after.labels));
  step('document language updated', (await p.locator('html').getAttribute('lang')) === 'en-US');
  step('title retranslated', beforeTitle !== afterTitle && /DNS|Zones/i.test(afterTitle), `${beforeTitle} -> ${afterTitle}`);
  step('sidebar menu retranslated', beforeMenu !== afterMenu && /DNS|Zones/i.test(afterMenu));
  step('enum options retranslated', beforeOptions.join('|') !== afterOptions.join('|') && afterOptions.some((x) => /Primary|Stub|Forward/.test(x)), afterOptions.join('|'));
  step('no horizontal overflow', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));

  await p.screenshot({ path: shot('ui-t137-language-form.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
