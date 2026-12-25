import { writeFileSync, mkdirSync } from "node:fs";

import { spec } from "./public.mjs";
const out = new URL("./generated/", import.meta.url);
mkdirSync(out, { recursive: true });
const source = [`// Generated from api/core.json by client.mjs. Do not edit.
function url(path, params, query) {
  const values = params instanceof URLSearchParams ? Object.fromEntries(params) : params;
  const suffix = new URLSearchParams();
  for (const name of query) {
    if (values[name] != null) suffix.set(name, values[name]);
  }
  const route = path.replace(/{(\\w+)}/g, (_, key) => encodeURIComponent(values[key]));
  return suffix.size ? route + "?" + suffix : route;
}

async function request(path, init, { signal, token } = {}) {
  const headers = new Headers(init.headers);
  if (token != null) headers.set("Authorization", "Bearer " + token);
  const response = await fetch(path, { ...init, signal, headers });
  if (!response.ok) {
    const problem = await response.json().catch(() => null);
    throw new Error(problem?.detail || "Request failed (" + response.status + ")");
  }
  if (response.status === 204) return;
  return response.json();
}
`];

for (const [path, methods] of Object.entries(spec.paths)) {
  for (const [verb, op] of Object.entries(methods)) {
    const query = (op.parameters ?? []).filter(p => p.in === "query").map(p => p.name);
    const headerFields = (op.parameters ?? []).filter(p => p.in === "header").map(p => p.name);
    const name = op.operationId;
    source.push(`export function ${name}Url(params = {}) {
  return url(${JSON.stringify(path)}, params, ${JSON.stringify(query)});
}
`);
    const success = Object.entries(op.responses).find(([code]) => code.startsWith("2"))[1];
    if (success.content && !success.content["application/json"]) continue; // Binary endpoints use native links and images.
    const form = op.requestBody?.content["multipart/form-data"];
    const json = op.requestBody?.content["application/json"];
    if (op.requestBody && !form && !json) throw new Error("Unsupported request type for " + name);
    const bodySchema = (form ?? json)?.schema;
    const schema = bodySchema?.$ref
      ? spec.components.schemas[bodySchema.$ref.replace("#/components/schemas/", "")]
      : bodySchema;
    if (op.requestBody && !schema?.properties) throw new Error("Unsupported request schema for " + name);
    const fields = op.requestBody ? JSON.stringify(Object.keys(schema.properties)) : null;
    const setup = form ? `  const body = new FormData();
  for (const field of ${fields}) {
    if (params[field] != null) body.append(field, params[field]);
  }
` : json ? `  const body = JSON.stringify(Object.fromEntries(${fields}.map(field => [field, params[field]])));
` : "";
    const initialHeaders = json ? '{"Content-Type": "application/json"}' : '{}';
    const headerSetup = headerFields.length ? `  const headers = ${initialHeaders};
  for (const field of ${JSON.stringify(headerFields)}) {
    if (params[field] != null) headers[field] = params[field];
  }
` : "";
    const headers = headerFields.length ? ", headers" : json ? ", headers: " + initialHeaders : "";
    source.push(`export function ${name}(params = {}, options = {}) {
${setup}${headerSetup}  return request(${name}Url(params), {method: "${verb.toUpperCase()}"${headers}${op.requestBody ? ", body" : ""}}, options);
}
`);
  }
}
writeFileSync(new URL("core.js", out), source.join("\n"));
