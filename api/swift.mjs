import { mkdirSync, writeFileSync } from "node:fs";

import { spec } from "./public.mjs";
const schemas = spec.components.schemas;
const names = { Document: "LoomDocument", DocumentDetail: "LoomDocumentDetail", Collection: "LoomCollection", Error: "CoreProblem" };
const typeName = name => names[name] ?? name;
const refName = schema => schema.$ref.split("/").at(-1);
const upper = name => name[0].toUpperCase() + name.slice(1);
const camel = name => name[0].toLowerCase() + name.slice(1).replace(/[_-](\w)/g, (_, c) => c.toUpperCase());
const models = [];
const methods = [];

function swiftType(schema, inlineName) {
  if (schema.$ref) return typeName(refName(schema));
  switch (schema.type) {
    case "array": return `[${swiftType(schema.items, inlineName)}]`;
    case "integer": return schema.format === "int64" ? "Int64" : "Int";
    case "string": return schema.format === "binary" ? "URL" : "String";
    case "number": return "Double";
    case "boolean": return "Bool";
    case "object": return model(inlineName, schema);
    default: throw new Error("Unsupported schema: " + JSON.stringify(schema));
  }
}

function fields(schema) {
  if (schema.$ref) return fields(schemas[refName(schema)]);
  if (schema.allOf) return schema.allOf.flatMap(fields);
  return Object.entries(schema.properties).map(([key, value]) => ({
    key, name: camel(key), schema: value, optional: value.nullable || !schema.required?.includes(key),
  }));
}

function model(name, schema) {
  const properties = fields(schema);
  const traits = properties.some(p => p.name === "id") ? ", Identifiable" : "";
  const lines = [`struct ${name}: Codable, Equatable, Sendable${traits} {`];
  for (const p of properties) {
    const type = swiftType(p.schema, name + upper(p.name));
    lines.push(`    var ${p.name}: ${type}${p.optional ? "?" : ""}`);
  }
  if (properties.some(p => p.key !== p.name)) {
    lines.push("", "    enum CodingKeys: String, CodingKey {");
    for (const { key, name } of properties) {
      lines.push(`        case ${name}` + (key === name ? "" : ` = "${key}"`));
    }
    lines.push("    }");
  }
  for (const base of schema.allOf?.filter(s => s.$ref) ?? []) {
    const baseType = swiftType(base);
    const args = fields(base).map(p => `            ${p.name}: ${p.name}`);
    lines.push("", `    var ${camel(refName(base))}: ${baseType} {`,
      `        ${baseType}(`, args.join(",\n"), "        )", "    }");
  }
  models.push([...lines, "}"].join("\n"));
  return name;
}

for (const [name, schema] of Object.entries(schemas)) model(typeName(name), schema);

function operation(path, verb, op) {
  const name = op.operationId;
  const params = op.parameters ?? [];
  const form = op.requestBody?.content["multipart/form-data"]?.schema;
  const json = op.requestBody?.content["application/json"]?.schema;
  if (op.requestBody && !form && !json) throw new Error("Unsupported body for " + name);
  const bodyFields = op.requestBody ? fields(form ?? json) : [];
  const signature = [];
  const argumentsList = [`"${verb.toUpperCase()}"`];
  const route = path.replace(/{(\w+)}/g, (_, key) => {
    if (!params.some(p => p.in === "path" && p.name === key && p.schema.type === "integer")) {
      throw new Error("Expected numeric path parameter in " + name);
    }
    return `\\(${camel(key)})`;
  });
  argumentsList.push(`path: "${route}"`);
  for (const location of ["path", "query", "body", "header"]) {
    if (location === "body") {
      for (const p of bodyFields) signature.push(`${p.name}: ${swiftType(p.schema)}${p.optional ? "?" : ""}`);
      const values = bodyFields.map(p => `${p.name}: ${p.name}`).join(", ");
      if (form) argumentsList.push(`body: .multipart(${values})`);
      if (json) argumentsList.push(`body: .json(${swiftType(json, upper(name) + "Body")}(${values}))`);
      continue;
    }
    const pairs = [];
    let optionalHeaders = false;
    for (const p of params.filter(p => p.in === location)) {
      const key = camel(p.name);
      const type = swiftType(p.schema);
      const fallback = p.schema.default;
      // Always require a retry key on mobile, even though Core also supports unkeyed uploads.
      const optional = !p.required && fallback === undefined && p.name !== "Idempotency-Key";
      const optionalHeader = optional && location === "header";
      optionalHeaders ||= optionalHeader;
      const suffix = optionalHeader || (optional && key === "variant") ? "? = nil" : optional ? "?" : fallback === undefined ? "" : " = " + JSON.stringify(fallback);
      signature.push(`${key}: ${type}${suffix}`);
      const value = type === "String" ? key : optional ? `${key}.map(String.init)` : `String(${key})`;
      if (location !== "path") pairs.push(`"${p.name}": ${value}`);
    }
    if (pairs.length) {
      const label = location === "header" ? "headers" : "query";
      const omitAbsent = optionalHeaders ? ".compactMapValues { $0 }" : "";
      argumentsList.push(`${label}: [${pairs.join(", ")}]${omitAbsent}`);
    }
  }

  const success = Object.entries(op.responses).find(([code]) => code.startsWith("2"))[1];
  const result = success.content?.["application/json"]?.schema;
  const type = result ? swiftType(result, upper(name) + "Response") : success.content ? "Data" : null;
  const unwrap = name === "listCollections";
  const returns = unwrap ? swiftType(result.properties.collections) : type;
  const method = name === "listDocuments" ? "fetchDocumentPage" : name;
  const args = signature.length > 4 ? "\n        " + signature.join(",\n        ") + "\n    " : signature.join(", ");
  const request = argumentsList.length > 2 ? "\n            " + argumentsList.join(",\n            ") + "\n        " : argumentsList.join(", ");
  const assignment = result ? "let data = " : type ? "return " : "_ = ";
  const lines = [
    `    func ${method}(${args}) async throws${returns ? " -> " + returns : ""} {`,
    `        ${assignment}try await request(${request})`,
  ];
  if (result) lines.push(`        return try decode(${type}.self, from: data)${unwrap ? ".collections" : ""}`);
  methods.push([...lines, "    }"].join("\n"));
}

for (const [path, methods] of Object.entries(spec.paths)) {
  for (const [verb, op] of Object.entries(methods)) operation(path, verb, op);
}
const output = new URL("../ios/Loom/Networking/", import.meta.url);
mkdirSync(output, { recursive: true });
writeFileSync(new URL("Core.generated.swift", output), `// Generated from api/core.json by api/swift.mjs. Do not edit.
import Foundation

${models.join("\n\n")}

extension LoomAPI {
${methods.join("\n\n")}
}
`);
