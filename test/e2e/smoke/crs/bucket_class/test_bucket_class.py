def test_bucket_class_selects_object_store(bucket_class, smoke, objectstore_access_policy):
    """BucketClass must select the configured driver and ObjectStore only."""
    parameters = bucket_class["spec"]["parameters"]
    assert bucket_class["spec"]["driverName"] == "cosi.vsphere.vmware.com"
    assert bucket_class["spec"]["deletionPolicy"] == "Delete"
    assert parameters["objectStore"] == smoke.objectstore_ref
    assert "allowedNamespaces" not in parameters
