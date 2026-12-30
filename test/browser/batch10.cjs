const { chromium } = require('playwright');
const { BASE, shot, launchOpts, loginSeeded, checkSeededTable } = require('./common.cjs');
(async()=>{
 const b=await chromium.launch(launchOpts());
 const p=await b.newPage({viewport:{width:1440,height:900}});
 const errs=[]; p.on('pageerror',e=>errs.push('PAGEERROR: '+e.message));
 p.on('console',m=>{if(m.type()==='error'){const x=m.text().slice(0,150);if(!/501|Not Implemented/.test(x))errs.push('CONSOLE: '+x)}});
 const step=(n,ok,x='')=>console.log(`${ok?'PASS':'FAIL'} | ${n}${x?' | '+x:''}`);
 const api=async (method,path,body)=>await p.evaluate(async ({method,path,body})=>{
   const token=sessionStorage.getItem('token'), csrf=sessionStorage.getItem('csrf_token');
   const h={'Content-Type':'application/json',Authorization:`Bearer ${token}`,'X-CSRF-Token':csrf||''};
   const r=await fetch('/api/v1'+path,{method,headers:h,body:body?JSON.stringify(body):undefined});
   return {status:r.status, data:await r.json().catch(()=>null)};
 },{method,path,body});

 await loginSeeded(p);
 step('logged in', !p.url().includes('/login'));

 const check=(path,title)=>checkSeededTable(p,step,path,title);
 await check('/ipam/addresses','IP 地址');
 await check('/ipam/subnets','子网管理');

 // create a subnet end-to-end via TDesign page
 const create=p.getByRole('button',{name:/新建子网|创建子网/}).first();
 await create.click();
 const uniq='tdsub'+Date.now().toString()+Math.floor(Math.random()*1000);
 // Pick a /24 that no existing subnet occupies. batch9 seeds a subnet with
 // a random octet in 70..149 and does not delete it, so a random choice here
 // used to collide (500 "CIDR overlaps") roughly half the time.
 let oct='';
 try {
   const list=await api('GET','/ipam/subnets?page_size=500');
   const used=new Set((list.data||[]).map(x=>{const m=/^10\.(\d+)\./.exec(x.cidr||'');return m?Number(m[1]):-1}));
   for(let candidate=200;candidate<240;candidate++){
     if(!used.has(candidate)){oct=String(candidate);break;}
   }
 } catch(e){ /* fall through to the default below */ }
 if(!oct) oct='200';
 const ins=p.locator('.t-dialog input:not([readonly])');
 await ins.nth(0).fill(uniq);
 await ins.nth(1).fill(`10.${oct}.0.0/24`);
 // space select
 await p.locator('.t-dialog .t-select').first().click();
 await p.locator('.t-select__list .t-option:visible, .t-select-option:visible').first().click();
 await p.locator('.t-dialog').getByRole('button',{name:/保存/}).first().click();
 await p.locator('.t-table').getByText(uniq).first().waitFor();
 step('subnet created end-to-end', (await p.locator('body').innerText()).includes(uniq), `needle=${uniq}`);

 // TDesign dialogs from the now-TDesign subnets page
 await p.goto(BASE+'/ipam/subnets',{waitUntil:'domcontentloaded'});
 const newRow=p.getByRole('row').filter({hasText:uniq}).first();
 await newRow.waitFor();
 for(const [label,pattern] of [['Import',/导入地址/],['PoolWizard',/创建 DHCP 作用域/],['ReverseZone',/生成反向区域/]]){
   const btn=newRow.locator('.t-link').filter({hasText:pattern}).first();
   await btn.click();
   const dialog=p.locator('.t-dialog:visible').first();
   await dialog.waitFor();
   step(label+' dialog visible (TDesign)', await dialog.isVisible());
   await p.keyboard.press('Escape');
   await dialog.waitFor({state:'hidden'});
 }

 // Address details must finish opening before testing the drawer.
 await p.goto(BASE+'/ipam/addresses',{waitUntil:'domcontentloaded'});
 await p.locator('.t-link').filter({hasText:/查看详情|详情/}).first().click();
 const drawer=p.locator('.t-drawer:visible').first();
 await drawer.waitFor();
 step('AddressDetailDrawer visible (TDesign)', await drawer.isVisible() && (await p.locator('.n-drawer').count())===0);

 // Self-clean the subnet this suite created so repeated runs without a reset
 // cannot accumulate CIDRs and so later suites see a clean table.
 try {
   const list=await api('GET','/ipam/subnets?page_size=500');
   const row=(list.data||[]).find(x=>x.name===uniq);
   if(row) await api('DELETE','/ipam/subnets/'+row.id);
 } catch(e){ /* best effort; the reset helper also removes tdsub% rows */ }

 await p.screenshot({path: shot('ui-batch10-subnets.png'),fullPage:true});
 console.log('errors:',errs.length); errs.slice(0,8).forEach(e=>console.log('  '+e));
 await b.close();
})().catch(e=>{console.error('FATAL',e);process.exit(1)});
