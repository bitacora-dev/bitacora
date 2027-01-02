import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// Builds straight into internal/webui/dist, which go:embed picks up
// (ADR-0001). See internal/webui/embed.go and web/README.md.
export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    // Vite 7 moved the default target from "modules" to
    // "baseline-widely-available" (Chrome/Edge 111, Firefox 114, Safari 16.4
    // in Vite 8). Pin the target Vite 6 used so the upgrade does not change
    // which browsers get a working bundle; raising it is a separate decision.
    target: ["es2020", "edge88", "firefox78", "chrome87", "safari14"],
    outDir: "../internal/webui/dist",
    emptyOutDir: true,
  },
  server: {
    proxy: {
      // `npm run dev` talks to a real hub on 8081 for API calls, so the
      // dashboard can be developed without rebuilding the Go binary.
      "/v1": "http://127.0.0.1:8081",
    },
  },
});
