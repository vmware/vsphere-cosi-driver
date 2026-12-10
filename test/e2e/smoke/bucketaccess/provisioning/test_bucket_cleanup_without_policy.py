"""Deleting a claim removes its bucket even when the ObjectStoreAccessPolicy no longer allows the store.

The policy can be removed or narrowed while the Bucket finalizer is still waiting for the driver,
and requiring it for cleanup would strand the Bucket. Creation still needs the policy; deletion does not.
"""

import pytest

from smoke.bucketaccess.support.k8s import delete_custom, get_custom, wait_custom_deleted
from smoke.bucketaccess.support.policy import allowed_stores, policy_absent
from smoke.bucketaccess.support.resources import temporary_claim

pytestmark = [pytest.mark.bucketaccess, pytest.mark.provisioning]

OTHER_STORE = [{"name": "some-other-store", "namespace": "some-other-namespace"}]


@pytest.mark.parametrize("change", [policy_absent, lambda env: allowed_stores(env, OTHER_STORE)],
                         ids=["policy-removed", "policy-narrowed"])
def test_claim_and_bucket_are_deleted_while_the_policy_denies_the_store(env, objectstore_access_policy, change):
    with temporary_claim(env) as (claim, bucket):
        with change(env):
            delete_custom(env.custom_objects, "bucketclaims", claim, env.namespace)
            wait_custom_deleted(env.custom_objects, "bucketclaims", claim, env.namespace,
                                f"BucketClaim {claim}", env.smoke.timeout * 3)
            wait_custom_deleted(env.custom_objects, "buckets", bucket, None, f"Bucket {bucket}",
                                env.smoke.timeout * 3)
