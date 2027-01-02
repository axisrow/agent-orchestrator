// Single synthetic worker. This isolated journal models delivery_events causes,
// never opens AO storage and has no terminal or network transport.
import { DatabaseSync } from "node:sqlite";
import { isDeepStrictEqual } from "node:util";
import { pendingApproval, pendingUserInput } from "../../../frontend/src/renderer/types/conversation.ts";

function matches(a, b) {
	return ["sessionId", "conversationId", "activityId", "requestId"].every(key => a[key] === b[key]);
}

export function openWorker(path, commands, notify, grant) {
	const db = new DatabaseSync(path);
	db.exec("CREATE TABLE IF NOT EXISTS journal (id INTEGER PRIMARY KEY, event TEXT NOT NULL)");
	const insert = db.prepare("INSERT INTO journal(event) VALUES (?)");
	const history = () => db.prepare("SELECT event FROM journal ORDER BY id").all().map(row => JSON.parse(row.event));
	const current = () => history().findLast(event => event.target);
	const append = event => insert.run(JSON.stringify({ ...event, at: new Date().toISOString() }));
	// A provider refusal only expires this response, not the underlying blocker.
	// Without authoritative resolution evidence, do not release queued messages.
	const blocked = () => ["queued", "submitted", "expired"].includes(current()?.state);

	function ask(snapshot) {
		const item = pendingUserInput(snapshot) ?? pendingApproval(snapshot);
		if (!item) return;
		const target = {
			sessionId: snapshot.sessionId, conversationId: snapshot.conversationId,
			activityId: item.id, requestId: item.requestId,
		};
		const allowed = snapshot.mode === "chat" && !pendingApproval(snapshot) &&
			snapshot.items.filter(i => i.status === "pending").length === 1 &&
			matches(grant.target, target) && isDeepStrictEqual(item.detail, grant.detail);
		const previous = current();
		// A stale snapshot must not resurrect an acknowledged or superseded card.
		// A new permission on the same card can only narrow the delegation.
		const seen = history().some(e => e.target && matches(e.target, target));
		if (seen && !(blocked() && matches(previous.target, target) &&
			previous.policy === "coordinator" && !allowed)) return;
		if (blocked()) append({ ...previous, state: "superseded" });
		const event = { target, snapshot, origin: "worker", policy: allowed ? "coordinator" : "human", state: "queued" };
		append(event);
		notify(event.policy, structuredClone(event));
	}

	async function decide(target, response) {
		const event = current();
		if (!event || !matches(event.target, target) || event.policy !== "coordinator" ||
			!matches(grant.target, target) || !grant.responses.some(r => isDeepStrictEqual(r, response))) return "refused";
		if (event.state !== "queued") {
			return isDeepStrictEqual(event.response, response) && ["submitted", "acknowledged"].includes(event.state)
				? event.state : "refused";
		}
		const attempt = { ...event, response, actor: "coordinator", cause: "delivery_attempt", state: "submitted" };
		append(attempt);
		try {
			await commands.resolveInput(target.requestId, response.action, response.content);
		} catch (error) {
			// An ambiguous transport failure must not cause a second submission.
			if (error.code === "CHAT_REQUEST_NOT_PENDING" && current().state === "submitted" &&
				matches(current().target, target)) {
				append({ ...attempt, state: "expired" });
				return "expired";
			}
			throw error;
		}
		return "submitted";
	}

	async function drain() {
		const events = history();
		for (const { message } of events.filter(e => e.message)) {
			if (events.some(e => e.sent === message.clientMessageId)) continue;
			// A new request can arrive while the previous send is in flight.
			if (blocked()) return;
			await commands.send(message);
			append({ sent: message.clientMessageId });
		}
	}

	// Independent provider callback. The Codex driver's local input.resolved
	// may precede its reply, so neither that event nor a 204 calls this path.
	async function observe(evidence) {
		const event = current();
		if (event?.state !== "submitted" || evidence.source !== "provider" ||
			evidence.kind !== "input.resolved" || !matches(event.target, evidence) ||
			!isDeepStrictEqual(event.response, evidence.response)) return;
		const item = pendingUserInput(event.snapshot);
		item.status = "resolved";
		item.inputResponse = event.response;
		append({ ...event, state: "acknowledged", cause: "acknowledged" });
		await drain();
	}

	return {
		ask, decide, observe, current, history, drain, blocked,
		queue: message => append({ message }),
		close: () => db.close(),
	};
}
