# retrievion

**retrievion** is a multi-tenant Retrieval-Augmented Generation (RAG) backend built with Go.

It provides asynchronous document ingestion (PDF, DOCX, and synced web/database records), hybrid semantic and keyword retrieval with optional Cohere reranking, grounded LLM responses with citations, Server-Sent Events (SSE) streaming chat, conversation persistence, multi-tenant workspaces and invitations, opaque-token authentication, and an offline retrieval/faithfulness evaluation CLI.

> **Design principle:** The LLM reasons over retrieved application data, while the backend remains responsible for storage, retrieval, authorization, orchestration, and persistence.

---

## Architecture

```mermaid
flowchart TB
    Client["Client"] -->|HTTP / SSE| TracingMW

    subgraph API["API Server (cmd/api / Gin)"]
        TracingMW["RequestTracing + Recovery + Logging + Sentry"]
        AuthMW["PhantomTokenMiddleware (Redis -> 5m Ed25519 JWT)"]
        Routes["Routes: /healthz, /metrics, /auth, /api/v1/{me,documents,chat,tenants/invitations,sources}"]
        TracingMW --> AuthMW --> Routes
    end

    Routes -->|Upload raw file| B2["Backblaze B2 (S3 API)"]
    Routes -->|Write domain + outbox rows| PG["PostgreSQL 16 + pgvector"]
    Routes -->|Opaque tokens / challenges| Redis["Redis 7.4"]
    Routes -->|Query embeddings + RAG| Gemini["Google Gemini API"]
    Routes -->|Optional second-stage rerank| Cohere["Cohere Rerank API"]

    subgraph Worker["Background Worker (cmd/worker - 6 errgroup loops)"]
        DocOutbox["1. document.OutboxPublisher (1s poll)"]
        IngestWorker["2. ingestion.Worker (RMQ consumer)"]
        RecoveryWorker["3. ingestion.RecoveryWorker (30s poll)"]
        InviteRelay["4. tenants.OutboxRelay (2s poll)"]
        InviteWorker["5. notifications.InvitationWorker (RMQ consumer, concurrency 5)"]
        SourcesWorker["6. sources.Worker (5s poll: web + postgres)"]
    end

    PG -->|ingestion_outbox| DocOutbox
    DocOutbox -->|ingestion.exchange| RMQ["RabbitMQ 4"]
    RMQ -->|ingestion.jobs| IngestWorker
    IngestWorker -->|Download| B2
    IngestWorker -->|Embeddings| Gemini
    IngestWorker -->|Chunks + version activation| PG
    PG <-->|Recover stale processing > 5m| RecoveryWorker

    PG -->|outbox_messages| InviteRelay
    InviteRelay -->|invitations exchange| RMQ
    RMQ -->|invitations.email| InviteWorker
    InviteWorker -->|Idempotency log| PG
    InviteWorker -->|SMTP| SMTP["SMTP Server"]

    PG <-->|sync_runs + data_sources| SourcesWorker
    SourcesWorker -->|HTTP fetch + SSRF dialer| Web["External Web Pages"]
    SourcesWorker -->|Snapshot JSON| B2
    SourcesWorker -->|documents + ingestion_outbox| PG

    API -.->|OTLP/gRPC traces| Jaeger["Jaeger"]
    Worker -.->|OTLP/gRPC traces| Jaeger
    API -.->|Errors / panics| Sentry["Sentry"]
    Worker -.->|Startup / fatal errors| Sentry
```

---

## Core Features

### Document ingestion

* Content-based MIME detection via `internal/filetype/filetype.go` (magic-byte `%PDF-` check for PDF and ZIP `[Content_Types].xml` inspection for DOCX; file extensions are ignored).
* Maximum upload size of 50 MiB (`consts.MaxDocumentSize`), empty files rejected.
* Tenant-scoped SHA-256 deduplication against `document_versions.content_hash` (soft-deleted documents are excluded, so they can be re-uploaded). The check is a plain `SELECT` before the insert with no unique index behind it, so concurrent identical uploads can race, and a document whose ingestion `failed` still blocks re-upload until it is deleted.
* Original binaries stored in Backblaze B2 (`tenants/<tenant_id>/documents/<doc_id>/versions/<version_id>/<filename>`).
* Versioned documents (`document_versions`) with transactional activation (`ingestion.Repository.ActivateVersion`) archiving previous active versions.
* Transactional outbox (`ingestion_outbox`): `documents`, `document_versions`, `ingestion_jobs`, and the outbox event commit in a single PostgreSQL transaction.
* `document.OutboxPublisher` polls `ingestion_outbox` every 1s (batch 25, 30s lease), publishes to RabbitMQ `ingestion.exchange` with publisher confirms, retries up to 10 attempts with exponential backoff (`2^attempts` seconds, capped at 256s), and sets `dead_letter_at` when exhausted.
* Registered parsers in `ingestion.ParserRegistry` (`internal/ingestion/parser.go`):
  * `application/pdf` -> `PDFParser` (`github.com/ledongthuc/pdf`, per-page extraction; scanned/image-only PDFs without extractable text fail with `ErrDocumentEmpty`, no OCR).
  * `application/vnd.openxmlformats-officedocument.wordprocessingml.document` -> `DOCXParser` (streaming XML with heading/list/table heuristics and zip-bomb limits: 5,000 entries max, 64 MiB decompressed XML max).
  * `application/vnd.retrievion.webpage+json` -> `SnapshotJSONParser` (max 10 MiB, parses web source snapshots).
  * `application/vnd.retrievion.database-record+json` -> `DatabaseJSONParser` (max 1 MiB, parses database row envelopes).
* Page/section-aware parent/child chunking (`internal/ingestion/chunker.go`):
  * Parent chunks: up to `2000` tokens (`MaxParentTokens`).
  * Child chunks: `50`–`700` tokens (`MinChildTokens`–`MaxChildTokens`), `15%` paragraph overlap (`OverlapFraction = 0.15`).
  * Only child chunks are embedded; embeddings use Gemini (`gemini-embedding-001` default, `1536` dimensions) in batches of `100` (`GeminiMaxBatchSize`) with up to 4 retries and jittered backoff.
* Ingestion failure and recovery:
  * Transient failures are rescheduled by `Pipeline.fail` via `ScheduleRetry` (resets job to `queued` and inserts a delayed `ingestion_outbox` row with jittered exponential backoff starting at 30s, capped at 10m, up to `IngestionMaxAttempts = 5`).
  * Permanent errors (`errs.ErrPermanent`) or exhausted attempts (`>= 5`) mark the job `failed` and `Nack(requeue=false)` to RabbitMQ dead-letter queue `ingestion.jobs.dlq`. Only errors wrapped in `errs.ErrPermanent` (the snapshot/database parsers and some `StoreChunks` checks) count as permanent. The PDF/DOCX parser sentinels `ErrDocumentEmpty`, `ErrDocumentCorrupt`, `ErrUnsupportedFileType`, and `ErrDocumentTooLarge` are **not** wrapped, so those jobs are retried up to 5 times before failing (see Known Issues).
  * `ingestion.RecoveryWorker` polls every 30s (batch 25) for jobs stuck in `processing` for more than 5 minutes, failing exhausted jobs (`attempts >= 5`) or requeuing them into `ingestion_outbox`.

| Setting | Value | Source |
| --- | ---: | --- |
| Max upload size | 50 MiB | `internal/consts/consts.go` |
| Max parent chunk size | 2000 tokens | `internal/consts/consts.go` |
| Max child chunk size | 700 tokens | `internal/consts/consts.go` |
| Min child chunk size | 50 tokens | `internal/consts/consts.go` |
| Paragraph overlap | 15% | `internal/consts/consts.go` |
| Embedding dimensions | 1536 | `internal/consts/consts.go` |
| Embedding batch size | 100 | `internal/consts/consts.go` |

### Web sources (and database sources)

Web sources are managed under `/api/v1/sources` (`internal/sources`) and synced by `sources.Worker` started in `cmd/worker/main.go`.

* **CRUD and sync endpoints:**
  * `POST /api/v1/sources/web`: validates name (1–100 runes), 1–50 URLs (`MaxURLsPerSource`), `http`/`https` schemes without userinfo, and optional `sync_interval_seconds >= 300` (`MinSyncInterval`); normalizes and deduplicates URLs; creates `data_sources` row and enqueues an initial `sync_runs` row.
  * `POST /api/v1/sources/database`: validates PostgreSQL host/port/db/`ssl_mode` (`verify-full` only), table/column/primary-key config, encrypts credentials with AES-GCM (`DB_CREDENTIALS_ACTIVE_KEY_VERSION`, `DB_CREDENTIALS_ENCRYPTION_KEYS`), and creates source + initial `sync_runs` row atomically (`owner`/`admin` only via `sources.Service.authorizeManage`).
  * `GET /api/v1/sources` and `GET /api/v1/sources/:id`: list (paginated, default `page=1`, `limit=20`, max `100`) and inspect sources scoped to `tenant_id` (any tenant member via `sources.Service.authorizeTenant`).
  * `DELETE /api/v1/sources/:id`: soft-deletes the source and its associated `documents`, and marks queued `sync_runs` as `failed` (`owner`/`admin` only).
  * `POST /api/v1/sources/:id/sync`: enqueues a `sync_runs` row (`ON CONFLICT DO NOTHING` against partial unique index `sync_runs_one_active_idx`, returning the existing `queued`/`running` run ID if one is already active; `owner`/`admin` only).
  * `GET /api/v1/sources/:id/runs`: paginated sync run history with `items_total`, `items_new`, `items_updated`, `items_unchanged`, `items_failed`, `error`, and timestamps.
* **Sync worker lifecycle (`sources.Worker`, 5s ticker):**
  1. `FailStaleRuns`: marks `sync_runs` stuck in `running` for more than 15 minutes as `failed` (`timed out`).
  2. `EnqueueDue`: inserts `sync_runs` for active, non-deleted sources where `next_sync_at <= now()`.
  3. `ClaimRun`: atomically claims one `queued` run using `FOR UPDATE SKIP LOCKED`, incrementing `attempts` and setting `status='running'`.
  4. Executes with a 10-minute run timeout, `500ms` delay between URLs, and 60-second per-page timeout (`syncOne`), marking the run `completed` (or `failed` if all items fail) and advancing `last_synced_at` / `next_sync_at` in `MarkSynced`.
* **Web fetch, extraction, SSRF protections, and change detection (`internal/connectors/web`):**
  * **SSRF protections (`ssrf.go`, `fetch.go`):**
    * `ValidateURL` allows only `http` and `https` schemes, requires a non-empty host, and rejects URL userinfo (`user:pass@`).
    * `NewSafeClient` disables HTTP proxies (`Proxy: nil`) and attaches a `net.Dialer.Control` hook that inspects the resolved socket IP before connecting, blocking loopback, private (`RFC 1918` / unique local), link-local unicast/multicast, interface-local multicast, multicast, unspecified IPs, and CIDRs `0.0.0.0/8`, `100.64.0.0/10`, `192.0.0.0/24`, `198.18.0.0/15`, `240.0.0.0/4`, `64:ff9b::/96`, and `fc00::/7`.
    * `CheckRedirect` allows at most 5 redirects and re-validates `http`/`https` scheme on each redirect target.
  * **Limits and timeouts (`fetch.go`, `ssrf.go`):** 30s HTTP client timeout, 10s dial timeout, 10s TLS handshake timeout, 15s response header timeout, 5 MiB max response body (`DefaultMaxBytes`), requires HTTP `200` and `text/html` or `application/xhtml+xml` content type, decodes charset to UTF-8, extracts heading-delimited sections (skipping `script`, `style`, `nav`, `header`, `footer`, `aside`, `form`, `iframe`, `svg`, `template`, `button`, `select`, `head`).
  * **Change detection and snapshot storage (`ingester.go`):** computes a SHA-256 `ContentHash` over title and extracted sections. `SQLIngester.Ingest` checks `peekLatestVersion` (and re-checks inside the DB transaction via `getLatestVersion`). If the latest version has the same `ContentHash` and is healthy (`status == 'active'` or job `queued`/`processing`), it returns `Unchanged` without uploading. Otherwise, it uploads the JSON `Snapshot` (`application/vnd.retrievion.webpage+json`) to Backblaze B2 under `tenants/<tenant_id>/sources/<source_id>/versions/<version_id>/content.json`, upserts `documents` on `(tenant_id, source_id, source_uri)`, and writes a new `document_versions`, `ingestion_jobs`, and `ingestion_outbox` row in one transaction.

### Hybrid retrieval

```text
User question
     │
     ├────────────────────┐
     ▼                    ▼
Vector Search         Keyword Search
pgvector cosine       PostgreSQL English FTS
(limit 20)            (limit 20)
     │                    │
     └─────────┬──────────┘
               ▼
        RRF Fusion (K = 60)
               │
               ▼
     Reranker (RERANKER_PROVIDER)
     falls back to RRF order on error
               │
               ▼
     Top 10 chunks (FinalRetrievalTopN)
```

* Vector search (`internal/retrieval/repository.go`) queries `document_chunks` using pgvector cosine distance (`<=>`), filtering `dc.tenant_id`, `dc.embedding IS NOT NULL`, `d.deleted_at IS NULL`, and `dv.status = 'active'`.
* Keyword search uses `to_tsvector('english', dc.content) @@ plainto_tsquery('english', $1)` with `ts_rank_cd`.
* Both searchers fetch up to `DefaultRetrievalLimit = 20` (unless `query.Limit > 0`, as used by evaluation), fused via Reciprocal Rank Fusion (`K = 60`), optionally reranked via Cohere `/v2/rerank` (`COHERE_RERANK_MODEL`, default `rerank-v5.0-fast`, min 10s timeout, up to 2 retries on 429/5xx/network errors), and truncated to `FinalRetrievalTopN = 10`. Reranker errors are logged as warnings and retrieval falls back to the RRF-ordered results.

### RAG chat and SSE streaming

Both `Chat` and `StreamChat` share `chat.Service.respond` (`internal/chat/service.go`):

1. Authenticate user token (`ExchangeOpaqueForJWT` + `RequireUserToken`).
2. Verify conversation ownership (`user_id + tenant_id`), load up to 6 recent messages (`chat.Service.loadHistory` -> `chat.Repository.GetMessages`, 1,200-token budget, 300-token per-message cap), and persist the user message.
3. When conversation history is non-empty, rewrite the query into a standalone search query via `chat.Service.rewriteQuery` (`prompt.Builder.RewriteQueryBuilder` + `llm.Service.Generate`, 15s timeout, falling back to the original query on failure), then embed `searchQuery` via `embedding.Service.Embed`.
4. Run hybrid retrieval (`retrieval.Service.Retrieve`).
5. Pack `[Source i]` context entries within `MAX_CONTEXT_TOKENS` (default `8000`) minus token counts of system prompt, optional `conversation.Summary`, and `history + "\n" + query` (`internal/chat/context.go`), counted with `google.golang.org/genai/tokenizer` (falling back to `len(text)/4` on error).
6. Assemble prompt (`prompt.Builder.BuildWithHistory` in `internal/prompt/builder.go`), marking both retrieved context and `PREVIOUS MESSAGES` history as untrusted data and instructing `[1]`, `[2]` citations.
7. Generate answer via Gemini (`llm.Service.Generate` for sync chat; `llm.Service.Stream` for SSE streaming).
8. Resolve `[1]`, `[2]` citations (`internal/citation/service.go`) against retrieved chunks and persist assistant message + `message_sources` atomically.

* **Sync chat:** `POST /api/v1/chat/conversations/messages` (120s handler context timeout, 130s write deadline via `middleware.WithDeadlines`).
* **SSE stream:** `POST /api/v1/chat/conversations/:id/stream` (130s write deadline; 90s stream call timeout in `llm.Service.Stream`). The `:id` path parameter is authoritative: a different `conversationId` in the JSON body is rejected with `400`. Emits SSE events: `message_start`, one `token` per chunk, one `citation` per resolved source (sent after the last token), `done` (the full chat response, `consts.StreamEventDone`), and `error`. The `error` event carries the raw `err.Error()` text (see Known Issues).

### Multi-tenancy and invitations

* Users can belong to multiple tenants via `tenant_members` (`owner`, `admin`, `member`, `viewer`). Registration (`POST /auth/register`) creates a personal workspace (`"<Name>'s Workspace"`) with the user as `owner`.
* Retrieval and data sources are scoped to `tenant_id` (all members of a tenant can query all active documents in that tenant). Conversations and messages are scoped to `user_id + tenant_id`.
* **Invitations (`internal/tenants`, `internal/notifications`):**
  * `POST /api/v1/tenants/invitations` and `POST /api/v1/tenants/invitations/resend`: owner-only (`membership.Role == "owner"`), invitable roles `admin`, `member`, `viewer`, 24-hour lifetime (`consts.InvitationTTL`), stores only SHA-256 token digests (`token_hash`), revokes expired pending invitations on re-invite, writes `tenant_invitations` and `outbox_messages` in one transaction, and returns HTTP `200 OK`.
  * `tenants.OutboxRelay` polls `outbox_messages` every 2s (`FOR UPDATE SKIP LOCKED`, batch `OUTBOX_MESSAGES_BATCH`, default `50`) and publishes to RabbitMQ exchange `invitations` with publisher confirms.
  * `notifications.InvitationWorker` consumes `invitations.email` (concurrency `5`, max `5` attempts) using `ConsumeWithRetry` (`invitations.email.retry` 30s TTL -> `invitations.email`, `invitations.email.dead` after 5 attempts or permanent error), tracks delivery idempotency in `email_invitation_log`, and sends HTML email via SMTP (20s timeout).
  * `POST /api/v1/tenants/invitations/accept`: uses `ExchangeOpaqueForJWTWithoutTenant` + `RequireUserToken`, verifies token hash, pending status, expiry, and `EqualFold` email match against the authenticated user, adds `tenant_members` row, and marks the invitation `accepted`.

### Authentication and authorization

* **Opaque tokens in Redis (`internal/auth/opaque_service.go`, `internal/storage/token_store.go`):**
  * User access token: `tok_...` (24h TTL, `consts.AccessTokenTTL`).
  * User refresh token: `rtok_...` (7d TTL, `consts.RefreshTokenTTL`).
  * Service token: `stok_...` (30m TTL, scope `["rag:retrieve"]`, issued via `POST /auth/service/token` with bcrypt-hashed `client_secret` from `service_clients`).
  * Multi-tenant login challenge: `sel_...` (5m TTL, SHA-256 keyed in Redis via `ChallengeStore`, consumed atomically with `GETDEL` at `POST /auth/select-tenant`).
* **Refresh rotation and replay protection:** `RefreshAccessToken` validates `tenant_members` membership and consumes the refresh token atomically via a Redis Lua script (`consumeTokenScript`). Reuse within `RefreshReuseGrace` (10s) returns a retry error; reuse after 10s revokes all user tokens (`RevokeAllUserTokens`) and returns `401 Unauthorized` (`ErrRefreshReuseDetected`).
* **Phantom token middleware (`internal/middleware/phantom_middleware.go`):**
  * `ExchangeOpaqueForJWT`: introspects opaque tokens in Redis (2s timeout), verifies live `tenant_members` membership for user access tokens, and mints a 5-minute Ed25519 (`EdDSA`) internal JWT on the `Authorization` header while setting Gin context claims.
  * `ExchangeOpaqueForJWTWithoutTenant`: used on `POST /auth/logout` and `POST /api/v1/tenants/invitations/accept` to authenticate user access tokens without requiring an active tenant membership check.
* **Logout:** `POST /auth/logout` revokes all tokens for the authenticated user (`RevokeAllUserTokens`). Individual per-token revoke failures are ignored, so logout can report success while some tokens stay active.
* **Service tokens:** `stok_` tokens are issued by `POST /auth/service/token`, but every `/api/v1/*` route sits behind `RequireUserToken`, so a service token cannot currently call any API route.
* **Internal JWT:** the 5-minute Ed25519 JWT minted by the phantom middleware is written to the request's `Authorization` header, but nothing in the codebase verifies it; handlers read identity from the Gin context values set by the middleware. `auth.Service.ParseToken` (HS256 with `JWT_SECRET`) has no callers.
* **Role enforcement per route:**
  * `POST /api/v1/tenants/invitations` and `POST /api/v1/tenants/invitations/resend` enforce `owner` role inside `tenants.TenantService` (`InviteUsers`, `ResendInvitations`).
  * Source mutations (`POST /api/v1/sources/web`, `POST /api/v1/sources/database`, `DELETE /api/v1/sources/:id`, `POST /api/v1/sources/:id/sync`) enforce `owner` or `admin` via `sources.Service.authorizeManage`.
  * Source reads (`GET /api/v1/sources`, `GET /api/v1/sources/:id`, `GET /api/v1/sources/:id/runs`) allow any active tenant member (`sources.Service.authorizeTenant`).
  * All document routes (`POST /api/v1/documents`, `GET /api/v1/documents`, `GET /api/v1/documents/:id`, `DELETE /api/v1/documents/:id`) only check tenant membership (`document.Service.authorizeTenant`), so `member` and `viewer` roles can also upload and soft-delete documents.
  * Chat/conversation routes and `GET /api/v1/me` require an authenticated user token in an active tenant (`ExchangeOpaqueForJWT` + `RequireUserToken`), with conversations and messages further scoped to `user_id + tenant_id`.
  * `POST /auth/logout` and `POST /api/v1/tenants/invitations/accept` use `ExchangeOpaqueForJWTWithoutTenant` + `RequireUserToken`.
  * `middleware.RequireRoles` and `middleware.RequireAuth` exist in `internal/middleware/rbac.go` but are not attached to any route.

### LLM client

* Calls Google Gemini REST endpoints directly over `net/http` (`60s` client timeout), sending `GEMINI_API_KEY` via the `x-goog-api-key` header (not in URLs).
* Configured via `GENERATEURL`, `STREAMURL`, `LLM_MODEL`, `MAX_TOKENS`, `TEMPERATURE`, and `LLM_THINKING_LEVEL` (optional; `MINIMAL`, `LOW`, `MEDIUM`, or `HIGH`, uppercased and sent in `generationConfig.thinkingConfig.thinkingLevel` when non-empty).
* Process-wide token-bucket rate limiter (`golang.org/x/time/rate`) configured by `LLM_REQUESTS_PER_MINUTE` (default `5`) and `LLM_REQUEST_BURST` (default `2`, `newLimiter` uses `1` if `<= 0`), waiting up to 30s (`maxQueueWait`) before returning `errs.ErrLLMRateLimited` (HTTP `429`).
* `*llm.ProviderError` implements `Unwrap()` to map status codes to `errs.ErrLLMRateLimited` (`429`), `errs.ErrLLMAuthentication` (`401`/`403`), `errs.ErrLLMUnavailable` (`>=500`), and `errs.ErrLLMInvalidRequest` (`>=400`), which `errs.HTTPStatus` translates to `429`/`502`/`503`.
* `llm.Service.Generate` (`45s` timeout) retries transient errors (`429` or `>=500`, excluding daily free-tier quota exhaustion) up to `3` times (`LLMMaxRetries`) with jittered exponential backoff (`500ms`–`6s`, honoring `"retry in ..."` durations), and records attempt metrics via `llm.ObserveCall`.
* `llm.Service.Stream` (`90s` timeout) does not retry, records `ObserveCall` once per stream, and does not call `ObserveTTFT`. It builds its request from `cfg.LLM.MaxTokens`/`cfg.LLM.Temperature`, ignoring the per-request values set by `prompt.Builder` (`1024` / `0.7`). Provider failures after streaming has started are delivered to the caller as a `StreamEventError`.
* `Client.GenerateStructured` posts JSON-schema-constrained requests (`responseMimeType: "application/json"`) to `GENERATEURL` with header auth. The code sets `Temperature: 0.0`, but `geminiGenerationConfig.Temperature` is tagged `omitempty`, so the zero value is dropped from the request body and Gemini's default temperature is used (see Known Issues). It does not call `ObserveCall`.

### Evaluation

* `cmd/eval-setup` checks `schema_migrations` readiness (does not apply migrations), idempotently bootstraps an evaluation tenant/user (`EVAL_TENANT_NAME`, `EVAL_USER_EMAIL`, `EVAL_USER_NAME`), embeds the 3 fixture chunks, and seeds the `resume-smoke-fixture-v1` dataset.
* `cmd/eval` runs `evaluation.RunFullEvaluation` over tenant-scoped `eval_cases` (global `tenant_id IS NULL` cases are excluded):
  * **Retrieval metrics:** Precision@K, Recall@K, MRR, HitRate@K, NDCG@K.
  * **Faithfulness judge:** calls `llm.Client.GenerateStructured` to score answers `0.0`–`1.0` against retrieved context (`FaithfulnessThreshold = 0.7`; pass requires `RecallAtK > 0 && Score >= 0.7`).
  * Stores runs and per-case results in `eval_runs` and `eval_results`. Supports `--min-pass-rate` and `--max-pass-rate-drop` flags for CI quality gating (exits with code `3` when below threshold). If any case fails or daily Gemini quota is exhausted, `pass_rate` is stored as `NULL` and the CLI exits with an error.

---

## Reliability Patterns

| Pattern | Implementation | Source |
| --- | --- | --- |
| Transactional outbox (ingestion) | Atomic DB write to `documents`/`document_versions`/`ingestion_jobs`/`ingestion_outbox`; `OutboxPublisher` claims with `FOR UPDATE SKIP LOCKED` + 30s lease, backoff up to 10 attempts | `internal/document/service.go`, `internal/document/repository.go`, `internal/document/outbox_publisher.go` |
| Transactional outbox (invitations) | Atomic write to `tenant_invitations`/`outbox_messages`; `OutboxRelay` claims with `FOR UPDATE SKIP LOCKED` and exponential backoff | `internal/tenants/repository.go`, `internal/tenants/relay.go` |
| Broker publisher confirms | RabbitMQ `Confirm(false)` + mandatory return check serialized with `pubMu` | `internal/storage/queue.go` |
| Delayed retry + DLQ (ingestion) | `ScheduleRetry` requeues job with delayed `ingestion_outbox` row (up to 5 attempts); permanent/exhausted errors go to `ingestion.jobs.dlq` | `internal/ingestion/pipeline.go`, `internal/ingestion/repository.go` |
| Delayed retry + DLQ (invitations) | `ConsumeWithRetry` routes transient failures to `invitations.email.retry` (30s TTL) and permanent/exhausted (5 attempts) to `invitations.email.dead` | `internal/storage/queue.go`, `internal/notifications/invitation_worker.go` |
| Stale job / run recovery | `ingestion.RecoveryWorker` recovers `processing` jobs older than 5m; `sources.Worker` fails `running` sync runs older than 15m | `internal/ingestion/recovery_worker.go`, `internal/sources/worker.go` |
| Idempotent chunk storage & email log | `StoreChunks` uses `ON CONFLICT DO NOTHING` + canonical lookup; `NotificationRepository.Claim` uses `email_invitation_log` with 5m reclaim window | `internal/ingestion/repository.go`, `internal/notifications/repository.go` |
| Reranker graceful fallback | Rerank failures log a warning and fall back to RRF ordering | `internal/retrieval/service.go` |
| LLM rate limiting & retries | Token-bucket limiter (`golang.org/x/time/rate`) + jittered exponential backoff on transient 429/5xx | `internal/llm/client.go`, `internal/llm/service.go` |
| Refresh token reuse detection | Lua-atomic `ConsumeToken` revokes all user tokens if reused past 10s grace | `internal/storage/token_store.go`, `internal/auth/opaque_service.go` |
| SSRF dialer & credential encryption | Socket-level IP validation (`net.Dialer.Control`) for web and database connectors; AES-GCM key-versioned DB credential encryption | `internal/connectors/web/ssrf.go`, `internal/connectors/database/security.go`, `internal/credentials/encryptor.go` |

---

## Technology Stack

Versions below are taken from `go.mod`, `Dockerfile`, and `deployments/docker-compose.yaml`.

| Component | Technology / Version | Source |
| --- | --- | --- |
| Language | Go `1.26.0` (`golang:1.26-alpine` builder, `alpine:3.22` runtime) | `go.mod`, `Dockerfile` |
| HTTP framework | `github.com/gin-gonic/gin v1.12.0`, `github.com/gin-contrib/cors v1.7.7` | `go.mod` |
| DI & Config | `github.com/google/wire v0.7.0`, `github.com/spf13/viper v1.21.0` | `go.mod` |
| Database | PostgreSQL 16 + pgvector (`pgvector/pgvector:pg16`), `github.com/lib/pq v1.10.9`, `github.com/jackc/pgx/v5 v5.5.4`, `github.com/golang-migrate/migrate/v4 v4.19.1` | `deployments/docker-compose.yaml`, `go.mod` |
| Cache / Token store | Redis (`redis:7.4-alpine`), `github.com/redis/go-redis/v9 v9.22.0` | `deployments/docker-compose.yaml`, `go.mod` |
| Message broker | RabbitMQ (`rabbitmq:4-management`), `github.com/rabbitmq/amqp091-go v1.14.0` | `deployments/docker-compose.yaml`, `go.mod` |
| Object storage | Backblaze B2 via `aws-sdk-go-v2/service/s3 v1.109.1` | `go.mod` |
| AI / Tokenization | Google Gemini REST APIs, `google.golang.org/genai v1.71.0` (local tokenizer) | `go.mod`, `internal/llm/`, `internal/embedding/` |
| Reranking | Cohere `/v2/rerank` (optional) | `internal/retrieval/cohere_reranker.go` |
| Document parsing | `github.com/ledongthuc/pdf`, stdlib `archive/zip` + `encoding/xml`, `golang.org/x/net v0.62.0` (`html`, `charset`) | `go.mod`, `internal/ingestion/`, `internal/connectors/web/` |
| Auth & Crypto | `golang.org/x/crypto v0.59.0` (bcrypt), `crypto/ed25519`, `github.com/golang-jwt/jwt/v4 v4.5.2`, `crypto/aes`+`cipher` (AES-GCM) | `go.mod`, `internal/middleware/`, `internal/credentials/` |
| Observability | `go.uber.org/zap v1.28.0`, `go.opentelemetry.io/otel v1.46.0` (Jaeger `jaegertracing/jaeger:latest`), `github.com/getsentry/sentry-go v0.50.1`, `github.com/prometheus/client_golang v1.25.0` | `go.mod`, `deployments/docker-compose.yaml` |

---

## Quick Start

### Prerequisites

* Go `1.26`
* Docker and Docker Compose
* Gemini API key (`GEMINI_API_KEY` and `EMBEDDING_API_KEY`)
* Backblaze B2 bucket credentials
* SMTP credentials (required by `cmd/worker`: `notifications.NewEmailService` returns an error, and the worker fails to start, if any `SMTP_*` variable is empty or `SMTP_PORT` is out of range)
* Base64-encoded Ed25519 private key (`PRIVATE_KEY`)

### Setup

```bash
git clone https://github.com/MTariq99/retrievion.git
cd retrievion
cp env.example .env
```

Before running with a copied `env.example`, note:

1. `env.example` ends with `RERANKER_PROVIDER=noop` (it overrides an earlier blank `RERANKER_PROVIDER=` line), so reranking is off by default. To enable Cohere, set `RERANKER_PROVIDER=cohere` and `COHERE_RERANKER_API_KEY`. The `RERANKER_API_KEY` line in the file is not read by any code.
2. `DATABASE_URL` (or `DATABASE_DSN`), `REDIS_URL` (or `REDIS_ADDR`), `RABBITMQ_URL`, `PRIVATE_KEY`, `GEMINI_API_KEY`, `GENERATEURL`, `STREAMURL`, `EMBEDDING_API_KEY`, and `SMTP_*` (for the worker) must be populated. `env.example` does not list `FRONTEND_URL`, `PRIVACY_URL`, `TERM_URL`, `SUPPORT_URL`, `SENTRY_DSN`, `LLM_THINKING_LEVEL`, or `DB_CREDENTIALS_*`; add them if you use invitation emails (links are built from `FRONTEND_URL`), Sentry, or database sources.
3. `deployments/docker-compose.yaml` exposes PostgreSQL on host port `5439` (`5439:5432`). When running `go run ./cmd/api` on the host against Compose dependencies, point `DATABASE_URL` at `localhost:5439`. The commented host-run example in `env.example` uses port `5436`, which does not match Compose, and the active `DATABASE_URL`/`REDIS_URL`/`RABBITMQ_URL` use Compose service hostnames (`postgres`, `redis`, `rabbitmq`) that only resolve inside the Compose network. Compose `api`/`worker` services read `../.env` (the repository-root `.env`).
4. **Keep secrets out of the repository.** The audited snapshot contained a `deployments/.env` holding what look like live Gemini, Backblaze B2, and Google OAuth credentials (values deliberately not reproduced here). `.gitignore` excludes `.env` files, but verify with `git ls-files | grep -i '\.env'` and rotate any key that was ever committed, pushed, or shared.

### Startup order and commands

The API runs `golang-migrate` database migrations automatically on startup (`storage.RunMigrations`). Neither `cmd/worker` nor `cmd/eval-setup` runs migrations, so start the API at least once before running the worker or evaluation commands.

Local development with Compose dependencies:

```bash
make docker-deps    # starts postgres, redis, rabbitmq, jaeger
make run-api        # runs migrations and listens on :HTTP_PORT (default 8080)
make run-worker     # in a second terminal; starts the 6 worker loops
```

Other Makefile targets:

```bash
make build          # builds bin/api
make wire           # regenerates cmd/api/wire_gen.go and cmd/worker/wire_gen.go
make dev            # runs wire then starts API
make test           # runs go test -v ./...
make clean          # removes bin/
make docker-up      # starts all Compose services
make docker-build   # rebuilds images and starts all Compose services
make docker-api     # builds and starts api + dependencies
make docker-worker  # builds and starts worker + dependencies
make docker-ps      # lists Compose services
make docker-logs    # tails Compose logs
make docker-down    # stops and removes containers (preserves volumes)
make docker-down-volumes  # removes containers and volumes (destructive)
```

Evaluation:

```bash
make eval-setup     # bootstraps eval tenant/user and seeds resume-smoke-fixture-v1
make eval           # runs evaluation (default dataset: resume-smoke-fixture-v1, K=10)
```

---

## Configuration

Loaded via Viper in `internal/config/config.go` into `models.Config` (`models/config.go`). Setting `ENV=prod` loads `.env.prod`, `ENV=staging` loads `.env.staging`, otherwise `.env`.

| Environment Variable | Default | Required / Behavior |
| --- | --- | --- |
| `ENV` | `""` | Selects `.env.prod`, `.env.staging`, or `.env` |
| `APP_ENV` | `""` | `"production"` selects `zap.NewProduction()`; otherwise `zap.NewDevelopment()` |
| `OUTBOX_MESSAGES_BATCH` | `50` (`consts.DefaultOutboxBatch`) | Invitation outbox relay batch size (`tenants.NewOutboxRelay` uses the default if `<= 0`) |
| `HTTP_PORT` | `"8080"` | API HTTP listen port |
| `ALLOWED_ORIGINS` | `"http://localhost:3000"` | Comma-separated CORS origins |
| `DATABASE_URL` | `""` | **Required** unless `DATABASE_DSN` is set |
| `DATABASE_DSN` | `""` | Overrides `DATABASE_URL` when non-empty |
| `MAX_OPEN_CONNS` | `50` | PostgreSQL pool max open connections |
| `MAX_IDLE_CONNS` | `10` | PostgreSQL pool max idle connections |
| `MIGRATION_PATH` | `"migrations"` | Path to SQL migration directory |
| `REDIS_URL` | `""` | **Required** unless `REDIS_ADDR` is set |
| `REDIS_ADDR`, `REDIS_PASSWORD`, `REDIS_DB` | `""`, `""`, `0` | Overrides `REDIS_URL` when `REDIS_ADDR` is non-empty |
| `RABBITMQ_URL` | `""` | **Required** for API and worker AMQP connection |
| `RABBITMQ_USER`, `RABBITMQ_PASSWORD` | `""` | Loaded into config; Compose uses `RABBITMQ_PASSWORD` |
| `B2_BUCKET`, `B2_ACCESS_KEY`, `B2_SECRET_KEY`, `B2_ENDPOINT`, `B2_REGION`, `B2_SIGNED_URL_EXPIRY` | `""` | Backblaze B2 S3 storage configuration |
| `GEMINI_API_KEY` | `""` | **Required** by `llm.NewClient` |
| `GENERATEURL` | `""` | **Required** by `llm.NewClient` (Gemini `:generateContent` URL) |
| `STREAMURL` | `""` | **Required** by `llm.NewClient` (Gemini `:streamGenerateContent` URL) |
| `LLM_MODEL` | `""` | Model name logged/recorded on spans; required by `cmd/eval` if `--model` omitted |
| `LLM_PROVIDER`, `LLM_API_KEY` | `""` | Loaded into `models.LLMConfig` (unused by `llm.NewClient`, which reads `GEMINI_API_KEY`) |
| `MAX_TOKENS`, `TEMPERATURE` | `0`, `0.0` | Fallback defaults when `GenerateRequest` omits them (`llm.Service.Stream` always reads these config values) |
| `MAX_CONTEXT_TOKENS` | `8000` | Token budget for RAG prompt context |
| `LLM_REQUESTS_PER_MINUTE` | `5` | Token-bucket refill rate (`golang.org/x/time/rate`) |
| `LLM_REQUEST_BURST` | `2` | Token-bucket burst (`newLimiter` uses `1` if `<= 0`) |
| `LLM_THINKING_LEVEL` | `""` | Optional: `MINIMAL`, `LOW`, `MEDIUM`, or `HIGH`; empty omits `thinkingConfig` |
| `TOKENIZER_MODEL` | `"gemini-2.5-flash"` | Model name passed to `geminitokenizer.NewLocalTokenizer` |
| `LLM_INPUT_PRICE_PER_MILLION` | `0.30` (if unset) | Input USD per 1M tokens for `llm.Service` cost/metric tracking |
| `LLM_OUTPUT_PRICE_PER_MILLION` | `2.50` (if unset) | Output USD per 1M tokens for `llm.Service` cost/metric tracking |
| `PROJECT_NAME`, `PROJECT_NUMBER` | `""` | Loaded into `models.LLMConfig` (unused) |
| `EMBEDDING_API_KEY` | `""` | **Required** by `embedding.NewGeminiProvider` |
| `EMBEDDING_MODEL` | `"gemini-embedding-001"` (provider fallback) | Gemini embedding model |
| `EMBEDDING_PROVIDER` | `""` | Loaded into `models.EmbeddingConfig` (only Gemini provider exists) |
| `RERANKER_PROVIDER` | `""` | `""`/`noop`/`none` (no-op) or `cohere` |
| `COHERE_RERANKER_API_KEY` | `""` | **Required** when `RERANKER_PROVIDER=cohere` |
| `COHERE_RERANK_MODEL` | `"rerank-v5.0-fast"` (provider fallback) | Cohere rerank model |
| `COHERE_RERANK_TIMEOUT` | `10` (provider min 10s) | Cohere HTTP timeout in seconds |
| `PRIVATE_KEY` | `""` | **Required** base64-encoded 64-byte Ed25519 private key for internal JWTs |
| `PUBLIC_KEY`, `JWT_SECRET`, `JWT_EXPIRATION_HOURS`, `ISSUER`, `ACCESS_TOKEN_TTL`, `REFRESH_TOKEN_TTL`, `TOKEN_PREFIX` | `""` / `0` | Loaded into `models.AuthConfig` (`ISSUER` used in internal JWT; `OpaqueTokenService` uses `consts` TTLs `24h`/`7d`; `JWT_SECRET` is only read by the unused `auth.Service.ParseToken`) |
| `DB_CREDENTIALS_ACTIVE_KEY_VERSION`, `DB_CREDENTIALS_ENCRYPTION_KEYS` | `""` | Both required together to enable AES-GCM encryption for database sources (JSON map of version -> base64 32-byte key) |
| `SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_FROM` | `""` / `0` | **All 5 required** by worker (`NewEmailService` panics if any is empty) |
| `FRONTEND_URL`, `PRIVACY_URL`, `TERM_URL`, `SUPPORT_URL` | `""` | Used in invitation email HTML templates |
| `OTEL_ENDPOINT` | `""` | OTLP/gRPC endpoint (e.g. `http://localhost:4317` for API; `localhost:4317` for worker) |
| `SENTRY_DSN` | `""` | Enables Sentry in API and worker when non-empty |
| `GRAFANA_ADMIN_PASSWORD`, `DATADOG_API_KEY` | `""` | Loaded into `models.ObservabilityConfig` (unused in runtime code) |
| `GOOGLE_OAUTH_CLIENTID`, `GOOGLE_OAUTH_CLIENT_SECRET`, `GOOGLE_CALLBACK_API`, `GOOGLE_USERINFO_API` | `""` | Loaded into `models.GoogleOAuthConfig` (unused in runtime code) |

---

## Project Structure

```text
retrievion/
├── .github/workflows/ci.yaml
├── cmd/
│   ├── api/                 # API server entrypoint + Wire DI
│   ├── eval/                # Offline evaluation CLI
│   ├── eval-setup/          # Idempotent eval tenant/user + fixture seeder
│   ├── migrate/             # Empty directory
│   └── worker/              # Background worker entrypoint (6 loops) + Wire DI
├── deployments/
│   └── docker-compose.yaml
├── internal/
│   ├── auth/                # Registration, login, tenant selection, opaque tokens, service clients
│   ├── chat/                # RAG chat, SSE streaming, token-bounded context, message persistence
│   ├── citation/            # [1], [2] citation resolver
│   ├── config/              # Viper config loader & defaults
│   ├── connectors/
│   │   ├── database/        # PostgreSQL external connector, TLS/SSRF dialer, keyset reader
│   │   └── web/             # Safe HTTP fetcher, SSRF dialer, HTML extractor, JSON snapshot
│   ├── consts/              # Centralized constants, limits, TTLs, RabbitMQ names
│   ├── conversation/        # Conversation CRUD scoped by user_id + tenant_id
│   ├── credentials/         # AES-GCM key-versioned encryptor
│   ├── document/            # Document upload/list/get/delete + ingestion_outbox publisher
│   ├── embedding/           # Gemini batch embedding client & retry service
│   ├── enums/               # UserRole enum
│   ├── errs/                # Domain sentinels, SQL error mapper, HTTPStatus / HandlerError
│   ├── evaluation/          # Retrieval ranking metrics, LLM judge, runner
│   ├── filetype/            # Magic-byte PDF / DOCX content detection
│   ├── http/                # Gin route registration (handler.go)
│   ├── ingestion/           # RabbitMQ consumer, pipeline, PDF/DOCX/snapshot/DB parsers, chunker, recovery worker
│   ├── jwtclaims/           # Internal JWT claims struct
│   ├── llm/                 # Gemini HTTP client, rate limiter, retries, pricing, Prometheus telemetry
│   ├── middleware/          # Phantom token, RequireUserToken, deadlines, logging, tracing, sentry, rbac (recovery.go is an empty stub)
│   ├── notifications/       # SMTP email sender, invitation worker, delivery log repository
│   ├── prompt/              # System prompt, RAG prompt builder, RewriteQueryBuilder
│   ├── response/            # JSON response & pagination envelopes
│   ├── retrieval/           # Vector & FTS repositories, RRF fusion, Cohere/Noop reranker
│   ├── sources/             # Web & database source API, ingester, sync worker
│   ├── storage/             # Postgres InitDB/RunMigrations, Redis stores, RabbitMQ topology/retry
│   ├── tenants/             # Invitations, accept/resend, outbox relay
│   └── tokenizer/           # Gemini local tokenizer with char/4 fallback
├── migrations/              # 001..024 SQL migrations (.up.sql / .down.sql; 007–008 omitted)
├── models/                  # Domain models, DTOs, Config structs
├── pkg/
│   ├── logger/              # Context-aware log/slog helper (used by cmd/eval & internal/evaluation)
│   ├── metrics/             # Prometheus metric definitions
│   ├── objectstorage/       # Backblaze B2 S3 storage client & presigning
│   └── tracing/             # OpenTelemetry OTLP/gRPC initialization & span helpers
├── utils/                   # Claim extractors, UUID parsing, SHA-256 token hashing
├── design/                  # retrievion.pdf design document
├── .dockerignore
├── Dockerfile
├── LICENSE
├── Makefile
├── TODO.md                  # Stale planning notes (see Known Issues)
├── context.md               # Large working-notes file (not documentation)
├── env.example
├── go.mod
└── README.md
```

---

## API Overview

All routes registered in `internal/http/handler.go` (wrapped globally by `middleware.RequestTracing` around the `gin.Engine`, plus `gin.Recovery()`, `middleware.Logging`, `sentrygin` when `SENTRY_DSN` is set, and `CORS`):

| Method | Path | Middleware / Auth | Purpose |
| --- | --- | --- | --- |
| `GET` | `/healthz` | Global | Health check (`{"status":"ok"}`) |
| `GET` | `/metrics` | Bearer token (METRICS_TOKEN) | Prometheus metrics endpoint |
| `POST` | `/auth/register` | Global | Register user and create personal workspace (`owner`) |
| `POST` | `/auth/login` | Global | Authenticate; returns tokens (1 tenant) or `sel_` challenge (>1 tenants) |
| `POST` | `/auth/select-tenant` | Global | Exchange `sel_` challenge + `tenant_id` for token pair |
| `POST` | `/auth/refresh` | Global | Rotate refresh token (`rtok_`) with replay detection |
| `POST` | `/auth/logout` | `ExchangeOpaqueForJWTWithoutTenant`, `RequireUserToken` | Revoke all tokens for authenticated user |
| `POST` | `/auth/service/token` | Global | Issue 30m `stok_` service token from `client_id` + `client_secret` |
| `GET` | `/api/v1/me` | `ExchangeOpaqueForJWT`, `RequireUserToken` | Get current user profile and tenant workspaces |
| `POST` | `/api/v1/documents` | `ExchangeOpaqueForJWT`, `RequireUserToken`, `WithDeadlines(2m, 2m)` | Upload PDF/DOCX (`document` form field, max 50 MiB) |
| `GET` | `/api/v1/documents` | `ExchangeOpaqueForJWT`, `RequireUserToken` | List tenant documents |
| `GET` | `/api/v1/documents/:id` | `ExchangeOpaqueForJWT`, `RequireUserToken` | Get document metadata + version |
| `DELETE` | `/api/v1/documents/:id` | `ExchangeOpaqueForJWT`, `RequireUserToken` | Soft-delete document |
| `POST` | `/api/v1/chat/conversations` | `ExchangeOpaqueForJWT`, `RequireUserToken` | Create conversation |
| `GET` | `/api/v1/chat/conversations` | `ExchangeOpaqueForJWT`, `RequireUserToken` | List user conversations in active tenant |
| `GET` | `/api/v1/chat/conversations/:id` | `ExchangeOpaqueForJWT`, `RequireUserToken` | Get conversation |
| `DELETE` | `/api/v1/chat/conversations/:id` | `ExchangeOpaqueForJWT`, `RequireUserToken` | Delete conversation |
| `POST` | `/api/v1/chat/conversations/messages` | `ExchangeOpaqueForJWT`, `RequireUserToken`, `WithDeadlines(0, 130s)` | Synchronous RAG chat |
| `POST` | `/api/v1/chat/conversations/:id/stream` | `ExchangeOpaqueForJWT`, `RequireUserToken`, `WithDeadlines(0, 130s)` | Streaming RAG chat (SSE) |
| `POST` | `/api/v1/tenants/invitations` | `ExchangeOpaqueForJWT`, `RequireUserToken` (`owner` check in service) | Invite users (`admin`/`member`/`viewer`) |
| `POST` | `/api/v1/tenants/invitations/resend` | `ExchangeOpaqueForJWT`, `RequireUserToken` (`owner` check in service) | Resend pending invitations |
| `POST` | `/api/v1/tenants/invitations/accept` | `ExchangeOpaqueForJWTWithoutTenant`, `RequireUserToken` | Accept invitation using raw token |
| `POST` | `/api/v1/sources/web` | `ExchangeOpaqueForJWT`, `RequireUserToken` (`owner`/`admin` check in service) | Create web source and queue initial sync |
| `POST` | `/api/v1/sources/database` | `ExchangeOpaqueForJWT`, `RequireUserToken` (`owner`/`admin` check in service) | Create PostgreSQL source and queue initial sync |
| `GET` | `/api/v1/sources` | `ExchangeOpaqueForJWT`, `RequireUserToken` | List tenant data sources (paginated) |
| `GET` | `/api/v1/sources/:id` | `ExchangeOpaqueForJWT`, `RequireUserToken` | Get data source |
| `DELETE` | `/api/v1/sources/:id` | `ExchangeOpaqueForJWT`, `RequireUserToken` (`owner`/`admin` check in service) | Soft-delete data source and its synced documents |
| `POST` | `/api/v1/sources/:id/sync` | `ExchangeOpaqueForJWT`, `RequireUserToken` (`owner`/`admin` check in service) | Enqueue manual sync run |
| `GET` | `/api/v1/sources/:id/runs` | `ExchangeOpaqueForJWT`, `RequireUserToken` | List sync runs for source (paginated) |

---

## Observability

### What is wired

* **OpenTelemetry tracing (`pkg/tracing/tracing.go`):**
  * Initialized at startup in both `cmd/api/main.go` (`retrievion-api`) and `cmd/worker/main.go` (`retrievion-worker`) when `OTEL_ENDPOINT` is non-empty, exporting via OTLP/gRPC and flushing on shutdown. (`cmd/api` strips `http://`/`https://` from `OTEL_ENDPOINT`; `cmd/worker` passes `OTEL_ENDPOINT` as-is.)
  * Spans created for HTTP requests (`middleware.RequestTracing`), embedding HTTP calls (`otelhttp.NewTransport` in `internal/embedding/gemini.go`), LLM calls (`llm.generate`, `llm.stream`, `llm.generate_structured` in `internal/llm/client.go`), ingestion stages (`ingestion.process`, `ingestion.download`, `ingestion.parse`, `ingestion.chunk`, `ingestion.embed`, `ingestion.store_chunks`, `ingestion.activate_version` in `internal/ingestion/pipeline.go`), and source sync (`sources.sync`, `sources.sync_one`, `sources.fetch`, `sources.ingest_snapshot` in `internal/sources/worker.go`).
* **Sentry (`internal/middleware/sentry.go`, `internal/errs/handlers.go`):**
  * Initialized at startup in both `cmd/api/main.go` and `cmd/worker/main.go` when `SENTRY_DSN` is non-empty, and flushed (`2s`) on shutdown.
  * API attaches `sentrygin` middleware and `errs.HandlerError` reports `>= 500` errors to Sentry. Worker reports startup/exit errors via `sentry.CaptureException`.
* **Prometheus `/metrics` (`internal/http/handler.go`, `pkg/metrics/metrics.go`, `internal/llm/telemetry.go`):**
  * `GET /metrics` the endpoint requires the configured bearer token.
  * Add METRICS_TOKEN to the environment variable table
  * `llm.ObserveCall` is wired into `llm.Service.Generate` (once per attempt) and `llm.Service.Stream` (once per stream), recording `llm_requests_total`, `llm_errors_total`, `llm_tokens_input_total`, `llm_tokens_output_total`, `llm_cost_usd_total`, and `llm_latency_seconds`.
  * `evaluation_pass_rate` and `groundedness_score` gauges are updated by `internal/evaluation/runner.go` when `cmd/eval` runs.
  * Metric labels use bounded values (`model`, `provider`, `status`, `error_type`, `outcome`, `strategy`, `dataset_name`); high-cardinality identifiers such as `tenant_id` are not attached to Prometheus labels.
* **Logging (`internal/middleware/logging.go`, `pkg/logger/logger.go`):**
  * API and worker use `zap`; `cmd/eval` uses `log/slog` via `pkg/logger`. `errs.HandlerError`, `tenants.OutboxRelay`, and `auth.OpaqueTokenService` still log through the standard library `log` package.

### What is not wired

* **Remaining unwired Prometheus metrics (`pkg/metrics/metrics.go`, `internal/llm/telemetry.go`):** `llm.Client.GenerateStructured` does not call `llm.ObserveCall`, and `llm.ObserveTTFT` (`llm_ttft_seconds`) has no callers. `retrieval_latency_seconds` and `retrieval_queries_total` are also never recorded.
* **Retrieval spans:** `internal/retrieval/service.go` does not create spans (`tracing.RecordRetrievalSpanAttributes` and `tracing.RecordLLMSpanAttributes` in `pkg/tracing/tracing.go` are unused).
* **Evaluation metrics on API:** `evaluation_pass_rate` and `groundedness_score` are set inside the short-lived `cmd/eval` CLI process, not served from the API's `/metrics` endpoint.
* **Datadog / Grafana config:** `DATADOG_API_KEY` and `GRAFANA_ADMIN_PASSWORD` in `models.ObservabilityConfig` are unused, and Compose does not define Prometheus or Grafana containers.

---

## Testing and CI

* **CI (`.github/workflows/ci.yaml`):** Runs on pushes and pull requests to `master`: `gofmt -l .`, `go vet ./...`, `go test -v ./...`, and `go mod tidy -diff`.
* **Likely CI failure (static finding):** `go.mod` lists `github.com/bytedance/gopkg v0.1.3` as a direct requirement, but no Go file imports it any more (the retrieval logger now uses `zap`), so the `go mod tidy -diff` step is expected to report a diff until `go mod tidy` is run and committed. `go` was not available during the audit, so this was not executed.
* **Unit tests:** Present in `internal/auth`, `internal/connectors/database`, `internal/credentials`, `internal/document`, `internal/errs`, `internal/evaluation`, `internal/ingestion`, `internal/llm`, `internal/middleware`, `internal/notifications`, `internal/storage`, and `internal/tenants` (using fakes, `go-sqlmock`, and `miniredis/v2`). There are no tests for `internal/chat`, `internal/retrieval`, `internal/sources`, `internal/connectors/web`, `internal/embedding`, `internal/citation`, `internal/prompt`, or the HTTP handlers; `internal/connectors/database/postgres_test.go` is an empty stub.
* **Database / RabbitMQ integration tests:**
  * `internal/connectors/database/metadata_integration_test.go` and `read_integration_test.go` run against PostgreSQL when `TEST_DATABASE_URL` is set (skipped otherwise).
  * `internal/ingestion/recovery_postgres_test.go`, `internal/ingestion/store_chunks_postgres_test.go`, and `internal/tenants/repository_outbox_postgres_test.go` run against PostgreSQL when `RETRIEVION_TEST_DATABASE_URL` is set (skipped otherwise).
  * `internal/document/outbox_routing_integration_test.go` and `internal/storage/queue_retry_integration_test.go` (`//go:build integration`) run against RabbitMQ when `RABBITMQ_URL` is set.

---


New findings from this audit:

* **Parser errors are retried as if transient:** `Pipeline.fail` treats only `errs.ErrPermanent` as permanent, but the PDF and DOCX parsers return `ErrDocumentEmpty` (scanned/image-only PDFs, empty DOCX), `ErrDocumentCorrupt`, `ErrUnsupportedFileType`, and `ErrDocumentTooLarge` without that wrapper. Those uploads are retried up to 5 times with 30s–10m backoff before ending in `failed`.
* **`/auth/register` has no input validation:** `models.RegisterRequest` has no `binding` tags and `auth.Service.Register` checks nothing, so an empty email, empty password, or empty name is accepted (only the unique index on `lower(email)` limits it). Email is also stored as typed rather than lower-cased.
* **`RevokeAllUserTokens` swallows errors:** `storage.RedisClient.RevokeAllUserTokens` ignores each `RevokeToken` result (`_ = r.RevokeToken(...)`), so `POST /auth/logout` and refresh-reuse revocation can succeed while some tokens remain valid.
* **`GenerateStructured` temperature is dropped:** `geminiGenerationConfig.Temperature` is tagged `omitempty`, so the intended `Temperature: 0.0` for the faithfulness judge is never sent and scores are generated at the model's default temperature. This makes evaluation results less reproducible.
* **Raw errors in the SSE `error` event:** `chat.Handler.StreamChat` writes `err.Error()` to the client. Wrapped provider, database, and embedding errors can reach the client, unlike `errs.HandlerError`, which masks all `>= 500` messages. Because headers are already sent, the HTTP status is `200` regardless.
* **Failed chats leave orphan user messages:** `chat.Service.respond` persists the user message before retrieval and generation and never rolls it back, so a failed or cancelled turn leaves an unanswered user message that appears in later history.
* **`StorageURL` is not a usable link:** `document.Service` fills `StorageURL` from `B2.GetURL`, which returns an unsigned `<endpoint>/<bucket>/<key>` URL. That does not work for a private bucket and exposes tenant and document IDs in the key to every tenant member. `PresignGetURL` exists in `pkg/objectstorage` but is not used by any route.
* **Service tokens cannot call anything:** `/api/v1` is wrapped in `RequireUserToken`, so `stok_` tokens (scope `rag:retrieve`) are rejected on every route.
* **Internal JWT is minted but never verified:** the phantom middleware signs a JWT per request that no code consumes, and `auth.Service.ParseToken` with `JWT_SECRET` is dead code. Either verify the JWT downstream or stop minting it.
* **No request throttling on auth or uploads:** there is no rate limiting or lockout on `/auth/login`, `/auth/register`, or `/auth/service/token`, and the upload route applies no `http.MaxBytesReader`, so the 50 MiB limit is checked after Gin has already parsed the multipart body.
* **Client IP can be spoofed:** `gin.Engine.SetTrustedProxies` is never called, so `c.ClientIP()` trusts `X-Forwarded-For` from any peer. That value is stored with tokens at login and refresh. `X-Request-ID` from clients is also logged unvalidated.
* **Ingestion consumer has no prefetch limit:** `RabbitMQQueue.Consume` does not call `Qos`, so one worker pulls an unbounded backlog of ingestion messages and processes them serially, and extra worker replicas get little of the work.
* **Invitation outbox never dead-letters:** `tenants.OutboxRelay` retries a failing `outbox_messages` row forever (backoff capped at 256s) with no attempt limit or dead-letter marker.
* **`go mod tidy -diff` is expected to fail in CI:** `github.com/bytedance/gopkg` is still a direct requirement in `go.mod` with no importing code (see Testing and CI).

Smaller issues and repository hygiene:

* `errs.ErrNotHTML` is defined and mapped to `422` but never returned; `web.Fetcher.Fetch` returns an unclassified `not an html page` error instead.
* The web connector's SSRF blocklist omits the documentation ranges (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32`) that the database connector blocks.
* `POST /auth/refresh` returns the token pair outside the standard response envelope and maps every failure, including Redis outages, to `401`.
* `InviteUsers` does not reject addresses that already belong to a tenant member (acceptance is then a silent no-op via `ON CONFLICT DO NOTHING`).
* `llm.Service.Generate` logs `"llm generate succeeded"` with no fields (a placeholder comment sits where the fields should be).
* `Dockerfile` hard-codes `GOARCH=amd64`, and `deployments/docker-compose.yaml` uses the unpinned `jaegertracing/jaeger:latest`.
* `env.example` has duplicate keys (`RERANKER_PROVIDER`, `RABBITMQ_URL`), unused keys (`RERANKER_API_KEY`, `LLM_API_KEY`, `JWT_SECRET`), a stale bucket name (`rentivox-storage`), a wrong host-run Postgres port (`5436`), and no trailing newline.
* Empty or stub files: `internal/middleware/recovery.go`, `internal/connectors/database/config.go`, `internal/connectors/database/postgres_test.go`, and the `cmd/migrate/` directory.
* `TODO.md` is a stale planning note (it still says some files were not read and plans work that already exists, such as the accept endpoint and CI), and `context.md` is a 95 KB working-notes file. Consider removing both or moving them out of the repository root.

---

## Roadmap

Based on the open issues above, ordered by priority:

1. **Security and credentials:** rotate any key found in `deployments/.env` if it was ever committed or shared; add input validation to `/auth/register` (email format, password length, name); make `RevokeAllUserTokens` return or aggregate errors; add rate limiting/lockout on auth routes, a `MaxBytesReader` on uploads, and `SetTrustedProxies`; put `/metrics` behind auth or a private listener.
2. **Ingestion correctness:** route `MarkJobProcessing` failures through `Pipeline.fail` (or requeue them) and treat `ErrDocumentEmpty`, `ErrDocumentCorrupt`, `ErrUnsupportedFileType`, and `ErrDocumentTooLarge` as permanent; set `Qos` in `RabbitMQQueue.Consume`; make duplicate detection atomic (unique index) and ignore failed versions.
3. **LLM request fidelity:** pass `prompt.Builder`'s `MaxTokens`/`Temperature` through `llm.Service.Stream`; remove `omitempty` from `Temperature` (use a pointer) so `GenerateStructured` really runs at `0.0`; stop sending raw errors in the SSE `error` event; delete or roll back the user message when a chat turn fails.
4. **Authorization model:** enforce role-based permissions on `/api/v1/documents` (for example, restrict uploads/deletes to non-`viewer` roles via `middleware.RequireRoles` or service checks), decide whether retrieval should honor per-user access (`userID` is currently unused), and either allow service tokens on specific routes or drop `stok_` issuance.
5. **Auth cleanup:** verify the internal JWT downstream or stop minting it, and remove `ParseToken`/`JWT_SECRET`; replace `GetURL` with presigned URLs (`PresignGetURL`) or stop returning `StorageURL`.
6. **Observability:** wire `llm.ObserveCall` into `GenerateStructured`, `llm.ObserveTTFT`, `retrieval_latency_seconds`, `retrieval_queries_total`, and retrieval spans; move the remaining stdlib `log` calls to `zap`.
7. **Reliability:** add an attempt limit and dead-letter handling to the invitation outbox relay.
8. **CI and setup friction:** run `go mod tidy` and commit it so the `go mod tidy -diff` step passes; add tests for `internal/chat`, `internal/retrieval`, `internal/sources`, and the web connector; add automated evaluation gating (`cmd/eval --min-pass-rate`) to CI; clean up `env.example` (duplicates, unused keys, missing variables, port), pin the Jaeger image, and remove or archive `TODO.md` and `context.md`.