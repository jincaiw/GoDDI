// Full-route UI hygiene audit.
//
// Logs in once, walks every concrete management route, and asserts that no raw
// i18n keys, ISO timestamps, known enum values, or page errors are rendered.
// The dynamic zone-detail route is resolved from a real zone id so the check
// works on a fresh seeded database without a hand-maintained fixture file.
const fs = require('fs');
const path = require('path');
const { chromium } = require('playwright');
const { BASE, USER, PASS, SHOT_DIR, launchOpts } = require('./common.cjs');

// Keep the walk in sync with the router, including pages outside the menu.
// Login and the dynamic zone detail are exercised with real fixtures below.
// Exercise the iframe with a local blank document, without external traffic.
const source = fs.readFileSync(path.resolve(__dirname, '../../web-admin/src/router/elegant/routes.ts'), 'utf8');
const routes = [...source.matchAll(/^\s*path:\s*['"](\/[^'"]+)['"]/gm)]
  .map(match => match[1])
  .filter(route => !/^\/(login|iframe-page|dns\/zone-detail)\//.test(route));
if (!routes.includes('/dashboard') || routes.some(route => route.includes(':'))) {
  throw new Error('Check router paths and supply fixtures for dynamic routes');
}

const I18N = /\b((?:common|route|dns|dhcp|ipam|admin|settings|logs|tools|haStatus|sessions|theme|page|form|icon|menu)\.[A-Za-z0-9_.]+)\b/g;
const ISO = /\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z/g;
const ENUM = /(?:^|\n)(active|retired|archived|used|available|reserved|conflict|allow|block|apply_lists|primary|secondary|stub|forward|catalog|standby|monitor|true|false|NXDOMAIN|NODATA|REFUSED|DROP|CUSTOM_IP|noerror|nxdomain|servfail|refused|assign_role|set_permissions|dns_dynamic_update|ddns_record_create|ddns_record_delete|dhcp_lease_bind|dhcp_lease_release|dhcp_lease_decline|dhcp_lease_expire|dhcp_ha_degrade|dhcp_ha_takeover|dhcp_ha_fence|dhcp_ha_rejoin)(?:\n|$)/g;

async function zoneDetailRoute(page) {
  return await page.evaluate(async base => {
    const token = sessionStorage.getItem('token');
    if (!token) return { route: '', createdId: '' };
    const csrf = sessionStorage.getItem('csrf_token') || '';
    const headers = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json', 'X-CSRF-Token': csrf };
    const list = await fetch(base + '/api/v1/dns/zones?page=1&page_size=1', { headers });
    if (list.ok) {
      const body = await list.json();
      const id0 = body?.data?.[0]?.id;
      if (id0) return { route: '/dns/zone-detail/' + encodeURIComponent(id0), createdId: '' };
    }
    // Fresh database: create a temporary zone so the dynamic route is exercisable.
    const name = 'tdroute' + Date.now().toString() + Math.floor(Math.random() * 1000) + '.test.';
    const created = await fetch(base + '/api/v1/dns/zones', {
      method: 'POST', headers, body: JSON.stringify({ name, type: 'primary', enabled: true })
    });
    if (!created.ok) return { route: '', createdId: '' };
    const cb = await created.json();
    const zid = cb?.data?.id || '';
    return { route: zid ? '/dns/zone-detail/' + encodeURIComponent(zid) : '', createdId: zid };
  }, BASE);
}

(async () => {
  const browser = await chromium.launch(launchOpts());
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
  const pageErrors = [];
  page.on('pageerror', e => pageErrors.push(e.message));

  await page.goto(BASE + '/login', { waitUntil: 'networkidle' });
  if (process.env.GODDI_AUDIT_SCREENSHOTS === '1') {
    fs.mkdirSync(SHOT_DIR, { recursive: true });
    await page.screenshot({ path: path.join(SHOT_DIR, 'login.png') });
  }
  await page.locator('input').nth(0).fill(USER);
  await page.locator('input').nth(1).fill(PASS);
  await page.getByRole('button', { name: '登录' }).click();
  await page.waitForFunction(() => !location.pathname.startsWith('/login'), null, { timeout: 15000 });

  const zoneRoute = await zoneDetailRoute(page);
  if (!zoneRoute.route) throw new Error('no DNS zone fixture for /dns/zone-detail/:id');
  const iframeRoute = '/iframe-page/' + encodeURIComponent('about:blank');
  const allRoutes = [...routes, zoneRoute.route, iframeRoute];
  const out = [];
  let failed = 0;
  for (const route of allRoutes) {
    pageErrors.length = 0;
    let text = '';
    try {
      await page.goto(BASE + route, { waitUntil: 'networkidle', timeout: 15000 });
      await page.waitForTimeout(350);
      text = await page.locator('body').innerText();
      if (route === '/ipam/retirement-archive' || route === '/dhcp/scopes') {
        const title = route === '/dhcp/scopes' ? 'DHCP 地址池' : '退役归档';
        await page.getByRole('heading', { name: title, exact: true }).waitFor({ state: 'visible', timeout: 5000 });
      }
      if (route === iframeRoute) {
        await page.locator('iframe#iframePage[src="about:blank"]').waitFor({ state: 'visible' });
      }
      const actual = new URL(page.url()).pathname;
      if (!text.trim() || (actual !== route && !actual.startsWith(route + '/'))) {
        throw new Error('Empty page or unexpected destination: ' + actual);
      }
      if (process.env.GODDI_AUDIT_SCREENSHOTS === '1') {
        fs.mkdirSync(SHOT_DIR, { recursive: true });
        const name = route === zoneRoute.route ? 'dns-zone-detail' : route === iframeRoute ? 'iframe' : route.slice(1).replaceAll('/', '-');
        await page.screenshot({ path: path.join(SHOT_DIR, name + '.png') });
      }
      if (route === zoneRoute.route || route === '/tools/client') {
        const expandMenu = page.getByRole('button', { name: '展开菜单', exact: true });
        if (await expandMenu.isVisible()) await expandMenu.click();
        const label = route === zoneRoute.route ? '区域管理' : 'DNS 查询工具';
        const selected = page.locator('.td-aside .t-is-active').getByRole('button', { name: label, exact: true });
        await selected.first().waitFor({ state: 'visible', timeout: 5000 });
      }
    } catch (e) {
      text = 'NAV_ERROR ' + e.message.slice(0, 160);
      pageErrors.push(text);
    }
    const i18n = [...new Set([...text.matchAll(I18N)].map(m => m[1]))];
    const iso = [...new Set([...text.matchAll(ISO)].map(m => m[0]))];
    const enums = [...new Set([...text.matchAll(ENUM)].map(m => m[1]))];
    const errors = [...new Set(pageErrors)];
    const findings = { route, i18n, iso, enums, errors };
    out.push(findings);
    if (i18n.length || iso.length || enums.length || errors.length || text.startsWith('NAV_ERROR')) {
      failed += 1;
      console.log('FAIL ' + route + ' ' + JSON.stringify(findings));
    }
  }

  if (zoneRoute.createdId) {
    await page.evaluate(async ({ base, id }) => {
      const token = sessionStorage.getItem('token');
      const csrf = sessionStorage.getItem('csrf_token') || '';
      await fetch(base + '/api/v1/dns/zones/' + encodeURIComponent(id), {
        method: 'DELETE', headers: { Authorization: 'Bearer ' + token, 'X-CSRF-Token': csrf }
      }).catch(() => {});
    }, { base: BASE, id: zoneRoute.createdId });
  }

  fs.mkdirSync(SHOT_DIR, { recursive: true });
  fs.writeFileSync(path.join(SHOT_DIR, 'route-audit.json'), JSON.stringify(out, null, 2));
  await browser.close();
  if (failed) {
    console.log('errors: ' + failed);
    process.exitCode = 1;
  } else {
    console.log('PASS route-audit routes=' + allRoutes.length + ' raw=0 errors=0');
  }
})().catch(e => {
  console.log('FAIL route-audit FATAL ' + e.message);
  console.log('errors: 1');
  process.exit(1);
});