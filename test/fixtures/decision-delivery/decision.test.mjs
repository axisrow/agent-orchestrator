// Node 24: node --test test/fixtures/decision-delivery/decision.test.mjs
import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { openWorker } from "./mock-worker.mjs";
import { test } from "node:test";
import { pendingUserInput } from "../../../frontend/src/renderer/types/conversation.ts";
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
const { useConversationCommands, toSnapshot } = await import(hook.href);
mocks.deregister();

function snapshot(requestId = "0") {
	return toSnapshot({
		sessionId: "worker", conversationId: "chat-1", mode: "chat", turns: [], latestSequence: 1,
		activities: [{
			activityKind: "user_input", status: "pending", sequence: 1, revision: 1,
			id: "question-" + requestId, requestId, detail: fixture.detail,
		}],
	});
}

test("repro: a successful submission can leave the same question pending", async () => {
	const current = snapshot();
	const question = pendingUserInput(current);
	await useConversationCommands(current.sessionId).resolveInput(question.requestId, "accept", { first_value: "Native" });
	assert.equal((await POST.mock.calls.at(-1).result).response.status, 204);
	assert.equal(pendingUserInput(current), question);
});

const target = { sessionId: "worker", conversationId: "chat-1", activityId: "question-0", requestId: "0" };
const accept = { action: "accept", content: { first_value: "Native" } };
const decline = { action: "decline" };
const grant = { target, detail: fixture.detail, responses: [accept, decline] };
const ack = { ...target, source: "provider", kind: "input.resolved", response: accept };

function setup(t) {
	POST.mock.resetCalls();
	const dir = mkdtempSync(tmpdir() + "/decision-");
	const notices = [];
	let worker;
	function restart() {
		worker?.close();
		worker = openWorker(dir + "/worker.sqlite", useConversationCommands("worker"),
			(recipient, event) => notices.push({ recipient, event }), grant);
		return worker;
	}
	t.after(() => {
		worker.close();
		rmSync(dir, { recursive: true });
	});
	return { worker: restart(), restart, notices };
}

test("Chat delivers one decision and resumes queued work only after matching provider ACK", async t => {
	const { worker, restart, notices } = setup(t);
	worker.ask(snapshot());
	worker.ask(snapshot());
	assert.equal(notices.length, 1);
	assert.equal(notices[0].recipient, "coordinator");
	const received = notices[0].event;
	assert.deepEqual(pendingUserInput(received.snapshot).detail, fixture.detail);
	worker.queue({ text: "next", clientMessageId: "queued-1" });
	await worker.drain();
	assert.equal(POST.mock.callCount(), 0);

	const recovered = restart();
	assert.equal(pendingUserInput(recovered.current().snapshot).requestId, "0");
	const first = recovered.decide(received.target, accept);
	assert.equal(await recovered.decide(target, accept), "submitted");
	assert.equal(await first, "submitted");
	assert.deepEqual(POST.mock.calls[0].arguments, [
		"/api/v1/sessions/{sessionId}/conversation/inputs/{requestId}/resolve",
		{ params: { path: { sessionId: "worker", requestId: "0" } }, body: accept },
	]);

	const restored = restart();
	// Provider receipt is a separate callback built from what crossed the mock boundary.
	const { params, body } = POST.mock.calls[0].arguments[1];
	const receipt = { ...ack, ...params.path, response: body };
	assert.equal(await restored.decide(target, accept), "submitted");
	assert.equal(await restored.decide(target, decline), "refused");
	for (const mismatch of [
		{ source: "local" }, { kind: "write" }, { sessionId: "other" }, { conversationId: "chat-2" },
		{ activityId: "replacement" }, { requestId: "00" }, { response: decline }, { response: {} },
	]) {
		await restored.observe({ ...ack, ...mismatch });
		assert.equal(restored.blocked(), true);
	}
	assert.equal(POST.mock.callCount(), 1);
	await restored.observe(receipt);
	await restored.observe(receipt);
	restored.ask(snapshot());
	assert.equal(pendingUserInput(restored.current().snapshot), undefined);
	assert.equal(restored.blocked(), false);
	assert.equal(await restored.decide(target, accept), "acknowledged");
	assert.deepEqual(restored.history().filter(e => e.cause).map(e => [e.cause, e.actor]),
		[["delivery_attempt", "coordinator"], ["acknowledged", "coordinator"]]);
	await restart().drain();
	assert.equal(POST.mock.callCount(), 2);
	const [route, options] = POST.mock.calls[1].arguments;
	assert.equal(route, "/api/v1/sessions/{sessionId}/conversation/messages");
	assert.deepEqual(options.body, { text: "next", clientMessageId: "queued-1" });
});

test("a replacement supersedes an in-flight decision and rejects its late ACK", async t => {
	const { worker } = setup(t);
	worker.ask(snapshot());
	await worker.decide(target, accept);
	worker.ask(snapshot("00"));
	await worker.observe(ack);
	worker.ask(snapshot());
	assert.equal(worker.history().at(-2).state, "superseded");
	assert.equal(worker.current().target.requestId, "00");
	assert.equal(worker.blocked(), true);
	assert.equal(await worker.decide(target, accept), "refused");
	assert.equal(POST.mock.callCount(), 1);
});

test("permission, ambiguity and undelegated forms require a human", async t => {
	const permission = { ...snapshot().items[0], activityKind: "approval" };
	for (const current of [
		snapshot("00"), { ...snapshot(), sessionId: "other" }, { ...snapshot(), conversationId: "chat-2" },
		{ ...snapshot(), items: [permission] }, { ...snapshot(), items: [...snapshot().items, permission] },
		{ ...snapshot(), items: [...snapshot().items, ...snapshot("00").items] },
		{ ...snapshot(), items: [{ ...snapshot().items[0], detail: {} }] },
	]) {
		const { worker, notices } = setup(t);
		worker.ask(current);
		assert.equal(notices.at(-1).recipient, "human");
		assert.equal(await worker.decide(worker.current().target, accept), "refused");
		assert.equal(worker.blocked(), true);
		assert.equal(POST.mock.callCount(), 0);
	}
});

test("terminal cannot submit even without a blocked hook", async t => {
	const { worker, notices } = setup(t);
	worker.ask({ ...snapshot(), mode: "tui" });
	assert.equal(notices[0].recipient, "human");
	assert.equal(await worker.decide(target, accept), "refused");
	assert.equal(POST.mock.callCount(), 0);
});

test("explicit decline uses the input route and cannot acknowledge an accept", async t => {
	const { worker } = setup(t);
	worker.ask(snapshot());
	assert.equal(await worker.decide(target, decline), "submitted");
	assert.equal(POST.mock.calls[0].arguments[1].body.action, "decline");
	await worker.observe(ack);
	assert.equal(worker.blocked(), true);
	await worker.observe({ ...ack, response: decline });
	assert.equal(worker.current().state, "acknowledged");
});

test("a provider refusal expires the request without acknowledging it or releasing the queue", async t => {
	const { worker, restart } = setup(t);
	worker.ask(snapshot());
	worker.queue({ text: "next", clientMessageId: "queued-1" });
	POST.mock.mockImplementationOnce(async () => ({ error: { code: "CHAT_REQUEST_NOT_PENDING" } }));
	assert.equal(await worker.decide(target, accept), "expired");
	await worker.drain();
	assert.equal(POST.mock.callCount(), 1);
	const restored = restart();
	await restored.observe(ack);
	assert.equal(restored.current().state, "expired");
	assert.equal(await restored.decide(target, accept), "refused");
	assert.equal(restored.blocked(), true);
	await restored.drain();
	assert.equal(POST.mock.callCount(), 1);
});

test("unknown transport outcome stays blocked across restart without resubmission", async t => {
	const { worker, restart } = setup(t);
	worker.ask(snapshot());
	POST.mock.mockImplementationOnce(async () => { throw new Error("lost response"); });
	await assert.rejects(worker.decide(target, accept), /lost response/);
	const restored = restart();
	assert.equal(await restored.decide(target, accept), "submitted");
	assert.equal(restored.blocked(), true);
	assert.equal(POST.mock.callCount(), 1);
});

test("a new question during queue drain stops the next message across restart", async t => {
	const { worker, restart } = setup(t);
	worker.ask(snapshot());
	await worker.decide(target, accept);
	worker.queue({ text: "first", clientMessageId: "queued-1" });
	worker.queue({ text: "second", clientMessageId: "queued-2" });
	POST.mock.mockImplementationOnce(async () => {
		worker.ask(snapshot("00"));
		return { response: { status: 204 } };
	});
	await worker.observe(ack);
	const restored = restart();
	await restored.observe(ack);
	await restored.drain();
	assert.equal(restored.current().target.requestId, "00");
	assert.equal(restored.blocked(), true);
	assert.deepEqual(POST.mock.calls.slice(1).map(call => call.arguments[1].body.clientMessageId), ["queued-1"]);
	assert.deepEqual(restored.history().filter(e => e.sent).map(e => e.sent), ["queued-1"]);
});
