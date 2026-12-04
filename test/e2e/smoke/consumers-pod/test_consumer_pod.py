def test_consumer_pod_can_use_mounted_access_secret(consumer_pod):
    """A consumer pod must authenticate with the mounted Secret and reach Ready."""
    assert consumer_pod.status.container_statuses[0].ready is True
