// Browser suite for UI45 (/settings/jobs, the frontend mapping of the contract's
// /system/jobs task centre): the page lists the jobs the control plane really
// recorded, shows lifecycle and commit state separately, surfaces a failure
// reason, refuses to render an unknown enum as a raw i18n key, survives empty
// and error reads, fits 1024px and translates on a language switch.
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
  const token = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');

  // Produce a real job so the page has something the server actually recorded.
  const made = await p.evaluate(async ({ tok, csrf: c }) => {
    const r = await fetch('/api/v2/system/diagnostics', {
      method: 'POST',
      headers: {
        Authorization: `Bearer ${tok}`,
        'X-CSRF-Token': c,
        'Idempotency-Key': `ui45-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`
      }
    });
    return { status: r.status, body: (await r.text()).slice(0, 200) };
  }, { tok: token, csrf });
  step('UI45 a real job was created', made.status === 202 || made.status === 200, `status=${made.status}`);

  await p.goto(BASE + '/settings/jobs', { waitUntil: 'networkidle' });
  await p.waitForTimeout(1300);
  const body = await p.locator('body').innerText();
  step('UI45 page lists recorded jobs', (await p.locator('.t-table tbody tr').count()) > 0, body.slice(0, 200).replace(/\n/g, '|'));
  step('UI45 lifecycle and commit state shown separately',
    /状态|Status/i.test(body) && /提交状态|Commit state/i.test(body));
  step('UI45 a job id is rendered', /[0-9a-f]{8}-[0-9a-f]{4}/.test(body));
  step('UI45 no raw i18n keys', !/settings\.jobs\.|statusValues\.|commitValues\./.test(body));

  // Unknown enums must fall back to the raw value, never a raw key. Arm the
  // response waiter before the route so it cannot catch the page's first
  // unmocked request, then wait for the mocked response itself instead of a
  // fixed sleep.
  const responsePromise = p.waitForResponse((r) => r.url().includes('/api/v2/jobs') && r.status() === 200);
  await p.route('**/api/v2/jobs*', (route) => route.fulfill({
    status: 200, contentType: 'application/json',
    body: JSON.stringify({
      items: [{
        id: '11111111-2222-3333-4444-555555555555', status: 'quarantined',
        requestId: 'req-1', createdAt: '2026-01-01T00:00:00Z',
        updatedAt: '2026-01-01T00:00:01Z', commitState: 'half-applied',
        result: null, problem: { title: 'Boom', detail: 'the data plane refused' }
      }],
      nextCursor: null
    })
  }));
  await p.reload({ waitUntil: 'networkidle' });
  await responsePromise;
  await p.waitForTimeout(800);
  const unknown = await p.locator('body').innerText();
  step('UI45 unknown enums fall back to raw values',
    /quarantined/.test(unknown) && /half-applied/.test(unknown) &&
    !/statusValues\.|commitValues\./.test(unknown));
  step('UI45 failure reason surfaced', /the data plane refused/.test(unknown));
  await p.unroute('**/api/v2/jobs*');

  // Empty state.
  await p.route('**/api/v2/jobs*', (route) => route.fulfill({
    status: 200, contentType: 'application/json',
    body: '{"items":[],"nextCursor":null}'
  }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  const emptyBody = await p.locator('body').innerText();
  step('UI45 empty state renders', /暂无任务|No jobs yet/i.test(emptyBody));
  await p.unroute('**/api/v2/jobs*');

  // Error state.
  await p.route('**/api/v2/jobs*', (route) => route.fulfill({
    status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}'
  }));
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  const errBody = await p.locator('body').innerText();
  step('UI45 error surfaces', /boom|失败|failed/i.test(errBody) || (await p.locator('.t-message').count()) > 0);
  await p.unroute('**/api/v2/jobs*');

  await p.setViewportSize({ width: 1024, height: 768 });
  await p.reload({ waitUntil: 'networkidle' });
  await p.waitForTimeout(1000);
  step('UI45 no overflow at 1024px', await p.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth));
  await p.setViewportSize({ width: 1440, height: 900 });

  await p.locator('button[aria-label="切换语言"], button[aria-label="Switch Language"]').first().click();
  await p.waitForTimeout(300);
  const english = p.getByText('English', { exact: true }).first();
  if (await english.count()) await english.click();
  await p.waitForTimeout(900);
  const enBody = await p.locator('body').innerText();
  step('UI45 English renders', /Jobs|Commit state/i.test(enBody) && !/settings\.jobs\./.test(enBody));

  // Pagination controls exist and the first page has no previous.
  const prevDisabled = await p.locator('button', { hasText: /上一页|Previous/i }).first().isDisabled().catch(() => null);
  step('UI45 first page cannot go back', prevDisabled === true, `disabled=${prevDisabled}`);

  await p.screenshot({ path: shot('ui-jobs.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
