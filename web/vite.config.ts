import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import { tanstackStart } from "@tanstack/react-start/plugin/vite";
import { nitro } from "nitro/vite";

const nitroPreset =
  (globalThis as { process?: { env?: Record<string, string | undefined> } }).process?.env
    ?.NITRO_PRESET || "cloudflare-module";

export default defineConfig({
  // A new value for every build: cached pages never outlive the build whose
  // scripts they name (src/server/pageCache.ts).
  define: {
    __BUILD_ID__: JSON.stringify(Date.now().toString(36))
  },
  plugins: [
    tanstackStart({
      router: {
        entry: "routes/router",
        generatedRouteTree: "start-routeTree.gen.ts",
        quoteStyle: "double",
        routesDirectory: "start-routes",
        semicolons: true
      }
    }),
    react(),
    nitro({
      preset: nitroPreset,
      compatibilityDate: "2026-06-13",
      ...(nitroPreset.indexOf("cloudflare") === 0
        ? {
            cloudflare: {
              deployConfig: false
            }
          }
        : {})
    })
  ],
  environments: {
    ssr: {
      build: {
        rollupOptions: {
          input: "./src/server.ts"
        }
      }
    }
  }
});
