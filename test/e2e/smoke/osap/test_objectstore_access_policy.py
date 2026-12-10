def test_policy_allows_bucket_claim_namespace(objectstore_access_policy, smoke, target_namespace):
    """The persisted namespace policy must allow the configured ObjectStore."""
    assert objectstore_access_policy["metadata"]["namespace"] == target_namespace
    assert objectstore_access_policy["spec"]["allowedObjectStore"] == [{
        "name": smoke.objectstore_name,
        "namespace": smoke.objectstore_namespace,
    }]
