def test_bucket_access_is_ready_and_has_secret(bucket_access, target_namespace, core_v1):
    assert bucket_access["status"]["readyToUse"] is True
    secret = core_v1.read_namespaced_secret(bucket_access["_access_secret_name"], target_namespace)
    assert secret.data
