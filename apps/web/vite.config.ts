import react from "@vitejs/plugin-react";
import { defineConfig, loadEnv } from "vite";

export default defineConfig(({ mode }) => {
	const env = loadEnv(mode, ".", "");
	const apiTarget = env.PATTO_API_TARGET || "http://127.0.0.1:8080";
	return {
		plugins: [react()],
		server: {
			proxy: {
				"/api": {
					target: apiTarget,
				},
				"/ws": {
					target: apiTarget,
					ws: true,
				},
				"/healthz": {
					target: apiTarget,
				},
			},
		},
	};
});
