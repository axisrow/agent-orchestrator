import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { SshProjects } from "./SshRead";
import { useSshRead } from "../stores/ssh-read";
import type { HostSnapshot, SshTarget } from "../../shared/host-snapshot";

const navigate=vi.hoisted(()=>vi.fn());
vi.mock("@tanstack/react-router",async original=>({
 ...await original<typeof import("@tanstack/react-router")>(),
 useNavigate:()=>navigate,
}));

const hostId="h_01234567-1234-1234-1234-123456789abc";
const shellId="qa-shell-"+"a".repeat(64);
const target:SshTarget={host:"192.0.2.10",port:22,user:"fixture",profile:"windows-pilot"};
const snapshot:HostSnapshot={hostId,apiVersion:1,projects:[],sessions:[],shells:[{id:shellId}]};
afterEach(()=>{useSshRead.setState({current:null});navigate.mockClear();});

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

it.each(["pilot", "windows-pilot"] as const)("requires a deliberate click before enabling a scoped remote terminal input grant (%s)",(profile)=>{
 const interactive={session:"worker",generation:"g1",grantId:"grant1",expiresAt:new Date(Date.now()+60_000).toISOString()};
 const snap:HostSnapshot={...snapshot,projects:[{id:"p",name:"P"}],sessions:[{id:"worker",projectId:"p",interactive}]};
 useSshRead.setState({current:{target:{...target,profile},snapshot:snap,checkedAt:1}});
 render(<SshProjects hostId={hostId} project="p" session="worker"/>);
 expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"Enable input"}));
 expect(screen.getByText("Interactive input requested (one connection, up to 5 minutes).")).toBeInTheDocument();
 fireEvent.click(screen.getByRole("button",{name:"Disable input"}));
 expect(screen.getByText("Read-only view of this session's terminal. Typing is disabled.")).toBeInTheDocument();
 expect(screen.queryByRole("button",{name:"Enable input"})).not.toBeInTheDocument();
});
