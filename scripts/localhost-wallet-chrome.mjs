// Chrome SPC with a virtual authenticator + auto-accept/cancel. Real local
// shard nodes are required; native text visibility remains a manual check.
const [,,port,pageURL]=process.argv;
const sleep=ms=>new Promise(r=>setTimeout(r,ms));
let targets;
for(let i=0;i<60&&!targets;i++){try{targets=await(await fetch(`http://127.0.0.1:${port}/json`)).json()}catch{await sleep(200)}}
if(!targets)throw Error('Chrome DevTools unavailable');
const ws=new WebSocket(targets.find(t=>t.type==='page').webSocketDebuggerUrl);
await new Promise(r=>ws.onopen=r);let seq=0;const pending=new Map();
ws.onmessage=m=>{const d=JSON.parse(m.data);if(pending.has(d.id)){pending.get(d.id)(d);pending.delete(d.id)}};
const send=(method,params={})=>new Promise((resolve,reject)=>{const id=++seq;pending.set(id,d=>d.error?reject(Error(JSON.stringify(d.error))):resolve(d.result));ws.send(JSON.stringify({id,method,params}))});
async function run(step,expression){
 const r=await send('Runtime.evaluate',{expression,awaitPromise:true,returnByValue:true,userGesture:true});
 if(r.exceptionDetails)throw Error(step+': '+JSON.stringify(r.exceptionDetails));
 const value=r.result.value;console.log(JSON.stringify({step,data:value}));return value;
}
function check(ok,message){if(!ok)throw Error(message)}
try{
 await send('Page.enable');await send('Page.navigate',{url:pageURL});await sleep(1200);
 await send('WebAuthn.enable');await send('WebAuthn.addVirtualAuthenticator',{options:{protocol:'ctap2',ctap2Version:'ctap2_1',transport:'internal',hasResidentKey:true,hasUserVerification:true,isUserVerified:true,automaticPresenceSimulation:true}});
 const state=await run('browser online state',`api('/api/state')`);check(state.mode==='online','not online');
 await run('register browser SPC credential','register(true)');
 for(const shard of [1,2]){
  await run(`select shard ${shard}`,`(async()=>{$('shard').value='${shard}';switchShard();await refreshAccount();return $('accountState').textContent})()`);
  const before=await run(`before shard ${shard}`,`api('/api/account?shard=${shard}')`);
  await send('Page.setSPCTransactionMode',{mode:'autoReject'});
  const cancelled=await run(`cancel native SPC shard ${shard}`,`(async()=>{try{await spc('0');return {unexpected:true}}catch(e){return {name:e.name,message:e.message}}})()`);
  check(!cancelled.unexpected,'cancel unexpectedly succeeded');
  const after=await run(`after cancel shard ${shard}`,`api('/api/account?shard=${shard}')`);check(before.nonce===after.nonce&&before.balance===after.balance,'cancel changed account');
  await send('Page.setSPCTransactionMode',{mode:'autoAccept'});
  const out=await run(`browser SPC submit shard ${shard}`,`spc('0')`);
  check(out.spc&&out.submitted&&out.shard===shard&&!out.submissionUnknown,'browser SPC submit failed');
  let status;
  for(let i=0;i<60;i++){
   status=await run(`browser query shard ${shard}`,`lookupTransaction()`);
   if(status.transaction.status==='confirmed')break;await sleep(300);
  }
  check(status.transaction.status==='confirmed'&&status.receipt?.shard===shard,'not confirmed on intended shard');
 }
 console.log(JSON.stringify({step:'PASS',data:'two shards: real Chrome SPC auto-cancel/accept and real node confirmations; virtual authenticator'}));
}finally{ws.close()}
