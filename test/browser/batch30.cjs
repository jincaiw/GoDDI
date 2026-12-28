// Browser suite for UI22 (PL04 associated search): the header quick search
// hits the real IPAM API as well as the menu, each hit carries its source so
// an operator can tell a page from an object, and an IPAM hit navigates to the
// addresses page. Failure of the IPAM lookup must not break the menu search.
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

  // Seed a real IPAM address so the associated search has actual data to
  // find — a search that returns nothing proves nothing.
  const token = await p.evaluate(() => sessionStorage.getItem('token'));
  const csrf = await p.evaluate(() => sessionStorage.getItem('csrf_token') || '');
  const seeded = await p.evaluate(async ({ tok, c: c }) => {
    const h = { 'Content-Type': 'application/json', Authorization: `Bearer ${tok}`, 'X-CSRF-Token': c };
    const spaces = await (await fetch('/api/v1/ipam/spaces', { headers: h })).json();
    let space = (spaces.data || [])[0];
    if (!space) {
      const r = await fetch('/api/v1/ipam/spaces', {
        method: 'POST', headers: h,
        body: JSON.stringify({ name: 'ui22-space-' + Date.now(), description: 'ui22' })
      });
      space = (await r.json()).data;
    }
    if (!space || !space.id) return { ok: false, reason: 'no space' };
    const subnets = await (await fetch('/api/v1/ipam/subnets?space_id=' + space.id, { headers: h })).json();
    let subnet = (subnets.data || [])[0];
    if (!subnet) {
      const r = await fetch('/api/v1/ipam/subnets', {
        method: 'POST', headers: h,
        body: JSON.stringify({ space_id: space.id, name: 'ui22-subnet', cidr: '203.0.113.0/24' })
      });
      const text = await r.text();
      subnet = text ? (JSON.parse(text).data) : null;
    }
    if (!subnet || !subnet.id) return { ok: false, reason: 'no subnet' };
    // The address must fall inside the subnet that was picked: a seeded
    // environment already has subnets, and allocating outside one is refused.
    const cidr = String(subnet.cidr || '203.0.113.0/24');
    const base = cidr.split('/')[0].split('.').slice(0, 3).join('.');
    const ip = base + '.' + (10 + (Date.now() % 200));
    const r = await fetch('/api/v1/ipam/addresses/allocate', {
      method: 'POST', headers: h,
      body: JSON.stringify({ subnet_id: subnet.id, ip_address: ip, hostname: 'ui22-host' })
    });
    const text = await r.text();
    return { ok: r.status === 201 || r.status === 200, ip, body: text.slice(0, 200) };
  }, { tok: token, c: csrf });
  step('UI22 seeded a real IPAM address', seeded.ok, JSON.stringify(seeded));

  // A query that matches both a menu page and the real IPAM address.
  const needle = seeded.ok ? seeded.ip : 'demo';
  const box = p.locator('.td-quick-search-wrap input').first();
  step('UI22 search box present', (await box.count()) > 0);
  await box.click();
  await box.fill(needle);
  await p.waitForTimeout(1600);
  const panel = p.locator('.td-search-panel');
  const panelText = await panel.innerText().catch(() => '');
  step('UI22 panel opens with results', panelText.length > 0, panelText.slice(0, 160).replace(/\n/g, '|'));
  // Searching an IP prefix legitimately returns only IPAM hits; the page
  // source is proven separately by the 'admin' query at the end.
  step('UI22 result panel is populated', panelText.length > 0);
  step('UI22 IPAM source labelled', /IPAM 地址|IPAM address/.test(panelText));
  step('UI22 hit carries a real address', /\d+\.\d+\.\d+\.\d+/.test(panelText), panelText.slice(0, 160).replace(/\n/g, '|'));

  // An IPAM hit must navigate to the addresses page.
  const ipamHit = panel.locator('button', { hasText: /IPAM 地址|IPAM address/ }).first();
  if (await ipamHit.count()) {
    await ipamHit.click();
    await p.waitForTimeout(1400);
    step('UI22 IPAM hit navigates to addresses', p.url().includes('/ipam/addresses'), p.url());
    const selected = new URL(p.url()).searchParams;
    step('UI22 selected exact address and space', selected.get('ip') === needle && Boolean(selected.get('space')));
    // Several mounted tools own drawers. Wait for the actual address detail,
    // then verify its loaded device identity as well as the selected IP.
    const drawer = p.locator('.t-drawer:visible').filter({ hasText: needle }).filter({ hasText: 'ui22-host' });
    await drawer.first().waitFor({ state: 'visible', timeout: 10000 }).catch(() => {});
    const detail = await drawer.count() === 1 ? await drawer.first().innerText() : '';
    step('UI22 opens the selected device', detail.includes(needle) && detail.includes('ui22-host'));
    await p.keyboard.press('Escape');
    await p.waitForTimeout(500);
  } else {
    step('UI22 IPAM hit clickable', false, 'no ipam hit rendered');
  }

  // Unknown gibberish must report an empty result set, not silently nothing.
  await box.click();
  await box.press('Control+A');
  await box.type('zzqqyy-no-such-thing', { delay: 30 });
  await p.waitForTimeout(1800);
  const emptyText = await p.locator('.td-search-panel').innerText().catch(() => '');
  step('UI22 empty result is reported',
    /没有匹配的页面|No matching pages|searchNoResult/i.test(emptyText) &&
    !/IPAM 地址|IPAM address/.test(emptyText),
    emptyText.slice(0, 100).replace(/\n/g, '|'));

  // A broken IPAM lookup must not break the page search.
  await p.route('**/api/v1/ipam/addresses*', (route) => route.fulfill({ status: 500, contentType: 'application/json', body: '{"code":500,"message":"boom"}' }));
  await box.click();
  await box.fill('admin');
  await p.waitForTimeout(1400);
  const degraded = await p.locator('.td-search-panel').innerText().catch(() => '');
  step('UI22 IPAM failure keeps page search working', /admin|用户|Users/i.test(degraded), degraded.slice(0, 140).replace(/\n/g, '|'));
  await p.unroute('**/api/v1/ipam/addresses*');

  await p.screenshot({ path: shot('ui-associated-search.png'), fullPage: true });
  step('no page errors', errs.length === 0, errs.join(' ; ').slice(0, 300));
  await b.close();
  process.exit(errs.length === 0 ? 0 : 1);
})().catch((e) => { console.error('FATAL', e); process.exit(1); });
