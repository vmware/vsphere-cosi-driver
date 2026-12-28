"""Reusable Supervisor fixtures for the COSI smoke scenarios."""

import datetime
import hashlib
import json
import os
import textwrap
import uuid
from dataclasses import dataclass

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException

import e2e_wait


COSI_GROUP = "objectstorage.k8s.io"
COSI_VERSION = "v1alpha2"
POLICY_GROUP = "objectstorage.vsphere.vmware.com"
POLICY_VERSION = "v1alpha1"
POLICY_PLURAL = "objectstoreaccesspolicies"
POLICY_NAME = "default"
SERVICE_SECRET_PREFIX = "svc-cosi-"
CONSUMER_USER_ID = 65534
SERVICE_SECRET_HASH_LENGTH = 12


@dataclass(frozen=True)
class SmokeConfig:
    system_namespace: str
    target_namespace: str
    objectstore_name: str
    objectstore_namespace: str
    objectstore_ref: str
    service_secret: str
    driver_name: str
    consumer_image: str
    test_pod_image: str
    timeout: int


@dataclass(frozen=True)
class BucketAccessFixture:
    resource: dict
    secret_name: str


def _service_secret_name(namespace, name):
    """The collision-safe Secret name the driver reads (see store/secret_resolver.go)."""
    digest = hashlib.sha256(f"{namespace}/{name}".encode()).hexdigest()
    return f"{SERVICE_SECRET_PREFIX}{namespace}-{name}-{digest[:SERVICE_SECRET_HASH_LENGTH]}"


def _env_int(name, default):
    try:
        return int(os.environ.get(name, default))
    except ValueError as exc:
        raise pytest.UsageError(f"{name} must be an integer") from exc


def _wait_pod_deleted(core_v1, name, namespace, timeout):
    def check():
        try:
            core_v1.read_namespaced_pod(name, namespace)
        except ApiException as exc:
            if exc.status == 404:
                return True, ""
            raise
        return False, f"pod {namespace}/{name} still exists"

    e2e_wait.until(check, f"pod {namespace}/{name} deletion", timeout=timeout)



def _get_custom(api, plural, name, namespace=None, *, group=COSI_GROUP, version=COSI_VERSION):
    if namespace is None:
        return api.get_cluster_custom_object(group, version, plural, name)
    return api.get_namespaced_custom_object(group, version, namespace, plural, name)


def _delete_custom(api, plural, name, namespace=None):
    try:
        if namespace is None:
            api.delete_cluster_custom_object(COSI_GROUP, COSI_VERSION, plural, name)
        else:
            api.delete_namespaced_custom_object(COSI_GROUP, COSI_VERSION, namespace, plural, name)
    except ApiException as exc:
        if exc.status != 404:
            raise


def _wait_custom_deleted(api, plural, name, namespace, what, timeout):
    def check():
        try:
            _get_custom(api, plural, name, namespace)
        except ApiException as exc:
            if exc.status == 404:
                return True, ""
            raise
        return False, f"{what} still exists"

    e2e_wait.until(check, f"{what} deletion", timeout=timeout)


def _wait_pod_deleted(core_v1, name, namespace, timeout):
    def check():
        try:
            core_v1.read_namespaced_pod(name, namespace)
        except ApiException as exc:
            if exc.status == 404:
                return True, ""
            raise
        return False, f"pod {namespace}/{name} still exists"

    e2e_wait.until(check, f"pod {namespace}/{name} deletion", timeout=timeout)


def _wait_ready(api, plural, name, namespace, what, timeout):
    def check():
        try:
            obj = _get_custom(api, plural, name, namespace)
        except ApiException as exc:
            if exc.status == 404:
                return False, f"{what} does not exist yet"
            raise
        status = obj.get("status", {})
        if status.get("readyToUse") is True:
            return True, ""
        error = status.get("error")
        if isinstance(error, dict) and error.get("message"):
            return False, error["message"]
        return False, str(error or f"{what} is not ready")

    e2e_wait.until(check, f"{what} to become ReadyToUse", timeout=timeout)


@pytest.fixture(scope="session")
def smoke(cfg, request):
    objectstore_name = (
        request.config.getoption("--objectstore-name")
        or os.environ.get("COSI_OBJECTSTORE_NAME")
        or cfg.smoke.objectstore_name
    )
    if not objectstore_name:
        pytest.skip("set COSI_OBJECTSTORE_NAME or --objectstore-name to enable the COSI smoke tests")

    target_namespace = (
        request.config.getoption("--target-namespace")
        or os.environ.get("COSI_TARGET_NAMESPACE")
        or cfg.smoke.target_namespace
        or "smoke-os-1-ns"
    )
    objectstore_namespace = (
        request.config.getoption("--objectstore-namespace")
        or os.environ.get("COSI_OBJECTSTORE_NAMESPACE")
        or cfg.smoke.objectstore_namespace
        or target_namespace
    )
    if target_namespace == objectstore_namespace:
        raise pytest.UsageError(
            "--target-namespace must differ from --objectstore-namespace; "
            "the smoke test uses a separate claim namespace"
        )
    system_namespace = (
        request.config.getoption("--system-namespace")
        or os.environ.get("COSI_SYSTEM_NAMESPACE")
    )
    if not system_namespace:
        raise pytest.UsageError(
            "--system-namespace or COSI_SYSTEM_NAMESPACE is required for Supervisor smoke tests"
        )
    return SmokeConfig(
        system_namespace=system_namespace,
        target_namespace=target_namespace,
        objectstore_name=objectstore_name,
        objectstore_namespace=objectstore_namespace,
        objectstore_ref=f"{objectstore_namespace}/{objectstore_name}",
        service_secret=_service_secret_name(objectstore_namespace, objectstore_name),
        driver_name=cfg.driver.name,
        consumer_image=os.environ.get("COSI_CONSUMER_IMAGE", "amazon/aws-cli:2.27.41"),
        test_pod_image=os.environ.get("COSI_TEST_POD_IMAGE", "python:3.12-slim"),
        timeout=_env_int("COSI_SMOKE_TIMEOUT", 180),
    )


@pytest.fixture(scope="session")
def custom_objects(api_client):
    return client.CustomObjectsApi(api_client)


@pytest.fixture(scope="session")
def target_namespace(core_v1, smoke):
    created = False
    objectstore_namespace = core_v1.read_namespace(smoke.objectstore_namespace)
    cluster_id = (objectstore_namespace.metadata.labels or {}).get("vSphereClusterID")
    if not cluster_id:
        pytest.fail(
            f"ObjectStore namespace {smoke.objectstore_namespace!r} has no vSphereClusterID label",
            pytrace=False,
        )
    try:
        target = core_v1.read_namespace(smoke.target_namespace)
        target_cluster_id = (target.metadata.labels or {}).get("vSphereClusterID")
        if target_cluster_id != cluster_id:
            pytest.fail(
                f"target namespace {smoke.target_namespace!r} must have "
                f"vSphereClusterID={cluster_id!r}",
                pytrace=False,
            )
    except ApiException as exc:
        if exc.status != 404:
            raise
        core_v1.create_namespace(client.V1Namespace(
            metadata=client.V1ObjectMeta(
                name=smoke.target_namespace,
                labels={"vSphereClusterID": cluster_id},
            )
        ))
        created = True

    try:
        yield smoke.target_namespace
    finally:
        if created:
            try:
                core_v1.delete_namespace(smoke.target_namespace)
            except ApiException as exc:
                if exc.status != 404:
                    raise


@pytest.fixture(scope="session", autouse=True)
def service_secret(core_v1, smoke):
    try:
        secret = core_v1.read_namespaced_secret(smoke.service_secret, smoke.system_namespace)
    except ApiException as exc:
        if exc.status == 404:
            pytest.fail(
                f"required COSI service Secret {smoke.system_namespace}/{smoke.service_secret} does not exist",
                pytrace=False,
            )
        raise

    required = {"akey", "secret", "iamEndpoint", "s3Endpoint"}
    missing = sorted(key for key in required if not (secret.data or {}).get(key))
    if missing:
        pytest.fail(
            f"required COSI service Secret is missing or has empty keys: {', '.join(missing)}",
            pytrace=False,
        )
    return secret.metadata.name


@pytest.fixture(scope="session")
def objectstore_access_policy(custom_objects, smoke, target_namespace):
    name = POLICY_NAME
    body = {
        "apiVersion": f"{POLICY_GROUP}/{POLICY_VERSION}",
        "kind": "ObjectStoreAccessPolicy",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {
            "allowedObjectStore": [{
                "name": smoke.objectstore_name,
                "namespace": smoke.objectstore_namespace,
            }],
        },
    }
    created = False
    try:
        custom_objects.create_namespaced_custom_object(
            POLICY_GROUP, POLICY_VERSION, target_namespace, POLICY_PLURAL, body
        )
        created = True
    except ApiException as exc:
        if exc.status != 409:
            raise
        existing = _get_custom(
            custom_objects,
            POLICY_PLURAL,
            name,
            target_namespace,
            group=POLICY_GROUP,
            version=POLICY_VERSION,
        )
        expected = {
            "name": smoke.objectstore_name,
            "namespace": smoke.objectstore_namespace,
        }
        if expected not in existing.get("spec", {}).get("allowedObjectStore", []):
            raise RuntimeError(
                f"existing ObjectStoreAccessPolicy {target_namespace}/{name} does not "
                f"allow ObjectStore {smoke.objectstore_ref}"
            )
    try:
        yield _get_custom(
            custom_objects,
            POLICY_PLURAL,
            name,
            target_namespace,
            group=POLICY_GROUP,
            version=POLICY_VERSION,
        )
    finally:
        if created:
            try:
                custom_objects.delete_namespaced_custom_object(
                    POLICY_GROUP, POLICY_VERSION, target_namespace, POLICY_PLURAL, name
                )
            except ApiException as exc:
                if exc.status != 404:
                    raise
            e2e_wait.until(
                lambda: _policy_deleted(custom_objects, target_namespace, name),
                f"ObjectStoreAccessPolicy {target_namespace}/{name} deletion",
                timeout=smoke.timeout,
            )


def _policy_deleted(custom_objects, namespace, name):
    try:
        custom_objects.get_namespaced_custom_object(
            POLICY_GROUP, POLICY_VERSION, namespace, POLICY_PLURAL, name
        )
    except ApiException as exc:
        if exc.status == 404:
            return True, ""
        raise
    return False, f"ObjectStoreAccessPolicy {namespace}/{name} still exists"


@pytest.fixture(scope="session")
def bucket_class(custom_objects, smoke, service_secret, objectstore_access_policy):
    name = f"pytest-cosi-bc-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
        "kind": "BucketClass",
        "metadata": {"name": name},
        "spec": {
            "deletionPolicy": "Delete",
            "driverName": smoke.driver_name,
            "parameters": {
                "objectStore": smoke.objectstore_ref,
            },
        },
    }
    custom_objects.create_cluster_custom_object(COSI_GROUP, COSI_VERSION, "bucketclasses", body)
    try:
        yield _get_custom(custom_objects, "bucketclasses", name)
    finally:
        _delete_custom(custom_objects, "bucketclasses", name)
        _wait_custom_deleted(custom_objects, "bucketclasses", name, None, f"BucketClass {name}", smoke.timeout)


@pytest.fixture(scope="session")
def bucket_claim(custom_objects, smoke, target_namespace, bucket_class):
    name = f"pytest-cosi-claim-{uuid.uuid4().hex[:10]}"
    bound_bucket_name = None
    body = {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
        "kind": "BucketClaim",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {"bucketClassName": bucket_class["metadata"]["name"], "protocols": ["S3"]},
    }
    custom_objects.create_namespaced_custom_object(
        COSI_GROUP, COSI_VERSION, target_namespace, "bucketclaims", body
    )
    try:
        _wait_ready(custom_objects, "bucketclaims", name, target_namespace, f"BucketClaim {name}", smoke.timeout)
        claim = _get_custom(custom_objects, "bucketclaims", name, target_namespace)
        bound_bucket_name = claim.get("status", {}).get("boundBucketName")
        yield claim
    finally:
        if not bound_bucket_name:
            try:
                current = _get_custom(custom_objects, "bucketclaims", name, target_namespace)
                bound_bucket_name = current.get("status", {}).get("boundBucketName")
            except ApiException as exc:
                if exc.status != 404:
                    raise
        _delete_custom(custom_objects, "bucketclaims", name, target_namespace)
        _wait_custom_deleted(
            custom_objects,
            "bucketclaims",
            name,
            target_namespace,
            f"BucketClaim {name}",
            smoke.timeout,
        )
        if bound_bucket_name:
            _wait_custom_deleted(
                custom_objects,
                "buckets",
                bound_bucket_name,
                None,
                f"Bucket {bound_bucket_name}",
                smoke.timeout,
            )


def _wait_secret_deleted(core_v1, name, namespace, what, timeout):
    def check():
        try:
            core_v1.read_namespaced_secret(name, namespace)
        except ApiException as exc:
            if exc.status == 404:
                return True, ""
            raise
        return False, f"{what} still exists"

    e2e_wait.until(check, f"{what} deletion", timeout=timeout)


@pytest.fixture(scope="session")
def bucket_access_class(custom_objects, smoke, service_secret):
    name = f"pytest-cosi-bac-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
        "kind": "BucketAccessClass",
        "metadata": {"name": name},
        "spec": {
            "authenticationType": "Key",
            "driverName": smoke.driver_name,
            "parameters": {"objectStore": smoke.objectstore_ref},
        },
    }
    custom_objects.create_cluster_custom_object(
        COSI_GROUP, COSI_VERSION, "bucketaccessclasses", body
    )
    try:
        yield _get_custom(custom_objects, "bucketaccessclasses", name)
    finally:
        _delete_custom(custom_objects, "bucketaccessclasses", name)
        _wait_custom_deleted(
            custom_objects,
            "bucketaccessclasses",
            name,
            None,
            f"BucketAccessClass {name}",
            smoke.timeout,
        )


@pytest.fixture(scope="session")
def bucket_access(custom_objects, core_v1, smoke, target_namespace, bucket_claim, bucket_access_class):
    name = f"pytest-cosi-access-{uuid.uuid4().hex[:10]}"
    secret_name = f"pytest-cosi-secret-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
        "kind": "BucketAccess",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {
            "bucketAccessClassName": bucket_access_class["metadata"]["name"],
            "bucketClaims": [{
                "bucketClaimName": bucket_claim["metadata"]["name"],
                "accessSecretName": secret_name,
                "accessModes": {"objectData": "ReadWrite"},
            }],
            "protocol": "S3",
        },
    }
    custom_objects.create_namespaced_custom_object(
        COSI_GROUP, COSI_VERSION, target_namespace, "bucketaccesses", body
    )
    try:
        _wait_ready(custom_objects, "bucketaccesses", name, target_namespace, f"BucketAccess {name}", smoke.timeout)

        def secret_ready():
            try:
                core_v1.read_namespaced_secret(secret_name, target_namespace)
                return True, ""
            except ApiException as exc:
                if exc.status == 404:
                    return False, f"Secret {secret_name} does not exist yet"
                raise

        e2e_wait.until(secret_ready, f"BucketAccess Secret {secret_name}", timeout=smoke.timeout)
        result = _get_custom(custom_objects, "bucketaccesses", name, target_namespace)
        yield BucketAccessFixture(resource=result, secret_name=secret_name)
    finally:
        _delete_custom(custom_objects, "bucketaccesses", name, target_namespace)
        _wait_custom_deleted(
            custom_objects,
            "bucketaccesses",
            name,
            target_namespace,
            f"BucketAccess {name}",
            smoke.timeout,
        )
        _wait_secret_deleted(
            core_v1,
            secret_name,
            target_namespace,
            f"BucketAccess Secret {secret_name}",
            smoke.timeout,
        )


@pytest.fixture(scope="session")
def consumer_pod(core_v1, smoke, target_namespace, bucket_access):
    name = f"pytest-cosi-consumer-{uuid.uuid4().hex[:10]}"
    object_key = f"pytest-mounted-secret-{uuid.uuid4().hex}.txt"
    script = textwrap.dedent("""
        set -eu
        mount=/var/run/cosi-access
        bucket=""
        key="OBJECT_KEY"
        cleanup() {
          if [ -n "$bucket" ]; then
            aws s3api delete-object --bucket "$bucket" --key "$key" \
              --endpoint-url "$endpoint" --region "$region" >/dev/null 2>&1 || true
          fi
        }
        trap cleanup EXIT
        trap 'exit 143' TERM INT
        mkdir -p /tmp/aws
        printf '[default]\naws_access_key_id = %s\naws_secret_access_key = %s\n' \
          "$(cat "$mount/AWS_ACCESS_KEY_ID")" \
          "$(cat "$mount/AWS_SECRET_ACCESS_KEY")" > /tmp/aws/credentials
        export AWS_SHARED_CREDENTIALS_FILE=/tmp/aws/credentials
        bucket=$(cat "$mount/BUCKET_NAME")
        endpoint=$(cat "$mount/AWS_ENDPOINT_URL")
        region=$(cat "$mount/AWS_DEFAULT_REGION")
        printf 'pytest mounted Secret access test\n' > /tmp/payload
        aws s3api head-bucket --bucket "$bucket" --endpoint-url "$endpoint" --region "$region"
        aws s3api put-object --bucket "$bucket" --key "$key" --body /tmp/payload \
          --endpoint-url "$endpoint" --region "$region" >/dev/null
        size=$(aws s3api head-object --bucket "$bucket" --key "$key" \
          --endpoint-url "$endpoint" --region "$region" --query ContentLength --output text)
        echo "Created object: s3://$bucket/$key"
        echo "Object size: $size bytes"
        echo 'Mounted BucketAccess Secret authenticated and object verification succeeded'
        aws s3api delete-object --bucket "$bucket" --key "$key" \
          --endpoint-url "$endpoint" --region "$region" >/dev/null
        echo 'Object cleanup succeeded'
    """).replace("OBJECT_KEY", object_key).strip()
    pod = {
        "apiVersion": "v1",
        "kind": "Pod",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {
            "restartPolicy": "Never",
            "securityContext": {
                "runAsUser": CONSUMER_USER_ID,
                "runAsGroup": CONSUMER_USER_ID,
                "fsGroup": CONSUMER_USER_ID,
            },
            "containers": [{
                "name": "consumer",
                "image": smoke.consumer_image,
                "command": ["/bin/sh", "-c", script],
                "volumeMounts": [{
                    "name": "access-secret",
                    "mountPath": "/var/run/cosi-access",
                    "readOnly": True,
                }],
            }],
            "volumes": [{
                "name": "access-secret",
                "secret": {
                    "secretName": bucket_access.secret_name,
                    "defaultMode": 0o440,
                },
            }],
        },
    }
    core_v1.create_namespaced_pod(target_namespace, pod)
    try:

        def completed():
            current = core_v1.read_namespaced_pod(name, target_namespace)
            statuses = current.status.container_statuses or []
            if current.status.phase == "Failed":
                terminated = statuses[0].state.terminated if statuses else None
                detail = (
                    f"exit code {terminated.exit_code}: {terminated.reason or 'unknown reason'}"
                    if terminated
                    else current.status.reason or "unknown reason"
                )
                raise RuntimeError(f"consumer pod failed: {detail}")
            if current.status.phase != "Succeeded":
                return False, f"pod phase is {current.status.phase}"
            if not statuses or not statuses[0].state.terminated:
                return False, "consumer container has not terminated"
            terminated = statuses[0].state.terminated
            if terminated.exit_code != 0:
                raise RuntimeError(
                    f"consumer pod exited with code {terminated.exit_code}: "
                    f"{terminated.reason or 'unknown reason'}"
                )
            return True, ""

        e2e_wait.until(completed, f"consumer pod {name} to complete", timeout=smoke.timeout)
        yield core_v1.read_namespaced_pod(name, target_namespace)
    finally:
        try:
            core_v1.delete_namespaced_pod(name, target_namespace, grace_period_seconds=0)
        except ApiException as exc:
            if exc.status != 404:
                raise
        _wait_pod_deleted(core_v1, name, target_namespace, smoke.timeout)


# --- the handle the BucketAccess, BucketClaim and OSAP tests share ---

SESSION_START = datetime.datetime.now(datetime.timezone.utc)  # fixtures of this run are newer


@pytest.fixture(scope="session")
def env(custom_objects, core_v1, apps_v1, smoke, target_namespace, bucket_class, bucket_access_class):
    """What a test needs to create COSI objects and run S3 probes in the target namespace."""
    # imported here: smoke.support re-exports helpers from this module
    from smoke.support.environment import Env
    from smoke.support.sweep import sweep_leftovers
    from smoke.support.workload import close_probe_runner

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
