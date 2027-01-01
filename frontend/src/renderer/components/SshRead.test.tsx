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
afterEach(()=>{useSshRead.setState({current:null,saved:[],connections:{},failures:{},stale:{}});useSshHostView.setState({grouping:"project",collapsed:[]});navigate.mockClear();terminalState.state="connecting";vi.unstubAllGlobals();});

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

it("returns a refused or disconnected interactive grant to read-only without reusing it",async()=>{
 const view=openPilot();
 fireEvent.click(screen.getByRole("button",{name:"Enable input"}));
 terminalState.state="error";
 view.rerender(<SshProjects hostId={hostId} project="p" session="worker"/>);
 await waitFor(()=>expect(screen.getByText(/Interactive permission ended or was refused/)).toBeInTheDocument());
 expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Disable input"})).not.toBeInTheDocument();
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
 useSshRead.setState({saved:hosts,connections:Object.fromEntries(hosts.slice(0,2).map((h,i)=>[h.hostId,{target:h,snapshot:{hostId:h.hostId,apiVersion:1,projects:[{id:"p",name:i?"Linux project":"Windows project"}],sessions:[{id:"same",projectId:"p"}]},checkedAt:1}]))});
 useSshHostView.setState({grouping:"host",collapsed:[]});
 render(<SshSidebar/>);
 expect(screen.getByRole("button",{name:"This computer"})).toHaveAttribute("aria-expanded","true");
 expect(screen.getByRole("button",{name:"Windows"})).toHaveAttribute("aria-expanded","true");
 fireEvent.click(screen.getByRole("button",{name:"Windows"}));
 expect(screen.queryByText("Windows project")).not.toBeInTheDocument();
 expect(screen.getByText("Linux project")).toBeInTheDocument();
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
