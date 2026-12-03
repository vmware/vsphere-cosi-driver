"""Shared Supervisor fixtures for COSI smoke scenarios."""

import os
from dataclasses import dataclass

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException

import e2e_wait


GROUP = "objectstorage.k8s.io"
VERSION = "v1alpha2"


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


def _env_int(name, default):
    try:
        return int(os.environ.get(name, default))
    except ValueError as exc:
        raise pytest.UsageError(f"{name} must be an integer") from exc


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
