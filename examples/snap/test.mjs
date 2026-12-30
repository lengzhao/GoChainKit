import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import "ses";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
lockdown();
const mod = { exports: {} };
const compartment = new Compartment({
  module: mod,
  snap: { request: (x) => globalThis.snap.request(x) },
  fetch: (...args) => globalThis.fetch(...args),
  TextEncoder,
  TextDecoder,
});
compartment.evaluate(readFileSync("dist/bundle.js", "utf8"));
const { onRpcRequest } = mod.exports;
console.log("SES loaded");
const origin = "http://localhost:18706";
const call = (method, params) =>
  onRpcRequest({ origin, request: { method, params } });
let approve = false,
  posts = 0,
  format,
  dialogs = 0,
  address;
const chain = "41".repeat(32),
  to = "05".repeat(32);
globalThis.snap = {
  request: async ({ method, params }) => {
    if (method === "snap_getEntropy") return "0x" + "21".repeat(32);
    assert.equal(method, "snap_dialog");
    assert.equal(params.type, "confirmation");
    for (const field of [chain, address, to, "17", "256", "Max fee (units) 3"])
      assert.ok(JSON.stringify(params.content).includes(field));
    dialogs++;
    return approve;
  },
};
globalThis.fetch = async (url, options) => {
  assert.equal(options.redirect, "error");
  const root = "http://127.0.0.1:31880/v1/";
  if (url === root + "shards/1/accounts/" + address)
    return Response.json(
      { address, balance: "100", nonce: "255" },
      { headers: { "X-Shard": "1" } },
    );
  if (url === root + "shards")
    return Response.json({ shards: [{ id: 1, chain, reachable: true }] });
  if (url === root + "fees?shard=1")
    return Response.json({
      fees: format === "gck" ? { gasPrice: "3" } : { transfer: 3 },
    });
  assert.equal(url, root + "transactions");
  assert.equal(options.method, "POST");
  posts++;
  const gck = format === "gck";
  const cwd = resolve("../..");
  const id = execFileSync(
    "go",
    ["run", resolve("testdata", gck ? "gck/main.go" : "legacy/main.go")],
    {
      cwd,
      input: JSON.parse(options.body).data + " " + address,
      encoding: "utf8",
    },
  );
  return Response.json({ id, status: "mock-admitted" });
};
await assert.rejects(
  onRpcRequest({
    origin: "https://invalid.example",
    request: { method: "account" },
  }),
  /Forbidden/,
);
({ address } = await call("account"));
assert.equal((await call("balance")).balance, "100");
for (format of ["gck", "walletkit-v3"]) {
  approve = false;
  const send = (extra) =>
    call("transfer", { chain, to, format, amount: "17", ...extra });
  await assert.rejects(send({ amount: "98" }), /Insufficient/);
  await assert.rejects(send({ amount: "-1" }), /Invalid/);
  await assert.rejects(send({ chain: to }), /Chain mismatch/);
  const before = posts;
  await assert.rejects(send(), /Rejected/);
  assert.equal(posts, before);
  approve = true;
  const result = await send();
  assert.equal(posts, before + 1);
  console.log(
    format,
    "Go decode, signature, fields, tamper rejection and ID OK",
    result.id.slice(0, 12),
  );
}
assert.equal(dialogs, 4);
console.log(
  "Mock origin, balance, amount, funds, chain and rejection checks OK. Simulated posts:",
  posts,
);
