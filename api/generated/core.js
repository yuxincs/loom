// Generated from api/core.json by client.mjs. Do not edit.
function url(path, params, query) {
  const values = params instanceof URLSearchParams ? Object.fromEntries(params) : params;
  const suffix = new URLSearchParams();
  for (const name of query) {
    if (values[name] != null) suffix.set(name, values[name]);
  }
  const route = path.replace(/{(\w+)}/g, (_, key) => encodeURIComponent(values[key]));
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

export function listDocumentsUrl(params = {}) {
  return url("/api/v1/documents", params, ["collection","ids","sort","offset","limit","duplicates"]);
}

export function listDocuments(params = {}, options = {}) {
  return request(listDocumentsUrl(params), {method: "GET"}, options);
}

export function addDocumentUrl(params = {}) {
  return url("/api/v1/documents", params, []);
}

export function addDocument(params = {}, options = {}) {
  const body = new FormData();
  for (const field of ["file","title"]) {
    if (params[field] != null) body.append(field, params[field]);
  }
  const headers = {};
  for (const field of ["Idempotency-Key"]) {
    if (params[field] != null) headers[field] = params[field];
  }
  return request(addDocumentUrl(params), {method: "POST", headers, body}, options);
}

export function searchDocumentsUrl(params = {}) {
  return url("/api/v1/documents/search", params, []);
}

export function searchDocuments(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["q","semantic","collection","ids","sort","offset","limit","duplicates"].map(field => [field, params[field]])));
  return request(searchDocumentsUrl(params), {method: "POST", headers: {"Content-Type": "application/json"}, body}, options);
}

export function reprocessDocumentUrl(params = {}) {
  return url("/api/v1/documents/{id}/reprocess", params, ["revision"]);
}

export function reprocessDocument(params = {}, options = {}) {
  return request(reprocessDocumentUrl(params), {method: "POST"}, options);
}

export function editDocumentPagesUrl(params = {}) {
  return url("/api/v1/documents/{id}/pages", params, []);
}

export function editDocumentPages(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["revision","pages"].map(field => [field, params[field]])));
  return request(editDocumentPagesUrl(params), {method: "PUT", headers: {"Content-Type": "application/json"}, body}, options);
}

export function mergeDocumentsUrl(params = {}) {
  return url("/api/v1/documents/merge", params, []);
}

export function mergeDocuments(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["sources","delete_sources"].map(field => [field, params[field]])));
  const headers = {"Content-Type": "application/json"};
  for (const field of ["Idempotency-Key"]) {
    if (params[field] != null) headers[field] = params[field];
  }
  return request(mergeDocumentsUrl(params), {method: "POST", headers, body}, options);
}

export function getDocumentUrl(params = {}) {
  return url("/api/v1/documents/{id}", params, []);
}

export function getDocument(params = {}, options = {}) {
  return request(getDocumentUrl(params), {method: "GET"}, options);
}

export function deleteDocumentUrl(params = {}) {
  return url("/api/v1/documents/{id}", params, []);
}

export function deleteDocument(params = {}, options = {}) {
  return request(deleteDocumentUrl(params), {method: "DELETE"}, options);
}

export function downloadDocumentUrl(params = {}) {
  return url("/api/v1/documents/{id}/file", params, ["revision","variant"]);
}

export function getThumbnailUrl(params = {}) {
  return url("/api/v1/documents/{id}/thumbnail", params, ["page","width","revision","original"]);
}

export function getDocumentImageUrl(params = {}) {
  return url("/api/v1/documents/{id}/images/{imageId}", params, []);
}

export function getModelSettingsUrl(params = {}) {
  return url("/api/v1/settings/models", params, []);
}

export function getModelSettings(params = {}, options = {}) {
  return request(getModelSettingsUrl(params), {method: "GET"}, options);
}

export function updateModelSettingsUrl(params = {}) {
  return url("/api/v1/settings/models", params, []);
}

export function updateModelSettings(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["ocr","metadata","embedding","rerank"].map(field => [field, params[field]])));
  return request(updateModelSettingsUrl(params), {method: "PUT", headers: {"Content-Type": "application/json"}, body}, options);
}

export function listWorkflowsUrl(params = {}) {
  return url("/api/v1/workflows", params, []);
}

export function listWorkflows(params = {}, options = {}) {
  return request(listWorkflowsUrl(params), {method: "GET"}, options);
}

export function createWorkflowUrl(params = {}) {
  return url("/api/v1/workflows", params, []);
}

export function createWorkflow(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["name","trigger","action","enabled"].map(field => [field, params[field]])));
  return request(createWorkflowUrl(params), {method: "POST", headers: {"Content-Type": "application/json"}, body}, options);
}

export function updateWorkflowUrl(params = {}) {
  return url("/api/v1/workflows/{id}", params, []);
}

export function updateWorkflow(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["name","trigger","action","enabled"].map(field => [field, params[field]])));
  return request(updateWorkflowUrl(params), {method: "PUT", headers: {"Content-Type": "application/json"}, body}, options);
}

export function deleteWorkflowUrl(params = {}) {
  return url("/api/v1/workflows/{id}", params, []);
}

export function deleteWorkflow(params = {}, options = {}) {
  return request(deleteWorkflowUrl(params), {method: "DELETE"}, options);
}

export function retryWorkflowUrl(params = {}) {
  return url("/api/v1/workflows/{id}/retry", params, []);
}

export function retryWorkflow(params = {}, options = {}) {
  return request(retryWorkflowUrl(params), {method: "POST"}, options);
}

export function getMetricsUrl(params = {}) {
  return url("/api/v1/metrics", params, []);
}

export function getMetrics(params = {}, options = {}) {
  return request(getMetricsUrl(params), {method: "GET"}, options);
}

export function recordSearchLatencyUrl(params = {}) {
  return url("/api/v1/metrics/search", params, []);
}

export function recordSearchLatency(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["duration_ms"].map(field => [field, params[field]])));
  return request(recordSearchLatencyUrl(params), {method: "POST", headers: {"Content-Type": "application/json"}, body}, options);
}

export function listCollectionsUrl(params = {}) {
  return url("/api/v1/collections", params, []);
}

export function listCollections(params = {}, options = {}) {
  return request(listCollectionsUrl(params), {method: "GET"}, options);
}

export function createCollectionUrl(params = {}) {
  return url("/api/v1/collections", params, []);
}

export function createCollection(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["name","description"].map(field => [field, params[field]])));
  return request(createCollectionUrl(params), {method: "POST", headers: {"Content-Type": "application/json"}, body}, options);
}

export function updateCollectionUrl(params = {}) {
  return url("/api/v1/collections/{id}", params, []);
}

export function updateCollection(params = {}, options = {}) {
  const body = JSON.stringify(Object.fromEntries(["name","description"].map(field => [field, params[field]])));
  return request(updateCollectionUrl(params), {method: "PUT", headers: {"Content-Type": "application/json"}, body}, options);
}

export function deleteCollectionUrl(params = {}) {
  return url("/api/v1/collections/{id}", params, []);
}

export function deleteCollection(params = {}, options = {}) {
  return request(deleteCollectionUrl(params), {method: "DELETE"}, options);
}

export function addCollectionDocumentUrl(params = {}) {
  return url("/api/v1/collections/{id}/documents/{documentId}", params, []);
}

export function addCollectionDocument(params = {}, options = {}) {
  return request(addCollectionDocumentUrl(params), {method: "PUT"}, options);
}

export function removeCollectionDocumentUrl(params = {}) {
  return url("/api/v1/collections/{id}/documents/{documentId}", params, []);
}

export function removeCollectionDocument(params = {}, options = {}) {
  return request(removeCollectionDocumentUrl(params), {method: "DELETE"}, options);
}
