"""Shared helpers for the BucketAccess smoke scenarios: object lifecycle and the S3 probe runner."""

import base64
import json
import shlex
import uuid
from contextlib import contextmanager
from dataclasses import dataclass
from typing import Any

from kubernetes import client
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.conftest import (
    COSI_GROUP, COSI_VERSION, CONSUMER_USER_ID, PROBE_MODULE_PATH,
    _delete_custom, _get_custom, _wait_custom_deleted, _wait_pod_deleted,
    _wait_ready, _wait_secret_deleted,
)

DENIED = 403
CRED_KEYS = ("AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_ENDPOINT_URL", "BUCKET_NAME")


@dataclass
class Env:
    """Everything a scenario needs to create and clean up COSI objects."""
    custom_objects: Any
    core_v1: Any
    apps_v1: Any
    smoke: Any
    namespace: str
    bucket_class: str
    access_class: str


def read_creds(env, secret_name, namespace=None):
    """The credentials a BucketAccess Secret carries, decoded (BUCKET_NAME may be absent)."""
    data = env.core_v1.read_namespaced_secret(secret_name, namespace or env.namespace).data
    return {k: base64.b64decode(v).decode() for k, v in data.items() if k in CRED_KEYS}


def service_creds(env):
    """The driver's svc-cosi credential, shaped like a BucketAccess Secret (for IAM calls)."""
    data = env.core_v1.read_namespaced_secret(env.smoke.service_secret, env.smoke.system_namespace).data
    decoded = {k: base64.b64decode(v).decode() for k, v in data.items()}
    return {
        "AWS_ACCESS_KEY_ID": decoded["akey"], "AWS_SECRET_ACCESS_KEY": decoded["secret"],
        "AWS_ENDPOINT_URL": decoded["iamEndpoint"],
    }


@contextmanager
def claim(env, wait=True):
    """A BucketClaim (and its bucket), deleted on exit. Yields (claim name, bucket name)."""
    name = f"pytest-cosi-sc-{uuid.uuid4().hex[:10]}"
    body = {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketClaim",
        "metadata": {"name": name, "namespace": env.namespace},
        "spec": {"bucketClassName": env.bucket_class, "protocols": ["S3"]},
    }
    env.custom_objects.create_namespaced_custom_object(COSI_GROUP, COSI_VERSION, env.namespace, "bucketclaims", body)
    bucket = None
    try:
        if wait:
            _wait_ready(env.custom_objects, "bucketclaims", name, env.namespace, f"BucketClaim {name}", env.smoke.timeout)
        bucket = _get_custom(env.custom_objects, "bucketclaims", name, env.namespace).get("status", {}).get("boundBucketName")
        yield name, bucket
    finally:
        if bucket is None:
            try:
                bucket = _get_custom(env.custom_objects, "bucketclaims", name, env.namespace).get("status", {}).get("boundBucketName")
            except ApiException:
                pass
        _delete_custom(env.custom_objects, "bucketclaims", name, env.namespace)
        _wait_custom_deleted(env.custom_objects, "bucketclaims", name, env.namespace, f"BucketClaim {name}", env.smoke.timeout * 3)
        if bucket:
            _wait_custom_deleted(env.custom_objects, "buckets", bucket, None, f"Bucket {bucket}", env.smoke.timeout * 3)


def access_body(env, name, entries, access_class=None):
    """entries: list of (claim name, secret name, accessModes)."""
    return {
        "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketAccess",
        "metadata": {"name": name, "namespace": env.namespace},
        "spec": {
            "bucketAccessClassName": access_class or env.access_class, "protocol": "S3",
            "bucketClaims": [
                {"bucketClaimName": c, "accessSecretName": s, "accessModes": modes} for c, s, modes in entries
            ],
        },
    }


def wait_secret(env, secret_name, timeout=None):
    def check():
        try:
            env.core_v1.read_namespaced_secret(secret_name, env.namespace)
            return True, ""
        except ApiException as exc:
            if exc.status == 404:
                return False, f"Secret {secret_name} does not exist yet"
            raise
    e2e_wait.until(check, f"Secret {secret_name}", timeout=timeout or env.smoke.timeout)


@contextmanager
def access(env, entries, access_class=None, wait=True, timeout=None):
    """A BucketAccess, deleted on exit. Yields (name, uid)."""
    name = f"pytest-cosi-sa-{uuid.uuid4().hex[:10]}"
    env.custom_objects.create_namespaced_custom_object(
        COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", access_body(env, name, entries, access_class))
    try:
        if wait:
            _wait_ready(env.custom_objects, "bucketaccesses", name, env.namespace, f"BucketAccess {name}", timeout or env.smoke.timeout)
            for _, secret, _ in entries:
                wait_secret(env, secret)
        uid = _get_custom(env.custom_objects, "bucketaccesses", name, env.namespace)["metadata"]["uid"]
        yield name, uid
    finally:
        delete_access(env, name, [s for _, s, _ in entries])


def delete_access(env, name, secrets):
    _delete_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
    _wait_custom_deleted(env.custom_objects, "bucketaccesses", name, env.namespace, f"BucketAccess {name}", env.smoke.timeout * 2)
    for secret in secrets:
        _wait_secret_deleted(env.core_v1, secret, env.namespace, f"Secret {secret}", env.smoke.timeout)


def secret_names(prefix, count=1):
    return [f"{prefix}-{uuid.uuid4().hex[:8]}" for _ in range(count)]


def run_probe(env, mode, creds, spec=None, extra_args=(), timeout=None):
    """Run the S3 probe in a pod in the claim namespace and return its parsed result.

    creds maps a name to {"AWS_ACCESS_KEY_ID": ..., "AWS_SECRET_ACCESS_KEY": ...,
    "AWS_ENDPOINT_URL": ..., optionally "BUCKET_NAME": ...}. The values are copied
    into a short-lived Secret mounted at <root>/<name>/<KEY>.
    """
    name = f"pytest-cosi-probe-{uuid.uuid4().hex[:10]}"
    data = {f"{who}.{key}": value for who, c in creds.items() for key, value in c.items()}
    env.core_v1.create_namespaced_secret(env.namespace, client.V1Secret(
        metadata=client.V1ObjectMeta(name=name), type="Opaque", string_data=data))
    script = base64.b64encode(PROBE_MODULE_PATH.read_bytes()).decode()
    command = (
        "set -eu; echo " + script + " | base64 -d > /tmp/s3_probe.py; "
        f"python3 /tmp/s3_probe.py {mode} /var/run/cosi-probe " + " ".join(shlex.quote(a) for a in extra_args)
    )
    items = [client.V1KeyToPath(key=f"{who}.{key}", path=f"{who}/{key}") for who, c in creds.items() for key in c]
    pod = client.V1Pod(
        metadata=client.V1ObjectMeta(name=name, namespace=env.namespace),
        spec=client.V1PodSpec(
            restart_policy="Never",
            security_context=client.V1PodSecurityContext(
                run_as_user=CONSUMER_USER_ID, run_as_group=CONSUMER_USER_ID, fs_group=CONSUMER_USER_ID),
            containers=[client.V1Container(
                name="probe", image=env.smoke.bootstrap_image, command=["/bin/sh", "-c", command],
                env=[client.V1EnvVar(name="SPEC", value=json.dumps(spec or {}))],
                volume_mounts=[client.V1VolumeMount(name="creds", mount_path="/var/run/cosi-probe", read_only=True)],
            )],
            volumes=[client.V1Volume(name="creds", secret=client.V1SecretVolumeSource(
                secret_name=name, items=items, default_mode=0o440))],
        ),
    )
    env.core_v1.create_namespaced_pod(env.namespace, pod)
    try:
        def finished():
            phase = env.core_v1.read_namespaced_pod(name, env.namespace).status.phase
            return phase in ("Succeeded", "Failed"), f"probe pod phase is {phase}"
        e2e_wait.until(finished, f"probe pod {name}", timeout=timeout or max(env.smoke.timeout, 300), interval=3)
        logs = log_text(env.core_v1.read_namespaced_pod_log(name, env.namespace))
        lines = [line for line in logs.splitlines() if line.startswith("RESULT ")]
        if not lines:
            raise RuntimeError(f"probe pod produced no result:\n{logs[-2000:]}")
        return json.loads(lines[-1][len("RESULT "):])
    finally:
        for cleanup in (
            lambda: env.core_v1.delete_namespaced_pod(name, env.namespace, grace_period_seconds=0),
            lambda: env.core_v1.delete_namespaced_secret(name, env.namespace),
        ):
            try:
                cleanup()
            except ApiException as exc:
                if exc.status != 404:
                    raise
        _wait_pod_deleted(env.core_v1, name, env.namespace, env.smoke.timeout)


def log_text(raw):
    """Pod log as plain text. Some client versions return the repr of bytes (b'...\\n')."""
    if isinstance(raw, bytes):
        return raw.decode("utf-8", "replace")
    if raw.startswith(("b'", 'b"')):
        try:
            import ast
            decoded = ast.literal_eval(raw)
            if isinstance(decoded, bytes):
                return decoded.decode("utf-8", "replace")
        except (ValueError, SyntaxError):
            pass
    return raw


def statuses(result):
    """{request id: HTTP status} from an exec result."""
    return {item["id"]: item["status"] for item in result}


def req(rid, who, method, path, query=(), body="", md5=False, headers=None):
    item = {"id": rid, "creds": who, "method": method, "path": path, "query": [list(q) for q in query], "body": body}
    if md5:
        item["md5"] = True
    if headers:
        item["headers"] = headers
    return item


def restart_cosi_controller(env):
    """Roll the upstream COSI controller (kube-system/cosi-controller) and wait until it is available."""
    _rollout(env, "cosi-controller", "kube-system")


def restart_driver(env):
    """Roll the driver Deployment (driver and sidecar restart) and wait until it is available."""
    _rollout(env, "vsphere-cosi-controller", env.smoke.system_namespace)


def _rollout(env, deployment, namespace):
    import datetime
    stamp = datetime.datetime.now(datetime.timezone.utc).isoformat()
    env.apps_v1.patch_namespaced_deployment(deployment, namespace, {
        "spec": {"template": {"metadata": {"annotations": {"pytest.cosi/restartedAt": stamp}}}}})

    def rolled():
        d = env.apps_v1.read_namespaced_deployment(deployment, namespace)
        s = d.status
        done = (s.observed_generation or 0) >= d.metadata.generation and (s.updated_replicas or 0) == d.spec.replicas \
            and (s.available_replicas or 0) == d.spec.replicas and (s.unavailable_replicas or 0) == 0
        return done, f"rollout not finished: {s.updated_replicas}/{d.spec.replicas} updated"
    e2e_wait.until(rolled, f"Deployment {namespace}/{deployment} rollout", timeout=300, interval=3)
