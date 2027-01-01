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
