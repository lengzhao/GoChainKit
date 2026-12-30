// Run against a fresh isolated source-enabled G07 network only.
const {chromium}=require('playwright-core');
const assert=require('node:assert/strict');
(async()=>{
 const browser=await chromium.launch({channel:'chrome',headless:true});
 const page=await browser.newPage();
 const cdp=await page.context().newCDPSession(page);
 await cdp.send('WebAuthn.enable');
 await cdp.send('WebAuthn.addVirtualAuthenticator',{options:{protocol:'ctap2',transport:'internal',hasResidentKey:true,hasUserVerification:true,isUserVerified:true,automaticPresenceSimulation:true}});
 const txt=id=>page.locator('#'+id).innerText();
 let finishes=0;
 page.on('request',r=>{if(r.url().includes('authorize/finish'))finishes++});
 page.on('pageerror',e=>console.error(e.message));
 try{
 await page.goto('http://localhost:39751');
 await page.click('#reg');
 await page.waitForSelector('#creds tbody tr',{timeout:6000});
 const source=require('fs').readFileSync(process.env.GCK+'/contract/compiler/testdata/counter.contract','utf8');
 const preview=async()=>{
 await page.click('#previewPub');
 await page.waitForFunction(()=>document.querySelector('#pubReview').textContent.length>0);
 return txt('pubReview');
 };
 await page.setInputFiles('#sourceFile',{name:'contract.go',mimeType:'text/plain',buffer:Buffer.from(source)});
 await page.waitForFunction(()=>document.querySelector('#sourceText').value.length>0);
 const review=await preview();
 assert.match(review,/Source SHA256/);
 await page.fill('#sourceText',source);
 assert.equal(await preview(),review);
 console.log(review);
 await page.click('#signPub');
 await page.waitForFunction(()=>document.querySelector('#pubID').value.length===64,null,{timeout:7000});
 const id=await page.inputValue('#pubID');
 console.log('ID',id);
 await page.waitForFunction(()=>document.querySelector('#pubState').textContent.includes('Active'),null,{timeout:150000});
 const active=await txt('pubState');
 console.log(active);
 await page.fill('#contractAddress',active.match(/[a-f0-9]{64}/)[0]);
 await page.click('#contractSave');
 page.on('dialog',async d=>{console.log(d.message());await d.accept()});
 async function call(name,arg,expected){
   const box=page.locator('#call-'+name);
   if(arg) await box.locator('input').first().fill(arg,{timeout:6000});
   await box.locator('button').click({timeout:6000});
   await page.waitForFunction(name=>!document.querySelector('#call-'+name+' button').disabled,name,{timeout:80000});
   const result=await box.locator('pre').innerText();
   console.log(name,result);
   assert.match(result,expected);
 }
 await call('Count',null,/返回 "0" /);
 assert.equal(finishes,1);
 await call('Incr','7',/成功/);
 await call('Count',null,/返回 "7" /);
 await call('Fail','99',/已回滚 · revert/);
 await call('Count',null,/返回 "7" /);
 assert.equal(finishes,3);
 await page.locator('#contractDetail').screenshot({path:process.env.SHARDNET_DIR+'/counter.png'});
 }catch(e){console.error(e.message,await txt('pubState'),(await txt('contractDetail')).slice(-600));process.exitCode=1}
 finally{await browser.close()}
})();
