"""Reusable Supervisor fixtures for the COSI smoke scenarios."""

import base64
import hashlib
import json
import os
import shlex
import textwrap
import uuid
from dataclasses import dataclass, replace
from pathlib import Path
from typing import Any

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException
from kubernetes.stream import stream

import e2e_wait


COSI_GROUP = "objectstorage.k8s.io"
COSI_VERSION = "v1alpha2"
OBJECTSTORE_GROUP = "objectstore.vsan.broadcom.com"
OBJECTSTORE_VERSION = "v1alpha1"
OBJECTSTORE_PLURAL = "objectstores"
POLICY_GROUP = "objectstorage.vsphere.vmware.com"
POLICY_VERSION = "v1alpha1"
POLICY_PLURAL = "objectstoreaccesspolicies"
POLICY_NAME = "default"
ADMIN_SECRET_NAME = "vboss-admin-secret"
SERVICE_SECRET_PREFIX = "svc-cosi-"
REGION = "us-east-1"
BOOTSTRAP_POD_DEADLINE_SECONDS = 24 * 60 * 60
CONSUMER_USER_ID = 65534
ADMIN_MODULE_PATH = Path(__file__).with_name("cosi_admin.py")
PROBE_MODULE_PATH = Path(__file__).parent / "bucketaccess" / "s3_probe.py"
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
    bootstrap_image: str
    timeout: int


@dataclass(frozen=True)
class BucketAccessFixture:
    resource: dict
    secret_name: str


@dataclass(frozen=True)
class BootstrapState:
    core_v1: Any
    rbac: Any
    namespace: str
    pod_name: str
    service_account: str
    role: str
    role_binding: str
    handoff_secret: str
    admin_endpoint: str
    user_id: str
    user_created: bool


@dataclass(frozen=True)
class PodExecResult:
    stdout: str
    stderr: str
    returncode: Any


def _service_secret_name(namespace, name):
    """The collision-safe Secret name the driver reads (see store/secret_resolver.go)."""
    digest = hashlib.sha256(f"{namespace}/{name}".encode()).hexdigest()
    return f"{SERVICE_SECRET_PREFIX}{namespace}-{name}-{digest[:SERVICE_SECRET_HASH_LENGTH]}"


def _env_int(name, default):
    try:
        return int(os.environ.get(name, default))
    except ValueError as exc:
        raise pytest.UsageError(f"{name} must be an integer") from exc


def _validate_secret_key(secret, key):
    if not secret.data or key not in secret.data:
        raise RuntimeError(f"Secret {secret.metadata.name!r} is missing key {key!r}")


def _objectstore_info(custom_objects, smoke):
    objectstore = custom_objects.get_namespaced_custom_object(
        OBJECTSTORE_GROUP,
        OBJECTSTORE_VERSION,
        smoke.objectstore_namespace,
        OBJECTSTORE_PLURAL,
        smoke.objectstore_name,
    )
    status = objectstore.get("status", {})
    ready = next(
        (condition for condition in status.get("conditions", []) if condition.get("type") == "Ready"),
        None,
    )
    if ready and ready.get("status") != "True":
        raise RuntimeError(
            f"ObjectStore {smoke.objectstore_ref} is not Ready: "
            f"{ready.get('reason', 'unknown')}: {ready.get('message', '')}"
        )
    internal_ips = status.get("internalS3Endpoint", {}).get("ips", [])
    endpoint = internal_ips[0] if internal_ips else status.get("externalS3Endpoint", {}).get("fqdn")
    if not endpoint:
        raise RuntimeError(f"ObjectStore {smoke.objectstore_ref} has no S3 endpoint")
    if "://" not in endpoint:
        endpoint = f"http://{endpoint}"
    return endpoint, objectstore.get("spec", {}).get("org", {}).get("id", "")


def _metadata_endpoint(core_v1, smoke):
    endpoints = core_v1.read_namespaced_endpoints(
        "object-store-metadata-service", smoke.objectstore_namespace
    )
    addresses = [
        address.ip
        for subset in endpoints.subsets or []
        for address in subset.addresses or []
        if address.ip
    ]
    ports = [
        port.port
        for subset in endpoints.subsets or []
        for port in subset.ports or []
        if port.port
    ]
    if not addresses or not ports:
        raise RuntimeError(
            f"ObjectStore {smoke.objectstore_ref} has no ready metadata endpoint"
        )
    return f"http://{addresses[0]}:{ports[0]}"


def _exec_pod(core_v1, namespace, pod_name, command, *, check=True):
    websocket = stream(
        core_v1.connect_get_namespaced_pod_exec,
        pod_name,
        namespace,
        command=["/bin/sh", "-ec", command],
        stderr=True,
        stdin=False,
        stdout=True,
        tty=False,
        _preload_content=False,
    )
    try:
        websocket.run_forever()
        result = PodExecResult(
            stdout=websocket.read_stdout(),
            stderr=websocket.read_stderr(),
            returncode=websocket.returncode,
        )
    finally:
        websocket.close()

    if check and result.returncode != 0:
        detail = result.stderr.strip() or "no stderr output"
        raise RuntimeError(
            f"exec in pod {namespace}/{pod_name} failed with exit code "
            f"{result.returncode}: {detail}"
        )
    return result


def _cleanup_bootstrap_after_error(state, error):
    try:
        _cleanup_bootstrap(state)
    except Exception as cleanup_error:
        # Keep the bootstrap failure as the primary error while retaining the
        # cleanup failure as its cause for diagnosis.
        raise error from cleanup_error
    raise error


def _cleanup_bootstrap(state):
    cleanup = [
        "python3 /tmp/cosi_admin.py delete"
        f" --endpoint {shlex.quote(state.admin_endpoint)}"
        f" --user-id {shlex.quote(state.user_id)}"
    ]
    errors = []

    def attempt(what, action):
        try:
            action()
        except ApiException as exc:
            if exc.status != 404:
                errors.append((what, exc))
        except Exception as exc:
            errors.append((what, exc))

    if state.user_created and state.user_id:
        attempt(
            "delete bootstrap IAM user",
            lambda: _exec_pod(state.core_v1, state.namespace, state.pod_name, "\n".join(cleanup)),
        )

    def delete_pod():
        try:
            state.core_v1.delete_namespaced_pod(
                state.pod_name, state.namespace, grace_period_seconds=0
            )
        except ApiException as exc:
            if exc.status != 404:
                raise
            return
        _wait_pod_deleted(state.core_v1, state.pod_name, state.namespace, 120)

    attempt("delete bootstrap pod", delete_pod)
    attempt(
        "delete bootstrap handoff Secret",
        lambda: state.core_v1.delete_namespaced_secret(state.handoff_secret, state.namespace),
    )
    attempt(
        "delete bootstrap RoleBinding",
        lambda: state.rbac.delete_namespaced_role_binding(state.role_binding, state.namespace),
    )
    attempt(
        "delete bootstrap Role",
        lambda: state.rbac.delete_namespaced_role(state.role, state.namespace),
    )
    attempt(
        "delete bootstrap ServiceAccount",
        lambda: state.core_v1.delete_namespaced_service_account(
            state.service_account, state.namespace
        ),
    )

    if errors:
        details = "; ".join(f"{what}: {error}" for what, error in errors)
        raise RuntimeError(f"bootstrap cleanup failed: {details}") from errors[0][1]


def _bootstrap_service_secret(core_v1, custom_objects, smoke):
    admin_secret = core_v1.read_namespaced_secret(ADMIN_SECRET_NAME, smoke.objectstore_namespace)
    _validate_secret_key(admin_secret, "akey")
    _validate_secret_key(admin_secret, "secret")
    s3_endpoint, org_id = _objectstore_info(custom_objects, smoke)
    admin_endpoint = _metadata_endpoint(core_v1, smoke)
    service_user = f"{SERVICE_SECRET_PREFIX}{smoke.objectstore_name}"
    pod_name = f"pytest-cosi-bootstrap-{uuid.uuid4().hex[:10]}"
    service_account = pod_name
    role = pod_name
    role_binding = pod_name
    handoff_secret = f"{pod_name}-credentials"
    rbac = client.RbacAuthorizationV1Api(core_v1.api_client)
    admin_script = ADMIN_MODULE_PATH.read_text(encoding="utf-8")
    resolve_command = (
        "python3 /tmp/cosi_admin.py resolve "
        f"--endpoint {shlex.quote(admin_endpoint)} "
        f"--user {shlex.quote(service_user)} "
        f"--preferred-account {shlex.quote(org_id)} "
        f"--preferred-account {shlex.quote('svc-cosi')} "
        f"--preferred-account {shlex.quote(smoke.objectstore_name)}"
    )
    create_command = (
        "python3 /tmp/cosi_admin.py create "
        f"--endpoint {shlex.quote(admin_endpoint)} "
        f"--user {shlex.quote(service_user)} "
        f"--handoff-secret-name {shlex.quote(handoff_secret)} "
        f"--handoff-secret-namespace {shlex.quote(smoke.objectstore_namespace)}"
    )
    script = (
        "set -eu\n"
        "cat >/tmp/cosi_admin.py <<'PYTHON'\n"
        f"{admin_script}\n"
        "PYTHON\n"
        "touch /tmp/cosi_admin.ready\n"
        "while :; do sleep 3600; done"
    )
    state = BootstrapState(
        core_v1=core_v1,
        rbac=rbac,
        namespace=smoke.objectstore_namespace,
        pod_name=pod_name,
        service_account=service_account,
        role=role,
        role_binding=role_binding,
        handoff_secret=handoff_secret,
        admin_endpoint=admin_endpoint,
        user_id="",
        user_created=False,
    )
    try:
        core_v1.create_namespaced_service_account(
            smoke.objectstore_namespace,
            client.V1ServiceAccount(metadata=client.V1ObjectMeta(name=service_account)),
        )
        rbac.create_namespaced_role(
            smoke.objectstore_namespace,
            client.V1Role(
                metadata=client.V1ObjectMeta(name=role),
                rules=[client.V1PolicyRule(
                    api_groups=[""], resources=["secrets"], verbs=["create"]
                )],
            ),
        )
        rbac.create_namespaced_role_binding(
            smoke.objectstore_namespace,
            client.V1RoleBinding(
                metadata=client.V1ObjectMeta(name=role_binding),
                role_ref=client.V1RoleRef(
                    api_group="rbac.authorization.k8s.io",
                    kind="Role",
                    name=role,
                ),
                subjects=[client.RbacV1Subject(
                    kind="ServiceAccount",
                    name=service_account,
                    namespace=smoke.objectstore_namespace,
                )],
            ),
        )
        pod = client.V1Pod(
            metadata=client.V1ObjectMeta(name=pod_name, namespace=smoke.objectstore_namespace),
            spec=client.V1PodSpec(
                restart_policy="Never",
                service_account_name=service_account,
                active_deadline_seconds=BOOTSTRAP_POD_DEADLINE_SECONDS,
                containers=[client.V1Container(
                    name="bootstrap",
                    image=smoke.bootstrap_image,
                    command=["/bin/sh", "-ec", script],
                    env=[
                        client.V1EnvVar(name="AWS_ACCESS_KEY_ID", value_from=client.V1EnvVarSource(
                            secret_key_ref=client.V1SecretKeySelector(name=ADMIN_SECRET_NAME, key="akey"))),
                        client.V1EnvVar(name="AWS_SECRET_ACCESS_KEY", value_from=client.V1EnvVarSource(
                            secret_key_ref=client.V1SecretKeySelector(name=ADMIN_SECRET_NAME, key="secret"))),
                    ],
                )],
            ),
        )
        core_v1.create_namespaced_pod(smoke.objectstore_namespace, pod)
    except Exception as error:
        _cleanup_bootstrap_after_error(state, error)
    try:

        def running():
            current = core_v1.read_namespaced_pod(pod_name, smoke.objectstore_namespace)
            if current.status.phase == "Failed":
                raise RuntimeError(f"bootstrap pod failed: {current.status.reason or 'unknown reason'}")
            if current.status.phase != "Running":
                return False, f"bootstrap pod phase is {current.status.phase}"
            ready = _exec_pod(
                core_v1,
                smoke.objectstore_namespace,
                pod_name,
                "test -f /tmp/cosi_admin.ready",
                check=False,
            )
            return ready.returncode == 0, "bootstrap module is not ready yet"

        e2e_wait.until(running, f"bootstrap pod {pod_name}", timeout=smoke.timeout)
        resolved = _exec_pod(
            core_v1,
            smoke.objectstore_namespace,
            pod_name,
            resolve_command,
        )
        resolved_lines = [line for line in resolved.stdout.splitlines() if line.strip()]
        if not resolved_lines:
            raise RuntimeError("bootstrap resolve command returned no JSON output")
        identity = json.loads(resolved_lines[-1])
        state = replace(
            state,
            user_id=identity["user_id"],
            # The resolve/create sequence assumes bootstrap runs for this
            # service user are serialized; the service Secret name is shared.
            user_created=True,
        )
        create_command += f" --account-id {shlex.quote(identity['account_id'])}"
        execution = _exec_pod(
            core_v1,
            smoke.objectstore_namespace,
            pod_name,
            create_command,
        )
        output_lines = [line for line in execution.stdout.splitlines() if line.strip()]
        if not output_lines:
            raise RuntimeError("bootstrap create command returned no JSON output")
        result = json.loads(output_lines[-1])
        user_id = result["user_id"]
        state = replace(state, user_id=user_id, user_created=True)

        def handoff_ready():
            try:
                handoff = core_v1.read_namespaced_secret(
                    handoff_secret, smoke.objectstore_namespace
                )
            except ApiException as exc:
                if exc.status == 404:
                    return False, f"handoff Secret {handoff_secret} does not exist yet"
                raise
            required = {"user_id", "access_key", "secret_key"}
            missing = required - set(handoff.data or {})
            if missing:
                return False, f"handoff Secret is missing {', '.join(sorted(missing))}"
            return True, ""

        e2e_wait.until(
            handoff_ready,
            f"bootstrap handoff Secret {handoff_secret}",
            timeout=smoke.timeout,
        )
        handoff = core_v1.read_namespaced_secret(handoff_secret, smoke.objectstore_namespace)
        result = {
            key: base64.b64decode(handoff.data[key]).decode("utf-8")
            for key in ("access_key", "secret_key")
        }
        core_v1.delete_namespaced_secret(handoff_secret, smoke.objectstore_namespace)
        _wait_secret_deleted(
            core_v1,
            handoff_secret,
            smoke.objectstore_namespace,
            f"bootstrap handoff Secret {handoff_secret}",
            smoke.timeout,
        )
        secret = client.V1Secret(
            metadata=client.V1ObjectMeta(name=smoke.service_secret),
            type="Opaque",
            string_data={
                "akey": result["access_key"],
                "secret": result["secret_key"],
                "iamEndpoint": admin_endpoint,
                "s3Endpoint": s3_endpoint,
                "region": REGION,
            },
        )
        return core_v1.create_namespaced_secret(smoke.system_namespace, secret), state
    except Exception as error:
        _cleanup_bootstrap_after_error(state, error)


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
    return SmokeConfig(
        system_namespace=os.environ.get("COSI_SYSTEM_NAMESPACE", "vmware-system-cosi"),
        target_namespace=target_namespace,
        objectstore_name=objectstore_name,
        objectstore_namespace=objectstore_namespace,
        objectstore_ref=f"{objectstore_namespace}/{objectstore_name}",
        service_secret=_service_secret_name(objectstore_namespace, objectstore_name),
        driver_name=cfg.driver.name,
        consumer_image=os.environ.get("COSI_CONSUMER_IMAGE", "amazon/aws-cli:2.27.41"),
        bootstrap_image=os.environ.get("COSI_BOOTSTRAP_IMAGE", "python:3.12-slim"),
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


@pytest.fixture(scope="session")
def service_secret(core_v1, custom_objects, smoke):
    created = False
    bootstrap = None
    try:
        secret = core_v1.read_namespaced_secret(smoke.service_secret, smoke.system_namespace)
    except ApiException as exc:
        if exc.status != 404:
            raise
        try:
            secret, bootstrap = _bootstrap_service_secret(core_v1, custom_objects, smoke)
        except Exception as error:
            pytest.fail(
                f"could not bootstrap service Secret {smoke.system_namespace}/{smoke.service_secret}: {error}",
                pytrace=False,
            )
        created = True

    required = {"akey", "secret", "iamEndpoint", "s3Endpoint"}
    missing = sorted(required - set(secret.data or {}))
    if missing:
        pytest.fail(f"service Secret is missing keys: {', '.join(missing)}", pytrace=False)

    try:
        yield secret.metadata.name
    finally:
        if created:
            cleanup_errors = []
            try:
                core_v1.delete_namespaced_secret(smoke.service_secret, smoke.system_namespace)
            except ApiException as exc:
                if exc.status != 404:
                    cleanup_errors.append(("delete service Secret", exc))
            if bootstrap is not None:
                try:
                    _cleanup_bootstrap(bootstrap)
                except Exception as error:
                    cleanup_errors.append(("clean up bootstrap resources", error))
            if cleanup_errors:
                details = "; ".join(f"{what}: {error}" for what, error in cleanup_errors)
                raise RuntimeError(f"service Secret cleanup failed: {details}") from cleanup_errors[0][1]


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


# --- BucketAccess access-matrix fixtures --------------------------------------------

@pytest.fixture(scope="session")
def other_bucket_claim(custom_objects, smoke, target_namespace, bucket_class):
    """A second bucket in the same account that no matrix key may reach."""
    name = f"pytest-cosi-other-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
        "kind": "BucketClaim",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {"bucketClassName": bucket_class["metadata"]["name"], "protocols": ["S3"]},
    }
    custom_objects.create_namespaced_custom_object(
        COSI_GROUP, COSI_VERSION, target_namespace, "bucketclaims", body
    )
    bound = None
    try:
        _wait_ready(custom_objects, "bucketclaims", name, target_namespace, f"BucketClaim {name}", smoke.timeout)
        claim = _get_custom(custom_objects, "bucketclaims", name, target_namespace)
        bound = claim["status"]["boundBucketName"]
        yield claim
    finally:
        _delete_custom(custom_objects, "bucketclaims", name, target_namespace)
        _wait_custom_deleted(custom_objects, "bucketclaims", name, target_namespace, f"BucketClaim {name}", smoke.timeout)
        if bound:
            _wait_custom_deleted(custom_objects, "buckets", bound, None, f"Bucket {bound}", smoke.timeout)


@dataclass(frozen=True)
class MatrixAccess:
    combo: str
    name: str
    secret_name: str
    rejected: str  # non-empty when the API refused the BucketAccess at creation


@pytest.fixture(scope="session")
def matrix_accesses(custom_objects, core_v1, smoke, target_namespace, bucket_claim, bucket_access_class):
    """One BucketAccess for each of the 63 combinations that grant at least one mode."""
    from smoke.bucketaccess import access_matrix as matrix

    suffix = uuid.uuid4().hex[:8]
    created, accesses = [], []
    try:
        for combo in matrix.combinations():
            if combo == (matrix.UNSET,) * 3:
                continue  # no access at all is covered by its own test
            cid = matrix.combo_id(*combo)
            name = f"pytest-cosi-mx-{cid.lower()}-{suffix}"
            secret_name = f"{name}-secret"
            body = {
                "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
                "kind": "BucketAccess",
                "metadata": {"name": name, "namespace": target_namespace},
                "spec": {
                    "bucketAccessClassName": bucket_access_class["metadata"]["name"],
                    "protocol": "S3",
                    "bucketClaims": [{
                        "bucketClaimName": bucket_claim["metadata"]["name"],
                        "accessSecretName": secret_name,
                        "accessModes": matrix.access_modes(*combo),
                    }],
                },
            }
            try:
                custom_objects.create_namespaced_custom_object(
                    COSI_GROUP, COSI_VERSION, target_namespace, "bucketaccesses", body
                )
            except ApiException as exc:
                if exc.status in (400, 422):
                    accesses.append(MatrixAccess(cid, name, secret_name, rejected=exc.reason or str(exc.status)))
                    continue
                raise
            created.append((name, secret_name))
            accesses.append(MatrixAccess(cid, name, secret_name, rejected=""))

        # The sidecar provisions one BucketAccess at a time, so allow time per object.
        timeout = max(smoke.timeout, 30 * len(created))

        def all_ready():
            pending = []
            for name, _ in created:
                status = _get_custom(custom_objects, "bucketaccesses", name, target_namespace).get("status", {})
                if status.get("readyToUse") is not True:
                    pending.append(f"{name}: {status.get('error') or 'not ready'}")
            return not pending, f"{len(pending)} not ready, first: {pending[:1]}"

        e2e_wait.until(all_ready, f"{len(created)} matrix BucketAccesses", timeout=timeout, interval=5)
        yield accesses
    finally:
        for name, _ in created:
            _delete_custom(custom_objects, "bucketaccesses", name, target_namespace)
        for name, secret_name in created:
            _wait_custom_deleted(custom_objects, "bucketaccesses", name, target_namespace,
                                 f"BucketAccess {name}", max(smoke.timeout, 30 * len(created)))
            _wait_secret_deleted(core_v1, secret_name, target_namespace,
                                 f"BucketAccess Secret {secret_name}", smoke.timeout)


@pytest.fixture(scope="session")
def apps_v1(api_client):
    return client.AppsV1Api(api_client)


@pytest.fixture(scope="session")
def scenario_env(custom_objects, core_v1, apps_v1, smoke, target_namespace, bucket_class, bucket_access_class):
    """The handle the BucketAccess scenarios use to create objects and run S3 probes."""
    from smoke.bucketaccess.helpers import Env

    return Env(
        custom_objects=custom_objects, core_v1=core_v1, apps_v1=apps_v1, smoke=smoke,
        namespace=target_namespace, bucket_class=bucket_class["metadata"]["name"],
        access_class=bucket_access_class["metadata"]["name"],
    )


@pytest.fixture(scope="session")
def matrix_results(scenario_env, matrix_accesses, bucket_claim, other_bucket_claim):
    """Run the S3 probe workload with every combination's key and return {combination: {op: status}}."""
    from smoke.bucketaccess.helpers import read_creds, run_probe

    live = [a for a in matrix_accesses if not a.rejected]
    creds = {}
    for access in live:
        creds[access.combo] = read_creds(scenario_env, access.secret_name)
    other_bucket = other_bucket_claim["status"]["boundBucketName"]
    return run_probe(
        scenario_env, "matrix", creds, extra_args=[other_bucket],
        timeout=max(scenario_env.smoke.timeout, 20 * len(live)),
    )
