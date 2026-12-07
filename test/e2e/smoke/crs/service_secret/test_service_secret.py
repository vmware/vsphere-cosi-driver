def test_service_secret_has_driver_contract(core_v1, smoke, service_secret):
    """The service Secret must expose every credential field consumed by the driver."""
    secret = core_v1.read_namespaced_secret(service_secret, smoke.system_namespace)
    required = {"akey", "secret", "iamEndpoint", "s3Endpoint"}
    assert required.issubset(secret.data or {})
    assert all(secret.data[key] for key in required)
