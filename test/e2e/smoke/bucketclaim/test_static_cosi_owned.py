"""Adopt retained COSI buckets and external buckets in an allowed ObjectStore."""

import base64
import hashlib
import os
import uuid
from dataclasses import replace

import e2e_wait
import pytest
from kubernetes.client.rest import ApiException

from smoke.support.backend_user import bucket_user
from smoke.support.credentials import read_credentials, read_service_credentials
from smoke.support.k8s import COSI_GROUP as GROUP, COSI_VERSION as VERSION
from smoke.support.k8s import delete_custom, get_custom, wait_custom_deleted, wait_ready
from smoke.support.modes import DATA_RO, DATA_RW, DATA_WO
from smoke.support.resources import bucket_access
from smoke.support.workload import (
    bodies, close_probe_runner, delete_object, empty_bucket, get_object, put_object,
    request as s3_request, run_probe, statuses,
)

pytestmark = [pytest.mark.smoke, pytest.mark.bucketclaim]


def _project_secret_name(smoke, project):
    identity = f"{smoke.objectstore_namespace}/{smoke.objectstore_name}"
    if project:
        identity += f"/{project}"
    digest = hashlib.sha256(identity.encode()).hexdigest()[:12]
    return f"svc-cosi-{smoke.objectstore_namespace}-{smoke.objectstore_name}-{digest}"


def _wait_deleted(env, plural, name, namespace=None):
    wait_custom_deleted(env.custom_objects, plural, name, namespace,
                        f"{plural}/{name}", env.smoke.timeout * 3)


def _delete_test_bucket(env, name):
    try:
        bucket = get_custom(env.custom_objects, "buckets", name)
    except ApiException as exc:
        if exc.status == 404:
            return
        raise
    if bucket.get("spec", {}).get("deletionPolicy") != "Delete":
        env.custom_objects.patch_cluster_custom_object(
            GROUP, VERSION, "buckets", name, {"spec": {"deletionPolicy": "Delete"}}
        )
    delete_custom(env.custom_objects, "buckets", name)
    _wait_deleted(env, "buckets", name)


@pytest.mark.parametrize(("deletion_policy", "non_empty"), [
    pytest.param("Retain", False, id="retain"),
    pytest.param("Delete", False, id="delete-empty"),
    pytest.param("Delete", True, id="delete-non-empty"),
])
def test_static_claim_reuses_cosi_created_bucket_in_same_project(env, deletion_policy, non_empty):
    """Preserve data through adoption and honor the new static Bucket's deletion policy."""
    labels = env.core_v1.read_namespace(env.namespace).metadata.labels or {}
    project_label = os.environ.get("COSI_PROJECT_LABEL", "vmware-system-vcf/project-id")
    project = labels.get(project_label, "")

    service_secret = _project_secret_name(env.smoke, project)
    try:
        service = env.core_v1.read_namespaced_secret(service_secret, env.smoke.system_namespace)
    except ApiException as exc:
        if exc.status == 404:
            pytest.fail(f"project service Secret {env.smoke.system_namespace}/{service_secret} is required", pytrace=False)
        raise
    project_env = replace(env, smoke=replace(env.smoke, service_secret=service_secret), probe_pod="")
    suffix = uuid.uuid4().hex
    names = {kind: f"pytest-cosi-static-{kind}-{suffix[:10]}" for kind in
             ("class", "access-class", "source-claim", "bucket", "claim", "secret")}
    key = f"pytest-cosi-static-{suffix}.txt"
    payload = "retained COSI bucket data\n"
    parameters = {"objectStore": env.smoke.objectstore_ref}
    if project:
        parameters["project"] = project
    source_bucket = None
    original_claim_created = static_bucket_created = static_claim_created = False
    class_created = access_class_created = False

    try:
        env.custom_objects.create_cluster_custom_object(GROUP, VERSION, "bucketclasses", {
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClass",
            "metadata": {"name": names["class"]},
            "spec": {"driverName": env.smoke.driver_name, "deletionPolicy": "Retain", "parameters": parameters},
        })
        class_created = True
        env.custom_objects.create_cluster_custom_object(GROUP, VERSION, "bucketaccessclasses", {
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketAccessClass",
            "metadata": {"name": names["access-class"]},
            "spec": {"driverName": env.smoke.driver_name, "authenticationType": "Key", "parameters": parameters},
        })
        access_class_created = True
        created = env.custom_objects.create_namespaced_custom_object(GROUP, VERSION, env.namespace, "bucketclaims", {
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClaim",
            "metadata": {"name": names["source-claim"], "namespace": env.namespace},
            "spec": {"bucketClassName": names["class"], "protocols": ["S3"]},
        })
        original_claim_created = True
        source_bucket = "bc-" + created["metadata"]["uid"]
        wait_ready(env.custom_objects, "bucketclaims", names["source-claim"], env.namespace,
                   "source BucketClaim", env.smoke.timeout)
        source = get_custom(env.custom_objects, "buckets", source_bucket)
        backend = source["status"]["bucketID"]
        assert backend == source_bucket

        with bucket_user(project_env, backend) as setup_credentials:
            try:
                put = run_probe(project_env, "exec", {"setup": setup_credentials},
                                [put_object("put", "setup", backend, key=key, body=payload)])
                assert statuses(put)["put"] == 200
                delete_custom(env.custom_objects, "bucketclaims", names["source-claim"], env.namespace)
                _wait_deleted(env, "bucketclaims", names["source-claim"], env.namespace)
                original_claim_created = False
                retained = get_custom(env.custom_objects, "buckets", source_bucket)
                assert retained["spec"]["deletionPolicy"] == "Retain"

                env.custom_objects.create_cluster_custom_object(GROUP, VERSION, "buckets", {
                    "apiVersion": f"{GROUP}/{VERSION}", "kind": "Bucket",
                    "metadata": {"name": names["bucket"]},
                    "spec": {"driverName": env.smoke.driver_name, "deletionPolicy": deletion_policy,
                             "parameters": parameters, "protocols": ["S3"], "existingBucketID": backend,
                             "bucketClaimRef": {"name": names["claim"], "namespace": env.namespace}},
                })
                static_bucket_created = True
                env.custom_objects.create_namespaced_custom_object(GROUP, VERSION, env.namespace, "bucketclaims", {
                    "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClaim",
                    "metadata": {"name": names["claim"], "namespace": env.namespace},
                    "spec": {"existingBucketName": names["bucket"], "protocols": ["S3"]},
                })
                static_claim_created = True
                wait_ready(env.custom_objects, "bucketclaims", names["claim"], env.namespace,
                           "static BucketClaim", env.smoke.timeout)
                claim = get_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
                assert claim["status"]["boundBucketName"] == names["bucket"]

                with bucket_access(env, [(names["claim"], names["secret"], DATA_RW)],
                                   access_class=names["access-class"]):
                    credentials = read_credentials(env, names["secret"])
                    result = run_probe(env, "exec", {"workload": credentials}, [
                        get_object("get", "workload", backend, key=key),
                        put_object("put", "workload", backend, key=key, body=payload),
                    ])
                    assert statuses(result)["get"] == 200
                    assert bodies(result)["get"] == payload
                    assert statuses(result)["put"] == 200

                for mode, expected_get, expected_put in ((DATA_RO, 200, 403), (DATA_WO, 403, 200)):
                    secret = f"pytest-cosi-static-mode-{uuid.uuid4().hex[:10]}"
                    with bucket_access(env, [(names["claim"], secret, mode)],
                                       access_class=names["access-class"]):
                        credentials = read_credentials(env, secret)
                        result = run_probe(env, "exec", {"workload": credentials}, [
                            get_object("get", "workload", backend, key=key),
                            put_object("put", "workload", backend, key=key + ".mode", body=payload),
                        ])
                        assert statuses(result)["get"] == expected_get
                        assert statuses(result)["put"] == expected_put

                if deletion_policy == "Retain":
                    delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
                    _wait_deleted(env, "bucketclaims", names["claim"], env.namespace)
                    static_claim_created = False
                    result = run_probe(project_env, "exec", {"setup": setup_credentials},
                                       [get_object("get", "setup", backend, key=key)])
                    assert statuses(result)["get"] == 200
                    assert bodies(result)["get"] == payload
                elif non_empty:
                    delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)

                    def deletion_blocked_by_data():
                        bucket = get_custom(env.custom_objects, "buckets", names["bucket"])
                        conditions = bucket.get("status", {}).get("conditions", [])
                        message = " ".join(item.get("message", "") for item in conditions)
                        return "not empty" in message.lower(), message or "waiting for deletion attempt"

                    e2e_wait.until(deletion_blocked_by_data, "non-empty static bucket deletion",
                                   timeout=env.smoke.timeout)
                    blocked = get_custom(env.custom_objects, "buckets", names["bucket"])
                    assert blocked["metadata"].get("deletionTimestamp")
                    result = run_probe(project_env, "exec", {"setup": setup_credentials},
                                       [get_object("get", "setup", backend, key=key)])
                    assert statuses(result)["get"] == 200
                    assert bodies(result)["get"] == payload
            finally:
                result = run_probe(project_env, "exec", {"setup": setup_credentials}, [
                    delete_object("delete", "setup", backend, key=key),
                    delete_object("delete-mode", "setup", backend, key=key + ".mode"),
                ])
                assert statuses(result)["delete"] in (200, 204, 404)
                assert statuses(result)["delete-mode"] in (200, 204, 404)

        if deletion_policy == "Delete":
            delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
            _wait_deleted(env, "bucketclaims", names["claim"], env.namespace)
            static_claim_created = False
            _wait_deleted(env, "buckets", names["bucket"])
            static_bucket_created = False
            svc = read_service_credentials(project_env)
            svc["AWS_ENDPOINT_URL"] = base64.b64decode(service.data["s3Endpoint"]).decode()
            result = run_probe(project_env, "exec", {"svc": svc}, [s3_request("head", "svc", "HEAD", f"/{backend}")])
            assert statuses(result)["head"] == 404
    finally:
        try:
            if static_claim_created:
                delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
                _wait_deleted(env, "bucketclaims", names["claim"], env.namespace)
            if static_bucket_created:
                _delete_test_bucket(env, names["bucket"])
            if original_claim_created:
                delete_custom(env.custom_objects, "bucketclaims", names["source-claim"], env.namespace)
                _wait_deleted(env, "bucketclaims", names["source-claim"], env.namespace)
            if source_bucket:
                _delete_test_bucket(env, source_bucket)
            if access_class_created:
                delete_custom(env.custom_objects, "bucketaccessclasses", names["access-class"])
                _wait_deleted(env, "bucketaccessclasses", names["access-class"])
            if class_created:
                delete_custom(env.custom_objects, "bucketclasses", names["class"])
                _wait_deleted(env, "bucketclasses", names["class"])
        finally:
            close_probe_runner(project_env)


def test_external_static_bucket_in_allowed_objectstore(env):
    """Adopt a non-COSI bucket in an ObjectStore already allowed by the namespace OSAP."""
    labels = env.core_v1.read_namespace(env.namespace).metadata.labels or {}
    project_label = os.environ.get("COSI_PROJECT_LABEL", "vmware-system-vcf/project-id")
    project = labels.get(project_label, "")
    service_secret = _project_secret_name(env.smoke, project)
    service = env.core_v1.read_namespaced_secret(service_secret, env.smoke.system_namespace)
    admin_secret = env.core_v1.read_namespaced_secret("vboss-admin-secret", env.smoke.objectstore_namespace)
    admin_data = admin_secret.data or {}
    if not {"akey", "secret"}.issubset(admin_data):
        pytest.fail("vBOSS admin Secret is missing S3 credentials", pytrace=False)
    s3_endpoint = base64.b64decode(service.data["s3Endpoint"]).decode()
    if s3_endpoint.startswith("https://"):
        pytest.skip("the smoke S3 probe does not yet support HTTPS endpoints")

    project_env = replace(env, smoke=replace(env.smoke, service_secret=service_secret), probe_pod="")
    admin = {
        "AWS_ACCESS_KEY_ID": base64.b64decode(admin_data["akey"]).decode(),
        "AWS_SECRET_ACCESS_KEY": base64.b64decode(admin_data["secret"]).decode(),
        "AWS_ENDPOINT_URL": s3_endpoint,
    }
    suffix = uuid.uuid4().hex[:12]
    backend = f"partner-static-{suffix}"
    names = {kind: f"pytest-cosi-external-{kind}-{suffix[:8]}" for kind in ("bucket", "claim", "access-class", "secret")}
    key = f"pytest-cosi-external-{suffix}.txt"
    payload = "external static bucket in an allowed ObjectStore\n"
    parameters = {"objectStore": env.smoke.objectstore_ref}
    if project:
        parameters["project"] = project

    backend_created = bucket_created = claim_created = access_class_created = False

    try:
        created = run_probe(project_env, "exec", {"admin": admin}, [
            s3_request("create", "admin", "PUT", f"/{backend}"),
        ])
        assert statuses(created)["create"] in (200, 204)
        backend_created = True

        env.custom_objects.create_cluster_custom_object(GROUP, VERSION, "bucketaccessclasses", {
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketAccessClass",
            "metadata": {"name": names["access-class"]},
            "spec": {"driverName": env.smoke.driver_name, "authenticationType": "Key", "parameters": parameters},
        })
        access_class_created = True
        env.custom_objects.create_cluster_custom_object(GROUP, VERSION, "buckets", {
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "Bucket",
            "metadata": {"name": names["bucket"]},
            "spec": {"driverName": env.smoke.driver_name, "deletionPolicy": "Delete",
                     "parameters": parameters, "protocols": ["S3"], "existingBucketID": backend,
                     "bucketClaimRef": {"name": names["claim"], "namespace": env.namespace}},
        })
        bucket_created = True
        env.custom_objects.create_namespaced_custom_object(GROUP, VERSION, env.namespace, "bucketclaims", {
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClaim",
            "metadata": {"name": names["claim"], "namespace": env.namespace},
            "spec": {"existingBucketName": names["bucket"], "protocols": ["S3"]},
        })
        claim_created = True
        wait_ready(env.custom_objects, "bucketclaims", names["claim"], env.namespace,
                   "external static BucketClaim", env.smoke.timeout)

        with bucket_access(env, [(names["claim"], names["secret"], DATA_RW)],
                           access_class=names["access-class"]):
            credentials = read_credentials(env, names["secret"])
            result = run_probe(env, "exec", {"workload": credentials}, [
                put_object("put", "workload", backend, key=key, body=payload),
                get_object("get", "workload", backend, key=key),
                delete_object("clean", "workload", backend, key=key),
            ])
            assert statuses(result)["put"] == 200
            assert statuses(result)["get"] == 200
            assert bodies(result)["get"] == payload
            assert statuses(result)["clean"] in (200, 204)

        delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
        _wait_deleted(env, "bucketclaims", names["claim"], env.namespace)
        claim_created = False
        _wait_deleted(env, "buckets", names["bucket"])
        bucket_created = False
        result = run_probe(project_env, "exec", {"admin": admin}, [
            s3_request("head-deleted", "admin", "HEAD", f"/{backend}"),
        ])
        assert statuses(result)["head-deleted"] == 404
        backend_created = False
    finally:
        if claim_created:
            delete_custom(env.custom_objects, "bucketclaims", names["claim"], env.namespace)
            _wait_deleted(env, "bucketclaims", names["claim"], env.namespace)
        if bucket_created:
            _delete_test_bucket(env, names["bucket"])
        if backend_created:
            empty_bucket(project_env, admin, backend)
            result = run_probe(project_env, "exec", {"admin": admin}, [
                s3_request("delete-backend", "admin", "DELETE", f"/{backend}"),
            ])
            if statuses(result)["delete-backend"] not in (200, 204, 404):
                raise RuntimeError(f"external test bucket cleanup returned {statuses(result)}")
        if access_class_created:
            delete_custom(env.custom_objects, "bucketaccessclasses", names["access-class"])
            _wait_deleted(env, "bucketaccessclasses", names["access-class"])
        close_probe_runner(project_env)
