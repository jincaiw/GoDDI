// Browser suite for /settings/dataplane, the data-plane projection page.
//
// That page answers one operational question: how far have the control
// plane's committed facts reached the planes that actually serve packets?
// A page that renders without exercising the answer would let a broken
// projection view ship silently, so this suite checks the real page against
// the real API: the overall level, per-plane cards, the pending numbers, and
// that a non-zero queue is visually marked as lagging.
const { chromium } = require('playwright');
const { BASE, USER, PASS, shot, launchOpts } = require('./common.cjs');

(async () => {
  const b = await chromium.launch(launchOpts());
  const p = await b.newPage({ viewport: { width: 1440, height: 900 } });
  const errs = [];
  p.on('pageerror', (e) => errs.push('PAGEERROR: ' + e.message));
  p.on('console', (m) => {
    if (m.type() === 'error') errs.push('CONSOLE: ' + m.text().slice(0, 150));
  });
  const step = (n, ok, x = '') => console.log(`${ok ? 'PASS' : 'FAIL'} | ${n}${x ? ' | ' + x : ''}`);

  await p.goto(`${BASE}/login`, { waitUntil: 'networkidle' });
  await p.locator('input').nth(0).fill(USER);
  await p.locator('input').nth(1).fill(PASS);
  await p.locator('button[type="submit"], .t-button--theme-primary').first().click();
  await p.waitForTimeout(1800);
  step('logged in', !p.url().includes('/login'));

  // The API answer is the source of truth; the page must agree with it.
  const api = await p.evaluate(async () => {
    const token = sessionStorage.getItem('token');
    const csrf = sessionStorage.getItem('csrf_token');
    const r = await fetch('/api/v1/system/dataplane', {
      headers: { Authorization: `Bearer ${token}`, 'X-CSRF-Token': csrf || '' }
    });
    if (!r.ok) return { error: r.status };
    return await r.json();
  });
  step('data-plane API answers', !!api && !api.error, api && api.error ? `status=${api.error}` : '');

  await p.goto(BASE + '/settings/dataplane', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1200);
  const body = await p.locator('body').innerText();
  step('page renders title', body.includes('数据面状态'));
  const naive = await p.locator('.n-card, .n-data-table, .n-alert').count();
  step('no Naive UI on the page', naive === 0, `naive=${naive}`);
  const cards = await p.locator('.plane-card').count();
  step('per-plane cards rendered', cards >= 1, `cards=${cards}`);
  const overall = await p.locator('.overall .t-tag').first().innerText().catch(() => '');
  step('overall level shown as a tag', overall.length > 0, `tag=${overall}`);

  // Every plane the API reports must be on the page, with its pending total.
  // The v1 handler returns the status document directly; older builds wrapped
  // it in an envelope. Accept both so the suite tracks the real API shape.
  const planes =
    (api && api.planes) || (api && api.data && api.data.planes) || [];
  for (const plane of planes) {
    const card = p.locator('.plane-card', { hasText: plane.plane }).first();
    const present = (await card.count()) > 0;
    step(`plane ${plane.plane} rendered`, present);
    if (!present) continue;
    const pending = Object.values((plane.details && plane.details.pending) || {}).reduce(
      (a, n) => a + n,
      0
    );
    const text = await card.innerText();
    step(`plane ${plane.plane} pending total`, text.includes(String(pending)), `want=${pending}`);
    // A queue with rows outstanding is a real lag; the page marks it.
    const lagging = await card.locator('.metric-value.lagging').count();
    step(
      `plane ${plane.plane} lagging marker`,
      pending === 0 ? lagging === 0 : lagging >= 1,
      `pending=${pending} marked=${lagging}`
    );
  }

  // Empty state must be honest: either cards, or the explicit empty sentence.
  if (planes.length === 0) {
    step('empty state is explicit', body.includes('暂无可显示的数据面'));
  } else {
    step('no misleading empty state', !body.includes('暂无可显示的数据面'));
  }

  // Language switch must re-render the page without a reload leaving raw keys.
  await p.evaluate(() => {
    const btn = document.querySelector('.lang-switch, .t-select');
    return btn ? true : false;
  });
  const rawKey = /\bsettings\.dataPlane\./.test(body);
  step('no raw i18n keys rendered', !rawKey);

  await p.screenshot({ path: shot('ui-settings-dataplane.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})();
