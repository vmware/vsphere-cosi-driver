def test_bucket_access_class_selects_key_and_object_store(bucket_access_class, smoke):
    """BucketAccessClass must request Key credentials for the selected ObjectStore."""
    spec = bucket_access_class["spec"]
    assert spec["authenticationType"] == "Key"
    assert spec["driverName"] == smoke.driver_name
    assert spec["parameters"]["objectStore"] == smoke.objectstore_ref
