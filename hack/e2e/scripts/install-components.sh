#!/usr/bin/env bash
# ---------------------------------------------------------------------------
# install-components.sh — Install all E2E components onto the AKS cluster.
#
# Phase 1 (parallel): KAITO, GAIE CRDs, gpu-node-mocker, productionstack
#                     (umbrella chart bundling body-based-routing,
#                     keda-kaito-scaler, and llm-gateway-auth).
#
# Per-namespace shared resources (Gateway, HTTPRoute, AuthorizationPolicy,
# APIKey CR, etc.) are provisioned per-test via charts/modelharness.
#
# Required env vars (set by caller, e.g. run-e2e-local.sh or CI):
#   SHADOW_CONTROLLER_IMAGE    — gpu-node-mocker image (default: ghcr.io/kaito-project/gpu-node-mocker:latest)
#   STATUS_REPORTER_IMAGE      — productionstack-status-reporter image
#                                (default: ghcr.io/kaito-project/productionstack-status-reporter:latest)
#   KEDA_KAITO_SCALER_IMAGE    — keda-kaito-scaler image, <registry>/<repository>:<tag>
#                                (default: ghcr.io/kaito-project/keda-kaito-scaler:<chart appVersion without "v">)
#   INSTALL_PARALLEL           — set to "0" to disable parallelism (default: 1)
#
# llm-gateway-apikey chart version + image tag are pinned by
# charts/productionstack/Chart.yaml (chart dep) and the upstream chart's
# appVersion respectively — bump by editing Chart.yaml and re-running
# `helm dependency update charts/productionstack`.
# ---------------------------------------------------------------------------
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

SHADOW_CONTROLLER_IMAGE="${SHADOW_CONTROLLER_IMAGE:-ghcr.io/kaito-project/gpu-node-mocker:latest}"
STATUS_REPORTER_IMAGE="${STATUS_REPORTER_IMAGE:-ghcr.io/kaito-project/productionstack-status-reporter:latest}"
# The keda-kaito-scaler chart pins its MCR image, which is published some
# time after the upstream release; E2E pulls the same version from ghcr
# (published at release time, tagged without the "v" prefix) so a chart bump
# can be tested before the MCR mirror catches up.
KEDA_KAITO_SCALER_CHART_VERSION="$(sed -n 's/^appVersion: *"\{0,1\}v\{0,1\}\([^"]*\)"\{0,1\} *$/\1/p' \
  "${SCRIPT_DIR}/../../../charts/productionstack/charts/keda-kaito-scaler/Chart.yaml")"
KEDA_KAITO_SCALER_IMAGE="${KEDA_KAITO_SCALER_IMAGE:-ghcr.io/kaito-project/keda-kaito-scaler:${KEDA_KAITO_SCALER_CHART_VERSION}}"
INSTALL_PARALLEL="${INSTALL_PARALLEL:-1}"
E2E_PROVIDER="${E2E_PROVIDER:-azure}"

# shellcheck source=lib-provider.sh
source "${SCRIPT_DIR}/lib-provider.sh"

# shellcheck source=lib-parallel.sh
source "${SCRIPT_DIR}/lib-parallel.sh"

# Node-provisioner selection (decoupled from real-vs-mocked):
#   KAITO_NODE_PROVISIONER — azure-gpu-provisioner | karpenter (default karpenter).
#   ENABLE_NODE_MOCKER     — true (default): deploy gpu-node-mocker, which fakes
#                            the selected flow; false: use the real provisioner.
NODE_PROVISIONER="${KAITO_NODE_PROVISIONER:-karpenter}"
ENABLE_NODE_MOCKER="${ENABLE_NODE_MOCKER:-true}"

# Karpenter NodeClass selection (karpenter mode only):
#   KAITO_NODE_CLASS — mock (default) | azure.
#     mock  → karpenter.kaito.sh/MockNodeClass, a kind ONLY gpu-node-mocker
#             recognizes. A real Karpenter provider cannot resolve it and skips
#             any NodePool referencing it, so the mocker can run alongside real
#             karpenter. This is the default.
#     azure → the real karpenter.azure.com/AKSNodeClass (use when mocking the
#             real Azure node class end to end).
# Both KAITO (its NodePool nodeClassRef + the NodeClass objects it creates) and
# gpu-node-mocker (the NodeClass it watches / discovery-checks) are pointed at
# the SAME GVK below so they agree on the node class.
# KARPENTER_PROVIDER selects which key under the chart's `karpenterProviders`
# map KAITO reads (`karpenterProvider`). The mock node class lives under its own
# `mock` key so it never collides with the chart-default `azure` provider.
KAITO_NODE_CLASS="${KAITO_NODE_CLASS:-mock}"
case "${KAITO_NODE_CLASS}" in
  mock)
    KARPENTER_PROVIDER="mock"
    NODE_CLASS_GROUP="karpenter.kaito.sh"
    NODE_CLASS_KIND="MockNodeClass"
    NODE_CLASS_VERSION="v1alpha1"
    NODE_CLASS_RESOURCE="mocknodeclasses"
    ;;
  azure)
    KARPENTER_PROVIDER="azure"
    NODE_CLASS_GROUP="karpenter.azure.com"
    NODE_CLASS_KIND="AKSNodeClass"
    NODE_CLASS_VERSION="v1beta1"
    NODE_CLASS_RESOURCE="aksnodeclasses"
    ;;
  *)
    echo "Invalid KAITO_NODE_CLASS='${KAITO_NODE_CLASS}'. Must be 'mock' or 'azure'." >&2
    exit 1
    ;;
esac

echo "=== Component versions ==="
echo "  E2E_PROVIDER:              ${E2E_PROVIDER}"
echo "  NODE_PROVISIONER:          ${NODE_PROVISIONER}"
echo "  ENABLE_NODE_MOCKER:        ${ENABLE_NODE_MOCKER}"
echo "  KAITO_NODE_CLASS:          ${KAITO_NODE_CLASS} (${NODE_CLASS_GROUP}/${NODE_CLASS_VERSION} ${NODE_CLASS_KIND})"
echo "  KEDA_NAMESPACE:            ${KEDA_NAMESPACE}"
echo "  SHADOW_CONTROLLER_IMAGE:   ${SHADOW_CONTROLLER_IMAGE}"
echo "  STATUS_REPORTER_IMAGE:     ${STATUS_REPORTER_IMAGE}"
echo "  KEDA_KAITO_SCALER_IMAGE:   ${KEDA_KAITO_SCALER_IMAGE}"
echo "  INSTALL_PARALLEL:          ${INSTALL_PARALLEL}"
echo ""

# Path to the in-tree productionstack umbrella chart (repo-root-relative).
PRODUCTIONSTACK_CHART_DIR="${SCRIPT_DIR}/../../../charts/productionstack"

# Ensure helm is available.
if ! command -v helm &>/dev/null; then
  echo "Installing helm..."
  curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-4 | bash
fi

# ── KAITO chart resolution ────────────────────────────────────────────────
# KAITO is always installed from the latest main-branch chart cloned from
# https://github.com/kaito-project/kaito.git. The published Helm chart lags
# main (e.g. `nodeProvisioner` / the Karpenter node-class args land on main
# first), so cloning keeps install behavior consistent across provisioners.

prepare_managed_kaito_crds() {
  # AKS owns inferencepools.inference.networking.k8s.io and rejects any
  # create/update attempt, including Helm's CRD install. Install the NodeClaim
  # CRD separately, then skip the chart's crds/ directory.
  if ! kubectl get crd nodeclaims.karpenter.sh >/dev/null 2>&1; then
    kubectl apply --server-side \
      -f "${KAITO_CHART_REF}/crds/karpenter.sh_nodeclaims.yaml"
  fi
  kubectl wait --for=condition=Established \
    crd/nodeclaims.karpenter.sh --timeout=60s
  KAITO_HELM_ARGS+=(--skip-crds)
}

# retry_az_on_error retries `az` up to 6 times, attempt*delay seconds apart, while its error matches pattern.
retry_az_on_error() {
  local pattern="$1" delay="$2" reason="$3" attempt output exit_code
  shift 3
  for attempt in 1 2 3 4 5 6; do
    if output=$(az "$@" --only-show-errors 2>&1); then
      printf '%s\n' "${output}"
      return 0
    else
      exit_code=$?
    fi
    printf '%s\n' "${output}" >&2
    if ! grep -Eq "${pattern}" <<< "${output}" || [[ "${attempt}" == 6 ]]; then
      return "${exit_code}"
    fi
    echo "${reason} (attempt ${attempt}/6); retrying in $((attempt * delay))s..." >&2
    sleep "$((attempt * delay))"
  done
}

retry_azure_identity_not_found() {
  retry_az_on_error '^ERROR: \((Resource)?NotFound\)' 10 "Identity operation not yet available" "$@"
}

# AKS rejects a cluster update while another operation, such as its own post-create add-on update, runs.
retry_aks_operation_in_progress() {
  retry_az_on_error '^ERROR: \(OperationNotAllowed\) .*in-progress' 60 \
    "Another operation is in progress on the cluster" "$@"
}

prepare_model_streaming() {
  local namespace="${E2E_MODEL_STREAMING_NAMESPACE:?Set E2E_MODEL_STREAMING_NAMESPACE}"
  local storage_class="kaito-model-mirror"
  local service_account="kaito-model-streamer"
  local identity_name="kaito-model-streamer"
  local storage_account identity_json identity_client_id identity_principal_id storage_scope oidc_issuer control_plane_id
  local subscription="${AZURE_SUBSCRIPTION_ID:?Set AZURE_SUBSCRIPTION_ID}"
  storage_account="kaitomm$(printf '%s' "${CLUSTER_NAME}" | openssl dgst -sha256 | awk '{print substr($NF,1,16)}')"

  echo "=== Preparing ModelMirror and ModelStreaming (${namespace}) ==="
  # setup-cluster.sh enables these at create time; only a cluster created without them is updated.
  if [[ "$(az aks show --subscription "${subscription}" \
      --resource-group "${RESOURCE_GROUP}" --name "${CLUSTER_NAME}" --output tsv \
      --query 'storageProfile.blobCsiDriver.enabled && oidcIssuerProfile.enabled && securityProfile.workloadIdentity.enabled')" == "true" ]]; then
    echo "  Blob CSI, OIDC issuer, and workload identity already enabled"
  else
    echo "  Enabling Blob CSI, OIDC issuer, and workload identity"
    retry_aks_operation_in_progress aks update --subscription "${subscription}" \
      --resource-group "${RESOURCE_GROUP}" --name "${CLUSTER_NAME}" \
      --enable-blob-driver --enable-oidc-issuer --enable-workload-identity \
      --yes --output none
  fi
  echo "  Creating model mirror storage account ${storage_account}"
  # New accounts already default to false, but an Azure Policy on the E2E subscription denies a
  # create request that does not set allowBlobPublicAccess explicitly.
  az storage account create --subscription "${subscription}" \
    --resource-group "${RESOURCE_GROUP}" --name "${storage_account}" \
    --location "${LOCATION}" --sku Premium_LRS --kind BlockBlobStorage \
    --https-only true --allow-shared-key-access false --allow-blob-public-access false \
    --output none
  echo "  Creating streaming identity ${identity_name}"
  identity_json=$(retry_azure_identity_not_found identity create --subscription "${subscription}" \
    --resource-group "${RESOURCE_GROUP}" --name "${identity_name}" --output json)
  identity_client_id=$(jq -er '.clientId | select(type == "string" and length > 0)' <<< "${identity_json}")
  identity_principal_id=$(jq -er '.principalId | select(type == "string" and length > 0)' <<< "${identity_json}")
  storage_scope="/subscriptions/${subscription}/resourceGroups/${RESOURCE_GROUP}/providers/Microsoft.Storage/storageAccounts/${storage_account}"
  echo "  Granting streaming identity access to model blobs"
  az role assignment create --subscription "${subscription}" \
    --assignee-object-id "${identity_principal_id}" --assignee-principal-type ServicePrincipal \
    --role "Storage Blob Data Contributor" --scope "${storage_scope}" --output none
  echo "  Granting AKS control-plane identity access to the storage account"
  control_plane_id=$(az aks show --subscription "${subscription}" \
    --resource-group "${RESOURCE_GROUP}" --name "${CLUSTER_NAME}" --query identity.principalId --output tsv)
  az role assignment create --subscription "${subscription}" \
    --assignee-object-id "${control_plane_id}" --assignee-principal-type ServicePrincipal \
    --role "Storage Account Contributor" --scope "${storage_scope}" --output none
  oidc_issuer=$(az aks show --subscription "${subscription}" \
    --resource-group "${RESOURCE_GROUP}" --name "${CLUSTER_NAME}" --query oidcIssuerProfile.issuerUrl --output tsv)
  echo "  Creating streaming federated credential for ${namespace}/${service_account}"
  retry_azure_identity_not_found identity federated-credential create --subscription "${subscription}" \
    --resource-group "${RESOURCE_GROUP}" --identity-name "${identity_name}" \
    --name model-streaming --issuer "${oidc_issuer}" \
    --subject "system:serviceaccount:${namespace}:${service_account}" \
    --audiences api://AzureADTokenExchange --output none

  echo "  Configuring streaming service account and storage class"
  kubectl create namespace "${namespace}" --dry-run=client --output yaml | kubectl apply -f -
  kubectl create serviceaccount "${service_account}" --namespace "${namespace}" \
    --dry-run=client --output yaml | kubectl apply -f -
  kubectl annotate serviceaccount "${service_account}" --namespace "${namespace}" \
    "azure.workload.identity/client-id=${identity_client_id}" --overwrite
  jq -n --arg name "${storage_class}" --arg rg "${RESOURCE_GROUP}" \
    --arg account "${storage_account}" --arg client "${identity_client_id}" '{
      apiVersion: "storage.k8s.io/v1", kind: "StorageClass", metadata: {name: $name},
      provisioner: "blob.csi.azure.com", allowVolumeExpansion: true, reclaimPolicy: "Delete",
      parameters: {resourceGroup: $rg, storageAccount: $account, protocol: "fuse2",
        skuName: "Premium_LRS", clientID: $client, mountWithWorkloadIdentityToken: "true"},
      mountOptions: ["-o allow_other", "--block-cache", "--block-cache-block-size=16",
        "--block-cache-pool-size=8192", "--block-cache-prefetch=11"]
    }' | kubectl apply -f -
  kubectl rollout status daemonset/csi-blob-node --namespace kube-system --timeout=300s

  KAITO_HELM_ARGS+=(
    --set featureGates.ModelMirror=true
    --set featureGates.ModelStreaming=true
    --set "defaultModelMirrorStorageClass=${storage_class}"
    --set "defaultStreamingServiceAccount=${service_account}"
    # KAITO's default 2-CPU download request often fits no node of the nightly 4-vCPU pool once
    # the stack is installed. Setting only the request also caps the limit at 1, so keep it at 4.
    --set modelMirrorDownloadCPU=1
    --set modelMirrorDownloadCPULimit=4
  )
}

install_kaito() {
  echo "=== Installing KAITO workspace operator (image: nightly-latest) ==="

  echo "  Installing from kaito main branch chart (clone of kaito.git)"
  KAITO_CHART_TMPDIR=$(mktemp -d)
  trap 'rm -rf "${KAITO_CHART_TMPDIR}"' RETURN
  git clone --depth 1 --quiet \
    https://github.com/kaito-project/kaito.git "${KAITO_CHART_TMPDIR}"
  KAITO_CHART_REF="${KAITO_CHART_TMPDIR}/charts/kaito/workspace"

  KAITO_HELM_ARGS=()
  run_provider_hook prepare_kaito_crds
  if [[ "${E2E_MODEL_STREAMING:-false}" == "true" ]]; then
    prepare_model_streaming
  fi

  # Per-model GAIE artifacts are provisioned by charts/modeldeployment; enabling
  # the gate would render a duplicate set of resources via Flux and conflict.
  #
  # In karpenter mode, select the karpenter provider via `karpenterProvider`
  # first, then populate that provider's entry under `karpenterProviders`. The
  # chart looks up `index .Values.karpenterProviders .Values.karpenterProvider`,
  # so `karpenterProvider=${KARPENTER_PROVIDER}` plus
  # karpenterProviders.${KARPENTER_PROVIDER}.{group,kind,version,resourceName,nodeClasses}
  # drive both the controller's --karpenter-node-class-* args and the
  # `kaito-nodeclasses` ConfigMap (one NodeClass CR per nodeClasses entry,
  # NodePool nodeClassRef -> the `default: true` one). So the GVK and the
  # nodeClasses list must match what the mocker watches.
  KAITO_NODE_CLASS_ARGS=()
  if [[ "${NODE_PROVISIONER}" == "karpenter" ]]; then
    KAITO_NODE_CLASS_ARGS=(
      --set "karpenterProvider=${KARPENTER_PROVIDER}"
      --set "karpenterProviders.${KARPENTER_PROVIDER}.group=${NODE_CLASS_GROUP}"
      --set "karpenterProviders.${KARPENTER_PROVIDER}.kind=${NODE_CLASS_KIND}"
      --set "karpenterProviders.${KARPENTER_PROVIDER}.version=${NODE_CLASS_VERSION}"
      --set "karpenterProviders.${KARPENTER_PROVIDER}.resourceName=${NODE_CLASS_RESOURCE}"
    )
    if [[ "${KAITO_NODE_CLASS}" == "mock" ]]; then
      # Define a single mock node class under the `mock` provider key. KAITO
      # creates one MockNodeClass CR named "mock-nodeclass" (default) that
      # gpu-node-mocker marks Ready. The spec is empty because MockNodeClass is
      # schema-less and neither KAITO nor the mocker reads it in mock mode.
      KAITO_NODE_CLASS_ARGS+=(
        --set-json "karpenterProviders.${KARPENTER_PROVIDER}.nodeClasses=[{\"name\":\"mock-nodeclass\",\"default\":true,\"spec\":{}}]"
      )
    fi
  fi

  helm upgrade --install kaito "${KAITO_CHART_REF}" \
    --namespace kaito-system \
    --create-namespace \
    "${KAITO_HELM_ARGS[@]}" \
    --set featureGates.enableInferenceSetController=true \
    --set featureGates.gatewayAPIInferenceExtension=false \
    --set featureGates.enableBaseImageAutoUpgrade=true \
    --set nodeProvisioner="${NODE_PROVISIONER}" \
    "${KAITO_NODE_CLASS_ARGS[@]+"${KAITO_NODE_CLASS_ARGS[@]}"}" \
    --set image.repository=ghcr.io/kaito-project/kaito/workspace \
    --set image.tag=nightly-latest \
    --set image.pullPolicy=Always \
    --wait --timeout=300s

  echo "⏳ Waiting for KAITO controller..."
  kubectl -n kaito-system rollout status deployment -l app.kubernetes.io/name=workspace --timeout=120s || true
  kubectl -n kaito-system wait --for=condition=ready pod -l app.kubernetes.io/name=workspace --timeout=120s || \
    echo "⚠️  KAITO pods not ready yet — continuing (will re-check later)."
}

install_gwie_crds() {
  run_provider_hook install_gwie
}

use_managed_gwie() {
  echo "=== Using AKS-managed GWIE CRDs ==="
}

install_upstream_gwie() {
  # Use server-side apply: the KAITO chart bundles the same GWIE CRDs and
  # client-side apply races between GET → CREATE-if-missing. Server-side
  # apply is a single atomic POST with --force-conflicts taking ownership.
  echo "=== Installing GWIE CRDs ==="
  kubectl apply --server-side --force-conflicts \
    -f "https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/latest/download/manifests.yaml"
}

# ── Node-provisioner install ──────────────────────────────────────────────
# When ENABLE_NODE_MOCKER=true, deploy gpu-node-mocker, which fakes the
# selected ${NODE_PROVISIONER} flow. When false, the real provisioner is used
# instead: karpenter is installed via separate helm steps (CI / make targets)
# and azure-gpu-provisioner is handled by KAITO itself — so there is nothing to
# install in-cluster here.
install_node_provisioner() {
  if [[ "${ENABLE_NODE_MOCKER}" != "true" ]]; then
    echo "=== ENABLE_NODE_MOCKER=false: skipping gpu-node-mocker (using real ${NODE_PROVISIONER}) ==="
    return
  fi

  echo "=== Deploying gpu-node-mocker (GPU node mocker, --node-provisioner=${NODE_PROVISIONER}) ==="
  helm upgrade --install gpu-node-mocker ./charts/gpu-node-mocker \
    --namespace kaito-system \
    --create-namespace \
    --set nodeProvisioner="${NODE_PROVISIONER}" \
    --set nodeClass.group="${NODE_CLASS_GROUP}" \
    --set nodeClass.version="${NODE_CLASS_VERSION}" \
    --set nodeClass.kind="${NODE_CLASS_KIND}" \
    --set nodeClass.resource="${NODE_CLASS_RESOURCE}" \
    --set image.repository="${SHADOW_CONTROLLER_IMAGE%:*}" \
    --set image.tag="${SHADOW_CONTROLLER_IMAGE##*:}"

  # In karpenter mode the mocker discovery-checks nodeclaims.karpenter.sh
  # (shipped by KAITO) plus nodepools.karpenter.sh and the selected NodeClass
  # CRD (mocknodeclasses.karpenter.kaito.sh by default, both shipped by this
  # chart's crds/) at startup and exits if any is not served, so early restarts
  # are expected while the KAITO-owned nodeclaims CRD comes online in parallel.
  echo "⏳ Waiting for gpu-node-mocker (will tolerate restarts while karpenter CRDs come online)..."
  kubectl -n kaito-system rollout status deployment/gpu-node-mocker --timeout=420s || true
}


configure_app_routing_productionstack() {
  PRODUCTIONSTACK_PROVIDER_ARGS=(
    --set cloudprovider=azure
    --set azure.defaultDomain.enabled=true
    --set llm-gateway-apikey.istio.enabled=false
  )
}

install_productionstack() {
  # Umbrella chart at charts/productionstack vendors body-based-routing and
  # keda-kaito-scaler as in-tree subcharts and pulls llm-gateway-apikey
  # from oci://mcr.microsoft.com/aks/kaito/helm as a Helm dependency
  # (no in-tree fork — `helm dependency update` vendors the tarball into
  # charts/productionstack/charts/ at install time).
  #
  # Per-subchart install namespaces (each via the subchart's own
  # `namespaceOverride` value):
  #   * body-based-routing → kaito-system    (inherits the umbrella
  #     release namespace). BBR is a workload-only singleton now: this
  #     subchart renders just the Deployment + Service + RBAC and NO
  #     EnvoyFilter, so it no longer has to live in Istio's root
  #     namespace. The ext_proc EnvoyFilter that injects BBR into each
  #     Gateway's HCM (inserted directly after the ext_authz filters,
  #     giving ext_authz → bbr → ext_proc/epp → router) is
  #     rendered per-namespace by charts/modelharness and scoped to that
  #     namespace's Gateway pod.
  #   * keda-kaito-scaler  → ${KEDA_NAMESPACE}  (co-located with KEDA so
  #     KEDA can resolve the ClusterTriggerAuthentication Secrets it
  #     ships.)
  #   * llm-gateway-apikey → llm-gateway-auth  (upstream chart 0.0.8-alpha+
  #     supports namespaceOverride; the LGA operator + authz control
  #     plane live here, matching where validate-components.sh and the
  #     e2e suite expect them.)
  #
  # The umbrella release itself is installed into `kaito-system`; the
  # release Secret therefore lives in `kaito-system`. `helm uninstall
  # productionstack -n kaito-system` correctly cleans up across all
  # override namespaces because Helm tracks the rendered manifest, not
  # the namespace.
  #
  # Note: the BBR EnvoyFilter rendered per-namespace by
  # charts/modelharness anchors on the auth filters, not on the
  # InferencePool ext_proc, so BBR is in the filter chain even before the
  # namespace's first modeldeployment is installed.

  echo "⏳ Ensuring per-subchart target namespaces exist..."
  kubectl create namespace "${KEDA_NAMESPACE}" --dry-run=client -o yaml | kubectl apply -f -
  kubectl create namespace llm-gateway-auth  --dry-run=client -o yaml | kubectl apply -f -

  PRODUCTIONSTACK_PROVIDER_ARGS=()
  ISTIO_NAMESPACE="${E2E_ISTIO_NAMESPACE}"
  run_provider_hook configure_productionstack

  echo "⏳ Vendoring upstream llm-gateway-apikey OCI dependency..."
  # The llm-gateway-apikey subchart is pulled from oci://mcr.microsoft.com at
  # install time; MCR occasionally resets the TCP connection mid-download
  # ("read: connection reset by peer"), which would otherwise fail the whole
  # phase. Retry a few times with backoff before giving up.
  local attempt
  for attempt in 1 2 3 4 5; do
    if helm dependency update "${PRODUCTIONSTACK_CHART_DIR}"; then
      break
    fi
    if [[ "${attempt}" -eq 5 ]]; then
      echo "❌ helm dependency update failed after ${attempt} attempts." >&2
      return 1
    fi
    echo "⚠️  helm dependency update failed (attempt ${attempt}/5); retrying in $((attempt * 5))s..." >&2
    sleep "$((attempt * 5))"
  done

  echo "=== Installing productionstack umbrella chart ==="
  echo "    body-based-routing → kaito-system (umbrella release namespace)"
  echo "    keda-kaito-scaler  → ${KEDA_NAMESPACE} (image: ${KEDA_KAITO_SCALER_IMAGE})"
  echo "    llm-gateway-apikey → llm-gateway-auth (chart version pinned in Chart.yaml)"
  echo "    productionstack-status-reporter → kube-system (image: ${STATUS_REPORTER_IMAGE})"
  # productionstack-status-reporter control-plane overrides: the reporter's
  # chart defaults target a production AKS topology (aks-istio-system,
  # kaito-workspace namespace). The E2E cluster installs istiod via istioctl
  # into `istio-system` and the KAITO workspace controller (with its local CSI
  # driver) into `kaito-system`, so point the reporter's probes at the E2E
  # namespaces. startupGraceSeconds is shortened so findings surface within the
  # test emit timeouts, and eventRefreshSeconds so the specs can observe an
  # active Event being refreshed and a recovered one going quiet within
  # minutes. modelStreamingEnabled stays true so the E2E ModelMirror specs
  # exercise the ModelMirror downloader against mock ModelMirrors.
  #
  # The keda-kaito-scaler chart renders its image as
  # <registry>/<repository>:<tag>, so KEDA_KAITO_SCALER_IMAGE is split on the
  # first "/" and the last ":".
  local keda_scaler_registry="${KEDA_KAITO_SCALER_IMAGE%%/*}"
  local keda_scaler_path="${KEDA_KAITO_SCALER_IMAGE#*/}"
  helm upgrade --install productionstack "${PRODUCTIONSTACK_CHART_DIR}" \
    --namespace kaito-system \
    --create-namespace \
    --set keda-kaito-scaler.namespaceOverride="${KEDA_NAMESPACE}" \
    --set keda-kaito-scaler.image.registry="${keda_scaler_registry}" \
    --set keda-kaito-scaler.image.repository="${keda_scaler_path%:*}" \
    --set keda-kaito-scaler.image.tag="${keda_scaler_path##*:}" \
    --set llm-gateway-apikey.enabled=true \
    --set llm-gateway-apikey.namespaceOverride=llm-gateway-auth \
    --set productionstack-status-reporter.image.repository="${STATUS_REPORTER_IMAGE%:*}" \
    --set productionstack-status-reporter.image.tag="${STATUS_REPORTER_IMAGE##*:}" \
    --set productionstack-status-reporter.image.pullPolicy=Always \
    --set productionstack-status-reporter.startupGraceSeconds=30 \
    --set productionstack-status-reporter.eventRefreshSeconds=120 \
    --set productionstack-status-reporter.controlPlane.istioNamespace="${ISTIO_NAMESPACE}" \
    --set productionstack-status-reporter.controlPlane.istiodDeployment=istiod \
    --set productionstack-status-reporter.controlPlane.kaitoNamespace=kaito-system \
    --set productionstack-status-reporter.controlPlane.kaitoDeployment=kaito-workspace \
    --set productionstack-status-reporter.controlPlane.kedaNamespace="${KEDA_NAMESPACE}" \
    --set productionstack-status-reporter.controlPlane.kedaScalerNamespace="${KEDA_NAMESPACE}" \
    --set productionstack-status-reporter.controlPlane.localCSIDriver.namespace=kaito-system \
    --set productionstack-status-reporter.controlPlane.weightDownload.modelStreamingEnabled=true \
    "${PRODUCTIONSTACK_PROVIDER_ARGS[@]}" \
    --wait --timeout=600s

  echo "⏳ Waiting for BBR..."
  kubectl -n kaito-system rollout status deployment/body-based-router --timeout=120s 2>/dev/null || \
    kubectl -n kaito-system wait --for=condition=ready pod -l app=body-based-router --timeout=120s 2>/dev/null || \
    echo "⚠️  BBR not ready yet — continuing."

  echo "⏳ Waiting for productionstack-status-reporter..."
  kubectl -n kube-system rollout status \
    deployment -l app.kubernetes.io/name=productionstack-status-reporter --timeout=180s || \
    echo "⚠️  status-reporter not ready yet — continuing."

  echo "⏳ Waiting for keda-kaito-scaler..."
  kubectl -n "${KEDA_NAMESPACE}" rollout status deployment -l app.kubernetes.io/name=keda-kaito-scaler --timeout=180s || true

  echo "⏳ Waiting for apikey-operator..."
  kubectl -n llm-gateway-auth wait --for=condition=Available \
    deployment/apikey-operator --timeout=15m

  echo "⏳ Waiting for apikey-authz..."
  kubectl -n llm-gateway-auth wait --for=condition=Available \
    deployment/apikey-authz --timeout=15m
}

# ── Phased execution ──────────────────────────────────────────────────────
# install_node_provisioner deploys gpu-node-mocker when ENABLE_NODE_MOCKER=true,
# or is a no-op when false (the real provisioner — karpenter via separate helm
# steps, or KAITO's own azure-gpu-provisioner — needs no in-cluster install).
run_phase phase1-base \
  install_kaito \
  install_gwie_crds \
  install_node_provisioner \
  install_productionstack

echo ""
echo "✅ All components installed."

print_timing_summary "install-components.sh timing summary"
