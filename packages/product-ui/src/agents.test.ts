import { describe, expect, it } from "vitest";
import { AGENT_OPTIONS, agentLabel, getAgentIdentity } from "./agents";

describe("agent identities", () => {
	it("recognizes the optional Copilot agent without conflating other harnesses", () => {
		expect(AGENT_OPTIONS).toContain("copilot");
		expect(agentLabel("copilot")).toBe("GitHub Copilot");
		expect(agentLabel("grok")).toBe("Grok Build");
	});
	it("keeps OpenCode 2 a distinct worker option with its own label", () => {
		expect(AGENT_OPTIONS).toContain("opencode-v2");
		expect(agentLabel("opencode-v2")).toBe("OpenCode 2");
		expect(getAgentIdentity("opencode-v2")).toMatchObject({
			id: "opencode-v2",
			label: "OpenCode 2",
			logoKey: "opencode-v2",
		});
	});
});
