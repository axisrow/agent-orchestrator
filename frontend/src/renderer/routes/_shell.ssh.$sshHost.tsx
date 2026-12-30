import { createFileRoute } from "@tanstack/react-router";
import { SshProjects } from "../components/SshRead";

// URL navigation is view-only. A manual launch requires an explicit action.
export const Route = createFileRoute("/_shell/ssh/$sshHost")({
	validateSearch: (search: Record<string, unknown>) => ({
		project: typeof search.project === "string" ? search.project : undefined,
		session: typeof search.session === "string" ? search.session : undefined,
	}),
	component: SshProjectRoute,
});

function SshProjectRoute() {
	const { sshHost: hostId } = Route.useParams();
	const { project, session } = Route.useSearch();
	return <SshProjects key={JSON.stringify([hostId, project, session])} hostId={hostId} project={project} session={session} />;
}
