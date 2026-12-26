// Node 24: node --test test/fixtures/decision-delivery/decision.test.mjs
import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { isDeepStrictEqual } from "node:util";
import { test } from "node:test";
import { pendingUserInput, pendingApproval } from "../../../frontend/src/renderer/types/conversation.ts";
import fixture from "../../../backend/internal/adapters/chatdriver/codexappserver/testdata/user_input.json" with { type: "json" };
import { POST } from "./chat-mocks.mjs";

const hook = new URL("../../../frontend/src/renderer/hooks/useConversation.ts", import.meta.url);
const mocks = registerHooks({
	resolve(specifier, context, next) {
		if (context.parentURL === hook.href) {
			return { shortCircuit: true, url: new URL("./chat-mocks.mjs", import.meta.url).href };
		}
		return next(specifier, context);
	},
});
const { useConversationCommands } = await import(hook.href);
mocks.deregister();

function snapshot(requestId = "0") {
	return {
		sessionId: "worker", conversationId: "chat-1", mode: "chat",
		items: [{
			kind: "activity", activityKind: "user_input", status: "pending",
			id: "question-" + requestId, requestId, detail: fixture.detail,
		}],
	};
}

test("repro: a successful submission can leave the same question pending", async () => {
	const current = snapshot();
	const question = pendingUserInput(current);
	await useConversationCommands(current.sessionId).resolveInput(question.requestId, "accept", { first_value: "Native" });
	assert.equal((await POST.mock.calls.at(-1).result).response.status, 204);
	assert.equal(pendingUserInput(current), question);
});

// Mock only. A single delegated form is in scope. Never infer authority from
// the presence of a request ID or fall back to send/Enter. Reuse the delivery
// journal's attempt/ack distinction without writing synthetic report rows.
const delegated = { sessionId: "worker", conversationId: "chat-1", activityId: "question-0", requestId: "0" };
const answer = { first_value: "Native" };

function matches(target, event) {
	return event.sessionId === target.sessionId && event.conversationId === target.conversationId &&
		event.activityId === target.activityId && event.requestId === target.requestId;
}

function status(events, target) {
	return events.findLast(event => matches(target, event))?.state;
}

async function decide(current, target, events) {
	const question = pendingUserInput(current);
	if (current.mode !== "chat" || pendingApproval(current) ||
		current.items.filter(item => item.status === "pending").length !== 1 ||
		!question || !matches(delegated, target) || !matches(target, {
			sessionId: current.sessionId, conversationId: current.conversationId,
			activityId: question.id, requestId: question.requestId,
		})) return "refused";

	const previous = status(events, target);
	if (previous) return previous;
	events.push({ ...target, cause: "delivery_attempt", state: "submitted", actor: "coordinator" });
	await useConversationCommands(current.sessionId).resolveInput(target.requestId, "accept", answer);
	return status(events, target);
}

// Synthetic provider evidence only. Codex ResolveInput can emit a local
// input.resolved before returning the reply to its caller (input.go).
function observe(events, evidence) {
	if (evidence.source !== "provider" || evidence.kind !== "input.resolved" ||
		evidence.action !== "accept" || !isDeepStrictEqual(evidence.content, answer) ||
		status(events, evidence) !== "submitted") return;
	events.push({ ...evidence, cause: "acknowledged", state: "acknowledged" });
}

test("Chat submits once and requires exact provider evidence after journal replay", async () => {
	POST.mock.resetCalls();
	const current = snapshot();
	const events = [];
	const first = decide(current, delegated, events);
	assert.equal(await decide(current, delegated, events), "submitted");
	assert.equal(await first, "submitted");
	assert.deepEqual(POST.mock.calls[0].arguments, [
		"/api/v1/sessions/{sessionId}/conversation/inputs/{requestId}/resolve",
		{ params: { path: { sessionId: "worker", requestId: "0" } },
			body: { action: "accept", content: { first_value: "Native" } } },
	]);

	const restored = JSON.parse(JSON.stringify(events));
	assert.equal(await decide(structuredClone(current), delegated, restored), "submitted");
	const ack = { ...delegated, source: "provider", kind: "input.resolved", action: "accept", content: answer };
	for (const mismatch of [
		{ source: "local" }, { kind: "write" }, { sessionId: "other" }, { conversationId: "chat-2" },
		{ activityId: "replacement" }, { requestId: "00" }, { action: "cancel" }, { content: {} },
	]) {
		observe(restored, { ...ack, ...mismatch });
		assert.equal(status(restored, delegated), "submitted");
	}
	observe(restored, ack);
	observe(restored, ack);
	assert.equal(await decide(current, delegated, restored), "acknowledged");
	assert.deepEqual(restored.map(event => event.cause), ["delivery_attempt", "acknowledged"]);
	assert.equal(POST.mock.callCount(), 1);
});

test("stale cards, ambiguous requests and permissions cannot consume the delegation", async () => {
	POST.mock.resetCalls();
	const permission = { ...snapshot().items[0], activityKind: "approval" };
	const replacement = snapshot("00");
	for (const current of [
		replacement, { ...snapshot(), items: [{ ...snapshot().items[0], requestId: "00" }] },
		{ ...snapshot(), sessionId: "other" }, { ...snapshot(), conversationId: "chat-2" },
		{ ...snapshot(), items: [permission] }, { ...snapshot(), items: [...snapshot().items, permission] },
		{ ...snapshot(), items: [...snapshot().items, ...replacement.items] },
		{ ...snapshot(), items: [{ ...snapshot().items[0], status: "resolved" }] },
	]) {
		assert.equal(await decide(current, delegated, []), "refused");
	}
	assert.equal(await decide(replacement, { ...delegated, requestId: "00", activityId: "question-00" }, []), "refused");
	assert.equal(POST.mock.callCount(), 0);
});

test("terminal has no verified response capability even without a blocked hook", async () => {
	POST.mock.resetCalls();
	assert.equal(await decide({ ...snapshot(), mode: "tui" }, delegated, []), "refused");
	assert.equal(POST.mock.callCount(), 0);
});
