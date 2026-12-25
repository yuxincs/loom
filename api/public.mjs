import { readFileSync } from "node:fs";

// The docs and both generators share this publication boundary. Only local
// references are valid, so an external or private schema cannot leak by $ref.
export const spec = JSON.parse(
  readFileSync(new URL("./core.json", import.meta.url), "utf8"),
  (key, value) => {
    if (key === "x-internal" && value !== false)
      throw new Error("Internal content in the public contract");
    if (key === "$ref" && !value.startsWith("#/"))
      throw new Error("Public schema references must be local");
    return value;
  },
);
if (Object.keys(spec.paths).some(path => !path.startsWith("/api/v1/")))
  throw new Error("Only /api/v1/ operations belong in the public contract");
