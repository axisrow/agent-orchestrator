// Real Electron main-process transport against a temporary Go daemon router.
const { app, net } = require("electron");
const path = require("node:path");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const ts = require("typescript");
require.extensions[".ts"] = (module, filename) => module._compile(ts.transpileModule(
 fs.readFileSync(filename, "utf8"),
 { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, esModuleInterop: true } },
).outputText, filename);
const { createDesktopSshCatalogClient, SshCatalogClient } = require("../src/main/ssh-catalog-client.ts");
const base = process.env.AO_SSH_CATALOG_URL;
assert.equal(new URL(base).hostname, "127.0.0.1");
app.setPath("userData", path.join(process.env.AO_SSH_CATALOG_DATA, "electron"));
app.setPath("sessionData", path.join(process.env.AO_SSH_CATALOG_DATA, "session"));
app.whenReady().then(async () => {
 const hostId = "h_11111111-1111-1111-1111-111111111111";
 const chromium = new SshCatalogClient(() => base, (url, init) => net.fetch(url, init));
 // The browser security boundary must remain closed, including POST.
 await assert.rejects(() => chromium.list(), /SSH catalog request refused/);
 await assert.rejects(() => chromium.remove(hostId), /SSH catalog request refused/);
 console.log("Chromium catalog GET/POST refused as expected");
 // This is the factory called by production main.ts, not a mock fetcher.
 assert.match(fs.readFileSync(path.join(__dirname, "../src/main.ts"), "utf8"), /const sshCatalog\s*=\s*qaSshOnly\s*\?\s*undefined\s*:\s*createDesktopSshCatalogClient\(/);
 const native = createDesktopSshCatalogClient(() => base);
 assert.deepEqual(await native.list(), [{ host:"127.0.0.1", port:17843, user:"fixture", hostId, label:"fixture" }]);
 assert.equal(await native.remove(hostId), true);
 assert.deepEqual(await native.list(), []);
 console.log("AO_SSH_CATALOG_RESULT:0"); app.exit(0);
}).catch(error => { console.error(error); app.exit(1); });
