import { createFileRoute } from "@tanstack/react-router";
import { SshProjects } from "../components/SshRead";

// No API proxy, terminal, mutation or fallback to a local project.
export const Route = createFileRoute("/_shell/ssh/$sshHost")({
	validateSearch: (search: Record<string, unknown>) => ({
		project: typeof search.project === "string" ? search.project : undefined,
	}),
	component: SshProjectRoute,
});

function SshProjectRoute() {
	const { sshHost: hostId } = Route.useParams();
	const { project } = Route.useSearch();
	return <SshProjects hostId={hostId} project={project} />;
}
