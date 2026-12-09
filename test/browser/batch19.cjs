// Browser suite for T138: a displayed audit timestamp must carry an explicit
// zone offset while the API/DB fact remains a UTC RFC3339 instant.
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

  // API fact: audit created_at remains a UTC instant ending in Z.
  const apiTime = await p.evaluate(async () => {
    const token = sessionStorage.getItem('token');
    const csrf = sessionStorage.getItem('csrf_token');
    const r = await fetch('/api/v1/logs/audit?page=1&page_size=10', {
      headers: { Authorization: `Bearer ${token}`, 'X-CSRF-Token': csrf || '' }
    });
    if (!r.ok) return { error: r.status };
    const j = await r.json();
    const rows = (j.data && j.data.data) || j.data || [];
    return { created: rows[0] ? rows[0].created_at : null };
  });
  step('audit API answers', !apiTime.error, apiTime.error ? `status=${apiTime.error}` : '');
  step('API timestamp is UTC Z', typeof apiTime.created === 'string' && /Z$/.test(apiTime.created), `created=${apiTime.created}`);

  await p.goto(BASE + '/logs/audit', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  const cells = await p.locator('td').allInnerTexts();
  const timestampCell = cells.find((x) => /\d{2}:\d{2}:\d{2}/.test(x)) || '';
  step('audit page renders a timestamp', timestampCell.length > 0, `cell=${timestampCell}`);
  // Explicit offset: GMT+8 / UTC+08:00 / UTC are all unambiguous; a bare
  // local time is not accepted as proof.
  const explicitZone = /\b(GMT|UTC)([+-]\d{1,2}(:?\d{2})?)?\b/.test(timestampCell);
  step('displayed timestamp has explicit offset', explicitZone, `cell=${timestampCell}`);
  step('display still contains the date and time', /\d{4}[-/]\d{2}[-/]\d{2}/.test(timestampCell) || /\d{1,2}\/\d{1,2}\/\d{4}/.test(timestampCell), timestampCell);
  await p.screenshot({ path: shot('ui-timestamp-offset.png'), fullPage: true });

  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})();
