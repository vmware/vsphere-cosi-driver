"""Named accessModes used across the scenarios, so a test reads as what it grants."""

DATA_RW = {"objectData": "ReadWrite"}
DATA_RO = {"objectData": "ReadOnly"}
DATA_WO = {"objectData": "WriteOnly"}
ALL_RW = {"objectData": "ReadWrite", "objectMetadata": "ReadWrite", "bucketMetadata": "ReadWrite"}
ALL_RO = {"objectData": "ReadOnly", "objectMetadata": "ReadOnly", "bucketMetadata": "ReadOnly"}
