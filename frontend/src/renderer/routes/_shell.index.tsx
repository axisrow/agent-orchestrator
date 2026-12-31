import { createFileRoute } from "@tanstack/react-router";
import { aoBridge } from "../lib/bridge";
import { HomePage } from "../components/HomePage";
import { MigrationPopup } from "../components/MigrationPopup";

export const Route = createFileRoute("/_shell/")({
	component: ShellIndex,
});

function ShellIndex() {
	return (
		<>
			{!aoBridge.launch?.superAO && <MigrationPopup />}
			<HomePage />
		</>
	);
}
