import { build } from "esbuild";
import {
  VirtualFile,
  getSnapChecksum,
  validateSnapShasum,
  assertIsSnapManifest,
} from "@metamask/snaps-utils";
import { readFileSync, writeFileSync } from "node:fs";
const { name, version, main, description } = JSON.parse(
  readFileSync("package.json"),
);
await build({
  entryPoints: ["index.js"],
  outfile: main,
  bundle: true,
  format: "iife",
  globalName: "GckSnap",
  footer: { js: "module.exports = GckSnap;" },
  target: "es2022",
  minify: true,
  legalComments: "inline",
});
const result = {
  version,
  description,
  proposedName: "GCK Local Test",
  source: {
    shasum: "",
    location: {
      npm: {
        filePath: main,
        packageName: name,
        registry: "https://registry.npmjs.org",
      },
    },
  },
  initialPermissions: {
    "endowment:rpc": { dapps: true },
    "endowment:network-access": {},
    snap_getEntropy: {},
    snap_dialog: {},
  },
  manifestVersion: "0.1",
};
const files = {
  manifest: new VirtualFile({ path: "snap.manifest.json", result }),
  sourceCode: new VirtualFile({
    path: main,
    value: readFileSync(main, "utf8"),
  }),
  auxiliaryFiles: [],
  localizationFiles: [],
};
result.source.shasum = await getSnapChecksum(files);
assertIsSnapManifest(result);
await validateSnapShasum(files);
writeFileSync("snap.manifest.json", JSON.stringify(result, null, 2) + "\n");
console.log("Manifest + checksum OK", result.source.shasum);
