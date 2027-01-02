import { expect, it } from "vitest";
import { verifiedSnapshot } from "./verified-snapshot";

const hostId="h_01234567-1234-1234-1234-123456789abc";
it("preserves only known worker state without raw fields or invented old state",()=>{
 const raw=JSON.stringify({hostId,apiVersion:1,projects:[{id:"p",name:"P"}],sessions:[
  {id:"live",projectId:"p",statusReadiness:"ready",status:"working",provisionState:"ready",isTerminated:false,turnStalled:false,activity:{state:"active",lastActivityAt:"2027-01-01T10:00:00Z",turnStalled:true,raw:"PRIVATE"},lastEventAt:"2027-01-01T10:01:00Z",prompt:"PRIVATE"},
  {id:"old",projectId:"p"},
  {id:"invalid",projectId:"p",statusReadiness:"PRIVATE",status:"PRIVATE",isTerminated:"false",activity:{state:"PRIVATE",lastActivityAt:"2027-02-31T10:00:00Z",turnStalled:"yes"},lastEventAt:"PRIVATE"},
 ]});
 const got=verifiedSnapshot(raw,hostId);
 expect(got.sessions).toEqual([
  {id:"live",projectId:"p",statusReadiness:"ready",status:"working",provisionState:"ready",isTerminated:false,activity:{state:"active",lastActivityAt:"2027-01-01T10:00:00Z",turnStalled:true},lastEventAt:"2027-01-01T10:01:00Z"},
  {id:"old",projectId:"p"},{id:"invalid",projectId:"p"}
 ]);
 expect(()=>verifiedSnapshot(raw,"h_00000000-0000-0000-0000-000000000000")).toThrow();
});

it("retains only the known OS family without adding raw host details", () => {
	const base = { hostId, apiVersion: 1, projects: [], sessions: [] };
	for (const family of ["unix", "windows"]) {
		expect(verifiedSnapshot(JSON.stringify({ ...base, osFamily: family, path: "PRIVATE", credentials: "PRIVATE" }), hostId))
			.toEqual({ ...base, osFamily: family });
	}
	for (const family of [undefined, null, "", "PRIVATE", { value: "unix" }]) {
		expect(verifiedSnapshot(JSON.stringify({ ...base, osFamily: family }), hostId)).toEqual(base);
	}
});

const manual = {worker:"s1",generation:"g1",start:true};
const interactive = {session:"s1",generation:"g1",grantId:"grant1",expiresAt:"2027-01-02T10:00:00Z"};

for (const capability of ["manual","interactive"] as const) {
 const state = capability==="manual" ? "exited" : "active";
 const validActivity={state};
 const invalid = [
  ["missing termination",{activity:validActivity}],
  ["null termination",{isTerminated:null,activity:validActivity}],
  ["malformed termination",{isTerminated:"false",activity:validActivity}],
  ["missing activity",{isTerminated:false}],
  ["null activity",{isTerminated:false,activity:null}],
  ["unknown activity",{isTerminated:false,activity:{state:"unknown"}}],
  ["malformed activity",{isTerminated:false,activity:"active"}],
  ["invalid activity state",{isTerminated:false,activity:{state:"unexpected"}}],
  ["explicitly terminated",{isTerminated:true,activity:validActivity}],
 ] as const;
 it.each(invalid)("retains read-only row for %s with "+capability,(_name,facts)=>{
  const raw=JSON.stringify({hostId,apiVersion:1,projects:[{id:"p",name:"P"}],sessions:[{id:"s1",projectId:"p",...facts,[capability]:capability==="manual"?manual:interactive}]});
  const [row]=verifiedSnapshot(raw,hostId).sessions;
  expect(row).toMatchObject({id:"s1",projectId:"p"});
  expect(row?.manual).toBeUndefined();
  expect(row?.interactive).toBeUndefined();
 });
}

it("retains confirmed manual launch, manual reconnect and live interactive only",()=>{
 const raw=JSON.stringify({hostId,apiVersion:1,projects:[{id:"p",name:"P"}],sessions:[
  {id:"s1",projectId:"p",isTerminated:false,activity:{state:"exited"},manual},
  {id:"s2",projectId:"p",isTerminated:false,activity:{state:"active"},manual:{worker:"s2",generation:"manual-claude-g2",start:false}},
  {id:"s3",projectId:"p",isTerminated:false,activity:{state:"active"},interactive:{...interactive,session:"s3"}},
  {id:"s4",projectId:"p",isTerminated:false,statusReadiness:"checking",activity:{state:"exited"},interactive:{...interactive,session:"s4"}},
 ]});
 const rows=verifiedSnapshot(raw,hostId).sessions;
 expect(rows[0]?.manual).toEqual(manual);
 expect(rows[1]?.manual?.start).toBe(false);
 expect(rows[2]?.interactive?.session).toBe("s3");
 expect(rows[3]?.interactive).toBeUndefined();
});

it("retains only a valid standalone shell input generation and drops malformed capability fields", () => {
	const id = "qa-shell-" + "a".repeat(64), inputGeneration = "shell-input-" + "b".repeat(64);
	const base = { hostId, apiVersion: 1, projects: [], sessions: [] };
	expect(verifiedSnapshot(JSON.stringify({...base,shells:[{id,inputGeneration,handle:"PRIVATE"}]}), hostId).shells).toEqual([{id,inputGeneration}]);
	for (const bad of [null, "", "shell-input-"+"B".repeat(64), "PRIVATE", {token:inputGeneration}]) {
		expect(verifiedSnapshot(JSON.stringify({...base,shells:[{id,inputGeneration:bad}]}),hostId).shells).toEqual([{id}]);
	}
});
