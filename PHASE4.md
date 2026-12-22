# Investigation console

Phase 3 already returns authoritative mutation stages, evidence availability, typed graph edges, and chronological nodes. The Phase 4 audit verified real successful and rejected runs over HTTP. The existing API lists bbolt run IDs with cursor pagination and returns bounded snapshots. It has no authentication, lightweight dashboard summary, or update stream.

1. Define TypeScript contracts and same-origin read integration.
2. Add a dashboard with bounded incident summaries and page-scoped filtering and metrics.
3. Render source-backed graph relationships with typed edges, navigation, and a bounded viewport.
4. Synchronize timeline, evidence, and explanations through shared URL selection.
5. Poll the existing snapshot model for late data. Protect the console API with an expiring server-side session and serve the UI from the same origin.
6. Verify synthetic outcomes, the live Compose stack, browser interactions, and CI.

React, TypeScript and Vite provide the frontend foundation. SVG renders the interactive graph and CSS renders duration values without a graph or chart runtime dependency. The existing reconstruction and ingestion paths remain the sources of truth.
