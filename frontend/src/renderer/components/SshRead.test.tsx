import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { SshProjects } from "./SshRead";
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
afterEach(()=>{useSshRead.setState({current:null});navigate.mockClear();terminalState.state="connecting";vi.unstubAllGlobals();});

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
