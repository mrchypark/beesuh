# Kiri: active worker killed during a model request — 2026-12-15

**Final retest passed.** After the fix, explicit recovery changed the original
run from running to interrupted. No automatic replay occurred and fresh work
succeeded. Both runs are recorded below.

## Initial run before the fix

**Partial pass.** The model observed exactly one old request and one fresh request.
Quorum repair, manual handoff, stale-epoch rejection and fresh work succeeded.
The old run did **not** expose uncertainty or a blocked state: it returned
HTTP 504, state `failed`, category and code `deadline_exceeded`. Do not infer
from that result that an external request was never received or is safe to retry.

## Isolation and build

Fresh namespace and logical ID `beesuh-flight1215`, one ARM64 Kiri node.
[Worker setup](kiri-beesuh-worker-2026-12-15.md), without browser. Both installed
CRD specs matched the v0.37.0 chart after normalization. Official namespace-scoped
Rhiza operator, three embedded voters, automaticRecovery OFF, separate
namespace-targeted Chaos Mesh v2.8.9 controller, run-specific RBAC, no new
webhooks or daemon. Floci 2.6.0
`floci/floci@sha256:8e4febf54c41f18b68d7970e81143fea68ed5f50c54688fae0f23a122587a7b5`
with dedicated bucket/prefix and trusted TLS on 8443, before-ack. Signed S3
bucket creation 200, conditional writes 200 then 412. No provider parity claim.

Host cross-build: CGO_ENABLED=0 GOOS=linux GOARCH=arm64,
`go build -p 1 -trimpath -ldflags="-s -w" -o <private>/beesuh ./cmd/beesuh`.
Host and PVC binary SHA-256
`9dc67dda2bc9a3ba79a1e07a71d57ca0f74b8c7d958fd00558627311a8bd84c2`.
Private copy of worker manifest, strict server dry-run, Alpine 3.21 running
/work/beesuh from a read-only mount of a 128Mi local-path PVC. Used
-managed-worker, bearer auth, -model-url http://model:9001/v1, -model mock,
-token-budget-policy unlimited. CPU/memory limits: each voter 450m/448Mi
(256Mi ephemeral), operator 500m/256Mi, Floci 400m/384Mi, Chaos 300m/384Mi,
independent Go model Pod 75m/48Mi. Model Pod did not restart.

## In-flight evidence (UTC)

1. Three Ready, authority present, bootstrap roster three. CR UID and genesis
   ownerUID both 2e0b5a9a-1247-4b59-859e-11f51e8fc648. Genesis handoff slot 37,
   activate epoch 1 HTTP 204. Workspace ws, job old, session flight, message
   DELAY-71 admitted at slot 42. Inactive peer dispatch 503, zero model calls.
   Owner dispatch 202 queued. The model logged START after reading the entire
   request body and waited 90 seconds or until the client disconnected.
2. GET /v1/runs/old?workspace_id=ws returned 200 running. Verified the source
   IP matched the owner, its UID was unchanged and no WRITE or CANCEL had
   occurred before creating PodChaos at 02:15:09Z. One unscheduled pod-kill,
   mode one, gracePeriod 0, exact namespace and Pod
   `rhiza-f7452381b4070b0684bc-g0-69ccb8ff45-74sg6`. Selected and AllInjected
   true; removed immediately. The connection cancelled 748 ms after START.
   The model log through 02:17:52 (after recovery, fresh work and drain):

~~~text
02:15:08.951586 START n=1 label=old remote=10.42.0.12:36884 path=/v1/chat/completions delay=1m30s
02:15:09.699678 CANCEL n=1 label=old
02:16:41.841962 START n=2 label=fresh remote=10.42.0.15:37152 path=/v1/chat/completions delay=0s
02:16:41.844940 WRITE n=2 label=fresh err=<nil>
~~~

## Recovery and fencing

- Survivor read the original inbox row at slot/tip 60. Owner UID
  4a5287c6-4e11-407a-8200-f9483696b9a2 disappeared. Replacement w5rwf UID
  7fe90fcb-0c1a-426b-8c24-af6d91cd54f1, IP 10.42.0.15. Repair Completed,
  config 3, slot 94, three final voter IDs and three Ready.
- On replacement, /managed/recover with the saved intent returned committed
  slot 42, retry-through 65577, request ID
  `82503659a0a884463e2469d13f35af7a87847ab7ec8f5b4b2b04a3ba672a2722`.
  This confirms admission, not model success. No redispatch of old.
- Activation before handoff returned 409. Missing handoff confirmation returned
  428. Verified old Pod absent and independent fixture CANCEL without WRITE;
  confirmed X-Beesuh-Handoff: drained-and-reconciled. Handoff slot 95.
  Submitting a new stale job with **correct replacement UID but epoch 1**
  returned 409 rejected. Epoch 2 activation returned 204.
- Old run was already failed before explicit recovery. Two bodyless
  POST /managed/worker/recover calls returned 204, one before and one after
  fresh work. Old message msg_319e721a5bb24601b923bdc1e336d493 stayed failed
  with the same HTTP 504. [Failure classification](../failure.go#L74) maps
  both cancellation and deadline expiry to this category. The HTTP result
  does not identify which occurred or prove a blocked internal task row.
- Fresh job in the same workspace, separate session new, committed slot 100,
  dispatch 202, run succeeded 200 with response-fresh-2. All three voters at
  slot/tip 123 returned one row each for old and fresh, none for stale.
  Drain 204. No automatic replay observed over 163 seconds. This case does
  not test an unresponsive provider that finishes after client disconnect,
  uncatchable process death, automatic business takeover or node loss.

## Cleanup

Verified PodChaos removal, namespace and backing PV disappearance, no
run-named ClusterRoles or ClusterRoleBindings, four forwarded voter ports'
processes gone and private fixture directory deleted. No shared cache pruning
or deployment file changes.

## Final reproduction after the managed POST cancellation fix

**Passed on the new build.** Unlike the initial 504 result above, the old run
remained `running` until explicit recovery, then became `interrupted`. No old
request was replayed. A separate job in the same workspace succeeded.

Fresh namespace and logical ID `beesuh-flight1215b`. Same isolated operator,
pinned Floci and Chaos Mesh versions, fixture, limits and flags as above.
Both CRD specs matched, TLS and signed PUT checks returned 200/200/412.
Built after the effects worker confirmed the fix, using the same serial ARM64
cross-build. Host and PVC SHA-256
`c6c1738ac72c4bb92cb607dd0c4482be36e90ec86d56c6b12d6fe9a9cc3f543b`.
CR UID and genesis ownerUID cae00075-54bd-484e-8dcc-fd46a9b7df57,
authority present, three bootstrap members, three 204 readiness responses.

1. Handoff committed at 34, epoch 1 activated. Old job admitted at 39.
   Inactive peer returned 503 without a model call. Active dispatch returned
   202. Verified the model's START matched the owner's IP, GET returned
   200 running and the model log still contained only START immediately before
   creating PodChaos at 02:22:59 UTC.
2. One pod-kill, mode one, gracePeriod 0, only
   `rhiza-ba08c1fe64fff2e4330d-g0-b678db64c-g6crh` in this namespace.
   Selected and AllInjected true; deleted experiment immediately. Model CANCEL
   followed START by 639 ms without WRITE. A survivor read old at slot/tip 55.
   UID fbc34184-3287-432f-a742-df2b3b2137ff disappeared. Replacement 6zt87,
   UID 5af3d2eb-b130-4174-9c65-faf77ed2a674, IP 10.42.0.25.
   Repair Completed at slot 89, config 3, three final voters and three Ready.
3. Recovered original admission at 39 (retry-through 65574, ID
   `1265fc1480f81a527c4a87288526df2f42d911915fa51ff92ad55e8495fa0981`).
   Before handoff, activation returned 409 and unconfirmed handoff 428.
   After reconciling termination and fixture cancellation, confirmed handoff
   committed at 90. Correct replacement UID with stale epoch 1 returned
   409 rejected. Epoch 2 activation returned 204.
4. At 02:23:14, GET old was 200 running. Bodyless POST
   /managed/worker/recover returned 204, then GET old returned 502
   `interrupted` / `upstream_failure`. This is the stored run outcome,
   not a failure of the recovery endpoint. Fresh job admitted at 96,
   dispatch 202, GET 200 succeeded with `response-fresh-2`.

Independent model log (UTC):

~~~text
02:22:59.025643 START n=1 label=old remote=10.42.0.22:43892 path=/v1/chat/completions delay=1m30s
02:22:59.664261 CANCEL n=1 label=old
02:23:22.224112 START n=2 label=fresh remote=10.42.0.25:36148 path=/v1/chat/completions delay=0s
02:23:22.224507 WRITE n=2 label=fresh err=<nil>
~~~

At 02:24:48, beyond the 90-second fixture delay, a second recovery returned
204. Old remained interrupted, fresh remained successful. All three peers
read one old and one fresh admission, no stale row, slot/tip 123. Drain 204.
The model Pod had zero restarts and logged exactly two requests in total:
one old, one fresh, zero replays. This demonstrates the cancellation path,
not a provider that continues processing after disconnect.

Final cleanup verified: no PodChaos, test namespace, backing PV, run-specific
cluster RBAC, test port-forwards or local private build/fixture directory
remained. Deployment files and shared caches were untouched.
