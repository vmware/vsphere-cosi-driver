"""A BucketClass with deletionPolicy Retain keeps the S3 bucket and its data after the claim is deleted."""

import uuid

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.support.backend_user import bucket_user
from smoke.support.k8s import COSI_GROUP as GROUP, COSI_VERSION as VERSION, delete_custom, get_custom, wait_custom_deleted
from smoke.support.workload import bodies, delete_object, get_object, put_object, run_probe, statuses

pytestmark = [pytest.mark.smoke, pytest.mark.bucketclaim]

PAYLOAD = "COSI Retain validation\n"
CLAIM_DELETING_ANNOTATION = "objectstorage.k8.io/bucketclaim-being-deleted"  # sic: the upstream key says k8.io
PROTECTION_FINALIZER = "objectstorage.k8s.io/protection"


def _read_object(env, creds, bucket, key):
    result = run_probe(env, "exec", {"u": creds}, [get_object("get", "u", bucket, key=key)])
    return statuses(result)["get"], bodies(result)["get"]


def test_retain_claim_deletion_preserves_s3_bucket_and_object(env, custom_objects, smoke, target_namespace,
                                                              objectstore_access_policy):
    class_name = f"pytest-cosi-retain-bc-{uuid.uuid4().hex[:10]}"
    claim_name = f"pytest-cosi-retain-claim-{uuid.uuid4().hex[:10]}"
    key = f"pytest-cosi-retain-{uuid.uuid4().hex}.txt"
    bucket_name = None

    custom_objects.create_cluster_custom_object(GROUP, VERSION, "bucketclasses", {
        "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClass", "metadata": {"name": class_name},
        "spec": {"deletionPolicy": "Retain", "driverName": smoke.driver_name,
                 "parameters": {"objectStore": smoke.objectstore_ref}},
    })
    try:
        custom_objects.create_namespaced_custom_object(GROUP, VERSION, target_namespace, "bucketclaims", {
            "apiVersion": f"{GROUP}/{VERSION}", "kind": "BucketClaim",
            "metadata": {"name": claim_name, "namespace": target_namespace},
            "spec": {"bucketClassName": class_name, "protocols": ["S3"]},
        })
        try:
            def claim_ready():
                status = get_custom(custom_objects, "bucketclaims", claim_name, target_namespace).get("status", {})
                if status.get("readyToUse") is True and status.get("boundBucketName"):
                    return True, ""
                return False, str(status.get("error") or "claim is not ready")

            e2e_wait.until(claim_ready, f"BucketClaim {target_namespace}/{claim_name} to become ready",
                           timeout=smoke.timeout)
            bucket_name = get_custom(custom_objects, "bucketclaims", claim_name, target_namespace)[
                "status"]["boundBucketName"]
            bucket = get_custom(custom_objects, "buckets", bucket_name)
            assert bucket["spec"]["deletionPolicy"] == "Retain"
            assert bucket["status"]["readyToUse"] is True
            backend_bucket = bucket["status"]["bucketID"]

            with bucket_user(env, backend_bucket) as creds:
                try:
                    put = statuses(run_probe(env, "exec", {"u": creds}, [
                        put_object("put", "u", backend_bucket, key=key, body=PAYLOAD)]))["put"]
                    assert put == 200, f"the object could not be written (status {put})"

                    delete_custom(custom_objects, "bucketclaims", claim_name, target_namespace)
                    wait_custom_deleted(custom_objects, "bucketclaims", claim_name, target_namespace,
                                        f"BucketClaim {target_namespace}/{claim_name}", smoke.timeout)

                    retained = get_custom(custom_objects, "buckets", bucket_name)
                    assert retained["spec"]["deletionPolicy"] == "Retain"
                    assert CLAIM_DELETING_ANNOTATION in retained["metadata"].get("annotations", {})
                    assert PROTECTION_FINALIZER in retained["metadata"].get("finalizers", [])

                    status, body = _read_object(env, creds, backend_bucket, key)
                    assert status == 200 and body == PAYLOAD, "the object must survive claim deletion"
                finally:
                    run_probe(env, "exec", {"u": creds}, [delete_object("cleanup", "u", backend_bucket, key=key)])
        finally:
            delete_custom(custom_objects, "bucketclaims", claim_name, target_namespace)
            wait_custom_deleted(custom_objects, "bucketclaims", claim_name, target_namespace,
                                f"BucketClaim {target_namespace}/{claim_name}", smoke.timeout)
            if bucket_name:
                try:
                    custom_objects.patch_cluster_custom_object(
                        GROUP, VERSION, "buckets", bucket_name, {"spec": {"deletionPolicy": "Delete"}})
                    delete_custom(custom_objects, "buckets", bucket_name)
                    wait_custom_deleted(custom_objects, "buckets", bucket_name, None,
                                        f"Bucket {bucket_name}", smoke.timeout)
                except ApiException as exc:
                    if exc.status != 404:
                        raise
    finally:
        delete_custom(custom_objects, "bucketclasses", class_name)
        wait_custom_deleted(custom_objects, "bucketclasses", class_name, None,
                            f"BucketClass {class_name}", smoke.timeout)
