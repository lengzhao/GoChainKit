import { ed25519 } from "@noble/curves/ed25519";
import { sha256 } from "@noble/hashes/sha256";
import {
  concatBytes as join,
  bytesToHex as hex,
  hexToBytes as bytes,
} from "@noble/hashes/utils";
import { base64 } from "@scure/base";

const ascii = (s) => Uint8Array.from(s, (c) => c.charCodeAt(0));
const fixed = (n, width) => bytes(n.toString(16).padStart(width * 2, "0"));
const frame = (v) => join(fixed(v.length, 8), v);
const raw = Uint8Array.of.bind(Uint8Array);

// Only the deterministic CBOR subset used by the GoChainKit Transfer call.
function uint(n) {
  if (n < 24n) return raw(Number(n));
  const i = [8n, 16n, 32n, 64n].findIndex((bits) => n < 1n << bits);
  return join(raw(24 + i), fixed(n, 2 ** i));
}
function binary(v) {
  return join(v.length < 24 ? raw(64 + v.length) : raw(88, v.length), v);
}
function gck(t, sig) {
  // Text field names in encoded order. Method and arguments are byte strings.
  const fields = {
    Args: binary(join(bytes(t.to), fixed(t.amount, 16))),
    Nonce: uint(t.nonce),
    Shard: uint(1n),
    MaxFee: binary(fixed(t.fee, 16)),
    Method: binary(ascii("Transfer")),
    Version: uint(1n),
    Contract: binary(bytes("ff47434b" + "00".repeat(27) + "06")),
    GasLimit: uint(1n),
    Allowance: binary(fixed(0n, 16)),
    PublicKey: binary(t.key),
    ...(sig ? { Signature: binary(sig) } : {}),
  };
  return join(
    raw(160 + Object.keys(fields).length),
    ...Object.entries(fields).map(([k, v]) =>
      join(raw(96 + k.length), ascii(k), v),
    ),
  );
}
function legacy(t, sig) {
  // Preserve Go struct order and exact decimal uint64 values.
  const to = [...bytes(t.to)];
  const pub = base64.encode(t.key);
  const proof = sig ? JSON.stringify(base64.encode(sig)) : "null";
  return ascii(
    `{"Shard":1,"Nonce":${t.nonce},"To":[${to}],"Amount":${t.amount},"Fee":${t.fee},"PublicKey":"${pub}","Signature":${proof}}`,
  );
}
export function seal(t, seed) {
  const encode = t.legacy ? legacy : gck;
  const version = t.legacy ? "3" : "1";
  const chain = bytes(t.chain);
  const message = join(
    ascii("GoChainKit/sign/ed25519/v1\0"),
    ...[chain, ascii("account/tx"), ascii(version), encode(t)].map(frame),
  );
  const data = encode(t, ed25519.sign(message, seed));
  const id = hex(
    sha256(
      join(ascii("gochainkit/account/tx/v" + version + "\0"), chain, data),
    ),
  );
  return { id, data: base64.encode(data) };
}
