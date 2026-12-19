# cpa-session-archive

A fail-open, content-addressed session archive plugin for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI).

It captures original requests and complete streaming/non-streaming responses through CPA's native plugin lifecycle, groups them by session, and stores a compact training-data archive in SQLite WAL.

See [Stable session snapshot export](docs/stable-session-snapshots.md) for the
incremental migration protocol, WAL limits, and safe full-migration runbook.

## Why

Codex and other agent clients resend large instructions, tool schemas, conversation context and attachments. Naively storing every request duplicates the same image, audio, video or prompt fragments many times and can grow to tens of gigabytes quickly.

This project uses structural content-addressed storage:

- Large UTF-8 strings are stored once by SHA-256.
- data:*;base64 attachments are decoded and stored once as their original binary bytes.
- Large JSON subtrees are stored once and referenced from compact manifests.
- Exact duplicate payloads reuse the same manifest blob.
- encrypted_content and internal passthrough metadata are discarded because they are not useful training text.
- Upstream translated requests are disabled by default because they usually duplicate the original request.
- Blobs are gzip-compressed; records contain only hashes and minimal searchable metadata.
- Successful Responses API SSE streams retain the authoritative
  `response.completed` event instead of duplicating created, delta and
  in-progress state. Incomplete and failed streams remain intact for diagnosis.

Exports transparently rehydrate the JSON structure, including repeated references to one attachment blob.

## Architecture

    CPA lifecycle completion -> local SQLite outbox -> HTTP -> collector SQLite WAL + CAS blobs

The native plugin uses CPA plugin schema 5. Request hooks capture the original
and optional upstream request once; streaming callbacks capture only each new
response chunk. CPA does not resend complete request bodies or chunk history on
every payload chunk. Use a CPA host that supports plugin schema 5 or newer.

The completion callback commits the captured record to the local outbox.
Delivery resumes from the outbox after a plugin restart. The sender retries
until it receives HTTP 204 with `X-CPA-Archive-Commit: sqlite-v1`. The collector
returns that confirmation after its SQLite transaction commits and handles repeat
delivery by request ID. An older collector's HTTP 202 leaves the record pending.

Deploy the updated collector before the updated plugin. Older plugins can
accept the updated collector's HTTP 204. Give each proxy instance its own
outbox file on a persistent local volume writable by the proxy user. The
default path is `cpa-session-archive/spool.sqlite` under the proxy user's OS
config directory. Keep the collector on a private network.

The outbox limit applies to pending record bytes. Allow additional disk space
for SQLite pages and its journal. If the outbox is full or writing to it
fails, the plugin reports the request ID and capture error. The proxy continues
serving traffic. A crash before the completion callback commits can still lose
an exchange, including an in-progress stream. Drain pending records before
changing the collector endpoint or moving the outbox. Changes to endpoint,
outbox path, or size limit require restarting the plugin.

## Build

The protected `main` branch runs the complete Go, race, TypeScript, browser,
native-binary, and container gates once. The exact `v0.8.12` tag may publish
only after GitHub verifies that the same 40-character commit has a successful
`main` CI run. The release workflow then publishes one GHCR tag containing
that complete commit SHA, verifies the returned digest, native SBOM and SLSA
provenance, confirms anonymous digest access, and records the immutable image
reference in `release-manifest.json`. It never publishes `latest`, `main`, or a
version image tag.

The GitHub Release contains the native plugin (`.so` and generated `.h`), the
collector, identity migrator, online backup tool, checksums, image digest, and
attestation evidence. See [v0.8.12 release contract](docs/release-v0.8.12.md).
Local and cluster nodes must consume the recorded `ghcr.io/...@sha256:...`
reference and never build a deployment image themselves.

The image contains `/plugin/cpa-session-archive.so`,
`/plugin/cpa-key-auth-policy.so` (see
[Auth files per inbound API key](#auth-files-per-inbound-api-key)), the
collector, `cpa-session-identity-migrate`, and `cpa-session-archive-backup`.

## CPA configuration

~~~yaml
plugins:
  enabled: true
  dir: /root/.cli-proxy-api/plugins
  configs:
    cpa-session-archive:
      enabled: true
      endpoint: http://cpa-session-collector:8080
      spool_path: /archive-spool/spool.sqlite
      spool_max_bytes: 1073741824
      max_body_bytes: 67108864
      timeout: 30s
      store_upstream_request: false
~~~

## Collector

~~~bash
ARCHIVE_DB=/data/archive.sqlite STORE_UPSTREAM_REQUEST=false cpa-session-collector
~~~

Endpoints:

- GET /healthz
- GET /readyz
- POST /ingest (HTTP 204 and commit header after a durable insert or duplicate delivery)
- POST /ingest/usage (same commit protocol, for provider usage events)
- GET /v1/usage/hourly?hours=24
- GET /v1/stats
- GET /v1/facets
- GET /v1/identity-mappings
- PUT /v1/identity-mappings
- GET /v1/sessions?limit=100
- GET /v1/sessions/{session-id}
- GET /v1/requests/{request-id}
- GET /v1/request-view?id={request-id}
- GET /v1/turns?session_id={session-id}&order=asc|desc
- GET /v1/turns?session_id={session-id}&turn_id={turn-id}&limit=20&offset=0
- GET /v1/turn-text?session_id={session-id}&turn_id={turn-id}
- GET /v1/request-context?id={request-id}&before=0&limit=16
- GET /v1/sessions/{session-id}/export
- GET /v1/export-tickets?scope=session|all&format=archive|sft&session_id={session-id} (management proxy only)
- GET /archive-api/v1/exports/{ticket}
- POST /v1/maintenance/gc

### Hourly token usage

Both plugin pages reuse the authenticated management panel session, including
Key Access policy saves. The panel bridge permits only each plugin's declared
read operations and the Key Access policy write; it never sends the management
key into the iframe. Opening a plugin directly still supports manual sign-in.

The pages display complete currently configured inbound API keys by reading
`/v8/management/config/access/api-keys` and matching their SHA-256 IDs in page
memory. These values are not written to plugin policy, browser storage, archive
payloads, or usage events. Historical keys no longer in configuration cannot be
recovered from their hashes and retain an ID or alias fallback.

The archive page shows one row per UTC hour and inbound API key, summed across
all provider accounts and proxies. The table is expanded by default. Select an
API key to filter both the rows and the total counters; refreshing preserves the
selection while that key remains in the reporting window. Configured key aliases
are shown instead of fingerprints, with the full ID in the tooltip. Captions
configured in Key Access take precedence over archive aliases in the table and
filter. Fingerprints are not appended to captions. Unnamed keys retain a short
ID fallback.

Use the existing CLIProxyAPI management key with
`GET /v0/management/plugins/cpa-session-archive/usage/hourly?hours=24`.
Add `auth_index=<index>` to select one upstream credential, `model=<name>` for one
model, `instance=<id>` to select one proxy, or `format=csv` to export the report.
Use `end=2026-11-30T15:00:00Z` for a historical reporting window ending at that
hour (exclusive). Match the index to the provider account in CLIProxyAPI Auth
Files. An empty index means CPA did not provide a usable credential index.

Token events go to `ARCHIVE_USAGE_DB` (defaults to `usage.sqlite` beside the
archive). Collectors on the same host can share this SQLite file on a local
filesystem. For a shared report, set a distinct `ARCHIVE_USAGE_INSTANCE` per
collector and confirm that the same provider and credential index identify
the same account across instances.

The plugin writes usage events to a separate disk outbox at `<spool_path>.usage`
(up to 64 MiB or the configured archive limit if lower) and deduplicates
delivery by execution ID. Older plugin versions open only the session outbox.
Reports group provider-reported values by
UTC hour at execution start, provider, and credential. Each execution attempt
contributes once, so failovers can produce multiple attempts for one client
request. Cached, reasoning, and total tokens are reported independently to
avoid summing overlapping counters. A separate count records attempts without
nonzero usage. Collection starts when the updated plugin loads.

Upgrade the collector image before reloading the native plugin. A collector
without the new ingest endpoint cannot acknowledge the new event type.

#### Usage by inbound API key

The plugin also records which inbound CLIProxyAPI API key made each request.
It keeps only `client_key_id`, the lowercase SHA-256 hex digest of the key (the
same value the session archive shows as the native `key_id`). The key itself
never reaches the outbox, the collector database, logs, or reports. To find
the ID of a key you hold, run `printf %s "$KEY" | sha256sum`.

Choose the report rows with `group_by`:

- `account` (default): UTC hour, `provider`, `auth_index`, as before.
- `client_key`: UTC hour and `client_key_id`, across all provider accounts.
- `account_client`: UTC hour, `provider`, `auth_index` and `client_key_id`.

Add `client_key_id=<id>` to select one key with any grouping. JSON rows and CSV
columns contain only the dimensions of the chosen grouping. Events with the same
key from every instance sharing the usage database are summed; add
`instance=<id>` to see one proxy. Events recorded before this version, or for
requests CPA did not authenticate with a key, have an empty `client_key_id`.
The collector adds the column to an existing `usage.sqlite` on startup and
keeps all earlier events. Upgrade the collector before the plugin: an older
collector accepts events from the new plugin but drops their key ID.

With `client_key` and `account_client`, each row also carries
`client_key_alias` and `principal_id` (JSON fields and CSV columns after
`client_key_id`). They come from the archive's identity mappings, so a key gets
a name once you map its ID; unmapped keys keep both values empty. A mapping
without an alias takes the alias of another key of the same principal, so a
rotated key keeps its name. The default `account` report is unchanged. To name
a key, map its ID (plain hex or `sha256:<hex>`) to a principal of your choice
through the management API:

~~~bash
curl -X PUT -H "Authorization: Bearer $MANAGEMENT_KEY"   "$CPA/v0/management/plugins/cpa-session-archive/identity-mappings"   -d '{"mappings":[{"credential_hash":"<client_key_id>","principal_id":"billing","alias":"Billing bot"}]}'
~~~

`principal_id` is required; any stable name works. The same mapping also
attributes the key's archived sessions to that principal (see below). The
session archive page shows the alias in the API key column of the hourly
breakdown, falls back to the CPA key alias, and otherwise shows the first 12
characters of the ID.

## Stable caller identity and key rotation

New CPA key-permission builds attach both a stable `principal_id` and the
credential-version SHA-256 fingerprint to each archived request. Search,
session summaries, turn views, and both JSONL export formats expose those
fields. The original `key_id` remains unchanged as a raw audit field.

Rotating a plaintext CPA key therefore does not split the caller's archive:
the new fingerprint is mapped to the same principal, while old fingerprints
remain searchable. Legacy hash-only records can be backfilled without
rewriting request/response payloads or content-addressed blobs:

~~~bash
cpa-session-identity-migrate \
  -db /data/archive.sqlite \
  -file /path/to/cpa-key-access-policy-state.json
~~~

The same mapping envelope can be sent to `PUT /v1/identity-mappings`.
Backfill updates only relational projections and facet indexes; CAS hashes and
lossless payload bytes remain unchanged. Unmapped historical `key_id` strings
are not guessed to be credential hashes.

The historical attribution normalizer is now TypeScript and runs on the pinned
Node.js 24 toolchain:

~~~bash
pnpm exec tsx scripts/migrate_attribution.ts \
  --database /data/archive.sqlite \
  --kind archive \
  --key-map '{}' \
  --model-map '@model-map.json'
~~~

For archive databases, this tool only corrects model projections and rejects a
non-empty key map. Raw `key_id` values are immutable audit data; credential
rotation and stable ownership must use `cpa-session-identity-migrate`. The
`cpamp` mode retains the legacy usage-event key/model correction path. Both
modes create an online SQLite backup unless an explicit existing external
snapshot reference is supplied. Repository automation and test scripts use
TypeScript only; Go remains the product implementation language.

## Auth files per inbound API key

`cpa-key-auth-policy` is a second, independent native plugin built from this
repository (`./cmd/cpa-key-auth-policy`). It decides which provider auth files
(upstream credentials) each inbound CPA API key may use: requests made with
key A are served only by the auth files selected for A. It does not depend on
the archive plugin or the collector.

### How it works

The plugin is a CPA scheduler plugin. Before CPA picks an auth file for a
request, it offers the plugin every available candidate of all priority tiers
(`scheduler_across_priorities`). The plugin removes the candidates the key may
not use (`exclude_candidates`); CPA then picks among the rest with its own
strategy (round-robin, fill-first, session affinity, weights and priorities
unchanged). Every retry after a failed attempt goes through the plugin again,
so failover stays inside the allowlist:

- If the allowed auth files are cooling down, the request gets CPA's usual
  cooldown error; if none is available at all, it gets `auth_not_found`
  ("no auth available"). It never moves to an auth file outside the list.
- A key whose allowlist is empty, or a key without a rule while the default is
  "deny", is rejected with `auth_unavailable` and a reason naming the first 12
  characters of its `client_key_id`.
- A key without a rule follows the default: "allow" (all auth files, the
  default, so installing the plugin changes nothing) or "deny".

Keys are identified by `client_key_id`, the lowercase SHA-256 hex digest of
the key, the same value as in the hourly usage report. The plugin hashes the
key from `Authorization: Bearer`, `X-Goog-Api-Key` or `X-Api-Key` in that
order and uses CPA's `caller_scope` metadata to pick the header CPA actually
accepted. Raw keys are never stored, logged or returned. A key sent only as a
query parameter (`?key=`) cannot be identified and follows the default.

A rule names auth files by their CPA ID (the auth file name shown in Auth
Files) or by `auth_index`. The plugin reads the list of auth files through
CPA's `host.auth.list` callback; only display fields (ID, `auth_index`, name,
provider, label, email, note, status) are copied.

### Requirements and caveats

- CLIProxyAPI v8.0.71 or later (scheduler `exclude_candidates`). With other
  scheduler plugins, use v8.1.1 or later and give this plugin a larger
  `priority` than theirs (CPA calls larger values first): a scheduler that
  picks an auth file itself before this plugin runs bypasses the allowlist.
- If CPA disables the plugin (for example after a crash), keys are no longer
  restricted. Check the plugin status after upgrades.
- Any active scheduler plugin turns off CPA's inspection of unavailable
  session-affinity bindings (the `rebind-never` path).

### Configuration

~~~yaml
plugins:
  enabled: true
  dir: /root/.cli-proxy-api/plugins
  configs:
    cpa-key-auth-policy:
      enabled: true
      priority: 100 # run before other scheduler plugins
      # Defaults to cpa-key-auth-policy/policy.json under the CPA user's
      # config directory. Use a persistent volume.
      state_path: /data/cpa-key-auth-policy.json
~~~

Copy `/plugin/cpa-key-auth-policy.so` from the image (or build it with
`go build -tags cshared -buildmode=c-shared`) into the plugin directory. Each
CPA instance keeps its own state file; use Export and Import on the page to
copy rules between instances (auth file IDs must match there).

### Editing the rules

The plugin adds a "Доступ ключей" (key access) page to the CPA management
panel. The left column lists keys that have a rule, keys the plugin has seen in
requests since it started, and keys named in CPA's key aliases or in the
archive's identity mappings. For the selected key you choose "follow the
default", "no restriction" or "only the selected auth files" and tick auth
files, grouped by provider with their current status. The page warns when a
restricted key has no working allowed auth file, lists auth files that are in
a rule but missing in CPA, and asks for confirmation before switching the
default to "deny". To add a key, paste the key itself (it is hashed in the
browser; only the digest is sent) or its `client_key_id`.

Management API (management key required):

- `GET /v0/management/plugins/cpa-key-auth-policy/state` returns the policy,
  the auth files, and the keys seen since the plugin started.
- `PUT /v0/management/plugins/cpa-key-auth-policy/policy` replaces the policy.
  Send the `revision` you read; a stale revision gets HTTP 409.

~~~bash
curl -X PUT -H "Authorization: Bearer $MANAGEMENT_KEY" \
  "$CPA/v0/management/plugins/cpa-key-auth-policy/policy" \
  -d '{"revision":0,"default":"allow","keys":[
        {"client_key_id":"<sha256 of key A>","label":"App A","mode":"only",
         "auths":["codex-main.json","7c21a9e04f3b8d16"]}]}'
~~~

`mode` is `default`, `all` or `only`; `auths` is used only with `only`. The
state file is written atomically with mode 0600.

## Management UI and faceted search

With CPA management API support enabled, CPA-Manager-Plus shows separate **Session archive** (`/index.html`) and **Token usage** (`/usage.html`) plugin menu entries. Both resources use the same embedded application with distinct hash routes (`#/sessions` and `#/usage`). The archive has independent period and API-key selectors. They filter requests on the collector before the session limit is applied; opening a filtered session lists only the matching requests, with their request/response previews and full detail links. The period is based on request start time in a half-open UTC interval; key matching uses credential hashes and historical key facets. Whole-session exports continue to export the complete session. Token usage selectors only affect the hourly report.

The session archive page provides storage statistics, dynamic facet selectors and routed session, turn, request, tool-call, and raw-diagnostic views. A session first shows only each user command and the corresponding final/latest natural-language response. Expanding a turn reveals intermediate assistant explanations, compaction points, and compact tool summaries; opening a tool summary is the third level that materializes its complete arguments and result. Both the turn index and long internal-request sequences are paginated. System instructions, raw diagnostics, tool bodies, and long fields are materialized only after a click, so a large coding session does not freeze the page.

Turn detail initially reads only the narrow `turn_records` projection. When a
user asks for the complete original command, `/v1/turn-text` starts one
background CAS rehydration job and returns `202 building`; the UI polls until
the compressed per-turn cache is ready. This keeps the initial detail route
responsive even when a stateless request contains thousands of repeated
conversation items or large attachment references.

Responses clients commonly resend the complete conversation in every stateless request. The archive retains those lossless protocol records, while the human timeline compares each request with its predecessor and renders only newly added messages, tool results, and assistant output. Codex records are reconstructed with their durable `turn.id`; Kimi K3, Kimi K2.7, and historical clients without a turn identifier use consecutive normalized user-command runs. Compaction, retries, and tool-result continuations remain inside the same visible turn. A compaction is therefore an inline process marker, never a new session card. Background/system threads remain identifiable through the `thread.source` facet.

Session and whole-database downloads first obtain a random ticket through the authenticated management API, then stream newline-delimited JSON directly from the collector-only download path with a server-controlled `.jsonl` filename. A ticket remains reusable for 30 minutes, allowing the visible fallback link to work after an embedded browser or download manager has already probed it. `HEAD` checks return the download headers without scanning or materializing the database. Two formats are deliberately separate:

- `archive` is the lossless normalized record stream. Request and response payloads remain structured JSON values instead of Base64 fields.
- `sft` emits one deduplicated conversational sample per durable session in the broadly compatible `{"messages": [...], "tools": [...]}` shape used by OpenAI SFT and Hugging Face TRL. Function calls and tool results are preserved; inline media is replaced by a media type plus SHA-256 reference rather than copied into the training file. Preference/DPO data is not fabricated because the archive has no chosen/rejected labels.

Format references: [OpenAI supervised fine-tuning](https://developers.openai.com/api/docs/guides/supervised-fine-tuning) and [Hugging Face TRL dataset formats](https://huggingface.co/docs/trl/dataset_formats).

Neither CPA's plugin ABI nor the browser buffers an export. The embedded HTML/CSS/JavaScript source follows the host panel language and includes complete Simplified Chinese and English translations. The current CPA resource ABI exposes only one static host-menu label, so the registered sidebar label is Chinese (`会话归档`) while the embedded page itself switches languages dynamically.

Codex Desktop grouping uses the durable thread/session identity. Transient `execution_session_id` values remain searchable diagnostic facets but no longer split retries, remote executions, or compaction attempts into separate visible sessions. At startup, the collector repairs older projections transactionally; archived CAS payloads are not rewritten.

The turn browser reads a narrow `turn_records` projection rather than the
historical wide record table. Existing databases are backfilled before
`/readyz` reports ready, newest sessions first, in small transactions. Until
one session is complete the API safely falls back to its original record query;
ingestion and `/healthz` remain available during the index build.

Facets are intentionally client-agnostic. The collector indexes metadata when present for:

- project and workspace name/path;
- Git remote or repository;
- client tool and originator;
- session, conversation, thread, turn and window identifiers plus user/system thread source;
- requested and resolved model;
- CPA key identifier, source format, request kind, stream mode, status and outcome;
- safe project/session/workspace headers and generic request metadata.

Multiple selected facets are combined with AND semantics. Values inside the same metadata dimension are normalized and deduplicated. Authorization, cookies and arbitrary raw headers are never indexed. Existing records remain readable after an upgrade; rich facets are populated for newly archived requests because older records may not contain the original transport metadata.

The same data is available through `GET /v1/facets` and arbitrary facet query parameters on `GET /v1/sessions`, for example:

~~~text
/v1/sessions?project.name=my-repo&client=codex&model.requested=gpt-5.6-sol
~~~

The collector migrates the v0.1 inline-gzip schema online. Old payload columns are nulled after their CAS manifests are committed. SQLite can reuse freed pages without an immediate blocking VACUUM.

New requests store top-level `messages` and `input` arrays of at least 16 items
as content-addressed blocks. Repeated blocks are shared across requests, and
the collector reconstructs the original normalized JSON when reading them.

The collector batches CAS reads in stable snapshot exports and reuses decoded
blobs within each batch. Session pages cache turn summaries in bounded memory
after the first read. New requests, projection updates, and alias changes
invalidate the affected cached pages.

To reclaim disk space in an existing CAS archive, use the backup utility from
the same release as the collector:

```bash
cpa-session-archive-backup --source /data/archive.sqlite \
  --destination /backup/archive-repacked.sqlite --repack-history --timeout 2h
```

The command takes a consistent SQLite backup including committed WAL data. It
repacks original and stored upstream requests in the private copy, checks that
each rewritten request restores identically, removes unreferenced blobs and
vacuums the copy. It preserves ingest fences and checks SQLite integrity before
publishing the new file. The result includes record and session counts, final
size, file SHA-256, and repack counts. Allow space for the clone and temporary
SQLite files. Legacy inline-gzip rows are preserved by this command.

To use the result as the new archive, stop collector writes before taking the
final copy and start a collector from this release or newer against the repacked
file. Keep the original file for rollback. Older collectors cannot expand
history blocks, and writes committed after the backup snapshot are absent from
the copy.

## Interaction contract and E2E test tree

The following tree is the product contract for every expected user-visible
interaction. Similar facet dimensions are grouped because the same selector
behavior applies to every facet value.

~~~text
Session archive / 会话归档
├── Host integration and locale
│   ├── Open from the CPA-Manager-Plus "会话归档" plugin menu
│   ├── Follow the host zh-CN / en language without a reload
│   ├── Render timestamps in the browser's locale and timezone
│   └── Resolve a caller-key hash to its CPA alias when an alias exists
├── Overview
│   ├── Show actual archive storage used, session count, and record count
│   ├── Select archive or SFT format and export the complete database
│   └── Expose a reusable server-streamed .jsonl download link
├── Collapsible faceted-search sidebar
│   ├── Collapse or expand the entire sidebar
│   ├── Search facet dimension names
│   ├── Collapse or expand a facet group
│   ├── Select one value in any available dimension
│   │   ├── project / workspace / path / Git repository
│   │   ├── client / originator / SDK / runtime / operating system
│   │   ├── session / conversation / thread / turn / window
│   │   ├── requested/resolved model / provider / request kind / stream
│   │   ├── tool / input / content / message role
│   │   └── caller key / upstream credential / outcome / HTTP status
│   ├── Review active filters and their count
│   ├── Set the result limit and apply the selected facets
│   └── Reset every facet and restore the unfiltered list
├── Session list
│   ├── Show a useful title/first-user-command preview, never a UUID as title
│   ├── Show project, source badges, caller-key alias, model, requests, last use
│   └── Click a row to open its routed Session page
├── Session page
│   ├── Return to the session list
│   ├── Switch newest-first / oldest-first
│   ├── Select archive or SFT and download the complete Session
│   ├── Show one card per durable user turn
│   │   ├── Preview the user command and final/latest natural-language reply
│   │   ├── Keep retries, compactions, prewarms, and tool continuations together
│   │   └── Click the card to open its routed Turn page
│   └── Navigate first / previous / page number / next / last
├── Turn page
│   ├── Return to the parent Session
│   ├── Show caller-key alias, model, and localized activity time
│   ├── Preview long user/final text and expand each to its complete content
│   ├── Expand an intermediate process step
│   │   ├── Read intermediate natural-language assistant messages
│   │   ├── See compaction as an inline marker
│   │   ├── Open a summarized tool call in its routed detail page
│   │   └── Open the request-level diagnostic page
│   └── Paginate large internal-request sequences
├── Request page
│   ├── Return to its Turn (or directly to Session for legacy records)
│   ├── Show history/tool-definition counts without materializing their bodies
│   ├── Open complete system instructions on demand
│   ├── Expand long readable user/assistant text
│   ├── Open each tool call/result
│   ├── Expand normalized metadata (not an undifferentiated JSON wall)
│   └── Open original request, translated request, or response diagnostics
├── Tool-call page
│   ├── Return to the parent Request
│   ├── Show complete arguments and complete result
│   ├── Look across nearby records when a result arrived in a continuation
│   └── Lazily expand exceptionally large bodies
├── Raw-diagnostic/system-instruction page
│   ├── Return to the parent Request
│   ├── Pretty-print JSON where possible
│   ├── Copy the complete body
│   └── Lazily expand content beyond the safe initial render limit
└── Export and performance invariants
    ├── Never buffer a Session or full-database export in browser memory
    ├── Preserve messages, tools, calls/results, and CAS media references
    ├── Keep list APIs on compact projections; rehydrate full text only in detail
    ├── Keep original request/response and tool bodies lazy
    ├── Use stable deep links and browser back/forward navigation at every level
    └── Never duplicate secrets, media bytes, or long user text just for the UI
~~~

The Playwright suite in `e2e/` serves the real embedded management page against
a mocked management API. Its fixtures deliberately include a long ambient
suggestion command, a 17,730-character system instruction, a long assistant
answer, a long tool result, rich facets, a key alias, and a streamed JSONL
ticket. The tests assert the important boundary: previews may be truncated for
performance, but every detail route must provide an explicit path to the
complete content.

Run the browser contract locally:

~~~bash
pnpm install
pnpm exec playwright install chromium
pnpm test:e2e
~~~

GitHub Actions runs the same suite with a mocked backend before building the
plugin, collector, or container image. No production credentials or archived
content are used by the tests.

## Storage backend

SQLite WAL on a persistent volume is intentional for the authoritative archive:
there is one asynchronous writer, while payload bodies are large immutable CAS
objects. Putting those bodies in an HA PostgreSQL cluster would replicate them
through WAL, replicas and backups without improving this write path. Small
`session_summaries` and `session_facets` projections keep the management UI fast
without scanning payload pages.

For a much larger multi-writer installation, PostgreSQL is a reasonable home for
searchable metadata and CAS hashes. Large binary/text blobs should still live in
content-addressed object or volume storage rather than ordinary replicated rows.
Maintenance projections and historical normalization are resumable and retry
transient SQLite lock contention in the background. SQLite free pages are reused automatically; a large database file after a
migration does not by itself mean that the same amount of live data remains.

## Privacy

Authorization headers and raw API keys are never archived. Request/response bodies can still contain user-provided secrets or personal data; protect the database and export endpoints accordingly. No Ingress is included.

## License

Apache-2.0.
