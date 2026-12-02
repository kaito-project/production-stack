# AKS / Azure Cloud Shell (Bash)

Run from this directory on the PoC branch. Use an existing ACR and a dedicated
namespace. Nothing here installs a controller, creates a Gateway/LoadBalancer,
assigns Azure roles, or changes the upstream model deployment.

## 1. Identify the implementation before choosing a test

Export `SUBSCRIPTION`, `AKS_RG`, `AKS_NAME`, `ACR_RG`, and `ACR` (registry name,
not FQDN). Use a temporary kubeconfig to avoid changing your default context:

```bash
set -euo pipefail
export KUBECONFIG=$(mktemp)
export KUBE_CONTEXT=$AKS_NAME
az aks get-credentials --subscription "$SUBSCRIPTION" -g "$AKS_RG" -n "$AKS_NAME" --file "$KUBECONFIG"
bash cloud.sh discover | tee discovery.txt
```

Keep the discovery file locally; do not commit cluster inventory. It records
the AKS profile, Kubernetes version, classes/controller names, installed
controller images (version or digest), Gateways and served CRD versions /
policy field candidates. `Forbidden` is an RBAC blocker, **not** absence of
support. Match policy APIs to the controller that actually reconciles the
listener. A CRD from a different installed controller is not evidence.

| What the discovery shows | What can be concluded |
|---|---|
| Microsoft `approuting-istio` GatewayClass | [Microsoft's documented limitations](https://learn.microsoft.com/azure/aks/app-routing-gateway-api#limitations) exclude Istio CRD support and explicitly exclude `EnvoyFilter`. A standard HTTPRoute can route to a Service; it has no standard API for an external gRPC processor, response body mode or fail-closed ext_proc. No supported native policy for this combination is identified. |
| Managed NGINX IngressClass only | [Managed NGINX](https://learn.microsoft.com/azure/aks/app-routing) is an Ingress controller, not an agentgateway ext_proc policy consumer. Do not apply agentgateway YAML to an Ingress. The Gateway API routing-only example below is not applicable. |
| Different controller, no class, or unknown policy | Record the controller name, image and served policy schema; check its versioned docs for response headers/body, full-duplex mutations and fail-closed. Until a bound policy **and** wire tests prove those three, report native protection as **not verified**. Do not install CRDs to manufacture support. |

## 2. Build and test the independent gateway

```bash
kubectl get namespace guardrail-demo >/dev/null || kubectl create namespace guardrail-demo
bash cloud.sh build
bash cloud.sh deploy
bash check.sh
```

Build uses only tracked Docker inputs at `HEAD`. A successful ACR build/push
plus a fresh pod with `imagePullPolicy: Always` verifies actual push and AKS
pull, rather than assuming registry roles. Deployment resolves the tag to a
digest. On failure check ACR Tasks permissions, kubelet registry access, ACR
network rules, and pod Events. The script does not use admin credentials,
create a registry, or grant access. Runtime prerequisites include capacity,
registry egress, access to the gateway image on GHCR and, for the model relay,
the NGINX image. Use `helm template guard-demo . --set-string processorImage=...`
to inspect the Kubernetes YAML.

The three policy deployments are deliberately separate: guard mode is fixed
at processor startup. A fourth points its ext_proc policy at an unserved
loopback port, proving unavailable-processor behavior without interrupting
another deployment. Request matching, unchanged safe text, redaction, exact
403 denial, cross-event redaction, missing completion and 5xx fail-closed
are tested through Service port-forward. For progress the client in the SSE
pod reads approved text from the gateway **before** it releases the upstream
EOF gate. A missing `[DONE]` is incomplete even if HTTP finishes cleanly.

## 3. Optional: actual managed HTTP listener, routing only

Only proceed with an **existing, authorized HTTP listener** that accepts
HTTPRoutes from `guardrail-demo`. Pick an unused hostname matching the listener
and not claimed by another route. If there is no such listener, record the
blocker. Do not modify its `allowedRoutes`, create a Gateway, or use a
`smoke-test` route. Set `GW_NS`, `GW_NAME`, `GW_LISTENER`, `GW_SVC`,
`GW_PORT` (Service port) and `DEMO_HOST` from discovery.

```bash
export DEMO_HOST
helm template guard-demo . --show-only templates/route.yaml \
  --set-string processorImage=unused \
  --set-string managedRoute.namespace="$GW_NS",managedRoute.gateway="$GW_NAME",managedRoute.listener="$GW_LISTENER",managedRoute.hostname="$DEMO_HOST" |
  kubectl -n guardrail-demo apply -f -
kubectl -n guardrail-demo get httproute guard-demo-routing-only -o json |
  jq -e --arg ns "$GW_NS" --arg gw "$GW_NAME" --arg listener "$GW_LISTENER" '
    .metadata.generation as $gen | any(.status.parents[]?;
      .parentRef.namespace==$ns and .parentRef.name==$gw and .parentRef.sectionName==$listener and
      ([.conditions[]|select(.observedGeneration==$gen and .status=="True")|.type] |
       contains(["Accepted","ResolvedRefs"])))'
# If not ready yet, inspect parent status and repeat the check before continuing.
kubectl -n "$GW_NS" port-forward --address 127.0.0.1 "svc/$GW_SVC" "18080:$GW_PORT" &
pf=$!
trap 'kill "$pf" 2>/dev/null || true' EXIT
# Wait for "Forwarding from 127.0.0.1:18080" before running:
MANAGED_PORT=18080 bash check.sh
kill "$pf"; wait "$pf" || true; trap - EXIT
```

Record this as **managed HTTP routing to a guarded backend**. The gRPC
policy lives in the independent agentgateway pod, not in the managed listener.
Port-forward does not validate inbound DNS, a public/private external address,
or inbound TLS. The progressive output gate is tested separately on the
standalone listener, not on this optional managed hop.

## 4. Real model (optional; real requests can be billable)

Set `MODEL_HOST` to the **hostname only** of the authorized HTTPS endpoint,
not the `/v1` URL. Use a rotated key. Use either `api-key` or `Authorization`
(the latter prepends `Bearer `). No key enters Helm values, git, or shell history:

```bash
export MODEL_HOST MODEL_AUTH_HEADER=api-key
set +x
read -rsp 'Rotated model key: ' KEY; echo
printf %s "$KEY" | kubectl -n guardrail-demo create secret generic guard-demo-model \
  --from-file=key=/dev/stdin
unset KEY
bash cloud.sh deploy
bash cloud.sh model
```

If the Secret already exists, use that reference (key `key`) rather than
overwriting it. A pod-local client reads the mounted Secret, discovers a model
using `/v1/models` (or set `MODEL_ID` to select one), and compares direct and
guarded buffered/SSE output without printing either response. The relay fixes
the upstream host, sets SNI, verifies the server certificate and disables
response buffering. Its real-model listener is loopback-only. A missing direct
marker is inconclusive, **not** a redaction pass. Native error bodies are
intentionally not covered by the success-response redaction guarantee.

## Cleanup and evidence

```bash
helm uninstall guard-demo -n guardrail-demo
# Only if you created these:
kubectl -n guardrail-demo delete httproute guard-demo-routing-only --ignore-not-found
kubectl -n guardrail-demo delete secret guard-demo-model --ignore-not-found
```

Keep separate results for (1) controller/version/API and native capability,
(2) optional managed routing, (3) standalone controlled fixtures, (4) real
model and outbound TLS, and (5) inbound DNS/TLS (not tested here). This chart
was run on disposable **kind v1.32.0**, with the official agentgateway v1.8.1
container and the PR's processor source over cached dependencies. Standalone
fixture checks passed; this is **not** an ACR build, AKS test, managed listener
test or live-model test.

## AKS validation — 2026-12-03

Environment: AKS `aks-kaito-guardrail-demo`, Kubernetes 1.36.5,
agentgateway v1.8.1, processor commit `e73deac`.
Real model: AIManager-hosted `google/gemma-4-E4B-it`.

Passed on AKS:
- Safe output, buffered redaction and HTTP 403 blocking.
- Cross-event SSE redaction and approved output before upstream EOF.
- Missing-DONE handling and unavailable-processor failure closure.
- Real-model buffered and SSE redaction, with direct-response baselines.
- Explicit chunked JSON redaction regression.

The real-model buffered path initially disconnected. Removing
Transfer-Encoding when replacing the buffered body resolved the observed
failure. The ACR build command was also corrected to run in its staged
build context.

Managed App Routing integration, external ingress DNS/TLS and production
performance were not validated.
