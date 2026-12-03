"""Reusable Supervisor fixtures for the COSI smoke scenarios."""

import base64
import json
import os
import shlex
import textwrap
import uuid
from dataclasses import dataclass
from typing import Any

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException
from kubernetes.stream import stream

import e2e_wait


GROUP = "objectstorage.k8s.io"
VERSION = "v1alpha2"
OBJECTSTORE_GROUP = "objectstore.vsan.broadcom.com"
OBJECTSTORE_VERSION = "v1alpha1"
OBJECTSTORE_PLURAL = "objectstores"
POLICY_GROUP = "objectstorage.vsphere.vmware.com"
POLICY_VERSION = "v1alpha1"
POLICY_PLURAL = "objectstoreaccesspolicies"
POLICY_NAME = "objectstore-access"
ADMIN_SECRET_NAME = "vboss-admin-secret"
SERVICE_SECRET_PREFIX = "svc-cosi-"
DEFAULT_REGION = "us-east-1"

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
class BootstrapState:
    core_v1: Any
    namespace: str
    pod_name: str
    admin_endpoint: str
    user_id: str
    user_created: bool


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


def _exec_pod(core_v1, namespace, pod_name, command):
    return stream(
        core_v1.connect_get_namespaced_pod_exec,
        pod_name,
        namespace,
        command=["/bin/sh", "-ec", command],
        stderr=True,
        stdin=False,
        stdout=True,
        tty=False,
    )


def _cleanup_bootstrap(state):
    cleanup = [
        "python3 /tmp/cosi_admin.py delete"
        f" --endpoint {shlex.quote(state.admin_endpoint)}"
        f" --user-id {shlex.quote(state.user_id)}"
    ]
    error = None
    try:
        if state.user_created:
            _exec_pod(state.core_v1, state.namespace, state.pod_name, "\n".join(cleanup))
    except Exception as exc:
        error = exc
    try:
        state.core_v1.delete_namespaced_pod(state.pod_name, state.namespace, grace_period_seconds=0)
        _wait_pod_deleted(state.core_v1, state.pod_name, state.namespace, 120)
    except ApiException as exc:
        if exc.status != 404:
            raise
    if error is not None:
        raise error


def _bootstrap_service_secret(core_v1, custom_objects, smoke):
    admin_secret = core_v1.read_namespaced_secret(ADMIN_SECRET_NAME, smoke.objectstore_namespace)
    _validate_secret_key(admin_secret, "akey")
    _validate_secret_key(admin_secret, "secret")
    s3_endpoint, org_id = _objectstore_info(custom_objects, smoke)
    admin_endpoint = _metadata_endpoint(core_v1, smoke)
    service_user = f"{SERVICE_SECRET_PREFIX}{smoke.objectstore_name}"
    pod_name = f"pytest-cosi-bootstrap-{uuid.uuid4().hex[:10]}"
    admin_script = r'''import argparse
import datetime
import hashlib
import hmac
import json
import os
import urllib.error
import urllib.parse
import urllib.request


def signed_request(method, endpoint, path, params):
    parsed = urllib.parse.urlsplit(endpoint)
    query = urllib.parse.urlencode(sorted(params.items()), quote_via=urllib.parse.quote)
    now = datetime.datetime.now(datetime.timezone.utc)
    amz_date = now.strftime("%Y%m%dT%H%M%SZ")
    date = now.strftime("%Y%m%d")
    region = "us-east-1"
    service = "s3"
    payload_hash = hashlib.sha256(b"").hexdigest()
    headers = {
        "host": parsed.netloc,
        "x-amz-content-sha256": payload_hash,
        "x-amz-date": amz_date,
    }
    signed_headers = ";".join(sorted(headers))
    canonical_headers = "".join(f"{key}:{headers[key]}\n" for key in sorted(headers))
    canonical_request = "\n".join([
        method,
        path,
        query,
        canonical_headers,
        signed_headers,
        payload_hash,
    ])
    scope = f"{date}/{region}/{service}/aws4_request"
    string_to_sign = "\n".join([
        "AWS4-HMAC-SHA256",
        amz_date,
        scope,
        hashlib.sha256(canonical_request.encode()).hexdigest(),
    ])

    def derive(key, value):
        return hmac.new(key, value.encode(), hashlib.sha256).digest()

    signing_key = derive(
        derive(derive(("AWS4" + os.environ["AWS_SECRET_ACCESS_KEY"]).encode(), date), region),
        service,
    )
    signing_key = derive(signing_key, "aws4_request")
    signature = hmac.new(signing_key, string_to_sign.encode(), hashlib.sha256).hexdigest()
    headers["authorization"] = (
        f"AWS4-HMAC-SHA256 Credential={os.environ['AWS_ACCESS_KEY_ID']}/{scope}, "
        f"SignedHeaders={signed_headers}, Signature={signature}"
    )
    request = urllib.request.Request(
        urllib.parse.urlunsplit((parsed.scheme, parsed.netloc, path, query, "")),
        method=method,
        headers=headers,
    )
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            return response.status, response.read().decode("utf-8")
    except urllib.error.HTTPError as error:
        body = error.read().decode("utf-8", errors="replace")
        try:
            message = json.loads(body).get("Message", body)
        except json.JSONDecodeError:
            message = body
        raise RuntimeError(
            f"admin API {method} {path} returned {error.code}: {message}"
        ) from error


def choose_account(endpoint, preferred_names):
    _, body = signed_request("GET", endpoint, "/admin/metadata/account", {})
    account_ids = json.loads(body)
    accounts = []
    for account_id in account_ids:
        _, body = signed_request("GET", endpoint, "/admin/account", {"id": account_id})
        details = json.loads(body)
        accounts.append(details)
        if details.get("name") in preferred_names:
            return details
    names = ", ".join(name for name in preferred_names if name)
    available = ", ".join(details.get("name", "<unnamed>") for details in accounts)
    raise RuntimeError(
        f"no ObjectStore account matched [{names}]; available accounts: [{available}]"
    )


def create(args):
    details = choose_account(args.endpoint, args.preferred_account)
    user_id = f"{details['id']}{args.user}"
    try:
        signed_request("GET", args.endpoint, "/admin/user", {"uid": user_id})
    except RuntimeError as error:
        if "returned 404" not in str(error):
            raise
    else:
        raise RuntimeError(f"IAM user {args.user!r} already exists without its COSI Secret")
    with open("/tmp/cosi-user-id", "w", encoding="utf-8") as output:
        output.write(user_id)
    _, body = signed_request("PUT", args.endpoint, "/admin/user", {
        "uid": user_id,
        "display-name": args.user,
        "account-id": details["id"],
        "account-root": "true",
        "generate-key": "true",
        "user-caps": "buckets=*;users=*;usage=read;metadata=read;zone=read",
    })
    response = json.loads(body)
    keys = response.get("keys", [])
    if len(keys) != 1 or not keys[0].get("access_key") or not keys[0].get("secret_key"):
        raise RuntimeError("admin API did not return exactly one access key")
    with open("/tmp/cosi-bootstrap.json", "w", encoding="utf-8") as output:
        json.dump({
            "user_id": user_id,
            "access_key": keys[0]["access_key"],
            "secret_key": keys[0]["secret_key"],
        }, output)
    os.chmod("/tmp/cosi-bootstrap.json", 0o600)


def delete(args):
    try:
        signed_request("DELETE", args.endpoint, "/admin/user", {"uid": args.user_id})
    except RuntimeError as error:
        if "returned 404" not in str(error):
            raise


parser = argparse.ArgumentParser()
parser.add_argument("action", choices=["create", "delete"])
parser.add_argument("--endpoint", required=True)
parser.add_argument("--user")
parser.add_argument("--user-id")
parser.add_argument("--preferred-account", action="append", default=[])
args = parser.parse_args()
if args.action == "create":
    create(args)
else:
    delete(args)
'''
    script = (
        "set -eu\n"
        "cat >/tmp/cosi_admin.py <<'PYTHON'\n"
        f"{admin_script}\n"
        "PYTHON\n"
        "python3 /tmp/cosi_admin.py create "
        f"--endpoint {shlex.quote(admin_endpoint)} "
        f"--user {shlex.quote(service_user)} "
        f"--preferred-account {shlex.quote(org_id)} "
        f"--preferred-account {shlex.quote('svc-cosi')} "
        f"--preferred-account {shlex.quote(smoke.objectstore_name)}\n"
        "sleep 3600"
    )
    pod = client.V1Pod(
        metadata=client.V1ObjectMeta(name=pod_name, namespace=smoke.objectstore_namespace),
        spec=client.V1PodSpec(
            restart_policy="Never",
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
    state = None
    try:
        def running():
            current = core_v1.read_namespaced_pod(pod_name, smoke.objectstore_namespace)
            if current.status.phase == "Failed":
                raise RuntimeError(f"bootstrap pod failed: {current.status.reason or 'unknown reason'}")
            return current.status.phase == "Running", f"bootstrap pod phase is {current.status.phase}"

        e2e_wait.until(running, f"bootstrap pod {pod_name}", timeout=smoke.timeout)
        e2e_wait.until(
            lambda: (
                _exec_pod(
                    core_v1,
                    smoke.objectstore_namespace,
                    pod_name,
                    "if [ -f /tmp/cosi-bootstrap.json ]; then echo ready; else echo waiting; fi",
                ).strip()
                == "ready",
                "bootstrap result is not ready",
            ),
            f"bootstrap pod {pod_name} to create the service key",
            timeout=smoke.timeout,
        )
        user_id = _exec_pod(
            core_v1,
            smoke.objectstore_namespace,
            pod_name,
            "cat /tmp/cosi-user-id",
        ).strip()
        state = BootstrapState(
            core_v1,
            smoke.objectstore_namespace,
            pod_name,
            admin_endpoint,
            user_id,
            True,
        )
        encoded = _exec_pod(
            core_v1,
            smoke.objectstore_namespace,
            pod_name,
            "base64 /tmp/cosi-bootstrap.json | tr -d '\\n'",
        ).strip()
        result = json.loads(base64.b64decode(encoded).decode("utf-8"))
        secret = client.V1Secret(
            metadata=client.V1ObjectMeta(name=smoke.service_secret),
            type="Opaque",
            string_data={
                "akey": result["access_key"],
                "secret": result["secret_key"],
                "iamEndpoint": admin_endpoint,
                "s3Endpoint": s3_endpoint,
                "region": DEFAULT_REGION,
            },
        )
        return core_v1.create_namespaced_secret(smoke.system_namespace, secret), state
    except Exception:
        if state is not None:
            _cleanup_bootstrap(state)
        else:
            try:
                core_v1.delete_namespaced_pod(pod_name, smoke.objectstore_namespace, grace_period_seconds=0)
            except ApiException as error:
                if error.status != 404:
                    raise
        raise


def _get_custom(api, plural, name, namespace=None):
    if namespace is None:
        return api.get_cluster_custom_object(GROUP, VERSION, plural, name)
    return api.get_namespaced_custom_object(GROUP, VERSION, namespace, plural, name)


def _delete_custom(api, plural, name, namespace=None):
    try:
        if namespace is None:
            api.delete_cluster_custom_object(GROUP, VERSION, plural, name)
        else:
            api.delete_namespaced_custom_object(GROUP, VERSION, namespace, plural, name)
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
        service_secret=f"svc-cosi-{objectstore_namespace}-{objectstore_name}",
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
        except (ApiException, RuntimeError) as error:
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
            try:
                core_v1.delete_namespaced_secret(smoke.service_secret, smoke.system_namespace)
            except ApiException as exc:
                if exc.status != 404:
                    raise
            if bootstrap is not None:
                _cleanup_bootstrap(bootstrap)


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
    custom_objects.create_namespaced_custom_object(
        POLICY_GROUP, POLICY_VERSION, target_namespace, POLICY_PLURAL, body
    )
    try:
        yield body
    finally:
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
        "apiVersion": f"{GROUP}/{VERSION}",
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
    custom_objects.create_cluster_custom_object(GROUP, VERSION, "bucketclasses", body)
    try:
        yield _get_custom(custom_objects, "bucketclasses", name)
    finally:
        _delete_custom(custom_objects, "bucketclasses", name)
        _wait_custom_deleted(custom_objects, "bucketclasses", name, None, f"BucketClass {name}", smoke.timeout)


@pytest.fixture(scope="session")
def bucket_claim(custom_objects, smoke, target_namespace, bucket_class):
    name = f"pytest-cosi-claim-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{GROUP}/{VERSION}",
        "kind": "BucketClaim",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {"bucketClassName": bucket_class["metadata"]["name"], "protocols": ["S3"]},
    }
    custom_objects.create_namespaced_custom_object(GROUP, VERSION, target_namespace, "bucketclaims", body)
    try:
        _wait_ready(custom_objects, "bucketclaims", name, target_namespace, f"BucketClaim {name}", smoke.timeout)
        yield _get_custom(custom_objects, "bucketclaims", name, target_namespace)
    finally:
        _delete_custom(custom_objects, "bucketclaims", name, target_namespace)
        _wait_custom_deleted(custom_objects, "bucketclaims", name, target_namespace, f"BucketClaim {name}", smoke.timeout)


@pytest.fixture(scope="session")
def bucket_access_class(custom_objects, smoke, service_secret):
    name = f"pytest-cosi-bac-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{GROUP}/{VERSION}",
        "kind": "BucketAccessClass",
        "metadata": {"name": name},
        "spec": {
            "authenticationType": "Key",
            "driverName": smoke.driver_name,
            "parameters": {"objectStore": smoke.objectstore_ref},
        },
    }
    custom_objects.create_cluster_custom_object(GROUP, VERSION, "bucketaccessclasses", body)
    try:
        yield _get_custom(custom_objects, "bucketaccessclasses", name)
    finally:
        _delete_custom(custom_objects, "bucketaccessclasses", name)
        _wait_custom_deleted(custom_objects, "bucketaccessclasses", name, None, f"BucketAccessClass {name}", smoke.timeout)


@pytest.fixture(scope="session")
def bucket_access(custom_objects, core_v1, smoke, target_namespace, bucket_claim, bucket_access_class):
    name = f"pytest-cosi-access-{uuid.uuid4().hex[:10]}"
    secret_name = f"pytest-cosi-secret-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{GROUP}/{VERSION}",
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
    custom_objects.create_namespaced_custom_object(GROUP, VERSION, target_namespace, "bucketaccesses", body)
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
        result["_access_secret_name"] = secret_name
        yield result
    finally:
        _delete_custom(custom_objects, "bucketaccesses", name, target_namespace)
        _wait_custom_deleted(custom_objects, "bucketaccesses", name, target_namespace, f"BucketAccess {name}", smoke.timeout)
        _wait_secret_deleted(core_v1, secret_name, target_namespace, f"BucketAccess Secret {secret_name}", smoke.timeout)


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
        sleep 3600
    """).replace("OBJECT_KEY", object_key).strip()
    pod = {
        "apiVersion": "v1",
        "kind": "Pod",
        "metadata": {"name": name, "namespace": target_namespace},
        "spec": {
            "restartPolicy": "Never",
            "securityContext": {"runAsUser": 65534, "runAsGroup": 65534, "fsGroup": 65534},
            "containers": [{
                "name": "consumer",
                "image": smoke.consumer_image,
                "command": ["/bin/sh", "-c", script],
                "volumeMounts": [{"name": "access-secret", "mountPath": "/var/run/cosi-access", "readOnly": True}],
            }],
            "volumes": [{"name": "access-secret", "secret": {"secretName": bucket_access["_access_secret_name"], "defaultMode": 0o440}}],
        },
    }
    core_v1.create_namespaced_pod(target_namespace, pod)
    try:
        def ready():
            current = core_v1.read_namespaced_pod(name, target_namespace)
            statuses = current.status.container_statuses or []
            if statuses and statuses[0].ready:
                return True, ""
            return False, f"pod phase is {current.status.phase}"

        e2e_wait.until(ready, f"consumer pod {name} to become ready", timeout=smoke.timeout)

        def verified():
            logs = core_v1.read_namespaced_pod_log(name, target_namespace)
            return ("object verification succeeded" in logs, "object verification not reported yet")

        e2e_wait.until(verified, f"consumer pod {name} to verify an object", timeout=smoke.timeout)
        yield core_v1.read_namespaced_pod(name, target_namespace)
    finally:
        try:
            core_v1.delete_namespaced_pod(name, target_namespace, grace_period_seconds=0)
        except ApiException as exc:
            if exc.status != 404:
                raise
        _wait_pod_deleted(core_v1, name, target_namespace, smoke.timeout)
