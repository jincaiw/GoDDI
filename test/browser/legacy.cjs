const { chromium } = require('playwright');
const { BASE, launchOpts, loginSeeded } = require('./common.cjs');
const paths=['/dashboard','/dns/zones','/dns/forwarders','/dhcp/scopes','/dhcp/leases','/ipam/subnets','/admin/users','/settings/system','/logs/audit','/tools/client'];
(async()=>{
 const b=await chromium.launch(launchOpts());
 const p=await b.newPage({viewport:{width:1440,height:900}});
 const errs=[]; p.on('pageerror',e=>errs.push(e.message));
 await loginSeeded(p);
 for(const path of paths){
   const before=errs.length;
   await p.goto(BASE+path,{waitUntil:'domcontentloaded',timeout:30000});
   await p.locator('.t-layout__sider').first().waitFor({ state: 'visible' });
   // Mounted shells and lazy routes can finish in different frames.
   await p.waitForFunction(() => (document.querySelector('.td-page')?.innerText.trim().length || 0) > 20);
   const {txt,shell,hasContent}=await p.evaluate(()=>({
     txt: document.body.innerText.replace(/\s+/g,' ').slice(0,90),
     shell: document.querySelectorAll('.t-layout__sider').length,
     hasContent: (document.querySelector('.td-page')?.innerText.trim().length || 0)>20
   }));
   const ok = errs.length===before && shell>0 && hasContent;
   console.log(`${ok?'PASS':'FAIL'} | ${path.padEnd(20)} | shell=${shell} | ${txt}`);
 }
 console.log('pageerrors total:',errs.length); errs.slice(0,5).forEach(e=>console.log('  '+e));
 await b.close();
})().catch(e=>{console.error('FATAL',e);process.exit(1)});