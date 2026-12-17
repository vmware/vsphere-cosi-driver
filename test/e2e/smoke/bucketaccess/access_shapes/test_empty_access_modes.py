"""A BucketAccess that asks for no mode at all is refused and issues no key."""

import uuid

import pytest
from kubernetes.client.rest import ApiException

import e2e_wait
from smoke.support.k8s import COSI_GROUP, COSI_VERSION, condition_true, delete_custom, get_custom
from smoke.support.resources import access_body

pytestmark = [pytest.mark.bucketaccess, pytest.mark.access_shapes]


def test_access_without_any_mode_is_refused(env, bucket_claim):
    name = f"pytest-cosi-mx-none-{uuid.uuid4().hex[:8]}"
    secret = f"{name}-secret"
    body = access_body(env, name, [(bucket_claim["metadata"]["name"], secret, {})])
    try:
        env.custom_objects.create_namespaced_custom_object(
            COSI_GROUP, COSI_VERSION, env.namespace, "bucketaccesses", body)
    except ApiException as exc:
        assert exc.status in (400, 422), "refusing at admission is correct; any other error is not"
        return
    try:
        def reports_an_error():
            status = get_custom(env.custom_objects, "bucketaccesses", name, env.namespace).get("status", {})
            assert not condition_true(status, "Provisioned"), "a BucketAccess without modes became provisioned"
            return bool(status.get("error")), "no error reported yet"

        e2e_wait.until(reports_an_error, "an error on the BucketAccess without modes",
                       timeout=min(env.smoke.timeout, 90))
        with pytest.raises(ApiException) as missing:
            env.core_v1.read_namespaced_secret(secret, env.namespace)
        assert missing.value.status == 404, "no credential may be issued"
    finally:
        try:
            delete_custom(env.custom_objects, "bucketaccesses", name, env.namespace)
        except ApiException as exc:
            if exc.status != 404:
                raise
