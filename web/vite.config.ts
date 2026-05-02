/// <reference types="vitest/config" />
import { writeFileSync } from "node:fs";
import { defineConfig, type Plugin } from "vite";
import react from "@vitejs/plugin-react";

const outDir = "../src/internal/webui/dist";

// The Go package embeds dist/ and needs it to exist in a checkout that has
// never built the web application, so a tracked .keep file lives there.
// Vite empties the directory on each build; this puts the file back.
const keep: Plugin = {
  name: "tritondrive-keep",
  closeBundle() {
    writeFileSync(`${outDir}/.keep`, "");
  },
};

// The production build lands where the Go daemon embeds it
// (src/internal/webui). During development, `npm run dev` proxies the API
// and WebDAV to a daemon on localhost:8080.
export default defineConfig({
  plugins: [react(), keep],
  build: {
    outDir,
    emptyOutDir: true,
    sourcemap: false,
  },
  server: {
    proxy: {
      "/api": "http://localhost:8080",
      "/dav": "http://localhost:8080",
    },
  },
  test: {
    environment: "jsdom",
    globals: true,
    setupFiles: ["./src/test/setup.ts"],
    css: false,
  },
});
