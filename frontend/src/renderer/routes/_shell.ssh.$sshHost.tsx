import { createFileRoute } from "@tanstack/react-router";
import { SshProjects } from "../components/SshRead";

// No API proxy, input, mutation or fallback to a local project. A terminal is
// shown only for a session of the verified snapshot.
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
	return <SshProjects hostId={hostId} project={project} session={session} />;
}
