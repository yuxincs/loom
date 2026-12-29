// Generated from api/core.json by client.mjs. Do not edit.
function url(path, params, query) {
    const values = params instanceof URLSearchParams ? Object.fromEntries(params) : params;
    const suffix = new URLSearchParams();
    for (const name of query) {
        if (values[name] != null)
            suffix.set(name, String(values[name]));
    }
    const route = path.replace(/{(\w+)}/g, (_, key) => encodeURIComponent(String(values[key])));
    return suffix.size ? route + "?" + suffix : route;
}
async function request(path, init, { baseUrl, signal, token }) {
    const headers = new Headers(init.headers);
    if (token != null)
        headers.set("Authorization", "Bearer " + token);
    const response = await fetch(baseUrl ? new URL(path, baseUrl) : path, { ...init, signal: signal ?? null, headers });
    if (!response.ok) {
        const problem = await response.json().catch(() => null);
        throw new Error(problem?.detail || "Request failed (" + response.status + ")");
    }
    return response;
}
// Keep path parameters, headers and unrelated object properties out of the JSON body.
function jsonBody(params, fields) {
    return JSON.stringify(Object.fromEntries(fields.map(field => [field, params[field]])));
}
export function listDocumentsUrl(params = {}) {
    return url("/api/v1/documents", params, ["collection", "ids", "sort", "offset", "limit", "duplicates"]);
}
/** Browse the library */
export async function listDocuments(params = {}, options = {}) {
    const response = await request(listDocumentsUrl(params), { method: "GET" }, options);
    return response.json();
}
export function addDocumentUrl() {
    return "/api/v1/documents";
}
/** Upload a PDF, PNG, or JPEG up to 32 MiB */
export async function addDocument(params, options = {}) {
    const body = new FormData();
    for (const field of ["file", "title"]) {
        if (params[field] != null)
            body.append(field, params[field]);
    }
    const headers = new Headers({});
    if (params["Idempotency-Key"] != null)
        headers.set("Idempotency-Key", params["Idempotency-Key"]);
    const response = await request(addDocumentUrl(), { method: "POST", body, headers }, options);
    return response.json();
}
export function searchDocumentsUrl() {
    return "/api/v1/documents/search";
}
/** Search the library */
export async function searchDocuments(params, options = {}) {
    const response = await request(searchDocumentsUrl(), { method: "POST", body: jsonBody(params, ["q", "semantic", "collection", "ids", "sort", "offset", "limit", "duplicates"]), headers: { "Content-Type": "application/json" } }, options);
    return response.json();
}
export function reprocessDocumentUrl(params) {
    return url("/api/v1/documents/{id}/reprocess", params, ["revision"]);
}
/** Reprocess one document */
export async function reprocessDocument(params, options = {}) {
    const response = await request(reprocessDocumentUrl(params), { method: "POST" }, options);
    return response.json();
}
export function editDocumentPagesUrl(params) {
    return url("/api/v1/documents/{id}/pages", params, []);
}
/** Reorder or remove PDF pages */
export async function editDocumentPages(params, options = {}) {
    const response = await request(editDocumentPagesUrl(params), { method: "PUT", body: jsonBody(params, ["revision", "pages"]), headers: { "Content-Type": "application/json" } }, options);
    return response.json();
}
export function mergeDocumentsUrl() {
    return "/api/v1/documents/merge";
}
/** Combine documents into a new PDF */
export async function mergeDocuments(params, options = {}) {
    const headers = new Headers({ "Content-Type": "application/json" });
    if (params["Idempotency-Key"] != null)
        headers.set("Idempotency-Key", params["Idempotency-Key"]);
    const response = await request(mergeDocumentsUrl(), { method: "POST", body: jsonBody(params, ["sources", "delete_sources"]), headers }, options);
    return response.json();
}
export function getDocumentUrl(params) {
    return url("/api/v1/documents/{id}", params, []);
}
/** Read metadata and extracted content */
export async function getDocument(params, options = {}) {
    const response = await request(getDocumentUrl(params), { method: "GET" }, options);
    return response.json();
}
export function deleteDocumentUrl(params) {
    return url("/api/v1/documents/{id}", params, []);
}
/** Remove a document from the library */
export async function deleteDocument(params, options = {}) {
    await request(deleteDocumentUrl(params), { method: "DELETE" }, options);
}
export function downloadDocumentUrl(params) {
    return url("/api/v1/documents/{id}/file", params, ["revision", "variant"]);
}
/** Download the current document file */
export async function downloadDocument(params, options = {}) {
    const headers = new Headers({});
    if (params["Range"] != null)
        headers.set("Range", params["Range"]);
    const response = await request(downloadDocumentUrl(params), { method: "GET", headers }, options);
    return response.blob();
}
export function getThumbnailUrl(params) {
    return url("/api/v1/documents/{id}/thumbnail", params, ["page", "width", "revision", "original"]);
}
/** Render a document page */
export async function getThumbnail(params, options = {}) {
    const response = await request(getThumbnailUrl(params), { method: "GET" }, options);
    return response.blob();
}
export function getDocumentImageUrl(params) {
    return url("/api/v1/documents/{id}/images/{imageId}", params, []);
}
/** Read an image in the document’s OCR text */
export async function getDocumentImage(params, options = {}) {
    const response = await request(getDocumentImageUrl(params), { method: "GET" }, options);
    return response.blob();
}
export function getModelSettingsUrl() {
    return "/api/v1/settings/models";
}
/** Read model settings for this library */
export async function getModelSettings(_params = {}, options = {}) {
    const response = await request(getModelSettingsUrl(), { method: "GET" }, options);
    return response.json();
}
export function updateModelSettingsUrl() {
    return "/api/v1/settings/models";
}
/** Replace all saved model overrides */
export async function updateModelSettings(params, options = {}) {
    const response = await request(updateModelSettingsUrl(), { method: "PUT", body: jsonBody(params, ["ocr", "metadata", "embedding", "rerank"]), headers: { "Content-Type": "application/json" } }, options);
    return response.json();
}
export function listWorkflowsUrl() {
    return "/api/v1/workflows";
}
/** List workflows and delivery status */
export async function listWorkflows(_params = {}, options = {}) {
    const response = await request(listWorkflowsUrl(), { method: "GET" }, options);
    return response.json();
}
export function createWorkflowUrl() {
    return "/api/v1/workflows";
}
/** Create a workflow for future document uploads */
export async function createWorkflow(params, options = {}) {
    const response = await request(createWorkflowUrl(), { method: "POST", body: jsonBody(params, ["name", "trigger", "action", "enabled"]), headers: { "Content-Type": "application/json" } }, options);
    return response.json();
}
export function updateWorkflowUrl(params) {
    return url("/api/v1/workflows/{id}", params, []);
}
/** Replace a workflow or pause delivery */
export async function updateWorkflow(params, options = {}) {
    const response = await request(updateWorkflowUrl(params), { method: "PUT", body: jsonBody(params, ["name", "trigger", "action", "enabled"]), headers: { "Content-Type": "application/json" } }, options);
    return response.json();
}
export function deleteWorkflowUrl(params) {
    return url("/api/v1/workflows/{id}", params, []);
}
/** Remove a workflow and discard its pending and failed deliveries */
export async function deleteWorkflow(params, options = {}) {
    await request(deleteWorkflowUrl(params), { method: "DELETE" }, options);
}
export function retryWorkflowUrl(params) {
    return url("/api/v1/workflows/{id}/retry", params, []);
}
/** Requeue failed deliveries for a workflow */
export async function retryWorkflow(params, options = {}) {
    await request(retryWorkflowUrl(params), { method: "POST" }, options);
}
export function getMetricsUrl() {
    return "/api/v1/metrics";
}
/** Read development latency percentiles */
export async function getMetrics(_params = {}, options = {}) {
    const response = await request(getMetricsUrl(), { method: "GET" }, options);
    return response.json();
}
export function recordSearchLatencyUrl() {
    return "/api/v1/metrics/search";
}
/** Record the time from submitting a search to displaying results */
export async function recordSearchLatency(params, options = {}) {
    await request(recordSearchLatencyUrl(), { method: "POST", body: jsonBody(params, ["duration_ms"]), headers: { "Content-Type": "application/json" } }, options);
}
export function listCollectionsUrl() {
    return "/api/v1/collections";
}
/** List collections, member counts and pending matches */
export async function listCollections(_params = {}, options = {}) {
    const response = await request(listCollectionsUrl(), { method: "GET" }, options);
    return response.json();
}
export function createCollectionUrl() {
    return "/api/v1/collections";
}
/** Create a manual or smart collection */
export async function createCollection(params, options = {}) {
    const response = await request(createCollectionUrl(), { method: "POST", body: jsonBody(params, ["name", "description"]), headers: { "Content-Type": "application/json" } }, options);
    return response.json();
}
export function updateCollectionUrl(params) {
    return url("/api/v1/collections/{id}", params, []);
}
/** Replace a collection’s name and description */
export async function updateCollection(params, options = {}) {
    const response = await request(updateCollectionUrl(params), { method: "PUT", body: jsonBody(params, ["name", "description"]), headers: { "Content-Type": "application/json" } }, options);
    return response.json();
}
export function deleteCollectionUrl(params) {
    return url("/api/v1/collections/{id}", params, []);
}
/** Delete a collection and keep all documents */
export async function deleteCollection(params, options = {}) {
    await request(deleteCollectionUrl(params), { method: "DELETE" }, options);
}
export function addCollectionDocumentUrl(params) {
    return url("/api/v1/collections/{id}/documents/{documentId}", params, []);
}
/** Add a document to a collection */
export async function addCollectionDocument(params, options = {}) {
    await request(addCollectionDocumentUrl(params), { method: "PUT" }, options);
}
export function removeCollectionDocumentUrl(params) {
    return url("/api/v1/collections/{id}/documents/{documentId}", params, []);
}
/** Remove a document from a collection */
export async function removeCollectionDocument(params, options = {}) {
    await request(removeCollectionDocumentUrl(params), { method: "DELETE" }, options);
}
