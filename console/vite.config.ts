import { defineConfig } from "vite";
import preact from "@preact/preset-vite";

// Built into the operator binary (internal/apiserver/console/dist, go:embed) and served at
// /console/ by internal/apiserver — hence the base path and the out directory.
export default defineConfig({
  plugins: [preact()],
  base: "/console/",
  build: { outDir: "../internal/apiserver/console/dist", emptyOutDir: true },
  server: { proxy: { "/api": { target: "https://localhost:8091", secure: false } } },
});
