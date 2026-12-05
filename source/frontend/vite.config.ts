import { defineConfig, type Plugin } from "vite";

// The release app runs no page script (CSP script-src 'none'). The native shell injects
// dist/app.js into an isolated WKContentWorld, so the built index.html must not load it.
const stripEntryScript: Plugin = {
  name: "strip-entry-script",
  apply: "build",
  enforce: "post",
  transformIndexHtml(html) {
    return html.replace(/\s*<script\b[^>]*>\s*<\/script>/g, "");
  },
};

export default defineConfig(({ mode }) => ({
  base: "./",
  plugins: [{
    // The phone runs the same Verity app as desktop; only its web view draws under the notch and home bar.
    name: "mobile-entry",
    transformIndexHtml: {
      order: "pre",
      handler(html) {
        return mode === "mobile" ? html.replace('initial-scale=1', 'initial-scale=1, viewport-fit=cover') : html;
      },
    },
  }, stripEntryScript],
  esbuild: {
    jsx: "automatic",
    jsxImportSource: "preact",
  },
  server: {
    host: "127.0.0.1",
    port: 5173,
    strictPort: true,
    // `?backend=http` talks to the devserver build of the Go core (cmd/desktop/devserver.go).
    proxy: { "/__dev": { target: "http://127.0.0.1:42880", changeOrigin: false } },
  },
  build: {
    outDir: "dist",
    emptyOutDir: true,
    sourcemap: false,
    cssCodeSplit: false,
    modulePreload: false,
    assetsInlineLimit: 0,
    target: "es2022",
    rollupOptions: {
      input: "index.html",
      output: {
        // One classic script with fixed names: the shell injects /app.js as a WKUserScript.
        format: "iife",
        entryFileNames: "app.js",
        assetFileNames: (asset) => (asset.names.some((n) => n.endsWith(".css")) ? "app.css" : "[name][extname]"),
        inlineDynamicImports: true,
      },
    },
  },
}));
