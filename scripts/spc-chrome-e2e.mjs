// Simulated SPC drill in a real Chrome over the DevTools protocol: a virtual
// platform authenticator stands in for Touch ID / Windows Hello and
// Page.setSPCTransactionMode answers the native dialog (accept, cancel, opt
// out). It exercises the page's own functions (examples/passkey/index.html)
// against a running demo and exits non-zero on any unexpected outcome.
// It cannot show what the native dialog renders; that needs a real device.
//
//	node scripts/spc-chrome-e2e.mjs <devtools-port> <demo-url>
const [, , debugPort, pageURL] = process.argv;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let targets;
for (let i = 0; i < 50 && !targets; i++) {
  try { targets = await (await fetch(`http://127.0.0.1:${debugPort}/json`)).json(); } catch { await sleep(200); }
}
const ws = new WebSocket(targets.find((t) => t.type === "page").webSocketDebuggerUrl);
await new Promise((r) => (ws.onopen = r));
let seq = 0;
const waiting = new Map();
ws.onmessage = (m) => {
  const d = JSON.parse(m.data);
  if (d.id && waiting.has(d.id)) { waiting.get(d.id)(d); waiting.delete(d.id); }
};
const send = (method, params = {}) => new Promise((res, rej) => {
  const i = ++seq;
  waiting.set(i, (d) => (d.error ? rej(new Error(`${method}: ${JSON.stringify(d.error)}`)) : res(d.result)));
  ws.send(JSON.stringify({ id: i, method, params }));
});
await send("Page.enable");
await send("Page.navigate", { url: pageURL });
await sleep(1500);
await send("WebAuthn.enable");
const { authenticatorId } = await send("WebAuthn.addVirtualAuthenticator", { options: { protocol: "ctap2", ctap2Version: "ctap2_1", transport: "internal",
  hasResidentKey: true, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true } });

let failed = 0;
// run evaluates expr in the page with a user gesture; want is "ok", or a
// substring the error must contain.
async function run(name, expr, want) {
  const r = await send("Runtime.evaluate", { awaitPromise: true, userGesture: true, returnByValue: true,
    expression: `(async () => { try { return { ok: await (${expr}) }; } catch (e) { return { err: e.name + ": " + e.message }; } })()` });
  const v = r.result.value || { err: JSON.stringify(r.exceptionDetails) };
  const pass = want === "ok" ? "ok" in v : (v.err || "").includes(want);
  if (!pass) failed++;
  console.log(`${pass ? "PASS" : "FAIL"}  ${name.padEnd(36)} ${JSON.stringify(v).slice(0, 400)}`);
  return v;
}
const mode = (m) => send("Page.setSPCTransactionMode", { mode: m });

const caps = await run("capabilities", "capabilities()", "ok");
console.log("      spcAvailability =", caps.ok?.spcAvailability, "platformAuthenticator =", caps.ok?.platformAuthenticator);
await run("SPC without an SPC credential", "spc('0')", "不会降级");
await run("register SPC credential", "register(true)", "ok");
await mode("autoAccept");
const ok = await run("SPC approve + sign", "spc('0')", "ok");
if (ok.ok && (!ok.ok.spc || !ok.ok.nodeAccepted)) { failed++; console.log("FAIL  approval not SPC or node rejected"); }
await run("clientDataJSON from Chrome", "JSON.parse(new TextDecoder().decode(b64u.dec(JSON.parse(lastSpc.body).response.clientDataJSON)))", "ok")
  .then((v) => console.log("      " + JSON.stringify(v.ok)));
await run("replay SPC assertion", "api(`/api/authorize/finish?ceremony=${encodeURIComponent(lastSpc.ceremony)}`, lastSpc.body, true)", "403");
await run("page changes displayed amount", "spc('0', { pageEdit: r => { r.total.value = '1'; } })", "403 walletkit: not authorized: displayed total");
await run("server changes amount after", "spc('amount')", "403");
await run("server changes payee after", "spc('payee')", "403");
await run("ordinary assertion as SPC", "spc('0', { plain: true })", "secure payment confirmation required");
// Precision and truncation aids: exact digits on the page, in the request and
// in the signed-back client data; full non-repeating address with a tail in
// the instrument line; a warning shown before the native dialog.
const distinct = "3f9c2a7e5b1d48c06e2f917a4bd3c5e80a6f1b2c9d7e43a5f0816c2e9b4d7a51";
for (const amt of ["9007199254740991", "9007199254740992", "9007199254740993", "18446744073709551610"]) {
  const v = await run(`amount ${amt}`, `($('to').value = '${distinct}', $('payeeTail').value = '8', $('amount').value = '${amt}', spc('0'))
    .then(out => ({ out, view: $('view').innerText, compare: $('compare').innerText }))`, "ok");
  const o = v.ok;
  const good = o && o.out.spc && o.out.canonical.amount === amt && o.out.signedClientData.amount === amt &&
    o.out.signedClientData.payeeName === distinct && o.out.signedClientData.instrument.startsWith("to …9b4d7a51 · ") &&
    o.view.includes(`${amt} GCK`) && o.view.includes("不能单靠原生弹窗确认完整地址") && o.compare.includes(amt);
  if (!good) { failed++; console.log(`FAIL  amount ${amt}: digits, payee or warning missing`); }
}
const prep = await run("prepare, then confirm (two clicks)", "($('amount').value = '10', $('spcPrep').click(), new Promise(r => setTimeout(r, 800))).then(() => prepared && $('view').innerText.includes('3f9c2a7e5b1d48c0'))", "ok");
if (prep.ok !== true) { failed++; console.log("FAIL  prepare did not show the full address before the dialog"); }
const go = await run("confirm prepared", "confirmSpc((() => { const p = prepared; prepared = null; return p; })())", "ok");
if (!go.ok?.spc) { failed++; console.log("FAIL  prepared confirmation not SPC"); }
// Two-step confirmation must only ever confirm the transaction the page shows
// for the current inputs: edits, other requests, failed re-preparation and
// out-of-order responses all void a prepared transaction before any dialog.
const take = "(() => { const p = prepared; prepared = null; return confirmSpc(p); })()";
const setTx = (to, amt) => `($('to').value = '${to}', $('amount').value = '${amt}', $('shard').value = '1', $('dst').value = '2', $('payeeTail').value = '8')`;
const finished = async () => (await run("  signCount (dialog not reached?)", "api('/api/state').then(s => s.credentials.map(c => c.signCount).join(','))", "ok")).ok;
for (const [field, edit] of [["amount", "$('amount').value = '11'"], ["to", `$('to').value = '${"b0".repeat(32)}'`],
  ["shard", "$('shard').value = '2'"], ["dst", "$('dst').value = '1'"], ["payeeTail", "$('payeeTail').value = '16'"]]) {
  const before = await finished();
  const v = await run(`prepare A, edit ${field}, confirm`, `(${setTx(distinct, 10)}, prepareSpc('0')).then(p => { prepared = p; ${edit}; return ${take}; })`, "准备快照与当前输入不一致");
  const after = await finished();
  const view = await run(`  view voided after ${field} edit`, "$('view').innerText", "ok");
  if (before !== after || !view.ok.includes("已作废") || view.ok.includes("3f9c2a7e5b1d48c0")) { failed++; console.log(`FAIL  ${field} edit: dialog reached or old view kept (${before} -> ${after})`); }
}
{
  // A typed edit voids the prepared transaction immediately.
  const v = await run("prepare A, type into amount", `(${setTx(distinct, 10)}, prepareSpc('0')).then(p => { prepared = p;
    $('amount').value = '12'; $('amount').dispatchEvent(new Event('input')); return { prepared, view: $('view').innerText }; })`, "ok");
  if (v.ok?.prepared !== null || !v.ok.view.includes("已作废")) { failed++; console.log("FAIL  typed edit did not void the prepared transaction"); }
  await run("  ② after typed edit", "$('spcGo').click(), new Promise(r => setTimeout(r, 300)).then(() => $('log').firstChild.textContent)", "ok")
    .then((r) => { if (!/没有可确认的已准备交易/.test(r.ok)) { failed++; console.log("FAIL  ② did not refuse"); } });
}
{
  const edit = await run("change amount during canMakePayment", `(${setTx(distinct, 10)}, prepareSpc('0')).then(async p => {
    const proto = PaymentRequest.prototype, original = proto.canMakePayment, show = proto.show;
    proto.canMakePayment = async () => { $('amount').value = '11'; return true; };
    proto.show = () => { throw new Error('stale dialog opened'); };
    try { await confirmSpc(p); } catch (e) { return e.message; }
    finally { proto.canMakePayment = original; proto.show = show; }
  })`, "ok");
  if (!/已被后来的操作取代/.test(edit.ok)) { failed++; console.log("FAIL  stale request after canMakePayment"); }
}
{
  // Another transaction (B) is shown after A was prepared: A can no longer be confirmed.
  const v = await run("prepare A, then one-step B, confirm A", `(${setTx(distinct, 10)}, prepareSpc('0')).then(async pA => {
    prepared = pA; $('amount').value = '13'; const outB = await spc('0'); $('amount').value = '10';
    const view = $('view').innerText; let err = null; try { await confirmSpc(pA); } catch (e) { err = e.message; }
    return { b: outB.canonical.amount, prepared, err, view }; })`, "ok");
  const o = v.ok;
  if (!o || o.b !== "13" || o.prepared !== null || !/已被后来的操作取代/.test(o.err) || !o.view.includes("13 GCK")) { failed++; console.log("FAIL  interleaved B did not void A"); }
  const w = await run("prepare A, then ordinary WebAuthn, ②", `(${setTx(distinct, 10)}, prepareSpc('0')).then(async p => { prepared = p;
    await authorize(txBody('webauthn'), '0'); return prepared; })`, "ok");
  if (w.ok !== null) { failed++; console.log("FAIL  ordinary transaction did not void the prepared SPC"); }
}
{
  // Re-preparation fails (server rejects an amount above uint64): A is void too.
  const v = await run("prepare A, re-prepare fails, confirm A", `(${setTx(distinct, 10)}, prepareSpc('0')).then(async pA => {
    prepared = pA; $('amount').value = '99999999999999999999'; let prepErr = null; try { prepared = await prepareSpc('0'); } catch (e) { prepErr = e.message; }
    $('amount').value = '10'; let err = null; try { await confirmSpc(pA); } catch (e) { err = e.message; }
    return { prepErr, prepared, err, view: $('view').innerText }; })`, "ok");
  const o = v.ok;
  if (!o || !o.prepErr || o.prepared !== null || !/已被后来的操作取代/.test(o.err) || o.view.includes("3f9c2a7e5b1d48c0")) { failed++; console.log("FAIL  failed re-preparation left A confirmable"); }
}
{
  // Out-of-order responses: A's authorize/begin answers after B's. A must not
  // become the prepared (or displayed) transaction.
  const v = await run("prepare A (slow) and B, out of order", `(() => {
    const realFetch = window.fetch; let slow = true;
    window.fetch = (u, o) => { const p = realFetch(u, o); if (slow && String(u).includes('/api/authorize/begin')) { slow = false; return p.then(r => new Promise(res => setTimeout(() => res(r), 600))); } return p; };
    ${setTx(distinct, 21)}; $('spcPrep').click();
    return new Promise(r => setTimeout(r, 50)).then(() => { $('amount').value = '22'; $('spcPrep').click(); return new Promise(r => setTimeout(r, 1500)); })
      .then(() => { window.fetch = realFetch; return { amount: prepared?.b.tx.amount, view: $('view').innerText }; });
  })()`, "ok");
  const o = v.ok;
  if (!o || o.amount !== "22" || !o.view.includes("22 GCK") || o.view.includes("21 GCK")) { failed++; console.log("FAIL  late response A replaced B: " + JSON.stringify(o)); }
  const ok2 = await run("  confirm B after out-of-order", take, "ok");
  if (ok2.ok?.canonical?.amount !== "22") { failed++; console.log("FAIL  confirmed transaction is not B"); }
}
// Normal two-step flow, then record: cites this request's values.
const rec = "($('obsPayee').value = 'x', $('record').click(), JSON.parse($('log').firstChild.textContent.replace(/^.*?原生弹窗人工观察：/, '')))";
{
  const v = await run("normal two steps + record", `(${setTx(distinct, 30)}, $('spcPrep').click(), new Promise(r => setTimeout(r, 800)))
    .then(() => { $('spcGo').click(); return new Promise(r => setTimeout(r, 1500)); }).then(() => ${rec})`, "ok");
  const o = v.ok;
  if (!o || o.请求.状态 !== "成功" || o.规范原值?.amount !== "30" || o.签名回传值?.amount !== "30") { failed++; console.log("FAIL  record after success: " + JSON.stringify(o)); }
}
// A failed request after a success: record must not cite the earlier success.
await run("server rejects (amount tampered)", `(${setTx(distinct, 31)}, spc('amount'))`, "403");
{
  const v = await run("  record after server failure", rec, "ok");
  const o = v.ok;
  if (!o || o.请求.状态 !== "失败" || typeof o.规范原值 !== "string" || o.签名回传值 !== "无" || JSON.stringify(o).includes('"30"')) { failed++; console.log("FAIL  failed request cited earlier data: " + JSON.stringify(o)); }
}
const tailOff = await run("payee tail off (control)", "($('payeeTail').value = '0', spc('0'))", "ok");
if (tailOff.ok?.signedClientData?.instrument?.startsWith("to …")) { failed++; console.log("FAIL  tail not removed"); }
await mode("autoReject");
const stageOf = (expr) => `${expr}.then(() => 'no error', e => e.stage + ' | ' + e.name + ': ' + errText(e) + ' | ' + e.message)`;
const cancel = await run("user cancels (stage)", stageOf("spc('0')"), "ok");
if (!/^PaymentRequest\.show.*AbortError.*弹窗被关闭/.test(cancel.ok)) { failed++; console.log("FAIL  cancel stage not recorded"); }
{
  // Cancelled in the native dialog after earlier successes: no cited data,
  // and the observation form was cleared for this request.
  const v = await run("  record after cancel", "($('record').click(), JSON.parse($('log').firstChild.textContent.replace(/^.*?原生弹窗人工观察：/, '')))", "ok");
  const o = v.ok;
  if (!o || o.请求.状态 !== "失败" || o.签名回传值 !== "无" || typeof o.规范原值 !== "string" || o.人工观察值.payee !== "") { failed++; console.log("FAIL  record after cancel: " + JSON.stringify(o)); }
}
await mode("autoOptOut");
await run("user opts out", "spc('0')", "OptOutError");
await mode("none");
await run("ordinary WebAuthn (control)", "($('amount').value = '10', authorize(txBody('webauthn'), '0'))", "ok");
// No matching credential: Chrome reports NotAllowedError; the page must name
// the stage and must not call it a user refusal.
await mode("autoAccept");
// The server still lists the credential, so the page passes its checks and
// reaches show(); the authenticator no longer holds it.
await send("WebAuthn.clearCredentials", { authenticatorId });
const noCred = await run("credential missing (stage)", stageOf("spc('0')"), "ok");
console.log("      " + noCred.ok);
{
  const t = noCred.ok || "";
  // Chrome 159 answers AbortError here (not NotAllowedError); either way the
  // page must name the stage and must not call it a user decision.
  if (!/^PaymentRequest\.show/.test(t) || !/不能(据此)?认定/.test(t)) { failed++; console.log("FAIL  failure stage/name wrong"); }
}
ws.close();
console.log(failed ? `${failed} FAILED` : "all passed");
process.exit(failed ? 1 : 0);
