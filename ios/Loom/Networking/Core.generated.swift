// Generated from api/core.json by api/swift.mjs. Do not edit.
import Foundation

struct CoreProblem: Codable, Equatable, Sendable {
    var detail: String
}

struct MergeSource: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var revision: String
}

struct LoomDocument: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var title: String
    var date: String
    var pages: Int?
    var mime: String
    var revision: String?
    var detailRevision: String?
    var reprocessFailed: Bool?
    var duplicateCount: Int?
    var original: Bool
    var modified: Bool?
    var snippet: String
    var snippetRange: SnippetRange?
    var status: String
    var processingStage: String?
    var collectionIds: [Int64]

    enum CodingKeys: String, CodingKey {
        case id
        case title
        case date
        case pages
        case mime
        case revision
        case detailRevision = "detail_revision"
        case reprocessFailed = "reprocess_failed"
        case duplicateCount = "duplicate_count"
        case original
        case modified
        case snippet
        case snippetRange = "snippet_range"
        case status
        case processingStage = "processing_stage"
        case collectionIds = "collection_ids"
    }
}

struct SnippetRange: Codable, Equatable, Sendable {
    var start: Int
    var end: Int
}

struct OcrPageRange: Codable, Equatable, Sendable {
    var page: Int
    var start: Int
    var end: Int
}

struct DuplicateMatch: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var title: String
    var date: String
    var kind: String
}

struct PageCorrection: Codable, Equatable, Sendable {
    var page: Int
    var clockwise: Int
    var confidence: Double
    var deskew: Double
}

struct LoomDocumentDetail: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var title: String
    var date: String
    var pages: Int?
    var mime: String
    var revision: String?
    var detailRevision: String?
    var reprocessFailed: Bool?
    var duplicateCount: Int?
    var original: Bool
    var modified: Bool?
    var snippet: String
    var snippetRange: SnippetRange?
    var status: String
    var processingStage: String?
    var collectionIds: [Int64]
    var uploadDuplicate: Bool?
    var duplicateMatches: [DuplicateMatch]?
    var pageCorrections: [PageCorrection]?
    var content: String
    var pageRanges: [OcrPageRange]?
    var images: [DocumentImage]

    enum CodingKeys: String, CodingKey {
        case id
        case title
        case date
        case pages
        case mime
        case revision
        case detailRevision = "detail_revision"
        case reprocessFailed = "reprocess_failed"
        case duplicateCount = "duplicate_count"
        case original
        case modified
        case snippet
        case snippetRange = "snippet_range"
        case status
        case processingStage = "processing_stage"
        case collectionIds = "collection_ids"
        case uploadDuplicate = "upload_duplicate"
        case duplicateMatches = "duplicate_matches"
        case pageCorrections = "page_corrections"
        case content
        case pageRanges = "page_ranges"
        case images
    }

    var document: LoomDocument {
        LoomDocument(
            id: id,
            title: title,
            date: date,
            pages: pages,
            mime: mime,
            revision: revision,
            detailRevision: detailRevision,
            reprocessFailed: reprocessFailed,
            duplicateCount: duplicateCount,
            original: original,
            modified: modified,
            snippet: snippet,
            snippetRange: snippetRange,
            status: status,
            processingStage: processingStage,
            collectionIds: collectionIds
        )
    }
}

struct DocumentSearch: Codable, Equatable, Sendable {
    var q: String
    var semantic: Bool?
    var collection: Int64?
    var ids: String?
    var sort: String?
    var offset: Int?
    var limit: Int?
    var duplicates: Bool?
}

struct DocumentPage: Codable, Equatable, Sendable {
    var duplicateTotal: Int?
    var total: Int
    var documents: [LoomDocument]
    var indexed: Int
    var totalChunks: Int
    var indexedChunks: Int

    enum CodingKeys: String, CodingKey {
        case duplicateTotal = "duplicate_total"
        case total
        case documents
        case indexed
        case totalChunks = "total_chunks"
        case indexedChunks = "indexed_chunks"
    }
}

struct ModelSettingsEffectiveEmbedding: Codable, Equatable, Sendable {
    var model: String
    var dimensions: Int
    var modelId: String
    var queryPrefix: String
    var passagePrefix: String

    enum CodingKeys: String, CodingKey {
        case model
        case dimensions
        case modelId = "model_id"
        case queryPrefix = "query_prefix"
        case passagePrefix = "passage_prefix"
    }
}

struct ModelSettingsEffectiveRerank: Codable, Equatable, Sendable {
    var model: String
    var score: String
}

struct ModelSettingsEffective: Codable, Equatable, Sendable {
    var ocr: String?
    var metadata: String?
    var embedding: ModelSettingsEffectiveEmbedding?
    var rerank: ModelSettingsEffectiveRerank?
}

struct ModelSettings: Codable, Equatable, Sendable {
    var effective: ModelSettingsEffective
    var overrides: ModelOverrides
    var legacyRoles: [String]

    enum CodingKeys: String, CodingKey {
        case effective
        case overrides
        case legacyRoles = "legacy_roles"
    }
}

struct ModelOverrides: Codable, Equatable, Sendable {
    var ocr: String?
    var metadata: String?
    var embedding: EmbeddingOverride?
    var rerank: RerankOverride?
}

struct EmbeddingOverride: Codable, Equatable, Sendable {
    var model: String
    var dimensions: Int?
    var identity: String?
    var queryPrefix: String?
    var passagePrefix: String?

    enum CodingKeys: String, CodingKey {
        case model
        case dimensions
        case identity
        case queryPrefix = "query_prefix"
        case passagePrefix = "passage_prefix"
    }
}

struct RerankOverride: Codable, Equatable, Sendable {
    var model: String
    var score: String?
}

struct WebhookAction: Codable, Equatable, Sendable {
    var type: String
    var target: String
}

struct WebhookCreateAction: Codable, Equatable, Sendable {
    var type: String
    var url: String
    var secret: String?
}

struct WorkflowCreateInput: Codable, Equatable, Sendable {
    var name: String
    var trigger: String
    var action: WebhookCreateAction
    var enabled: Bool
}

struct WebhookActionInput: Codable, Equatable, Sendable {
    var type: String
    var target: String?
    var url: String?
    var secret: String?
}

struct WorkflowInput: Codable, Equatable, Sendable {
    var name: String
    var trigger: String
    var action: WebhookActionInput
    var enabled: Bool
}

struct WorkflowWebhook: Codable, Equatable, Sendable {
    var host: String
    var signed: Bool
}

struct Workflow: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var name: String
    var trigger: String
    var action: WebhookAction
    var webhook: WorkflowWebhook?
    var enabled: Bool
    var available: Bool
    var pending: Int
    var failed: Int
    var lastDeliveredAt: String?

    enum CodingKeys: String, CodingKey {
        case id
        case name
        case trigger
        case action
        case webhook
        case enabled
        case available
        case pending
        case failed
        case lastDeliveredAt = "last_delivered_at"
    }
}

struct WorkflowList: Codable, Equatable, Sendable {
    var webhookTargets: [String]
    var workflows: [Workflow]

    enum CodingKeys: String, CodingKey {
        case webhookTargets = "webhook_targets"
        case workflows
    }
}

struct DocumentUploadedEventDocument: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var mime: String
    var pages: Int
}

struct DocumentUploadedEvent: Codable, Equatable, Sendable, Identifiable {
    var id: String
    var type: String
    var occurredAt: String
    var workflowId: Int64
    var document: DocumentUploadedEventDocument

    enum CodingKeys: String, CodingKey {
        case id
        case type
        case occurredAt = "occurred_at"
        case workflowId = "workflow_id"
        case document
    }
}

struct LatencyMetric: Codable, Equatable, Sendable {
    var name: String
    var count: Int
    var p25: Double?
    var p50: Double?
    var p75: Double?
    var p90: Double?
    var p99: Double?
}

struct LatencySummaryRefresh: Codable, Equatable, Sendable {
    var total: Int
    var staged: Int
    var applied: Int
    var failed: Int
}

struct LatencySummary: Codable, Equatable, Sendable {
    var metrics: [LatencyMetric]
    var unit: String
    var pendingChunks: Int
    var refresh: LatencySummaryRefresh

    enum CodingKeys: String, CodingKey {
        case metrics
        case unit
        case pendingChunks = "pending_chunks"
        case refresh
    }
}

struct DocumentImage: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var src: String
    var page: Int?
    var width: Int
    var height: Int
}

struct CollectionInput: Codable, Equatable, Sendable {
    var name: String
    var description: String?
}

struct LoomCollection: Codable, Equatable, Sendable, Identifiable {
    var id: Int64
    var name: String
    var description: String?
    var count: Int
    var pending: Int
}

struct EditDocumentPagesBody: Codable, Equatable, Sendable {
    var revision: String
    var pages: [Int]
}

struct MergeDocumentsBody: Codable, Equatable, Sendable {
    var sources: [MergeSource]
    var deleteSources: Bool?

    enum CodingKeys: String, CodingKey {
        case sources
        case deleteSources = "delete_sources"
    }
}

struct RecordSearchLatencyBody: Codable, Equatable, Sendable {
    var durationMs: Double

    enum CodingKeys: String, CodingKey {
        case durationMs = "duration_ms"
    }
}

struct ListCollectionsResponse: Codable, Equatable, Sendable {
    var collections: [LoomCollection]
}

extension LoomAPI {
    func fetchDocumentPage(
        collection: Int64?,
        ids: String?,
        sort: String = "relevance",
        offset: Int = 0,
        limit: Int = 30,
        duplicates: Bool = false
    ) async throws -> DocumentPage {
        let data = try await request(
            "GET",
            path: "/api/v1/documents",
            query: ["collection": collection.map(String.init), "ids": ids, "sort": sort, "offset": String(offset), "limit": String(limit), "duplicates": String(duplicates)]
        )
        return try decode(DocumentPage.self, from: data)
    }

    func addDocument(file: URL, title: String?, idempotencyKey: String) async throws -> LoomDocumentDetail {
        let data = try await request(
            "POST",
            path: "/api/v1/documents",
            body: .multipart(file: file, title: title),
            headers: ["Idempotency-Key": idempotencyKey]
        )
        return try decode(LoomDocumentDetail.self, from: data)
    }

    func searchDocuments(
        q: String,
        semantic: Bool?,
        collection: Int64?,
        ids: String?,
        sort: String?,
        offset: Int?,
        limit: Int?,
        duplicates: Bool?
    ) async throws -> DocumentPage {
        let data = try await request(
            "POST",
            path: "/api/v1/documents/search",
            body: .json(DocumentSearch(q: q, semantic: semantic, collection: collection, ids: ids, sort: sort, offset: offset, limit: limit, duplicates: duplicates))
        )
        return try decode(DocumentPage.self, from: data)
    }

    func reprocessDocument(id: Int64, revision: String?) async throws -> LoomDocumentDetail {
        let data = try await request(
            "POST",
            path: "/api/v1/documents/\(id)/reprocess",
            query: ["revision": revision]
        )
        return try decode(LoomDocumentDetail.self, from: data)
    }

    func editDocumentPages(id: Int64, revision: String, pages: [Int]) async throws -> LoomDocumentDetail {
        let data = try await request(
            "PUT",
            path: "/api/v1/documents/\(id)/pages",
            body: .json(EditDocumentPagesBody(revision: revision, pages: pages))
        )
        return try decode(LoomDocumentDetail.self, from: data)
    }

    func mergeDocuments(sources: [MergeSource], deleteSources: Bool?, idempotencyKey: String) async throws -> LoomDocumentDetail {
        let data = try await request(
            "POST",
            path: "/api/v1/documents/merge",
            body: .json(MergeDocumentsBody(sources: sources, deleteSources: deleteSources)),
            headers: ["Idempotency-Key": idempotencyKey]
        )
        return try decode(LoomDocumentDetail.self, from: data)
    }

    func getDocument(id: Int64) async throws -> LoomDocumentDetail {
        let data = try await request("GET", path: "/api/v1/documents/\(id)")
        return try decode(LoomDocumentDetail.self, from: data)
    }

    func deleteDocument(id: Int64) async throws {
        _ = try await request("DELETE", path: "/api/v1/documents/\(id)")
    }

    func downloadDocument(id: Int64, revision: String?, variant: String? = nil, range: String? = nil) async throws -> Data {
        return try await request(
            "GET",
            path: "/api/v1/documents/\(id)/file",
            query: ["revision": revision, "variant": variant],
            headers: ["Range": range].compactMapValues { $0 }
        )
    }

    func getThumbnail(
        id: Int64,
        page: Int = 1,
        width: Int = 320,
        revision: String?,
        original: Bool = false
    ) async throws -> Data {
        return try await request(
            "GET",
            path: "/api/v1/documents/\(id)/thumbnail",
            query: ["page": String(page), "width": String(width), "revision": revision, "original": String(original)]
        )
    }

    func getDocumentImage(id: Int64, imageId: Int64) async throws -> Data {
        return try await request("GET", path: "/api/v1/documents/\(id)/images/\(imageId)")
    }

    func getModelSettings() async throws -> ModelSettings {
        let data = try await request("GET", path: "/api/v1/settings/models")
        return try decode(ModelSettings.self, from: data)
    }

    func updateModelSettings(ocr: String?, metadata: String?, embedding: EmbeddingOverride?, rerank: RerankOverride?) async throws -> ModelSettings {
        let data = try await request(
            "PUT",
            path: "/api/v1/settings/models",
            body: .json(ModelOverrides(ocr: ocr, metadata: metadata, embedding: embedding, rerank: rerank))
        )
        return try decode(ModelSettings.self, from: data)
    }

    func listWorkflows() async throws -> WorkflowList {
        let data = try await request("GET", path: "/api/v1/workflows")
        return try decode(WorkflowList.self, from: data)
    }

    func createWorkflow(name: String, trigger: String, action: WebhookCreateAction, enabled: Bool) async throws -> Workflow {
        let data = try await request(
            "POST",
            path: "/api/v1/workflows",
            body: .json(WorkflowCreateInput(name: name, trigger: trigger, action: action, enabled: enabled))
        )
        return try decode(Workflow.self, from: data)
    }

    func updateWorkflow(
        id: Int64,
        name: String,
        trigger: String,
        action: WebhookActionInput,
        enabled: Bool
    ) async throws -> Workflow {
        let data = try await request(
            "PUT",
            path: "/api/v1/workflows/\(id)",
            body: .json(WorkflowInput(name: name, trigger: trigger, action: action, enabled: enabled))
        )
        return try decode(Workflow.self, from: data)
    }

    func deleteWorkflow(id: Int64) async throws {
        _ = try await request("DELETE", path: "/api/v1/workflows/\(id)")
    }

    func retryWorkflow(id: Int64) async throws {
        _ = try await request("POST", path: "/api/v1/workflows/\(id)/retry")
    }

    func getMetrics() async throws -> LatencySummary {
        let data = try await request("GET", path: "/api/v1/metrics")
        return try decode(LatencySummary.self, from: data)
    }

    func recordSearchLatency(durationMs: Double) async throws {
        _ = try await request(
            "POST",
            path: "/api/v1/metrics/search",
            body: .json(RecordSearchLatencyBody(durationMs: durationMs))
        )
    }

    func listCollections() async throws -> [LoomCollection] {
        let data = try await request("GET", path: "/api/v1/collections")
        return try decode(ListCollectionsResponse.self, from: data).collections
    }

    func createCollection(name: String, description: String?) async throws -> LoomCollection {
        let data = try await request(
            "POST",
            path: "/api/v1/collections",
            body: .json(CollectionInput(name: name, description: description))
        )
        return try decode(LoomCollection.self, from: data)
    }

    func updateCollection(id: Int64, name: String, description: String?) async throws -> LoomCollection {
        let data = try await request(
            "PUT",
            path: "/api/v1/collections/\(id)",
            body: .json(CollectionInput(name: name, description: description))
        )
        return try decode(LoomCollection.self, from: data)
    }

    func deleteCollection(id: Int64) async throws {
        _ = try await request("DELETE", path: "/api/v1/collections/\(id)")
    }

    func addCollectionDocument(id: Int64, documentId: Int64) async throws {
        _ = try await request("PUT", path: "/api/v1/collections/\(id)/documents/\(documentId)")
    }

    func removeCollectionDocument(id: Int64, documentId: Int64) async throws {
        _ = try await request("DELETE", path: "/api/v1/collections/\(id)/documents/\(documentId)")
    }
}
