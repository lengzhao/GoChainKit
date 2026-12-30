// Use only a fresh isolated Chrome profile and the designated test network.
import assert from 'node:assert/strict'
import {randomBytes} from 'node:crypto'
import {execFileSync} from 'node:child_process'
import {valid,invalid} from './decimal.mjs'
const pageURL='http://localhost:18725/'
const port=process.argv[2]
assert.match(port,/^[0-9]+$/)
const sleep=ms=>new Promise(r=>setTimeout(r,ms));
let targets;
for(let i=0;i<60&&!targets;i++){try{targets=await(await fetch(`http://127.0.0.1:${port}/json`)).json()}catch{await sleep(200)}}
if(!targets)throw Error('Chrome DevTools unavailable');
const ws=new WebSocket(targets.find(t=>t.type==='page').webSocketDebuggerUrl);
await new Promise(r=>ws.onopen=r);let seq=0;const pending=new Map();
ws.onmessage=m=>{const d=JSON.parse(m.data);if(pending.has(d.id)){pending.get(d.id)(d);pending.delete(d.id)}};
const send=(method,params={})=>new Promise((resolve,reject)=>{const id=++seq;pending.set(id,d=>d.error?reject(Error(JSON.stringify(d.error))):resolve(d.result));ws.send(JSON.stringify({id,method,params}))});
async function js(expression){
  const r=await send('Runtime.evaluate',{expression,awaitPromise:true,returnByValue:true,userGesture:true})
  if(r.exceptionDetails)throw Error(r.exceptionDetails.exception?.description || 'evaluation failed')
  return r.result.value
}
async function wait(expr){
  for(let i=0;i<120;i++){
    if(await js(expr))return
    await sleep(250)
  }
  throw Error(expr+' '+await js('statusText() + el("result").innerText'))
}
async function click(id){
  await js('el("'+id+'").click()')
  await wait('!el("refresh").disabled')
  console.log(id,await js('statusText()'))
}
const cli=(cmd,flag,arg)=>JSON.parse(execFileSync('./probe/cli',['account',cmd,'--api','http://127.0.0.1:31900','--shard','1',flag,arg],{encoding:'utf8'}))
const balance=a=>cli('balance','--address',a)
async function confirmed(raw,canonical){
  await wait('el("result").textContent.includes("执行成功")')
  const id=await js('el("tx").value')
  console.log('confirmed',id)
  const receipt=cli('receipt','--id',id)
  console.log(receipt)
  const html=await (await fetch('http://localhost:18727/tx/'+id)).text()
  assert.ok(html.includes(canonical+' GCK（'+raw+' 最小单位）'))
  assert.ok(html.includes(receipt.feeGCK+' GCK（'+receipt.fee+' 最小单位）'))
  assert.equal(await js('el("detailLink").hash'),'#explorer/tx/'+id)
  return BigInt(receipt.fee)
}
try{
  console.log((await send('Browser.getVersion')).product)
  await send('WebAuthn.enable')
  await send('WebAuthn.addVirtualAuthenticator',{options:{protocol:'ctap2',ctap2Version:'ctap2_1',transport:'internal',hasResidentKey:true,hasUserVerification:true,isUserVerified:true,automaticPresenceSimulation:true}})
  await send('Page.navigate',{url:pageURL})
  await sleep(1000)
  await wait('!!document.getElementById("create")?.onclick')
  await js('window.el=id=>document.getElementById(id); window.statusText=()=>el("status").textContent; true')
  await click('create')
  const from=await js('el("address").textContent'), to=randomBytes(32).toString('hex')
  console.log({from,to})
  assert.match(from,/^[0-9a-f]{64}$/)
  await click('fund')
  await confirmed('10000000000000000000000','10000')
  let before=balance(from)
  console.log(before)
  assert.equal(before.balanceGCK,'10000')
  assert.equal(BigInt(before.balance),10n**22n)
  const prepare=async s=>{
    await js('el("to").value="'+to+'";el("amount").value='+JSON.stringify(s))
    await click('prepare')
  }
  if(process.env.VISIBLE){
    await js('el("historyLink").click()')
    await wait('!el("chain").hidden && el("chain").src.endsWith("/address/"+el("address").textContent)')
    await js('location.hash=""')
    await wait('el("chain").hidden')
    await prepare(process.env.VISIBLE)
    await js('el("confirm").click()')
    await sleep(3000)
    console.log(await js('statusText()'))
    const output=execFileSync('probe/windows',[process.env.CHROME_PID],{encoding:'utf8'}).trim().split(/\n/)
    console.log(output); const ids=output.filter(x=>/^[0-9]+$/.test(x)); for(const id of ids){
      try{execFileSync('/usr/sbin/screencapture',['-x','-l'+id,'probe/window-'+id+'.png'])}catch{}
    }
    console.log('window ids',ids)
  }else{
  for(const s of invalid){
    await prepare(s)
    assert.ok(await js('el("confirm").disabled && el("status").classList.contains("error")'))
  }
  await send('Page.setSPCTransactionMode',{mode:'autoReject'})
  await prepare('0.1')
  assert.equal(await js('el("confirm").disabled'),false)
  await click('confirm')
  assert.equal(balance(from).nonce,before.nonce)
  assert.equal(balance(from).balance,before.balance)
  await send('Page.setSPCTransactionMode',{mode:'autoAccept'})
  let credit=0n
  for(const [s,raw,canonical=s] of valid.slice(0,-1)){
    await prepare(s)
    const summary=await js('el("summary").textContent')
    console.log(summary)
    assert.ok(summary.includes(canonical+' GCK'))
    await click('confirm')
    const fee=await confirmed(raw,canonical)
    const after=balance(from)
    console.log(after)
    assert.equal(BigInt(after.nonce),BigInt(before.nonce)+1n)
    assert.equal(BigInt(before.balance)-BigInt(after.balance),BigInt(raw)+fee)
    credit+=BigInt(raw)
    assert.equal(BigInt(balance(to).balance),credit)
    await click('refresh')
    assert.equal(await js('el("balance").textContent'),after.balanceGCK)
    before=after
  }
  }
}finally{ws.close()}
