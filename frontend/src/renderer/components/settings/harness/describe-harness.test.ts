import { expect, it } from "vitest";
import type { TFunction } from "i18next";
import { agentReadiness } from "../../../test/agent-readiness-fixtures";
import { describeHarness, type HarnessDescribeInput } from "./describe-harness";
import { AGENT_OPTIONS, agentLabel } from "../../../lib/agent-options";

it("lists Grok and separates installation, login and incompatible launch modes", () => {
	expect(AGENT_OPTIONS).toContain("grok");
	expect(agentLabel("grok")).toBe("Grok Build");
	const snapshot = agentReadiness("grok", "Grok Build", { authentication: "unauthorized" });
	snapshot.installation.version = "2.0.25";
	const input: HarnessDescribeInput = {
		agentId: "grok", t: ((key: string) => key) as TFunction, language: "en", installed: true,
		pending: false, readinessAgent: snapshot, readinessPending: false, readinessFailed: false,
		authPlansPending: true, authPlansFailed: false, authWorkflow: null,
	};
	const installed = describeHarness(input);
	expect(installed.currentVersion).toBe("2.0.25");
	expect(installed.statusLabel).toBe("settings.harness.loginRequired");
	snapshot.module = {
		schemaVersion: 1, adapterVersion: "0.1.0", source: "https://x.ai/cli",
		compatibleMajors: [1, 2], platforms: ["darwin/arm64"], operations: ["terminal"],
	};
	snapshot.authentication.state = "configured";
	expect(describeHarness(input).statusLabel).toBe("settings.harness.loginUnknown");
	snapshot.installation.state = "unknown";
	snapshot.installation.reasonCode = "incompatible";
	snapshot.installation.reason = "Unsupported sandbox";
	const blocked = describeHarness({ ...input, installed: false });
	expect(blocked.statusLabel).toBe("Unsupported sandbox");
	expect(blocked.installationPending).toBe(true);
});
