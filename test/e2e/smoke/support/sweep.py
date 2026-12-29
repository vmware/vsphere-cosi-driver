"""Remove smoke-test resources left by an interrupted run.

A killed run leaves BucketAccesses, claims and probe pods behind, and the driver never deletes
objects, so a bucket that still holds one blocks its claim's deletion. Kubernetes resources are
limited to pytest-cosi-* objects created before `before` (the start of this run). Static backend
buckets use dedicated pytest-cosi-static-* prefixes; this sweep assumes one run at a time.
"""

import base64
import datetime
import xml.etree.ElementTree as ElementTree

from kubernetes.client.rest import ApiException

from smoke.support.credentials import read_credentials
from smoke.support.k8s import COSI_GROUP, COSI_VERSION, delete_custom, get_custom, wait_custom_deleted
from smoke.support.modes import DATA_RW
from smoke.support.rollout import restart_cosi_controller
from smoke.support.resources import bucket_access, delete_bucket_access, unique
from smoke.support.workload import bodies, empty_bucket, request as s3_request, run_probe, statuses

PREFIX = "pytest-cosi-"
STATIC_BUCKET_PREFIX = "pytest-cosi-static-bucket-"
ADMIN_SECRET_NAME = "vboss-admin-secret"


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

    # A killed static-provisioning test may leave a retained Bucket after its claim is gone.
    # Clean only the dedicated smoke-test prefix and use admin credentials because static grants
    # can be the feature under test (and may not be available yet).
    for name in _static_bucket_names(env, before):
        _cleanup_static_bucket(env, name)
        removed.append(f"static-bucket/{name}")
    removed.extend(
        f"backend/{name}" for name in _cleanup_static_backend_orphans(env)
    )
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
    if bucket and bucket.startswith(STATIC_BUCKET_PREFIX):
        _cleanup_static_bucket(env, bucket, claim_name=name, claim_namespace=env.namespace)
        return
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
        if item["metadata"]["name"].startswith(STATIC_BUCKET_PREFIX) and _created(item) < before
    ]


def _admin_credentials(env):
    admin = env.core_v1.read_namespaced_secret(
        ADMIN_SECRET_NAME, env.smoke.objectstore_namespace
    ).data or {}
    service = env.core_v1.read_namespaced_secret(
        env.smoke.service_secret, env.smoke.system_namespace
    ).data or {}
    if not {"akey", "secret"}.issubset(admin):
        raise RuntimeError(f"Secret {ADMIN_SECRET_NAME} is missing admin S3 credentials")
    if "s3Endpoint" not in service:
        raise RuntimeError(f"service Secret {env.smoke.service_secret} has no S3 endpoint")
    endpoint = base64.b64decode(service["s3Endpoint"]).decode()
    if endpoint.startswith("https://"):
        raise RuntimeError("cannot sweep static smoke buckets over HTTPS: the S3 probe lacks TLS support")
    return {
        "AWS_ACCESS_KEY_ID": base64.b64decode(admin["akey"]).decode(),
        "AWS_SECRET_ACCESS_KEY": base64.b64decode(admin["secret"]).decode(),
        "AWS_ENDPOINT_URL": endpoint,
    }


def _admin_s3(env, credentials, request_id, method, path):
    result = run_probe(
        env,
        "exec",
        {"admin": credentials},
        [s3_request(request_id, "admin", method, path)],
    )
    return statuses(result)[request_id]


def _cleanup_static_bucket(env, bucket_name, claim_name=None, claim_namespace=None):
    """Remove one test-owned static Bucket and backend bucket, even after failed finalization."""
    try:
        bucket = get_custom(env.custom_objects, "buckets", bucket_name)
    except ApiException as exc:
        if exc.status != 404:
            raise
        bucket = None

    if bucket is None:
        if claim_name:
            delete_custom(env.custom_objects, "bucketclaims", claim_name, claim_namespace)
            wait_custom_deleted(
                env.custom_objects, "bucketclaims", claim_name, claim_namespace,
                f"BucketClaim {claim_namespace}/{claim_name}", env.smoke.timeout * 3)
        return

    backend = bucket.get("status", {}).get("bucketID") or bucket.get("spec", {}).get("existingBucketID")
    credentials = _admin_credentials(env)
    if backend:
        exists = _admin_s3(env, credentials, "head-static", "HEAD", f"/{backend}")
        if exists == 200:
            empty_bucket(env, credentials, backend)
        elif exists != 404:
            raise RuntimeError(f"HeadBucket for stale static bucket {backend} returned {exists}")
    ref = bucket.get("spec", {}).get("bucketClaimRef", {})
    claim_name = claim_name or ref.get("name")
    claim_namespace = claim_namespace or ref.get("namespace")
    if claim_name and claim_namespace:
        delete_custom(env.custom_objects, "bucketclaims", claim_name, claim_namespace)

    delete_custom(env.custom_objects, "buckets", bucket_name)
    try:
        current = get_custom(env.custom_objects, "buckets", bucket_name)
    except ApiException as exc:
        if exc.status != 404:
            raise
        current = None
    if current and current.get("metadata", {}).get("finalizers"):
        # This is only a stale pytest-cosi-static-* resource. Its backend was emptied above.
        env.custom_objects.patch_cluster_custom_object(
            COSI_GROUP, COSI_VERSION, "buckets", bucket_name,
            {"metadata": {"finalizers": []}})
    wait_custom_deleted(
        env.custom_objects, "buckets", bucket_name, None,
        f"Bucket {bucket_name}", env.smoke.timeout * 3)

    if claim_name and claim_namespace:
        wait_custom_deleted(
            env.custom_objects, "bucketclaims", claim_name, claim_namespace,
            f"BucketClaim {claim_namespace}/{claim_name}", env.smoke.timeout * 3)

    if backend:
        exists = _admin_s3(env, credentials, "head-static-after", "HEAD", f"/{backend}")
        if exists == 200:
            status = _admin_s3(env, credentials, "delete-static", "DELETE", f"/{backend}")
            if status not in (200, 204, 404):
                raise RuntimeError(f"DeleteBucket for stale static bucket {backend} returned {status}")
        elif exists != 404:
            raise RuntimeError(f"HeadBucket for stale static bucket {backend} returned {exists}")


def _cleanup_static_backend_orphans(env):
    """Remove uniquely prefixed S3 buckets left after a killed static smoke test."""
    try:
        env.core_v1.read_namespaced_secret(ADMIN_SECRET_NAME, env.smoke.objectstore_namespace)
    except ApiException as exc:
        if exc.status == 404:
            return []
        raise
    service = env.core_v1.read_namespaced_secret(
        env.smoke.service_secret, env.smoke.system_namespace
    ).data or {}
    endpoint = base64.b64decode(service["s3Endpoint"]).decode()
    if endpoint.startswith("https://"):
        return []  # the S3 probe has no TLS support yet

    credentials = _admin_credentials(env)
    result = run_probe(
        env,
        "exec",
        {"admin": credentials},
        [s3_request("list-static-backends", "admin", "GET", "/", body_limit=20000)],
    )
    status = statuses(result)["list-static-backends"]
    if status != 200:
        raise RuntimeError(f"ListAllMyBuckets for static smoke cleanup returned {status}")

    root = ElementTree.fromstring(bodies(result)["list-static-backends"])
    names = []
    for bucket in root.iter():
        if bucket.tag.rsplit("}", 1)[-1] != "Bucket":
            continue
        name = next(
            (child.text for child in bucket if child.tag.rsplit("}", 1)[-1] == "Name"),
            None,
        )
        if name and name.startswith(("pytest-cosi-static-", "bc-pytest-cosi-static-")):
            names.append(name)

    for name in names:
        empty_bucket(env, credentials, name)
        status = _admin_s3(env, credentials, f"delete-orphan-{name}", "DELETE", f"/{name}")
        if status not in (200, 204, 404):
            raise RuntimeError(f"DeleteBucket for orphaned static test bucket {name} returned {status}")
    return names


def _ignore_missing(action):
    try:
        action()
    except ApiException as exc:
        if exc.status != 404:
            raise
