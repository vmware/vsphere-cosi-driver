"""Create and clean up the COSI objects a scenario needs."""

import uuid
from contextlib import contextmanager

from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.support.k8s import (
    COSI_GROUP, COSI_VERSION, delete_custom, get_custom, wait_custom_deleted, wait_provisioned,
    wait_ready, wait_secret_deleted,
)


def unique(prefix, count=1):
    """`count` distinct names sharing a prefix (used for Secret names)."""
    return [f"{prefix}-{uuid.uuid4().hex[:8]}" for _ in range(count)]


def access_body(env, name, entries, access_class=None):
    """A BucketAccess manifest. entries: list of (claim name, Secret name, accessModes)."""
    return {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketAccess",
        "metadata": {"name": name, "namespace": env.namespace},
        "spec": {
            "bucketAccessClassName": access_class or env.access_class, "protocol": "S3",
            "bucketClaims": [
                {"bucketClaimName": claim, "accessSecretName": secret, "accessModes": modes}
                for claim, secret, modes in entries
            ],
        },
    }


@contextmanager
def temporary_claim(env, wait=True):
    """A BucketClaim and its bucket, removed on exit. Yields (claim name, bucket name)."""
    name = f"pytest-cosi-sc-{uuid.uuid4().hex[:10]}"
    env.custom_objects.create_namespaced_custom_object(COSI_GROUP, COSI_VERSION, env.namespace, "bucketclaims", {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketClaim",
        "metadata": {"name": name, "namespace": env.namespace},
        "spec": {"bucketClassName": env.bucket_class, "protocols": ["S3"]},
    })
    bucket = None
    try:
        if wait:
            wait_ready(env.custom_objects, "bucketclaims", name, env.namespace, f"BucketClaim {name}", env.smoke.timeout)
        bucket = _bound_bucket(env, name)
        yield name, bucket
    finally:
        bucket = bucket or _bound_bucket(env, name)
        delete_custom(env.custom_objects, "bucketclaims", name, env.namespace)
        wait_custom_deleted(env.custom_objects, "bucketclaims", name, env.namespace,
                            f"BucketClaim {name}", env.smoke.timeout * 3)
        if bucket:
            wait_custom_deleted(env.custom_objects, "buckets", bucket, None,
                                f"Bucket {bucket}", env.smoke.timeout * 3)


def _bound_bucket(env, claim_name):
    try:
        claim = get_custom(env.custom_objects, "bucketclaims", claim_name, env.namespace)
    except ApiException:
        return None
    return claim.get("status", {}).get("boundBucketName")


@contextmanager
def bucket_access(env, entries, access_class=None, wait=True, timeout=None):
    """A BucketAccess, removed on exit. Yields (name, uid)."""
    name = f"pytest-cosi-sa-{uuid.uuid4().hex[:10]}"
    env.custom_objects.create_namespaced_custom_object(
        COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", access_body(env, name, entries, access_class))
    try:
        if wait:
            wait_provisioned(env.custom_objects, "bucketaccesses", name, env.namespace,
                             f"BucketAccess {name}", timeout or env.smoke.timeout)
            for _, secret, _ in entries:
                wait_for_secret(env, secret)
        uid = get_custom(env.custom_objects, "bucketaccesses", name, env.namespace)["metadata"]["uid"]
        yield name, uid
    finally:
        delete_bucket_access(env, name, [secret for _, secret, _ in entries])


def delete_bucket_access(env, name, secrets):
    """Delete a BucketAccess and wait until it and its credential Secrets are gone."""
    delete_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
    wait_custom_deleted(env.custom_objects, "bucketaccesses", name, env.namespace,
                        f"BucketAccess {name}", env.smoke.timeout * 2)
    for secret in secrets:
        wait_secret_deleted(env.core_v1, secret, env.namespace, f"Secret {secret}", env.smoke.timeout)


def wait_for_secret(env, secret_name, timeout=None):
    def exists():
        try:
            env.core_v1.read_namespaced_secret(secret_name, env.namespace)
            return True, ""
        except ApiException as exc:
            if exc.status == 404:
                return False, f"Secret {secret_name} does not exist yet"
            raise
    e2e_wait.until(exists, f"Secret {secret_name}", timeout=timeout or env.smoke.timeout)
