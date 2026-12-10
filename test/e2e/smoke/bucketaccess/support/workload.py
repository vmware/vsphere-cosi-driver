"""Run the S3 probe as a workload pod and read back what it saw."""

import ast
import base64
import html
import json
import re
import shlex
import urllib.parse
import uuid
from pathlib import Path

from kubernetes import client
from kubernetes.client.rest import ApiException
from kubernetes.stream import stream

import e2e_wait
from smoke.bucketaccess.support.k8s import CONSUMER_USER_ID, wait_pod_deleted

PROBE_SCRIPT = Path(__file__).with_name("s3_probe.py")
PROBE_PATH = "/tmp/s3_probe.py"  # where the runner pod keeps the script
DENIED = 403  # what a policy denial returns for object and bucket-data calls


def run_probe(env, mode, credentials, spec=None, extra_args=(), timeout=None):
    """Run the probe in the session's runner pod and return its parsed result.

    credentials maps a label to {"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_ENDPOINT_URL",
    optionally "BUCKET_NAME"}. They travel over the exec stream and live in a temporary file in
    the pod for the length of the call, so no Secret is created and no pod is started per probe.
    """
    pod = probe_runner(env)
    payload = json.dumps({"creds": credentials, "spec": spec or {}})  # ASCII, so characters == bytes
    path = f"/tmp/probe-{uuid.uuid4().hex[:10]}.json"
    args = " ".join(shlex.quote(a) for a in extra_args)
    command = (f"set -eu; trap 'rm -f {path}' EXIT; head -c {len(payload)} > {path}; "
               f"python3 {PROBE_PATH} {mode} {path} {args}")
    stdout, stderr, code = _exec_with_stdin(env, pod, command, payload, timeout or max(env.smoke.timeout, 300))
    if code != 0:
        raise RuntimeError(f"probe exited with {code}:\n{stdout[-1500:]}\n{stderr[-1500:]}")
    return _parse_result(stdout)


def probe_runner(env):
    """The long-lived pod that runs every probe; created on first use, removed by close_probe_runner."""
    if env.probe_pod:
        return env.probe_pod
    name = f"pytest-cosi-probe-runner-{uuid.uuid4().hex[:8]}"
    script = base64.b64encode(PROBE_SCRIPT.read_bytes()).decode()
    env.core_v1.create_namespaced_pod(env.namespace, client.V1Pod(
        metadata=client.V1ObjectMeta(name=name, namespace=env.namespace),
        spec=client.V1PodSpec(
            restart_policy="Never", termination_grace_period_seconds=0,
            security_context=client.V1PodSecurityContext(
                run_as_user=CONSUMER_USER_ID, run_as_group=CONSUMER_USER_ID, fs_group=CONSUMER_USER_ID),
            containers=[client.V1Container(
                name="probe", image=env.smoke.bootstrap_image,
                command=["/bin/sh", "-c", f"echo {script} | base64 -d > {PROBE_PATH}; exec sleep 86400"],
            )],
        )))

    def ready():
        pod = env.core_v1.read_namespaced_pod(name, env.namespace)
        statuses_ = pod.status.container_statuses or []
        return bool(statuses_) and all(c.ready for c in statuses_), f"runner pod phase is {pod.status.phase}"

    try:
        e2e_wait.until(ready, f"probe runner pod {name}", timeout=max(env.smoke.timeout, 300), interval=2)
    except BaseException:
        _delete_pod(env, name)
        raise
    env.probe_pod = name
    return name


def close_probe_runner(env):
    """Remove the runner pod, if one was started."""
    if env.probe_pod:
        _delete_pod(env, env.probe_pod)
        env.probe_pod = ""


def _delete_pod(env, name):
    try:
        env.core_v1.delete_namespaced_pod(name, env.namespace, grace_period_seconds=0)
    except ApiException as exc:
        if exc.status != 404:
            raise
    wait_pod_deleted(env.core_v1, name, env.namespace, env.smoke.timeout)


def _exec_with_stdin(env, pod, command, stdin_text, timeout):
    """Run `command` in the pod, feeding stdin_text; returns (stdout, stderr, exit code)."""
    websocket = stream(
        env.core_v1.connect_get_namespaced_pod_exec, pod, env.namespace,
        command=["/bin/sh", "-c", command], stdin=True, stdout=True, stderr=True, tty=False,
        _preload_content=False)
    try:
        websocket.write_stdin(stdin_text)
        websocket.run_forever(timeout=timeout)
        if websocket.is_open():
            raise TimeoutError(f"probe in pod {pod} did not finish within {timeout}s")
        return websocket.read_stdout(), websocket.read_stderr(), websocket.returncode
    finally:
        websocket.close()


def request(rid, who, method, path, query=(), body="", md5=False, headers=None, body_limit=None):
    """One S3 call for the probe's `exec` mode, signed with credentials labelled `who`."""
    item = {"id": rid, "creds": who, "method": method, "path": path,
            "query": [list(pair) for pair in query], "body": body}
    if body_limit:
        item["body_limit"] = body_limit
    if md5:
        item["md5"] = True
    if headers:
        item["headers"] = headers
    return item


OBJECT_KEY = "scenario-object"


def put_object(rid, who, bucket, key=OBJECT_KEY, body="x"):
    return request(rid, who, "PUT", f"/{bucket}/{key}", body=body)


def get_object(rid, who, bucket, key=OBJECT_KEY, headers=None):
    return request(rid, who, "GET", f"/{bucket}/{key}", headers=headers)


def delete_object(rid, who, bucket, key=OBJECT_KEY):
    return request(rid, who, "DELETE", f"/{bucket}/{key}")


def list_objects(rid, who, bucket):
    return request(rid, who, "GET", f"/{bucket}", [("list-type", "2")])


def bodies(result):
    """{request id: response body} from an `exec` result (bodies are truncated by body_limit)."""
    return {item["id"]: item["body"] for item in result}


def statuses(result):
    """{request id: HTTP status} from an `exec` result."""
    return {item["id"]: item["status"] for item in result}


def parse_user_policy(item):
    """The policy document in a GetUserPolicy `exec` result ({} when the call failed)."""
    if item["status"] != 200:
        return {}
    match = re.search(r"<PolicyDocument>(.*?)</PolicyDocument>", item["body"], re.S)
    return json.loads(urllib.parse.unquote(html.unescape(match.group(1)))) if match else {}


def empty_bucket(env, credentials, bucket):
    """Delete every object in a bucket with a read-write key labelled "k"."""
    return run_probe(env, "empty", {"k": credentials}, {"bucket": bucket})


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


def _parse_result(logs):
    lines = [line for line in logs.splitlines() if line.startswith("RESULT ")]
    if not lines:
        raise RuntimeError(f"the probe produced no result:\n{logs[-2000:]}")
    return json.loads(lines[-1][len("RESULT "):])
