def test_bucket_claim_is_ready(bucket_claim):
    assert bucket_claim["status"]["readyToUse"] is True
    assert bucket_claim["status"]["boundBucketName"]
