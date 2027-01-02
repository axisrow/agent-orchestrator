import { describe, expect, it } from "vitest";
import type { SshRead } from "../stores/ssh-read";
import type { RemoteSessionSummary } from "../../shared/host-snapshot";
import { hasRemoteWorkerAuthority } from "../../shared/host-snapshot";
import { effectiveRemoteWorker, invalidateWorkerTerminal, terminalWorkerInvalidated, type RemoteWorkerTerminalBinding } from "./remote-worker-terminal-invalidation";

const a = "h_11111111-1111-1111-1111-111111111111";
const b = "h_22222222-2222-2222-2222-222222222222";

function connection(hostId: string): SshRead {
	const worker: RemoteSessionSummary = {
		id: "same-worker", projectId: "p", statusReadiness: "ready", status: "working", isTerminated: false,
		activity: { state: "active", lastActivityAt: "2027-01-01T10:00:00Z" },
		interactive: { session: "same-worker", generation: "g1", grantId: "grant-fixture", expiresAt: "2027-01-01T12:00:00Z" },
	};
	return {
		target: { host: hostId === a ? "a.example.invalid" : "b.example.invalid", port: 22, user: "fixture", profile: "pilot" },
		checkedAt: 123,
		snapshot: { hostId, apiVersion: 1, projects: [{ id: "p", name: "Fixture" }], sessions: [worker, { ...worker, id: "other-worker", interactive: undefined }] },
	};
}

function bind(c: SshRead, workerId = "same-worker"): RemoteWorkerTerminalBinding {
	return { kind: "worker", connection: c, hostId: c.snapshot.hostId, workerId };
}

describe("ordinary remote worker terminal evidence", () => {
	it("projects Unknown, strips all old authority and preserves observation time and unrelated row", () => {
		const ca = connection(a), cb = connection(b), token = bind(ca);
		const next = invalidateWorkerTerminal(token, token, ca)!;
		expect(next.checkedAt).toBe(ca.checkedAt);
		expect(next.target).toBe(ca.target);
		expect(next.snapshot).toBe(ca.snapshot);
		expect(next.snapshot.sessions).toBe(ca.snapshot.sessions);
		expect(next.snapshot.sessions[0]).toBe(ca.snapshot.sessions[0]);
		expect(next.snapshot.sessions[0].interactive?.grantId).toBe("grant-fixture");
		const effective = effectiveRemoteWorker(next, "same-worker")!;
		expect(effective).toEqual({ id: "same-worker", projectId: "p", statusReadiness: "unavailable", activity: { state: "unknown" } });
		expect(hasRemoteWorkerAuthority(effective)).toBe(false);
		expect(terminalWorkerInvalidated(next, "same-worker")).toBe(true);
		expect(effectiveRemoteWorker(next, "other-worker")).toBe(ca.snapshot.sessions[1]);
		expect(effectiveRemoteWorker(next, "missing")).toBeUndefined();
		expect(effectiveRemoteWorker(cb, "same-worker")).toBe(cb.snapshot.sessions[0]);
		expect(ca.snapshot.sessions[0].status).toBe("working");
		expect(cb.snapshot.sessions[0].status).toBe("working");
		expect(cb.snapshot.sessions[0].interactive?.grantId).toBe("grant-fixture");
	});
	it("rejects late callbacks on another host, a different attachment or a replaced equal-time snapshot", () => {
		const ca = connection(a), cb = connection(b), token = bind(ca);
		expect(invalidateWorkerTerminal(bind(cb), token, ca)).toBeUndefined();
		expect(invalidateWorkerTerminal(bind(ca), token, ca)).toBeUndefined();
		expect(invalidateWorkerTerminal(token, token, cb)).toBeUndefined();
		expect(invalidateWorkerTerminal(token, token, connection(a))).toBeUndefined();
		expect(invalidateWorkerTerminal(undefined, token, ca)).toBeUndefined();
		const bad = { ...token, hostId: b };
		expect(invalidateWorkerTerminal(bad, bad, ca)).toBeUndefined();
	});
	it("rejects ended, missing, retired and duplicate evidence; explicit refresh clears only that connection marker", () => {
		const ca = connection(a), missing = bind(ca, "missing");
		expect(invalidateWorkerTerminal(missing, missing, ca)).toBeUndefined();
		const ended = { ...ca, snapshot: { ...ca.snapshot, sessions: [{ ...ca.snapshot.sessions[0], activity: { state: "exited" as const } }] } };
		const endedToken = bind(ended);
		expect(invalidateWorkerTerminal(endedToken, endedToken, ended)).toBeUndefined();
		const token = bind(ca), next = invalidateWorkerTerminal(token, token, ca)!;
		const duplicate = bind(next);
		expect(invalidateWorkerTerminal(duplicate, duplicate, next)).toBeUndefined();
		// Once the attachment is retired, an old callback cannot be reused
		// even if a renderer still holds the exact original connection.
		expect(invalidateWorkerTerminal(undefined, token, ca)).toBeUndefined();
		expect(invalidateWorkerTerminal(bind(ca), token, ca)).toBeUndefined();
		expect(invalidateWorkerTerminal(token, token, next)).toBeUndefined();
		const cb = connection(b), bToken = bind(cb);
		const invalidatedB = invalidateWorkerTerminal(bToken, bToken, cb)!;
		// A new explicitly verified A connection has its own observation and
		// marker state; B's independent marker and original observation remain.
		const refreshedA = connection(a);
		expect(terminalWorkerInvalidated(refreshedA, "same-worker")).toBe(false);
		expect(effectiveRemoteWorker(refreshedA, "same-worker")).toBe(refreshedA.snapshot.sessions[0]);
		expect(invalidateWorkerTerminal(bind(refreshedA), token, refreshedA)).toBeUndefined();
		expect(terminalWorkerInvalidated(invalidatedB, "same-worker")).toBe(true);
		expect(invalidatedB.snapshot).toBe(cb.snapshot);
		expect(effectiveRemoteWorker(invalidatedB, "same-worker")?.interactive).toBeUndefined();
	});
});
