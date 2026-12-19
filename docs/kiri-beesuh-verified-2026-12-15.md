# Beesuh managed inbox on Kiri — 2026-12-15

**Passed for inbox admission and one Pod replacement on a single ARM64 k3s node.**
This run supersedes the earlier stopped attempt for these checks. It did not exercise
chat, workers, external effects, automatic business takeover, node loss or full DR.

## Reuse

- [RhizaCluster](../deploy/kubernetes/rhiza/cluster.yaml) and
  [runtime profile](../deploy/kubernetes/rhiza/profile.template.json) match the run
  apart from private profile substitutions. Use a fresh namespace and logicalID,
  a new bucket/prefix and your own preloaded image tag. No Beesuh image was still
  cached on Kiri. The tested binary came from the dirty working tree based on
  bb2fcedf39178bdd2e9e044dc536fa6d6dfb9713, Rhiza v0.37.0, Go 1.27.5:
  `GOMAXPROCS=2 CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -p 2 -trimpath -ldflags="-s -w" -o /private/build/beesuh ./cmd/beesuh`.
  Package only that executable using the Dockerfile Alpine runtime stage.
  Binary SHA-256: `fd00a59c76218c0402895b46002a964a593ad55aaf638c0204527218eb3e33e8`.
- Both installed v1alpha2 CRD specs matched the official dependency chart after
  removing defaulted conversion/listKind. Check for overlapping watchers before
  creating anything. Render the official v0.37.0 chart with the fresh namespace
  (no CRDs); check namespace-specific Node-get RBAC names before creation.
  This run used the chart deployment unchanged, not a custom controller.
- Use isolated Floci 2.6.0 (floci/floci@sha256:8e4febf54c41f18b68d7970e81143fea68ed5f50c54688fae0f23a122587a7b5)
  with service links disabled, TLS on 8443 and certificate SAN s3.NAMESPACE.svc.
  Set profile endpoint to s3.NAMESPACE.svc:8443, region us-east-1, disposable emulator
  credentials and a random admin token. Create the bucket first. Verified CA
  validation and signed conditional PUTs (200 then 412). S3 only, not GCS/Azure parity.
- Create ConfigMap s3-ca (ca.pem, public trust only), Secret inbox (token,
  independent 32 random bytes hex encoded), and Secret beesuh-runtime (runtime.json,
  private rendered profile). Never commit the latter two. Use explicit context
  and namespace, strict server dry-run then create the CR. The operator injects
  POD_UID and RHIZA_CLUSTER_UID. Port-forward each Ready Pod on TCP 8080.
  Each Beesuh container was capped at 450m CPU, 448Mi RAM and 256Mi ephemeral
  storage; operator 500m/256Mi, Floci 400m/384Mi, Chaos controller 300m/384Mi.
  Orphan policy means CR deletion alone is not cleanup; use a disposable namespace.

## Evidence (namespace beesuh-bk1215a)

CR UID and genesis ownerUID matched db846092-5ae9-4720-ba57-99625002b83f.
Authority evidence present, three bootstrap members, before-ack, three Ready.
The CR did not expose appliedVoterCount; the final count below is from repair.

1. Authenticated /managed/submit handoff from empty owner epoch 0 to A committed
   at slot 54. Job lab/one committed at 58; all three /managed/job reads returned
   the same intent and applied slot/tip 58. Handoff A to B committed at 59.
   A submitted a fresh stale-epoch job to its own endpoint: HTTP 409 rejected,
   no stale row at slot 60.
2. Saved the exact lab/two intent before submission to B. Discarded the response
   body at the client (not a transport interruption or proven commit_unknown).
   A peer read the row at 61. Chaos Mesh v2.8.9 namespace-targeted controller
   initially restarted twice on cache sync; granted list/watch on the empty
   cluster-scoped RemoteCluster collection via the test role only. No webhook
   installation or daemon. One unscheduled PodChaos pod-kill, mode one,
   gracePeriod 0, exact namespace and Pod name ending lgpc5. Selected and
   AllInjected true; removed experiment after injection. A survivor read lab/two
   while the replacement initialized.
3. B UID 5cdfc0d9-baed-4163-8587-a47277d3e429 replaced by
   d50e012d-bb5a-4f40-8783-ab6bb17aff09. Repair Completed, terminal config 3,
   slot 95, three finalVoterIDs. All three Ready, no Beesuh restarts.
   On replacement, /managed/recover with original intents, no resubmission:
   lab/two committed slot 61 retry-through 65596
   (f499fbc1c7fb92e8cf3162367edd4d4d81fd04fad3b70be114255351d7959770);
   lab/one committed slot 58 retry-through 65593
   (edd079ce622aa12807553da1db2c2aa331dfb1880711d5c14d6bb46b67a7aa49).
   All three returned one matching row each and no stale job at applied/tip 95.
4. Business owner remained B at epoch 2. After accounting for the only submitted
   job and confirming B was gone, explicit handoff to replacement committed at
   96. New job lab/three committed at 97 and all three read it at applied/tip 97.

## Cleanup

Verified PodChaos removal, namespace disappearance (including disposable S3 data,
Secrets and orphaned workloads), no run-named ClusterRole or ClusterRoleBinding,
no remaining test port-forwards, and removal of the test image tag from Docker
and Kiri containerd. Removed the private temporary directory. Shared CRDs and
pre-existing images were not removed; standard build caches were not pruned.
