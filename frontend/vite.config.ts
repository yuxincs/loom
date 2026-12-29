import { cpSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { defineConfig } from "vite";

// PDF.js looks these up by name at runtime. Serve the same local resources
// in production as Vite serves from node_modules during development.
const pdfjs = fileURLToPath(
  new URL("./node_modules/pdfjs-dist/", import.meta.url)
);
export default defineConfig({
  plugins: [
    {
      name: "pdfjs-resources",
      apply: "build",
      writeBundle({ dir }) {
        if (!dir) throw new Error("PDF.js assets require a build directory");
        for (const path of [
          "cmaps",
          "standard_fonts",
          "iccs",
          "wasm",
          "LICENSE",
        ])
          cpSync(join(pdfjs, path), join(dir, "pdfjs", path), {
            recursive: true,
          });
      },
    },
  ],
  server: {
    fs: { allow: [".", "../api/generated"] },
    proxy: { "/api": "http://127.0.0.1:8020" },
  },
});
