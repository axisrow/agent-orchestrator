// Offline model for the explicit PR-card action in #436. No transport or AO wiring.
import type { components } from "../../frontend/src/api/schema.ts";

type Card = Pick<components["schemas"]["SessionPRSummary"],
	"provider" | "repo" | "number" | "url" | "headSha" | "state">;

export type Observation = {
	id: string;
	url: string;
	headRefOid: string;
	state: "OPEN" | "CLOSED" | "MERGED";
	isDraft: boolean;
};

type Provider = {
	read(prUrl: string): Promise<Observation>;
	markPullRequestReadyForReview(input: { pullRequestId: string }): Promise<Observation>;
};

export function readyForReviewAction(card: Card, provider: Provider) {
	const { url: prUrl, headSha: expectedHeadSha, repo, number } = card;
	if (card.provider !== "github" || card.state !== "draft" ||
		!Number.isSafeInteger(number) || number < 1 ||
		!/^[\w-]+\/[\w.-]+$/.test(repo) ||
		prUrl !== `https://github.com/${repo}/pull/${number}` ||
		!/^[a-f0-9]{40}([a-f0-9]{24})?$/i.test(expectedHeadSha)) return null;

	async function requestReady() {
		const current = await provider.read(prUrl);
		if (!current.id?.trim() || current.url !== prUrl || current.state !== "OPEN" ||
			current.headRefOid !== expectedHeadSha) return "refresh-required";
		if (current.isDraft === false) return "already-ready";
		if (current.isDraft !== true) return "refresh-required";

		// A head change can race the read. Never retry a write on an ambiguous result.
		const result = await provider.markPullRequestReadyForReview({ pullRequestId: current.id });
		if (result.id !== current.id || result.url !== prUrl || result.state !== "OPEN" ||
			result.headRefOid !== expectedHeadSha || result.isDraft !== false) return "refresh-required";
		return "ready-for-review";
	}

	let pending: ReturnType<typeof requestReady> | undefined;
	return {
		label: "Ready for review",
		click() {
			pending ??= requestReady().finally(() => { pending = undefined; });
			return pending;
		},
	};
}
