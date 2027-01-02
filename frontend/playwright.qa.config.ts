import { defineConfig } from "@playwright/test";

// QA cards are intentionally disabled by dev:web's preview mode. Exercise
// the normal renderer path with a fake bridge and intercepted daemon API.
const port = Number(process.env.AO_QA_WEB_PORT ?? 39123);
const apiPort = Number(process.env.AO_QA_API_PORT ?? 39124);
const executablePath = process.env.AO_QA_CHROMIUM_EXECUTABLE;

export default defineConfig({
	testDir: "e2e-daemon",
	workers: 1,
	use: {
		baseURL: `http://127.0.0.1:${port}`,
		trace: "retain-on-failure",
		...(executablePath ? { launchOptions: { executablePath } } : {}),
	},
	webServer: {
		command: `node node_modules/vite/bin/vite.js --config vite.renderer.config.ts --host 127.0.0.1 --port ${port} --strictPort`,
		port,
		reuseExistingServer: false,
		env: {
			VITE_NO_ELECTRON: "0",
			VITE_AO_API_BASE_URL: `http://127.0.0.1:${apiPort}`,
			AO_DEV_API_TARGET: "",
		},
	},
});
