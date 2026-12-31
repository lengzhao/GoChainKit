package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The browser exercises the embedded page. Authentication and HTTP responses
// are synthetic, so no wallet, chain or native payment credential is needed.
func TestChromeContractCancel(t *testing.T) {
	runChromePage(t, "PASS contract cancel and edit", `
token="test"
$('home').hidden=false
const calls=[]
let shows=0
const value="1.000000000000000001"
const payeeName="Write@"+"ab".repeat(32)
const input={Op:"CALL",Method:"Write",Target:"ab".repeat(32)}
for(const bad of ["CALL deadbeef Write "+input.Target,"Other@"+input.Target,"Write@"+"ac".repeat(32)]){
 if(matchesContractPayee(input,bad,bad))throw Error("wrong call accepted")
}
if(matchesContractPayee({Op:"DEPLOY"},"Deploy "+input.Target,"Args SHA256 "+"cd".repeat(32)))throw Error("wrong digest accepted")
const review=payeeName+"\nMax debit "+value+" GCK\nParameters [42]"
globalThis.fetch=async path=>{
 calls.push(path)
 return Response.json({id:"test",review,payment:{payeeName,total:{currency:"GCK",value},challenge:"AQ",credentialIds:["Ag"]}})
}
globalThis.PaymentRequest=class{
 async show(){shows++;throw new DOMException("cancel","AbortError")}
}
$('contract').value=JSON.stringify({Op:"CALL",Shard:1,Gas:123,Method:"Write",Target:"ab".repeat(32)})
await $('previewContract').onclick()
if($('summary').textContent!==review)throw Error("review")
await $('confirm').onclick()
if(!$('confirm').disabled||!$('status').textContent.includes("已取消"))throw Error("abort")
await $('previewContract').onclick()
$('contract').value+=" "
await $('confirm').onclick()
if(shows===1&&calls.join()==="/prepare,/cancel,/prepare,/cancel"&&!$('summary').textContent)
 document.title="PASS contract cancel and edit"
`)
}

func TestChromeReceiptShard(t *testing.T) {
	runChromePage(t, "PASS receipt shard", `
token="test"
const id="ab".repeat(32), seen=[]
const success={receipt:{status:"success",fee:"1"}}
const edit=(field,value)=>{
 $(field).value=value
 $(field).dispatchEvent(new Event("input"))
 if($("result").textContent||!$("detailLink").hidden)throw Error("stale display")
}
globalThis.setTimeout=fn=>queueMicrotask(fn)
let release, started
const inFlight=new Promise(resolve=>started=resolve)
globalThis.fetch=async (path,opts)=>{
 if(path==="/balance")return Response.json({shard:1,balance:"1"})
 const q=JSON.parse(opts.body)
 seen.push([q.id,q.shard])
 if(seen.length===1){
   $("receiptShard").value="3"
   return Response.json({status:"pending"})
 }
 if(seen.length===2){
   started()
   return new Promise(resolve=>release=()=>resolve(Response.json(success)))
 }
 return Response.json({receipt:{status:"revert",fee:"2"}})
}
$("tx").value=id
$("receiptShard").value="2"
const old=lookup(id,2,true)
await inFlight
edit("receiptShard","4")
await $("receipt").onclick()
const current=$("result").textContent
release()
await old
if(!current.includes("revert")||$("result").textContent!==current)throw Error("late response")
edit("tx","cd".repeat(32))
for(const bad of ["","0","-1","1.5","9007199254740992"]){
 edit("receiptShard",bad)
 await $("receipt").onclick()
}
if(JSON.stringify(seen)===JSON.stringify([[id,2],[id,2],[id,4]]))document.title="PASS receipt shard"
`)
}

func runChromePage(t *testing.T, title, script string) {
	t.Helper()
	runChromeRoute(t, title, script, "/#wallet")
}
func runChromeRoute(t *testing.T, title, script, route string) {
	t.Helper()
	chrome := os.Getenv("GCK_TEST_CHROME")
	if chrome == "" {
		t.Skip("set GCK_TEST_CHROME to Chrome executable")
	}
	html, _ := files.ReadFile("index.html")
	app, _ := files.ReadFile("app.mjs")
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/shards" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`["1","2"]`))
			return
		}
		if r.URL.Path == "/counter.contract" {
			code, _ := files.ReadFile("counter.contract")
			w.Write(code)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/explorer/") {
			id := fmt.Sprintf("%064d", 1)
			shard := r.URL.Query().Get("shard")
			if shard == "" {
				shard = "1"
			}
			data := map[string]any{"Shard": shard, "Title": r.URL.RequestURI(), "IDs": []string{"1", "2"}, "Blocks": []any{map[string]any{"ID": id, "Height": 1, "TxCount": 17}}}
			kind := "page"
			if r.URL.Path == "/explorer/contracts" {
				kind = "contracts"
				data["Index"] = true
				data["Catalog"] = map[string]any{"Rows": []any{map[string]any{"ID": id, "Address": id, "Publisher": id, "Callable": true}}}
				if r.URL.Query().Get("address") == strings.Repeat("b", 64) {
					delete(data, "Catalog")
					data["Index"] = false
					data["Address"] = strings.Repeat("b", 64)
					data["Native"] = map[string]any{"Name": "ShardManager", "Address": data["Address"], "Methods": []any{map[string]any{"Name": "CreateShard", "Action": "call", "Kind": "写入"}}}
				} else if r.URL.Query().Get("address") == strings.Repeat("a", 64) {
					delete(data, "Catalog")
					data["Index"] = false
					data["Address"] = strings.Repeat("a", 64)
					data["Native"] = map[string]any{"Name": "Treasury", "Address": data["Address"], "Methods": []any{map[string]any{"Name": "GetSupply", "Read": true, "Kind": "只读"}}}
					if r.URL.Query().Get("method") == "GetSupply" {
						data["Method"] = "GetSupply"
						data["Result"] = "12345678901234567890"
						data["At"] = id
					}
				} else if r.URL.Query().Get("address") != "" {
					data["Index"] = false
					data["Contract"] = map[string]any{"status": "Active"}
					data["Address"] = id
					data["At"] = id
					data["Source"] = "<img src=x onerror=alert(1)>"
					data["HasABI"] = true
					data["Views"] = []any{map[string]any{"Name": "Read"}}
					data["Method"] = r.PostFormValue("method")
					if data["Method"] == "Read" {
						data["Result"] = "42"
					}
				}
			} else if strings.HasPrefix(r.URL.Path, "/explorer/block/") {
				data["Address"] = fmt.Sprintf("%064d", 2)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"Version": 2, "Kind": kind, "Data": data})
			return
		}
		if r.URL.Path == "/explorer.mjs" {
			w.Header().Set("Content-Type", "text/javascript")
			js, _ := files.ReadFile("explorer.mjs")
			w.Write(js)
			return
		}
		if r.URL.Path == "/app.mjs" {
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(app)
			fmt.Fprint(w, script)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write(html)
	}))
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, e := exec.CommandContext(ctx, chrome, "--headless=new", "--user-data-dir="+t.TempDir(), "--no-first-run", "--disable-background-networking", "--dump-dom", "--virtual-time-budget=3000", h.URL+route).Output()
	if e != nil || !strings.Contains(string(out), "<title>"+title+"</title>") {
		if exit, ok := e.(*exec.ExitError); ok {
			t.Logf("Chrome stderr: %s", exit.Stderr)
		}
		t.Fatal("Chrome check failed", title, e, string(out[:min(320, len(out))]))
	}
	t.Log(title)
}

func TestChromeWalletLinks(t *testing.T) {
	runChromePage(t, "PASS wallet links", `
token="test"
$("entry").hidden=true
$("home").hidden=false
const addr="de".repeat(32)
const seen=[]
globalThis.fetch=async(path,opts)=>{
 if(path==="/balance")return Response.json({shard:JSON.parse(opts.body).shard,balance:"0"})
 const q=JSON.parse(opts.body).contract
 seen.push(path)
 if(path==="/inspect"){
   if(q.Target!==addr||q.Shard!==2)throw Error("import")
   return Response.json({status:"Active",hash:"abc",at:"ff",write:true,methods:[
     {Name:"Read",View:true,Inputs:[]},{Name:"Write",View:false,Inputs:[{Name:"n",Type:"uint64"}]}]})
 }
 if(path==="/view")return Response.json({at:q.At,value:"18446744073709551615"})
 if(path==="/cancel")return Response.json({})
 if(path!=="/prepare")throw Error("unexpected submission")
 if(q.Op==="CALL"&&(q.Params[0]!=="18446744073709551615"||q.ABIHash!=="abc"))throw Error("lost input")
 if(q.Op==="DEPLOY"&&q.Code!=="00ff")throw Error("package")
 if(q.Op==="PUBLISH"&&q.Source!=="package contract")throw Error("source")
 const payeeName=q.Op==="CALL"?"Write@"+addr:(q.Op==="DEPLOY"?"Deploy ":"Publish ")+addr
 return Response.json({id:"id",review:payeeName+"\nMax debit 1 GCK\nArgs SHA256 "+addr+"\n",payment:{payeeName,total:{currency:"GCK",value:"1"}}})
}
history.replaceState(null,"","#send/"+addr)
handoff()
if($("to").value!==addr||$("amount").value||seen.length)throw Error("send handoff")
history.replaceState(null,"","#contract/2/"+addr)
handoff()
while(busy)await new Promise(r=>setTimeout(r,5))
await $("runMethod").onclick()
if(!$("answer").textContent.includes("18446744073709551615"))throw Error("view")
$("method").selectedIndex=1
$("method").onchange()
$("params").querySelector("input").value="18446744073709551615"
for(const op of ["CALL","PUBLISH"]){
 if(op!=="CALL")mode(op)
 if(op==="PUBLISH")$("source").value="package contract"
 await $("runMethod").onclick()
 if($("review").hidden||!$("summary").textContent.startsWith({CALL:"Write@",DEPLOY:"Deploy ",PUBLISH:"Publish "}[op]))throw Error("review")
 await $("cancel").onclick()
 if($("workspace").hidden)throw Error("back")
}
if(seen.join()==="/inspect,/inspect,/view,/prepare,/cancel,/prepare,/cancel")document.title="PASS wallet links"
`)
}

func TestChromeExplorerHome(t *testing.T) {
	runChromeRoute(t, "PASS explorer home", `
const root=$("chain").shadowRoot
const waitFor=async check=>{for(let i=0;i<100;i++){if(check())return;await new Promise(r=>setTimeout(r,10))}document.title="timeout "+location.hash+" "+root.textContent.slice(-70);throw Error("timeout")}
await waitFor(()=>root.querySelector('h1'))
if(!$("wallet").hidden||document.querySelector("iframe")||root.querySelector("header"))throw Error("home")
if(!root.textContent.includes("17 笔"))throw Error("missing block count")
root.querySelector('[name=q]').value="42"
root.querySelector("form").requestSubmit()
await waitFor(()=>root.querySelector("h1")?.textContent==="/explorer/search?shard=1&q=42")
root.querySelector('a[href^="#explorer/block/"]').click()
await waitFor(()=>root.querySelector("h1")?.textContent.startsWith("/explorer/block/"))
token="test"
root.querySelector(".wallet").click()
await waitFor(()=>!$("wallet").hidden&&$("to").value.endsWith("2"))
$("contractsNav").click()
await waitFor(()=>root.querySelector('a[href*="&address="]'))
root.querySelector('a[href*="&address="]').click()
await waitFor(()=>root.querySelector('form[method=post]'))
if(root.querySelector('img')||!root.querySelector('pre').textContent.includes('<img')||!root.querySelector('a[download]').href.includes('&download=abi'))throw Error("contract data")
root.querySelector('form[method=post]').requestSubmit()
await waitFor(()=>root.querySelector("output")?.textContent==="Read 返回值 42")
$("walletNav").click()
await waitFor(()=>!$("wallet").hidden)
$("amount").value="12"
$("overviewNav").click()
await waitFor(()=>$("wallet").hidden)
$("walletNav").click()
await waitFor(()=>!$("wallet").hidden)
if($("amount").value==="12"&&$("walletNav").getAttribute("aria-current")==="page")document.title="PASS explorer home"
`, "/")
}

func TestChromeGuide(t *testing.T) {
	runChromeRoute(t, "PASS guide", `
const root=$("chain").shadowRoot
const until=async check=>{for(let i=0;i<160;i++){if(check())return;await new Promise(r=>setTimeout(r,10))}throw Error("timeout")}
await until(()=>root.querySelector("details li"))
if(root.querySelector('a[href*="#deploy/package"]'))throw Error("package")
root.querySelector('a[href="#publish/example?shard=1"]').click()
await until(()=>!$("wallet").hidden)
if($("source").value||!location.hash.startsWith("#publish"))throw Error("locked")
token="test"
$("entry").hidden=true
$("home").hidden=false
handoff()
await until(()=>$("source").value.includes("func Incr")&&!busy)
if($("mode").value!=="PUBLISH"||$("source").value.indexOf("//vm:view")<0||pending)throw Error("example")
$("source").value="draft"
await $("fillExample").onclick()
if($("source").value!=="draft")throw Error("draft")
if(!pending&&$("mode").value==="PUBLISH")document.title="PASS guide"
`, "/#explorer/contracts")
}

func TestChromeReceiptLayout(t *testing.T) {
	runChromePage(t, "PASS receipt layout", `
token="test"
$("entry").hidden=true
$("home").hidden=false
panel("tx")
const addr="contract_"+"ef".repeat(32)
globalThis.fetch=async path=>Response.json(path==="/balance"?{shard:1,balance:"9999999999999999998395",nonce:1,at:"ff".repeat(32)}:{receipt:{status:"success",fee:"1605",contract:addr}})
$("tx").value="ab".repeat(32)
await $("receipt").onclick()
for(const width of [960,700,320]){
 $("wallet").style.width=width+"px"
 const box=$("result").getBoundingClientRect()
 if(box.top<=$("receipt").getBoundingClientRect().bottom||box.bottom>=$("receiptContract").getBoundingClientRect().top||$("result").scrollWidth>$("result").clientWidth)throw Error("overlap")
}
if($("balance").textContent==="10000.00"&&$("result").textContent.includes("0.000000000000001605 GCK")&&$("result").textContent.includes(addr))document.title="PASS receipt layout"
`)
}

func TestChromeTransferShardEdit(t *testing.T) {
	runChromePage(t, "PASS transfer shard edit", `
while(loadingShards)await new Promise(resolve=>setTimeout(resolve,10))
token='test'
const calls=[]
globalThis.fetch=async (path,opts)=>{
 const q=JSON.parse(opts.body)
 if(path==='/balance')return Response.json({shard:q.shard,balance:'0'})
 calls.push(path)
 if(path==='/cancel')return Response.json({})
 if(q.shard!==2)throw Error('wrong shard')
 return Response.json({shard:2,id:'pay/test',payment:{payeeName:q.to,total:{currency:'GCK',value:q.amount}},chain:'ab',nonce:'1',fee:'2'})
}
$('to').value='ab'.repeat(32)
$('amount').value='1'
$('payShard').value='2'
await $('payShard').oninput()
$('amount').value='1'
await $('prepare').onclick()
if(!$('summary').textContent.includes('执行片 2')||$('review').hidden)throw Error('preview')
$('payShard').value='1'
await $('payShard').oninput()
if($('review').hidden&&!$('edit').hidden&&$('confirm').disabled&&calls.join()==='/prepare,/cancel')
 document.title='PASS transfer shard edit'
`)
}

func TestChromeExplorerShardSwitch(t *testing.T) {
	runChromeRoute(t, "PASS switch", `
const root=$("chain").shadowRoot
const waitFor=async check=>{for(let i=0;i<100;i++){if(check())return;await new Promise(r=>setTimeout(r,10))}throw Error("timeout")}
await waitFor(()=>root.querySelector("h1"))
if($("payShard").value!=="2"||$("contractsNav").hash!=="#explorer/contracts?shard=2")throw Error("deep link")
token="test"
const id="dc".repeat(32)
$("address").textContent=id
$("tx").value=id
let balanceDone,receiptDone,oldSignal,receiptSignal
const original=globalThis.fetch
globalThis.fetch=(url,opts)=>{
 if(url==="/balance"){
  if(balanceDone)return Response.json({balance:"1000000000000000000",shard:JSON.parse(opts.body).shard})
  oldSignal=opts.signal
  return new Promise(resolve=>balanceDone=resolve)
 }
 if(url==="/receipt"){receiptSignal=opts.signal;return new Promise(resolve=>receiptDone=resolve)}
 return original(url,opts)
}
const oldBalance=refresh(),oldReceipt=lookup(id,2)
if(oldSignal.aborted||receiptSignal.aborted)throw Error("independent reads cancelled each other")
if($("detailLink").hash!=="#explorer/tx/"+id+"?shard=2"||$("detailLink").hidden)throw Error("receipt link")
$("payShard").value="1"
$("payShard").dispatchEvent(new Event("input"))
await waitFor(()=>$("payShard").value==="1")
if(!oldSignal.aborted||!receiptSignal.aborted)throw Error("stale request not aborted")
if($("tx").value||!$("detailLink").hidden||$("receiptShard").value!=="1")throw Error("stale receipt")
location.hash="#send/"+id+"?shard=2"
await waitFor(()=>$("to").value===id)
balanceDone(Response.json({balance:"999",shard:2}))
receiptDone(Response.json({receipt:{status:"success",fee:"1"}}))
await Promise.all([oldBalance,oldReceipt])
if($("result").textContent|| $("balance").textContent!==balanceText("1000000000000000000")||$("amount").value||$("historyLink").hash!=="#explorer/address/"+id+"?shard=2")throw Error("stale response")
location.hash="#publish/source?shard=2"
await waitFor(()=>$("mode").value==="PUBLISH"&&location.hash==="#wallet?shard=2")
if(executionShard()===2&&$("payShard").value==="2")document.title="PASS switch"
`, "/#explorer/?shard=2")
}

func TestChromeShardBoundPreview(t *testing.T) {
	runChromeRoute(t, "PASS bound preview", `
const root=$("chain").shadowRoot
const wait=async fn=>{for(let n=0;n<100;n++){if(fn())return;await new Promise(r=>setTimeout(r,10))}throw Error("timeout")}
token="test"
pending={id:"ready",shard:2}
location.hash="#explorer/?shard=1"
await wait(()=>root.querySelector("h1")?.textContent==="/explorer/?shard=1")
if(executionShard()!==2||pending.shard!==2||$("walletNav").hash!=="#wallet?shard=2")throw Error("retargeted payment")
$("walletNav").click()
await wait(()=>!$("wallet").hidden)
if(pending.id!=="ready"||executionShard()!==2)throw Error("lost payment")
pending=null
const original=globalThis.fetch
let late,signal
globalThis.fetch=(path,opts)=>{
 if(path==="/explorer/block/"+"aa".repeat(32)+"?shard=2"){
   signal=opts.signal
   return new Promise(resolve=>late=resolve)
 }
 return original(path,opts)
}
location.hash="#explorer/block/"+"aa".repeat(32)+"?shard=2"
await wait(()=>late)
location.hash="#explorer/contracts?shard=2"
await wait(()=>root.querySelector("h1")?.textContent==="/explorer/contracts?shard=2")
if(!signal.aborted)throw Error("old page still active")
late(Response.json({Version:2,Kind:"page",Data:{Title:"old block",Shard:"2"}}))
await new Promise(r=>setTimeout(r,20))
if(root.querySelector("h1").textContent==="/explorer/contracts?shard=2")document.title="PASS bound preview"
`, "/#wallet?shard=2")
}

func TestWalletReachableShards(t *testing.T) {
	for _, tc := range []struct {
		body, want string
		code       int
	}{
		{`{"shards":[{"id":7,"reachable":true},{"id":2,"reachable":false},{"id":1,"reachable":true},{"id":7,"reachable":true}]}`, `["1","7"]`, 200},
		{`{"shards":[{"id":1}]}`, "[]", 200},
		{"invalid", "gateway unavailable", 502},
	} {
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/shards" {
				t.Errorf("unexpected path %s", r.URL.Path)
			}
			fmt.Fprint(w, tc.body)
		}))
		s := newServer()
		s.gw.BaseURL = gw.URL
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", origin+"/shards", nil))
		gw.Close()
		if w.Code != tc.code || strings.TrimSpace(w.Body.String()) != tc.want {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
	}
}

func TestChromeShardDropdown(t *testing.T) {
	runChromePage(t, "PASS shard dropdown", `
while(loadingShards)await new Promise(resolve=>setTimeout(resolve,10))
const picker=$('payShard')
if(picker.tagName!=='SELECT'||picker.options.length!==2)throw Error('missing options')
picker.value='2'
picker.dispatchEvent(new Event('input'))
if(executionShard()!==2||location.hash!=='#wallet?shard=2')throw Error('selection')
globalThis.fetch=async()=>Response.json(['1','7'])
await loadShards()
if(picker.value!=='2'||!picker.selectedOptions[0].disabled)throw Error('retargeted')
let blocked=false
try{executionShard()}catch{blocked=true}
picker.value='7'
picker.dispatchEvent(new Event('input'))
if(blocked&&executionShard()===7&&picker.options.length===2)document.title='PASS shard dropdown'
`)
}

func TestChromeWriteRefreshesContract(t *testing.T) {
	runChromePage(t, "PASS write refresh", `
token="test"
const target="ac".repeat(32),id="12".repeat(32)
let anchor="11".repeat(32), reads=0, fail=false
globalThis.fetch=async(path,opts)=>{
 if(path==="/shards")return Response.json(["1","2"])
 if(path==="/receipt")return Response.json({receipt:{status:"success",fee:"1"}})
 if(path==="/balance")return Response.json({balance:"0",shard:1})
 if(path==="/inspect"){
   if(fail)throw Error("offline")
   return Response.json({status:"Active",at:anchor,hash:"abc",write:true,methods:[{Name:"Count",View:true},{Name:"Incr",Inputs:[{Name:"n",Type:"int64"}]}]})
 }
 if(path==="/view"){
   reads++
   const at=JSON.parse(opts.body).contract.At
   return Response.json({at,value:at===anchor?"4":"1"})
 }
 throw Error(path)
}
$("target").value=target
await loadContract()
$("method").selectedIndex=1
fields()
$("params").querySelector("input").value="3"
snapshot.writeID=id
anchor="22".repeat(32)
await refreshWrittenContract(id,2,{status:"success"})
await refreshWrittenContract(id,1,{status:"revert"})
if(snapshot.at===anchor)throw Error("wrong receipt")
await lookup(id,1)
if(snapshot.at!==anchor||$("method").selectedIndex!==1||$("params").querySelector("input").value!=="3")throw Error("refresh")
$("method").selectedIndex=0
fields()
anchor="33".repeat(32)
await runMethod()
if(!$("answer").textContent.includes("4")||snapshot.at!==anchor)throw Error("old state")
fail=true
await refreshWrittenContract(id,1,{status:"success",contract:"contract_"+target})
if($("answer").textContent)throw Error("stale answer")
try{await runMethod()}catch{}
if(reads===1&&$("contractState").textContent.includes("刷新失败"))document.title="PASS write refresh"
`)
}

func TestChromePublicContractSource(t *testing.T) {
	runChromeRoute(t, "PASS shared source", `
const root=$("chain").shadowRoot
const waitFor=async fn=>{for(let i=0;i<150;i++){if(fn())return;await new Promise(r=>setTimeout(r,10))}throw Error("timeout")}
const address="1".padStart(64,"0")
await waitFor(()=>root.querySelector('a[href$="address='+address+'"]'))
root.querySelector('a[href$="address='+address+'"]').click()
await waitFor(()=>root.querySelector("details[open] pre")?.textContent.includes("<img"))
if(root.querySelector("pre img"))throw Error("unsafe source")
location.hash="#wallet"
await waitFor(()=>!$("wallet").hidden)
token="test"
$("entry").hidden=true
$("home").hidden=false
const realFetch=globalThis.fetch
globalThis.fetch=async(path,opts)=>path==="/inspect"?Response.json({source:"package contract",status:"Active",methods:[]}):realFetch(path,opts)
panel("contract")
await waitFor(()=>$("library").querySelector("button")?.title===address)
$("library").querySelector("button").click()
await waitFor(()=>!$("loaded").hidden)
if($("target").value===address&&$("sourceDetails").open&&$("contractSource").textContent==="package contract")document.title="PASS shared source"
`, "/#explorer/contracts")
}

func TestChromeSharedShardHelp(t *testing.T) {
	runChromeRoute(t, "PASS shared help", `
const until=async fn=>{for(let i=0;i<120;i++){if(fn())return;await new Promise(r=>setTimeout(r,10))}throw Error("timeout")}
await until(()=>$("payShard").options.length===2)
if($("help").hidden||!$("payShard").closest("header")||$("codeFile")||$("helpExample").hash!=="#publish/example?shard=2")throw Error("help")
$("payShard").value="1"
$("payShard").dispatchEvent(new Event("input"))
await until(()=>location.hash==="#help?shard=1"&&localStorage.getItem("gck.currentShard")==="1")
$("helpContracts").click()
await until(()=>$("chain").shadowRoot.querySelector("h1"))
if(executionShard()===1&&$("help").hidden&&$("wallet").hidden)document.title="PASS shared help"
`, "/#help?shard=2")
}

func TestChromeNativeRead(t *testing.T) {
	runChromeRoute(t, "PASS native read", `
const root=$("chain").shadowRoot
const until=async fn=>{for(let i=0;i<120;i++){if(fn())return;await new Promise(r=>setTimeout(r,10))}throw Error("timeout")}
await until(()=>root.querySelector('input[name=method]'))
root.querySelector('input[name=method]').form.requestSubmit()
await until(()=>root.querySelector('pre'))
if(!token&&root.querySelector('pre').textContent==="12345678901234567890"&&location.hash.includes("shard=2"))document.title="PASS native read"
`, "/#explorer/contracts?shard=2&address="+strings.Repeat("a", 64))
}

func TestChromeNativeABIWrite(t *testing.T) {
	runChromeRoute(t, "PASS native ABI", `
const root=$("chain").shadowRoot, target="b".repeat(64)
const until=async fn=>{for(let i=0;i<150;i++){if(fn())return;await new Promise(r=>setTimeout(r,10))}throw Error("timeout")}
await until(()=>root.querySelector('a[href*="method=CreateShard"]'))
token="test"
$("entry").hidden=true
$("home").hidden=false
const original=globalThis.fetch
globalThis.fetch=async(path,options)=>{
 if(path==="/inspect")return Response.json({native:true,status:"系统合约",write:true,hash:"hash",methods:[{Name:"GetShard",View:true,Gas:2},{Name:"CreateShard",Gas:4,Inputs:[{Type:"uint64",Format:"new-shard"}]}]})
 if(path==="/prepare"){
   const q=JSON.parse(options.body).contract
   if(q.Op!=="CALL"||q.Method!=="CreateShard"||q.Target!==target||q.Gas!==4||q.Allowance!=="0"||q.Params.join()!=="3"||q.ABIHash!=="hash")throw Error("wrong native payload")
   const payeeName=q.Method+"@"+target
   return Response.json({id:"pay/id",review:payeeName+"\nMax debit 1.1 GCK\n",payment:{payeeName,total:{currency:"GCK",value:"1.1"}}})
 }
 if(path==="/cancel")return Response.json({})
 return original(path,options)
}
root.querySelector('a[href*="method=CreateShard"]').click()
await until(()=>!busy&&$("params").children.length===1)
if(!$("limit").hidden||!$("gas").readOnly)throw Error("unsafe amount override")
$("params").querySelectorAll("input").forEach((el,i)=>el.value=["3","1"][i])
await $("runMethod").onclick()
if(!pending||$("review").hidden)throw Error("no review")
await $("cancel").onclick()
if(!pending)document.title="PASS native ABI"
`, "/#explorer/contracts?shard=1&address="+strings.Repeat("b", 64))
}

func TestChromeABIControls(t *testing.T) {
	runChromeRoute(t, "PASS semantic controls", `
 shardIDs=["1","2"];currentShard="1"
 snapshot={native:true,shard:1,write:true,methods:[{Name:"Write",Gas:1,Inputs:[{Format:"other-shard",Type:"uint64"},{Format:"amount",Type:"string"}]}]}
 $("balance").title="8 GCK"
 $("method").replaceChildren(new Option("Write"))
 fields()
 const dst=$("params").querySelector("select")
 if(dst.length!==1||dst.value!=="2")throw Error("source shard listed")
 $("params").querySelector("button").click()
 if($("params").querySelector("input").value!=="2")throw Error("wrong amount")
 snapshot.methods[0].Disabled="仅根片可用"
 fields()
 if(!$("execute").hidden||$("answer").textContent!=="仅根片可用")throw Error("method not blocked")
 snapshot.methods[0]={Name:"Write",Gas:2,Inputs:[{Format:"position",Type:"string"},{Format:"ticket",Type:"uint64"}]}
 const original=globalThis.fetch
 globalThis.fetch=async(path,opts)=>path==="/electionOptions"?Response.json(JSON.parse(opts.body).contract.Target?{tickets:[{number:"9007199254740993",unlock:"55",value:"2"}]}:[{member:"member",address:"a".repeat(64)}]):original(path,opts)
 fields()
 for(let i=0;i<100;i++){
 if($("params").querySelectorAll("select")[1]?.value==="9007199254740993"){document.title="PASS semantic controls";break}
 await new Promise(r=>setTimeout(r,10))
 }
 `, "/#wallet?shard=1")
}
