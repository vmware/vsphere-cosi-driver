from smoke.support.k8s import condition_true


def test_bucket_access_is_provisioned_and_has_secret(bucket_access, target_namespace, core_v1):
    """BucketAccess must be Provisioned and publish a complete mounted Secret contract."""
    assert condition_true(bucket_access.resource["status"], "Provisioned")
    secret = core_v1.read_namespaced_secret(bucket_access.secret_name, target_namespace)
    required = {
        "AWS_ACCESS_KEY_ID",
        "AWS_SECRET_ACCESS_KEY",
        "AWS_ENDPOINT_URL",
        "AWS_DEFAULT_REGION",
        "BUCKET_NAME",
    }
    assert required.issubset(secret.data or {})
    assert all(secret.data[key] for key in required)
