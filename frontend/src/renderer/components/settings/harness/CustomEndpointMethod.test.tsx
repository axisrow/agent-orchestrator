import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { requestEndpoint } from "../../../hooks/useAgentEndpoint";
import { CustomEndpointMethod } from "./CustomEndpointMethod";

const remote = { target: { host: "127.0.0.1", port: 12345, user: "fixture" }, hostId: "selected" };
const endpoint = {
	baseUrl: "https://provider.invalid", authStyle: "bearer", model: "second", models: ["first", "second"],
	configured: true, hasApiKey: true, credentialMode: "keychain", credentialHeld: true,
	haiku: "first", sonnet: "first", opus: "first", subagent: "first",
	maxContextTokens: 1000000, autoCompactWindow: 1000000, effort: "max",
};

function show(status = endpoint) {
	const call = vi.fn().mockResolvedValue({ endpoint: status });
	vi.stubGlobal("ao", { sshEndpoint: call });
	const client = new QueryClient();
	render(<QueryClientProvider client={client}><CustomEndpointMethod remote={remote} /></QueryClientProvider>);
	return { call, client, user: userEvent.setup() };
}
afterEach(() => vi.unstubAllGlobals());

it("saves the entire selected profile once, never puts the key into the query cache, and requires re-entry on origin change", async () => {
	const { call, user, client } = show();
	const key = await screen.findByLabelText("API key");
	expect(key).toHaveAttribute("type", "password");
	expect(key).toHaveValue("");
	await user.type(key, "synthetic-only");
	await user.click(screen.getByRole("button", { name: "Save" }));
	await waitFor(() => expect(key).toHaveValue(""));
	expect(call).toHaveBeenCalledTimes(2);
	const [target, hostId, { action, body }] = call.mock.calls[1];
	expect(target).toEqual(remote.target);
	expect(hostId).toBe(remote.hostId);
	expect(action).toBe("save");
	expect(body).toEqual({ ...endpoint, configured: undefined, hasApiKey: undefined, credentialMode: undefined, credentialHeld: undefined, storageMode: "keychain", apiKey: "synthetic-only" });
	expect(client.getMutationCache().getAll()).toHaveLength(0);
	expect(client.getQueryCache().getAll()).toHaveLength(0);
	await user.type(key, "new-marker");
	fireEvent.change(screen.getByLabelText("Base URL"), { target: { value: "https://other.invalid" } });
	expect(key).toHaveValue("");
	expect(key).toBeRequired();
	await user.click(screen.getByRole("button", { name: "Save" }));
	expect(call).toHaveBeenCalledTimes(2);
});

it("saves an explicit session-only profile and explains that a restart drops the key", async () => {
	const restarted = { ...endpoint, credentialMode: "session", credentialHeld: false };
	const { call, user } = show(restarted);
	expect(await screen.findByText("The session key is not kept after a restart. Enter the API key again to use this profile.")).toBeInTheDocument();
	const key = screen.getByLabelText("API key");
	expect(key).toBeRequired();
	await user.click(await screen.findByLabelText("Credential storage"));
	await user.click(screen.getByRole("menuitem", { name: "Session only" }));
	await user.type(key, "synthetic-only");
	await user.click(screen.getByRole("button", { name: "Save" }));
	await waitFor(() => expect(call).toHaveBeenCalledTimes(2));
	const [, , { body }] = call.mock.calls[1];
	expect(body).toEqual({ ...restarted, configured: undefined, hasApiKey: undefined, credentialMode: undefined, credentialHeld: undefined, storageMode: "session", apiKey: "synthetic-only" });
});

it.each([
	endpoint.baseUrl,
	"HTTPS://provider.invalid:8443/proxy/@team/",
	"http://localhost:8080",
	"http://127.0.0.1:8080",
	"http://[::1]:8080",
	"http://[::ffff:127.0.0.1]:8080",
	"https://provider.invalid/a%20b/%3F",
])("saves a hostEnv profile at %s without any key", async baseUrl => {
	const { call, user } = show({ ...endpoint, baseUrl, credentialMode: "hostEnv", hasApiKey: false, credentialHeld: false });
	const key = await screen.findByLabelText("API key");
	expect(key).not.toBeRequired();
	await user.click(screen.getByRole("button", { name: "Save" }));
	await waitFor(() => expect(call).toHaveBeenCalledTimes(2));
	const [, , { body }] = call.mock.calls[1];
	expect(body).toEqual({ ...endpoint, baseUrl, configured: undefined, hasApiKey: undefined, credentialMode: undefined, credentialHeld: undefined, storageMode: "hostEnv", apiKey: undefined });
});

it("previews a reordered catalog, keeps manual IDs, preserves the default and exposes errors", async () => {
	const { user, call } = show();
	const list = await screen.findByRole("button", { name: "Load models" });
	call.mockResolvedValueOnce({ models: ["added", "first"] });
	await user.click(list);
	expect(await screen.findByDisplayValue("first, second, added")).toBeInTheDocument();
	expect(screen.getByRole("button", { name: "Default model" })).toHaveTextContent("second");
	for (const result of [{ models: [] }, { code: "AGENT_ENDPOINT_CATALOG_FORBIDDEN" }, { code: "AGENT_ENDPOINT_CATALOG_FAILED" }]) {
		call.mockResolvedValueOnce(result);
		await user.click(list);
		expect(await screen.findByRole("alert")).toBeVisible();
		expect(screen.getByDisplayValue("first, second, added")).toBeInTheDocument();
	}
	expect(call.mock.calls.slice(1).every(([, , request]) => request.action === "models" && request.body.model === "second")).toBe(true);
});

it.each([
	"ttps://provider.invalid",
	"https:provider.invalid",
	"https:/provider.invalid",
	"https:///provider.invalid",
	"https://@provider.invalid",
	"http://127.1",
	"http://0x7f000001",
	"http://2130706433",
	"http://0177.0.0.1",
	"https://%70rovider.invalid",
	"https://provider.invalid/a%2Fb",
	"https://provider.invalid/%41",
	"https://provider.invalid/a%0Ab",
	"https://provider.invalid/a%0Db",
	"https://provider.invalid/a%09b",
	"https://provider.invalid/a%3fb",
	"https://provider.invalid/a b",
].flatMap(url => ["Save", "Load models"].map(button => ({ url, button }))))("blocks $button for $url before sending a request", async ({ url, button }) => {
	const { user, call } = show();
	const baseUrl = await screen.findByLabelText("Base URL");
	fireEvent.change(baseUrl, { target: { value: url } });

	await user.click(screen.getByRole("button", { name: button }));
	expect(call.mock.calls.map(([, , request]) => request.action)).toEqual(["get"]);
	const error = screen.getByRole("alert");
	expect(error).toHaveTextContent("Enter a full HTTPS URL");
	expect(baseUrl).toHaveAttribute("aria-invalid", "true");
	expect(baseUrl).toHaveAttribute("aria-describedby", error.id);
	expect(screen.getByDisplayValue("first, second")).toBeInTheDocument();
	expect(screen.getByRole("button", { name: "Default model" })).toHaveTextContent("second");
});

it.each([
	{ field: "Context (tokens)", other: "Compaction (tokens)", value: "0" },
	{ field: "Context (tokens)", other: "Compaction (tokens)", value: "10000001" },
	{ field: "Context (tokens)", other: "Compaction (tokens)", value: "1000000.5" },
	{ field: "Compaction (tokens)", other: "Context (tokens)", value: "99999" },
	{ field: "Compaction (tokens)", other: "Context (tokens)", value: "10000001" },
	{ field: "Compaction (tokens)", other: "Context (tokens)", value: "1000000.5" },
])("preserves native number validity for $field=$value on Save", async ({ field, other, value }) => {
	const { call, user } = show();
	const input = await screen.findByLabelText(field) as HTMLInputElement;
	// Avoid masking the native constraint with AO's cross-field comparison.
	fireEvent.change(screen.getByLabelText(other), { target: { value: "" } });
	fireEvent.change(input, { target: { value } });
	expect(input.checkValidity()).toBe(false);
	await user.click(screen.getByRole("button", { name: "Save" }));
	expect(call.mock.calls.map(([, , request]) => request.action)).toEqual(["get"]);
	expect(screen.queryByText(/Enter a full HTTPS URL/)).not.toBeInTheDocument();
});

it("shows the malformed Base URL explanation even when another field is invalid", async () => {
	const { user, call } = show();
	const baseUrl = await screen.findByLabelText("Base URL");
	fireEvent.change(screen.getByLabelText("Compaction (tokens)"), { target: { value: "99999" } });
	fireEvent.change(baseUrl, { target: { value: "ttps://provider.invalid" } });
	await user.click(screen.getByRole("button", { name: "Save" }));
	expect(screen.getByRole("alert")).toHaveTextContent("Enter a full HTTPS URL");
	expect(baseUrl).toHaveAttribute("aria-invalid", "true");
	expect(call.mock.calls.map(([, , request]) => request.action)).toEqual(["get"]);
});

it("refuses a stale target without falling back to the local daemon", async () => {
	const sshEndpoint = vi.fn();
	vi.stubGlobal("ao", { sshEndpoint });
	expect(await requestEndpoint(remote, { action: "clear" }, "other")).toBeNull();
	expect(sshEndpoint).not.toHaveBeenCalled();
});

it("requires explicit confirmation to return to native settings", async () => {
	const { user, call } = show();
	await user.click(await screen.findByRole("button", { name: "Use native settings" }));
	expect(call).toHaveBeenCalledTimes(1);
	call.mockResolvedValueOnce({ endpoint: { ...endpoint, configured: false, models: [], baseUrl: "", model: "" } });
	await user.click(screen.getAllByRole("button", { name: "Use native settings" })[1]);
	expect(call).toHaveBeenLastCalledWith(remote.target, remote.hostId, { action: "clear" });
});
