# Kiri — Beesuh Embedded GuardOnly v0.38.0, 2026-12-15 KST

**Manual recovery passed, including restored admission and a new write.**
The old Pod denied both requests; the API did not expose a generation-specific
reason. Archive sealing was verified independently. No automatic DR test.

## Initial preflight (superseded by the live run below)
The explicit `kiri` context responded to read-only checks. At 14:35–14:37
the shared v1alpha2 RhizaCluster CRD was Established, resourceVersion 857748.
Compared with the v0.38.0 Go dependency's official Helm chart (default
conversion and listKind normalized), the only spec difference was:

| status.authority.pendingRequest.originalSQL | Schema |
|---|---|
| Installed | object, x-kubernetes-preserve-unknown-fields: true |
| Required | string, format byte, minLength 4, maxLength 43692 |

RhizaRecovery matched. An Established CRD can still reject the required
status representation. No existing Beesuh namespace was present to reuse;
other projects were not inspected. A subsequent API retry timed out during
TLS and a readiness retry exceeded its deadline. A subsequent successful
API recheck reproduced the same result: RhizaCluster incompatible,
RhizaRecovery matching. Do not patch shared CRDs or install a second
watcher. Recheck with [check-crds.sh](../deploy/kubernetes/rhiza/check-crds.sh)
on an approved compatible setup before proceeding.

## Initial local evidence

- [GuardOnly assets and procedure](../deploy/kubernetes/rhiza/guard-only/README.md)
  target the steward's v0.38.0 (83a15f7) contract. Rendered inbox and worker
  variants offline with synthetic digest and private disposable inputs. Checked
  profile/image binding, no SQLSecret, embedded mode, UDP 9090, and parsed
  the shell helpers. No server-side validation or live operator image check.
- `GOMAXPROCS=1 go test -p 1 ./cmd/beesuh -run '^TestManaged(GuardProbe|VerifyRestored)$' -count=1`
  passed. Handler tests use stubs, not a live witness. Mock HTTP command
  responses exercised readiness 204 before and after, missing credentials 403,
  nonce echo with voter status and MAC, rejection of a changed nonce, and
  restoration with the Beesuh operator bearer only (wrong request ID rejected).
  No independent cryptographic validation.
- Not run: pinned Floci 2.6.0 TLS/S3, three Ready voters, authenticated real
  guard challenge, embedded-guard-armed witness, source commit, permanent seal,
  stable Service UID/new CR UID and generation, old strong read/write denial,
  restored intent and cross-Pod data. No fault or Chaos experiment attempted.

## Initial preflight cleanup

No namespace, operator, RBAC, Secret, Service, cluster, bucket, emulator,
port-forward or image was created on Kiri. No shared edits or cleanup actions
against other projects. Local disposable render and mock fixtures removed;
test processes exited.

## Follow-up preparation, 14:55–14:58 KST

- 14:57:54: explicit `kiri` CRD comparison still failed for RhizaCluster;
  RhizaRecovery matched. The fresh operator identity initially lacked Node
  get. The chart's namespace-specific Node get ClusterRole and binding are
  separate from the namespaced roles. No shared object was edited.
- The build worker verified Kiri CRI resolution of
  `localhost/beesuh-drill@sha256:be7e5710ef58d106a5d4d824c72cdf4755849221ef24abe196d81378fcf90583`.
  Rendered inbox mode with that digest for both WriterImage and container,
  `imagePullPolicy: Never` for the preloaded image and the pinned InitImage
  as the operator image. This does not prove Pod startup.
- Local Docker only: Floci 2.6.0
  `floci/floci@sha256:8e4febf54c41f18b68d7970e81143fea68ed5f50c54688fae0f23a122587a7b5`,
  isolated loopback port, ephemeral storage, TLS SAN `s3.<namespace>.svc`.
  Set `QUARKUS_HTTP_SSL_CERTIFICATE_FILES=/tls/ca.pem`,
  `QUARKUS_HTTP_SSL_CERTIFICATE_KEY_FILES=/tls/key.pem`,
  `QUARKUS_HTTP_SSL_PORT=8443`, `QUARKUS_HTTP_INSECURE_REQUESTS=disabled`.
  A fixed two-second startup delay failed TLS negotiation; after the HTTPS
  listener started, CA-verified curl SigV4 us-east-1/s3 PUT bucket, PUT
  check and duplicate PUT check with If-None-Match: * returned **200/200/412**.
  Both disposable containers were stopped and verified absent. This is S3
  fixture validation only, not a Kiri or cross-provider result.
- 14:58: added a wrong random bearer in addition to the no-header case,
  since the outer Beesuh handler rejects missing headers before invoking
  Rhiza. The shell mock accepted 403/403 followed by authenticated 200;
  a simulated wrong-bearer 200 correctly failed the helper.

## Live isolated run — Kiri, 15:03 KST onward

The CRD owner updated RhizaCluster; this drill changed no shared resources.
At 15:03:31 both Established CRD specs matched v0.38.0 (RhizaCluster
resourceVersion 959824). Created only the disposable namespace
`beesuh-gd-e3f4c68f` (UID `b0871eac-5896-4329-b472-30e9e80a50c4`) and its
dedicated `rhiza-operator-node-identity-beesuh-gd-e3f4c68f` Node get
ClusterRole and binding to its operator SA. Scoped the chart watcher to that
namespace. Applied the additional guard roles and bindings there. No SQLSecret.

- Floci: same pinned digest and TLS environment as above, disabled service
  links, no persistent volume. The namespace name was both the new bucket
  and prefix. CA-verified SigV4 bucket/conditional writes: **200/200/412**.
  Mounted the same public trust bundle on the application and later on the
  dedicated operator (operator-only Recreate; no app rollout or scaling).
- Operator and init container imageID:
  `ghcr.io/mrchypark/rhiza-operator@sha256:c7e6734e26f7d94c9ae7294e41944fbb548de95f4be8f2d7645c718ae12c972a`.
  The strict CR dry-run rejected `imagePullPolicy`; omitting it passed.
  Generated Pods used IfNotPresent and all three resolved exactly the
  preloaded Beesuh digest above. No registry push.
- Source `beesuh` UID `dbfb5016-b41c-4a8b-a331-1406b5bdbf1f`, Service
  `beesuh-guard` UID `d198de31-f53b-43de-bf0f-56103a6f958e`, generation 0.
  The initial immutable runtime Secret failed with “cluster runtime profile
  Secret identity or contents mismatch”. The SDK decoder rejected omitted
  GuardOnly.Policy even with CR automaticRecovery OFF. Recreated only this
  test Secret before genesis with positive thresholds (300s, 3600s, 1/day,
  allowDataLoss false). [Regression test](../deploy/kubernetes/rhiza/guard-only/profile_test.go)
  passed without yq. One startup restart on sgrsk reported “archive HEAD not
  yet observed”; all three subsequently Ready, applicationInit Consumed.
- 15:06–15:08: direct forwards to cm9nr, mlq98 and sgrsk each returned
  readiness 204, no bearer 403, unrelated bearer 403, authenticated GET
  200 with a fresh echoed nonce and nonempty MAC, then readiness 204.
  Separate authenticated snapshots showed three distinct node IDs, all
  ready and quorate, before-ack, certified/applied/archive tips 41/41/0.
  This alone is not proof of arming or an independent MAC verification.

### Admission, manual seal and cutover

OFF does not publish `embedded-guard-armed` (automatic A/B modes only).
No armed annotation was forged. Before the manual request, checked both
SAs' self-review access; operator Node get, named Service get/update, host
token creation, ConfigMap get/create, Deployment and ReplicaSet lookup,
Pod lookup/list, CR create/status update and PDB get/create; host ConfigMap
get and CR get/status update. The source PDB allowed one disruption. No
fault injection, rolling update, scaling, worker activation or external effect.

| Intent | Committed slot | Request ID |
|---|---:|---|
| Initial handoff, epoch 1 | 42 | `65b7047c79bdbd03b2adc30a00cb46ec94d69894d94df1b81dd0e9c3371f087b` |
| lab/guard | 43 | `2d116890ef9828bedc98267ebe19ac52caccb44ccb205480755ed494f4dc9f57` |
| Replacement handoff, epoch 2 | 51 | `7c7bce612759ef6ddd9b2714446198ec80507b9293935c72e5b87198d56e1bf3` |
| lab/after | 52 | `e503206698ef9fd3cae5aa2b17a7ad60668407297429177148f6723d8c3a7421` |

1. Original owner `c692210f-6286-44c8-9931-5ed5f6ed73b4` (cm9nr).
   Retained both original intents outside Kiri before submission. All three
   source Pods returned one identical lab/guard row at applied/tip 43/43.
   Repeated the positive and negative probes; certified/applied/archive
   43/43/0. No outstanding source mutation. At **15:09:48** rechecked
   namespace UID, original CR UID, Service UID and exact two-key selector.
   Annotated only that Service, once, using its current resourceVersion and
   `rhiza.mrchypark.dev/recover-source-uid` set to the source UID above.
2. Operator published checkpoint index 43 (217088 bytes). The target
   `rhiza-dr-f9442a1a5c50d3fcf6014a6ffc2ae06c638e80f0` had UID
   `9a73d7e2-0a8d-4057-9605-10563d7670e5`. By **15:10:38**, the same
   Service UID selected the new CR UID; its generation selector **remained
   "0"**. Both CRs had authority.generation 0, three bootstrap members,
   matching genesis.ownerUID and applicationInit Consumed. The Service's
   recovery-source annotation referenced the original UID. No numeric
   generation increment or appliedVoterCount field was observed.
3. All three original Pods were Running but unready. Direct authenticated
   calls to the unchanged cm9nr UID returned 503 `read unavailable` for
   lab/guard and 503 `unresolved`, slot 0, for a fresh lab/fresh enqueue
   (request `fcfef21371c07d30376790c761b5e82fd02c4c775b69ea427df11161d4d30fcf`).
   No retry. These show denial, **not** the precise cause or a negative
   receipt. A later old probe returned `quorum unverified`.
4. Independently read the isolated Floci source archive via CA-verified
   signed GETs. Source managed-recovery-target and replacement recovery
   anchor agreed on both prefixes and operation
   `managed-before-ack/v1/1b39034b369305652c54fe1422b7828f5eb09214793483853fda18e916663204`;
   anchor source_tip 43. In a disposable Go test, the pinned SDK's
   `recovery.NewAppendOnlyManager` with a source-only read adapter and
   config ID 1 passed `VerifyRecoverySeal` for this operation; appending
   `-wrong` returned “archive is sealed for recovery: recovery operation
   mismatch”. Source archive/head.bin SHA-256
   `03f79bd7ebcebbdc92135af8c25d3a0ef925c3f6a2f228202dd967d1fe3053c2`.
5. Three replacement Pods d9k6r, qmzz2, r4swd were Ready, quorate and
   matched the three Ready EndpointSlice UIDs. Each repeated the probe
   sequence, showed tips 50/50/0, read exactly the original job at 50/50
   and verified `state=restored` with the original source UID, complete
   enqueue intent and request ID using **only the Beesuh operator bearer**.
   d9k6r also verified the original handoff and read the original owner,
   epoch 1. This is restored business state, not a receipt replay.
6. Explicit handoff to d9k6r `56410ce4-ecb4-486a-9df5-803d6e4475db`
   committed and read back epoch 2. After admitting lab/after, all three
   returned exactly one matching row each for lab/guard and lab/after,
   no lab/fresh row, at applied/tip 52/52. All three still passed
   verify-restored for lab/guard. This does not resolve the old 503.

### Live cleanup — 15:14 KST

Compared namespace and dedicated Node RBAC UIDs to creation records and
reviewed the owned inventory. Deleted the disposable namespace and its
dedicated ClusterRole/Binding; waited for deletion and separately verified
each absent. No Pods, Services, Secrets, ConfigMaps, Rhiza CRs or PVCs
remained there. The ephemeral Floci bucket disappeared with the Pod.
Checked tracked port-forward PIDs, removed the private staging directory
(including TLS material, tokens, test data and temporary binaries) and
verified absence. After confirming the drill image was unused, the build
worker removed it and verified its digest and image ID were absent from
both CRI and containerd. Final ShellCheck and uncached guard-only Go test passed.
