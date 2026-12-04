def test_bucket_access_is_ready_and_has_secret(bucket_access, target_namespace, core_v1):
    """BucketAccess must become ready and publish a complete mounted Secret contract."""
    assert bucket_access["status"]["readyToUse"] is True
    secret = core_v1.read_namespaced_secret(bucket_access["_access_secret_name"], target_namespace)
    required = {
        "AWS_ACCESS_KEY_ID",
        "AWS_SECRET_ACCESS_KEY",
        "AWS_ENDPOINT_URL",
        "AWS_DEFAULT_REGION",
        "BUCKET_NAME",
    }
    assert required.issubset(secret.data or {})
    assert all(secret.data[key] for key in required)
