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
 await check('/dns/forwarders','转发器');
 await check('/dns/blocked','阻断区域');
 await p.goto(BASE+'/tools/client',{waitUntil:'domcontentloaded'});
 await p.locator('.t-form').first().waitFor();
 await p.getByText('DNS 查询工具').first().waitFor();
 step('/tools/client renders', (await p.locator('body').innerText()).includes('DNS 查询工具') && (await p.locator('.n-form-item, .n-card').count())===0 && (await p.locator('.t-form').count())>0, `forms=${await p.locator('.t-form').count()}`);

 // forwarders tabs + create forwarder end-to-end
 await p.goto(BASE+'/dns/forwarders',{waitUntil:'domcontentloaded'});
 const tabs = p.locator('.t-tabs');
 await tabs.first().waitFor();
 const tabCount = await tabs.count();
 step('forwarders TDesign tabs', tabCount > 0, `tabs=${tabCount}`);
 const create=p.getByRole('button',{name:/新建转发器|创建转发器/}).first();
 await create.click();
 const uniq='tdfwd'+Date.now().toString()+Math.floor(Math.random()*1000);
 const ins=p.locator('.t-dialog input:not([readonly])');
 await ins.nth(0).fill(uniq);
 await ins.nth(1).fill('198.18.0.53:53');
 await p.locator('.t-dialog').getByRole('button',{name:/保存/}).first().click();
 await p.locator('.t-table').getByText(uniq).first().waitFor();
 step('forwarder created end-to-end', (await p.locator('body').innerText()).includes(uniq), `needle=${uniq}`);
 // Self-clean: delete the test forwarder so repeated runs don't accumulate
 // unreachable upstreams and make the DNS debug client fail.
 const cleaned = await p.evaluate(async (name) => {
   const token = sessionStorage.getItem('token');
   const csrf = sessionStorage.getItem('csrf_token');
   const h = { Authorization: `Bearer ${token}`, 'X-CSRF-Token': csrf || '' };
   const list = await (await fetch('/api/v1/dns/forwarders?page_size=100', { headers: h })).json();
   const row = (list.data || []).find((f) => f.name === name);
   if (!row) return false;
   const res = await fetch(`/api/v1/dns/forwarders/${row.id}`, { method: 'DELETE', headers: h });
   return res.ok;
 }, uniq);
 step('test forwarder cleaned up', cleaned === true, '');
 await p.screenshot({path: shot('ui-batch7-forwarders.png'),fullPage:true});

 // dns client query end-to-end (real DNS query against local zone)
 await p.goto(BASE+'/tools/client',{waitUntil:'domcontentloaded'});
 const qinput=p.locator('.td-page input').first();
 await qinput.fill('www.demo.test');
 await p.getByRole('button',{name:/执行查询|查询/}).first().click();
 const queryResult=p.locator('.result-meta');
 await queryResult.waitFor();
 const qbody=await queryResult.innerText();
 step('dns client query returns response', /\d+\.\d+ms/.test(qbody) && qbody.includes('local-authoritative'), qbody.slice(-140).replace(/\n/g,' | '));

 // blocked page status bar
 await p.goto(BASE+'/dns/blocked',{waitUntil:'domcontentloaded'});
 await p.waitForFunction(()=>document.body.innerText.includes('临时关闭')||document.querySelector('.t-select'));
 step('blocked page has disable bar', (await p.locator('body').innerText()).includes('临时关闭')||(await p.locator('.t-select').count())>0, '');

 console.log('errors:',errs.length); errs.slice(0,8).forEach(e=>console.log('  '+e));
 await b.close();
})().catch(e=>{console.error('FATAL',e);process.exit(1)});