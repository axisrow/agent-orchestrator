import tailwindcss from "@tailwindcss/vite";
import { fileURLToPath } from "node:url";
import { build, preview } from "vite";
import { clearProcessAoEnv } from "./web-preview-bridge.mjs";

// Serve only a static bundle. Don't load renderer config, daemon proxies,
// preview bridge, env files, HMR or the ordinary app entry point.
clearProcessAoEnv();
const config = {
	root: "src/renderer/fleet-demo",
	configFile: false,
	envDir: false,
	publicDir: false,
	build: { outDir: "../../../node_modules/.cache/fleet-demo", emptyOutDir: true },
};
await build({
	...config,
	plugins: [tailwindcss()],
	resolve: {
		alias: {
			"@aoagents/product-ui": fileURLToPath(
				new URL("../../packages/product-ui/src/index.ts", import.meta.url),
			),
		},
		dedupe: ["react", "react-dom", "motion", "clsx", "tailwind-merge"],
	},
});
const server = await preview({ ...config, preview: { host: "127.0.0.1" } });
server.printUrls();
