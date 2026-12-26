import assert from "node:assert/strict";
import test from "node:test";
import { readyForReviewAction, type Observation } from "./card.mts";

const card = {
	provider: "github", repo: "example/project", number: 7,
	url: "https://github.com/example/project/pull/7", headSha: "a".repeat(40), state: "draft",
} as const;
const draft = { id: "PR_example", url: card.url, headRefOid: card.headSha, state: "OPEN", isDraft: true } as const;

function fixture() {
	const calls: unknown[] = [];
	const current: Observation = { ...draft };
	const provider = {
		async read(url: string) {
			calls.push(url);
			return { ...current };
		},
		async markPullRequestReadyForReview(input: { pullRequestId: string }) {
			calls.push(input);
			current.isDraft = false;
			return { ...current };
		},
	};
	return { provider, calls, current };
}

test("only an explicit click requests review and a repeated click is a no-op", async () => {
	const { provider, calls } = fixture();
	const action = readyForReviewAction(card, provider);
	assert.equal(action?.label, "Ready for review");
	assert.deepEqual(calls, []);
	assert.equal(await action?.click(), "ready-for-review");
	assert.equal(await action?.click(), "already-ready");
	assert.deepEqual(calls, [card.url, { pullRequestId: draft.id }, card.url]);
	assert.equal(card.state, "draft");
});

test("ineligible or incomplete cards have no action", () => {
	const { provider, calls } = fixture();
	for (const change of [
		{ state: "closed" }, { state: "merged" }, { state: "open" }, { provider: "gitlab" },
		{ number: 8 }, { repo: "other/project" }, { url: "" }, { headSha: "abc" },
	] as const) {
		assert.equal(readyForReviewAction({ ...card, ...change }, provider), null);
	}
	assert.deepEqual(calls, []);
});

test("a fresh observation must identify the same open draft and head", async () => {
	for (const change of [
		{ state: "CLOSED" }, { state: "MERGED" }, { id: "" }, { url: card.url + "0" },
		{ headRefOid: "b".repeat(40) }, { isDraft: undefined },
	]) {
		const { provider, calls, current } = fixture();
		Object.assign(current, change);
		assert.equal(await readyForReviewAction(card, provider)?.click(), "refresh-required");
		assert.deepEqual(calls, [card.url]);
	}
});

test("a raced or unconfirmed write never reports success", async () => {
	for (const change of [{ id: "other" }, { headRefOid: "b".repeat(40) }, { isDraft: true }]) {
		const { provider } = fixture();
		provider.markPullRequestReadyForReview = async () => ({ ...draft, isDraft: false, ...change });
		assert.equal(await readyForReviewAction(card, provider)?.click(), "refresh-required");
	}
});

test("surface provider failure without retrying", async () => {
	const { provider } = fixture();
	let writes = 0;
	provider.markPullRequestReadyForReview = async () => {
		writes++;
		throw new Error("rejected");
	};
	await assert.rejects(readyForReviewAction(card, provider)!.click(), /rejected/);
	assert.equal(writes, 1);
});

test("two clicks before the read resolves share one request", async () => {
	const { provider, calls } = fixture();
	const action = readyForReviewAction(card, provider)!;
	assert.deepEqual(await Promise.all([action.click(), action.click()]), ["ready-for-review", "ready-for-review"]);
	assert.deepEqual(calls, [card.url, { pullRequestId: draft.id }]);
});
