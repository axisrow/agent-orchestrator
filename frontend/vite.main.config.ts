import { defineConfig } from "vite";
import { qaPreviewRequested } from "./qa-preview-config";

// better-sqlite3 is a native module rebuilt for Electron by Forge. Keep it out
// of Vite's bundle so the packaged app loads the rebuilt binary from
// node_modules (the auto-unpack plugin moves that binary outside app.asar).
export default defineConfig({
	define: { __AO_QA_PREVIEW__: JSON.stringify(qaPreviewRequested(process.env)) },
	build: {
		rollupOptions: {
			external: ["better-sqlite3"],
		},
	},
});
