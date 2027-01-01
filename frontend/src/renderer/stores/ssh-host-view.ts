import { create } from "zustand";

// UI preference only, never host addresses, credentials or snapshots. The
// daemon catalog remains the only source of configured SSH hosts.
type HostView = { grouping: "host" | "project"; collapsed: string[] };
const key = "ao.ssh-host-view";
function restore(): HostView {
	try {
		const value = JSON.parse(localStorage.getItem(key) ?? "null");
		return { grouping: value?.grouping === "host" ? "host" : "project", collapsed: Array.isArray(value?.collapsed) ? value.collapsed.filter((id: unknown) => typeof id === "string" && id.length <= 64).slice(0, 257) : [] };
	} catch { return { grouping: "project", collapsed: [] }; }
}
function save(value: HostView) { try { localStorage.setItem(key, JSON.stringify(value)); } catch { /* preference is optional */ } }
export const useSshHostView = create<HostView & { setGrouping(grouping: HostView["grouping"]): void; toggle(hostId: string): void }>((set) => ({
	...restore(),
	setGrouping: (grouping) => set(state => { const next = { grouping, collapsed: state.collapsed }; save(next); return next; }),
	toggle: (hostId) => set(state => { const next = { grouping: state.grouping, collapsed: state.collapsed.includes(hostId) ? state.collapsed.filter(id => id !== hostId) : [...state.collapsed, hostId] }; save(next); return next; }),
}));
