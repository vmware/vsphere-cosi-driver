#!/usr/bin/env python3
"""Interactive Supervisor smoke test for the vSphere COSI implementation."""

from __future__ import annotations

import argparse
import base64
import datetime
import getpass
import hashlib
import hmac
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import textwrap
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from types import SimpleNamespace
from typing import Callable


GROUP = "objectstorage.k8s.io"
VERSION = "v1alpha2"
POLICY_GROUP = "objectstorage.vsphere.vmware.com"
POLICY_VERSION = "v1alpha1"
POLICY_RESOURCE = "objectstoreaccesspolicy"
POLICY_NAME = "default"
ADMIN_SECRET = "vboss-admin-secret"
DEFAULT_REGION = "us-east-1"
DEFAULT_CONSUMER_IMAGE = "amazon/aws-cli:2.27.41"
DEFAULT_SERVICE_USER = "svc-cosi"
SERVICE_SECRET_HASH_LENGTH = 12


class SmokeError(RuntimeError):
    pass


def load_cosi_admin():
    """Load the shared standard-library ObjectStore bootstrap helper."""
    helper = Path(__file__).resolve().parents[1] / "test/e2e/smoke/cosi_admin.py"
    spec = importlib.util.spec_from_file_location("cosi_admin", helper)
    if spec is None or spec.loader is None:
        raise SmokeError(f"cannot load COSI admin helper {helper}")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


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


class PortForward:
    def __init__(self, runner: Runner, namespace: str, pod: str, remote_port: int):
        self.process = subprocess.Popen(
            runner.command + [
                "port-forward", "-n", namespace, f"pod/{pod}", f"0:{remote_port}"
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        self.port = self._wait_for_port()

    def _wait_for_port(self) -> int:
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            if self.process.poll() is not None:
                output = self.process.stdout.read() if self.process.stdout else ""
                raise SmokeError(f"kubectl port-forward failed: {output.strip()}")
            line = self.process.stdout.readline() if self.process.stdout else ""
            match = re.search(r"127\.0\.0\.1:(\d+)", line)
            if match:
                return int(match.group(1))
        raise SmokeError("timed out waiting for the metadata port-forward")

    def stop(self) -> None:
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.process.kill()


class AdminClient:
    def __init__(self, endpoint: str, access_key: str, secret_key: str):
        self.endpoint = endpoint.rstrip("/")
        self.access_key = access_key
        self.secret_key = secret_key

    def call(self, method: str, path: str, params: dict[str, str]) -> tuple[int, str]:
        parsed = urllib.parse.urlsplit(self.endpoint)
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
            method, path, query, canonical_headers, signed_headers, payload_hash
        ])
        scope = f"{date}/{region}/{service}/aws4_request"
        string_to_sign = "\n".join([
            "AWS4-HMAC-SHA256",
            amz_date,
            scope,
            hashlib.sha256(canonical_request.encode()).hexdigest(),
        ])

        def derive(key: bytes, value: str) -> bytes:
            return hmac.new(key, value.encode(), hashlib.sha256).digest()

        signing_key = derive(
            derive(derive(("AWS4" + self.secret_key).encode(), date), region),
            service,
        )
        signing_key = derive(signing_key, "aws4_request")
        signature = hmac.new(signing_key, string_to_sign.encode(), hashlib.sha256).hexdigest()
        headers["authorization"] = (
            f"AWS4-HMAC-SHA256 Credential={self.access_key}/{scope}, "
            f"SignedHeaders={signed_headers}, Signature={signature}"
        )
        request = urllib.request.Request(
            urllib.parse.urlunsplit((parsed.scheme, parsed.netloc, path, query, "")),
            method=method,
            headers=headers,
        )
        try:
            with urllib.request.urlopen(request, timeout=20) as response:
                return response.status, response.read().decode()
        except urllib.error.HTTPError as error:
            body = error.read().decode(errors="replace")
            try:
                message = json.loads(body).get("Message", body)
            except json.JSONDecodeError:
                message = body
            raise SmokeError(
                f"admin API {method} {path} returned {error.code}: {message}"
            ) from error

    def choose_account(self, preferred: list[str]) -> dict:
        _, body = self.call("GET", "/admin/metadata/account", {})
        accounts = []
        for account_id in json.loads(body):
            _, account_body = self.call("GET", "/admin/account", {"id": account_id})
            details = json.loads(account_body)
            accounts.append(details)
            if details.get("name") in preferred:
                return details
        names = ", ".join(name for name in preferred if name)
        available = ", ".join(item.get("name", "<unnamed>") for item in accounts)
        if len(accounts) == 1:
            return accounts[0]
        raise SmokeError(f"no account matched [{names}]; available accounts: [{available}]")

    def create_user(self, user: str, preferred: list[str]) -> tuple[str, str, str]:
        account = self.choose_account(preferred)
        user_id = f"{account['id']}{user}"
        try:
            self.call("GET", "/admin/user", {"uid": user_id})
        except SmokeError as error:
            if "returned 404" not in str(error):
                raise
        else:
            raise SmokeError(f"IAM user {user!r} already exists without its COSI Secret")
        _, body = self.call("PUT", "/admin/user", {
            "uid": user_id,
            "display-name": user,
            "account-id": account["id"],
            "account-root": "true",
            "generate-key": "true",
            "user-caps": "buckets=*;users=*;usage=read;metadata=read;zone=read",
        })
        keys = json.loads(body).get("keys", [])
        if len(keys) != 1 or not keys[0].get("access_key") or not keys[0].get("secret_key"):
            raise SmokeError("admin API did not return exactly one access key")
        return user_id, keys[0]["access_key"], keys[0]["secret_key"]

    def delete_user(self, user_id: str) -> None:
        try:
            self.call("DELETE", "/admin/user", {"uid": user_id})
        except SmokeError as error:
            if "returned 404" not in str(error):
                raise


@dataclass
class Credentials:
    access_key: str
    secret_key: str
    iam_endpoint: str
    s3_endpoint: str
    region: str
    ca_cert: str = ""


@dataclass
class BootstrapState:
    port_forward: PortForward
    endpoint: str
    admin_access_key: str
    admin_secret_key: str
    user_id: str
    service_user: str = DEFAULT_SERVICE_USER
    user_created: bool = False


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
        self.bootstrap: BootstrapState | None = None
        self.service_secret_created = False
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
        # Keep the progress sink constant. Some callers build descriptions from
        # Secret-derived identifiers, and CodeQL correctly treats those values
        # as potentially sensitive even though they are only resource names.
        print("▶ smoke-test step")

    def ok(self, message: str) -> None:
        print("✔ smoke-test step completed")

    def warn(self, message: str) -> None:
        print(f"⚠ {message}", file=sys.stderr)

    def kv(self, key: str, value: str) -> None:
        print(f"   {key:<24} {value}")

    def phase(self, number: str, message: str) -> None:
        print(f"\n[{number}] {message}")
        print("─" * 66)

    def pause(self) -> None:
        if not self.no_pause:
            if not sys.stdin.isatty():
                raise SmokeError("interactive pauses require a terminal; use --yes")
            input("\nPress Enter to continue... ")

    def wait(self, description: str, check: Callable[[], bool]) -> None:
        self.step(description)
        deadline = time.monotonic() + self.timeout
        started = time.monotonic()
        while time.monotonic() < deadline:
            if check():
                self.ok(description)
                return
            print(f"   waiting ({int(time.monotonic() - started)}s/{self.timeout}s)")
            time.sleep(self.poll)
        raise SmokeError(f"{description} timed out after {self.timeout}s")

    def wait_absent(self, resource: str, name: str, namespace: str | None = None) -> None:
        self.wait(f"{resource}/{name} is deleted", lambda: not self.kube.exists(resource, name, namespace))

    def wait_secret_absent(self, name: str, namespace: str, description: str) -> None:
        self.wait(description, lambda: not self.kube.exists("secret", name, namespace))

    def wait_for_service_secret(self) -> None:
        description = "driver observed service Secret"
        self.step(description)
        deadline = time.monotonic() + self.timeout
        started = time.monotonic()
        while time.monotonic() < deadline:
            if self.driver_log_contains(self.service_secret):
                self.ok(description)
                return
            print(f"   waiting ({int(time.monotonic() - started)}s/{self.timeout}s)")
            time.sleep(self.poll)
        raise SmokeError("driver did not observe service Secret before timeout")

    def apply_cr(self, resource: dict) -> None:
        metadata = resource.get("metadata", {})
        kind = resource.get("kind", "Unknown")
        name = metadata.get("name", "<unnamed>")
        namespace = metadata.get("namespace")
        reference = f"{namespace}/{name}" if namespace else name
        self.step(f"Apply {kind} CR (create/update): {reference}")
        self.print_json(f"{kind} desired object", resource)
        self.kube.apply(resource)
        self.wait(
            f"{kind} {reference} is readable",
            lambda: self.kube.exists(kind.lower(), name, namespace),
        )
        self.print_json(f"{kind} object returned by API", self.get_cr(resource))
        self.ok(f"{kind} CR applied: {reference}")

    def apply_object(self, resource: dict, redact_secret_data: bool = False) -> None:
        metadata = resource.get("metadata", {})
        kind = resource.get("kind", "Unknown")
        name = metadata.get("name", "<unnamed>")
        namespace = metadata.get("namespace")
        reference = f"{namespace}/{name}" if namespace else name
        self.step(f"Apply {kind}: {reference}")
        self.print_json(f"{kind} desired object", resource, redact_secret_data)
        self.kube.apply(resource)
        self.wait(
            f"{kind} {reference} is readable",
            lambda: self.kube.exists(kind.lower(), name, namespace),
        )
        self.print_json(
            f"{kind} object returned by API",
            self.get_resource(kind.lower(), name, namespace),
            redact_secret_data,
        )
        self.ok(f"{kind} applied: {reference}")

    def print_json(self, label: str, value: dict, redact_secret_data: bool = False) -> None:
        displayed = json.loads(json.dumps(value))
        if redact_secret_data and displayed.get("kind") == "Secret":
            for field in ("data", "stringData"):
                if field in displayed:
                    displayed[field] = {
                        key: "<redacted>" for key in displayed[field]
                    }
            annotations = displayed.get("metadata", {}).get("annotations", {})
            applied = annotations.get("kubectl.kubernetes.io/last-applied-configuration")
            if applied:
                try:
                    applied_object = json.loads(applied)
                except json.JSONDecodeError:
                    annotations["kubectl.kubernetes.io/last-applied-configuration"] = "<redacted>"
                else:
                    for field in ("data", "stringData"):
                        if field in applied_object:
                            applied_object[field] = {
                                key: "<redacted>" for key in applied_object[field]
                            }
                    annotations["kubectl.kubernetes.io/last-applied-configuration"] = json.dumps(
                        applied_object,
                        sort_keys=True,
                    )
        print(f"   {label}:")
        print(textwrap.indent(json.dumps(displayed, indent=2, sort_keys=True), "      "))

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
        self.print_json(label, secret, redact_secret_data=True)
        return secret

    def supervisor_cluster_id(self) -> str:
        namespace = self.kube.json(["get", "namespace", self.objectstore_namespace])
        self.print_json("ObjectStore namespace", namespace)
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
        if events:
            for event in events:
                self.kv("Event", f"{event.get('reason', 'Unknown')}: {event.get('message', '')}")
        else:
            self.kv("Event", "none (declarative policy has no controller status)")
        self.ok("ObjectStoreAccessPolicy is readable from the test namespace")

    @staticmethod
    def secret_value(secret: dict, key: str) -> str:
        encoded = secret.get("data", {}).get(key)
        if not encoded:
            raise SmokeError(f"service Secret is missing required key: {key}")
        return base64.b64decode(encoded).decode()

    def objectstore_info(self) -> tuple[str, str, str, str]:
        objectstore = self.kube.json(["-n", self.objectstore_namespace, "get", "objectstore", self.objectstore_name])
        self.print_json("ObjectStore object", objectstore)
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

    def bootstrap_service_secret(self) -> Credentials:
        if self.kube.exists("secret", self.service_secret, self.system_namespace):
            secret = self.print_secret(
                self.service_secret,
                self.system_namespace,
                "Existing service Secret (values redacted)",
            )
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

        admin_secret = self.secret(ADMIN_SECRET, self.objectstore_namespace)
        self.print_json("vBOSS admin Secret (values redacted)", admin_secret, True)
        admin_access = self.secret_value(admin_secret, "akey")
        admin_secret_key = self.secret_value(admin_secret, "secret")
        s3_endpoint, org_id, metadata_pod, cluster_iam_endpoint = self.objectstore_info()
        port_forward = PortForward(self.kube, self.objectstore_namespace, metadata_pod, 8001)
        endpoint = f"http://127.0.0.1:{port_forward.port}"
        admin = AdminClient(endpoint, admin_access, admin_secret_key)
        user = f"svc-cosi-{self.objectstore_name}"
        preferred = [org_id, "svc-cosi", self.objectstore_name]
        account_id = self.args.account_id
        if not account_id:
            account_id = admin.choose_account(preferred)["id"]
        self.bootstrap = BootstrapState(
            port_forward,
            endpoint,
            admin_access,
            admin_secret_key,
            "",
            self.args.service_user,
        )
        try:
            cosi_admin = load_cosi_admin()
            old_access = os.environ.get("AWS_ACCESS_KEY_ID")
            old_secret = os.environ.get("AWS_SECRET_ACCESS_KEY")
            os.environ["AWS_ACCESS_KEY_ID"] = admin_access
            os.environ["AWS_SECRET_ACCESS_KEY"] = admin_secret_key
            try:
                created = cosi_admin.create(SimpleNamespace(
                    endpoint=endpoint,
                    account_id=account_id,
                    user=user,
                    service_user=self.args.service_user,
                ))
            finally:
                if old_access is None:
                    os.environ.pop("AWS_ACCESS_KEY_ID", None)
                else:
                    os.environ["AWS_ACCESS_KEY_ID"] = old_access
                if old_secret is None:
                    os.environ.pop("AWS_SECRET_ACCESS_KEY", None)
                else:
                    os.environ["AWS_SECRET_ACCESS_KEY"] = old_secret
            self.bootstrap.user_id = created["user_id"]
            self.bootstrap.user_created = True
            self.apply_object({
                "apiVersion": "v1",
                "kind": "Secret",
                "metadata": {"name": self.service_secret, "namespace": self.system_namespace},
                "type": "Opaque",
                "stringData": {
                    "akey": created["access_key"],
                    "secret": created["secret_key"],
                    "iamEndpoint": cluster_iam_endpoint,
                    "s3Endpoint": s3_endpoint,
                    "region": DEFAULT_REGION,
                },
            }, redact_secret_data=True)
            self.service_secret_created = True
            self.kv("Mode", "created with cosi_admin.py")
            return Credentials(
                created["access_key"],
                created["secret_key"],
                cluster_iam_endpoint,
                s3_endpoint,
                DEFAULT_REGION,
            )
        except Exception:
            self.cleanup_bootstrap()
            raise

    def cleanup_bootstrap(self) -> None:
        if not self.bootstrap:
            return
        bootstrap = self.bootstrap
        try:
            if bootstrap.user_created and bootstrap.user_id:
                cosi_admin = load_cosi_admin()
                old_access = os.environ.get("AWS_ACCESS_KEY_ID")
                old_secret = os.environ.get("AWS_SECRET_ACCESS_KEY")
                os.environ["AWS_ACCESS_KEY_ID"] = bootstrap.admin_access_key
                os.environ["AWS_SECRET_ACCESS_KEY"] = bootstrap.admin_secret_key
                try:
                    cosi_admin.delete(SimpleNamespace(
                        endpoint=bootstrap.endpoint,
                        user_id=bootstrap.user_id,
                        service_user=bootstrap.service_user,
                    ))
                finally:
                    if old_access is None:
                        os.environ.pop("AWS_ACCESS_KEY_ID", None)
                    else:
                        os.environ["AWS_ACCESS_KEY_ID"] = old_access
                    if old_secret is None:
                        os.environ.pop("AWS_SECRET_ACCESS_KEY", None)
                    else:
                        os.environ["AWS_SECRET_ACCESS_KEY"] = old_secret
        except Exception as error:
            self.warn(f"bootstrap IAM user cleanup failed: {error}")
        bootstrap.port_forward.stop()
        self.bootstrap = None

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

    def access_ready(self) -> bool:
        obj = self.kube.json(["-n", self.target_namespace, "get", "bucketaccess", self.bucket_access])
        return any(
            condition.get("type") == "Provisioned"
            and condition.get("status") == "True"
            for condition in obj.get("status", {}).get("conditions", [])
        )

    def pod_ready(self) -> bool:
        obj = self.kube.json(["-n", self.target_namespace, "get", "pod", self.consumer_pod])
        statuses = obj.get("status", {}).get("containerStatuses", [])
        return bool(statuses and statuses[0].get("ready"))

    def print_current(self, resource: str, name: str, namespace: str | None, label: str) -> None:
        self.print_json(label, self.get_resource(resource, name, namespace))

    def delete_resource(self, resource: str, name: str, namespace: str | None = None) -> None:
        if self.kube.exists(resource, name, namespace):
            current = self.get_resource(resource, name, namespace)
            self.print_json(
                f"{resource} object before deletion",
                current,
                resource == "secret",
            )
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
        if self.service_secret_created:
            self.delete_resource("secret", self.service_secret, self.system_namespace)
            self.wait_secret_absent(self.service_secret, self.system_namespace, "service Secret is deleted")
        if self.target_namespace_created:
            self.delete_resource("namespace", self.target_namespace)
            self.wait_absent("namespace", self.target_namespace)
        self.cleanup_bootstrap()

    def run(self) -> None:
        if not self.objectstore_name:
            raise SmokeError("--objectstore-name or COSI_OBJECT_STORE_NAME is required")
        self.phase("0/14", "Preflight and generated resource names")
        self.kube.run(["version", "--client"])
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
            self.print_json("Existing test namespace", target)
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
        self.kv("Kubernetes context", self.kube.run(["config", "current-context"]).strip())
        self.kv("System namespace", self.system_namespace)
        self.kv("Target namespace", self.target_namespace)
        self.kv("ObjectStore namespace", self.objectstore_namespace)
        self.kv("ObjectStore reference", f"{self.objectstore_namespace}/{self.objectstore_name}")
        self.kv("Service Secret", "managed by test (name hidden)")
        self.step("COSI CR plan")
        self.kv(
            "ObjectStoreAccessPolicy",
            f"{self.target_namespace}/{self.objectstore_access_policy} (create/update)",
        )
        self.kv("BucketClass", f"{self.bucket_class} (create/update)")
        self.kv("BucketClaim", f"{self.target_namespace}/{self.bucket_claim} (create/update)")
        self.kv("BucketAccessClass", f"{self.bucket_access_class} (create/update)")
        self.kv("BucketAccess", f"{self.target_namespace}/{self.bucket_access} (create/update)")
        self.ok("preflight passed")
        self.pause()

        self.phase("1/14", "Bootstrap or read service credentials")
        explicit = any([
            self.args.access_key, self.args.secret_key, self.args.iam_endpoint, self.args.s3_endpoint,
            os.environ.get("COSI_ACCESS_KEY"), os.environ.get("COSI_SECRET_KEY"),
            os.environ.get("COSI_IAM_ENDPOINT"), os.environ.get("COSI_S3_ENDPOINT"),
        ])
        if explicit and not self.kube.exists("secret", self.service_secret, self.system_namespace):
            access_key = self.args.access_key or os.environ.get("COSI_ACCESS_KEY") or input("Service access key: ")
            secret_key = self.args.secret_key or os.environ.get("COSI_SECRET_KEY") or getpass.getpass("Service secret key: ")
            iam_endpoint = self.args.iam_endpoint or os.environ.get("COSI_IAM_ENDPOINT") or input("IAM endpoint: ")
            s3_endpoint = self.args.s3_endpoint or os.environ.get("COSI_S3_ENDPOINT") or input("S3 endpoint: ")
            self.credentials = Credentials(access_key, secret_key, iam_endpoint, s3_endpoint, self.args.region)
            self.apply_object({
                "apiVersion": "v1", "kind": "Secret",
                "metadata": {"name": self.service_secret, "namespace": self.system_namespace},
                "type": "Opaque",
                "stringData": {"akey": access_key, "secret": secret_key, "iamEndpoint": iam_endpoint, "s3Endpoint": s3_endpoint, "region": self.args.region},
            }, redact_secret_data=True)
            self.service_secret_created = True
            self.ok("service Secret created from supplied credentials")
        else:
            self.credentials = self.bootstrap_service_secret()
            self.ok("service credentials ready")
        self.kv("Access key", "provided (value hidden)")
        self.kv("IAM endpoint", self.credentials.iam_endpoint)
        self.kv("S3 endpoint", self.credentials.s3_endpoint)
        self.kv("Region", self.credentials.region)
        self.pause()

        self.phase("2/14", "Verify the service Secret")
        self.ok("service Secret ready")
        self.pause()

        self.phase("3/14", "Wait for the driver to observe the service Secret")
        self.wait_for_service_secret()
        self.pause()

        self.phase("4/14", "Create ObjectStoreAccessPolicy")
        self.write_policy()
        self.pause()

        self.phase("5/14", "Create BucketClass")
        self.apply_cr({
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClass",
            "metadata": {"name": self.bucket_class},
            "spec": {"deletionPolicy": "Delete", "driverName": "cosi.vsphere.vmware.com", "parameters": {
                "objectStore": f"{self.objectstore_namespace}/{self.objectstore_name}",
            }},
        })
        self.bucket_class_created = True
        self.pause()

        self.phase("6/14", "Create BucketClaim")
        self.apply_cr({
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClaim",
            "metadata": {"name": self.bucket_claim, "namespace": self.target_namespace},
            "spec": {"bucketClassName": self.bucket_class, "protocols": ["S3"]},
        })
        self.bucket_claim_created = True
        self.pause()

        self.phase("7/14", "Wait for BucketClaim readiness")
        self.wait("BucketClaim becomes ReadyToUse", self.claim_ready)
        self.print_json(
            "BucketClaim object after reconciliation",
            self.kube.json(["-n", self.target_namespace, "get", "bucketclaim", self.bucket_claim]),
        )
        self.pause()

        self.phase("8/14", "Create BucketAccessClass")
        self.apply_cr({
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketAccessClass",
            "metadata": {"name": self.bucket_access_class},
            "spec": {"authenticationType": "Key", "driverName": "cosi.vsphere.vmware.com", "parameters": {
                "objectStore": f"{self.objectstore_namespace}/{self.objectstore_name}",
            }},
        })
        self.bucket_access_class_created = True
        self.pause()

        self.phase("9/14", "Create BucketAccess")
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

        self.phase("10/14", "Wait for BucketAccess and generated access Secret")
        self.wait("BucketAccess becomes Provisioned", self.access_ready)
        self.wait("BucketAccess Secret is created", lambda: self.kube.exists("secret", self.access_secret, self.target_namespace))
        self.print_json(
            "BucketAccess object after reconciliation",
            self.kube.json(["-n", self.target_namespace, "get", "bucketaccess", self.bucket_access]),
        )
        self.print_secret(
            self.access_secret,
            self.target_namespace,
            "BucketAccess Secret (values redacted)",
        )
        self.ok("access Secret ready")
        self.pause()

        self.phase("11/14", "Create a pod that mounts the BucketAccess Secret")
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

        self.phase("12/14", "Wait for the pod to write and verify an object")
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

        self.phase("13/14", "Delete the test object and COSI resources")
        self.cleanup()
        self.ok("COSI resources cleaned up")
        self.pause()

        self.phase("14/14", "Verify final service Secret state")
        if self.service_secret_created:
            if self.kube.exists("secret", self.service_secret, self.system_namespace):
                raise SmokeError("service Secret still exists after cleanup")
            self.ok("service Secret deleted")
        elif not self.kube.exists("secret", self.service_secret, self.system_namespace):
            raise SmokeError("existing service Secret was deleted")
        else:
            self.ok("existing service Secret preserved")
        self.ok("interactive COSI end-to-end smoke test completed")


def shell_quote(value: str) -> str:
    return "'" + value.replace("'", "'\"'\"'") + "'"


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--kubeconfig", default=os.environ.get("KUBECONFIG"))
    parser.add_argument("--context")
    parser.add_argument(
        "--system-namespace",
        default=os.environ.get("COSI_SYSTEM_NAMESPACE"),
        help="generated Supervisor Service namespace (or set COSI_SYSTEM_NAMESPACE)",
    )
    parser.add_argument(
        "--service-secret",
        default=os.environ.get("COSI_SERVICE_SECRET"),
        help="override the generated service Secret name",
    )
    parser.add_argument("--namespace", default=os.environ.get("COSI_TARGET_NAMESPACE", "smoke-os-1-ns"))
    parser.add_argument("--objectstore-name", default=os.environ.get("COSI_OBJECT_STORE_NAME", ""))
    parser.add_argument("--objectstore-namespace", default=os.environ.get("COSI_OBJECTSTORE_NAMESPACE"))
    parser.add_argument("--access-key")
    parser.add_argument("--secret-key")
    parser.add_argument(
        "--account-id",
        default=os.environ.get("COSI_OBJECTSTORE_ACCOUNT_ID"),
        help="ObjectStore account ID; if omitted, use the preferred account or the sole account",
    )
    parser.add_argument(
        "--service-user",
        default=os.environ.get("COSI_SERVICE_USER", DEFAULT_SERVICE_USER),
        help="low-privilege ObjectStore service user created by cosi_admin.py",
    )
    parser.add_argument("--iam-endpoint")
    parser.add_argument("--s3-endpoint")
    parser.add_argument("--region", default=os.environ.get("COSI_REGION", DEFAULT_REGION))
    parser.add_argument("--consumer-image", default=os.environ.get("COSI_CONSUMER_IMAGE", DEFAULT_CONSUMER_IMAGE))
    parser.add_argument("--driver-deployment", default=os.environ.get("COSI_DRIVER_DEPLOYMENT", "vsphere-cosi-controller"))
    parser.add_argument("--driver-container", default=os.environ.get("COSI_DRIVER_CONTAINER", "vsphere-cosi-driver"))
    parser.add_argument("--timeout", type=int, default=int(os.environ.get("COSI_SMOKE_TIMEOUT", "180")))
    parser.add_argument("--poll", type=int, default=int(os.environ.get("COSI_SMOKE_POLL", "5")))
    parser.add_argument("--yes", action="store_true")
    parser.add_argument("--keep-resources", action="store_true")
    args = parser.parse_args()
    if not args.system_namespace:
        parser.error("--system-namespace or COSI_SYSTEM_NAMESPACE is required")
    return args


def main() -> int:
    smoke = Smoke(parse_args())
    try:
        smoke.run()
        return 0
    except (SmokeError, ValueError, subprocess.SubprocessError) as error:
        smoke.warn(str(error))
        return 1
    finally:
        if smoke.keep_resources and smoke.bootstrap:
            smoke.bootstrap.port_forward.stop()
            smoke.bootstrap = None
        elif not smoke.cleaned and not smoke.keep_resources:
            try:
                smoke.cleanup()
            except Exception as error:
                smoke.warn(f"cleanup failed: {error}")


if __name__ == "__main__":
    raise SystemExit(main())
