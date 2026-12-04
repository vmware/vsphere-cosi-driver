def test_bucket_claim_is_ready(bucket_claim):
    """BucketClaim reconciliation must produce a ready claim and bound bucket."""
    assert bucket_claim["status"]["readyToUse"] is True
    assert bucket_claim["status"]["boundBucketName"]
