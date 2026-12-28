"""A project-specific service Secret is required for bucket provisioning."""

import hashlib
import uuid

import e2e_wait
import pytest
from kubernetes.client.rest import ApiException

COSI_GROUP = "objectstorage.k8s.io"
COSI_VERSION = "v1alpha2"
pytestmark = [pytest.mark.smoke, pytest.mark.bucketclaim]


def test_bucket_claim_reports_missing_project_service_secret(
    apps_v1, core_v1, cfg, custom_objects, smoke, service_secret, target_namespace,
    objectstore_access_policy,
):
    suffix = uuid.uuid4().hex[:10]
    project = f"missing-{suffix}"
    bucket_class_name = f"pytest-cosi-missing-secret-bc-{suffix}"
    claim_name = f"pytest-cosi-missing-secret-claim-{suffix}"
    secret_hash = hashlib.sha256(
        f"{smoke.objectstore_namespace}/{smoke.objectstore_name}/{project}".encode()
    ).hexdigest()[:12]
    missing_secret = (
        f"svc-cosi-{smoke.objectstore_namespace}-{smoke.objectstore_name}-{secret_hash}"
    )
    try:
        core_v1.read_namespaced_secret(missing_secret, smoke.system_namespace)
    except ApiException as error:
        if error.status != 404:
            raise
    else:
        pytest.fail(f"project service Secret {smoke.system_namespace}/{missing_secret} unexpectedly exists")

    deployment = apps_v1.read_namespaced_deployment(
        cfg.driver.deployment, smoke.system_namespace
    )
    selector = ",".join(
        f"{key}={value}"
        for key, value in (deployment.spec.selector.match_labels or {}).items()
    )
    sidecar_containers = [
        container.name
        for container in deployment.spec.template.spec.containers
        if "sidecar" in container.name.lower()
    ]
    if not selector or not sidecar_containers:
        pytest.fail("could not identify the COSI provisioner sidecar deployment", pytrace=False)

    custom_objects.create_cluster_custom_object(
        COSI_GROUP,
        COSI_VERSION,
        "bucketclasses",
        {
            "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
            "kind": "BucketClass",
            "metadata": {"name": bucket_class_name},
            "spec": {
                "deletionPolicy": "Delete",
                "driverName": smoke.driver_name,
                "parameters": {
                    "objectStore": smoke.objectstore_ref,
                    "project": project,
                },
            },
        },
    )
    try:
        custom_objects.create_namespaced_custom_object(
            COSI_GROUP,
            COSI_VERSION,
            target_namespace,
            "bucketclaims",
            {
                "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}",
                "kind": "BucketClaim",
                "metadata": {"name": claim_name, "namespace": target_namespace},
                "spec": {"bucketClassName": bucket_class_name, "protocols": ["S3"]},
            },
        )

        def reports_missing_secret():
            try:
                claim = custom_objects.get_namespaced_custom_object(
                    COSI_GROUP, COSI_VERSION, target_namespace, "bucketclaims", claim_name
                )
            except ApiException as error:
                if error.status == 404:
                    return False, "BucketClaim has not been created yet"
                raise
            if claim.get("status", {}).get("readyToUse") is True:
                pytest.fail("BucketClaim unexpectedly became ready without its project service Secret")
            pods = core_v1.list_namespaced_pod(
                smoke.system_namespace, label_selector=selector
            ).items
            for pod in pods:
                for container in sidecar_containers:
                    try:
                        logs = core_v1.read_namespaced_pod_log(
                            pod.metadata.name,
                            smoke.system_namespace,
                            container=container,
                            since_seconds=300,
                        )
                    except ApiException as error:
                        if error.status in {400, 404}:
                            continue
                        raise
                    if any(missing_secret in line and "not found" in line for line in logs.splitlines()):
                        return True, f"driver reported missing project Secret {missing_secret}"
            return False, "waiting for the driver to report the missing project Secret"

        e2e_wait.until(
            reports_missing_secret,
            f"driver report for missing project Secret {missing_secret}",
            timeout=smoke.timeout,
        )
    finally:
        for plural, name, namespace in (
            ("bucketclaims", claim_name, target_namespace),
            ("bucketclasses", bucket_class_name, None),
        ):
            try:
                if namespace:
                    custom_objects.delete_namespaced_custom_object(
                        COSI_GROUP, COSI_VERSION, namespace, plural, name
                    )
                else:
                    custom_objects.delete_cluster_custom_object(COSI_GROUP, COSI_VERSION, plural, name)
            except ApiException as error:
                if error.status != 404:
                    raise

            def deleted():
                try:
                    if namespace:
                        custom_objects.get_namespaced_custom_object(
                            COSI_GROUP, COSI_VERSION, namespace, plural, name
                        )
                    else:
                        custom_objects.get_cluster_custom_object(COSI_GROUP, COSI_VERSION, plural, name)
                except ApiException as error:
                    if error.status == 404:
                        return True, ""
                    raise
                return False, f"{plural}/{name} still exists"

            e2e_wait.until(deleted, f"{plural}/{name} deletion", timeout=smoke.timeout)
