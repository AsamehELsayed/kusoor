import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

// The page is served by the Go server. In `npm run dev` the API is proxied to it.
export default defineConfig({
  plugins: [react()],
  server: { proxy: { "/v1": "http://127.0.0.1:8080" } },
  // The page policy is "self" only, so nothing may be inlined as a data: URL.
  build: { assetsInlineLimit: 0 },
});
