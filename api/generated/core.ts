// Generated from api/core.json by client.mjs. Do not edit.
function url(path: string, params: Record<string, unknown> | URLSearchParams, query: string[]): string {
  const values = params instanceof URLSearchParams ? Object.fromEntries(params) : params;
  const suffix = new URLSearchParams();
  for (const name of query) {
    if (values[name] != null) suffix.set(name, String(values[name]));
  }
  const route = path.replace(/{(\w+)}/g, (_, key: string) => encodeURIComponent(String(values[key])));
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

export type Error = {
  detail: string;
};

export type MergeSource = {
  id: number;
  revision: string;
};

export type Document = {
  id: number;
  title: string;
  date: string;
  pages: number | null;
  mime: string;
  revision?: string;
  detail_revision?: string;
  reprocess_failed?: boolean;
  duplicate_count?: number;
  original: boolean;
  modified?: boolean;
  snippet: string;
  snippet_range?: SnippetRange;
  status: "processing" | "ready" | "failed";
  processing_stage?: "ocr" | "indexing" | "matching";
  collection_ids: Array<number>;
};

export type SnippetRange = {
  start: number;
  end: number;
};

export type OcrPageRange = {
  page: number;
  start: number;
  end: number;
};

export type DuplicateMatch = {
  id: number;
  title: string;
  date: string;
  kind: "file" | "text";
};

export type PageCorrection = {
  page: number;
  clockwise: 0 | 90 | 180 | 270;
  confidence: number;
  deskew: number;
};

export type DocumentDetail = Document & {
  upload_duplicate?: boolean;
  duplicate_matches?: Array<DuplicateMatch>;
  page_corrections?: Array<PageCorrection>;
  content: string;
  page_ranges?: Array<OcrPageRange>;
  images: Array<DocumentImage>;
};

export type DocumentSearch = {
  q: string;
  semantic?: boolean;
  collection?: number;
  ids?: string;
  sort?: "recent" | "oldest" | "title" | "relevance";
  offset?: number;
  limit?: number;
  duplicates?: boolean;
};

export type DocumentPage = {
  duplicate_total?: number;
  total: number;
  documents: Array<Document>;
  indexed: number;
  total_chunks: number;
  indexed_chunks: number;
};

export type ModelSettings = {
  effective: {
    ocr?: string;
    metadata?: string;
    embedding?: {
      model: string;
      dimensions: number;
      model_id: string;
      query_prefix: string;
      passage_prefix: string;
    };
    rerank?: {
      model: string;
      score: "logit" | "probability";
    };
  };
  overrides: ModelOverrides;
  legacy_roles: Array<"ocr" | "metadata" | "embedding" | "rerank">;
};

export type ModelOverrides = {
  ocr?: string;
  metadata?: string;
  embedding?: EmbeddingOverride;
  rerank?: RerankOverride;
};

export type EmbeddingOverride = {
  model: string;
  dimensions?: number;
  identity?: string;
  query_prefix?: string;
  passage_prefix?: string;
};

export type RerankOverride = {
  model: string;
  score?: "logit" | "probability";
};

export type WebhookAction = {
  type: "webhook";
  target: string;
};

export type WebhookCreateAction = {
  type: "webhook";
  url: string;
  secret?: string;
};

export type WorkflowCreateInput = {
  name: string;
  trigger: "document.uploaded";
  action: WebhookCreateAction;
  enabled: boolean;
};

export type WebhookActionInput = {
  type: "webhook";
  target: string;
  url?: never;
  secret?: string;
} | {
  type: "webhook";
  target?: never;
  url: string;
  secret?: string;
};

export type WorkflowInput = {
  name: string;
  trigger: "document.uploaded";
  action: WebhookActionInput;
  enabled: boolean;
};

export type Workflow = {
  id: number;
  name: string;
  trigger: "document.uploaded";
  action: WebhookAction;
  webhook?: {
    host: string;
    signed: boolean;
  };
  enabled: boolean;
  available: boolean;
  pending: number;
  failed: number;
  last_delivered_at: string | null;
};

export type WorkflowList = {
  webhook_targets: Array<string>;
  workflows: Array<Workflow>;
};

export type DocumentUploadedEvent = {
  id: string;
  type: "document.uploaded";
  occurred_at: string;
  workflow_id: number;
  document: {
    id: number;
    mime: string;
    pages: number;
  };
};

export type LatencyMetric = {
  name: "ocr" | "metadata" | "embedding" | "rerank" | "search";
  count: number;
  p25: number | null;
  p50: number | null;
  p75: number | null;
  p90: number | null;
  p99: number | null;
};

export type LatencySummary = {
  metrics: Array<LatencyMetric>;
  unit: "ms";
  pending_chunks: number;
  refresh: {
    total: number;
    staged: number;
    applied: number;
    failed: number;
  };
};

export type DocumentImage = {
  id: number;
  src: string;
  page?: number;
  width: number;
  height: number;
};

export type CollectionInput = {
  name: string;
  description?: string | null;
};

export type Collection = {
  id: number;
  name: string;
  description: string | null;
  count: number;
  pending: number;
};

export type ListDocumentsParams = {
  collection?: number;
  ids?: string;
  sort?: "recent" | "oldest" | "title" | "relevance";
  offset?: number;
  limit?: number;
  duplicates?: boolean;
};

export function listDocumentsUrl(params: ListDocumentsParams | URLSearchParams = {}): string {
  return url("/api/v1/documents", params, ["collection","ids","sort","offset","limit","duplicates"]);
}

/** Browse the library */
export async function listDocuments(params: ListDocumentsParams = {}, options: RequestOptions = {}): Promise<DocumentPage> {
  const response = await request(listDocumentsUrl(params), { method: "GET" }, options);
  return response.json();
}

export type AddDocumentParams = {
  "Idempotency-Key"?: string;
} & {
  file: Blob;
  title?: string;
};

export function addDocumentUrl(): string {
  return "/api/v1/documents";
}

/** Upload a PDF, PNG, or JPEG up to 32 MiB */
export async function addDocument(params: AddDocumentParams, options: RequestOptions = {}): Promise<DocumentDetail> {
  const body = new FormData();
  for (const field of ["file","title"] as const) {
    if (params[field] != null) body.append(field, params[field]);
  }
  const headers = new Headers({});
  if (params["Idempotency-Key"] != null) headers.set("Idempotency-Key", params["Idempotency-Key"]);
  const response = await request(addDocumentUrl(), { method: "POST", body, headers }, options);
  return response.json();
}

export type SearchDocumentsParams = DocumentSearch;

export function searchDocumentsUrl(): string {
  return "/api/v1/documents/search";
}

/** Search the library */
export async function searchDocuments(params: SearchDocumentsParams, options: RequestOptions = {}): Promise<DocumentPage> {
  const response = await request(searchDocumentsUrl(), { method: "POST", body: jsonBody(params, ["q","semantic","collection","ids","sort","offset","limit","duplicates"]), headers: {"Content-Type": "application/json"} }, options);
  return response.json();
}

export type ReprocessDocumentParams = {
  id: number;
  revision?: string;
};

export function reprocessDocumentUrl(params: ReprocessDocumentParams | URLSearchParams): string {
  return url("/api/v1/documents/{id}/reprocess", params, ["revision"]);
}

/** Reprocess one document */
export async function reprocessDocument(params: ReprocessDocumentParams, options: RequestOptions = {}): Promise<DocumentDetail> {
  const response = await request(reprocessDocumentUrl(params), { method: "POST" }, options);
  return response.json();
}

export type EditDocumentPagesParams = {
  id: number;
} & {
  revision: string;
  pages: Array<number>;
};

export function editDocumentPagesUrl(params: Pick<EditDocumentPagesParams, "id"> | URLSearchParams): string {
  return url("/api/v1/documents/{id}/pages", params, []);
}

/** Reorder or remove PDF pages */
export async function editDocumentPages(params: EditDocumentPagesParams, options: RequestOptions = {}): Promise<DocumentDetail> {
  const response = await request(editDocumentPagesUrl(params), { method: "PUT", body: jsonBody(params, ["revision","pages"]), headers: {"Content-Type": "application/json"} }, options);
  return response.json();
}

export type MergeDocumentsParams = {
  "Idempotency-Key": string;
} & {
  sources: Array<MergeSource>;
  delete_sources?: boolean;
};

export function mergeDocumentsUrl(): string {
  return "/api/v1/documents/merge";
}

/** Combine documents into a new PDF */
export async function mergeDocuments(params: MergeDocumentsParams, options: RequestOptions = {}): Promise<DocumentDetail> {
  const headers = new Headers({"Content-Type": "application/json"});
  if (params["Idempotency-Key"] != null) headers.set("Idempotency-Key", params["Idempotency-Key"]);
  const response = await request(mergeDocumentsUrl(), { method: "POST", body: jsonBody(params, ["sources","delete_sources"]), headers }, options);
  return response.json();
}

export type GetDocumentParams = {
  id: number;
};

export function getDocumentUrl(params: GetDocumentParams | URLSearchParams): string {
  return url("/api/v1/documents/{id}", params, []);
}

/** Read metadata and extracted content */
export async function getDocument(params: GetDocumentParams, options: RequestOptions = {}): Promise<DocumentDetail> {
  const response = await request(getDocumentUrl(params), { method: "GET" }, options);
  return response.json();
}

export type DeleteDocumentParams = {
  id: number;
};

export function deleteDocumentUrl(params: DeleteDocumentParams | URLSearchParams): string {
  return url("/api/v1/documents/{id}", params, []);
}

/** Remove a document from the library */
export async function deleteDocument(params: DeleteDocumentParams, options: RequestOptions = {}): Promise<void> {
  await request(deleteDocumentUrl(params), { method: "DELETE" }, options);
}

export type DownloadDocumentParams = {
  id: number;
  revision?: string;
  variant?: "source" | "original" | "modified";
  Range?: string;
};

export function downloadDocumentUrl(params: Pick<DownloadDocumentParams, "id" | "revision" | "variant"> | URLSearchParams): string {
  return url("/api/v1/documents/{id}/file", params, ["revision","variant"]);
}

/** Download the current document file */
export async function downloadDocument(params: DownloadDocumentParams, options: RequestOptions = {}): Promise<Blob> {
  const headers = new Headers({});
  if (params["Range"] != null) headers.set("Range", params["Range"]);
  const response = await request(downloadDocumentUrl(params), { method: "GET", headers }, options);
  return response.blob();
}

export type GetThumbnailParams = {
  id: number;
  page?: number;
  width?: number;
  revision?: string;
  original?: boolean;
};

export function getThumbnailUrl(params: GetThumbnailParams | URLSearchParams): string {
  return url("/api/v1/documents/{id}/thumbnail", params, ["page","width","revision","original"]);
}

/** Render a document page */
export async function getThumbnail(params: GetThumbnailParams, options: RequestOptions = {}): Promise<Blob> {
  const response = await request(getThumbnailUrl(params), { method: "GET" }, options);
  return response.blob();
}

export type GetDocumentImageParams = {
  id: number;
  imageId: number;
};

export function getDocumentImageUrl(params: GetDocumentImageParams | URLSearchParams): string {
  return url("/api/v1/documents/{id}/images/{imageId}", params, []);
}

/** Read an image in the document’s OCR text */
export async function getDocumentImage(params: GetDocumentImageParams, options: RequestOptions = {}): Promise<Blob> {
  const response = await request(getDocumentImageUrl(params), { method: "GET" }, options);
  return response.blob();
}

export type GetModelSettingsParams = Record<string, never>;

export function getModelSettingsUrl(): string {
  return "/api/v1/settings/models";
}

/** Read model settings for this library */
export async function getModelSettings(_params: GetModelSettingsParams = {}, options: RequestOptions = {}): Promise<ModelSettings> {
  const response = await request(getModelSettingsUrl(), { method: "GET" }, options);
  return response.json();
}

export type UpdateModelSettingsParams = ModelOverrides;

export function updateModelSettingsUrl(): string {
  return "/api/v1/settings/models";
}

/** Replace all saved model overrides */
export async function updateModelSettings(params: UpdateModelSettingsParams, options: RequestOptions = {}): Promise<ModelSettings> {
  const response = await request(updateModelSettingsUrl(), { method: "PUT", body: jsonBody(params, ["ocr","metadata","embedding","rerank"]), headers: {"Content-Type": "application/json"} }, options);
  return response.json();
}

export type ListWorkflowsParams = Record<string, never>;

export function listWorkflowsUrl(): string {
  return "/api/v1/workflows";
}

/** List workflows and delivery status */
export async function listWorkflows(_params: ListWorkflowsParams = {}, options: RequestOptions = {}): Promise<WorkflowList> {
  const response = await request(listWorkflowsUrl(), { method: "GET" }, options);
  return response.json();
}

export type CreateWorkflowParams = WorkflowCreateInput;

export function createWorkflowUrl(): string {
  return "/api/v1/workflows";
}

/** Create a workflow for future document uploads */
export async function createWorkflow(params: CreateWorkflowParams, options: RequestOptions = {}): Promise<Workflow> {
  const response = await request(createWorkflowUrl(), { method: "POST", body: jsonBody(params, ["name","trigger","action","enabled"]), headers: {"Content-Type": "application/json"} }, options);
  return response.json();
}

export type UpdateWorkflowParams = {
  id: number;
} & WorkflowInput;

export function updateWorkflowUrl(params: Pick<UpdateWorkflowParams, "id"> | URLSearchParams): string {
  return url("/api/v1/workflows/{id}", params, []);
}

/** Replace a workflow or pause delivery */
export async function updateWorkflow(params: UpdateWorkflowParams, options: RequestOptions = {}): Promise<Workflow> {
  const response = await request(updateWorkflowUrl(params), { method: "PUT", body: jsonBody(params, ["name","trigger","action","enabled"]), headers: {"Content-Type": "application/json"} }, options);
  return response.json();
}

export type DeleteWorkflowParams = {
  id: number;
};

export function deleteWorkflowUrl(params: DeleteWorkflowParams | URLSearchParams): string {
  return url("/api/v1/workflows/{id}", params, []);
}

/** Remove a workflow and discard its pending and failed deliveries */
export async function deleteWorkflow(params: DeleteWorkflowParams, options: RequestOptions = {}): Promise<void> {
  await request(deleteWorkflowUrl(params), { method: "DELETE" }, options);
}

export type RetryWorkflowParams = {
  id: number;
};

export function retryWorkflowUrl(params: RetryWorkflowParams | URLSearchParams): string {
  return url("/api/v1/workflows/{id}/retry", params, []);
}

/** Requeue failed deliveries for a workflow */
export async function retryWorkflow(params: RetryWorkflowParams, options: RequestOptions = {}): Promise<void> {
  await request(retryWorkflowUrl(params), { method: "POST" }, options);
}

export type GetMetricsParams = Record<string, never>;

export function getMetricsUrl(): string {
  return "/api/v1/metrics";
}

/** Read development latency percentiles */
export async function getMetrics(_params: GetMetricsParams = {}, options: RequestOptions = {}): Promise<LatencySummary> {
  const response = await request(getMetricsUrl(), { method: "GET" }, options);
  return response.json();
}

export type RecordSearchLatencyParams = {
  duration_ms: number;
};

export function recordSearchLatencyUrl(): string {
  return "/api/v1/metrics/search";
}

/** Record the time from submitting a search to displaying results */
export async function recordSearchLatency(params: RecordSearchLatencyParams, options: RequestOptions = {}): Promise<void> {
  await request(recordSearchLatencyUrl(), { method: "POST", body: jsonBody(params, ["duration_ms"]), headers: {"Content-Type": "application/json"} }, options);
}

export type ListCollectionsParams = Record<string, never>;

export function listCollectionsUrl(): string {
  return "/api/v1/collections";
}

/** List collections, member counts and pending matches */
export async function listCollections(_params: ListCollectionsParams = {}, options: RequestOptions = {}): Promise<{
  collections: Array<Collection>;
}> {
  const response = await request(listCollectionsUrl(), { method: "GET" }, options);
  return response.json();
}

export type CreateCollectionParams = CollectionInput;

export function createCollectionUrl(): string {
  return "/api/v1/collections";
}

/** Create a manual or smart collection */
export async function createCollection(params: CreateCollectionParams, options: RequestOptions = {}): Promise<Collection> {
  const response = await request(createCollectionUrl(), { method: "POST", body: jsonBody(params, ["name","description"]), headers: {"Content-Type": "application/json"} }, options);
  return response.json();
}

export type UpdateCollectionParams = {
  id: number;
} & CollectionInput;

export function updateCollectionUrl(params: Pick<UpdateCollectionParams, "id"> | URLSearchParams): string {
  return url("/api/v1/collections/{id}", params, []);
}

/** Replace a collection’s name and description */
export async function updateCollection(params: UpdateCollectionParams, options: RequestOptions = {}): Promise<Collection> {
  const response = await request(updateCollectionUrl(params), { method: "PUT", body: jsonBody(params, ["name","description"]), headers: {"Content-Type": "application/json"} }, options);
  return response.json();
}

export type DeleteCollectionParams = {
  id: number;
};

export function deleteCollectionUrl(params: DeleteCollectionParams | URLSearchParams): string {
  return url("/api/v1/collections/{id}", params, []);
}

/** Delete a collection and keep all documents */
export async function deleteCollection(params: DeleteCollectionParams, options: RequestOptions = {}): Promise<void> {
  await request(deleteCollectionUrl(params), { method: "DELETE" }, options);
}

export type AddCollectionDocumentParams = {
  id: number;
  documentId: number;
};

export function addCollectionDocumentUrl(params: AddCollectionDocumentParams | URLSearchParams): string {
  return url("/api/v1/collections/{id}/documents/{documentId}", params, []);
}

/** Add a document to a collection */
export async function addCollectionDocument(params: AddCollectionDocumentParams, options: RequestOptions = {}): Promise<void> {
  await request(addCollectionDocumentUrl(params), { method: "PUT" }, options);
}

export type RemoveCollectionDocumentParams = {
  id: number;
  documentId: number;
};

export function removeCollectionDocumentUrl(params: RemoveCollectionDocumentParams | URLSearchParams): string {
  return url("/api/v1/collections/{id}/documents/{documentId}", params, []);
}

/** Remove a document from a collection */
export async function removeCollectionDocument(params: RemoveCollectionDocumentParams, options: RequestOptions = {}): Promise<void> {
  await request(removeCollectionDocumentUrl(params), { method: "DELETE" }, options);
}
