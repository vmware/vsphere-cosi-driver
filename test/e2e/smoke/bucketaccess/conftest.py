"""Fixtures for the BucketAccess tests.

Shared:    env (clients and names), apps_v1.
63 keys:   other_bucket, matrix_accesses, matrix_results, matrix_policies (63 live accesses, probed
           once and shared by permissions/ and resilience/test_restart_with_all_accesses.py).
Other:     multi_access_class (a MultipleBuckets BucketAccessClass).
Fixtures are built only when a test asks for them.
"""

import datetime
import uuid
from dataclasses import dataclass, replace

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess.support import oracle
from smoke.bucketaccess.support.credentials import read_credentials, read_service_credentials
from smoke.bucketaccess.support.environment import Env
from smoke.bucketaccess.support.k8s import (
    COSI_GROUP, COSI_VERSION, delete_custom, get_custom, wait_custom_deleted, wait_ready, wait_secret_deleted,
)
from smoke.bucketaccess.support.resources import access_body
from smoke.bucketaccess.support.sweep import sweep_leftovers
from smoke.bucketaccess.support.workload import close_probe_runner, parse_user_policy, run_probe

SESSION_START = datetime.datetime.now(datetime.timezone.utc)  # fixtures of this run are newer


@pytest.fixture(scope="session")
def apps_v1(api_client):
    return client.AppsV1Api(api_client)


@pytest.fixture(scope="session")
def env(custom_objects, core_v1, apps_v1, smoke, target_namespace, bucket_class, bucket_access_class):
    """What a test needs to create COSI objects and run S3 probes in the target namespace."""
    handle = Env(
        custom_objects=custom_objects, core_v1=core_v1, apps_v1=apps_v1, smoke=smoke,
        namespace=target_namespace,
        bucket_class=bucket_class["metadata"]["name"],
        access_class=bucket_access_class["metadata"]["name"],
    )
    removed = sweep_leftovers(handle, SESSION_START)  # a killed run leaves objects that would block bucket deletion
    if removed:
        print(f"swept {len(removed)} leftover objects from an earlier run: {removed}")
    yield handle
    close_probe_runner(handle)


# --- the 63-access matrix ---

NO_ACCESS = (oracle.UNSET,) * 3  # covered by test_empty_access_modes.py
POLICY_NAME = "cosi-access"  # the inline policy the driver writes for each user


@dataclass(frozen=True)
class MatrixAccess:
    combo: str  # oracle.combo_id
    name: str
    secret_name: str
    rejected: str  # non-empty when the API refused the BucketAccess at creation
    uid: str = ""  # the BucketAccess UID; its backend user is ba-<uid>


@pytest.fixture(scope="session")
def other_bucket(env):
    """A second bucket in the same account that no matrix key may reach. Yields its bucket name."""
    name = f"pytest-cosi-other-{uuid.uuid4().hex[:10]}"
    env.custom_objects.create_namespaced_custom_object(COSI_GROUP, COSI_VERSION, env.namespace, "bucketclaims", {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketClaim",
        "metadata": {"name": name, "namespace": env.namespace},
        "spec": {"bucketClassName": env.bucket_class, "protocols": ["S3"]},
    })
    bucket = None
    try:
        wait_ready(env.custom_objects, "bucketclaims", name, env.namespace, f"BucketClaim {name}", env.smoke.timeout)
        bucket = get_custom(env.custom_objects, "bucketclaims", name, env.namespace)["status"]["boundBucketName"]
        yield bucket
    finally:
        delete_custom(env.custom_objects, "bucketclaims", name, env.namespace)
        wait_custom_deleted(env.custom_objects, "bucketclaims", name, env.namespace,
                            f"BucketClaim {name}", env.smoke.timeout)
        if bucket:
            wait_custom_deleted(env.custom_objects, "buckets", bucket, None, f"Bucket {bucket}", env.smoke.timeout)


@pytest.fixture(scope="session")
def matrix_accesses(env, bucket_claim):
    """One BucketAccess per combination that grants at least one mode, all on the shared claim."""
    suffix = uuid.uuid4().hex[:8]
    claim_name = bucket_claim["metadata"]["name"]
    created, accesses = [], []
    try:
        for combo in oracle.combinations():
            if combo == NO_ACCESS:
                continue
            cid = oracle.combo_id(*combo)
            name = f"pytest-cosi-mx-{cid.lower()}-{suffix}"
            secret_name = f"{name}-secret"
            body = access_body(env, name, [(claim_name, secret_name, oracle.access_modes(*combo))])
            try:
                env.custom_objects.create_namespaced_custom_object(
                    COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", body)
            except ApiException as exc:
                if exc.status in (400, 422):
                    accesses.append(MatrixAccess(cid, name, secret_name, rejected=exc.reason or str(exc.status)))
                    continue
                raise
            created.append((name, secret_name))
            accesses.append(MatrixAccess(cid, name, secret_name, rejected=""))

        # The sidecar provisions one BucketAccess at a time, so allow time per object.
        timeout = max(env.smoke.timeout, 30 * len(created))

        def all_ready():
            pending = []
            for name, _ in created:
                status = get_custom(env.custom_objects, "bucketaccesses", name, env.namespace).get("status", {})
                if status.get("readyToUse") is not True:
                    pending.append(f"{name}: {status.get('error') or 'not ready'}")
            return not pending, f"{len(pending)} not ready, first: {pending[:1]}"

        e2e_wait.until(all_ready, f"{len(created)} matrix BucketAccesses", timeout=timeout, interval=5)
        accesses = [
            access if access.rejected else replace(
                access, uid=get_custom(env.custom_objects, "bucketaccesses", access.name,
                                       env.namespace)["metadata"]["uid"])
            for access in accesses
        ]
        yield accesses
    finally:
        for name, _ in created:
            delete_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
        for name, secret_name in created:
            wait_custom_deleted(env.custom_objects, "bucketaccesses", name, env.namespace,
                                f"BucketAccess {name}", max(env.smoke.timeout, 30 * len(created)))
            wait_secret_deleted(env.core_v1, secret_name, env.namespace,
                                f"BucketAccess Secret {secret_name}", env.smoke.timeout)


@pytest.fixture(scope="session")
def matrix_results(env, matrix_accesses, other_bucket):
    """Run every combination's key through every operation: {combination id: {operation: HTTP status}}."""
    live = [access for access in matrix_accesses if not access.rejected]
    credentials = {access.combo: read_credentials(env, access.secret_name) for access in live}
    return run_probe(env, "matrix", credentials, extra_args=[other_bucket],
                     timeout=max(env.smoke.timeout, 20 * len(live)))


@pytest.fixture(scope="session")
def matrix_policies(env, matrix_accesses):
    """The inline policy stored for every matrix user: {combination id: parsed policy document}."""
    live = [access for access in matrix_accesses if not access.rejected]
    credentials = {"svc": read_service_credentials(env)}
    calls = [{"id": access.combo, "creds": "svc", "service": "iam", "action": "GetUserPolicy",
              "body_limit": 20000,
              "params": [["UserName", f"ba-{access.uid}"], ["PolicyName", POLICY_NAME]]}
             for access in live]
    return {item["id"]: parse_user_policy(item) for item in run_probe(env, "exec", credentials, calls)}


# --- other ---

@pytest.fixture(scope="module")
def multi_access_class(custom_objects, smoke, service_secret):
    """A BucketAccessClass that lets one BucketAccess span several claims (MultipleBuckets)."""
    name = f"pytest-cosi-bac-multi-{uuid.uuid4().hex[:8]}"
    custom_objects.create_cluster_custom_object(COSI_GROUP, COSI_VERSION, "bucketaccessclasses", {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketAccessClass",
        "metadata": {"name": name},
        "spec": {
            "authenticationType": "Key", "driverName": smoke.driver_name,
            "multiBucketAccess": "MultipleBuckets", "parameters": {"objectStore": smoke.objectstore_ref},
        },
    })
    try:
        yield name
    finally:
        delete_custom(custom_objects, "bucketaccessclasses", name)
        wait_custom_deleted(custom_objects, "bucketaccessclasses", name, None,
                            f"BucketAccessClass {name}", smoke.timeout)
