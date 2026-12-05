// Issue 400 regression: crash screen with React error #185 (maximum update
// depth exceeded) on session_detail, app 0.10.261129, 2026-11-29T12:06:43Z.
// The decoded minified stack lands in React's nested-update throw, reached
// through dispatchSetState from @radix-ui/react-popper's attach code after
// the composeRefs machinery in the button chunk re-dispatched during commit:
// PopperContent composed its ref as
//
//   useComposedRefs(forwardedRef, (node) => setContent(node))
//
// — an inline arrow inside the useCallback deps — so the composed ref
// identity changed on every render. Each re-render of a mounted popper
// content (any tooltip, popover, dropdown or select whose surface re-renders
// with the session fact stream, the 15s workspace poll, the facts-convergence
// invalidations of #399 and the terminal-verdict polling of #393) detached
// and reattached the ref, dispatching setContent(null) and setContent(node)
// from inside the commit phase; under a burst of those re-renders in one task
// the nested-update counter crossed React's 50-update limit and the surface
// crashed. Reload cleared it because the churn needed a burst of fact
// commits, not stable state.
//
// Upstream removed the unstable composition in @radix-ui/react-popper 1.4.0
// (useComposedRefs(forwardedRef, setContent) — a stable setter, so the
// composed callback identity no longer changes per render). The package.json
// override pins 1.4.1; this suite fails if the installed dependency regresses
// to the unstable composition again. It failed before the override against
// 1.3.0 (and against the 1.4.0-rc the crashed build shipped with, whose
// minified frame this decode reproduces from the app bundle).
import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { describe, expect, it } from "vitest";

describe("popper ref composition (issue 400)", () => {
	it("keeps @radix-ui/react-popper on the stable composed-ref composition", () => {
		const require = createRequire(import.meta.url);
		const entry = require.resolve("@radix-ui/react-popper");
		const source = readFileSync(join(dirname(entry), "index.mjs"), "utf8");
		// The unstable inline arrow must not come back: it made every re-render
		// of a mounted popper content a commit-phase setContent(null/node) pair.
		expect(source).not.toContain("useComposedRefs(forwardedRef, (node) => setContent(node))");
		// And the stable composition must be in place.
		expect(source).toContain("useComposedRefs(forwardedRef, setContent)");
	});
});
