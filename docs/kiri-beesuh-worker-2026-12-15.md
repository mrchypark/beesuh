# Beesuh managed worker on Kiri — 2026-12-15

**Passed: synchronous chat and explicitly dispatched work before and after one
active-owner Pod kill, with manual handoff.** All requests had reached terminal
states before injection. This does not test in-flight effect recovery, automatic
business takeover, node failure, a real LLM, production object storage or DR.

## Setup

Follow the [inbox prerequisites](kiri-beesuh-verified-2026-12-15.md) with fresh
identities. The [worker sample](../deploy/kubernetes/rhiza/worker.yaml) is a
separate browser-free deployment for an image with a Beesuh entrypoint. Replace
the placeholders, supply the runtime and inbox Secrets and CA bundle, and route
business traffic only to the explicitly activated Pod. Readiness is not ownership.
The sample passed strict server dry-run with substituted namespace and CR name;
the runtime test used the fixture below, not that image.

- Kiri, one ARM64 node, namespace beesuh-w1215. Both installed CRD specs matched
  v0.37.0 after normalizing conversion/listKind. Used the official rendered
  namespace-scoped Rhiza operator, new run-specific RBAC, no shared edits.
  Floci 2.6.0 floci/floci@sha256:8e4febf54c41f18b68d7970e81143fea68ed5f50c54688fae0f23a122587a7b5,
  TLS s3.beesuh-w1215.svc:8443, dedicated bucket/prefix, before-ack. Signed
  bucket PUT 200, conditional object PUT 200 then 412. S3 only.
- Dirty tree, CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -p 1 -trimpath
  -ldflags="-s -w" ./cmd/beesuh. Host and PVC SHA-256
  1b84b404876032e8ff797da6dc750580181125c5d5aeb5819c46ed19580a4052.
  Confirmed v17 managed-runtime-pending and drained-and-reconciled strings.
  Readiness exercised migration startup; no direct DB inspection.
- Strict dry-run admitted multiple containers but managed initialization rejected
  them before voter creation. Recreated with a fresh logical ID and one container:
  lightpanda/browser@sha256:5155055fcc17f274052b39b434eb34857fb6874bc5883ddce229168becbb0910.
  The test shell started Lightpanda on loopback 9222 and a deterministic Go
  OpenAI-compatible fixture on 9001, then exec'd Beesuh from a 128Mi local-path
  PVC shared on this node. Used -managed-worker, -managed-token-file /private/token,
  -listen 0.0.0.0:8080, -model mock, -model-url http://127.0.0.1:9001/v1,
  -token-budget-policy unlimited, -browser-cdp ws://127.0.0.1:9222/ and
  -data-dir /work/data for the durable browser marker. No custom image built.
  Combined per-voter limits 450m/448Mi/256Mi ephemeral, GOMAXPROCS=1,
  GOMEMLIMIT=320MiB. Operator 500m/256Mi, Floci 400m/384Mi, Chaos 300m/384Mi.

## Evidence (UTC)

CR UID and genesis ownerUID b44cba66-d185-44f2-b3ce-fdfc1838954f, authority
present, three bootstrap members, three Ready (204). Genesis handoff committed
slot 42, activate epoch 1 returned 204. All business requests used bearer auth.
Each successful run logged navigate, snapshot containing KIRI-72946 and close;
final output browser=true. Counts are HTTP requests observed in the Pod logs.

| Start | Action | Result | Model POSTs | Page GETs |
|---|---|---|---:|---:|
| 02:07:51 | chat1, POST /v1/chat | 200 succeeded | 4 | 1 |
| 02:08:03 | job1, different session, admission slot 95 | dispatch 202, run failed 403 forbidden | 1 | 0 |
| 02:08:30 | work1, chat1 session, slot 123 | dispatch 202, run 200 succeeded | 4 | 1 |
| After repair | Recover, activate and read old runs | unchanged terminal states | 0 | 0 |
| 02:09:49 | chat2, POST /v1/chat | 200 succeeded | 4 | 1 |
| 02:09:53 | work2, chat2 session, slot 264 | dispatch 202, run 200 succeeded | 4 | 1 |

1. The first cross-session worker attempt failed: CDP stays bound to its
   workspace/session even after close. Used a distinct job in the original session,
   not a replay. Each job used /managed/submit enqueue then /managed/dispatch
   and GET /v1/runs/{id}?workspace_id=ws. All peers read work1 at slot/tip 181.
2. After terminal results and an empty marker directory, Chaos Mesh v2.8.9
   namespace-scoped controller (no daemon or webhook installation) injected
   one unscheduled PodChaos pod-kill, mode one, gracePeriod 0, exact Pod
   rhiza-c6d7f80a245a3094790b-g0-c56f69dbc-f59mz in this namespace only.
   Selected and AllInjected true; deleted immediately after injection. Survivor
   read work1 at 181 during replacement. Old UID 50eeb60a-e694-4da5-ac8d-56d34d2ec9a0
   disappeared; replacement n5kwd UID 6fae53ac-5317-429c-8fb0-f2d08397955f.
   Repair Completed, config 3, slot 215, three finalVoterIDs and three Ready.
   Replacement logged deferred checkpoint publication at the config boundary;
   this is not proof of checkpoint recovery across a full outage.
3. On replacement, /managed/recover with saved job1 and work1 intents returned
   original committed slots 95 and 123 (retry-through 65630 and 65658).
   This recovers admission, not execution. No prior request resubmitted.
   Handoff without confirmation returned 428. After verifying termination and
   reconciling effects, X-Beesuh-Handoff: drained-and-reconciled allowed the
   handoff at 216. Epoch 2 activate and bodyless POST /managed/worker/recover
   returned 204. Old message IDs and states matched; no model calls before chat2.
4. Old UID submission to replacement returned 403 wrong pod (HTTP guard,
   not a DB CAS test). All three returned one row per admitted job and none for
   stale at slot/tip 320. Survivors logged zero model requests. Replacement
   drain returned 204 and marker directory was empty. No voter restarts.

## Cleanup

Verified PodChaos deletion, namespace and backing PV disappearance, no run-named
ClusterRole or ClusterRoleBinding, all four port-forward PIDs gone and private
fixture directory removed. No shared CRDs, build caches or node image caches
were removed. The pulled Lightpanda image may remain cached.
