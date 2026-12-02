def test_bucket_class_selects_object_store(bucket_class, smoke):
    parameters = bucket_class["spec"]["parameters"]
    assert parameters["objectStore"] == smoke.objectstore_ref
    assert parameters["allowedNamespaces"] == smoke.allowed_namespaces_json
