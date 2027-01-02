import { expect, it, vi } from "vitest";
import { checkKnownSshHealth, cancelSshRead, disconnectSsh, invalidateSshWorkerTerminal, readSsh, useSshRead, type SshRead } from "./ssh-read";
import { effectiveRemoteWorker, type RemoteWorkerTerminalBinding } from "../lib/remote-worker-terminal-invalidation";
import type { HostSnapshot, SshAutoRequest, SshAutoReply, SshTarget } from "../../shared/host-snapshot";

it("drops cached projects and ignores late reads after disconnect", async () => {
	const target = { host: "127.0.0.1", port: 22, user: "fixture" };
	const pending = Promise.withResolvers<HostSnapshot>();
	const data: HostSnapshot = { hostId: "fixture", apiVersion: 1, projects: [{ id: "one", name: "One" }], sessions: [] };
	const original = window.ao;
	try {
		window.ao = { ...original!, readSshHost: vi.fn().mockResolvedValueOnce(data).mockReturnValueOnce(pending.promise) };
		await readSsh(target);
		expect(useSshRead.getState().current?.snapshot).toEqual(data);
		const refresh = readSsh(target);
		disconnectSsh();
		pending.resolve(data);
		expect(await refresh).toBeUndefined();
		expect(useSshRead.getState().current).toBeNull();
	} finally {
		window.ao = original;
		disconnectSsh();
	}
});

it("passes the explicit catalog pin and refuses a conflicting reply", async () => {
	const target = { host: "127.0.0.1", port: 17843, user: "fixture" };
	const expected = "h_11111111-1111-1111-1111-111111111111";
	const readSshHost = vi.fn(async () => ({ hostId: "h_22222222-2222-2222-2222-222222222222", apiVersion: 1 as const, projects: [], sessions: [] }));
	const original = window.ao;
	try {
		window.ao = { ...original!, readSshHost };
		expect(await readSsh(target, expected)).toBeNull();
		expect(readSshHost).toHaveBeenCalledWith(target, expected);
		expect(useSshRead.getState().current).toBeNull();
	} finally { window.ao = original; disconnectSsh(); }
});

it("keeps independent hosts, does not select a tardy older response, and ignores late read on disconnected host",async()=>{
 const first={host:"first.invalid",port:22,user:"fixture",profile:"pilot" as const};
 const second={...first,host:"second.invalid"};
 const a={hostId:"a",apiVersion:1 as const,projects:[],sessions:[]}; const b={...a,hostId:"b"};
 const late=Promise.withResolvers<HostSnapshot>(); const original=window.ao;
 try {
  useSshRead.setState({current:null,saved:[],connections:{},failures:{},stale:{}});
  window.ao={...original!,readSshHost:vi.fn().mockReturnValueOnce(late.promise).mockResolvedValueOnce(b).mockResolvedValueOnce(a)};
  const pending=readSsh(first);await readSsh(second);late.resolve(a);await pending;
  expect(useSshRead.getState().current?.snapshot.hostId).toBe("b");
  expect(Object.keys(useSshRead.getState().connections).sort()).toEqual(["a","b"]);
  disconnectSsh("a");expect(useSshRead.getState().connections.a).toBeUndefined();expect(useSshRead.getState().connections.b).toBeDefined();
 } finally {window.ao=original;disconnectSsh();useSshRead.setState({saved:[],failures:{}});}
});

it("retains only stale display rows during failure, restores same host, and ignores out-of-order replies", async () => {
 const first={host:"first.invalid",port:22,user:"fixture",profile:"pilot" as const};
 const second={...first,host:"second.invalid"};
 const a={hostId:"a",apiVersion:1 as const,projects:[{id:"p",name:"Old project"}],sessions:[{id:"same",projectId:"p"}]}, b={...a,hostId:"b"};
 const newer={...a,projects:[{id:"p",name:"New project"}]};
 const lateFailure=Promise.withResolvers<HostSnapshot|null>(), lateSuccess=Promise.withResolvers<HostSnapshot>();
 const original=window.ao;
 try {
  useSshRead.setState({current:null,saved:[{...first,hostId:"a"},{...second,hostId:"b"}],connections:{},failures:{},stale:{}});
  window.ao={...original!,readSshHost:vi.fn().mockResolvedValueOnce(a).mockResolvedValueOnce(b).mockResolvedValueOnce(null).mockReturnValueOnce(lateFailure.promise).mockResolvedValueOnce(newer).mockReturnValueOnce(lateSuccess.promise).mockResolvedValueOnce(null)};
  await readSsh(first,"a"); await readSsh(second,"b");
  expect(await readSsh(first,"a")).toBeNull();
  expect(useSshRead.getState().connections.a).toBeUndefined();
  expect(useSshRead.getState().stale.a).toEqual({projects:a.projects,sessions:a.sessions});
  expect(useSshRead.getState().connections.b?.snapshot).toEqual(b);
  expect(useSshRead.getState().saved).toHaveLength(2);
  const old=readSsh(first,"a");await readSsh(first,"a");lateFailure.resolve(null);expect(await old).toBeUndefined();
  expect(useSshRead.getState().connections.a?.snapshot).toEqual(newer);expect(useSshRead.getState().stale.a).toBeUndefined();
  const previous=readSsh(first,"a");await readSsh(first,"a");lateSuccess.resolve(a);expect(await previous).toBeUndefined();
  expect(useSshRead.getState().connections.a).toBeUndefined();expect(useSshRead.getState().stale.a?.projects).toEqual(newer.projects);
  expect(useSshRead.getState().connections.b?.snapshot).toEqual(b);
 } finally {window.ao=original;disconnectSsh();useSshRead.setState({saved:[],failures:{},stale:{}});}
});

 it("canceling a connection form does not cancel another host's pending read", async()=>{
 const a={host:"a.invalid",port:22,user:"fixture",profile:"pilot" as const},b={...a,host:"b.invalid"};
 const first=Promise.withResolvers<HostSnapshot>(),second=Promise.withResolvers<HostSnapshot>(), original=window.ao;
 try {
 window.ao={...original!,readSshHost:vi.fn().mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)};
 const readA=readSsh(a),readB=readSsh(b);cancelSshRead(a);
 first.resolve({hostId:"a",apiVersion:1,projects:[],sessions:[]});second.resolve({hostId:"b",apiVersion:1,projects:[],sessions:[]});
 expect(await readA).toBeUndefined();expect((await readB)?.hostId).toBe("b");
 } finally {window.ao=original;disconnectSsh();}
 });

it("delivers one current diagnostic callback and suppresses a late lookup after cancellation",async()=>{
 const target={host:"first.invalid",port:22,user:"fixture",profile:"pilot" as const};
 const diagnostic={kind:"diagnostic",stage:"ssh",exitCode:255,details:"ssh: connect to host first.invalid port 22: Connection refused"} as const;
 const late=Promise.withResolvers<typeof diagnostic>();
 const original=window.ao,onFailure=vi.fn();
 const sshHostFailure=vi.fn().mockResolvedValueOnce(diagnostic).mockReturnValueOnce(late.promise);
 try {
  window.ao={...original!,readSshHost:vi.fn(async()=>null),sshHostFailure};
  expect(await readSsh(target,undefined,undefined,onFailure)).toBeNull();
  expect(onFailure).toHaveBeenCalledExactlyOnceWith(diagnostic);
  expect(sshHostFailure).toHaveBeenCalledTimes(1);
  expect(useSshRead.getState().current).toBeNull();
  onFailure.mockClear();
  const retry=readSsh(target,undefined,undefined,onFailure);
  await vi.waitFor(()=>expect(sshHostFailure).toHaveBeenCalledTimes(2));
  cancelSshRead(target);
  late.resolve(diagnostic);
  expect(await retry).toBeUndefined();
  expect(onFailure).not.toHaveBeenCalled();
 } finally {window.ao=original;disconnectSsh();}
});

it("clears only the retried/disconnected host diagnostic without losing another host's failure",async()=>{
 const a={host:"a.invalid",port:22,user:"fixture",profile:"pilot" as const},b={...a,host:"b.invalid"};
 const fail=(host:string)=>({kind:"diagnostic",stage:"ssh",exitCode:255,details:`ssh: connect to host ${host} port 22: Connection refused`} as const);
 const pending=Promise.withResolvers<null>(),original=window.ao,callback=vi.fn();
 try {
  useSshRead.setState({saved:[{...a,hostId:"a"},{...b,hostId:"b"}],failures:{a:fail(a.host),b:fail(b.host)}});
  window.ao={...original!,readSshHost:vi.fn().mockReturnValueOnce(pending.promise),sshHostFailure:vi.fn(async()=>fail(a.host))};
  const retry=readSsh(a,"a",undefined,callback);
  expect(useSshRead.getState().failures.a).toBeUndefined();
  expect(useSshRead.getState().failures.b).toEqual(fail(b.host));
  disconnectSsh("a");pending.resolve(null);expect(await retry).toBeUndefined();
  expect(callback).not.toHaveBeenCalled();
  expect(useSshRead.getState().failures.a).toBeUndefined();
  expect(useSshRead.getState().failures.b).toEqual(fail(b.host));
  disconnectSsh();expect(useSshRead.getState().failures).toEqual({});
 } finally {window.ao=original;disconnectSsh();useSshRead.setState({saved:[],failures:{}});}
});

it("invalidates only the exact selected worker evidence and preserves raw verified data on refresh", async () => {
	const hostA = "h_11111111-1111-1111-1111-111111111111", hostB = "h_22222222-2222-2222-2222-222222222222";
	const first = { host: "a.invalid", port: 22, user: "fixture", profile: "pilot" as const };
	const second = { ...first, host: "b.invalid" };
	const data = (hostId: string): HostSnapshot => ({ hostId, apiVersion: 1, projects: [{ id: "p", name: "P" }], sessions: [{ id: "same", projectId: "p", isTerminated: false, statusReadiness: "ready", status: "working", activity: { state: "active" } }] });
	const a: SshRead = { target: first, snapshot: data(hostA), checkedAt: 123 };
	const b: SshRead = { target: second, snapshot: data(hostB), checkedAt: 123 };
	const evidence: RemoteWorkerTerminalBinding = { kind: "worker", connection: a, hostId: hostA, workerId: "same" };
	const original = window.ao;
	try {
		useSshRead.setState({ current: a, connections: { [hostA]: a, [hostB]: b }, saved: [], failures: {}, stale: {} });
		expect(invalidateSshWorkerTerminal(evidence, evidence)).toBe(true);
		const after = useSshRead.getState();
		expect(after.current).toBe(after.connections[hostA]);
		expect(after.current?.snapshot).toBe(a.snapshot);
		expect(after.current?.checkedAt).toBe(123);
		expect(effectiveRemoteWorker(after.connections[hostA], "same")?.activity?.state).toBe("unknown");
		expect(after.connections[hostB]).toBe(b);
		expect(effectiveRemoteWorker(b, "same")?.status).toBe("working");
		window.ao = { ...original!, readSshHost: vi.fn().mockResolvedValue(a.snapshot), listSshHosts: undefined };
		const now = vi.spyOn(Date, "now").mockReturnValue(123);
		try { await readSsh(first, hostA); } finally { now.mockRestore(); }
		const fresh = useSshRead.getState().connections[hostA];
		expect(fresh.checkedAt).toBe(123);
		expect(fresh).not.toBe(a);
		expect(effectiveRemoteWorker(fresh, "same")?.status).toBe("working");
		expect(invalidateSshWorkerTerminal(evidence, evidence)).toBe(false);
		expect(useSshRead.getState().connections[hostA]).toBe(fresh);
		expect(useSshRead.getState().connections[hostB]).toBe(b);
	} finally { window.ao = original; disconnectSsh(); }
});

it("publishes only the concrete Auto result and ignores a late cancelled or foreign result", async () => {
	const request: SshAutoRequest = { host: "auto.example.invalid", port: 2222, user: "fixture", profile: "auto" };
	const target: SshTarget = { ...request, profile: "windows-pilot" };
	const snapshot: HostSnapshot = { hostId: "h_11111111-1111-1111-1111-111111111111", apiVersion: 1, osFamily: "windows", projects: [], sessions: [] };
	const pending = Promise.withResolvers<SshAutoReply>();
	const readSshAuto = vi.fn().mockReturnValueOnce(pending.promise).mockResolvedValueOnce({target: {...target, host: "foreign.example.invalid"}, snapshot}).mockResolvedValueOnce({target, snapshot});
	const cancelSshAuto = vi.fn();
	const original = window.ao;
	try {
		window.ao = { ...original!, readSshAuto, cancelSshAuto, listSshHosts: undefined };
		const discarded = readSsh(request);
		cancelSshRead(request);
		pending.resolve({target, snapshot});
		expect(await discarded).toBeUndefined();
		expect(cancelSshAuto).toHaveBeenCalledExactlyOnceWith(request);
		expect(useSshRead.getState().current).toBeNull();
		expect(await readSsh(request)).toBeNull();
		expect(useSshRead.getState().current).toBeNull();
		expect(await readSsh(request)).toEqual(snapshot);
		expect(useSshRead.getState().current?.target).toEqual(target);
		expect(useSshRead.getState().current?.target.profile).toBe("windows-pilot");
	} finally { window.ao = original; disconnectSsh(); }
});

it("bound read atomically adopts a newer independent binding and passive health retains connection identity", async () => {
	const target = { host: "fixture.invalid", user: "fixture", port: 22, profile: "pilot" as const };
	const hostId = "h_11111111-1111-1111-1111-111111111111";
	const snapshot = { apiVersion: 1, hostId, projects: [], sessions: [] };
	const firstBinding = { hostId, targetKey: "pilot:fixture@fixture.invalid:22", epoch: 1 };
	const nextBinding = { ...firstBinding, epoch: 2 };
	const view = (binding: typeof firstBinding) => ({ binding, phase: "connected" as const, needsFreshVerification: false });
	const hold = Promise.withResolvers<unknown>();
	const original = window.ao;
	try {
		const readSshBound = vi.fn().mockResolvedValueOnce({ target, snapshot, health: view(firstBinding) }).mockResolvedValueOnce({ target, snapshot, health: view(nextBinding) });
		const checkSshHealth = vi.fn().mockResolvedValueOnce({ binding: firstBinding, phase: "reconnecting-silent", needsFreshVerification: true, failure: "unanswered" }).mockReturnValueOnce(hold.promise);
		window.ao = { ...original!, readSshBound, sshHealth: vi.fn(), checkSshHealth, readSshHost: vi.fn() };
		await readSsh(target);
		const selected = useSshRead.getState().current;
		expect(selected?.healthBinding).toEqual(firstBinding);
		await checkKnownSshHealth(hostId);
		expect(useSshRead.getState().current).toBe(selected);
		expect(useSshRead.getState().healthViews?.[hostId]?.phase).toBe("reconnecting-silent");
		const late = checkKnownSshHealth(hostId);
		await readSsh(target);
		hold.resolve({ binding: firstBinding, phase: "unreachable", needsFreshVerification: true, failure: "unanswered" });
		await late;
		expect(useSshRead.getState().current?.healthBinding).toEqual(nextBinding);
		expect(useSshRead.getState().healthViews?.[hostId]?.phase).toBe("connected");
		expect(window.ao.readSshHost).not.toHaveBeenCalled();
	} finally { window.ao = original; disconnectSsh(); }
});

it("partial or malformed bound bridge never falls back to a legacy read", async () => {
	const target = { host: "fixture.invalid", user: "fixture", port: 22, profile: "pilot" as const };
	const original = window.ao;
	try {
		const readSshHost = vi.fn();
		window.ao = { ...original!, readSshHost, readSshBound: vi.fn() };
		expect(await readSsh(target)).toBeNull();
		expect(readSshHost).not.toHaveBeenCalled();
		expect(useSshRead.getState().current).toBeNull();
	} finally { window.ao = original; disconnectSsh(); }
});

it("fresh Auto strengthens the own catalog pin without dropping its atomic bound snapshot", async () => {
	const target = { host: "fixture.invalid", user: "fixture", port: 22, profile: "pilot" as const };
	const hostId = "h_11111111-1111-1111-1111-111111111111";
	const snapshot = { apiVersion: 1, hostId, osFamily: "unix" as const, projects: [], sessions: [] };
	const binding = { hostId, targetKey: "pilot:fixture@fixture.invalid:22", epoch: 5 };
	const original = window.ao;
	try {
		useSshRead.setState({ saved: [{ ...target, hostId }] });
		window.ao = { ...original!, readSshBound: vi.fn().mockResolvedValue({ target, snapshot, autoOSFamily: "unix", health: { binding, phase: "connected", needsFreshVerification: false } }), sshHealth: vi.fn(), checkSshHealth: vi.fn(), listSshHosts: vi.fn().mockResolvedValue([{ ...target, hostId, autoOSFamily: "unix" }]) };
		expect(await readSsh({ ...target, profile: "auto" }, hostId)).toEqual(snapshot);
		expect(useSshRead.getState().current?.healthBinding).toEqual(binding);
		expect(useSshRead.getState().current?.catalogAutoOSFamily).toBe("unix");
	} finally { window.ao = original; disconnectSsh(); useSshRead.setState({ saved: [] }); }
});
