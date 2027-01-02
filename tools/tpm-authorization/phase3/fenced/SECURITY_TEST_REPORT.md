# Milestone 2S security test report

The complete Windows suite passed **81 tests with zero skips** using the existing provisioned TPM test key. All 71 previous tests were retained. Ten new tests exercised the fenced simulator. Dependency checks passed. Daybreak was not used for these local qualification runs.

| Independent review risk | Observed 2S result |
| --- | --- |
| Exact unmirrored primary rollback | After a primary commit and lost acknowledgement, restoration of only the older primary database left the independently held custody grant intact. Retrying the exact preparation returned `HOLD` with no new committed primary event and no receipt. |
| Alternative bytes and concurrent reservations | A different primary-signed event with the same attempt failed the existing fence. Two contenders for one slot produced one durable fence and one reject. |
| Exact primary-signer backdating | The test delayed the primary commit, signed a backdated `IN_WINDOW` assertion using the fixture primary key, and tried the old primary-record substitution. The alternate record was rejected. Once the corrupted fixture was isolated, recovery retained the spend as `SPENT_UNCONFIRMED`. |
| Late custody time and frozen UTC | Both an independently late custody interval and a frozen UTC fixture with elapsed monotonic time denied a positive receipt. |
| Clock rollback and restart | A spawned worker moved past expiry before the primary write, exited after commit, and was recovered at the earlier fixture time. No signed timely observation survived, so the restart returned `SPENT_UNCONFIRMED`. A second restart regression exercised the same fail-closed path through rebuilt loopback services. |
| Custody rollback and valid divergence | Restoring custody before a fence already pinned by primary was detected. Restoring custody behind a confirmed spend and replacing primary history with a separately valid signed fork also blocked recovery. |
| Receipt replay and broker cache restore | The approved canonical body and receipt ID stayed identical after the broker was restored. Both verified receipts represented one spend. Altered execution semantics were rejected. |
| Durable transitions | Twelve real Windows child-process exits bracketed broker preparation, primary draft, custody fence, primary fence pin, custody grant, primary grant pin, before primary write, primary commit, custody observation, custody confirmation, projection confirmation, and receipt storage. The run showed zero primary events before the write, one after, and no extra primary consumption on retry. |

Recovery distinguishes `HOLD` for an already granted slot with no visible event, `SPENT_UNCONFIRMED` for a committed event with no durable timely observation, and `IN_WINDOW` when an eligible next write or durable custody observation can be verified. The earlier 2R implementation remains isolated and retains its original test results. This report applies only to 2S.

The run did not test a physical power cut, independent deployment accounts, cloud retention, or actual production rollback resistance. It did not provision resources, change a TPM key, enable execution, or begin M3.
