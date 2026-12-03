def test_consumer_pod_can_use_mounted_access_secret(consumer_pod):
    assert consumer_pod.status.container_statuses[0].ready is True
