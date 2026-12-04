def test_service_secret_has_driver_contract(core_v1, smoke, service_secret):
    secret = core_v1.read_namespaced_secret(service_secret, smoke.system_namespace)
    assert {"akey", "secret", "iamEndpoint", "s3Endpoint"}.issubset(secret.data or {})
