# CausaLatch runtime

Each simulation owns an isolated synthetic ticket. A single bbolt transaction reserves the run ID, seeds version 1 and records its origin. Concurrent callers using the same ID receive at most one successful admission. The scripted lookup times out once and allows one retry. The normal schedule takes 1,120 ms plus local overhead.

| Scenario | Dispatch | Tool result | Durable version | Terminal event |
| --- | --- | --- | --- | --- |
| normal | 1 | processed | 2 | completed |
| tight or exactly at deadline | 0 | skipped | 1 | denied |
| exhausted | 0 | lookup failed twice | 1 | failed |
| tool-error | 1 | rejected | 1 | failed |
| commit-error | 1 | processed, then transaction rolled back | 1 | failed |

The deadline governs admission to the local tool. The runtime checks the monotonic clock under the bbolt writer lock. It saves the policy result and any dispatch together. Execution is a separate synthetic processing step. A third transaction checks the current version, updates it and appends the commit event. The rollback fixture aborts that transaction after both writes. A subsequent read verifies the stored version. The synthetic state consists of the version alone.

The seed and commit records retain version history. Cancellation records a terminal event when storage remains available. A process crash can leave an incomplete run. Inspect its saved records with the run ID. Treat missing evidence as unknown. Recovery supports inspection only and never automatically repeats a write. Older runs may lack lifecycle and verification events.

The CLI uses synthetic labels and local storage. Keep database files private and outside version control. No external model or remote tool participates in these fixtures. The deployment diagram in the README describes later phases.
