import type { HostSnapshot, SshCatalogEntry, SshTarget } from "../shared/host-snapshot";
import { isTrustedSshTarget } from "./ssh-read";

type Fetcher = (input: string, init: RequestInit) => Promise<Response>;
const prefix = "/internal/ssh-catalog";
const maxBytes = 1024 * 1024;
const hostIdPattern = /^h_[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/;

function entry(value: unknown): SshCatalogEntry {
	if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("Invalid SSH catalog entry");
	const row = value as SshCatalogEntry;
	const { host, port, user, profile, hostId, label, autoOSFamily } = row;
	const target = { host, port, user, ...(profile !== undefined && { profile }) };
	const keys = Object.keys(row);
	if (!keys.every(k => ["host", "port", "user", "profile", "hostId", "label", "autoOSFamily"].includes(k)) || !isTrustedSshTarget(target) || (autoOSFamily !== undefined && !((autoOSFamily === "unix" && profile === "pilot") || (autoOSFamily === "windows" && profile === "windows-pilot"))) || typeof hostId !== "string" || !hostIdPattern.test(hostId) || (label !== undefined && (typeof label !== "string" || label.length > 128 || /[\p{Cc}\p{Cf}]/u.test(label)))) throw new Error("Invalid SSH catalog entry");
	return { ...target, hostId, ...(label !== undefined && { label }), ...(autoOSFamily !== undefined && { autoOSFamily }) };
}

async function boundedJSON(response: Response): Promise<unknown> {
	const reader = response.body?.getReader();
	if (!reader) throw new Error("Missing SSH catalog response");
	let size = 0;
	const decoder = new TextDecoder("utf-8", { fatal: true });
	let raw = "";
	try {
		for (;;) {
			const { done, value } = await reader.read();
			if (done) break;
			size += value.byteLength;
			if (size > maxBytes) throw new Error("SSH catalog response exceeds limit");
			raw += decoder.decode(value, { stream: true });
		}
		raw += decoder.decode();
		return JSON.parse(raw);
	} finally { await reader.cancel().catch(() => undefined); }
}

// Native main process only: no renderer-supplied origin, credentials or
// transport. The local daemon is the single catalog authority.
export class SshCatalogClient {
	constructor(private readonly origin: () => string | null, private readonly fetcher: Fetcher = fetch) {}
	async list(): Promise<SshCatalogEntry[]> {
		const body = await this.request("/hosts") as { hosts?: unknown[] };
		if (!body || !Array.isArray(body.hosts) || body.hosts.length > 256) throw new Error("Invalid SSH catalog list");
		const hosts = body.hosts.map(entry);
		if (new Set(hosts.map(h => h.hostId)).size !== hosts.length || new Set(hosts.map(h => `${h.user}@${h.host.toLowerCase()}:${h.port}`)).size !== hosts.length) throw new Error("Duplicate SSH catalog identity");
		return hosts;
	}
	async register(target: SshTarget, expectedHostId: string, label?: string, expectedOSFamily?: HostSnapshot["osFamily"]): Promise<SshCatalogEntry> {
		return this.verify("/register", target, expectedHostId, { ...target, expectedHostId, ...(label !== undefined && { label }), ...(expectedOSFamily !== undefined && { expectedOSFamily }) }, expectedOSFamily);
	}
	async refresh(target: SshTarget, expectedHostId: string, expectedOSFamily?: HostSnapshot["osFamily"]): Promise<SshCatalogEntry> {
		return this.verify("/refresh", target, expectedHostId, { selector: expectedHostId, expectedTarget: target, ...(expectedOSFamily !== undefined && { expectedOSFamily }) }, expectedOSFamily);
	}
	private async verify(path: "/register" | "/refresh", target: SshTarget, expectedHostId: string, input: object, expectedOSFamily?: HostSnapshot["osFamily"]): Promise<SshCatalogEntry> {
		if (!isTrustedSshTarget(target) || !hostIdPattern.test(expectedHostId) || (expectedOSFamily !== undefined && !((expectedOSFamily === "unix" && target.profile === "pilot") || (expectedOSFamily === "windows" && target.profile === "windows-pilot")))) throw new Error("Invalid SSH catalog identity");
		const body = await this.request(path, input) as { host?: unknown };
		const verified = entry(body?.host);
		if (verified.hostId !== expectedHostId || verified.host !== target.host || verified.port !== target.port || verified.user !== target.user || verified.profile !== target.profile || (expectedOSFamily !== undefined && verified.autoOSFamily !== expectedOSFamily)) throw new Error("SSH catalog identity mismatch");
		return verified;
	}
	async remove(hostId: string): Promise<boolean> {
		if (!hostIdPattern.test(hostId)) return false;
		const body = await this.request("/remove", { hostId }) as { removed?: unknown };
		return body?.removed === true;
	}
	private async request(path: "/hosts" | "/register" | "/refresh" | "/remove", body?: object): Promise<unknown> {
		const origin = this.origin();
		if (!origin) throw new Error("SSH catalog daemon unavailable");
		const base = new URL(origin);
		if (base.protocol !== "http:" || base.hostname !== "127.0.0.1" || !base.port || base.username || base.password || base.pathname !== "/" || base.search || base.hash) throw new Error("Invalid SSH catalog daemon origin");
		const response = await this.fetcher(`${base.origin}${prefix}${path}`, {
			method: body ? "POST" : "GET", redirect: "error", credentials: "omit", cache: "no-store", signal: AbortSignal.timeout(15_000),
			...(body && { headers: { "content-type": "application/json" }, body: JSON.stringify(body) }),
		});
		if (!response.ok || response.redirected) throw new Error("SSH catalog request refused");
		return boundedJSON(response);
	}
}

// Use Node fetch for the native control API. Chromium net.fetch adds
// browser metadata and correctly receives 403 from the daemon boundary.
export function createDesktopSshCatalogClient(origin: () => string | null) {
	return new SshCatalogClient(origin);
}
