type NavigationFailure =
	| { source: "deep-link"; route: "unknown"; reason: "unsupported-route" }
	| { source: "notification" | "tray" | "deep-link"; route: "session"; reason: "missing-project" | "target-unavailable" | "stale-reference" };

// Only fixed categories. Never pass the location, IDs or notification content.
const reported = new Set<string>();
export function reportNavigationFailure({ source, route, reason }: NavigationFailure) {
	const key = `${source}:${route}:${reason}`;
	if (reported.has(key)) return;
	reported.add(key);
	console.warn("ao.navigation.unavailable", { source, route, reason });
}
