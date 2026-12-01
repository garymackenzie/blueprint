import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// The build lands where bp-hub embeds it (internal/hub/webui). `npm run dev`
// proxies the API to a local hub (make dev-up), so the UI hot-reloads.
export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    outDir: "../internal/hub/webui/dist",
    emptyOutDir: true,
    sourcemap: false,
    chunkSizeWarningLimit: 900,
  },
  server: {
    proxy: { "/api": "http://localhost:8080" },
  },
  test: {
    environment: "jsdom",
    globals: true,
    setupFiles: ["./src/test-setup.ts"],
  },
});
