# Investigation console

Phase 3 already returns authoritative mutation stages, evidence availability, typed graph edges, and chronological nodes. The Phase 4 audit verified real successful and rejected runs over HTTP. The existing API lists bbolt run IDs with cursor pagination and returns bounded snapshots. It has no authentication, lightweight dashboard summary, or update stream.

1. Define TypeScript contracts and same-origin read integration.
2. Add a dashboard with bounded incident summaries and page-scoped filtering and metrics.
3. Render source-backed graph relationships with typed edges, navigation, and a bounded viewport.
4. Synchronize timeline, evidence, and explanations through shared URL selection.
5. Poll the existing snapshot model for late data. Protect the console API with an expiring server-side session and serve the UI from the same origin.
6. Verify synthetic outcomes, the live Compose stack, browser interactions, and CI.

React, TypeScript and Vite provide the frontend foundation. SVG renders the interactive graph and CSS renders duration values without a graph or chart runtime dependency. The existing reconstruction and ingestion paths remain the sources of truth.

## Implemented read and rendering model

The dashboard loads eight bbolt run IDs at a time and requests at most two summaries concurrently. The total counts up to 20,000 run IDs and returns a lower bound beyond that point. Outcome metrics, date filters, and sort order cover only the current page. The global run ID input opens any known incident directly. Active or unresolved means the backend has no confirmed terminal outcome. The API records no operator activity.

The workspace shows actual API nodes and edges. Wait traversals reverse the stored blocked-operation direction when displaying consequences. Correlation and generic span links are visible but excluded from causal chain traversal. The graph renders up to 120 nodes and 320 edges. Selecting a timeline node brings it into the render window. The timeline and evidence list render up to 50 rows per page, and mutation cards show eight attempts per page. UTC event time and bbolt sequence are explicit. Phase 3 provides no observed time. Partial results and missing references remain visible.

Open investigations poll every six seconds after a request finishes. Dashboard summaries refresh every twenty seconds. Hidden pages skip polling and can refresh on demand. Conditional incident reads keep unchanged responses at HTTP 304. The API still reconstructs the snapshot to calculate its ETag. Mutations remain authoritative only when backed by bbolt stages. Refresh executes no tools and changes no business state.

## Configuration and security

| Variable | Purpose |
| --- | --- |
| `CAUSALATCH_CONSOLE_PASSWORD` | Required operator passphrase of 16 to 512 bytes. Inject it from the server environment. |
| `CAUSALATCH_CONSOLE_ORIGIN` | Exact browser origin. Compose defaults to `http://127.0.0.1:8090`. Shared origins require HTTPS. |
| `CAUSALATCH_CONSOLE_UID`, `CAUSALATCH_CONSOLE_GID` | Optional container identity. Set these to the bbolt file owner on Linux. Defaults are 65532. |
| `CLICKHOUSE_URL`, `CLICKHOUSE_USER`, `CLICKHOUSE_PASSWORD` | Server-side connection settings. Compose supplies the local endpoint. |
| `CAUSALATCH_DEMO_MANIFEST`, `CAUSALATCH_DEMO_DB` | Explicit synthetic fixture output and bbolt path. Compose reads `data/causalatch.db`. |
| `CAUSALATCH_BROWSER_CHANNEL`, `CAUSALATCH_GO` | Optional Playwright browser channel and Go executable for local tests. |

A successful login creates a cryptographically random session token stored as a digest on the server. Cookies are host-only, HttpOnly and SameSite Strict, with Secure enabled for HTTPS and an eight-hour lifetime. Login and logout require the exact configured Origin. The server limits failed attempts and concurrent investigation requests. A restart revokes all sessions. The browser receives no database credentials and uses a same-origin API, with no cross-origin API grants.

This is a single-operator access boundary with a shared passphrase. It has no SSO, per-user roles, or distributed session store. Put shared deployments behind TLS and restrict access to ClickHouse and the Collector. The developer Compose ports are loopback-only. The Phase 3 CLI-only listener remains available on loopback for local API testing. Use the authenticated console entry point for operator access.

The console opens bbolt in read-only mode. Seed the synthetic store before opening live pages. For a shared deployment, keep readers and writers on one OS with compatible bbolt file locking. Windows-to-Linux Docker Desktop bind mounts are intended for closed demo snapshots, and simultaneous cross-OS writes are unsupported. The telemetry store remains independent, so delayed ClickHouse delivery can update a closed demonstration snapshot.

## Local browser measurements

Measured in headless Chrome on Windows at 1440 × 960. Playwright supplied synthetic span and parent-edge payloads to isolate rendering from database and network latency. Graph ready includes page navigation and selecting the telemetry source. Timeline switch measures changing tabs until its rows are visible. Heap is JavaScript heap after a requested collection, rather than total browser process memory.

| Spans | Graph ready | Timeline switch | JavaScript heap | JSON bytes |
| ---: | ---: | ---: | ---: | ---: |
| 1,000 | 291 ms | 64 ms | 3,454,556 bytes | 458,044 |
| 10,000 | 443 ms | 80 ms | 8,205,356 bytes | 4,580,044 |

The graph assertion counts 120 interactive nodes and the timeline assertion counts 50 visible data rows at both sizes. Live browser scenarios separately use actual Compose services and seeded bbolt records. The narrow-viewport regression test verifies that the dashboard, graph and timeline stay within 390 pixels while wide tables scroll within their panels.

The session boundary and frontend build follow the [OWASP Session Management Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html) and [Vite guide](https://vite.dev/guide/).
