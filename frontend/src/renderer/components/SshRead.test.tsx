import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { SshProjects, SshSidebar } from "./SshRead";
import { useSshHostView } from "../stores/ssh-host-view";
import { useSshRead } from "../stores/ssh-read";
import type { HostSnapshot, SshTarget } from "../../shared/host-snapshot";

const navigate=vi.hoisted(()=>vi.fn());
const terminalState=vi.hoisted(()=>({state:"connecting",attach:vi.fn()}));
vi.mock("../hooks/useTerminalSession",()=>({useTerminalSession:()=>terminalState}));
vi.mock("./XtermTerminal",()=>({XtermTerminal:({focusRequested}:{focusRequested?:boolean})=>
 <textarea data-testid="ssh-xterm" data-focus-requested={String(!!focusRequested)}/> }));
vi.mock("@tanstack/react-router",async original=>({
 ...await original<typeof import("@tanstack/react-router")>(),
 useNavigate:()=>navigate,
}));

const hostId="h_01234567-1234-1234-1234-123456789abc";
const shellId="qa-shell-"+"a".repeat(64);
const target:SshTarget={host:"192.0.2.10",port:22,user:"fixture",profile:"windows-pilot"};
const snapshot:HostSnapshot={hostId,apiVersion:1,projects:[],sessions:[],shells:[{id:shellId}]};
afterEach(()=>{useSshRead.setState({current:null,saved:[],connections:{},failures:{},stale:{},healthViews:{}});useSshHostView.setState({grouping:"project",collapsed:[]});navigate.mockClear();terminalState.state="connecting";vi.unstubAllGlobals();});

it("lists an explicitly selected standalone QA shell independently of sessions",()=>{
 useSshRead.setState({current:{target,snapshot,checkedAt:1}});
 render(<SshProjects hostId={hostId}/>);
 expect(screen.getByText("QA shell (read-only)")).toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"Open terminal"}));
 expect(navigate).toHaveBeenCalledWith({to:"/ssh/$sshHost",params:{sshHost:hostId},search:{project:undefined,session:shellId}});
 expect(screen.queryByRole("button",{name:"New Task"})).not.toBeInTheDocument();
});

it("does not show an unadvertised shell or open a stale deep link",()=>{
 useSshRead.setState({current:{target,snapshot:{...snapshot,shells:[]},checkedAt:1}});
 render(<SshProjects hostId={hostId} session={shellId}/>);
 expect(screen.getByRole("alert")).toBeInTheDocument();
 expect(screen.queryByText("QA shell (read-only)")).not.toBeInTheDocument();
});

it("requires a deliberate click before enabling a scoped Linux terminal input grant",()=>{
 const interactive={session:"worker",generation:"g1",grantId:"grant1",expiresAt:new Date(Date.now()+60_000).toISOString()};
 const snap:HostSnapshot={...snapshot,projects:[{id:"p",name:"P"}],sessions:[{id:"worker",projectId:"p",interactive}]};
 useSshRead.setState({current:{target:{...target,profile:"pilot"},snapshot:snap,checkedAt:1}});
 render(<SshProjects hostId={hostId} project="p" session="worker"/>);
 expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"Enable input"}));
 expect(screen.getByText("Interactive input requested (one connection, up to 5 minutes).")).toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"Disable input"}));
 expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
});

function openPilot(expiresAt=Date.now()+60_000, grant=true){
 const interactive=grant?{session:"worker",generation:"g1",grantId:"grant1",expiresAt:new Date(expiresAt).toISOString()}:undefined;
 const snap:HostSnapshot={...snapshot,projects:[{id:"p",name:"P"}],sessions:[{id:"worker",projectId:"p",interactive}]};
 useSshRead.setState({current:{target:{...target,profile:"pilot"},snapshot:snap,checkedAt:1}});
 vi.stubGlobal("ao",{sshTerminal:{}});
 return render(<SshProjects hostId={hostId} project="p" session="worker"/>);
}

it("hands focus from Enable only after verified attach and uses a contrasting status",async()=>{
 const view=openPilot();
 expect(await screen.findByTestId("ssh-xterm")).toHaveAttribute("data-focus-requested","false");
 const enable=screen.getByRole("button",{name:"Enable input"});
 enable.focus();
 expect(enable).toHaveFocus();
 fireEvent.click(enable);
 expect(await screen.findByTestId("ssh-xterm")).toHaveAttribute("data-focus-requested","false");
 expect(enable).not.toHaveFocus();
 terminalState.state="attached";
 view.rerender(<SshProjects hostId={hostId} project="p" session="worker"/>);
 expect(screen.getByTestId("ssh-xterm")).toHaveAttribute("data-focus-requested","true");
 expect(screen.getByText("Verified interactive input")).toHaveClass("text-foreground");
});

it("explains host-local consent for a pilot worker without a grant",()=>{
 openPilot(Date.now()+60_000,false);
 expect(screen.getByText(/ao remote-host input grant SESSION GENERATION/)).toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
});

it("retires a refused or disconnected interactive worker grant without auto-opening read-only",async()=>{
 const view=openPilot();
 fireEvent.click(screen.getByRole("button",{name:"Enable input"}));
 terminalState.state="error";
 view.rerender(<SshProjects hostId={hostId} project="p" session="worker"/>);
 await waitFor(()=>expect(screen.getByText(/Interactive permission ended or was refused/)).toBeInTheDocument());
 expect(screen.getByText("Unknown")).toBeInTheDocument();
 expect(screen.getByRole("button",{name:"Refresh"})).toBeInTheDocument();
 expect(screen.queryByText("Read-only view of this session's terminal. Typing is disabled.")).not.toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Disable input"})).not.toBeInTheDocument();
 expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument();
});

it("returns to read-only when the known grant expires without automatically renewing",()=>{
 terminalState.state="attached";
 vi.useFakeTimers();
 try {
  openPilot(Date.now()+60_000);
  fireEvent.click(screen.getByRole("button",{name:"Enable input"}));
  expect(screen.getByText("Verified interactive input")).toBeInTheDocument();
  act(()=>vi.advanceTimersByTime(60_000));
  expect(screen.getByText(/Interactive permission expired/)).toBeInTheDocument();
  expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
  expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
 } finally { vi.useRealTimers(); }
});

it("shows three distinctly configured remote hosts plus local; collapse is independent, route remains identity-scoped",()=>{
 const hosts=[{...target,hostId,label:"Windows"},{...target,host:"cli.example.invalid",profile:"pilot" as const,hostId:"h_22222222-2222-2222-2222-222222222222",label:"CLIHost"},{...target,host:"vps.example.invalid",profile:"pilot" as const,hostId:"h_33333333-3333-3333-3333-333333333333",label:"VPS"}];
 useSshRead.setState({saved:hosts,connections:Object.fromEntries(hosts.slice(0,2).map((h,i)=>[h.hostId,{target:h,snapshot:{hostId:h.hostId,apiVersion:1,projects:[{id:"p",name:i?"Linux project":"Windows project"}],sessions:[{id:"same",projectId:"p",statusReadiness:"ready" as const,status:i?"no_signal" as const:"working" as const,activity:{state:i?"idle" as const:"active" as const}}]},checkedAt:1}]))});
 useSshHostView.setState({grouping:"host",collapsed:[]});
 render(<SshSidebar/>);
 expect(screen.getByRole("button",{name:"This computer"})).toHaveAttribute("aria-expanded","true");
 expect(screen.getByRole("button",{name:"Windows"})).toHaveAttribute("aria-expanded","true");
 fireEvent.click(screen.getByRole("button",{name:"Windows"}));
 expect(screen.queryByText("Windows project")).not.toBeInTheDocument();
 expect(screen.getByText("Linux project")).toBeInTheDocument();
 expect(screen.getByText("No signal")).toBeInTheDocument();
 expect(screen.queryByText("Idle")).not.toBeInTheDocument();
 expect(screen.queryByText("Working")).not.toBeInTheDocument();
 expect(screen.getByRole("button",{name:"VPS"})).toBeInTheDocument();
 expect(useSshRead.getState().connections[hostId]).toBeDefined();
 fireEvent.click(screen.getByRole("button",{name:"same"}));
 expect(navigate).toHaveBeenLastCalledWith({to:"/ssh/$sshHost",params:{sshHost:hosts[1].hostId},search:{project:"p",session:"same"}});
 fireEvent.click(screen.getByRole("button",{name:"By project"}));
 expect(screen.getByText(/Windows project/)).toBeInTheDocument();
 expect(screen.getByText(/Linux project/)).toBeInTheDocument();
});

it("hides redundant grouping for local-only and keeps configured offline host in two-host view",()=>{
 const view=render(<SshSidebar/>);expect(screen.queryByRole("button",{name:"By host"})).not.toBeInTheDocument();
 act(()=>useSshRead.setState({saved:[{...target,hostId,label:"Windows"}]}));
 expect(screen.getByRole("button",{name:"By host"})).toBeInTheDocument();
 expect(screen.getByText("Disconnected")).toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"By host"}));
 expect(screen.getByRole("button",{name:"Windows"})).toBeInTheDocument();
 act(()=>useSshRead.setState({saved:[]}));
 expect(screen.queryByRole("button",{name:"By host"})).not.toBeInTheDocument();
 view.unmount();
});

it("shows failed host's last known rows without navigable session actions, unaffected host remains navigable",()=>{
 const other={...target,host:"cli.example.invalid",profile:"pilot" as const,hostId:"h_22222222-2222-2222-2222-222222222222",label:"CLIHost"};
 useSshRead.setState({saved:[{...target,hostId,label:"Windows"},other],failures:{[hostId]:"unverified"},stale:{[hostId]:{projects:[{id:"p",name:"Old Windows project"}],sessions:[{id:"stale session",projectId:"p"}]}},connections:{[other.hostId]:{target:other,snapshot:{hostId:other.hostId,apiVersion:1,projects:[{id:"p",name:"Live Linux project"}],sessions:[{id:"live session",projectId:"p"}]},checkedAt:1}}});
 useSshHostView.setState({grouping:"host",collapsed:[]});
 render(<SshSidebar/>);
 expect(screen.getByText(/Old Windows project.*Unverified/)).toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"stale session"})).not.toBeInTheDocument();
 expect(screen.getByText(/stale session · Unknown/)).toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"live session"}));
 expect(navigate).toHaveBeenLastCalledWith({to:"/ssh/$sshHost",params:{sshHost:other.hostId},search:{project:"p",session:"live session"}});
});


it("selects and connects other hosts while one SSH read stalls, without stale navigation", async()=>{
 const hosts=[{...target,hostId,label:"Windows"},{...target,host:"cli.example.invalid",profile:"pilot" as const,hostId:"h_22222222-2222-2222-2222-222222222222",label:"CLIHost"},{...target,host:"vps.example.invalid",profile:"pilot" as const,hostId:"h_33333333-3333-3333-3333-333333333333",label:"VPS"}];
 const pending=Promise.withResolvers<HostSnapshot>();
 const data=(id:string):HostSnapshot=>({hostId:id,apiVersion:1,projects:[],sessions:[]});
 const original=window.ao;
 try {
  window.ao={...original!,readSshHost:vi.fn((t:SshTarget)=>t.host===target.host?pending.promise:Promise.resolve(data(hosts[2].hostId)))};
  useSshRead.setState({saved:hosts,connections:{[hosts[1].hostId]:{target:hosts[1],snapshot:data(hosts[1].hostId),checkedAt:1}}});
  useSshHostView.setState({grouping:"host",collapsed:[]});
  const view=render(<SshSidebar/>);
  const row=(i:number)=>within(view.container.querySelector(`[data-ssh-host-id="${hosts[i].hostId}"]`)! as HTMLElement);
  fireEvent.click(row(0).getByRole("button",{name:"Connect"}));
  expect(row(0).getByRole("button",{name:"Connect"})).toBeDisabled();
  fireEvent.click(row(1).getByRole("button",{name:"Host"}));
  expect(navigate).toHaveBeenLastCalledWith({to:"/ssh/$sshHost",params:{sshHost:hosts[1].hostId},search:{project:undefined,session:undefined}});
  expect(row(2).getByRole("button",{name:"Connect"})).toBeEnabled();
  fireEvent.click(row(2).getByRole("button",{name:"Connect"}));
  await waitFor(()=>expect(navigate).toHaveBeenLastCalledWith({to:"/ssh/$sshHost",params:{sshHost:hosts[2].hostId},search:{project:undefined,session:undefined}}));
  await act(async()=>{pending.resolve(data(hostId));await pending.promise;});
  expect(navigate).toHaveBeenLastCalledWith({to:"/ssh/$sshHost",params:{sshHost:hosts[2].hostId},search:{project:undefined,session:undefined}});
  expect(useSshRead.getState().connections[hostId]).toBeDefined();
 } finally {window.ao=original;pending.resolve(data(hostId));}
});

it("shows authoritative worker state without marking an old or checking snapshot idle",()=>{
 const snap={...snapshot,projects:[{id:"p",name:"P"}],sessions:[
  {id:"live",projectId:"p",statusReadiness:"ready",activity:{state:"active",lastActivityAt:"2027-01-01T10:00:00Z"}},
  {id:"stalled",projectId:"p",statusReadiness:"ready",status:"working",activity:{state:"active",lastActivityAt:"2027-01-01T10:00:00Z",turnStalled:true}},
  {id:"silent",projectId:"p",statusReadiness:"ready",status:"no_signal",activity:{state:"idle"}},
  {id:"old",projectId:"p"},
  {id:"checking",projectId:"p",statusReadiness:"checking",activity:{state:"active"}},
 ]} as HostSnapshot;
 useSshRead.setState({current:{target,snapshot:snap,checkedAt:1}});
 render(<SshProjects hostId={hostId} project="p"/>);
 expect(within(screen.getByText("p · live").closest("li")!).getByText("Working")).toBeInTheDocument();
 expect(within(screen.getByText("p · live").closest("li")!).getByText(/Last activity:/)).toBeInTheDocument();
 const stalledRow=within(screen.getByText("p · stalled").closest("li")!);
 expect(stalledRow.getByText("No signs of life")).toBeInTheDocument();
 expect(stalledRow.getByText(/Last activity:/)).toBeInTheDocument();
 expect(stalledRow.queryByText("Working")).not.toBeInTheDocument();
 expect(within(screen.getByText("p · silent").closest("li")!).getByText("No signal")).toBeInTheDocument();
 expect(within(screen.getByText("p · old").closest("li")!).getByText("Unknown")).toBeInTheDocument();
 expect(within(screen.getByText("p · checking").closest("li")!).getByText("Unknown")).toBeInTheDocument();
});

it("shows derived terminal status in compact and detailed rows without changing recorded activity",()=>{
 const recordedActivity={state:"idle" as const,lastActivityAt:"2027-01-01T10:00:00Z"};
 const snap:HostSnapshot={...snapshot,projects:[{id:"p",name:"P"}],sessions:[
  {id:"observed-working",projectId:"p",statusReadiness:"ready",status:"working",isTerminated:false,activity:recordedActivity},
  {id:"observed-prompt",projectId:"p",statusReadiness:"ready",status:"needs_input",isTerminated:false,activity:recordedActivity},
  {id:"checking-worker",projectId:"p",statusReadiness:"checking",status:"working",isTerminated:false,activity:recordedActivity},
  {id:"legacy-worker",projectId:"p",statusReadiness:"ready",status:"working",activity:recordedActivity},
  {id:"ended-worker",projectId:"p",statusReadiness:"ready",status:"working",isTerminated:true,activity:recordedActivity},
 ]};
 const saved={...target,hostId,label:"CLIHost"};
 const connection={target:saved,snapshot:snap,checkedAt:1};
 useSshRead.setState({saved:[saved],current:connection,connections:{[hostId]:connection}});
 useSshHostView.setState({grouping:"host",collapsed:[]});
 terminalState.attach.mockClear();
 const sidebar=render(<SshSidebar/>);
 const compact=(id:string)=>within(screen.getByRole("button",{name:id}).closest("div")! as HTMLElement);
 expect(compact("observed-working").getByText("Working")).toBeInTheDocument();
 expect(compact("observed-prompt").getByText("Input needed")).toBeInTheDocument();
 expect(compact("observed-working").queryByText("Idle")).not.toBeInTheDocument();
 expect(compact("observed-prompt").queryByText("Idle")).not.toBeInTheDocument();
 expect(compact("checking-worker").getByText("Unknown")).toBeInTheDocument();
 expect(compact("legacy-worker").getByText("Idle")).toBeInTheDocument();
 expect(compact("ended-worker").getByText("Session terminated")).toBeInTheDocument();
 sidebar.unmount();
 render(<SshProjects hostId={hostId} project="p"/>);
 const detail=(id:string)=>within(screen.getByText("p · "+id).closest("li")!);
 expect(detail("observed-working").getByText("Working")).toBeInTheDocument();
 expect(detail("observed-prompt").getByText("Input needed")).toBeInTheDocument();
 expect(detail("observed-working").queryByText("Idle")).not.toBeInTheDocument();
 expect(detail("observed-prompt").queryByText("Idle")).not.toBeInTheDocument();
 expect(detail("observed-working").getByText(/Last activity:/)).toHaveTextContent(new Date(recordedActivity.lastActivityAt).toLocaleString());
 expect(useSshRead.getState().connections[hostId].snapshot.sessions[0].activity).toBe(recordedActivity);
 expect(terminalState.attach).not.toHaveBeenCalled();
});

it("never opens the terminal or displays input instructions for a known ended worker",()=>{
 const snap={...snapshot,projects:[{id:"p",name:"P"}],sessions:[
  {id:"exited",projectId:"p",statusReadiness:"ready",activity:{state:"exited"},interactive:{session:"exited",generation:"g1",grantId:"grant1",expiresAt:new Date(Date.now()+60_000).toISOString()}},
  {id:"terminated",projectId:"p",isTerminated:true,statusReadiness:"checking",activity:{state:"active"}},
  {id:"checking-exit",projectId:"p",isTerminated:false,statusReadiness:"checking",activity:{state:"exited"},interactive:{session:"checking-exit",generation:"g1",grantId:"grant2",expiresAt:new Date(Date.now()+60_000).toISOString()}},
 ]} as HostSnapshot;
 useSshRead.setState({current:{target:{...target,profile:"pilot"},snapshot:snap,checkedAt:1}});
 const open=vi.fn();
 vi.stubGlobal("ao",{sshTerminal:{open}});
 terminalState.attach.mockClear();
 const view=render(<SshProjects hostId={hostId} project="p" session="exited"/>);
 expect(screen.getByText("Agent exited")).toBeInTheDocument();
 expect(screen.getByText(/Saved output, Resume and Archive are not available/)).toBeInTheDocument();
 expect(screen.queryByText(/ao remote-host input grant/)).not.toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
 expect(open).not.toHaveBeenCalled(); expect(terminalState.attach).not.toHaveBeenCalled();
 view.rerender(<SshProjects hostId={hostId} project="p" session="terminated"/>);
 expect(screen.getByText("Session terminated")).toBeInTheDocument();
 expect(open).not.toHaveBeenCalled(); expect(terminalState.attach).not.toHaveBeenCalled();
 view.rerender(<SshProjects hostId={hostId} project="p" session="checking-exit"/>);
 expect(screen.getByText("Unknown")).toBeInTheDocument();
 expect(screen.getByText(/Saved output, Resume and Archive are not available/)).toBeInTheDocument();
 expect(screen.queryByText(/ao remote-host input grant/)).not.toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
 expect(open).not.toHaveBeenCalled(); expect(terminalState.attach).not.toHaveBeenCalled();
});

it("shows a disconnected host's own safe diagnostic in Details without attaching another host",()=>{
 const other={...target,host:"other.invalid",profile:"pilot" as const,hostId:"h_22222222-2222-2222-2222-222222222222",label:"Other"};
 const details=`ssh: connect to host ${target.host} port ${target.port}: Connection refused`;
 useSshRead.setState({saved:[{...target,hostId,label:"Windows"},other],failures:{[hostId]:{kind:"diagnostic",stage:"ssh",exitCode:255,details},[other.hostId]:"unverified"}});
 render(<SshSidebar catalogReady={false}/>);
 const row=screen.getByRole("button",{name:"Windows"}).closest("[data-ssh-host-id]")!;
 expect(within(row as HTMLElement).getByText("Show details")).toBeInTheDocument();
 expect(within(row as HTMLElement).getByText(details)).toBeInTheDocument();
 expect(within(screen.getByRole("button",{name:"Other"}).closest("[data-ssh-host-id]")! as HTMLElement).queryByText(details)).not.toBeInTheDocument();
});

it("allows only one explicit Windows shell warning per verified attachment and returns to read-only", async () => {
	const inputGeneration="shell-input-"+"b".repeat(64), authorizeShellInput=vi.fn(async()=>true), cancelShellInput=vi.fn();
	const snap={...snapshot,shells:[{id:shellId,inputGeneration}]};
	const original=window.ao;
	try {
		vi.stubGlobal("ao",{...original,sshTerminal:{...original?.sshTerminal,authorizeShellInput,cancelShellInput}});
		useSshRead.setState({current:{target,snapshot:snap,checkedAt:1}});
		render(<SshProjects hostId={hostId} session={shellId}/>);
		expect(authorizeShellInput).not.toHaveBeenCalled();
		expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
		fireEvent.click(screen.getByRole("button",{name:"Enable input"}));
		expect(await screen.findByRole("button",{name:"Disable input"})).toBeInTheDocument();
		expect(authorizeShellInput).toHaveBeenCalledExactlyOnceWith(target,shellId);
		expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
		fireEvent.click(screen.getByRole("button",{name:"Disable input"}));
		expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
		expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
		expect(cancelShellInput).toHaveBeenCalledWith(target);
		expect(authorizeShellInput).toHaveBeenCalledTimes(1);
	} finally {vi.unstubAllGlobals();}
});

it.each(["error", "exited", "reattaching"])("retires only ordinary worker evidence after %s; refresh and human Open are separate", async state => {
	const hostB = "h_22222222-2222-2222-2222-222222222222";
	const first = { ...target, profile: "pilot" as const };
	const second = { ...first, host: "other.example.invalid" };
	const grant = { session: "same", generation: "g1", grantId: "grant1", expiresAt: new Date(Date.now()+60_000).toISOString() };
	const a: HostSnapshot = { hostId, apiVersion: 1, projects: [{ id: "p", name: "Project A" }], sessions: [{ id: "same", projectId: "p", statusReadiness: "ready", status: "working", isTerminated: false, activity: { state: "active" }, interactive: grant }] };
	const b: HostSnapshot = { ...a, hostId: hostB, projects: [{ id: "p", name: "Project B" }] };
	const ca = { target: first, snapshot: a, checkedAt: 123 };
	const cb = { target: second, snapshot: b, checkedAt: 123 };
	const read = vi.fn().mockResolvedValue(a);
	vi.stubGlobal("ao", { sshTerminal: {}, readSshHost: read });
	useSshRead.setState({ current: ca, connections: { [hostId]: ca, [hostB]: cb }, saved: [{ ...first, hostId }, { ...second, hostId: hostB }] });
	terminalState.state = "attached";
	const tree = () => <><SshSidebar catalogReady={false}/><SshProjects hostId={hostId} project="p" session="same"/></>;
	const view = render(tree());
	expect(await screen.findByTestId("ssh-xterm")).toBeInTheDocument();
	expect(screen.getByRole("button", { name: "Enable input" })).toBeInTheDocument();
	fireEvent.click(screen.getByRole("button", { name: "Enable input" }));
	terminalState.state = state;
	view.rerender(tree());
	await waitFor(() => expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument());
	expect(screen.getAllByText("Unknown").length).toBeGreaterThanOrEqual(2);
	expect(screen.getByText("Working")).toBeInTheDocument(); // Unaffected host B.
	expect(screen.queryByRole("button", { name: "Enable input" })).not.toBeInTheDocument();
	expect(screen.queryByRole("button", { name: "Open terminal" })).not.toBeInTheDocument();
	expect(useSshRead.getState().connections[hostId].snapshot).toBe(a);
	expect(useSshRead.getState().connections[hostId].checkedAt).toBe(123);
	expect(useSshRead.getState().connections[hostB]).toBe(cb);
	expect(read).not.toHaveBeenCalled(); // Evidence loss is not a host probe.
	terminalState.state = "connecting";
	const now = vi.spyOn(Date,"now").mockReturnValue(123);
	try { fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
		await waitFor(() => expect(read).toHaveBeenCalledExactlyOnceWith(first, hostId));
		expect(await screen.findByRole("button", { name: "Open terminal" })).toBeInTheDocument();
		expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument();
		expect(useSshRead.getState().connections[hostId].checkedAt).toBe(123);
		expect(useSshRead.getState().connections[hostId]).not.toBe(ca);
		fireEvent.click(screen.getByRole("button", { name: "Open terminal" }));
		expect(await screen.findByTestId("ssh-xterm")).toBeInTheDocument();
		expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
		expect(screen.queryByRole("button", { name: "Enable input" })).not.toBeInTheDocument(); // Same consumed grant, no replay.
	} finally { now.mockRestore(); }
});

it("retires the still-active pane after a newer equal-time snapshot without invalidating new worker facts", async () => {
	const first = { ...target, profile: "pilot" as const };
	const grant = { session: "same", generation: "g1", grantId: "grant1", expiresAt: new Date(Date.now()+60_000).toISOString() };
	const a: HostSnapshot = { hostId, apiVersion: 1, projects: [{ id: "p", name: "P" }], sessions: [{ id: "same", projectId: "p", statusReadiness: "ready", status: "working", isTerminated: false, activity: { state: "active" }, interactive: grant }] };
	const old = { target: first, snapshot: a, checkedAt: 123 };
	const fresh = { target: first, snapshot: { ...a, sessions: a.sessions.map(s => ({ ...s })) }, checkedAt: 123 };
	const read = vi.fn();
	vi.stubGlobal("ao", { sshTerminal: {}, readSshHost: read });
	useSshRead.setState({ current: old, connections: { [hostId]: old } });
	terminalState.state = "attached";
	const tree = () => <SshProjects hostId={hostId} project="p" session="same"/>;
	const view = render(tree());
	expect(await screen.findByTestId("ssh-xterm")).toBeInTheDocument();
	fireEvent.click(screen.getByRole("button", { name: "Enable input" }));
	expect(screen.getByText("Verified interactive input")).toBeInTheDocument();
	act(() => useSshRead.setState({ current: fresh, connections: { [hostId]: fresh } }));
	expect(screen.getByTestId("ssh-xterm")).toBeInTheDocument();
	terminalState.state = "error";
	view.rerender(tree());
	await waitFor(() => expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument());
	expect(screen.getByText("Working")).toBeInTheDocument(); // The newer observation is still authoritative.
	expect(screen.queryByText("Unknown")).not.toBeInTheDocument();
	expect(useSshRead.getState().connections[hostId]).toBe(fresh);
	expect(useSshRead.getState().connections[hostId].snapshot).toBe(fresh.snapshot);
	expect(read).not.toHaveBeenCalled();
	expect(screen.queryByRole("button", { name: "Enable input" })).not.toBeInTheDocument();
	expect(screen.queryByText("Verified interactive input")).not.toBeInTheDocument();
	terminalState.state = "connecting";
	fireEvent.click(screen.getByRole("button", { name: "Open terminal" }));
	expect(await screen.findByTestId("ssh-xterm")).toBeInTheDocument();
	expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
	expect(screen.queryByRole("button", { name: "Enable input" })).not.toBeInTheDocument();
});

const healthBinding = { hostId, targetKey: "windows-pilot:fixture@192.0.2.10:22", epoch: 5 };
function healthFixture(phase: "connected" | "reconnecting-silent" | "unreachable" | "reachable-needs-verification" = "connected") {
 const connection={target,snapshot,checkedAt:1,healthBinding};
 const health={binding:healthBinding,phase,needsFreshVerification:phase!=="connected",
  ...(phase==="reconnecting-silent" || phase==="unreachable" ? {failure:"unanswered" as const} : {})};
 useSshRead.setState({current:connection,connections:{[hostId]:connection},healthViews:{[hostId]:health}});
 vi.stubGlobal("ao",{sshTerminal:{}});
 return connection;
}
function setHealth(phase:"reconnecting-silent"|"unreachable"|"reachable-needs-verification"){
 act(()=>useSshRead.setState({healthViews:{[hostId]:{binding:healthBinding,phase,needsFreshVerification:true,
  ...(phase==="reachable-needs-verification"?{}:{failure:"unanswered" as const})}}}));
}
it("keeps the already attached exact QA shell across a soft miss but natural EOF retires it",async()=>{
 healthFixture();
 terminalState.state="attached";
 const view=render(<SshProjects hostId={hostId} session={shellId}/>);
 const pane=await screen.findByTestId("ssh-xterm");
 setHealth("reconnecting-silent");
 expect(screen.getByTestId("ssh-xterm")).toBe(pane);
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
 terminalState.state="error";
 view.rerender(<SshProjects hostId={hostId} session={shellId}/>);
 await waitFor(()=>expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument());
 expect(screen.getByRole("button",{name:"Refresh"})).toBeInTheDocument();
});
it("never opens a stale deep link without an already attached exact pane",()=>{
 healthFixture("reconnecting-silent");
 terminalState.state="attached";
 render(<SshProjects hostId={hostId} session={shellId}/>);
 expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument();
 expect(screen.getByRole("button",{name:"Refresh"})).toBeInTheDocument();
});
it("never remounts an old shell on passive recovery after hard local retirement",async()=>{
 healthFixture();
 terminalState.state="attached";
 render(<SshProjects hostId={hostId} session={shellId}/>);
 await screen.findByTestId("ssh-xterm");
 setHealth("unreachable");
 expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument();
 setHealth("reachable-needs-verification");
 expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument();
 expect(screen.getByRole("button",{name:"Refresh"})).toBeInTheDocument();
});

it.each(["missing", "ended"])("leaving attached shell for %s worker clears retention before stale return", async kind => {
 const connection = healthFixture();
 if (kind === "ended") {
  connection.snapshot = { ...connection.snapshot, projects: [{ id: "p", name: "P" }], sessions: [{ id: "ended", projectId: "p", isTerminated: true, statusReadiness: "ready", status: "terminated" }] };
 }
 terminalState.state = "attached";
 const view = render(<SshProjects hostId={hostId} session={shellId}/>);
 await screen.findByTestId("ssh-xterm");
 setHealth("reconnecting-silent");
 expect(screen.getByTestId("ssh-xterm")).toBeInTheDocument();
 view.rerender(<SshProjects hostId={hostId} project="p" session={kind}/>);
 expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument();
 view.rerender(<SshProjects hostId={hostId} session={shellId}/>);
 expect(screen.queryByTestId("ssh-xterm")).not.toBeInTheDocument();
 expect(screen.getByRole("button",{name:"Refresh"})).toBeInTheDocument();
});
