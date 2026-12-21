import { defineConfig } from "@playwright/test";

const port = Number(process.env.AO_E2E_PORT ?? 15513);
const baseURL = `http://127.0.0.1:${port}`;

export default defineConfig({
	testMatch: "record.ts",
	timeout: 300_000,
	outputDir: "../../test-results/overview-frames",
	use: {
		baseURL,
		viewport: { width: 1280, height: 720 },
		deviceScaleFactor: 1.5,
		locale: "en-US",
		colorScheme: "dark",
		launchOptions: { executablePath: process.env.AO_DEMO_CHROMIUM },
	},
	webServer: {
		command: `npm run dev:web -- --host 127.0.0.1 --port ${port} --strictPort`,
		cwd: process.cwd(),
		env: { AO_DEV_API_TARGET: "" },
		url: baseURL,
		reuseExistingServer: false,
	},
});
