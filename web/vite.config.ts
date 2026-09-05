import { defineConfig } from "vite";
import cesium from "vite-plugin-cesium";

/**
 * Cesium is not an ordinary npm library: it ships a large folder of runtime
 * assets (star textures for the skybox, web workers that decode terrain and
 * imagery, i18n files) that it fetches at runtime from `window.CESIUM_BASE_URL`.
 * Importing the package is not enough — without those assets on disk and that
 * global set, the viewer constructs and then fails to draw.
 *
 * vite-plugin-cesium copies the asset folder into the build and defines the
 * global for both dev and production. It is the whole reason this plugin exists.
 */
export default defineConfig({
  plugins: [cesium()],
  server: {
    port: 5173,
    // Proxy /api to the Go server so the browser sees one origin and we never
    // need CORS headers in development. In production the Go binary serves the
    // built files itself, so the same-origin assumption holds there too.
    proxy: {
      "/api": {
        target: "http://localhost:8080",
        changeOrigin: true,
        rewrite: (p) => p.replace(/^\/api/, ""),
      },
    },
  },
  build: {
    outDir: "dist",
    // NO manualChunks FOR CESIUM. In a production build the plugin marks the
    // package external, copies the prebuilt library to dist/cesium and loads it
    // from a script tag — so Cesium is already its own cacheable artefact, and
    // naming it in manualChunks makes Rollup fail outright ("cannot be included
    // in manualChunks because it is resolved as an external module").
  },
});
