def test_bucket_access_class_selects_key_and_object_store(bucket_access_class, smoke):
    spec = bucket_access_class["spec"]
    assert spec["authenticationType"] == "Key"
    assert spec["parameters"]["objectStore"] == smoke.objectstore_ref
