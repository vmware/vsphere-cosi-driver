def test_bucket_class_selects_object_store(bucket_class, smoke, objectstore_access_policy):
    parameters = bucket_class["spec"]["parameters"]
    assert parameters["objectStore"] == smoke.objectstore_ref
    assert "allowedNamespaces" not in parameters
