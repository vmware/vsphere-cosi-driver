"""Only S3 with Key authentication is supported; anything else is refused and issues no key."""

import time
import uuid

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.bucketaccess.support.k8s import (
    COSI_GROUP, COSI_VERSION, delete_custom, get_custom, wait_custom_deleted,
)
from smoke.bucketaccess.support.modes import DATA_RW
from smoke.bucketaccess.support.resources import access_body, temporary_claim, unique

pytestmark = [pytest.mark.bucketaccess, pytest.mark.access_shapes]

OBSERVE_SECONDS = 20  # how long to watch when the controller records no error at all


def _assert_refused(env, body, secret):
    """The BucketAccess is refused at admission, or never becomes ready and issues no Secret."""
    name = body["metadata"]["name"]
    try:
        env.custom_objects.create_namespaced_custom_object(
            COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", body)
    except ApiException as exc:
        assert exc.status in (400, 422), f"unexpected error {exc.status}: {exc.reason}"
        return
    try:
        deadline = time.monotonic() + OBSERVE_SECONDS
        def remains_refused():
            status = get_custom(env.custom_objects, "bucketaccesses", name, env.namespace).get("status", {})
            assert status.get("readyToUse") is not True, "an unsupported BucketAccess became ready"
            try:
                env.core_v1.read_namespaced_secret(secret, env.namespace)
            except ApiException as exc:
                if exc.status != 404:
                    raise
            else:
                pytest.fail("no credential may be issued")
            if status.get("error") or time.monotonic() >= deadline:
                return True, ""
            return False, "the unsupported BucketAccess has not reported an error yet"

        e2e_wait.until(remains_refused, f"BucketAccess {name} to remain refused",
                       timeout=OBSERVE_SECONDS + 15, interval=2)
    finally:
        delete_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
        wait_custom_deleted(env.custom_objects, "bucketaccesses", name, env.namespace,
                            f"BucketAccess {name}", env.smoke.timeout * 2)


@pytest.mark.parametrize("protocol", ["Azure", "GCS"])
def test_protocol_other_than_s3_is_refused(env, protocol):
    (secret,) = unique("pytest-cosi-up")
    with temporary_claim(env) as (claim, _):
        body = access_body(env, f"pytest-cosi-sa-{uuid.uuid4().hex[:10]}", [(claim, secret, DATA_RW)])
        body["spec"]["protocol"] = protocol
        _assert_refused(env, body, secret)


def test_service_account_authentication_is_refused(env, custom_objects, smoke):
    (secret,) = unique("pytest-cosi-ua")
    class_name = f"pytest-cosi-bac-sa-{uuid.uuid4().hex[:8]}"
    try:
        custom_objects.create_cluster_custom_object(COSI_GROUP, COSI_VERSION, "bucketaccessclasses", {
            "apiVersion": f"{COSI_GROUP}/{COSI_VERSION}", "kind": "BucketAccessClass",
            "metadata": {"name": class_name},
            "spec": {"authenticationType": "ServiceAccount", "driverName": smoke.driver_name,
                     "multiBucketAccess": "SingleBucket", "parameters": {"objectStore": smoke.objectstore_ref}},
        })
    except ApiException as exc:
        assert exc.status in (400, 422), f"unexpected error {exc.status}: {exc.reason}"
        return  # refused at admission
    try:
        with temporary_claim(env) as (claim, _):
            body = access_body(env, f"pytest-cosi-sa-{uuid.uuid4().hex[:10]}", [(claim, secret, DATA_RW)],
                               access_class=class_name)
            _assert_refused(env, body, secret)
    finally:
        delete_custom(custom_objects, "bucketaccessclasses", class_name)
        wait_custom_deleted(custom_objects, "bucketaccessclasses", class_name, None,
                            f"BucketAccessClass {class_name}", smoke.timeout)
