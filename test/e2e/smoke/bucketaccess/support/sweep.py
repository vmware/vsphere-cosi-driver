"""Remove what an interrupted run left behind in the test namespace.

A killed run leaves BucketAccesses, claims and probe pods behind, and the driver never deletes
objects, so a bucket that still holds one blocks its claim's deletion. Sweeping empties each
leftover bucket with a temporary read-write key, then deletes the claim. It assumes one run at
a time in the namespace and touches only objects named pytest-cosi-* that were created before
`before` (the start of this run), so fixtures of the current run are never swept.
"""

import datetime

from kubernetes.client.rest import ApiException

from smoke.bucketaccess.support.credentials import read_credentials
from smoke.bucketaccess.support.k8s import COSI_GROUP, COSI_VERSION, delete_custom, get_custom, wait_custom_deleted
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.rollout import restart_cosi_controller
from smoke.bucketaccess.support.resources import bucket_access, delete_bucket_access, unique
from smoke.bucketaccess.support.workload import empty_bucket

PREFIX = "pytest-cosi-"


def sweep_leftovers(env, before):
    """Delete leftover test objects in env.namespace older than `before`. Returns what was removed."""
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
    bucket = claim.get("status", {}).get("boundBucketName")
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


def _ignore_missing(action):
    try:
        action()
    except ApiException as exc:
        if exc.status != 404:
            raise
