// This check never writes a bundle or a client.
import assert from "node:assert/strict";
import SwaggerParser from "@apidevtools/swagger-parser";
import Ajv from "ajv";

process.chdir(import.meta.dirname);
const spec = await SwaggerParser.validate("ai.json", {
  resolve: { external: false },
});
assert.equal(spec["x-internal"], true);
// Keep the original method, path and operation ID of every supported role.
// Validate each example against its own dialect even on a shared endpoint.
const profiles = [
  ["post", "/v1/chat/completions", "completeDocumentTask", ["ocr", "title"]],
  ["post", "/v1/embeddings", "embedContent", ["standard", "legacy"], "Embedding"],
  ["post", "/v1/rerank", "rerankPassages", ["standard", "legacy"], "Rerank"],
  ["get", "/v1/embeddings/model", "getEmbeddingModel", ["legacy"]],
  ["post", "/v1/ocr", "recognizeDocument", ["legacy"]],
  ["post", "/v1/title", "suggestTitle", ["legacy"]],
];
const validator = new Ajv({ strict: false, validateFormats: false });

// Verify each dialect's bounds independently of the other branch of anyOf.
function checkRerankLimits(validate, example, kind, limit, label) {
  const field = kind === "Request" ? "documents" : "results";
  const item = example[field][0];
  for (const length of [0, 1, 10, 11, 50, 51]) {
    const items = Array.from({ length }, (_, index) =>
      kind === "Request" ? item : { ...item, index },
    );
    assert.equal(validate({ ...example, [field]: items }), length > 0 && length <= limit,
      `${label} with ${length} ${field}`);
  }
  if (kind === "Response") {
    for (const index of [-1, limit]) {
      assert(!validate({ ...example, results: [{ ...item, index }] }), `${label} index ${index}`);
    }
  }
}

let examples = 0;
for (const [path, item] of Object.entries(spec.paths)) {
  for (const [method, operation] of Object.entries(item)) {
    if (!["get", "put", "post", "delete", "options", "head", "patch", "trace"].includes(method)) continue;
    assert.equal(operation["x-internal"], true, `${method} ${path} must be internal`);
    assert(profiles.some(([m, p]) => m === method && p === path), `Add examples for ${method} ${path}`);
  }
}
for (const [method, path, id, names, family] of profiles) {
  const operation = spec.paths[path]?.[method];
  assert.equal(operation?.operationId, id, `${method} ${path}`);
  const messages = [["Response", operation.responses[200]]];
  if (method === "post") {
    const body = operation.requestBody;
    assert(body?.required, path);
    if (path === "/v1/ocr") {
      assert(body.content["multipart/form-data"]?.schema.properties.file, path);
      assert(operation.responses[200].content["multipart/mixed"], path);
    } else {
      messages.push(["Request", body]);
    }
  }
  for (const [kind, message] of messages) {
    const media = message.content["application/json"];
    const check = validator.compile(media.schema);
    for (const name of names)
      assert(media.examples?.[name], `Missing ${path} ${kind} ${name} example`);
    for (const [name, { value }] of Object.entries(media.examples)) {
      const label = `${path} ${kind} ${name}`;
      assert(check(value), `${label} — ${validator.errorsText(check.errors)}`);
      if (family) {
        const prefix = name === "legacy" ? "Legacy" : "";
        const schema = spec.components.schemas[prefix + family + kind];
        const dialect = validator.compile(schema);
        assert(dialect(value), `${label} — ${validator.errorsText(dialect.errors)}`);
        if (family === "Rerank") {
          checkRerankLimits(dialect, value, kind, name === "legacy" ? 10 : 50, label);
        }
      }
      examples++;
    }
  }
}
console.log(`Validated private OpenAPI ${spec.info.version} and ${examples} examples`);
