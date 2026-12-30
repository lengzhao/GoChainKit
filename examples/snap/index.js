import { Box, Text } from "@metamask/snaps-sdk/jsx";
import { ed25519 } from "@noble/curves/ed25519";
import { sha256 } from "@noble/hashes/sha256";
import { bytesToHex, hexToBytes } from "@noble/hashes/utils";
import { seal } from "./wire";

function check(ok, reason) {
  if (!ok) throw new Error(reason);
}
function integer(s, bits) {
  check(
    typeof s === "string" &&
      /^(0|[1-9][0-9]{0,38})$/.test(s) &&
      BigInt(s) < 1n << bits,
    "Invalid integer",
  );
  return BigInt(s);
}
const validHex = (s) => typeof s === "string" && /^[a-f0-9]{64}$/.test(s);
async function api(path, data) {
  const res = await fetch("http://127.0.0.1:31880/v1/" + path, {
    redirect: "error",
    credentials: "omit",
    ...(data
      ? {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ data }),
        }
      : {}),
  });
  check(res.ok, "Gateway HTTP " + res.status);
  if (path.startsWith("shards/"))
    check(res.headers.get("X-Shard") === "1", "Wrong shard");
  return res.json();
}
export async function onRpcRequest({ origin, request: { method, params } }) {
  check(origin === "http://localhost:18706", "Forbidden origin");
  check(["account", "balance", "transfer"].includes(method), "Unknown method");
  const entropy = await snap.request({
    method: "snap_getEntropy",
    params: { version: 1, salt: "gck-local-test-v1" },
  });
  const seed = hexToBytes(entropy.slice(2));
  try {
    const key = ed25519.getPublicKey(seed);
    const address = bytesToHex(sha256(key));
    if (method === "account") return { address, publicKey: bytesToHex(key) };
    const state = await api("shards/1/accounts/" + address);
    check(state.address === address, "Wrong account");
    const balance = integer(state.balance, 128n);
    const nonce = integer(state.nonce, 64n) + 1n;
    if (method === "balance")
      return {
        address,
        shard: 1,
        balance: String(balance),
        nonce: state.nonce,
      };
    const { to, amount: value, chain, format = "gck" } = params ?? {};
    check(
      validHex(to) &&
        validHex(chain) &&
        ["gck", "walletkit-v3"].includes(format),
      "Invalid transfer",
    );
    const legacy = format === "walletkit-v3";
    const amount = integer(value, legacy ? 64n : 128n);
    check(amount > 0n && nonce < 1n << 64n, "Invalid amount or nonce");
    const network = await api("shards");
    check(
      network.shards.some(
        (s) => s.id === 1 && s.reachable === true && s.chain === chain,
      ),
      "Chain mismatch",
    );
    const { fees } = await api("fees?shard=1");
    if (legacy)
      check(Number.isSafeInteger(fees.transfer), "Invalid legacy quote");
    const fee = legacy
      ? integer(String(fees.transfer), 64n)
      : integer(fees.gasPrice, 128n) || 1n;
    check(balance >= amount + fee, "Insufficient funds");
    const lines = [
      "LOCAL TEST • " + (legacy ? format : "GoChainKit") + " • Shard 1",
      "Chain " + chain,
      "From " + address,
      "To " + to,
      "Amount (units) " + amount,
      "Max fee (units) " + fee,
      "Nonce " + nonce,
    ];
    const ok = await snap.request({
      method: "snap_dialog",
      params: {
        type: "confirmation",
        content: Box({ children: lines.map((children) => Text({ children })) }),
      },
    });
    check(ok === true, "Rejected");
    const { id, data } = seal(
      { legacy, key, chain, to, amount, nonce, fee },
      seed,
    );
    const result = await api("transactions", data);
    check(result.id === id, "Transaction ID mismatch");
    return { id, status: result.status, shard: 1 };
  } finally {
    seed.fill(0);
  }
}
