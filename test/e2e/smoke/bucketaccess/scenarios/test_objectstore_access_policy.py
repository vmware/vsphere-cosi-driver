"""The namespace's ObjectStoreAccessPolicy decides which store a claim may use."""

import pytest

import e2e_wait
from smoke.bucketaccess.support.k8s import (
    COSI_GROUP, COSI_VERSION, POLICY_GROUP, POLICY_NAME, POLICY_PLURAL, POLICY_VERSION, get_custom,
)
from smoke.bucketaccess.support.resources import temporary_claim

pytestmark = [pytest.mark.bucketaccess, pytest.mark.scenario]

OTHER_STORE = [{"name": "some-other-store", "namespace": "some-other-namespace"}]


def test_claim_is_refused_when_the_policy_excludes_the_store(env, custom_objects, objectstore_access_policy):
    namespace = env.namespace
    original = objectstore_access_policy["spec"]["allowedObjectStore"]

    def set_allowed(stores):
        custom_objects.patch_namespaced_custom_object(
            POLICY_GROUP, POLICY_VERSION, namespace, POLICY_PLURAL, POLICY_NAME,
            {"spec": {"allowedObjectStore": stores}})

    def bucket_error_for(claim_name):
        for bucket in custom_objects.list_cluster_custom_object(COSI_GROUP, COSI_VERSION, "buckets")["items"]:
            if bucket.get("spec", {}).get("bucketClaimRef", {}).get("name") == claim_name:
                return (bucket.get("status") or {}).get("error") or {}
        return None

    set_allowed(OTHER_STORE)
    try:
        with temporary_claim(env, wait=False) as (claim_name, _):
            def refused():
                error = bucket_error_for(claim_name)
                if error is None:
                    return False, "Bucket not created yet"
                return "PermissionDenied" in str(error), f"bucket error is {error}"

            e2e_wait.until(refused, "PermissionDenied on the claim's Bucket", timeout=env.smoke.timeout)
            status = get_custom(custom_objects, "bucketclaims", claim_name, namespace).get("status", {})
            assert status.get("readyToUse") is not True
            set_allowed(original)  # deleting the claim must not need the policy; restored for the next test
    finally:
        set_allowed(original)
