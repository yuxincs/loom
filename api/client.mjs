import { mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { spec } from "./public.mjs";

// This generator and the Swift generator consume only the validated public schema.
const schemas = spec.components.schemas;
const quote = JSON.stringify;
const upper = s => s[0].toUpperCase() + s.slice(1);
const refName = schema => schema.$ref.split("/").at(-1);

function typeOf(schema, indent = "") {
  if (schema.nullable) return typeOf({ ...schema, nullable: false }, indent) + " | null";
  if (schema.$ref) return refName(schema);
  if (schema.enum) return schema.enum.map(v => quote(v)).join(" | ");
  if (schema.allOf) return schema.allOf.map(v => typeOf(v, indent)).join(" & ");
  switch (schema.type) {
    case "string": return schema.format === "binary" ? "Blob" : "string";
    case "integer": case "number": return "number";
    case "boolean": return "boolean";
    case "array": return `Array<${typeOf(schema.items, indent)}>`;
    case "object": return objectType(schema, indent);
    default: throw new Error("Unsupported client schema: " + quote(schema));
  }
}

function objectType(schema, indent) {
  // The contract uses oneOf with required fields for exclusive alternatives
  // such as a saved webhook reference or a replacement URL.
  const choices = schema.oneOf?.map(rule => {
    if (Object.keys(rule).length !== 1 || rule.required?.length !== 1 ||
        !Object.hasOwn(schema.properties, rule.required[0])) {
      throw new Error("Unsupported oneOf alternative: " + quote(rule));
    }
    return rule.required[0];
  });
  return (choices ?? [null]).map(choice => {
    const fields = Object.entries(schema.properties).map(([key, value]) => {
      const name = /^\w+$/.test(key) ? key : quote(key);
      const required = schema.required?.includes(key) || key === choice;
      const type = choices?.includes(key) && key !== choice ? "never" : typeOf(value, indent + "  ");
      return `${indent}  ${name}${required ? "" : "?"}: ${type};`;
    });
    return `{\n${fields.join("\n")}\n${indent}}`;
  }).join(" | ");
}

const source = [`// Generated from api/core.json by client.mjs. Do not edit.
function url(path: string, params: Record<string, unknown> | URLSearchParams, query: string[]): string {
  const values = params instanceof URLSearchParams ? Object.fromEntries(params) : params;
  const suffix = new URLSearchParams();
  for (const name of query) {
    if (values[name] != null) suffix.set(name, String(values[name]));
  }
  const route = path.replace(/{(\\w+)}/g, (_, key: string) => encodeURIComponent(String(values[key])));
  return suffix.size ? route + "?" + suffix : route;
}

export type RequestOptions = {
  /** Server origin. Defaults to the current browser origin. */
  baseUrl?: string | URL;
  signal?: AbortSignal;
  token?: string;
};

async function request(path: string, init: RequestInit, { baseUrl, signal, token }: RequestOptions): Promise<Response> {
  const headers = new Headers(init.headers);
  if (token != null) headers.set("Authorization", "Bearer " + token);
  const response = await fetch(baseUrl ? new URL(path, baseUrl) : path, { ...init, signal: signal ?? null, headers });
  if (!response.ok) {
    const problem: Error | null = await response.json().catch(() => null);
    throw new Error(problem?.detail || "Request failed (" + response.status + ")");
  }
  return response;
}

// Keep path parameters, headers and unrelated object properties out of the JSON body.
function jsonBody<T extends object>(params: T, fields: (keyof T)[]): string {
  return JSON.stringify(Object.fromEntries(fields.map(field => [field, params[field]])));
}
`];

for (const [name, schema] of Object.entries(schemas)) {
  source.push(`export type ${name} = ${typeOf(schema)};\n`);
}

function responseType(op) {
  const types = new Set();
  for (const [code, response] of Object.entries(op.responses)) {
    if (!code.startsWith("2")) continue;
    if (code === "204") types.add("void");
    else if (response.content?.["application/json"]) types.add(typeOf(response.content["application/json"].schema));
    else if (Object.values(response.content ?? {}).some(v => v.schema?.format === "binary")) types.add("Blob");
    else throw new Error("Unsupported response for " + op.operationId);
  }
  if (types.size !== 1) throw new Error("Expected one success type for " + op.operationId);
  return [...types][0];
}

function operation(path, verb, op) {
  const name = op.operationId;
  const params = op.parameters ?? [];
  const query = params.filter(p => p.in === "query").map(p => p.name);
  const route = params.filter(p => p.in === "path" || p.in === "query");
  const headers = params.filter(p => p.in === "header");
  const form = op.requestBody?.content["multipart/form-data"]?.schema;
  const json = op.requestBody?.content["application/json"]?.schema;
  const body = form ?? json;
  const properties = body?.$ref ? schemas[refName(body)].properties : body?.properties;
  if (op.requestBody && !properties) throw new Error("Unsupported request body for " + name);

  const paramType = upper(name) + "Params";
  const parts = [];
  if (params.length) parts.push(typeOf({
    type: "object",
    properties: Object.fromEntries(params.map(p => [p.name, p.schema])),
    required: params.filter(p => p.required).map(p => p.name),
  }));
  if (body) parts.push(typeOf(body));
  source.push(`export type ${paramType} = ${parts.join(" & ") || "Record<string, never>"};\n`);

  if (route.length) {
    const keys = route.map(p => quote(p.name)).join(" | ");
    const routeType = headers.length || body ? `Pick<${paramType}, ${keys}>` : paramType;
    const optional = route.some(p => p.required) ? "" : " = {}";
    source.push(`export function ${name}Url(params: ${routeType} | URLSearchParams${optional}): string {
  return url(${quote(path)}, params, ${quote(query)});
}
`);
  } else {
    source.push(`export function ${name}Url(): string {\n  return ${quote(path)};\n}\n`);
  }

  const argument = params.length || body ? "params" : "_params";
  const optional = params.some(p => p.required) || op.requestBody?.required ? "" : " = {}";
  const result = responseType(op);
  const lines = [
    `/** ${op.summary} */`,
    `export async function ${name}(${argument}: ${paramType}${optional}, options: RequestOptions = {}): Promise<${result}> {`,
  ];
  const init = [`method: "${verb.toUpperCase()}"`];
  if (form) {
    lines.push("  const body = new FormData();",
      `  for (const field of ${quote(Object.keys(properties))} as const) {`,
      "    if (params[field] != null) body.append(field, params[field]);", "  }");
    init.push("body");
  } else if (json) {
    init.push(`body: jsonBody(params, ${quote(Object.keys(properties))})`);
  }
  const initial = json ? '{"Content-Type": "application/json"}' : "{}";
  if (headers.length) {
    lines.push(`  const headers = new Headers(${initial});`);
    for (const header of headers) {
      const field = quote(header.name);
      lines.push(`  if (params[${field}] != null) headers.set(${field}, params[${field}]);`);
    }
    init.push("headers");
  } else if (json) init.push("headers: " + initial);
  const routeCall = `${name}Url(${route.length ? "params" : ""})`;
  const prefix = result === "void" ? "" : "const response = ";
  lines.push(`  ${prefix}await request(${routeCall}, { ${init.join(", ")} }, options);`);
  if (result !== "void") lines.push(`  return response.${result === "Blob" ? "blob" : "json"}();`);
  source.push([...lines, "}\n"].join("\n"));
}

for (const [path, methods] of Object.entries(spec.paths)) {
  for (const [verb, op] of Object.entries(methods)) operation(path, verb, op);
}

const out = new URL("./generated/core.ts", import.meta.url);
const code = source.join("\n");
if (process.argv.includes("--check")) {
  if (readFileSync(out, "utf8") !== code) throw new Error("Generated TypeScript client is stale. Run make api.");
} else {
  mkdirSync(new URL(".", out), { recursive: true });
  writeFileSync(out, code);
}
