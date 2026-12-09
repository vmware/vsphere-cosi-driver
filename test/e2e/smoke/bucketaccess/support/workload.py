"""Run the S3 probe as a workload pod and read back what it saw."""

import ast
import base64
import json
import shlex
import uuid
from pathlib import Path

from kubernetes import client
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess.support.k8s import CONSUMER_USER_ID, wait_pod_deleted

PROBE_SCRIPT = Path(__file__).with_name("s3_probe.py")
CREDENTIALS_MOUNT = "/var/run/cosi-probe"
DENIED = 403  # what a policy denial returns for object and bucket-data calls


def run_probe(env, mode, credentials, spec=None, extra_args=(), timeout=None):
    """Run the probe in a pod in the test namespace and return its parsed result.

    credentials maps a label to {"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_ENDPOINT_URL",
    optionally "BUCKET_NAME"}. They are copied into a short-lived Secret mounted at
    <mount>/<label>/<KEY>, so the pod uses them exactly as an application would.
    """
    name = f"pytest-cosi-probe-{uuid.uuid4().hex[:10]}"
    _create_credentials_secret(env, name, credentials)
    env.core_v1.create_namespaced_pod(env.namespace, _probe_pod(env, name, mode, credentials, spec, extra_args))
    try:
        _wait_for_pod(env, name, timeout or max(env.smoke.timeout, 300))
        return _parse_result(log_text(env.core_v1.read_namespaced_pod_log(name, env.namespace)))
    finally:
        _remove_pod_and_secret(env, name)


def request(rid, who, method, path, query=(), body="", md5=False, headers=None):
    """One S3 call for the probe's `exec` mode, signed with credentials labelled `who`."""
    item = {"id": rid, "creds": who, "method": method, "path": path,
            "query": [list(pair) for pair in query], "body": body}
    if md5:
        item["md5"] = True
    if headers:
        item["headers"] = headers
    return item


OBJECT_KEY = "scenario-object"


def put_object(rid, who, bucket, key=OBJECT_KEY):
    return request(rid, who, "PUT", f"/{bucket}/{key}", body="x")


def get_object(rid, who, bucket, key=OBJECT_KEY):
    return request(rid, who, "GET", f"/{bucket}/{key}")


def delete_object(rid, who, bucket, key=OBJECT_KEY):
    return request(rid, who, "DELETE", f"/{bucket}/{key}")


def list_objects(rid, who, bucket):
    return request(rid, who, "GET", f"/{bucket}", [("list-type", "2")])


def statuses(result):
    """{request id: HTTP status} from an `exec` result."""
    return {item["id"]: item["status"] for item in result}


def log_text(raw):
    """Pod log as text. Some client versions return the repr of bytes (b'...\\n')."""
    if isinstance(raw, bytes):
        return raw.decode("utf-8", "replace")
    if raw.startswith(("b'", 'b"')):
        try:
            decoded = ast.literal_eval(raw)
        except (ValueError, SyntaxError):
            return raw
        if isinstance(decoded, bytes):
            return decoded.decode("utf-8", "replace")
    return raw


def _create_credentials_secret(env, name, credentials):
    data = {f"{who}.{key}": value for who, creds in credentials.items() for key, value in creds.items()}
    env.core_v1.create_namespaced_secret(env.namespace, client.V1Secret(
        metadata=client.V1ObjectMeta(name=name), type="Opaque", string_data=data))


def _probe_pod(env, name, mode, credentials, spec, extra_args):
    script = base64.b64encode(PROBE_SCRIPT.read_bytes()).decode()
    command = (
        f"set -eu; echo {script} | base64 -d > /tmp/s3_probe.py; "
        f"python3 /tmp/s3_probe.py {mode} {CREDENTIALS_MOUNT} " + " ".join(shlex.quote(a) for a in extra_args)
    )
    items = [client.V1KeyToPath(key=f"{who}.{key}", path=f"{who}/{key}")
             for who, creds in credentials.items() for key in creds]
    return client.V1Pod(
        metadata=client.V1ObjectMeta(name=name, namespace=env.namespace),
        spec=client.V1PodSpec(
            restart_policy="Never",
            security_context=client.V1PodSecurityContext(
                run_as_user=CONSUMER_USER_ID, run_as_group=CONSUMER_USER_ID, fs_group=CONSUMER_USER_ID),
            containers=[client.V1Container(
                name="probe", image=env.smoke.bootstrap_image, command=["/bin/sh", "-c", command],
                env=[client.V1EnvVar(name="SPEC", value=json.dumps(spec or {}))],
                volume_mounts=[client.V1VolumeMount(name="creds", mount_path=CREDENTIALS_MOUNT, read_only=True)],
            )],
            volumes=[client.V1Volume(name="creds", secret=client.V1SecretVolumeSource(
                secret_name=name, items=items, default_mode=0o440))],
        ),
    )


def _wait_for_pod(env, name, timeout):
    def finished():
        phase = env.core_v1.read_namespaced_pod(name, env.namespace).status.phase
        return phase in ("Succeeded", "Failed"), f"probe pod phase is {phase}"
    e2e_wait.until(finished, f"probe pod {name}", timeout=timeout, interval=3)


def _parse_result(logs):
    lines = [line for line in logs.splitlines() if line.startswith("RESULT ")]
    if not lines:
        raise RuntimeError(f"probe pod produced no result:\n{logs[-2000:]}")
    return json.loads(lines[-1][len("RESULT "):])


def _remove_pod_and_secret(env, name):
    for remove in (
        lambda: env.core_v1.delete_namespaced_pod(name, env.namespace, grace_period_seconds=0),
        lambda: env.core_v1.delete_namespaced_secret(name, env.namespace),
    ):
        try:
            remove()
        except ApiException as exc:
            if exc.status != 404:
                raise
    wait_pod_deleted(env.core_v1, name, env.namespace, env.smoke.timeout)
