"""Remove smoke-test resources left by an interrupted run.

A killed run leaves BucketAccesses, claims and probe pods behind, and the driver never deletes
objects, so a bucket that still holds one blocks its claim's deletion. Kubernetes resources are
limited to pytest-cosi-* objects created before `before` (the start of this run). Static buckets
are reported for manual cleanup because a name prefix does not establish backend ownership.
"""

import datetime

from kubernetes.client.rest import ApiException

from smoke.support.credentials import read_credentials
from smoke.support.k8s import COSI_GROUP, COSI_VERSION, delete_custom, get_custom, wait_custom_deleted
from smoke.support.modes import DATA_RW
from smoke.support.rollout import restart_cosi_controller
from smoke.support.resources import bucket_access, delete_bucket_access, unique
from smoke.support.workload import empty_bucket

PREFIX = "pytest-cosi-"
STATIC_BUCKET_PREFIX = "pytest-cosi-static-bucket-"


def sweep_leftovers(env, before):
    """Delete leftover test objects in env.namespace older than `before`. Returns what was removed."""
    stale_static = _static_bucket_names(env, before)
    stale_claims = _static_claim_names(env, before)
    if stale_static or stale_claims:
        raise RuntimeError(
            "Static smoke resources need manual ownership verification and cleanup: "
            + ", ".join([*(f"bucket/{name}" for name in stale_static),
                         *(f"bucketclaim/{name}" for name in stale_claims)])
        )
    removed = []
    for pod in env.core_v1.list_namespaced_pod(env.namespace).items:
        if pod.metadata.name.startswith(PREFIX + "probe-") and pod.metadata.creation_timestamp < before:
            _ignore_missing(lambda name=pod.metadata.name: env.core_v1.delete_namespaced_pod(
                name, env.namespace, grace_period_seconds=0))
            removed.append(f"pod/{pod.metadata.name}")
    for secret in env.core_v1.list_namespaced_secret(env.namespace).items:
        if secret.metadata.name.startswith(PREFIX + "probe-") and secret.metadata.creation_timestamp < before:
            _ignore_missing(lambda name=secret.metadata.name: env.core_v1.delete_namespaced_secret(name, env.namespace))
            removed.append(f"secret/{secret.metadata.name}")

    accesses = _names(env, "bucketaccesses", before)
    for name in accesses:
        delete_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
    for name in accesses:
        wait_custom_deleted(env.custom_objects, "bucketaccesses", name, env.namespace,
                            f"BucketAccess {name}", env.smoke.timeout * 2)
        removed.append(f"bucketaccess/{name}")

    for name in _names(env, "bucketclaims", before):
        _empty_and_delete_claim(env, name)
        removed.append(f"bucketclaim/{name}")

    return removed


def _names(env, plural, before):
    items = env.custom_objects.list_namespaced_custom_object(COSI_GROUP, COSI_VERSION, env.namespace, plural)["items"]
    return [item["metadata"]["name"] for item in items
            if item["metadata"]["name"].startswith(PREFIX) and _created(item) < before]


def _created(item):
    return datetime.datetime.fromisoformat(item["metadata"]["creationTimestamp"].replace("Z", "+00:00"))


def _empty_and_delete_claim(env, name):
    claim = get_custom(env.custom_objects, "bucketclaims", name, env.namespace)
    bucket = claim.get("status", {}).get("boundBucketName") or claim.get("spec", {}).get("existingBucketName")
    if claim.get("spec", {}).get("existingBucketName") or (bucket and bucket.startswith(STATIC_BUCKET_PREFIX)):
        raise RuntimeError(f"Static smoke claim {env.namespace}/{name} requires manual cleanup")
    if bucket and not claim["metadata"].get("deletionTimestamp"):
        (secret,) = unique(PREFIX + "sweep")
        try:
            with bucket_access(env, [(name, secret, DATA_RW)]):
                empty_bucket(env, read_credentials(env, secret), bucket)
        except TimeoutError:
            pass  # a claim that cannot take an access has nothing worth emptying; delete it below
    delete_custom(env.custom_objects, "bucketclaims", name, env.namespace)
    try:
        wait_custom_deleted(env.custom_objects, "bucketclaims", name, env.namespace,
                            f"BucketClaim {name}", env.smoke.timeout)
    except TimeoutError:
        # the upstream controller can leave a terminating claim waiting for a BucketAccess that is already gone
        restart_cosi_controller(env)
        wait_custom_deleted(env.custom_objects, "bucketclaims", name, env.namespace,
                            f"BucketClaim {name}", env.smoke.timeout * 3)
    if bucket:
        wait_custom_deleted(env.custom_objects, "buckets", bucket, None, f"Bucket {bucket}", env.smoke.timeout * 3)


def _static_bucket_names(env, before):
    items = env.custom_objects.list_cluster_custom_object(
        COSI_GROUP, COSI_VERSION, "buckets"
    )["items"]
    return [
        item["metadata"]["name"]
        for item in items
        if item["metadata"]["name"].startswith(STATIC_BUCKET_PREFIX)
        and item.get("spec", {}).get("bucketClaimRef", {}).get("namespace") == env.namespace
        and _created(item) < before
    ]


def _static_claim_names(env, before):
    items = env.custom_objects.list_namespaced_custom_object(
        COSI_GROUP, COSI_VERSION, env.namespace, "bucketclaims"
    )["items"]
    return [
        item["metadata"]["name"] for item in items
        if item["metadata"]["name"].startswith(PREFIX)
        and item.get("spec", {}).get("existingBucketName")
        and _created(item) < before
    ]



def _ignore_missing(action):
    try:
        action()
    except ApiException as exc:
        if exc.status != 404:
            raise
