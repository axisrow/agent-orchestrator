import { useEffect, useId, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import type { EndpointInput, EndpointStatus } from "../../../../shared/host-snapshot";
import { agentAccountProviderNames } from "../../../hooks/useAgentAccounts";
import { requestEndpoint, useRefreshAfterEndpointChange, type EndpointTarget } from "../../../hooks/useAgentEndpoint";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { SettingsOptionMenu } from "../SettingsOptionMenu";
import type { SshRead } from "../../../stores/ssh-read";

export function SshEndpointAccount({ connection }: { connection: SshRead }) {
	const { t } = useTranslation();
	const remote = useMemo(() => ({ target: connection.target, hostId: connection.snapshot.hostId }), [connection]);
	if (connection.snapshot.endpointAgent !== "claude-code") return null;
	return <section className="space-y-3">
		<h2 className="font-medium">{agentAccountProviderNames.claude} · {t("settings.harness.account")}</h2>
		<CustomEndpointMethod key={JSON.stringify([remote, connection.checkedAt])} remote={remote} />
	</section>;
}

export function endpointOrigin(baseUrl: string | undefined): string {
	const value = baseUrl?.trim() ?? "";
	try {
		return new URL(value).origin;
	} catch {
		return value;
	}
}

function validEndpointBaseUrl(value: string): boolean {
	const baseUrl = value.trim();
	if (!baseUrl || baseUrl.length > 2048 || /[?#\\\r\n\t]/.test(baseUrl)) return false;
	// Check the raw authority before WHATWG URL repairs slashes or drops empty userinfo.
	if (!/^https?:\/\/[^/@]+(?:\/|$)/i.test(baseUrl)) return false;
	let url: URL;
	try {
		url = new URL(baseUrl);
	} catch {
		return false;
	}
	if (!url.hostname || url.username || url.password || url.search || url.hash || url.port === "0") return false;
	const path = url.pathname.replace(/\/+$/, "");
	if (path.endsWith("/v1")) return false;
	if (url.protocol === "https:") return true;
	if (url.protocol !== "http:") return false;
	const host = url.hostname.toLowerCase().replace(/^\[|\]$/g, "");
	if (host === "localhost" || host === "::1") return true;
	const octets = host.split(".");
	return octets.length === 4 && octets[0] === "127" &&
		octets.every(octet => /^\d+$/.test(octet) && Number(octet) <= 255);
}

const tiers = ["haiku", "sonnet", "opus", "subagent"] as const;
const effortLevels = ["low", "medium", "high", "xhigh", "max"] as const;
const storageModes = ["keychain", "session", "hostEnv"] as const;
const storageHints = {
	keychain: "endpoint.storage.keychainHint",
	session: "endpoint.storage.sessionHint",
	hostEnv: "endpoint.storage.hostEnvHint",
} as const;
const errorKeys = {
	AGENT_ENDPOINT_KEY_REJECTED: "endpoint.rejected",
	AGENT_ENDPOINT_CATALOG_FORBIDDEN: "endpoint.forbidden",
	AGENT_ENDPOINT_NO_CATALOG: "endpoint.empty",
	AGENT_ENDPOINT_CATALOG_FAILED: "endpoint.failed",
	AGENT_ENDPOINT_CREDENTIAL: "endpoint.vault",
	AGENT_ENDPOINT_CREDENTIAL_MISSING: "endpoint.keyMissing",
	AGENT_ENDPOINT_INVALID: "endpoint.invalid",
} as const;

export function CustomEndpointMethod({ remote, onLogin }: { remote?: EndpointTarget; onLogin?: () => void }) {
	const { t } = useTranslation();
	const refresh = useRefreshAfterEndpointChange();
	const [saved, setSaved] = useState<{ hostId: string; endpoint: EndpointStatus }>();
	const [draft, setDraft] = useState<EndpointInput>();
	const [ids, setIds] = useState("");
	const [busy, setBusy] = useState(true);
	const [confirm, setConfirm] = useState(false);
	const [message, setMessage] = useState("");
	const [error, setError] = useState("");
	const password = useRef<HTMLInputElement>(null);
	const baseUrlErrorId = useId();
	const [baseUrlTouched, setBaseUrlTouched] = useState(false);

	function load(hostId: string, endpoint: EndpointStatus) {
		const { baseUrl, authStyle, models, model, haiku, sonnet, opus, subagent, maxContextTokens, autoCompactWindow, effort, credentialMode } = endpoint;
		setSaved({ hostId, endpoint });
		setDraft({ baseUrl, authStyle, models, model, haiku, sonnet, opus, subagent, maxContextTokens, autoCompactWindow, effort, storageMode: credentialMode || "keychain" });
		setIds(models.join(", "));
		if (password.current) password.current.value = "";
	}
	useEffect(() => {
		let live = true;
		void requestEndpoint(remote, { action: "get" }).then(result => {
			if (!live) return;
			if (result && "endpoint" in result) load(result.hostId, result.endpoint);
			else setError(t("endpoint.unavailable"));
			setBusy(false);
		});
		return () => { live = false; };
	}, [remote, t]);

	const nativeLogin = onLogin && <Button type="button" size="sm" variant="outline" disabled={busy} onClick={onLogin}>{t("endpoint.login")}</Button>;
	if (!draft || !saved) return busy ? <p role="status">{t("common.loading")}</p> : <div><p role="alert">{error}</p>{nativeLogin}</div>;
	const { hostId, endpoint } = saved;
	const baseUrlInvalid = baseUrlTouched && !validEndpointBaseUrl(draft.baseUrl);
	const models = [...new Set(ids.split(/[\s,]+/).filter(Boolean))];
	const storageMode = draft.storageMode || "keychain";
	// A kept key must be the one saved for this mode and origin. A session key
	// the daemon no longer holds needs re-entry even at the same origin.
	const keepKey = endpoint.configured && storageMode === endpoint.credentialMode && endpoint.hasApiKey
		&& endpointOrigin(endpoint.baseUrl) === endpointOrigin(draft.baseUrl)
		&& (storageMode !== "session" || endpoint.credentialHeld);
	const update = (patch: Partial<EndpointInput>) => {
		setError(""); setMessage(""); setConfirm(false);
		setDraft({ ...draft, ...patch });
	};
	const apply = async (action: "models" | "save" | "clear") => {
		if (busy) return;
		setConfirm(false);
		setMessage(""); setError("");
		if (action !== "clear" && !validEndpointBaseUrl(draft.baseUrl)) {
			setBaseUrlTouched(true);
			return;
		}
		const apiKey = password.current?.value;
		if (action !== "clear" && (!draft.baseUrl || (storageMode !== "hostEnv" && !keepKey && !apiKey))) {
			setError(t("endpoint.enterKey")); return;
		}
		if (action === "save" && (!models.length || [draft.model, ...tiers.map(k => draft[k])].some(id => id && !models.includes(id))
			|| (draft.autoCompactWindow != null && draft.maxContextTokens != null && draft.autoCompactWindow > draft.maxContextTokens))) {
			setError(t("endpoint.invalid")); return;
		}
		setBusy(true);
		const result = await requestEndpoint(remote, action === "clear" ? { action } : {
			action, body: { ...draft, baseUrl: draft.baseUrl.trim(), models, model: draft.model || models[0] || "", apiKey: apiKey || undefined },
		}, hostId);
		setBusy(false);
		if (!result || "code" in result) {
			const code = result?.code;
			const key = code && Object.hasOwn(errorKeys, code) ? errorKeys[code as keyof typeof errorKeys] : "endpoint.unavailable";
			setError(t(key)); return;
		}
		if ("models" in result) {
			if (!result.models.length) { setError(t("endpoint.empty")); return; }
			// Discovery is a preview. Preserve manual IDs, mappings and the
			// selected default even when the response is reordered or partial.
			const next = [...new Set([...models, ...result.models])];
			setIds(next.join(", "));
			setDraft({ ...draft, model: draft.model || next[0] });
			setMessage(t("endpoint.preview"));
			return;
		}
		load(hostId, result.endpoint);
		setMessage(t("settings.project.saved"));
		if (!remote) refresh();
	};
	const defaultLabel = t("inspector.promptOverride.default");
	const field = "flex min-w-0 flex-col gap-1 text-xs";
	const choices = models.map(value => ({ value, label: value }));
	return <form className="space-y-3 rounded-lg border p-4 text-sm" autoComplete="off" onSubmit={event => {
		event.preventDefault();
		void apply("save");
	}} noValidate>
		<div className="flex flex-wrap items-center justify-between gap-2">
			<h3 className="font-medium">{t("endpoint.custom")}</h3>
			{!endpoint.configured && nativeLogin}
			{endpoint.configured && <Button type="button" size="sm" variant="outline" disabled={busy} onClick={() => setConfirm(!confirm)}>{t("endpoint.native")}</Button>}
		</div>
		<p className="break-all font-mono text-xs text-muted-foreground">{hostId} · {endpoint.configured ? endpoint.baseUrl : t("endpoint.native")}</p>
		{confirm && <div className="flex items-center gap-2"><p>{t("endpoint.remove")}</p>
			<Button size="sm" variant="primary" type="button" onClick={() => void apply("clear")}>{t("endpoint.native")}</Button>
			<Button size="sm" type="button" variant="outline" onClick={() => setConfirm(false)}>{t("confirm.cancel")}</Button>
		</div>}
		<p className="text-xs text-muted-foreground">{t("endpoint.scope")}</p>
		{endpoint.configured && endpoint.credentialMode === "session" && !endpoint.credentialHeld && <p role="status" className="text-xs text-muted-foreground">{t("endpoint.keyMissing")}</p>}
		<fieldset disabled={busy || confirm} className="grid min-w-0 grid-cols-2 gap-3">
			<label className={field + " col-span-2"}>{t("settings.gateway.baseUrl")}
				<Input type="url" required spellCheck={false} autoCorrect="off" maxLength={2048} value={draft.baseUrl} placeholder={t("settings.gateway.baseUrlHint")}
					aria-invalid={baseUrlInvalid ? true : undefined}
					aria-describedby={baseUrlInvalid ? baseUrlErrorId : undefined}
					onBlur={() => setBaseUrlTouched(true)}
					onChange={event => {
						if (endpointOrigin(event.target.value) !== endpointOrigin(draft.baseUrl) && password.current) password.current.value = "";
						update({ baseUrl: event.target.value });
					}} />
				{baseUrlInvalid && <p id={baseUrlErrorId} role="alert" className="text-xs text-error">{t("endpoint.baseUrlInvalid")}</p>}
			</label>
			<label className={field}>{t("endpoint.key")}
				<Input ref={password} type="password" autoComplete="new-password" spellCheck={false} required={!keepKey && storageMode !== "hostEnv"}
					maxLength={2048} placeholder={keepKey ? "••••••••" : ""} onChange={() => { setMessage(""); setError(""); }} />
			</label>
			<div className={field}>{t("endpoint.auth")}
				<SettingsOptionMenu aria-label={t("endpoint.auth")} value={draft.authStyle} disabled={busy || confirm}
					options={[{ value: "bearer", label: "Bearer" }, { value: "api-key", label: "x-api-key" }]}
					onChange={(authStyle: EndpointInput["authStyle"]) => update({ authStyle })} />
			</div>
			<div className={field + " col-span-2"}>{t("endpoint.storage")}
				<SettingsOptionMenu aria-label={t("endpoint.storage")} value={storageMode} disabled={busy || confirm}
					options={storageModes.map(value => ({ value, label: t(`endpoint.storage.${value}`) }))}
					onChange={(mode: EndpointInput["storageMode"]) => update({ storageMode: mode || undefined })} />
				<p className="text-muted-foreground">{t(storageHints[storageMode])}</p>
			</div>
			<label className={field + " col-span-2"}>{t("endpoint.ids")}
				<Input value={ids} required spellCheck={false} autoCorrect="off" onChange={event => { setIds(event.target.value); update({}); }} />
			</label>
			<Button type="button" size="sm" variant="outline" onClick={() => void apply("models")}>{t("endpoint.list")}</Button>
			{(["model", ...tiers] as const).map(key => {
				const label = key === "model" ? t("settings.gateway.model") : key === "subagent" ? t("endpoint.subagent") : key[0].toUpperCase() + key.slice(1);
				const value = draft[key] || (key === "model" ? models[0] : "") || "";
				return <div key={key} className={field}>{label}
					<SettingsOptionMenu aria-label={label} value={value} placeholder={value || defaultLabel} disabled={busy || confirm || !models.length}
						options={key === "model" ? choices : [{ value: "", label: defaultLabel }, ...choices]} onChange={id => update({ [key]: id || undefined })} />
				</div>;
			})}
			{(["maxContextTokens", "autoCompactWindow"] as const).map(key => <label key={key} className={field}>
				{key === "maxContextTokens" ? t("endpoint.context") : t("endpoint.compact")}
				<Input type="number" step={1} min={key === "maxContextTokens" ? 1 : 100000} max={10000000} value={draft[key] ?? ""}
					onChange={event => update({ [key]: event.target.value === "" ? undefined : Number(event.target.value) })} />
			</label>)}
			<div className={field}>{t("settings.models.effort")}
				<SettingsOptionMenu aria-label={t("settings.models.effort")} value={draft.effort ?? ""} disabled={busy || confirm}
					options={[{ value: "" as const, label: defaultLabel }, ...effortLevels.map(value => ({ value, label: value }))]}
					onChange={effort => update({ effort: effort || undefined })} />
			</div>
			<Button type="submit" className="self-end" size="sm">{t("settings.gateway.save")}</Button>
		</fieldset>
		{error && <p role="alert" className="text-xs text-error">{error}</p>}
		{(busy || message) && <p role="status" className="text-xs">{busy ? t("common.loading") : message}</p>}
	</form>;
}
