const { chromium } = require('playwright');
const { BASE, shot, launchOpts, loginSeeded, checkSeededTable } = require('./common.cjs');
(async()=>{
 const b=await chromium.launch(launchOpts());
 const p=await b.newPage({viewport:{width:1440,height:900}});
 const errs=[]; p.on('pageerror',e=>errs.push('PAGEERROR: '+e.message));
 p.on('console',m=>{if(m.type()==='error'){const x=m.text().slice(0,150);if(!/501|Not Implemented/.test(x))errs.push('CONSOLE: '+x)}});
 const step=(n,ok,x='')=>console.log(`${ok?'PASS':'FAIL'} | ${n}${x?' | '+x:''}`);
 await loginSeeded(p);
 step('logged in', !p.url().includes('/login'));

 const check=(path,title)=>checkSeededTable(p,step,path,title);
 await check('/admin/sessions','会话管理');
 await check('/dhcp/scopes','地址池');
 const progress = p.locator('.t-progress');
 await progress.first().waitFor({ state: 'visible' });
 const progressCount = await progress.count();
 step('scopes TDesign progress', progressCount > 0, `progress=${progressCount}`);
 await p.screenshot({path: shot('ui-batch5-scopes.png'),fullPage:true});
 await check('/dns/allowed','允许区域');
 await check('/admin/groups','组管理');

 // create a group end-to-end
 const create=p.getByRole('button',{name:/新建组|创建组/}).first();
 await create.click();
 const uniq='tdgroup-'+Date.now().toString()+Math.floor(Math.random()*1000);
 await p.locator('.t-dialog input').first().fill(uniq);
 await p.locator('.t-dialog').getByRole('button',{name:/保存/}).first().click();
 await p.locator('.t-table').getByText(uniq).first().waitFor();
 step('group created end-to-end', (await p.locator('body').innerText()).includes(uniq), `needle=${uniq}`);
 const gClean = await p.evaluate(async (name) => {
   const h = { Authorization: `Bearer ${sessionStorage.getItem('token')}`, 'X-CSRF-Token': sessionStorage.getItem('csrf_token') || '' };
   const list = await (await fetch('/api/v1/groups?page_size=500', { headers: h })).json();
   const row = (list.data || []).find((x) => x.name === name);
   if (!row) return false;
   return (await fetch(`/api/v1/groups/${row.id}`, { method: 'DELETE', headers: h })).ok;
 }, uniq);
 step('test group cleaned up', gClean === true, '');

 // add an allow rule end-to-end
 await p.goto(BASE+'/dns/allowed',{waitUntil:'domcontentloaded'});
 const add=p.getByRole('button',{name:/添加允许|新增允许|添加规则/}).first();
 await add.click();
 const domain='td-allow-'+Date.now().toString()+Math.floor(Math.random()*1000)+'.test';
 await p.locator('.t-dialog input').first().fill(domain);
 await p.locator('.t-dialog').getByRole('button',{name:/保存/}).first().click();
 await p.locator('.t-table').getByText(domain).first().waitFor();
 step('allow rule added end-to-end', (await p.locator('body').innerText()).includes(domain), `needle=${domain}`);
 const aClean = await p.evaluate(async (pattern) => {
   const h = { Authorization: `Bearer ${sessionStorage.getItem('token')}`, 'X-CSRF-Token': sessionStorage.getItem('csrf_token') || '' };
   const list = await (await fetch('/api/v1/dns/security/allowlists?page_size=500', { headers: h })).json();
   const row = (list.data || []).find((x) => x.pattern === pattern || x.pattern === pattern + '.');
   if (!row) return false;
   return (await fetch(`/api/v1/dns/security/allowlists/${row.id}`, { method: 'DELETE', headers: h })).ok;
 }, domain);
 step('test allow rule cleaned up', aClean === true, '');

 console.log('errors:',errs.length); errs.slice(0,8).forEach(e=>console.log('  '+e));

 // HA status page (round 286): real page + read-only API + refresh button.
 await p.goto(BASE+'/dhcp/ha',{waitUntil:'domcontentloaded'});
 await p.getByText(/HA 状态|HA Status/).first().waitFor();
 const haBody = await p.locator('body').innerText();
 step('/dhcp/ha renders', haBody.includes('HA 状态') || haBody.includes('HA Status'), `chars=${haBody.length}`);
 const haApi = await p.evaluate(async () => {
   const h = { Authorization: `Bearer ${sessionStorage.getItem('token')}` };
   const r = await fetch('/api/v1/dhcp/ha', { headers: h });
   if (!r.ok) return { ok: false, status: r.status };
   const d = await r.json();
   return { ok: true, ha_enabled: d?.data?.ha_enabled };
 });
 step('/dhcp/ha API is read-only 200', haApi.ok === true && typeof haApi.ha_enabled === 'boolean', JSON.stringify(haApi));
 const haRefresh = p.getByRole('button',{name:/刷新|Refresh/}).first();
 const [updated] = await Promise.all([
   p.waitForResponse(r => new URL(r.url()).pathname === '/api/v1/dhcp/ha' && r.request().method() === 'GET'),
   haRefresh.click()
 ]);
 step('/dhcp/ha refresh works', updated.status() === 200 && (await p.locator('body').innerText()).length > 30);
 await b.close();
})().catch(e=>{console.error('FATAL',e);process.exit(1)});
