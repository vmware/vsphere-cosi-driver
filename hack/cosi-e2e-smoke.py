#!/usr/bin/env python3
"""Interactive end-to-end demo of vSphere COSI on a Supervisor."""

from __future__ import annotations

import argparse
import base64
import contextlib
import itertools
import threading
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
from dataclasses import dataclass
from typing import Callable


GROUP = "objectstorage.k8s.io"
VERSION = "v1alpha2"
POLICY_GROUP = "objectstorage.vsphere.vmware.com"
POLICY_VERSION = "v1alpha1"
POLICY_RESOURCE = "objectstoreaccesspolicy"
POLICY_NAME = "default"
DEFAULT_REGION = "us-east-1"
DEFAULT_CONSUMER_IMAGE = "amazon/aws-cli:2.27.41"
SERVICE_SECRET_HASH_LENGTH = 12


class SmokeError(RuntimeError):
    pass

BOLD_CYAN = "\033[1;36m"
GROUP_COLOR = {
    "Preflight": "\033[1;34m",
    "Provisioning": "\033[1;35m",
    "Authentication": "\033[1;33m",
    "Run workload": "\033[1;32m",
    "Cleanup": "\033[1;90m",
}
BOLD_YELLOW = "\033[1;33m"
DIM = "\033[2m"
GREEN = "\033[32m"
KEY_COLOR = "\033[36m"
NOTE_COLOR = "\033[2;33m"
SERVICE_SECRET_LABEL = "<service Secret>"
# Stage each step belongs to; a highlighted banner is printed when the stage changes.
PHASE_GROUP = {
    "0/11": "Preflight",
    "1/11": "Provisioning",
    "2/11": "Provisioning",
    "3/11": "Provisioning",
    "4/11": "Provisioning",
    "5/11": "Authentication",
    "6/11": "Authentication",
    "7/11": "Authentication",
    "8/11": "Run workload",
    "9/11": "Run workload",
    "10/11": "Cleanup",
    "11/11": "Cleanup",
}
PHASE_PURPOSE = {
    "0/11": "Check the cluster, get service credentials, and wait for the driver",
    "1/11": "Allow this namespace to use the ObjectStore",
    "2/11": "Define bucket provisioning",
    "3/11": "Request a bucket",
    "4/11": "The driver provisions the bucket",
    "5/11": "Define access credentials",
    "6/11": "Request access; the driver writes credentials",
    "7/11": "The driver issues the credentials (values hidden)",
    "8/11": "Run a pod with the credentials mounted read-only",
    "9/11": "The pod writes, verifies and deletes an S3 object",
    "10/11": "Delete demo objects and COSI resources",
    "11/11": "Confirm cleanup",
}
# Fields that drive COSI behaviour, with the reason shown next to each one.
IMPORTANT_FIELDS = {
    "Namespace": {
    },
    "ObjectStoreAccessPolicy": {
        "spec.allowedObjectStore[].name": "the only ObjectStore this namespace may use",
        "spec.allowedObjectStore[].namespace": "where that ObjectStore lives",
    },
    "BucketClass": {
        "spec.driverName": "routes this class to the vSphere COSI driver",
        "spec.deletionPolicy": "Delete removes the bucket when its claim is deleted",
        "spec.parameters.objectStore": "the ObjectStore the bucket is created in",
    },
    "BucketClaim": {
        "spec.bucketClassName": "selects the BucketClass above",
        "spec.protocols": "S3, the only protocol this driver serves",
    },
    "BucketAccessClass": {
        "spec.authenticationType": "Key: static access-key credentials",
        "spec.driverName": "same driver as the BucketClass",
        "spec.parameters.objectStore": "the ObjectStore access is granted on",
    },
    "BucketAccess": {
        "spec.bucketAccessClassName": "selects the BucketAccessClass above",
        "spec.bucketClaims[].bucketClaimName": "the claim this access is granted to",
        "spec.bucketClaims[].accessSecretName": "Secret the driver writes the credentials into",
        "spec.bucketClaims[].accessModes.objectData": "ReadWrite: read and write objects",
        "spec.protocol": "S3",
    },
    "Pod": {
        "spec.securityContext.runAsUser": "runs the consumer as a non-root user",
        "spec.volumes[].secret.secretName": "mounts the BucketAccess credentials",
        "spec.volumes[].secret.defaultMode": "file permissions on the credentials",
        "spec.containers[].volumeMounts[].mountPath": "where the credentials appear in the container",
        "spec.containers[].volumeMounts[].readOnly": "the container cannot modify the credentials",
    },
    "Secret": {
        "stringData.iamEndpoint": "IAM endpoint for the service user",
        "stringData.s3Endpoint": "S3 endpoint the driver connects to",
        "stringData.region": "region used for request signing",
        "stringData.akey": "service access key (value redacted)",
        "stringData.secret": "service secret key (value redacted)",
    },
}
STATUS_FIELDS = {
    "status.readyToUse": "COSI reports the resource usable only when this is true",
}
STATUS_SHOWN = ("readyToUse",)
# Scope from the COSI and ObjectStoreAccessPolicy CRDs (components/container-object-storage-interface, components/vsphere-cosi-driver).
SCOPES = {
    "Namespace": "cluster-scoped",
    "BucketClass": "cluster-scoped",
    "BucketAccessClass": "cluster-scoped",
    "BucketClaim": "namespaced",
    "BucketAccess": "namespaced",
    "ObjectStoreAccessPolicy": "namespaced",
    "Pod": "namespaced",
    "Secret": "namespaced",
}
VOLATILE_METADATA = ("managedFields", "uid", "resourceVersion", "creationTimestamp", "generation", "selfLink")
LAST_APPLIED = "kubectl.kubernetes.io/last-applied-configuration"
YAML_PLAIN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_./:@+-]*$")
YAML_RESERVED = {"true", "false", "null", "yes", "no", "on", "off", "~"}
YAML_KEY_LINE = re.compile(r"^(\s*(?:- )?)([^\s:][^:]*?)(:)( .*|)$")


_SPIN_LOCK = threading.Lock()
_SPIN_ACTIVE = False


def _clear_spinner() -> None:
    """Clear the animated status line before any other output lands on it."""
    if _SPIN_ACTIVE:
        with _SPIN_LOCK:
            sys.stdout.write("\r\033[K")
            sys.stdout.flush()


@contextlib.contextmanager
def spinner(label: str):
    """Show an animated status line while work runs; output from inside the work clears it first."""
    global _SPIN_ACTIVE
    if not sys.stdout.isatty():
        emit("info", f"{label}...")
        yield
        return
    stop = threading.Event()

    def animate() -> None:
        frames = itertools.cycle("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
        while not stop.is_set():
            with _SPIN_LOCK:
                sys.stdout.write(f"\r    {_paint(next(frames), BOLD_CYAN)} {label}...\033[K")
                sys.stdout.flush()
            stop.wait(0.1)

    _SPIN_ACTIVE = True
    thread = threading.Thread(target=animate, daemon=True)
    thread.start()
    try:
        yield
    finally:
        stop.set()
        thread.join()
        _SPIN_ACTIVE = False
        _clear_spinner()


def _paint(text: str, code: str, stream=None) -> str:
    """Wrap text in an ANSI style only when writing to a terminal."""
    stream = stream or sys.stdout
    if getattr(stream, "isatty", lambda: False)() and not os.environ.get("NO_COLOR"):
        return f"{code}{text}\033[0m"
    return text


def emit(level: str, message: str, stream=None) -> None:
    stream = stream or sys.stdout
    _clear_spinner()
    icon, color = {
        "step": ("▌", BOLD_CYAN),
        "info": ("·", DIM),
        "success": ("✔", "\033[1;32m"),
        "warning": ("!", BOLD_YELLOW),
        "error": ("✘", "\033[1;31m"),
    }[level]
    if level == "step":
        line = "\n" + _paint(f"{icon} {message}", color, stream)
    elif level == "info":
        line = "    " + _paint(f"{icon} {message}", color, stream)
    else:
        line = "  " + _paint(icon, color, stream) + f" {message}"
    print(line, file=stream, flush=True)


def summary(title: str, rows: list[tuple[str, str]]) -> None:
    _clear_spinner()
    """Print an aligned key/value table."""
    width = max(len(key) for key, _ in rows)
    print("\n" + _paint(f"▌ {title}", BOLD_CYAN), flush=True)
    for key, value in rows:
        print("  " + _paint(f"{key:<{width}}", BOLD_YELLOW) + "  " + _paint(value, GREEN), flush=True)


def print_tree(title: str, nodes: list[tuple[str, list[str]]]) -> None:
    _clear_spinner()
    """Print a title and a tree: each node is a resource with its fields as branches."""
    print("\n" + _paint(f"▌ {title}", BOLD_CYAN), flush=True)
    for label, children in nodes:
        print("  " + _paint(label, BOLD_YELLOW))
        for index, child in enumerate(children):
            branch = "└─" if index == len(children) - 1 else "├─"
            print(f"      {_paint(branch, DIM)} {child}")


def compact_view(obj: dict) -> dict:
    """The part of a manifest an audience needs: spec, Pod volume wiring, or Secret keys."""
    if obj.get("kind") == "Secret":
        return {k: obj[k] for k in ("stringData", "data") if k in obj}
    if obj.get("kind") == "Pod":
        spec = obj.get("spec", {})
        view = {
            "securityContext": spec.get("securityContext"),
            "volumes": spec.get("volumes"),
            "containers": [{"volumeMounts": c.get("volumeMounts")} for c in spec.get("containers", [])],
        }
        return {"spec": {k: v for k, v in view.items() if v}}
    return {"spec": obj["spec"]} if "spec" in obj else obj


def trim_object(obj: dict, hide_name: str | None = None) -> dict:
    """Return a display copy without server-managed noise; Secret values are always redacted."""
    shown = json.loads(json.dumps(obj))
    meta = shown.get("metadata", {})
    for key in VOLATILE_METADATA:
        meta.pop(key, None)
    annotations = meta.get("annotations", {})
    annotations.pop(LAST_APPLIED, None)
    if not annotations:
        meta.pop("annotations", None)
    if hide_name and meta.get("name") == hide_name:
        meta["name"] = SERVICE_SECRET_LABEL
    if shown.get("kind") == "Secret":
        for field in ("data", "stringData"):
            if field in shown:
                shown[field] = {key: "<redacted>" for key in shown[field]}
    return shown


def yaml_scalar(value) -> str:
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, (int, float)):
        return str(value)
    if isinstance(value, dict):
        return "{}"
    if isinstance(value, list):
        return "[]"
    text = str(value)
    if (YAML_PLAIN.match(text) and text.lower() not in YAML_RESERVED
            and not re.fullmatch(r"[0-9.+-]+", text)):
        return text
    return json.dumps(text)


def yaml_lines(value, important: dict[str, str], path: str = "", indent: int = 0) -> list[tuple[str, str | None, bool]]:
    """Render a value as YAML lines: (text, note for important fields, plain block-literal line)."""
    pad = "  " * indent
    lines: list[tuple[str, str | None, bool]] = []
    if isinstance(value, dict):
        for key, child in value.items():
            child_path = f"{path}.{key}" if path else str(key)
            note = important.get(child_path)
            if isinstance(child, dict) and child:
                lines.append((f"{pad}{key}:", note, False))
                lines += yaml_lines(child, important, child_path, indent + 1)
            elif isinstance(child, list) and child:
                lines.append((f"{pad}{key}:", note, False))
                lines += yaml_lines(child, important, child_path, indent)
            elif isinstance(child, str) and "\n" in child:
                lines.append((f"{pad}{key}: |", note, False))
                lines += [(f"{pad}  {line}", None, True) for line in child.split("\n")]
            else:
                lines.append((f"{pad}{key}: {yaml_scalar(child)}", note, False))
        return lines
    if isinstance(value, list):
        items_path = f"{path}[]"
        for item in value:
            note = important.get(items_path)
            if isinstance(item, dict) and item:
                sub = yaml_lines(item, important, items_path, indent + 1)
                first, first_note, first_plain = sub[0]
                lines.append((f"{pad}- {first[len(pad) + 2:]}", first_note or note, first_plain))
                lines += sub[1:]
            elif isinstance(item, list) and item:
                lines.append((f"{pad}-", note, False))
                lines += yaml_lines(item, important, items_path, indent + 1)
            else:
                lines.append((f"{pad}- {yaml_scalar(item)}", note, False))
        return lines
    return [(f"{pad}{yaml_scalar(value)}", None, False)]


def style_yaml_line(text: str, important: bool, plain: bool) -> str:
    if important:
        return _paint(text, BOLD_YELLOW)
    if plain:
        return text
    match = YAML_KEY_LINE.match(text)
    if not match:
        return text
    lead, key, colon, rest = match.groups()
    return lead + _paint(key, KEY_COLOR) + colon + rest


def print_yaml(label: str, value: dict, important: dict[str, str]) -> None:
    _clear_spinner()
    emit("info", label)
    for text, note, plain in yaml_lines(value, important):
        gutter = _paint("◆ ", BOLD_YELLOW) if note else "  "
        line = f"      {gutter}{style_yaml_line(text, bool(note), plain)}"
        if note:
            line += "  " + _paint(f"← {note}", NOTE_COLOR)
        print(line)


class Runner:
    def __init__(self, kubeconfig: str | None, context: str | None):
        self.command = ["kubectl"]
        if kubeconfig:
            self.command += ["--kubeconfig", os.path.expanduser(kubeconfig)]
        if context:
            self.command += ["--context", context]

    def run(self, args: list[str], input_text: str | None = None, check: bool = True) -> str:
        result = subprocess.run(
            self.command + args,
            input=input_text,
            capture_output=True,
            text=True,
        )
        if check and result.returncode != 0:
            detail = result.stderr.strip() or result.stdout.strip()
            raise SmokeError(f"kubectl {' '.join(args)} failed: {detail}")
        return result.stdout

    def json(self, args: list[str]) -> dict:
        return json.loads(self.run(args + ["-o", "json"]))

    def exists(self, resource: str, name: str, namespace: str | None = None) -> bool:
        args = ([] if namespace is None else ["-n", namespace]) + ["get", resource, name]
        return bool(self.run(args, check=False).strip())

    def apply(self, resource: dict) -> None:
        self.run(["apply", "-f", "-"], json.dumps(resource))

    def delete(self, resource: str, name: str, namespace: str | None = None) -> None:
        args = ([] if namespace is None else ["-n", namespace])
        self.run(args + ["delete", resource, name, "--ignore-not-found", "--wait=false"], check=False)

    def exec(self, namespace: str, pod: str, command: list[str], check: bool = True) -> str:
        return self.run(["-n", namespace, "exec", pod, "--", *command], check=check)

    def logs(self, namespace: str, pod: str, container: str | None = None) -> str:
        args = ["-n", namespace, "logs", pod]
        if container:
            args += ["-c", container]
        return self.run(args, check=False)


@dataclass
class Credentials:
    access_key: str
    secret_key: str
    iam_endpoint: str
    s3_endpoint: str
    region: str
    ca_cert: str = ""


class Smoke:
    def __init__(self, args: argparse.Namespace):
        self.args = args
        self.kube = Runner(args.kubeconfig, args.context)
        self.system_namespace = args.system_namespace
        self.target_namespace = args.namespace
        self.objectstore_namespace = args.objectstore_namespace or args.namespace
        self.objectstore_name = args.objectstore_name
        self.timeout = args.timeout
        self.poll = args.poll
        self.no_pause = args.yes
        self.keep_resources = args.keep_resources
        self.full_yaml = args.full_yaml
        self.consumer_image = args.consumer_image
        self.driver_deployment = args.driver_deployment
        self.driver_container = args.driver_container
        self.run_id = f"{time.strftime('%Y%m%d%H%M%S', time.gmtime())}-{os.getpid()}"
        self.service_secret = args.service_secret or self._service_secret_name(
            self.objectstore_namespace, self.objectstore_name
        )
        self.objectstore_access_policy = POLICY_NAME
        self.bucket_class = f"cosi-e2e-bc-{self.run_id}"
        self.bucket_claim = f"cosi-e2e-claim-{self.run_id}"
        self.bucket_access_class = f"cosi-e2e-bac-{self.run_id}"
        self.bucket_access = f"cosi-e2e-access-{self.run_id}"
        self.access_secret = f"cosi-e2e-access-secret-{self.run_id}"
        self.consumer_pod = f"cosi-e2e-consumer-{self.run_id}"
        self.credentials: Credentials | None = None
        self.target_namespace_created = False
        self.objectstore_access_policy_created = False
        self.bucket_class_created = False
        self.bucket_claim_created = False
        self.bucket_access_class_created = False
        self.bucket_access_created = False
        self.consumer_pod_created = False
        self.object_key = ""
        self.cleaned = False

    @staticmethod
    def _service_secret_name(namespace: str, name: str) -> str:
        digest = hashlib.sha256(f"{namespace}/{name}".encode()).hexdigest()
        return f"svc-cosi-{namespace}-{name}-{digest[:SERVICE_SECRET_HASH_LENGTH]}"

    def step(self, message: str) -> None:
        emit("info", message)

    def ok(self, message: str) -> None:
        emit("success", message)

    def warn(self, message: str) -> None:
        emit("warning", message, sys.stderr)

    def kv(self, key: str, value: str) -> None:
        _clear_spinner()
        print(f"    {_paint(f'{key:<24}', BOLD_YELLOW)} {value}")

    def phase(self, number: str, message: str) -> None:
        _clear_spinner()
        group = PHASE_GROUP.get(number)
        tag = ""
        if group:
            tag = _paint(f"{group.upper()}", GROUP_COLOR[group]) + "  "
        print("\n" + _paint(f"▌ [{number}]", BOLD_CYAN) + " " + tag + _paint(message, BOLD_CYAN), flush=True)
        purpose = PHASE_PURPOSE.get(number)
        if purpose:
            print("    " + _paint(purpose, DIM))

    def intro(self) -> None:
        print("\n" + _paint("▌ vSphere COSI end-to-end demo", BOLD_CYAN), flush=True)
        print_tree("How it works", [
            ("Provisioning", [
                f"{'ObjectStoreAccessPolicy':<26}this namespace may use the ObjectStore",
                f"{'BucketClass':<26}the driver creates buckets in the ObjectStore",
                f"{'BucketClaim':<26}requests one bucket",
            ]),
            ("Authentication", [
                f"{'BucketAccessClass':<26}sets key-based access",
                f"{'BucketAccess':<26}issues credentials into an access Secret",
                f"{'Pod':<26}mounts the Secret and runs an S3 round-trip",
            ]),
        ])

    def pause(self) -> None:
        if not self.no_pause:
            if not sys.stdin.isatty():
                raise SmokeError("interactive pauses require a terminal; use --yes")
            input("\nPress Enter to continue... ")

    def wait(self, description: str, check: Callable[[], bool], quiet: bool = False) -> None:
        deadline = time.monotonic() + self.timeout
        announced = False
        while time.monotonic() < deadline:
            if check():
                if not quiet:
                    self.ok(description)
                return
            if not announced:
                emit("info", f"waiting: {description}")
                announced = True
            time.sleep(self.poll)
        raise SmokeError(f"{description} timed out after {self.timeout}s")

    def wait_absent(self, resource: str, name: str, namespace: str | None = None) -> None:
        self.wait(f"{resource}/{name} is deleted", lambda: not self.kube.exists(resource, name, namespace))

    def wait_secret_absent(self, name: str, namespace: str, description: str) -> None:
        self.wait(description, lambda: not self.kube.exists("secret", name, namespace))

    def wait_for_service_secret(self) -> None:
        self.wait("driver observed service Secret", lambda: self.driver_log_contains(self.service_secret))

    def discover_system_namespace(self) -> str:
        names = sorted(
            item["metadata"]["name"]
            for item in self.kube.json(["get", "namespaces"]).get("items", [])
            if item["metadata"]["name"].startswith("svc-cosi-")
        )
        if len(names) == 1:
            return names[0]
        if not names:
            raise SmokeError("no namespace starting with svc-cosi- found; pass --system-namespace")
        raise SmokeError(
            f"several svc-cosi- namespaces found ({', '.join(names)}); pass --system-namespace"
        )

    def display_ref(self, name: str, namespace: str | None) -> str:
        shown = SERVICE_SECRET_LABEL if name == self.service_secret else name
        return f"{namespace}/{shown}" if namespace else shown

    def apply_cr(self, resource: dict) -> None:
        metadata = resource.get("metadata", {})
        kind = resource.get("kind", "Unknown")
        name = metadata.get("name", "<unnamed>")
        namespace = metadata.get("namespace")
        reference = self.display_ref(name, namespace)
        self.print_json(f"{kind} input ({SCOPES.get(kind, 'unknown scope')})", resource)
        self.kube.apply(resource)
        self.wait(
            f"{kind} {reference} is readable",
            lambda: self.kube.exists(kind.lower(), name, namespace),
            quiet=True,
        )
        self.ok(f"{kind} created")

    def apply_object(self, resource: dict) -> None:
        metadata = resource.get("metadata", {})
        kind = resource.get("kind", "Unknown")
        name = metadata.get("name", "<unnamed>")
        namespace = metadata.get("namespace")
        reference = self.display_ref(name, namespace)
        self.print_json(f"{kind} input ({SCOPES.get(kind, 'unknown scope')})", resource)
        self.kube.apply(resource)
        self.wait(
            f"{kind} {reference} is readable",
            lambda: self.kube.exists(kind.lower(), name, namespace),
            quiet=True,
        )
        self.ok(f"{kind} created")

    def print_json(self, label: str, value: dict) -> None:
        shown = trim_object(value, self.service_secret)
        important = IMPORTANT_FIELDS.get(shown.get("kind", ""), {})
        if not self.full_yaml:
            shown = compact_view(shown)
        print_yaml(label, shown, important)

    def print_conditions(self, label: str, value: dict) -> None:
        _clear_spinner()
        conditions = value.get("status", {}).get("conditions", [])
        if not conditions:
            return
        emit("info", label)
        for condition in conditions:
            reason = f" ({condition['reason']})" if condition.get("reason") else ""
            print(f"      {condition.get('type', '?')}: {condition.get('status', '?')}{reason}")

    def print_status(self, label: str, value: dict) -> None:
        status = value.get("status", {})
        shown = status if self.full_yaml else {k: status[k] for k in STATUS_SHOWN if k in status}
        if not shown:
            return
        print_yaml(label, {"status": shown}, STATUS_FIELDS)

    def get_cr(self, resource: dict) -> dict:
        metadata = resource.get("metadata", {})
        return self.get_resource(
            resource.get("kind", "Unknown").lower(),
            metadata["name"],
            metadata.get("namespace"),
        )

    def get_resource(
        self,
        resource: str,
        name: str,
        namespace: str | None = None,
    ) -> dict:
        args = []
        if namespace:
            args += ["-n", namespace]
        return self.kube.json([
            *args,
            "get",
            resource,
            name,
        ])

    def secret(self, name: str, namespace: str) -> dict:
        return self.kube.json(["-n", namespace, "get", "secret", name])

    def print_secret(self, name: str, namespace: str, label: str) -> dict:
        secret = self.secret(name, namespace)
        keys = ", ".join(sorted(secret.get("data", {})))
        emit("info", f"{label}: keys {keys}")
        return secret

    def supervisor_cluster_id(self) -> str:
        namespace = self.kube.json(["get", "namespace", self.objectstore_namespace])
        cluster_id = namespace.get("metadata", {}).get("labels", {}).get("vSphereClusterID", "")
        if not cluster_id:
            raise SmokeError(
                f"ObjectStore namespace {self.objectstore_namespace!r} has no vSphereClusterID label"
            )
        return cluster_id

    def write_policy(self) -> None:
        resource = {
            "apiVersion": f"{POLICY_GROUP}/{POLICY_VERSION}",
            "kind": "ObjectStoreAccessPolicy",
            "metadata": {
                "name": self.objectstore_access_policy,
                "namespace": self.target_namespace,
            },
            "spec": {
                "allowedObjectStore": [{
                    "name": self.objectstore_name,
                    "namespace": self.objectstore_namespace,
                }],
            },
        }
        self.apply_cr(resource)
        self.objectstore_access_policy_created = True
        events = self.kube.json([
            "-n", self.target_namespace, "get", "events",
            "--field-selector",
            f"involvedObject.kind=ObjectStoreAccessPolicy,"
            f"involvedObject.name={self.objectstore_access_policy}",
        ]).get("items", [])
        for event in events:
            self.kv("Event", f"{event.get('reason', 'Unknown')}: {event.get('message', '')}")
        self.ok("ObjectStoreAccessPolicy created")

    @staticmethod
    def secret_value(secret: dict, key: str) -> str:
        encoded = secret.get("data", {}).get(key)
        if not encoded:
            raise SmokeError(f"service Secret is missing required key: {key}")
        return base64.b64decode(encoded).decode()

    def objectstore_info(self) -> tuple[str, str, str, str]:
        objectstore = self.kube.json(["-n", self.objectstore_namespace, "get", "objectstore", self.objectstore_name])
        ready = next(
            (item for item in objectstore.get("status", {}).get("conditions", [])
             if item.get("type") == "Ready"),
            None,
        )
        if ready and ready.get("status") != "True":
            raise SmokeError(f"ObjectStore is not Ready: {ready.get('message', '')}")
        status = objectstore.get("status", {})
        endpoints = status.get("internalS3Endpoint", {}).get("ips", [])
        s3_endpoint = endpoints[0] if endpoints else status.get("externalS3Endpoint", {}).get("fqdn")
        if not s3_endpoint:
            raise SmokeError("ObjectStore has no S3 endpoint")
        if "://" not in s3_endpoint:
            s3_endpoint = f"http://{s3_endpoint}"
        org_id = objectstore.get("spec", {}).get("org", {}).get("id", "")
        endpoint_obj = self.kube.json([
            "-n", self.objectstore_namespace, "get", "endpoints", "object-store-metadata-service",
        ])
        address = next(
            address for subset in endpoint_obj.get("subsets", [])
            for address in subset.get("addresses", [])
            if address.get("targetRef", {}).get("name") and address.get("ip")
        )
        metadata_pod = address["targetRef"]["name"]
        metadata_port = next(
            port["port"]
            for subset in endpoint_obj.get("subsets", [])
            for port in subset.get("ports", [])
            if port.get("port")
        )
        return s3_endpoint, org_id, metadata_pod, f"http://{address['ip']}:{metadata_port}"

    def load_service_secret(self) -> Credentials:
        if not self.kube.exists("secret", self.service_secret, self.system_namespace):
            raise SmokeError(
                f"required service Secret {self.system_namespace}/{self.service_secret} does not exist"
            )
        secret = self.print_secret(
            self.service_secret,
            self.system_namespace,
            "Service Secret (values redacted)",
        )
        required = {"akey", "secret", "iamEndpoint", "s3Endpoint"}
        missing = required - set(secret.get("data", {}))
        if missing:
            raise SmokeError(f"service Secret is missing keys: {', '.join(sorted(missing))}")
        credentials = Credentials(
            self.secret_value(secret, "akey"),
            self.secret_value(secret, "secret"),
            self.secret_value(secret, "iamEndpoint"),
            self.secret_value(secret, "s3Endpoint"),
            self.secret_value(secret, "region") if "region" in secret.get("data", {}) else DEFAULT_REGION,
            self.secret_value(secret, "ca.crt") if "ca.crt" in secret.get("data", {}) else "",
        )
        self.kv("Mode", "existing Secret (preserved)")
        return credentials

    def driver_log_contains(self, needle: str) -> bool:
        pods = self.kube.json([
            "-n", self.system_namespace, "get", "pods", "-l", f"app={self.driver_deployment}",
        ]).get("items", [])
        return any(
            needle in self.kube.logs(self.system_namespace, pod["metadata"]["name"], self.driver_container)
            for pod in pods
        )

    def claim_ready(self) -> bool:
        obj = self.kube.json(["-n", self.target_namespace, "get", "bucketclaim", self.bucket_claim])
        return obj.get("status", {}).get("readyToUse") is True

    def access_provisioned(self) -> bool:
        """True once a BucketAccess condition whose type names provisioning reports True."""
        obj = self.kube.json(["-n", self.target_namespace, "get", "bucketaccess", self.bucket_access])
        return any(
            "provision" in item.get("type", "").lower() and item.get("status") == "True"
            for item in obj.get("status", {}).get("conditions", [])
        )

    def access_secret_created(self) -> bool:
        return self.kube.exists("secret", self.access_secret, self.target_namespace)

    def pod_ready(self) -> bool:
        obj = self.kube.json(["-n", self.target_namespace, "get", "pod", self.consumer_pod])
        statuses = obj.get("status", {}).get("containerStatuses", [])
        return bool(statuses and statuses[0].get("ready"))

    def print_current(self, resource: str, name: str, namespace: str | None, label: str) -> None:
        self.print_status(label, self.get_resource(resource, name, namespace))

    def delete_resource(self, resource: str, name: str, namespace: str | None = None) -> None:
        if self.kube.exists(resource, name, namespace):
            current = self.get_resource(resource, name, namespace)
            if self.full_yaml:
                self.print_json(f"{resource} object before deletion", current)
        self.kube.delete(resource, name, namespace)

    def consumer_verified(self) -> bool:
        return "object verification succeeded" in self.kube.logs(self.target_namespace, self.consumer_pod)

    def cleanup(self) -> None:
        if self.cleaned or self.keep_resources:
            return
        self.cleaned = True
        self.phase("cleanup", "Delete resources created by this run")
        if self.consumer_pod_created:
            if self.object_key:
                command = (
                    "set -eu; mount=/var/run/cosi-access; mkdir -p /tmp/aws; "
                    "printf '[default]\\naws_access_key_id = %s\\naws_secret_access_key = %s\\n' "
                    "$(cat $mount/AWS_ACCESS_KEY_ID) $(cat $mount/AWS_SECRET_ACCESS_KEY) > /tmp/aws/credentials; "
                    "export AWS_SHARED_CREDENTIALS_FILE=/tmp/aws/credentials; "
                    f"aws s3api delete-object --bucket $(cat $mount/BUCKET_NAME) --key {shell_quote(self.object_key)} "
                    "--endpoint-url $(cat $mount/AWS_ENDPOINT_URL) --region $(cat $mount/AWS_DEFAULT_REGION) >/dev/null || true"
                )
                self.kube.exec(self.target_namespace, self.consumer_pod, ["/bin/sh", "-ec", command])
            self.delete_resource("pod", self.consumer_pod, self.target_namespace)
            self.wait_absent("pod", self.consumer_pod, self.target_namespace)
        if self.bucket_access_created:
            self.delete_resource("bucketaccess", self.bucket_access, self.target_namespace)
            self.wait_absent("bucketaccess", self.bucket_access, self.target_namespace)
        if self.bucket_access_class_created:
            self.delete_resource("bucketaccessclass", self.bucket_access_class)
            self.wait_absent("bucketaccessclass", self.bucket_access_class)
        if self.bucket_claim_created:
            self.delete_resource("bucketclaim", self.bucket_claim, self.target_namespace)
            self.wait_absent("bucketclaim", self.bucket_claim, self.target_namespace)
        if self.bucket_class_created:
            self.delete_resource("bucketclass", self.bucket_class)
            self.wait_absent("bucketclass", self.bucket_class)
        if self.objectstore_access_policy_created:
            self.delete_resource(
                POLICY_RESOURCE, self.objectstore_access_policy, self.target_namespace
            )
            self.wait_absent(
                POLICY_RESOURCE, self.objectstore_access_policy, self.target_namespace
            )
        if self.target_namespace_created:
            self.delete_resource("namespace", self.target_namespace)
            self.wait_absent("namespace", self.target_namespace)

    def run(self) -> None:
        if not self.objectstore_name:
            raise SmokeError("--objectstore-name or COSI_OBJECT_STORE_NAME is required")
        self.intro()
        self.phase("0/11", "Cluster and credentials")
        self.kube.run(["version", "--client"])
        if not self.system_namespace:
            self.system_namespace = self.discover_system_namespace()
        if self.target_namespace == self.objectstore_namespace:
            raise SmokeError(
                "the test namespace must differ from the ObjectStore namespace; "
                "pass --namespace and --objectstore-namespace separately"
            )
        for namespace in [self.system_namespace, self.objectstore_namespace]:
            if not self.kube.exists("namespace", namespace):
                raise SmokeError(f"namespace not found: {namespace}")
        cluster_id = self.supervisor_cluster_id()
        if not self.kube.exists("namespace", self.target_namespace):
            self.apply_object({
                "apiVersion": "v1",
                "kind": "Namespace",
                "metadata": {
                    "name": self.target_namespace,
                    "labels": {"vSphereClusterID": cluster_id},
                },
            })
            self.target_namespace_created = True
        else:
            target = self.kube.json(["get", "namespace", self.target_namespace])
            target_cluster_id = target.get("metadata", {}).get("labels", {}).get("vSphereClusterID", "")
            if target_cluster_id != cluster_id:
                raise SmokeError(
                    f"test namespace {self.target_namespace!r} must have "
                    f"vSphereClusterID={cluster_id!r}"
                )
        for crd in [
            "objectstoreaccesspolicies.objectstorage.vsphere.vmware.com",
            "bucketclasses.objectstorage.k8s.io",
            "bucketclaims.objectstorage.k8s.io",
            "bucketaccessclasses.objectstorage.k8s.io",
            "bucketaccesses.objectstorage.k8s.io",
        ]:
            if not self.kube.exists("crd", crd):
                raise SmokeError(f"COSI CRD is not installed: {crd}")
        objectstore = f"{self.objectstore_namespace}/{self.objectstore_name}"
        print_tree("COSI resources this demo applies", [
            (f"ObjectStoreAccessPolicy  {self.target_namespace}/{self.objectstore_access_policy}  · namespaced", [
                f"allowedObjectStore: {objectstore}",
            ]),
            (f"BucketClass  {self.bucket_class}  · cluster-scoped", [
                "driverName: cosi.vsphere.vmware.com",
                "deletionPolicy: Delete",
                f"parameters.objectStore: {objectstore}",
            ]),
            (f"BucketClaim  {self.target_namespace}/{self.bucket_claim}  · namespaced", [
                f"bucketClassName: {self.bucket_class}",
            ]),
            (f"BucketAccessClass  {self.bucket_access_class}  · cluster-scoped", [
                "authenticationType: Key",
                "driverName: cosi.vsphere.vmware.com",
                f"parameters.objectStore: {objectstore}",
            ]),
            (f"BucketAccess  {self.target_namespace}/{self.bucket_access}  · namespaced", [
                f"bucketAccessClassName: {self.bucket_access_class}",
                f"bucketClaims: {self.bucket_claim} (objectData: ReadWrite)",
                f"accessSecretName: {self.access_secret}",
            ]),
        ])
        with spinner("Checking the required service Secret"):
            self.credentials = self.load_service_secret()
        self.ok("service credentials ready")
        with spinner("Waiting for the driver to observe the service Secret"):
            self.wait_for_service_secret()
        self.pause()

        self.phase("1/11", "Create ObjectStoreAccessPolicy")
        self.write_policy()
        self.pause()

        self.phase("2/11", "Create BucketClass")
        self.apply_cr({
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClass",
            "metadata": {"name": self.bucket_class},
            "spec": {"deletionPolicy": "Delete", "driverName": "cosi.vsphere.vmware.com", "parameters": {
                "objectStore": f"{self.objectstore_namespace}/{self.objectstore_name}",
            }},
        })
        self.bucket_class_created = True
        self.pause()

        self.phase("3/11", "Create BucketClaim")
        self.apply_cr({
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClaim",
            "metadata": {"name": self.bucket_claim, "namespace": self.target_namespace},
            "spec": {"bucketClassName": self.bucket_class, "protocols": ["S3"]},
        })
        self.bucket_claim_created = True
        self.pause()

        self.phase("4/11", "Wait for BucketClaim readiness")
        self.wait("BucketClaim becomes ReadyToUse", self.claim_ready)
        self.print_status(
            "BucketClaim status after reconciliation",
            self.kube.json(["-n", self.target_namespace, "get", "bucketclaim", self.bucket_claim]),
        )
        self.pause()

        self.phase("5/11", "Create BucketAccessClass")
        self.apply_cr({
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketAccessClass",
            "metadata": {"name": self.bucket_access_class},
            "spec": {"authenticationType": "Key", "driverName": "cosi.vsphere.vmware.com", "parameters": {
                "objectStore": f"{self.objectstore_namespace}/{self.objectstore_name}",
            }},
        })
        self.bucket_access_class_created = True
        self.pause()

        self.phase("6/11", "Create BucketAccess")
        self.apply_cr({
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketAccess",
            "metadata": {"name": self.bucket_access, "namespace": self.target_namespace},
            "spec": {"bucketAccessClassName": self.bucket_access_class, "bucketClaims": [{
                "bucketClaimName": self.bucket_claim, "accessSecretName": self.access_secret,
                "accessModes": {"objectData": "ReadWrite"},
            }], "protocol": "S3"},
        })
        self.bucket_access_created = True
        self.pause()

        self.phase("7/11", "Wait for BucketAccess and generated access Secret")
        self.wait("BucketAccess provisioning condition is True", self.access_provisioned)
        self.wait("driver issues the access Secret", self.access_secret_created)
        self.print_conditions(
            "BucketAccess conditions",
            self.kube.json(["-n", self.target_namespace, "get", "bucketaccess", self.bucket_access]),
        )
        self.print_secret(
            self.access_secret,
            self.target_namespace,
            "BucketAccess Secret (values redacted)",
        )
        self.ok("access Secret ready")
        self.pause()

        self.phase("8/11", "Create a pod that mounts the BucketAccess Secret")
        self.object_key = f"pod-mounted-secret-{self.run_id}.txt"
        consumer = f'''set -eu
mount=/var/run/cosi-access
bucket=""
endpoint=""
region=""
key="{self.object_key}"
cleanup() {{
  if [ -n "$bucket" ] && [ -n "$endpoint" ]; then
    aws s3api delete-object --bucket "$bucket" --key "$key" --endpoint-url "$endpoint" --region "$region" >/dev/null 2>&1 || true
  fi
}}
trap cleanup EXIT
trap 'exit 143' TERM INT
mkdir -p /tmp/aws
printf '[default]\naws_access_key_id = %s\naws_secret_access_key = %s\n' "$(cat "$mount/AWS_ACCESS_KEY_ID")" "$(cat "$mount/AWS_SECRET_ACCESS_KEY")" > /tmp/aws/credentials
export AWS_SHARED_CREDENTIALS_FILE=/tmp/aws/credentials
bucket=$(cat "$mount/BUCKET_NAME")
endpoint=$(cat "$mount/AWS_ENDPOINT_URL")
region=$(cat "$mount/AWS_DEFAULT_REGION")
printf 'mounted Secret access test\n' > /tmp/payload
aws s3api head-bucket --bucket "$bucket" --endpoint-url "$endpoint" --region "$region"
aws s3api put-object --bucket "$bucket" --key "$key" --body /tmp/payload --endpoint-url "$endpoint" --region "$region" >/dev/null
size=$(aws s3api head-object --bucket "$bucket" --key "$key" --endpoint-url "$endpoint" --region "$region" --query ContentLength --output text)
echo "Created object: s3://$bucket/$key"
echo "Object size: $size bytes"
echo 'Mounted BucketAccess Secret authenticated and object verification succeeded'
aws s3api delete-object --bucket "$bucket" --key "$key" --endpoint-url "$endpoint" --region "$region" >/dev/null
echo 'Object cleanup succeeded'
sleep 3600'''
        self.apply_object({
            "apiVersion": "v1", "kind": "Pod",
            "metadata": {"name": self.consumer_pod, "namespace": self.target_namespace, "labels": {"app": "cosi-e2e-consumer"}},
            "spec": {"restartPolicy": "Never", "securityContext": {"runAsUser": 65534, "runAsGroup": 65534, "fsGroup": 65534}, "containers": [{
                "name": "consumer", "image": self.consumer_image, "command": ["/bin/sh", "-c", consumer],
                "volumeMounts": [{"name": "access-secret", "mountPath": "/var/run/cosi-access", "readOnly": True}],
            }], "volumes": [{"name": "access-secret", "secret": {"secretName": self.access_secret, "defaultMode": 0o440}}]},
        })
        self.consumer_pod_created = True
        self.ok(f"consumer pod created: {self.target_namespace}/{self.consumer_pod}")
        self.pause()

        self.phase("9/11", "Wait for the pod to write and verify an object")
        self.wait("consumer pod becomes Ready", self.pod_ready)
        self.print_current(
            "pod",
            self.consumer_pod,
            self.target_namespace,
            "Consumer Pod after scheduling",
        )
        self.wait("consumer pod verifies the object", self.consumer_verified)
        self.print_current(
            "pod",
            self.consumer_pod,
            self.target_namespace,
            "Consumer Pod after object verification",
        )
        for line in self.kube.logs(self.target_namespace, self.consumer_pod).splitlines():
            if line.startswith(("Created object:", "Object size:", "Mounted BucketAccess", "Object cleanup")):
                print(line)
        self.ok("object write/read verification passed")
        self.pause()

        self.phase("10/11", "Delete the test object and COSI resources")
        self.cleanup()
        self.ok("COSI resources cleaned up")
        self.pause()

        self.phase("11/11", "Verify final service Secret state")
        if not self.kube.exists("secret", self.service_secret, self.system_namespace):
            raise SmokeError("required service Secret was deleted during the demo")
        self.ok("service Secret preserved")
        self.ok("interactive COSI end-to-end demo completed")
        summary("Result", [
            ("Namespace", self.target_namespace),
            ("ObjectStore", f"{self.objectstore_namespace}/{self.objectstore_name}"),
            ("BucketClaim", f"{self.bucket_claim} ReadyToUse"),
            ("BucketAccess", f"{self.bucket_access} credentials issued"),
            ("S3 round-trip", "write, verify and delete succeeded"),
            ("Cleanup", "kept (--keep-resources)" if self.keep_resources else "COSI resources removed"),
        ])


def shell_quote(value: str) -> str:
    return "'" + value.replace("'", "'\"'\"'") + "'"


def resolve_kubeconfig(requested: str | None) -> str:
    """Use --kubeconfig, else the first existing $KUBECONFIG entry; fail if neither is set."""
    if requested:
        path = Path(requested).expanduser()
        if not path.is_file():
            raise SmokeError(f"--kubeconfig {requested} does not exist")
        return str(path)
    for entry in os.environ.get("KUBECONFIG", "").split(os.pathsep):
        if entry and Path(entry).expanduser().is_file():
            return str(Path(entry).expanduser())
    raise SmokeError("no kubeconfig: set KUBECONFIG to the Supervisor kubeconfig or pass --kubeconfig")


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--kubeconfig", help="Supervisor kubeconfig; otherwise the first existing $KUBECONFIG entry is used")
    parser.add_argument("--context")
    parser.add_argument(
        "--system-namespace",
        default=os.environ.get("COSI_SYSTEM_NAMESPACE"),
        help="Supervisor Service namespace; default is the single namespace starting with svc-cosi- (or set COSI_SYSTEM_NAMESPACE)",
    )
    parser.add_argument(
        "--service-secret",
        default=os.environ.get("COSI_SERVICE_SECRET"),
        help="override the generated service Secret name",
    )
    parser.add_argument("--namespace", default=os.environ.get("COSI_TARGET_NAMESPACE", "smoke-os-1-ns"))
    parser.add_argument("--objectstore-name", default=os.environ.get("COSI_OBJECT_STORE_NAME", ""))
    parser.add_argument("--objectstore-namespace", default=os.environ.get("COSI_OBJECTSTORE_NAMESPACE"))
    parser.add_argument("--consumer-image", default=os.environ.get("COSI_CONSUMER_IMAGE", DEFAULT_CONSUMER_IMAGE))
    parser.add_argument("--driver-deployment", default=os.environ.get("COSI_DRIVER_DEPLOYMENT", "vsphere-cosi-controller"))
    parser.add_argument("--driver-container", default=os.environ.get("COSI_DRIVER_CONTAINER", "vsphere-cosi-driver"))
    parser.add_argument("--timeout", type=int, default=int(os.environ.get("COSI_SMOKE_TIMEOUT", "180")))
    parser.add_argument("--poll", type=int, default=int(os.environ.get("COSI_SMOKE_POLL", "5")))
    parser.add_argument("--yes", action="store_true")
    parser.add_argument("--keep-resources", action="store_true")
    parser.add_argument(
        "--full-yaml",
        action="store_true",
        help="show complete manifests and object status instead of the executive view",
    )
    args = parser.parse_args()
    try:
        args.kubeconfig = resolve_kubeconfig(args.kubeconfig)
    except SmokeError as error:
        parser.error(str(error))
    return args


def main() -> int:
    smoke = Smoke(parse_args())
    try:
        smoke.run()
        return 0
    except (SmokeError, RuntimeError, ValueError, subprocess.SubprocessError) as error:
        emit("error", str(error), sys.stderr)
        return 1
    finally:
        if not smoke.cleaned and not smoke.keep_resources:
            try:
                smoke.cleanup()
            except Exception as error:
                smoke.warn(f"cleanup failed: {error}")


if __name__ == "__main__":
    raise SystemExit(main())
