import { useEffect, useState } from "react";
import type { DockerTarget } from "../../shared/host-snapshot";
import { DockerHostRead } from "./DockerHostRead";
import { SshForm } from "./SshRead";
import { useTranslation } from "react-i18next";
import { useCloudSession } from "../lib/cloud-session";
import { useUiStore } from "../stores/ui-store";
import { RemoteHostsSettings } from "./settings/RemoteHostsSettings";
import { Button } from "./ui/button";
import {
	DialogClose, DialogContent, DialogTitle,
	settingsDialogBodyClass, settingsDialogContentClass, settingsDialogFooterClass, settingsDialogHeaderClass,
} from "./ui/dialog";

// Mounted inside the dialog portal only after an explicit click. Do not start
// another useRemoteHosts subscription here: it reconnects saved hosts.
function RemoteHostSetup() {
	const [target, setTarget] = useState<DockerTarget | null>(null);
	useEffect(() => {
		void window.ao?.localDocker?.target().then(setTarget).catch(() => setTarget(null));
	}, []);
	return <>
		{window.ao?.readSshHost && <SshForm />}
		{target && <DockerHostRead target={target} />}
		<CloudHostSetup localAvailable={!!target || !!window.ao?.readSshHost} />
	</>;
}

function CloudHostSetup({ localAvailable }: { localAvailable: boolean }) {
	const { t } = useTranslation();
	const developerMode = useUiStore((state) => state.developerMode);
	const { status, session } = useCloudSession();

	if (!window.ao?.remotes?.add || !window.ao.remotes.list) {
		return <p role="alert">{t("home.remoteUnsupported")}</p>;
	}
	if (status === "loading") return <p role="status">{t("common.loading")}</p>;
	if (status !== "authenticated" || !session?.user.id) {
		return localAvailable ? null : <p role="status">{t("home.remoteAccount")}</p>;
	}
	if (!developerMode) return localAvailable ? null : <p role="status">{t("home.remoteDeveloper")}</p>;
	return <RemoteHostsSettings titleHidden />;
}

export function RemoteHostDialogContent() {
	const { t } = useTranslation();
	return (
		<DialogContent className={settingsDialogContentClass} showCloseButton={false} aria-describedby={undefined}>
			<div className={settingsDialogHeaderClass}>
				<DialogTitle>{t("home.connectRemote")}</DialogTitle>
			</div>
			<div className={settingsDialogBodyClass}>
				<RemoteHostSetup />
			</div>
			<div className={settingsDialogFooterClass}>
				<DialogClose asChild>
					<Button type="button" variant="footer">{t("confirm.cancel")}</Button>
				</DialogClose>
			</div>
		</DialogContent>
	);
}
