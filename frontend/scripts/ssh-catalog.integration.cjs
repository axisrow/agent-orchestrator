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
const { createSshBridge } = require("../src/main/ssh-read.ts");
const base = process.env.AO_SSH_CATALOG_URL;
assert.equal(new URL(base).hostname, "127.0.0.1");
app.setPath("userData", path.join(process.env.AO_SSH_CATALOG_DATA, "electron"));
app.setPath("sessionData", path.join(process.env.AO_SSH_CATALOG_DATA, "session"));
app.whenReady().then(async () => {
 const linuxId="h_11111111-1111-1111-1111-111111111111", windowsId="h_22222222-2222-2222-2222-222222222222";
 const linux={host:"linux.example.invalid",port:2222,user:"fixture",profile:"pilot"};
 const windows={host:"windows.example.invalid",port:22,user:"fixture",profile:"windows-pilot"};
 const linuxEntry={...linux,hostId:linuxId,label:"Linux fixture"}, windowsEntry={...windows,hostId:windowsId,label:"Windows fixture"};
 const chromium=new SshCatalogClient(()=>base,(url,init)=>net.fetch(url,init));
 // The browser security boundary must remain closed, including all writes.
 await assert.rejects(()=>chromium.list(),/SSH catalog request refused/);
 await assert.rejects(()=>chromium.register(linux,linuxId,"Linux fixture"),/SSH catalog request refused/);
 await assert.rejects(()=>chromium.refresh(linux,linuxId),/SSH catalog request refused/);
 await assert.rejects(()=>chromium.remove(linuxId),/SSH catalog request refused/);
 console.log("Chromium catalog GET/register/refresh/remove refused as expected");
 assert.match(fs.readFileSync(path.join(__dirname,"../src/main.ts"),"utf8"),/const sshCatalog\s*=\s*qaSshOnly\s*\?\s*undefined\s*:\s*createDesktopSshCatalogClient\(/);
 const native=createDesktopSshCatalogClient(()=>base);
 let reads=0;
 // Only the remote transport is synthetic. The production bridge reads and
 // mutates the real persisted catalog through the native main-process client.
 const bridge=createSshBridge(async target => {
  reads++;
  const entry=target.host===linux.host?linuxEntry:target.host===windows.host?windowsEntry:null;
  if (!entry || target.port!==entry.port || target.user!==entry.user || target.profile!==entry.profile) throw new Error("unexpected fixture target");
  return JSON.stringify({hostId:entry.hostId,apiVersion:1,projects:[{id:"same-project",name:entry.label}],sessions:[{id:"same-worker",projectId:"same-project"}]});
 },native);
 switch (process.env.AO_SSH_CATALOG_PHASE) {
 case "register":
  assert.deepEqual(await native.list(),[]);
  assert.deepEqual(await native.register(linux,linuxId,"Linux fixture"),linuxEntry);
  await assert.rejects(()=>native.register(windows,linuxId,"Wrong pin"),/SSH catalog request refused/);
  assert.deepEqual(await native.register(windows,windowsId,"Windows fixture"),windowsEntry);
  assert.deepEqual(await native.refresh(linux,linuxId),linuxEntry);
  assert.deepEqual(await native.refresh(windows,windowsId),windowsEntry);
  await assert.rejects(()=>native.refresh(windows,linuxId),/SSH catalog request refused/);
  await assert.rejects(()=>native.refresh({...windows,port:23},windowsId),/SSH catalog request refused/);
  assert.deepEqual(await native.list(),[linuxEntry,windowsEntry]);
  break;
 case "reopen":
  assert.deepEqual(await native.list(),[linuxEntry,windowsEntry]);
  assert.equal(await bridge.read(linux,linuxId).then(x=>x?.hostId),linuxId);
  assert.equal(await bridge.read(windows,windowsId).then(x=>x?.hostId),windowsId);
  assert.equal(bridge.sessionFor(linux,"same-worker")?.projectId,"same-project");
  assert.equal(bridge.sessionFor(windows,"same-worker")?.projectId,"same-project");
  {
   const before=reads;
   bridge.disconnect(linux);
   assert.equal(bridge.sessionFor(linux,"same-worker"),undefined);
   assert.equal(bridge.sessionFor(windows,"same-worker")?.projectId,"same-project");
   assert.deepEqual(await native.list(),[linuxEntry,windowsEntry]);
   assert.equal(reads,before,"disconnect must not dial or change the durable catalog");
   assert.equal(await bridge.read(linux,linuxId).then(x=>x?.hostId),linuxId);
   assert.equal(reads,before+1);
   assert.deepEqual(await native.list(),[linuxEntry,windowsEntry]);
  }
  break;
 case "reopen-forget":
  // Second process restart: both entries survived the first disconnect and exit.
  assert.deepEqual(await native.list(),[linuxEntry,windowsEntry]);
  assert.equal(await bridge.read(linux,linuxId).then(x=>x?.hostId),linuxId);
  assert.equal(await bridge.read(windows,windowsId).then(x=>x?.hostId),windowsId);
  {
   const before=reads;
   assert.equal(await bridge.forget(linux,linuxId),true);
   assert.equal(bridge.sessionFor(linux,"same-worker"),undefined);
   assert.equal(bridge.pin(linux),null);
   assert.equal(bridge.sessionFor(windows,"same-worker")?.projectId,"same-project");
   assert.equal(bridge.pin(windows),windowsId);
   assert.deepEqual(await native.list(),[windowsEntry]);
   assert.equal(reads,before,"forget must not dial either host");
  }
  break;
 default: throw new Error("Missing catalog integration phase");
 }
 console.log("AO_SSH_CATALOG_RESULT:0"); app.exit(0);
}).catch(error=>{console.error(error);app.exit(1);});
