import { cp, mkdir, rm, writeFile } from "node:fs/promises";
import { join } from "node:path";
import SwaggerParser from "@apidevtools/swagger-parser";
import swaggerUI from "swagger-ui-dist";

process.chdir(import.meta.dirname);
// The old docs builder copied the private provider contract into dist.
// Remove that stale artifact even if a subsequent validation fails.
await rm("dist/ai.json", { force: true });
const { spec } = await import("./public.mjs");
await SwaggerParser.validate(spec);
await mkdir("dist", { recursive: true });
await cp("core.json", "dist/core.json");
for (const file of ["swagger-ui.css", "swagger-ui-bundle.js", "LICENSE"]) {
  await cp(join(swaggerUI.getAbsoluteFSPath(), file), join("dist", file));
}

await writeFile("dist/index.html", `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Loom API</title>
  <link rel="stylesheet" href="./swagger-ui.css">
  <style>
    body { margin: 0; background: #fafafa; font: 16px system-ui, sans-serif; }
    nav { display: flex; gap: 2rem; align-items: center; background: #144f45; padding: 1rem 4vw; color: white; }
  </style>
</head>
<body>
  <nav><strong>Loom API</strong></nav>
  <div id="docs"></div>
  <script src="./swagger-ui-bundle.js"></script>
  <script>
    SwaggerUIBundle({
      url: "./core.json",
      dom_id: "#docs",
      deepLinking: true,
      supportedSubmitMethods: [],
      validatorUrl: null
    });
  </script>
</body>
</html>
`);
