// Simulated DOM and authenticator, actual app,  HTTP and chain.
import assert from 'node:assert/strict'
import {randomBytes} from 'node:crypto'
const base=process.argv[2]
const send=globalThis.fetch
const html=await (await send(base+'/')).text()
assert.match(html, /<span class="tag">本地测试网<\/span>/)
assert.doesNotMatch(html, /\bC1\b/i)
const els=Object.fromEntries([...html.matchAll(/id="(\w+)"/g)].map(m=>[m[1],{value:''}]))
globalThis.document={getElementById:id=>els[id],querySelectorAll:()=>Object.values(els)}
els.payShard.value="1"
let options,payment,aborted=true,submissions=0
globalThis.fetch=async(path,init)=>{
  const body=JSON.parse(init.body)
  if(path==='/submit')submissions++
  assert(!('password' in body || 'backup' in body))
  const res=await send(base+path,{...init,headers:{...init.headers,Origin:'http://localhost:18725'}})
  assert.ok(!['/login','/unlock'].includes(path))
  if(res.ok && path==='/register')options=(await res.clone().json()).options
  if(res.ok && path==='/prepare')payment=(await res.clone().json()).payment
  return res
}
async function virtual(path,body){
  const c=await (await fetch(path,{method:'POST',body:JSON.stringify(body)})).json()
  const dec=x=>Buffer.from(x,'base64url')
  c.rawId=dec(c.rawId)
  for(const k of ['clientDataJSON','attestationObject','authenticatorData','signature','userHandle']){
    if(c.response[k])c.response[k]=dec(c.response[k])
  }
  return c
}
let enrollments=0
navigator.credentials={create:({publicKey})=>{
  assert.equal(publicKey.extensions.payment.isPayment,true)
  enrollments++
  return virtual('/virtual-create',options)
}}
globalThis.PaymentRequest=class {
  constructor([method],details){
    assert.equal(method.supportedMethods,'secure-payment-confirmation')
    assert.deepEqual(details.total.amount,payment.total)
    assert.equal(method.data.payeeName,payment.payeeName)
  }
  async show(){
    if(aborted)throw new DOMException('cancel','AbortError')
    return {details:await virtual('/virtual-assert',payment),complete:async()=>{}}
  }
}
let meta
globalThis.localStorage={getItem:()=>meta,setItem:(_,v)=>{meta=v}}
const {units,coins,balanceText,deploymentBytes}=await import('./app.mjs')
for(const [value,expected] of [['0','0.00'],['0.004999999999999999','0.00'],['0.005','0.01'],['9999.999999999999998395','10000.00'],['9007199254740993.12','9007199254740993.12']]){
  assert.equal(balanceText(value==='0'?'0':String(units(value))),expected)
}
const {inflateRawSync}=await import('node:zlib')
const pkg='contract-artifact-v1\0'+'a'.repeat(3*1024*1024)
const zipped=await deploymentBytes(new File([pkg],'counter.pkg'))
assert.ok(zipped.length<2097152)
assert.equal(inflateRawSync(zipped).toString(),pkg)
assert.deepEqual(await deploymentBytes(new File([zipped],'counter.code')),zipped)
await assert.rejects(deploymentBytes(new File([new Uint8Array(2097153)],'oversize.code')),/2 MiB/)
for(const [input,raw,display] of [
  ['0.1','100000000000000000','0.1'],
  ['1.2500','1250000000000000000','1.25'],
  ['0.000000000000000001','1','0.000000000000000001'],
  ['123.456789012345678901','123456789012345678901','123.456789012345678901'],
  ['340282366920938463463.374607431768211455',String((1n<<128n)-1n),'340282366920938463463.374607431768211455']
]){
  assert.equal(String(units(input)),raw)
  assert.equal(coins(raw),display)
}
for(const bad of ['0','0.00','-1','+1','1e2','.5','1.','1.0000000000000000000','340282366920938463463.374607431768211456']){
  assert.throws(()=>units(bad))
}
async function click(id){
  await els[id].onclick()
  console.log(id,els.status.textContent)
}
await click('create')
const address=els.address.textContent
assert.match(address,/^[a-f0-9]{64}$/)
els.address.textContent=''
await import('./app.mjs?reload')
navigator.credentials=undefined
await click('restore')
assert.equal(enrollments,1)
assert.equal(els.address.textContent,address)
if(process.env.GCK_WEB!=='1'){
  // Exercise the real UI without a gateway. Record every outgoing operation.
  const calls=[]
  let serial=0, shows=0
  globalThis.fetch=async(path,init)=>{
    const {to,amount,id,shard}=JSON.parse(init.body)
    calls.push([path,id])
    if(path!=='/prepare')return Response.json({})
    payment={payeeName:to,total:{currency:'GCK',value:amount},credentialIds:['AQ'],challenge:'Ag'}
    return Response.json({payment,shard,id:String(++serial),chain:'abcd',nonce:'9007199254740993',fee:'1'})
  }
  const original=PaymentRequest.prototype.show
  PaymentRequest.prototype.show=function(){shows++;return original.call(this)}
  els.to.value='ab'.repeat(32)
  els.amount.value='123.456789012345678901'
  await click('prepare')
  for(const field of [els.to.value,els.amount.value,'0.000000000000000001',
    '123.456789012345678902','9007199254740993','abcd']){
    assert.ok(els.summary.textContent.includes(field),field)
  }
  await click('cancel')
  assert.equal(shows,0)
  await click('prepare')
  await click('confirm')
  assert.match(els.status.textContent,/已取消/)
  assert.equal(shows,1)
  assert.equal(els.confirm.disabled,true)
  await click('prepare')
  els.amount.value='1'
  await els.amount.oninput()
  assert.equal(els.summary.textContent,'')
  assert.equal(els.confirm.disabled,true)
  await click('prepare')
  globalThis.PaymentRequest=undefined
  await click('confirm')
  assert.equal(els.confirm.disabled,true)
  assert.deepEqual(calls,['1','2','3','4'].flatMap(id=>[['/prepare',undefined],['/cancel',id]]))
  els.payShard.value='2'
  await els.payShard.oninput()
  await click('prepare')
  assert.match(els.summary.textContent,/执行片 2/)
  els.payShard.value='1'
  await els.payShard.oninput()
  assert.equal(els.confirm.disabled,true)
  assert.deepEqual(calls.at(-1),['/cancel','5'])
  assert.equal(submissions,0)
  process.exit(0)
}
const dual=process.env.GCK_WEB_DUAL==='1'
for(const shard of dual?[1,2]:[1]){
  if(shard===2)await new Promise(resolve=>setTimeout(resolve,61000)) // faucet cooldown
  els.payShard.value=String(shard)
  await els.payShard.oninput()
  els.tx.value=''
  const before=submissions
  aborted=true
  await click('fund')
  assert.ok(els.tx.value)
  async function settle(expected){
    for(let i=0;i<45;i++){
      await new Promise(resolve=>setTimeout(resolve,1000))
      await click('refresh')
      if(els.balance.title===expected+' GCK')return
    }
    assert.fail('balance mismatch')
  }
  await settle('10000')
  assert.equal(els.address.textContent,address)
  els.to.value=randomBytes(32).toString('hex')
  els.amount.value='1.2500'
  await click('prepare')
  await click('confirm')
  assert.match(els.status.textContent,/已取消/)
  assert.equal(submissions,before)
  aborted=false
  await click('prepare')
  await click('confirm')
  assert.equal(submissions,before+1)
  assert.equal(els.receiptShard.value,String(shard))
  if(shard===2)assert.match(payment.instrument.displayName,/^GCK S2 · fee /)
  await settle(shard===2?'9998.749999999999999998':'9998.749999999999999999')
  await click('receipt')
  assert.match(els.result.textContent,/执行成功/)
  console.log('confirmed',shard,els.tx.value)
}
