import assert from "node:assert/strict";
import { once } from "node:events";
import server from "./serve.mjs";
try {
  if (!server.listening) await once(server, "listening");
  for (const route of [
    "/",
    "/snap.manifest.json",
    "/dist/bundle.js",
    "/package.json",
  ]) {
    const res = await fetch("http://localhost:18706" + route);
    console.log(route, res.status);
    assert.equal(res.status, route === "/package.json" ? 404 : 200);
    await res.text();
  }
} finally {
  server.close();
}
