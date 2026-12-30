import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
const routes = new Map([
  ["/", ["index.html", "text/html"]],
  ["/snap.manifest.json", ["snap.manifest.json", "application/json"]],
  ["/dist/bundle.js", ["dist/bundle.js", "application/javascript"]],
]);
export default createServer(async (req, res) => {
  const route = routes.get(req.url);
  if (!route || req.headers.host !== "localhost:18706" || req.method !== "GET")
    return res.writeHead(404).end();
  try {
    const data = await readFile(route[0]);
    res.writeHead(200, {
      "Content-Type": route[1] + "; charset=utf-8",
      "Access-Control-Allow-Origin": "*",
      "Cache-Control": "no-store",
    });
    res.end(data);
  } catch {
    res.writeHead(500).end();
  }
}).listen(18706, "127.0.0.1", () => console.log("http://localhost:18706"));
