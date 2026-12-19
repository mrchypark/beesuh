# Single-operator Kubernetes browser

This separate profile runs one interactive Beesuh operator and one dedicated
Lightpanda sidecar in a single Pod. It does not modify the authenticated
[shared HTTP deployment](../README.md), which rejects browser tools.
There is no Service or Ingress for either the CLI or CDP. Only a trusted operator
with permission to attach to the Beesuh container should use this profile.

## Before deployment

- Build and publish the **current source**, including `-browser-cdp`, to an
  image accessible to the cluster. `beesuh:browser-local` is a placeholder,
  not a published release. Replace it in both the init and main containers with
  the same explicitly versioned image or digest. The existing v0.4.0 image is
  not established to contain these changes. Do not deploy the placeholder.
- The pinned Lightpanda digest was observed as version 1.0.6 in the local smoke
  test. Review [upstream security advisories](https://github.com/lightpanda-io/browser/security)
  and requalify any image update. No Origin allow-list is configured; keep
  Lightpanda's default rejection of browser-origin CDP connections.
- Use Kubernetes **v1.33 or later** with native sidecars and a CSI driver
  supporting `ReadWriteOncePod`. The 10 Gi PVC
  must be writable by UID/GID 10001. The PVC is a separate resource and remains
  after Deployment deletion; it is not a backup. Protect it as sensitive data.
- Provision and verify a dedicated browser egress gateway and enforcement
  before deploying. Configure `browser-proxy-url` as its credential-free HTTP
  proxy URL. The ConfigMap key is required, but this manifest does not validate
  its value or enforce use of the proxy. Do not put proxy credentials in it.
- Create `beesuh-operator-config` in the target namespace with keys `workspace`,
  `session`, `model-url`, `model`, and `browser-proxy-url`. Workspace and session are stable,
  non-secret identifiers for one operator conversation. Change them only when
  intentionally starting a different conversation. If the model requires an
  API key, provision `beesuh-operator-model` with key `api-key` through your
  existing secret-management process. Do not put credentials in the ConfigMap.

For example, supply a ConfigMap with this shape, replacing all example values:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: beesuh-operator-config
data:
  workspace: personal
  session: browser
  model-url: https://model.example/v1
  model: your-model-id
  browser-proxy-url: http://your-approved-egress-gateway:3128
```

One way to set the reviewed image for both containers is to run
`kustomize edit set image beesuh=REGISTRY/BEESUH@sha256:DIGEST` from
`deploy/kubernetes/operator`, substituting a real image and digest. The cookie
overlay uses that same base. The placeholder is not suitable for a cluster.

Render offline with `kubectl kustomize deploy/kubernetes/operator` and review the
rendered images, namespace, PVC and configuration before applying. Once the
approved image and configuration are available, an authorized operator can apply
the selected base or overlay with an explicit context and namespace, for example
`kubectl --context "$KUBE_CONTEXT" --namespace "$KUBE_NAMESPACE" apply -k deploy/kubernetes/operator`.
Attach to the `beesuh` container with
`kubectl --context "$KUBE_CONTEXT" --namespace "$KUBE_NAMESPACE" attach deployment/beesuh-operator -c beesuh -i`.
Send one message per line. The restartable Lightpanda init sidecar has a startup
probe that checks for a TCP listener at `127.0.0.1:9222` in `/proc/net/tcp`;
the main container waits for this probe. It does not verify CDP, the proxy,
egress enforcement, authentication, cookie storage or the model. Check those
separately, and verify that your runtime permits the probe to read `/proc/net/tcp`.
Restrict `pods/attach`, `pods/exec`, logs, PVC access, and workload mutation to
the trusted operator. Detaching is not a logout or an authenticated session
boundary. Do not use concurrent attaches or treat this as a multi-user service.

## Session and security boundaries

The configured workspace/session and Beesuh conversation history reside on the
PVC, subject to the existing Rhiza recovery and retention limits. Browser
cookies, page state and login are shared across calls only while the same
Lightpanda context remains live. In this base profile they are **not restored
after browser or Pod restart**, and `browser_close` discards them. There is no
durable browser profile, encrypted credential store, or human-only secret input.
Prompts, page output and model-provider requests can contain sensitive data;
the PVC, Pod logs, model provider and attach connection are part of the trust
boundary. Do not enter credentials unless those exposures are acceptable.

## Optional cookie persistence

The `cookie-jar` overlay configures Lightpanda to load and save a cookie jar:
render it with `kubectl kustomize deploy/kubernetes/operator-cookie-jar`. It
requires an **existing**, dedicated `ReadWriteOncePod` claim named
`beesuh-operator-cookies`. Before enabling it, the operator must provision that
claim with encrypted storage, restrict volume and backup access to this one
operator, and place a valid JSON cookie file at `session/jar.json`. For
an empty initial jar, the file contains `[]`. The `session` directory must be private to
UID/GID 10001, writable by that identity, and protected independently of the
file mode: Lightpanda replaces the file when saving. Provision and verify this
through the cluster's trusted storage process; the overlay does not create,
encrypt, initialize, or clean the claim. Cookies are plaintext inside the
mounted filesystem. Never mount this claim into other workloads or users.

With the pinned image, a controlled local test restored a cookie after graceful
context close and server restart. Lightpanda saves its jar on context close and
logs save errors; it does not provide Beesuh with a verified durable-write
acknowledgement. Multiple CDP connections can overwrite the same jar, with the
last writer winning. Keep the endpoint and claim exclusive, and verify backup,
restore and permissions for the actual CSI driver. A crash, forced termination,
failed save, cookie expiry or server-side revocation can require logging in
again. Local/session storage, IndexedDB, page state and full profile persistence
are not established or restored by this overlay. The persistent cleanup marker
still blocks use after unverified context cleanup, even when a jar exists.

The sidecar listens on Pod loopback, which is shared by all containers in the
Pod. No Kubernetes Service exposes CDP, but other processes in the Pod and users
with exec access can reach it. Kubernetes NetworkPolicy generally does not
filter loopback traffic. The sidecar's `--block-private-networks` is defense in
depth, not a complete egress or DNS-rebinding guarantee. The operator must
configure the required gateway and independently enforce and validate that
browser traffic cannot bypass it, including via direct TCP, DNS, UDP, IPv6,
redirects and addresses routed internally. Separately permit only the model and
other explicitly required traffic. No NetworkPolicy, gateway or anti-bypass
enforcement is included; configuring the proxy URL alone does not provide one.
Pod-level controls generally cannot distinguish the sidecar from Beesuh, so
verify the chosen enforcement works for both. Do not deploy without it. Scope trusted sites
and accounts carefully: upstream has documented [cross-origin browser risks](https://github.com/lightpanda-io/browser/security/advisories/GHSA-36mm-v3c2-24cc),
and egress policy cannot make arbitrary authenticated sites safe.

Beesuh writes `/data/beesuh/browser-cdp-active` before creating a context. A
crash or unverified disposal leaves it on the PVC and blocks future browser
connections, even after a Pod restart. Follow the recovery instructions in the
[browser guide](../../../README.md): stop Beesuh and verify the old dedicated
Lightpanda server is stopped before removing the marker and starting fresh.
Do not force-delete a Pod or remove the marker while the previous server may
still be running. `Recreate`, one replica and RWOP do not prove fencing.

On normal Pod termination, Kubernetes delays stopping native sidecars until
the main containers terminate, allowing Beesuh to dispose its CDP context
before Lightpanda stops. This ordering does not guarantee a cookie save:
the Pod's 120-second grace period is shared, and forced termination, node
failure, or an exhausted grace period can still interrupt either process.
The cookie jar's write acknowledgement and crash limitations above still apply.

This manifest has not been validated against an actual Kubernetes cluster, CSI
driver, admission policy, registry, or model provider. Offline rendering is not
evidence of those behaviors or of recovery after volume loss.

For a future fleet of ephemeral browser Pods, [browser-controller](https://github.com/alcounit/browser-controller)
offers `Browser` and `BrowserConfig` resources for image, command, volumes and
Pod lifecycle. Its documented stack requires a `seleniferous` sidecar. That
is lifecycle infrastructure, not a verified Lightpanda integration or a Beesuh
authorization and session-persistence solution. Beesuh currently accepts only
a dedicated loopback CDP endpoint and denies browser tools in shared service
mode. A remote hub would need a separately designed authenticated, principal-
owned session adapter and verified network and credential isolation; Pod-derived
session identifiers are not authentication. This profile does not install the
controller or change those service-mode boundaries.
