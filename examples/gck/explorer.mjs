// All markup and routes are local. Explorer supplies values, never DOM or URLs.
function el(tag,...children){
  const node=document.createElement(tag)
  node.append(...children)
  return node
}
function link(href,label){
  const a=el('a',label)
  a.href=href
  return a
}
function wallet(path,label){
  const a=link('#'+path,label)
  a.className='wallet'
  return a
}
function input(name,value='',type='text',placeholder=''){
  return Object.assign(el('input'),{name,value,type,placeholder,required:true})
}
function form(action,...children){
  const f=el('form',...children)
  f.setAttribute('action',action)
  return f
}
const hash=value=>{
  if(!/^[a-f0-9]{64}$/i.test(value))throw Error('Invalid ID')
  return value
}
function detail(kind,id,shard,label=id){
  return link('#explorer/'+kind+'/'+hash(id)+'?shard='+shard,label)
}
function chain(root,p){
  const {Shard:s,Tx:t,Block:b}=p
  root.append(form('/search',input('shard',s,'hidden'),input('q','','text','高度、区块哈希、交易 ID 或地址'),el('button','搜索')),el('h1',p.Title))
  if(p.Error)return root.append(el('p',p.Error))
  if(t){
    const dl=el('dl')
    for(const [name,value] of [['交易 ID',t.ID],['签名类型',t.Signature],['发送方',detail('address',t.From,s)],['接收方',t.To?detail('address',t.To,s):'未知'],['金额',t.Amount],['手续费',t.Fee],['执行状态',t.Status],['最终性','未知']]){
      dl.append(el('dt',name),el('dd',value))
    }
    root.append(el('article',dl))
  }
  if(b){
    root.append(el('article','分片 '+s+' · 高度 ',detail('block',b.ID,s,'#'+b.Height),' · 出块人（委员会索引）'+b.Producer+' · '+b.TxCount+' 笔交易',el('br'),el('code',b.ID)))
    if(!t)root.append(el('h2','区块交易'))
  }else{
    const metric=(name,value)=>el('div',name,el('b',value))
    root.append(el('section',metric('最新高度',p.Head),metric('最终高度','未知'),metric('分片',s)))
    if(p.Address){
      root.append(el('article',p.Address,el('b','余额 '+p.Balance+'　Nonce '+p.Nonce),wallet('send/'+hash(p.Address)+'?shard='+s,'向该地址转账 →')),el('small','按地址查询。全零结果不能证明账户存在。'))
    }else{
      root.append(el('h2','近期区块'))
      for(const row of p.Blocks??[])root.append(el('article',detail('block',row.ID,s,'#'+row.Height+'　'+row.ID),'　'+row.TxCount+' 笔'))
    }
    root.append(el('h2','近期交易'),el('small','回查高度 '+p.Low+' 至 '+p.Head+'，最多 '+(p.Address?4096:512)+' 块。'+(p.Partial?'读取中断，仅显示部分结果。':'')))
  }
  if(!t){
    for(const row of p.Txs??[])root.append(el('article','#'+row.Height+'　',detail('tx',row.ID,s),'　金额 '+row.Amount))
    if(!p.Txs?.length)root.append(el('p','范围内没有匹配交易'))
  }
  root.append(el('p','1 GCK = 10¹⁸ 最小单位。仅解析本分片普通转账的接收方与金额。网关未提供可核验的最终性证据。'))
}
function catalog(root,c,s){
  const page=(n,label)=>link('#explorer/contracts?page='+encodeURIComponent(n)+'&shard='+s,label)
  root.append(el('p','分片 '+s+' · 已收录 '+c.Total+' 条 · 高度 #'+c.Height+'　',page(c.Page,'刷新列表 ↻')))
  if(c.Partial)root.append(el('p','当前只覆盖 #'+c.Low+' 至 #'+c.Height+'。刷新可继续读取更早的记录，缺失回执或区块也会中断回查。'))
  for(const row of c.Rows??[]){
    const addr=hash(row.Address)
    const item=el('article',el('small',row.Kind+' · '+row.State+(row.Due?' · 结算高度 #'+row.Due:'')+' · 发布高度 #'+row.Height),el('p',link('#explorer/contracts?shard='+s+'&address='+addr,'contract_'+addr)))
    item.append(link('#explorer/contracts?shard='+s+'&address='+addr,'查看源码与只读方法'))
    if(row.Callable)item.append(wallet('contract/'+s+'/'+addr,'在钱包中调用'))
    item.append('　',detail('tx',row.ID,s,'部署交易'),'　',detail('address',row.Publisher,s,'发布账户'))
    root.append(item)
  }
  if(!c.Rows?.length&&!c.Partial)root.append(el('article','还没有成功的部署记录。发布示例后，可在这里跟踪激活状态。'))
  if(c.Prev)root.append(page(c.Prev,'上一页'))
  if(c.Prev||c.Next)root.append('　第 '+c.Page+' 页　')
  if(c.Next)root.append(page(c.Next,'下一页'))
}
function contracts(root,p){
  const {Shard:s,Contract:c}=p
  if(p.Index){
    const intro=document.getElementById('contractGuide').content.cloneNode(true)
    for(const a of intro.querySelectorAll('a'))a.setAttribute('href',a.getAttribute('href')+'?shard='+s)
    root.append(el('h1',p.Title),intro)
  }else root.append(link('#explorer/contracts?shard='+s,'← 返回合约列表'),el('h1',p.Native?'系统合约详情':'源码合约详情'))
  root.append(form('/contracts',input('shard',s,'hidden'),input('address',p.Address,'text','合约地址，支持 contract_ 前缀'),el('button',p.Index?'查找合约':'查看最新状态')))
  if(p.Error){
    const error=el('article',p.Error)
    error.setAttribute('role','alert')
    root.append(error)
  }
  if(p.Catalog)catalog(root,p.Catalog,s)
  if(p.Systems?.length){
    root.append(el('h2','系统合约 · '+p.Systems.length),el('p','节点内置，方法可用性取决于分片配置和调用权限。'))
    for(const item of p.Systems){
      const url='#explorer/contracts?shard='+s+'&address='+hash(item.Address)
      root.append(el('article',link(url,item.Name),' · '+item.Scope,el('br'),el('code','contract_'+item.Address)))
    }
  }
  if(p.Native){
    const n=p.Native
    const card=el('article',el('b',n.Name),n.Scope,el('p',el('code','contract_'+hash(n.Address))),'节点内置，无链上源码。')
    if(/^(system|account)\/[a-z_]+\.go$/.test(n.File))card.append(link('https://github.com/lengzhao/GoChainKit/blob/main/model/'+n.File,'查看 Go 实现（main）'))
    const download=link('/explorer/contracts?shard='+s+'&address='+hash(n.Address)+'&download=abi','下载 ABI')
    download.download=''
    card.append(' · ',download)
    root.append(card)
    if(p.Result)root.append(el('article',el('b',p.Method+' 返回值'),el('pre',p.Display||p.Result),...(p.Display?[el('details',el('summary','原始数据'),el('pre',p.Result))]:[]),el('small','区块锚点 '+p.At)))
    root.append(el('h2','注册方法'),el('small','只读调用无需签名。金额按 GCK 展示，原始金额为最小单位。'))
    for(const m of n.Methods){
      const row=el('article',el('b',m.Name+' · '+m.Kind))
      if(m.Disabled&&(!m.Governor||m.Governor!==document.getElementById('address')?.textContent)){
 row.append(Object.assign(el('button',m.Disabled),{disabled:true}))
 }else if(m.Read){
        const f=form('/contracts',input('shard',s,'hidden'),input('address',hash(n.Address),'hidden'),input('method',m.Name,'hidden'))
        if(m.Param)f.append(el('label',m.Param,input('arg','','text',m.Name==='GetShard'?'正整数':'64 位十六进制地址')))
        f.append(el('button','调用 '+m.Name))
        row.append(f)
      }else if(m.Action==='transfer')row.append(wallet('transfer?shard='+s,'在钱包中转账 →'))
      else if(m.Action==='publish')row.append(wallet('publish/source?shard='+s,'在钱包中发布源码 →'))
      else if(m.Action==='call')row.append(wallet('contract/'+s+'/'+hash(n.Address)+'?method='+encodeURIComponent(m.Name),'在钱包中调用 '+m.Name+' →'))
      else row.append(el('small','仅供内部调用'))
      root.append(row)
    }
    return
  }
  if(!c)return
  root.append(el('article',el('b','分片 '+s+' · '+c.status),'高度 '+p.Height+' · 发布 '+c.published+' · 窗口 '+c.window+' · 结算 '+c.due+' · 状态码 '+c.code,el('p','锚点 ',el('code',p.At)),'源码哈希 '+c.sourceHash),Object.assign(el('details',el('summary','合约源码'),el('article',el('pre',p.Source))),{open:true}))
  if(!p.HasABI)return
  const path='/contracts?address='+hash(p.Address)+'&shard='+s+'&at='+hash(p.At)
  const abi=link('/explorer'+path+'&download=abi','下载 ABI')
  abi.download=''
  root.append(wallet('contract/'+s+'/'+p.Address,'在钱包中调用最新合约 →'),'　',abi,el('h2','只读调用'))
  for(const method of p.Views??[]){
    const f=form(path,input('method',method.Name,'hidden'))
    f.method='post'
    for(const arg of method.Inputs??[])f.append(el('label',arg.Name+' ('+arg.Type+')',input('param','','text','JSON 值')))
    f.append(el('button','调用 '+method.Name))
    root.append(el('article',el('b',method.Name),f))
  }
  if(!p.Views?.length)root.append('无只读方法')
  if(p.Result)root.append(el('article',el('output',p.Method+' 返回值 ',el('code',p.Result))))
}
export function renderExplorer(text,path){
  // Preserve uint64 heights when the browser supports JSON source contexts.
  const {Version,Kind,Data:p}=JSON.parse(text,(_,v,ctx)=>{
    if(typeof v!=='number'||Number.isSafeInteger(v))return v
    if(!ctx?.source)throw Error('Invalid integer')
    return ctx.source
  })
  const url=new URL(path,location.origin)
  const isContract=url.pathname==='/contracts'
  if(Version!==2||Kind!==(isContract?'contracts':'page')||!p.Title||p.Shard!==(url.searchParams.get('shard')??'1')||!/^[1-9]\d*$/.test(p.Shard))throw Error('Unexpected Explorer response')
  const root=document.createDocumentFragment()
  if(isContract)contracts(root,p)
  else chain(root,p)
  return root
}
