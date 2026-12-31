import {renderExplorer} from './explorer.mjs'
const $ = (id) => document.getElementById(id);
const b64u = {
  enc: (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, ""),
  dec: (s) => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "=")), c => c.charCodeAt(0)),
};
function creationOptions(o) {
  const pk = structuredClone(o.publicKey);
  pk.challenge = b64u.dec(pk.challenge);
  pk.user.id = b64u.dec(pk.user.id);
  (pk.excludeCredentials || []).forEach(c => c.id = b64u.dec(c.id));
  return { publicKey: pk };
}
function credentialJSON(c) {
  const r = c.response, out = { id: c.id, rawId: b64u.enc(c.rawId), type: c.type, response: { clientDataJSON: b64u.enc(r.clientDataJSON) } };
  if (r.attestationObject) {
    out.response.attestationObject = b64u.enc(r.attestationObject);
    if (r.getTransports) out.response.transports = r.getTransports();
  } else {
    out.response.authenticatorData = b64u.enc(r.authenticatorData);
    out.response.signature = b64u.enc(r.signature);
    if (r.userHandle) out.response.userHandle = b64u.enc(r.userHandle);
  }
  out.clientExtensionResults = c.getClientExtensionResults ? c.getClientExtensionResults() : {};
  out.authenticatorAttachment = c.authenticatorAttachment || undefined;
  return out;
}
const show = (id,value) => $(id).textContent=value
let token, pending, busy=false
async function api(op,body={},{contractJSON,signal}={}){
  const res=await fetch('/'+op,{signal,method:'POST',headers:{'Content-Type':'application/json'},body:contractJSON===undefined?JSON.stringify({token,...body}):`{"token":${JSON.stringify(token)},"contract":${contractJSON}}`})
  if(op==='faucet'&&res.status===429){
    cooldown(Number(res.headers.get('Retry-After')))
    await refresh().catch(()=>{})
  }
  if(!res.ok) throw Error(await res.text())
  return res.json()
}
function action(id,fn){
  $(id).onclick=async()=>{
    if(busy)return
    busy=true
    if(browser)$('status').classList.remove('error')
    show('status','处理中…')
    document.querySelectorAll('input,textarea,select,button').forEach(x=>x.disabled=true)
    try{
      if(!token && !['create','restore','receipt','lock'].includes(id))throw Error('请先打开钱包')
      show('status',await fn() || '已完成')
    }catch(e){
      const errors={
        'invalid recipient':'请检查收款地址。',
        'transfer SPC disabled on this shard':'此分片未开启 SPC 转账，请选择已启用的分片。',
        'contract SPC disabled on this shard':'当前分片未开启此操作，请检查开发网配置和钱包操作白名单。',
        'contract not found':'当前分片未找到该合约。',
        'insufficient balance including fee':'余额不足，请预留手续费或先领取测试币。'
      }
      if(browser){
        $('status').classList.add('error')
      }
      show('status',
        id==='fund'&&fundUntil>Date.now()?'领取冷却中，请查看余额和上笔交易回执。':
        ['AbortError','NotAllowedError'].includes(e.name)?'已取消或超时，未提交':
        e.name==='NotSupportedError'?'当前环境不支持设备支付，请使用支持 SPC 的浏览器。':errors[e.message.trim()]||e.message)
    }
    finally{
      busy=false
      document.querySelectorAll('input,textarea,select,button').forEach(x=>x.disabled=false)
      $('confirm').disabled=$('cancel').disabled=!pending
      $('create').disabled=$('restore').disabled=!!token
      if(browser)stage()
      updateFundButton()
    }
  }
}

const storageKey='gck.native.v1'
const saved=localStorage.getItem(storageKey)
$('create').hidden=!!saved
$('restore').hidden=!saved
if(saved)show('intro','欢迎回来')
const unsupported='当前环境不支持安全支付确认（SPC），无法转账。'
if(!globalThis.PaymentRequest)show('status',unsupported)
for(const id of ['create','restore'])action(id,async()=>{
  let user
  if(id==='create'){
    if(!navigator.credentials?.create||!globalThis.PaymentRequest)throw Error(unsupported)
    if(localStorage.getItem(storageKey))throw Error('已有钱包，请刷新')
    const r=await api('register')
    const c=await navigator.credentials.create(creationOptions(r.options))
    user=await api('registered',{id:r.id,credential:credentialJSON(c)})
    localStorage.setItem(storageKey,JSON.stringify(user.meta))
  }else{
    user=await api('open',{meta:JSON.parse(saved)})
  }
  token=user.token
  show('address',user.address)
  if(browser)navigation()
  $('entry').hidden=true
  $('home').hidden=false
  const balance=await refresh().catch(()=>null)
  if(browser){panel(balance==='0'?'fund':'send');setTimeout(handoff,0)}
  if(!globalThis.PaymentRequest)return unsupported
  return balance===null?'钱包已打开，余额暂不可用，请刷新余额。':'钱包已打开'
})
action('lock',()=>location.reload())
action('refresh',async()=>{await refresh();return '余额已更新'})
function submitted(a,shard=1){
  $('receiptShard').value=String(shard)
  $('tx').value=a.id
  if(browser){
    panel('tx')
    show('result','正在查询链上回执…')
    void lookup(a.id,shard,true)
    return '已提交，可在下方查看回执。'
  }
  show('result',JSON.stringify(a,null,2))
  return '网关状态 '+a.status+'，请稍后查回执和余额'
}
let fundUntil=0, fundTimer
function updateFundButton(){
  clearTimeout(fundTimer)
  const left=Math.ceil((fundUntil-Date.now())/1000)
  $('fund').disabled=busy||left>0
  show('fund',left>0?left+' 秒后可再次领取':'领取 10,000 GCK')
  if(left>0)fundTimer=setTimeout(updateFundButton,1000)
}
function cooldown(seconds){
  if(!browser||!Number.isFinite(seconds)||seconds<=0)return
  fundUntil=Date.now()+seconds*1000
  updateFundButton()
}
action('fund',async()=>{
  const shard=executionShard()
  const claim=await api('faucet',{shard})
  cooldown(60)
  return submitted(claim,shard)
})
action('receipt',()=>{
  const raw=$('receiptShard').value.trim()
  if(!/^[1-9]\d*$/.test(raw)||!Number.isSafeInteger(Number(raw)))throw Error('请输入有效的正整数片号')
  return lookup($('tx').value.trim(),Number(raw))
})
function invalidate(){
  const old=pending
  pending=null
  $('confirm').disabled=$('cancel').disabled=true
  show('summary','')
  if(old)return api('cancel',{id:old.id}).catch(()=>{})
}
// Each read stream owns its cancellation signal. A late response may
// still resolve after abort, so check the signal before painting.
function latestRequest(){
  let controller
  return {
    cancel(){controller?.abort()},
    begin(){
      controller?.abort()
      controller=new AbortController()
      return controller.signal
    }
  }
}
const balances=latestRequest(), receipts=latestRequest()
let currentShard='1', shardIDs=null, loadingShards=false
const shardKey='gck.currentShard'
let displayedShard='1'
if(typeof window!=='undefined'){
  try{
    const saved=localStorage.getItem(shardKey)
    if(validShard(saved))currentShard=displayedShard=saved
  }catch{}
}
function renderShards(){
  const select=$('payShard')
  const ids=shardIDs??[]
  const options=ids.map(id=>new Option('分片 '+id+(id==='1'?'（根分片）':''),id))
  if(!ids.includes(displayedShard)){
    const missing=new Option('分片 '+displayedShard+(shardIDs?'（不可用）':'（获取中）'),displayedShard)
    missing.disabled=true
    options.unshift(missing)
  }
  select.replaceChildren(...options)
  select.value=displayedShard
}
async function loadShards(){
  if(loadingShards)return
  loadingShards=true
  try{
    const res=await fetch('/shards',{cache:'no-store'})
    if(!res.ok)throw Error()
    const ids=await res.json()
    if(!Array.isArray(ids)||!ids.every(id=>typeof id==='string'&&validShard(id)))throw Error()
    if(!shardIDs||ids.join()!==shardIDs.join()){
      const recovered=shardIDs&&!shardIDs.includes(currentShard)&&ids.includes(currentShard)
      shardIDs=ids
      renderShards()
      if(recovered&&token)void refresh().catch(()=>show('balance','—'))
    }
    show('shardNotice',ids.length?'':'暂无可用分片，将自动重试。')
  }catch{
    show('shardNotice',shardIDs?'分片列表更新失败，暂时显示上次结果。':'无法获取分片，将自动重试。')
  }finally{loadingShards=false}
}
function validShard(id){
  return /^[1-9]\d*$/.test(id)&&Number.isSafeInteger(Number(id))
}
function executionShard(){
  if(!validShard(currentShard))throw Error('请输入有效的正整数片号')
  if(shardIDs&&!shardIDs.includes(currentShard))throw Error('当前分片不可用，请选择其他分片。')
  return Number(currentShard)
}
function suffix(id){return id==='1'?'':'?shard='+id}
function publicLinks(id){
  $('overviewNav').href=document.querySelector('.brand').href='#explorer/'+suffix(id)
  $('contractsNav').href='#explorer/contracts'+suffix(id)
  $('helpNav').href='#help'+suffix(id)
  $('helpOverview').href=$('overviewNav').hash
  $('helpContracts').href=$('contractsNav').hash
  $('helpWallet').href='#wallet'+suffix(id)
  $('helpExample').href='#publish/example?shard='+id
}
function navigation(){
  const id=currentShard
  $('historyLink').hidden=!validShard(id)
  if(!validShard(id))return
  $('historyLink').href='#explorer/address/'+$('address').textContent+suffix(id)
  publicLinks(id)
  $('catalogNav').href=$('contractsNav').hash
  $('walletNav').href='#wallet'+suffix(id)
}
function clearReceipt(){
  receipts.cancel()
  $('receiptContract').hidden=true
  $('detailLink').hidden=true
  show('result','')
}
// URL navigation and direct wallet edits share one transition. A receipt
// lookup keeps its own transaction shard, independent of the current account.
function selectShard(id,writeURL=false){
  const changed=currentShard!==id
  currentShard=id
  if(!browser)$('payShard').value=id
  if(browser){
    displayedShard=id
    if(validShard(id))try{localStorage.setItem(shardKey,id)}catch{}
    if(changed||$('payShard').value!==id)renderShards()
    navigation()
    if(writeURL&&validShard(id))history.replaceState(null,'',$('walletNav').hash)
  }
  if(!changed)return
  balances.cancel()
  show('balance','—')
  $('balance').title=''
  if(browser){$('transferTools').replaceChildren();show('estimateResult','')}
  show('network','请刷新当前分片余额')
  const cancelled=invalidate()
  if(browser){
    stage()
    $('amount').value=''
    $('tx').value=''
    $('receiptShard').value=id
    clearReceipt()
    $('target').value=''
    resetForm()
    if(token&&!$('contractBox').hidden)void renderLibrary()
    if(token&&validShard(id))void refresh().catch(()=>show('network','余额暂不可用，请刷新'))
  }
  return cancelled
}
$('payShard').oninput=()=>{
  const id=$('payShard').value.trim()
  if(!browser||!$('wallet').hidden){
    if(browser&&busy){renderShards();return}
    return selectShard(id,true)
  }
  if(!busy&&!pending)selectShard(id)
  const page=location.hash.split('?')[0]
  const dest=page==='#help'||page==='#explorer/contracts'?page:'#explorer/'
  location.hash=dest+'?shard='+id
}
$('to').oninput=$('amount').oninput=invalidate
action('cancel',async()=>{await invalidate();return '已取消，未签名'})
export function coins(raw){
  if(typeof raw!=='string'||!/^\d+$/.test(raw))throw Error('无效的最小单位金额')
  const digits=raw.padStart(19,'0')
  const fraction=digits.slice(-18).replace(/0+$/,'')
  return digits.slice(0,-18)+(fraction?'.'+fraction:'')
}
// Round the display only. All amounts and signing requests keep 18 decimals.
export function balanceText(raw){
  const cents=(BigInt(raw)+5n*10n**15n)/10n**16n
  return (cents/100n)+'.'+String(cents%100n).padStart(2,'0')
}
export function units(value){
  if(!/^\d+(?:\.\d{1,18})?$/.test(value))throw Error('请输入正十进制 GCK 金额，最多 18 位小数')
  const [whole,frac='']=value.split('.')
  const n=BigInt(whole+frac.padEnd(18,'0'))
  if(n===0n||n>=(1n<<128n))throw Error('金额必须大于零且在 uint128 范围内')
  return n
}
action('prepare',async()=>{
  await invalidate()
  const to=$('to').value.trim(),raw=units($('amount').value),amount=coins(String(raw))
  if(!/^[a-f0-9]{64}$/.test(to))throw Error('收款地址应为 64 位小写十六进制字符')
  const shard=executionShard()
  const b=await api('prepare',{to,amount,shard})
  if(b.shard!==shard)throw Error('签名分片不一致')
  if(b.payment.payeeName!==to||b.payment.total.currency!=='GCK'||b.payment.total.value!==amount)throw Error('交易内容不一致')
  if(browser)$('reviewTitle').hidden=true
  pending=b
  show('summary',`收款地址
${to}

转账金额　${amount} GCK
手续费　　${coins(b.fee)} GCK
合计扣除　${coins(String(raw+BigInt(b.fee)))} GCK

执行片 ${shard} · nonce ${b.nonce}
${b.chain}`)
  return '请核对后点击 SPC 确认。若弹窗金额或费用显示不完整，请取消。'
})
$('contract').oninput=invalidate
action('previewContract',previewContract)
function matchesContractPayee(input,payee,review){
  if(input.Op==='CALL'){
    return /^[A-Z][A-Za-z]{0,15}$/.test(input.Method)&&
      /^[0-9a-fA-F]{64}$/.test(input.Target)&&
      payee===input.Method+'@'+input.Target.toLowerCase()
  }
  const label=input.Op==='PUBLISH'?'Publish':null
  const digest=review.match(/^Args SHA256 ([a-f0-9]{64})$/m)?.[1]
  return !!label&&!!digest&&payee===label+' '+digest
}
async function previewContract(){
  await invalidate()
  const draft=$('contract').value
  const input=JSON.parse(draft,(_,v)=>{
    if(typeof v==='number'&&!Number.isSafeInteger(v))throw Error('大整数及小数请用字符串')
    return v
  })
  if(!Number.isSafeInteger(input.Shard)||input.Shard<=0||!Number.isSafeInteger(input.Gas)||input.Gas<=0)
    throw Error('无效片号或 Gas')
  if(!['CALL','PUBLISH'].includes(input.Op)||input.RawDeployID||input.Code)throw Error('仅支持发布源码和 ABI 调用')
  const b=await api('prepare',{},{contractJSON:draft})
  const r=b.payment
  try{
    if(!b.review || !b.review.startsWith(r.payeeName+'\n') ||
      !matchesContractPayee(input,r.payeeName,b.review) || r.total.currency!=='GCK' ||
      coins(String(units(r.total.value)))!==r.total.value ||
      !b.review.includes('\nMax debit '+r.total.value+' GCK\n'))throw Error('合约金额或展示不一致')
  }catch(e){await api('cancel',{id:b.id});throw e}
  if(browser){
    const name={PUBLISH:'发布源码',CALL:'调用合约'}[input.Op]
    show('reviewTitle',name+' · 分片 '+input.Shard+' · 最多扣除 '+r.total.value+' GCK')
    $('reviewTitle').hidden=false
  }
  pending={...b,draft,shard:input.Shard,writeTarget:input.Op==='CALL'?input.Target:null}
  show('summary',b.review)
  return '请核对目标、全部参数及扣款上限。显示不完整请取消。'
}
action('confirm',async()=>{
  const {id,payment:r,draft,shard=1,writeTarget}=pending
  pending=null
  let response, sent=false
  try{
    if(!globalThis.PaymentRequest)throw Error(unsupported)
    if(draft!==undefined ? $('contract').value!==draft : executionShard()!==shard||$('to').value.trim()!==r.payeeName||coins(String(units($('amount').value)))!==r.total.value)throw Error('输入已改变')
    const data={credentialIds:r.credentialIds.map(b64u.dec),challenge:b64u.dec(r.challenge),rpId:r.rpId,instrument:r.instrument,timeout:r.timeout,payeeName:r.payeeName}
    const pr=new PaymentRequest([{supportedMethods:'secure-payment-confirmation',data}],{total:{label:'Total',amount:r.total}})
    if(pr.canMakePayment && !await pr.canMakePayment())throw Error(unsupported)
    response=await pr.show()
    const credential=credentialJSON(response.details)
    sent=true
    const result=await api('submit',{id,credential})
    await response.complete('success').catch(()=>{})
    if(writeTarget&&snapshot?.target===writeTarget&&snapshot.shard===shard){
      snapshot.writeID=result.id
    }
    return submitted(result,shard)
  }catch(e){
    if(response)await response.complete('fail').catch(()=>{})
    if(sent)throw Error('请先核对提交状态：'+e.message)
    await api('cancel',{id}).catch(()=>{})
    throw e
  }finally{show('summary','')}
})

const browser=typeof window!=='undefined'
function select(ids,current){
  for(const id of ids){
    const button=$(id+'Tab')
    button.classList.toggle('selected',id===current)
    button.setAttribute('aria-pressed',String(id===current))
  }
}
function panel(tab){
  select(tabs,tab)
  for(const id of tabs)$(id+'Box').hidden=id!==tab
  if(tab==='contract')void renderLibrary()
  show('status','')
}
function stage(){
  $('edit').hidden=!!pending
  $('review').hidden=!pending
  if(browser){
    $('workspace').hidden=!!pending
    for(const id of tabs)$(id+'Tab').disabled=!!pending
    if(pending)$('summary').scrollTop=0
  }
}
async function refresh(){
  const signal=balances.begin()
  const shard=executionShard()
  let b
  try{b=await api('balance',{shard},{signal})}
  catch(e){if(signal.aborted)return;throw e}
  if(signal.aborted)return
  if(executionShard()!==shard||b.shard!==shard)throw Error('余额分片不一致')
  const exact=coins(b.balance)+' GCK'
  show('balance',balanceText(b.balance))
  $('balance').title=exact
  show('network','精确余额  '+exact+'\n执行片 '+shard+' · nonce '+b.nonce+' · '+b.at)
  if(browser){
    amountTools($('amount'),$('transferTools'))
    for(const input of $('params').querySelectorAll('[data-amount]'))amountTools(input,input.parentNode.nextElementSibling)
  }
  return b.balance
}
let snapshot
const tabs=['send','fund','contract','tx']
const hex64=/^[0-9a-f]{64}$/
function positive(id){
  const v=$(id).value.trim()
  if(!/^[1-9]\d*$/.test(v)||!Number.isSafeInteger(Number(v)))throw Error('片号和 Gas 必须是有效正整数')
  return Number(v)
}
function resetForm(){
  snapshot=null
  $('loaded').hidden=true
  $('execute').hidden=$('mode').value==='CALL'
  $('allowance').value=''
  show('answer','')
}
function mode(op){
  if($('estimateResult'))show('estimateResult','')
  $('mode').value=op
  $('callFields').hidden=op!=='CALL'
  $('publishFields').hidden=op!=='PUBLISH'
  $('gas').readOnly=false
  $('gas').value='3000000'
  resetForm()
}
const catalogReads=latestRequest()
async function renderLibrary(page=1){
  const signal=catalogReads.begin(), shard=currentShard, list=$('library')
  $('nativeList').hidden=true
  list.replaceChildren('正在读取链上合约…')
  try{
    if(!validShard(shard))throw Error()
    const res=await fetch('/explorer/contracts?shard='+shard+'&page='+page,{signal,cache:'no-store'})
    const {Version,Kind,Data}=await res.json()
    if(signal.aborted)return
    if(!res.ok||Version!==2||Kind!=='contracts'||Data.Shard!==shard||!Data.Catalog)throw Error()
    const links=$('nativeLinks')
    links.replaceChildren()
    for(const item of Data.Systems??[]){
      if(!hex64.test(item.Address))continue
      const a=document.createElement('a')
      a.href='#explorer/contracts?shard='+shard+'&address='+item.Address
      a.textContent=item.Name+' · '+item.Scope+' ↗'
      links.append(a,document.createElement('br'))
    }
    $('nativeList').hidden=!links.childElementCount
    const c=Data.Catalog
    list.replaceChildren()
    for(const row of c.Rows??[]){
      if(!hex64.test(row.Address))continue
      const b=document.createElement('button')
      b.textContent=row.State+' · '+row.Address.slice(0,10)+'…'+row.Address.slice(-8)
      b.title=row.Address
      const hint=document.createElement('small')
      hint.textContent='查看源码与接口 →'
      b.append(hint)
      b.onclick=()=>{
        if(busy||pending||signal.aborted)return
        mode('CALL')
        $('target').value=row.Address
        $('loadContract').click()
      }
      list.append(b)
    }
    if(c.Partial)list.append('当前仅显示部分记录，刷新可继续回查。')
    else if(!c.Rows?.length)list.append('当前分片暂无部署记录。')
    for(const [n,label] of [[c.Prev,'上一页'],[c.Next,'下一页']]){
      if(!n)continue
      const b=document.createElement('button')
      b.textContent=label
      b.onclick=()=>renderLibrary(n)
      list.append(b)
    }
  }catch{
    if(!signal.aborted)list.replaceChildren('链上列表暂不可用，可刷新重试或手动输入地址。')
  }
}
let requestedMethod=''
function openContract(shard,target,method=''){
  selectShard(String(shard),true)
  panel('contract')
  mode('CALL')
  $('target').value=target
  requestedMethod=method
  $('loadContract').click()
}
function shortcuts(input,box,available,format){
  for(const percent of (format===coins?[25,50,75]:[25,50,75,100])){
    const b=document.createElement('button')
    b.type='button'
    b.textContent=percent+'%'
    b.onclick=()=>{
      input.value=format(String(BigInt(available)*BigInt(percent)/100n))
      input.dispatchEvent(new Event('input'))
    }
    box.append(b)
  }
}
function amountTools(input,box){
  const balance=$('balance').title?.split(' ')[0]
  box.replaceChildren()
  if(!balance||balance==='0')return
  box.append('余额 '+balance+' GCK · 请预留手续费 ')
  shortcuts(input,box,units(balance),coins)
}
function formControls(f){
  const controls={}
  for(const p of f.Inputs||[]){
    const label=document.createElement('label'),format=p.Format
    label.textContent=(p.Name||'参数')+' · '+p.Type
    const select=['other-shard','destination','candidate','position','ticket'].includes(format)
    const input=document.createElement(select?'select':'input')
    input.dataset.param='1'
    input.required=true
    controls[format]=input
    input.placeholder=({address:'64 位十六进制地址',amount:'GCK，最多 18 位小数','public-key':'64 位十六进制公钥',proof:'128 位十六进制授权证明',shares:'解除份额'})[format]||(p.Type==='string'?'输入文本':/^(u?int)/.test(p.Type)?'输入整数':p.Type==='bool'?'true 或 false':p.Type==='[]byte'?'Base64':'输入 JSON 值')
    if(format==='address')input.pattern='[0-9a-fA-F]{64}'
    if(format==='amount'){input.inputMode='decimal';input.dataset.amount='1'}
    if(format==='other-shard'||format==='destination'){
      if(format==='destination')input.add(new Option('本片 '+currentShard,'0'))
      for(const id of shardIDs||[])if(id!==currentShard)input.add(new Option('分片 '+id,id))
      if(!input.length)input.add(new Option('暂无可用目标分片',''))
    }
    label.append(input)
    $('params').append(label)
    if(format==='amount'||format==='shares'){
      const tools=document.createElement('small')
      $('params').append(tools)
      if(format==='amount')amountTools(input,tools)
      else controls.tools=tools
    }
  }
  if(controls.position||controls.candidate)bindElection(controls)
  if(f.Quote==='GetElection.config.minSelfStake'){
    const output=document.createElement('small'),select=controls.destination,source=snapshot.shard
    $('params').append(output)
    select.onchange=async()=>{
      const value=select.value
      output.textContent='正在读取注册质押额…'
      try{
        const r=await api('bond',{contract:{Shard:Number(value)||source}})
        if(select.value===value)output.textContent='固定自质押 '+r.value+' GCK · 签名前再次核对'
      }catch{if(select.value===value)output.textContent='无法读取该片注册质押额'}
    }
    void select.onchange()
  }
}
function bindElection(c){
  const candidate=c.position||c.candidate,shard=snapshot.shard
  let revision=0
  function clear(){
    if(c.shares){c.shares.value='';c.shares.readOnly=true;c.tools.replaceChildren()}
    c.ticket?.replaceChildren(new Option('无可用票据',''))
  }
  async function position(){
    clear()
    const seq=++revision
    if(!c.position||!candidate.value)return
    try{
      const data=await api('electionOptions',{contract:{Shard:shard,Target:candidate.value}})
      if(seq!==revision||!candidate.isConnected)return
      if(c.shares){
        c.shares.readOnly=data.shares==='0'
        c.shares.dataset.max=data.shares
        c.tools.append('持有 '+data.shares+' 份 · 估值 '+data.value+' GCK ')
        if(!c.shares.readOnly)shortcuts(c.shares,c.tools,data.shares,String)
      }
      if(c.ticket&&data.tickets.length)c.ticket.replaceChildren(...data.tickets.map(t=>new Option('#'+t.number+' · '+t.value+' GCK · 解锁时隙 '+t.unlock,t.number)))
    }catch{if(seq===revision&&candidate.isConnected)show('answer','持仓读取失败，请重新选择候选人。')}
  }
  async function candidates(){
    const seq=++revision
    clear()
    candidate.replaceChildren(new Option('读取候选人…',''))
    try{
      const rows=await api('electionOptions',{contract:{Shard:Number(c.destination?.value)||shard}})
      if(seq!==revision||!candidate.isConnected)return
      const options=rows.filter(r=>c.position||!r.resigned).map(r=>new Option(r.member+' · '+r.address,r.address))
      candidate.replaceChildren(...(options.length?options:[new Option('暂无候选人','')]))
      await position()
    }catch{if(seq===revision)candidate.replaceChildren(new Option('无法读取候选人',''))}
  }
  candidate.onchange=position
  if(c.destination)c.destination.onchange=candidates
  void candidates()
}
function formValue(p,input){
  const v=input.value
  if(p.Format&&!v)throw Error('请填写或选择'+p.Name)
  if(p.Format==='address'){
    if(!hex64.test(v.toLowerCase()))throw Error('地址应为 64 位十六进制字符')
    return v.toLowerCase()
  }
  if(p.Format==='amount')return coins(String(units(v)))
  if(p.Format==='shares'&&(!/^[1-9]\d*$/.test(v)||!input.dataset.max||BigInt(v)>BigInt(input.dataset.max)))throw Error('解除份额应为持仓范围内的正整数')
  if(p.Format==='other-shard'&&(!shardIDs?.includes(v)||v===currentShard))throw Error('请选择可用的其他分片')
  return param(p.Type,v)
}

function fields(){
  const f=snapshot.methods[$('method').selectedIndex]
  $('params').replaceChildren()
  show('answer','')
  $('limit').hidden=f.View||!!snapshot.native
  if(f.Disabled){
    $('execute').hidden=true
    show('answer',f.Disabled)
    return
  }
  if(snapshot.native&&f.Action==='publish'){
    mode('PUBLISH')
    return
  }
  $('gas').readOnly=!!snapshot.native
  if(snapshot.native)$('gas').value=String(f.Gas)
  $('allowance').value=''
  show('runMethod',f.View?'读取结果':snapshot.write?'下一步 · 核对合约交易':'当前分片未启用合约写入')
  $('execute').hidden=!f.View&&!snapshot.write
  if($('execute').hidden)show('answer','当前开发网未启用该分片的合约写入。')
  if(snapshot.native&&!f.View&&!$('execute').hidden)show('answer',f.Hint||'本金根据方法参数自动计算，签名前请核对最大扣款。')
  formControls(f)
}
// Keep the selected method and arguments. Only the read anchor may change.
const contractReads=latestRequest()
async function latestContract(current,signal){
  const info=await api('inspect',{contract:{Shard:current.shard,Target:current.target}},{signal})
  if(signal.aborted||snapshot!==current)return
  if(info.status!=='Active'||!info.at||info.hash!==current.hash){
    throw Error('合约状态或接口已变化，请重新导入合约。')
  }
  current.at=info.at
  show('contractState','已激活 · 状态已更新')
  return info.at
}
async function refreshWrittenContract(id,shard,receipt){
  const current=snapshot
  if(!current||current.native||current.shard!==shard||receipt.status!=='success')return
  const target=receipt.contract?.replace(/^contract_/,'')
  if(target?target!==current.target:current.writeID!==id)return
  const signal=contractReads.begin()
  show('answer','')
  show('contractState','写入成功，正在更新状态…')
  try{
    await latestContract(current,signal)
  }catch{
    if(!signal.aborted&&snapshot===current)show('contractState','写入成功，状态刷新失败。下次读取将重试。')
  }
}
async function loadContract(){
  const method=requestedMethod
  requestedMethod=''
  resetForm()
  const target=$('target').value.trim().toLowerCase().replace(/^contract_/,'')
  const shard=executionShard()
  if(!hex64.test(target))throw Error('请检查合约地址')
  const info=await api('inspect',{contract:{Shard:shard,Target:target}})
  snapshot={...info,shard,target}
  show('contractSource',info.source||'该合约没有公开源码。')
  $('sourceDetails').hidden=!!info.native
  $('sourceDetails').open=!info.native
  if($('gas').readOnly)$('gas').value='3000000'
  $('gas').readOnly=false
  $('loaded').hidden=false
  $('contractLink').href='#explorer/contracts?shard='+shard+'&address='+target
  show('contractState',info.status==='Active'?'已激活':info.status)
  $('methods').hidden=!info.methods?.length
  if(!info.methods?.length)return '已读取合约，当前没有可调用的方法。'
  $('method').replaceChildren(...info.methods.map(f=>new Option((f.View?'读取 · ':'写入 · ')+f.Name+(f.Disabled?' · '+f.Disabled:''))))
  if(method){
    const idx=info.methods.findIndex(f=>f.Name===method)
    if(idx<0){resetForm();throw Error('合约未提供指定的方法')}
    $('method').selectedIndex=idx
  }
  fields()
  return '接口已加载，请选择方法。'
}
function param(type,v){
  if(type==='string'||type==='[]byte')return v
  if(/^u?int\d*$/.test(type)&&/^-?\d+$/.test(v))return v
  return JSON.parse(v,(_,n)=>{
    if(typeof n==='number'&&!Number.isSafeInteger(n))throw Error('大整数请加双引号')
    return n
  })
}
async function runMethod(){
  const q={Op:$('mode').value,Shard:executionShard(),Gas:positive('gas')}
  if(q.Op==='CALL'){
    if(!snapshot||snapshot.shard!==q.Shard)throw Error('请重新导入合约')
    const f=snapshot.methods[$('method').selectedIndex]
    q.Target=snapshot.target
    q.Method=f.Name
    q.ABIHash=snapshot.hash
    q.Params=Array.from($('params').querySelectorAll('[data-param]'),(input,i)=>formValue(f.Inputs[i],input))
    if(f.View){
      const current=snapshot, signal=contractReads.begin()
      show('answer','')
      if(current.native){
        const params=new URLSearchParams({shard:q.Shard,address:q.Target,method:q.Method})
        if(q.Params.length)params.set('arg',q.Params[0])
        const res=await fetch('/explorer/contracts?'+params,{signal,cache:'no-store'})
        const {Data}=await res.json()
        if(signal.aborted||snapshot!==current)return
        if(!res.ok||Data.Shard!==String(q.Shard)||Data.Native?.Address!==q.Target||Data.Method!==q.Method||!Data.At)throw Error(Data.Error||'系统查询失败')
        show('answer',(Data.Display||Data.Result)+'\n锚点 '+Data.At)
        return '读取完成，未发起交易。'
      }
      const at=await latestContract(current,signal)
      if(!at)return '合约状态已变化，请重新读取。'
      const r=await api('view',{contract:{...q,At:at}},{signal})
      if(signal.aborted||snapshot!==current||r.at!==at)throw Error('合约状态已变化，请重新读取。')
      show('answer',JSON.stringify(r.value,null,2)+'\n锚点 '+r.at)
      return '读取完成，未发起交易。'
    }
    if(f.Disabled){
    $('execute').hidden=true
    show('answer',f.Disabled)
    return
  }
  if(snapshot.native&&f.Action==='transfer'){
      panel('send')
      $('to').value=q.Params[0]
      $('amount').value=q.Params[1]
      return '请核对收款地址和金额后准备转账。'
    }
    q.Allowance=$('allowance').value.trim()||'0'
  }else if(q.Op==='PUBLISH'){
    q.Source=$('source').value
    if(!q.Source.trim())throw Error('请先上传或粘贴源码')
  }
  $('contract').value=JSON.stringify(q)
  return previewContract()
}
function handoff(){
  const [path,query]=location.hash.split('?')
  const send=path.match(/^#send\/([a-f0-9]{64})$/i)
  const call=path.match(/^#contract\/([1-9]\d*)\/([a-f0-9]{64})$/i)
  const example=path==='#publish/example'
  const publish=path==='#publish/source'||example
  const transfer=path==='#transfer'
  if(!send&&!call&&!publish&&!transfer)return
  const ids=new URLSearchParams(query).getAll('shard')
  const id=call?.[1]??ids[0]??currentShard
  if(ids.length>1||location.hash.split('?').length>2||(ids.length&&ids[0]!==id)||!validShard(id)){
    show('status','无效的分片链接')
    return
  }
  if(!token){
    show('hint',publish?'请先创建或打开钱包，继续部署合约。首次使用请先领币。':'请先连接钱包，继续处理浏览器中的请求。')
    return
  }
  if(pending||busy){show('status','请先处理当前交易，再从浏览器打开。');return}
  selectShard(id,true)
  if(publish){
    panel('contract')
    mode('PUBLISH')
    if(example)$('fillExample').click()
    else $('source').focus()
  }else if(send||transfer){
    panel('send')
    $('to').value=send?send[1].toLowerCase():''
    $('amount').value=''
    $('amount').focus()
  }else openContract(Number(id),call[2].toLowerCase(),new URLSearchParams(query).get('method')||'')
}
if(browser){
  action('estimate',async()=>{
    show('estimateResult','')
    const Source=$('source').value,Shard=executionShard()
    const result=await api('estimate',{contract:{Shard,Source,Op:'PUBLISH'}})
    if(Source!==$('source').value||Shard!==executionShard())throw Error('源码或分片已变更，请重新估算')
    $('gas').value=result.gas
    show('estimateResult','语法检查通过 · '+result.bytes+' 字节 · Gas '+result.gas+' · 预计费用上限 '+result.fee+' GCK')
    return '已填入预计 Gas。实际费用以签名前的报价为准，编译结果以上链后为准。'
  })
  action('fillExample',async()=>{
    if($('source').value.trim())return '已保留当前源码。如需填入示例，请先清空编辑框。'
    const res=await fetch('/counter.contract')
    if(!res.ok)throw Error('示例加载失败，请重试')
    const text=await res.text()
    if(!text.startsWith('package contract'))throw Error('示例内容无效')
    $('sourceFile').value=''
    $('source').value=text
    return '已填入计数器示例。发布后等待激活，调用 Count 读取，调用 Incr 增加计数。'
  })
  action('loadContract',loadContract)
  action('runMethod',runMethod)
  $('method').onchange=fields
  $('mode').onchange=()=>mode($('mode').value)
  $('target').oninput=resetForm
  $('workspace').oninput=()=>{const f=snapshot?.methods?.[$('method').selectedIndex];show('answer',f?.Disabled||f?.Hint||'');if(pending)invalidate().then(stage)}
  $('source').oninput=()=>{show('estimateResult','');$('sourceFile').value=''}
  $('sourceFile').onchange=async()=>{
    show('estimateResult','')
    const file=$('sourceFile').files[0]
    if(!file)return
    $('source').value=''
    if(file.size>2097152){show('status','文件过大');return}
    const text=await file.text()
    if(file===$('sourceFile').files[0]&&!pending)$('source').value=text
  }
}

async function lookup(id,shard,auto=false){
  const signal=receipts.begin()
  if(!/^[0-9a-f]{64}$/i.test(id))throw Error('请输入完整的 64 位交易 ID')

  if(browser){
    $('receiptContract').hidden=true
    $('detailLink').href='#explorer/tx/'+id+'?shard='+shard
    $('detailLink').hidden=false
  }
  for(let n=0;n<(auto?30:1);n++){
    if(auto)await new Promise(resolve=>setTimeout(resolve,2000))
    if(signal.aborted)return
    let r
    try{r=await api('receipt',{id,shard},{signal})}
    catch(e){
      if(signal.aborted)return
      if(auto&&n<29)continue
      show('result','暂时查不到回执，请稍后再查。')
      if(!auto)throw Error('请核对交易 ID，刚提交的交易可能还在等待打包。')
      return
    }
    if(signal.aborted)return
    if(r.receipt){
      const a=r.receipt
      if(!r.localDeploy&&!r.systemContract&&a.status==='success'&&/^contract_[0-9a-f]{64}$/.test(a.contract)){
        const target=a.contract.slice(9)
        $('receiptContract').hidden=false
        show('receiptContract','打开合约')
        $('receiptContract').onclick=()=>openContract(shard,target)
      }
      const address=a.contract&&!r.systemContract?'\n合约地址\n'+a.contract:''
      show('result',(a.status==='success'?'执行成功':'执行状态 · '+a.status)+'\n手续费  '+coins(a.fee)+' GCK'+address)
      if(token)await Promise.all([
        refresh().catch(()=>{if(!signal.aborted)show('balance','—')}),
        refreshWrittenContract(id,shard,a)
      ])
      return
    }
    show('result','等待链上确认，请稍后再查。')
  }
}
if(browser){
  for(const t of tabs)$(t+'Tab').onclick=()=>{
    panel(t)
    if(t==='fund'&&token)void refresh().catch(()=>show('network','余额暂不可用，请刷新'))
  }
  $('refreshLibrary').onclick=()=>renderLibrary()
  $('tx').oninput=$('receiptShard').oninput=clearReceipt
  action('copy',async()=>{await navigator.clipboard.writeText($('address').textContent);return '已复制收款地址'})
}

// Keep the wallet mounted while switching between public pages.
if(browser){
  const chain=$('chain'), root=chain.attachShadow({mode:'open'})
  const style=document.createElement('style')
  style.textContent=`
    a{color:var(--blue);font-weight:600;text-decoration:none}a:hover{text-decoration:underline}
    section,form{display:flex;gap:12px;flex-wrap:wrap;margin:18px 0;align-items:center}
    article,section div{background:white;border:1px solid var(--line);padding:18px;border-radius:16px;margin:9px 0}
    section div{flex:1;min-width:80px;margin:0}
    b{display:block;font-size:22px}h1{font-size:26px}h2{margin-top:28px;font-size:20px}
    p,small,dt{color:var(--muted)}dd{margin:0 0 12px}pre{white-space:pre-wrap}
    input,button,.wallet{box-sizing:border-box;font:inherit;padding:12px 16px;border-radius:12px;border:1px solid var(--line)}
    input{flex:1;min-width:140px;max-width:100%}label{max-width:100%}label input{margin-left:6px;width:8em}
    button,.wallet{cursor:pointer;background:var(--blue);color:white;font-weight:600}
    .wallet{display:inline-block;margin-top:12px}button:hover,.wallet:hover{background:#103b40}
    summary{cursor:pointer;margin-top:18px;font-weight:600;color:var(--blue)}li{margin:12px 0}ol{padding-left:22px}
    article a{display:inline-block;margin:4px 0}article code{font-size:14px}article p{color:var(--ink)}
    article a.wallet{margin:4px 0}article a.wallet+a.wallet{background:white;color:var(--blue)}
    output{color:var(--blue)}[role=alert]{color:#963b29}
  `
  const pages=latestRequest()
  function message(text){
    const p=document.createElement('p')
    p.setAttribute('role','status')
    p.textContent=text
    root.replaceChildren(style,p)
  }
  async function loadPage(path,body){
    const signal=pages.begin()
    message('正在读取链上数据…')
    try{
      const res=await fetch('/explorer'+path,{method:body?'POST':'GET',body,signal})
      const text=await res.text()
      if(signal.aborted)return
      root.replaceChildren(style,renderExplorer(text,path))
      document.title=root.querySelector('h1').textContent+' · GCK Explorer'
    }catch{
      if(signal.aborted)return
      message('暂时无法读取区块浏览器，请检查服务后重试。')
      const retry=document.createElement('button')
      retry.textContent='重新加载'
      retry.onclick=()=>loadPage(path)
      root.append(retry)
    }
  }
  root.addEventListener('click',event=>{
    const a=event.target.closest('a')
    if(a&&a.getAttribute('href')===location.hash){event.preventDefault();route()}
  })
  root.addEventListener('submit',event=>{
    event.preventDefault()
    const form=event.target, path=form.getAttribute('action')
    if(!/^\/(search|contracts)(\?|$)/.test(path))return
    const params=new URLSearchParams(new FormData(form))
    if(form.getAttribute('method')==='post')return loadPage(path,params)
    const hash='#explorer'+path+'?'+params
    if(location.hash===hash)route()
    else location.hash=hash
  })
  function route(){
    pages.cancel()
    const hash=location.hash
    const help=hash.split('?')[0]==='#help'
    const wallet=/^#(wallet(?:$|\?)|transfer(?:$|\?)|send\/|contract\/|publish\/)/.test(hash)
    let path=hash.startsWith('#explorer/')?hash.slice(9):'/'
    if(!wallet||hash.startsWith('#wallet')||!token){
      const params=new URLSearchParams(hash.split('?')[1])
      const id=hash.match(/^#contract\/([1-9]\d*)\//)?.[1]??params.get('shard')??currentShard
      if(!params.has('shard')&&id!=='1'&&!wallet&&!help)path+=(path.includes('?')?'&':'?')+'shard='+id
      if(validShard(id)&&params.getAll('shard').length<=1){
        if(!busy&&!pending)selectShard(id)
        else {
          // Public browsing must not retarget a prepared or in-flight payment.
          navigation()
          if(wallet)history.replaceState(null,'',$('walletNav').hash)
          else publicLinks(id)
          displayedShard=wallet?currentShard:id
          renderShards()
        }
      }
    }
    const active=help?'helpNav':wallet?'walletNav':path.startsWith('/contracts')?'contractsNav':'overviewNav'
    for(const id of ['overviewNav','contractsNav','walletNav','helpNav']){
      if(id===active)$(id).setAttribute('aria-current','page')
      else $(id).removeAttribute('aria-current')
    }
    chain.hidden=wallet||help
    $('help').hidden=!help
    $('wallet').hidden=!wallet
    document.title=wallet?'钱包 · GCK Explorer':'GCK Explorer · 本地测试网'
    if(!shardIDs)refreshList()
    if(help)document.title='帮助 · GCK Explorer'
    else if(wallet)handoff()
    else loadPage(path)
    window.scrollTo(0,0)
  }
  function refreshList(){
    if(!document.hidden)void loadShards()
  }
  document.addEventListener('visibilitychange',refreshList)
  setInterval(refreshList,15000)
  window.addEventListener('hashchange',route)
  route()
}
