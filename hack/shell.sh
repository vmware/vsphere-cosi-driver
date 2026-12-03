#!/usr/bin/env bash

# Source this file from an interactive shell:
#
#   source hack/shell.sh
#
# The helpers are read-only. Secret listings show metadata only; use
# `cosi-secret-describe` when inspecting a particular Secret.

if [[ "${BASH_SOURCE[0]:-}" == "$0" ]]; then
  printf 'This file must be sourced: source %s\n' "$0" >&2
  exit 1
fi

: "${COSI_NAMESPACE:=vmware-system-cosi}"
: "${COSI_CONTROLLER_NAMESPACE:=kube-system}"
: "${COSI_GROUP:=objectstorage.k8s.io}"
: "${COSI_DRIVER_DEPLOYMENT:=vsphere-cosi-controller}"
: "${COSI_DRIVER_SELECTOR:=app=vsphere-cosi-controller}"
: "${COSI_DRIVER_CONTAINER:=vsphere-cosi-controller}"
: "${COSI_SIDECAR_CONTAINER:=objectstorage-provisioner-sidecar}"
: "${COSI_CONTROLLER_DEPLOYMENT:=cosi-controller}"
: "${COSI_CONTROLLER_SELECTOR:=app=cosi-controller}"
: "${VBOSS_METADATA_SELECTOR:=app=object-store-metadata}"
: "${VBOSS_METADATA_CONTAINER:=object-store-metadata}"
: "${VBOSS_DATA_SELECTOR:=app=object-store-data}"
: "${VBOSS_DATA_CONTAINER:=object-store-data}"
: "${COSI_LOG_TAIL:=200}"

# Override these if the cluster uses a different API registration.
: "${COSI_BUCKETCLASS_RESOURCE:=bucketclasses.${COSI_GROUP}}"
: "${COSI_BUCKETCLAIM_RESOURCE:=bucketclaims.${COSI_GROUP}}"
: "${COSI_BUCKETACCESSCLASS_RESOURCE:=bucketaccessclasses.${COSI_GROUP}}"
: "${COSI_BUCKETACCESS_RESOURCE:=bucketaccesses.${COSI_GROUP}}"
: "${COSI_BUCKET_RESOURCE:=buckets.${COSI_GROUP}}"
: "${VBOSS_GROUP:=objectstore.vsan.broadcom.com}"
: "${VBOSS_OBJECTSTORE_RESOURCE:=objectstores.${VBOSS_GROUP}}"
: "${VBOSS_REPLICATION_RESOURCE:=objectstorereplications.${VBOSS_GROUP}}"
: "${VBOSS_METADATA_RECOVERY_RESOURCE:=metadatarecoveries.${VBOSS_GROUP}}"
: "${VBOSS_MDR_MANAGER_RESOURCE:=mdresiliencymanagers.${VBOSS_GROUP}}"
: "${VBOSS_SHARD_MAP_RESOURCE:=shardmaps.${VBOSS_GROUP}}"

cosi_kubectl() {
  if ! command -v kubectl >/dev/null 2>&1; then
    printf 'kubectl is required but was not found in PATH\n' >&2
    return 127
  fi

  # kubectl automatically uses KUBECONFIG and that file's current context.
  command kubectl "$@"
}

cosi_crds() {
  cosi_kubectl get crd \
    -o 'custom-columns=NAME:.metadata.name,GROUP:.spec.group,SCOPE:.spec.scope' \
    | command grep -Ei 'objectstorage|objectstore|bucket' || true
}

cosi_api_resources() {
  cosi_kubectl api-resources --api-group="$COSI_GROUP" "$@"
}

vboss_crds() {
  cosi_kubectl get crd \
    -o 'custom-columns=NAME:.metadata.name,GROUP:.spec.group,SCOPE:.spec.scope' \
    | command grep -F "$VBOSS_GROUP" || true
}

vboss_api_resources() {
  cosi_kubectl api-resources --api-group="$VBOSS_GROUP" "$@"
}

cosi_crs() {
  printf '\n=== BucketClass (cluster scoped) ===\n'
  cosi_kubectl get "$COSI_BUCKETCLASS_RESOURCE" -o wide "$@"
  printf '\n=== BucketClaim (all namespaces) ===\n'
  cosi_kubectl get "$COSI_BUCKETCLAIM_RESOURCE" --all-namespaces -o wide "$@"
  printf '\n=== BucketAccessClass (cluster scoped) ===\n'
  cosi_kubectl get "$COSI_BUCKETACCESSCLASS_RESOURCE" -o wide "$@"
  printf '\n=== BucketAccess (all namespaces) ===\n'
  cosi_kubectl get "$COSI_BUCKETACCESS_RESOURCE" --all-namespaces -o wide "$@"
  printf '\n=== Bucket (cluster scoped) ===\n'
  cosi_kubectl get "$COSI_BUCKET_RESOURCE" -o wide "$@"
}

vboss_crs() {
  printf '\n=== ObjectStore (all namespaces) ===\n'
  cosi_kubectl get "$VBOSS_OBJECTSTORE_RESOURCE" --all-namespaces -o wide "$@"
  printf '\n=== ObjectStoreReplication (all namespaces) ===\n'
  cosi_kubectl get "$VBOSS_REPLICATION_RESOURCE" --all-namespaces -o wide "$@"
  printf '\n=== MetadataRecovery (all namespaces) ===\n'
  cosi_kubectl get "$VBOSS_METADATA_RECOVERY_RESOURCE" --all-namespaces -o wide "$@"
  printf '\n=== MDResiliencyManager (all namespaces) ===\n'
  cosi_kubectl get "$VBOSS_MDR_MANAGER_RESOURCE" --all-namespaces -o wide "$@"
  printf '\n=== ShardMap (all namespaces) ===\n'
  cosi_kubectl get "$VBOSS_SHARD_MAP_RESOURCE" --all-namespaces -o wide "$@"
}

cosi_secrets() {
  cosi_kubectl get secrets -n "$COSI_NAMESPACE" \
    -o 'custom-columns=NAME:.metadata.name,TYPE:.type,AGE:.metadata.creationTimestamp' "$@"
}

cosi_secret_describe() {
  if [[ $# -eq 0 ]]; then
    printf 'usage: cosi-describe-secret SECRET_NAME [kubectl describe options]\n' >&2
    return 2
  fi
  local name="$1"
  shift
  cosi_kubectl describe secret "$name" -n "$COSI_NAMESPACE" "$@"
}

cosi_service_secrets() {
  cosi_kubectl get secrets --all-namespaces \
    -o 'custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,TYPE:.type,AGE:.metadata.creationTimestamp' \
    | command grep -E 'svc-cosi-|cosi-cred-' || true
}

cosi_status() {
  printf '\n=== Driver deployment ===\n'
  cosi_kubectl get deployment "$COSI_DRIVER_DEPLOYMENT" -n "$COSI_NAMESPACE" -o wide
  printf '\n=== Driver pods ===\n'
  cosi_kubectl get pods -n "$COSI_NAMESPACE" -l "$COSI_DRIVER_SELECTOR" -o wide
  printf '\n=== Driver leases ===\n'
  cosi_kubectl get leases -n "$COSI_NAMESPACE" -o wide
  printf '\n=== Recent driver events ===\n'
  cosi_kubectl get events -n "$COSI_NAMESPACE" --sort-by=.lastTimestamp
}

cosi_pods() {
  cosi_kubectl get pods -n "$COSI_NAMESPACE" -l "$COSI_DRIVER_SELECTOR" -o wide "$@"
}

cosi_events() {
  cosi_kubectl get events -n "$COSI_NAMESPACE" --sort-by=.lastTimestamp "$@"
}

cosi_events_all() {
  cosi_kubectl get events --all-namespaces --sort-by=.lastTimestamp "$@"
}

cosi_logs() {
  cosi_kubectl logs -n "$COSI_NAMESPACE" -l "$COSI_DRIVER_SELECTOR" \
    --all-containers --prefix --tail="$COSI_LOG_TAIL" "$@"
}

cosi_logs_follow() {
  cosi_logs --follow "$@"
}

cosi_sidecar_logs() {
  cosi_kubectl logs -n "$COSI_NAMESPACE" -l "$COSI_DRIVER_SELECTOR" \
    --container="$COSI_SIDECAR_CONTAINER" --prefix --tail="$COSI_LOG_TAIL" "$@"
}

cosi_controller_logs() {
  cosi_kubectl logs -n "$COSI_CONTROLLER_NAMESPACE" -l "$COSI_CONTROLLER_SELECTOR" \
    --all-containers --prefix --tail="$COSI_LOG_TAIL" "$@"
}

vboss_pods() {
  if [[ $# -eq 0 ]]; then
    printf 'usage: vboss-pods OBJECTSTORE_NAMESPACE [kubectl options]\n' >&2
    return 2
  fi
  local namespace="$1"
  shift
  cosi_kubectl get pods -n "$namespace" -o wide "$@"
}

vboss_logs() {
  if [[ $# -eq 0 ]]; then
    printf 'usage: vboss-logs OBJECTSTORE_NAMESPACE [POD_NAME] [kubectl logs options]\n' >&2
    return 2
  fi
  local namespace="$1"
  shift
  if [[ $# -gt 0 && "$1" != -* ]]; then
    local pod="$1"
    shift
    cosi_kubectl logs -n "$namespace" "$pod" \
      --container="$VBOSS_METADATA_CONTAINER" --prefix --tail="$COSI_LOG_TAIL" "$@"
    return
  fi
  cosi_kubectl logs -n "$namespace" -l "$VBOSS_METADATA_SELECTOR" \
    --container="$VBOSS_METADATA_CONTAINER" --prefix --tail="$COSI_LOG_TAIL" "$@"
}

vboss_data_logs() {
  if [[ $# -eq 0 ]]; then
    printf 'usage: vboss-data-logs OBJECTSTORE_NAMESPACE [POD_NAME] [kubectl logs options]\n' >&2
    return 2
  fi
  local namespace="$1"
  shift
  if [[ $# -gt 0 && "$1" != -* ]]; then
    local pod="$1"
    shift
    cosi_kubectl logs -n "$namespace" "$pod" \
      --container="$VBOSS_DATA_CONTAINER" --prefix --tail="$COSI_LOG_TAIL" "$@"
    return
  fi
  cosi_kubectl logs -n "$namespace" -l "$VBOSS_DATA_SELECTOR" \
    --container="$VBOSS_DATA_CONTAINER" --prefix --tail="$COSI_LOG_TAIL" "$@"
}

cosi_pod_logs() {
  if [[ $# -eq 0 ]]; then
    printf 'usage: cosi-pod-logs POD_NAME [CONTAINER_NAME] [kubectl logs options]\n' >&2
    return 2
  fi
  local pod="$1"
  shift
  if [[ $# -gt 0 && "$1" != -* ]]; then
    local container="$1"
    shift
    cosi_kubectl logs -n "$COSI_NAMESPACE" "$pod" --container="$container" \
      --prefix --tail="$COSI_LOG_TAIL" "$@"
    return
  fi
  cosi_kubectl logs -n "$COSI_NAMESPACE" "$pod" --all-containers \
    --prefix --tail="$COSI_LOG_TAIL" "$@"
}

cosi_get_cluster_resource() {
  if [[ $# -lt 2 ]]; then
    printf 'usage: RESOURCE NAME [kubectl get options]\n' >&2
    return 2
  fi
  local resource="$1"
  local name="$2"
  shift 2
  cosi_kubectl get "$resource" "$name" "$@"
}

cosi_get_namespaced_resource() {
  if [[ $# -lt 2 ]]; then
    printf 'usage: RESOURCE NAMESPACE/NAME [kubectl get options]\n' >&2
    return 2
  fi
  local resource="$1"
  local reference="$2"
  shift 2
  local namespace
  local name
  if [[ "$reference" == */* ]]; then
    namespace="${reference%%/*}"
    name="${reference#*/}"
  elif [[ $# -gt 0 ]]; then
    namespace="$reference"
    name="$1"
    shift
  else
    printf 'use NAMESPACE/NAME or NAMESPACE NAME\n' >&2
    return 2
  fi
  cosi_kubectl get "$resource" "$name" -n "$namespace" "$@"
}

cosi_get_secret() {
  if [[ $# -eq 0 ]]; then
    printf 'usage: cosi-get-secret SECRET_NAME [kubectl get options]\n' >&2
    return 2
  fi
  local name="$1"
  shift
  cosi_kubectl get secret "$name" -n "$COSI_NAMESPACE" "$@"
}

cosi_help() {
  cat <<'EOF'
COSI shell helpers (read-only)

Configuration:
  KUBECONFIG=/path/to/admin.yaml        standard kubectl kubeconfig override
  COSI_NAMESPACE=vmware-system-cosi     driver and service Secret namespace
  COSI_LOG_TAIL=200                     default log lines per container

Discovery:
  cosi-context       show the selected kubectl context
  cosi-list-crds     list COSI-related CRDs
  cosi-list-api      list objectstorage.k8s.io API resources
  cosi-list-crs      list all COSI CRs, including intermediate Buckets
  vboss-list-crds    list ObjectStore-related CRDs
  vboss-list-api     list objectstore.vsan.broadcom.com API resources
  vboss-list-crs     list all ObjectStore CRs

List resources:
  cosi-list-bucketclasses
                     list BucketClasses
  cosi-list-bucketclaims
                     list BucketClaims in every namespace
  cosi-list-bucketaccessclasses
                     list BucketAccessClasses
  cosi-list-bucketaccesses
                     list BucketAccess objects in every namespace
  cosi-list-buckets   list intermediate Buckets
  cosi-list-secrets   list Secret metadata in the driver namespace
  cosi-list-service-secrets
                      find svc-cosi-* and cosi-cred-* Secrets cluster-wide

Get one resource:
  cosi-get-crd NAME
  cosi-get-bucketclass NAME
  cosi-get-bucketclaim NAMESPACE/NAME
  cosi-get-bucketaccessclass NAME
  cosi-get-bucketaccess NAMESPACE/NAME
  cosi-get-bucket NAME
  vboss-get-crd NAME
  vboss-get-objectstore NAMESPACE/NAME
  vboss-get-replication NAMESPACE/NAME
  vboss-get-metadata-recovery NAMESPACE/NAME
  vboss-get-mdr-manager NAMESPACE/NAME
  vboss-get-shardmap NAMESPACE/NAME
  cosi-get-secret NAME
  cosi-describe-secret NAME
                     describe one Secret without printing its data values

Health and logs:
  cosi-status         deployment, pods, leases, and recent events
  cosi-list-pods      driver pods
  cosi-list-events    driver-namespace events
  cosi-list-events-all
                     events in every namespace
  cosi-logs           recent driver and sidecar logs
  cosi-logs-follow    follow driver and sidecar logs
  cosi-sidecar-logs   recent sidecar logs only
  cosi-controller-logs
                     recent upstream COSI controller logs
  vboss-list-pods NAMESPACE
                     list ObjectStore pods
  vboss-logs NAMESPACE [POD]
                     metadata logs showing IAM/bucket provisioning
  vboss-data-logs NAMESPACE [POD]
                     data-plane logs showing bucket/object activity
  cosi-pod-logs POD [CONTAINER]
                     logs for one driver pod

Get commands accept either `NAMESPACE/NAME` or `NAMESPACE NAME` for namespaced
resources. Use `cosi-kubectl` for arbitrary read-only kubectl inspection.

Example for the smoke-test ObjectStore:
  vboss-logs smoke-os-1-ns --since=10m
  vboss-data-logs smoke-os-1-ns --since=10m
EOF
}

# Remove names from earlier revisions when this file is sourced again.
for old_alias in \
  cosi-k cosi-context cosi-crd cosi-crds cosi-api cosi-api-resources cosi-cr \
  vboss-crd vboss-crds vboss-api vboss-api-resources vboss-cr \
  cosi-bc cosi-claims cosi-bac cosi-access cosi-bucketclasses cosi-bucketclaims \
  cosi-bucketaccessclasses cosi-bucketaccesses cosi-buckets cosi-secret cosi-secrets \
  cosi-secret-describe cosi-service-secrets cosi-status cosi-pods cosi-events \
  cosi-events-all cosi-logs cosi-logs-follow cosi-sidecar-logs cosi-controller-logs \
  vboss-pods vboss-logs vboss-data-logs cosi-pod-logs cosi-help \
  cosi-kubectl cosi-get-context cosi-get-crd cosi-get-crds cosi-get-api cosi-get-crs \
  vboss-get-crd vboss-get-crds vboss-get-api vboss-get-crs \
  cosi-get-bucketclass cosi-get-bucketclasses cosi-get-bucketclaim cosi-get-bucketclaims \
  cosi-get-bucketaccessclass cosi-get-bucketaccessclasses cosi-get-bucketaccess cosi-get-bucketaccesses \
  cosi-get-bucket cosi-get-buckets cosi-get-secret cosi-get-secrets cosi-describe-secret \
  cosi-get-service-secrets cosi-list-context cosi-list-crd cosi-list-crds cosi-list-api \
  cosi-list-crs cosi-list-bucketclasses cosi-list-bucketclaims cosi-list-bucketaccessclasses \
  cosi-list-bucketaccesses cosi-list-buckets cosi-list-secrets cosi-list-service-secrets \
  cosi-list-pods cosi-list-events cosi-list-events-all vboss-list-crds vboss-list-api \
  vboss-list-crs vboss-list-objectstores vboss-list-replications vboss-list-metadata-recoveries \
  vboss-list-mdr-managers vboss-list-shardmaps vboss-list-pods vboss-get-objectstore \
  vboss-get-replication vboss-get-metadata-recovery vboss-get-mdr-manager vboss-get-shardmap; do
  unalias "$old_alias" 2>/dev/null || true
done

alias cosi-kubectl='cosi_kubectl'
alias cosi-context='cosi_kubectl config current-context'
alias cosi-list-crds='cosi_crds'
alias cosi-list-api='cosi_api_resources'
alias cosi-list-crs='cosi_crs'
alias vboss-list-crds='vboss_crds'
alias vboss-list-api='vboss_api_resources'
alias vboss-list-crs='vboss_crs'
alias cosi-list-bucketclasses='cosi_kubectl get "$COSI_BUCKETCLASS_RESOURCE" -o wide'
alias cosi-list-bucketclaims='cosi_kubectl get "$COSI_BUCKETCLAIM_RESOURCE" --all-namespaces -o wide'
alias cosi-list-bucketaccessclasses='cosi_kubectl get "$COSI_BUCKETACCESSCLASS_RESOURCE" -o wide'
alias cosi-list-bucketaccesses='cosi_kubectl get "$COSI_BUCKETACCESS_RESOURCE" --all-namespaces -o wide'
alias cosi-list-buckets='cosi_kubectl get "$COSI_BUCKET_RESOURCE" -o wide'
alias vboss-list-objectstores='cosi_kubectl get "$VBOSS_OBJECTSTORE_RESOURCE" --all-namespaces -o wide'
alias vboss-list-replications='cosi_kubectl get "$VBOSS_REPLICATION_RESOURCE" --all-namespaces -o wide'
alias vboss-list-metadata-recoveries='cosi_kubectl get "$VBOSS_METADATA_RECOVERY_RESOURCE" --all-namespaces -o wide'
alias vboss-list-mdr-managers='cosi_kubectl get "$VBOSS_MDR_MANAGER_RESOURCE" --all-namespaces -o wide'
alias vboss-list-shardmaps='cosi_kubectl get "$VBOSS_SHARD_MAP_RESOURCE" --all-namespaces -o wide'
alias cosi-list-secrets='cosi_secrets'
alias cosi-list-service-secrets='cosi_service_secrets'
alias cosi-get-crd='cosi_get_cluster_resource crd'
alias cosi-get-bucketclass='cosi_get_cluster_resource "$COSI_BUCKETCLASS_RESOURCE"'
alias cosi-get-bucketclaim='cosi_get_namespaced_resource "$COSI_BUCKETCLAIM_RESOURCE"'
alias cosi-get-bucketaccessclass='cosi_get_cluster_resource "$COSI_BUCKETACCESSCLASS_RESOURCE"'
alias cosi-get-bucketaccess='cosi_get_namespaced_resource "$COSI_BUCKETACCESS_RESOURCE"'
alias cosi-get-bucket='cosi_get_cluster_resource "$COSI_BUCKET_RESOURCE"'
alias vboss-get-crd='cosi_get_cluster_resource crd'
alias vboss-get-objectstore='cosi_get_namespaced_resource "$VBOSS_OBJECTSTORE_RESOURCE"'
alias vboss-get-replication='cosi_get_namespaced_resource "$VBOSS_REPLICATION_RESOURCE"'
alias vboss-get-metadata-recovery='cosi_get_namespaced_resource "$VBOSS_METADATA_RECOVERY_RESOURCE"'
alias vboss-get-mdr-manager='cosi_get_namespaced_resource "$VBOSS_MDR_MANAGER_RESOURCE"'
alias vboss-get-shardmap='cosi_get_namespaced_resource "$VBOSS_SHARD_MAP_RESOURCE"'
alias cosi-get-secret='cosi_get_secret'
alias cosi-describe-secret='cosi_secret_describe'
alias cosi-status='cosi_status'
alias cosi-list-pods='cosi_pods'
alias cosi-list-events='cosi_events'
alias cosi-list-events-all='cosi_events_all'
alias cosi-logs='cosi_logs'
alias cosi-logs-follow='cosi_logs_follow'
alias cosi-sidecar-logs='cosi_sidecar_logs'
alias cosi-controller-logs='cosi_controller_logs'
alias vboss-list-pods='vboss_pods'
alias vboss-logs='vboss_logs'
alias vboss-data-logs='vboss_data_logs'
alias cosi-pod-logs='cosi_pod_logs'
alias cosi-help='cosi_help'
