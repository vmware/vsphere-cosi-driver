"""Unit tests for the access-matrix oracle and the in-pod S3 probe (no cluster)."""

import hashlib

import pytest

from smoke.bucketaccess.support import oracle as m
from smoke.bucketaccess.support import s3_probe


def test_there_are_64_combinations_and_ids_are_unique():
    combos = m.combinations()
    assert len(combos) == 64
    assert len({m.combo_id(*c) for c in combos}) == 64


def test_access_modes_omit_unset_categories():
    assert m.access_modes(m.READ, m.UNSET, m.READWRITE) == {"objectData": "ReadOnly", "bucketMetadata": "ReadWrite"}
    assert m.access_modes(m.UNSET, m.UNSET, m.UNSET) == {}


def test_unset_grants_nothing():
    assert m.expected_allowed(m.UNSET, m.UNSET, m.UNSET) == set()


def test_read_only_data_never_writes_and_write_only_data_never_reads():
    read = m.expected_allowed(m.READ, m.UNSET, m.UNSET)
    write = m.expected_allowed(m.WRITE, m.UNSET, m.UNSET)
    assert read == {"GetObject", "ListObjectsV2", "HeadBucket"}
    assert "GetObject" not in write and "HeadBucket" not in write and "ListObjectsV2" not in write
    assert {"PutObject", "CreateMultipartUpload", "UploadPart", "ListParts", "AbortMultipartUpload"} <= write
    assert "DeleteObject" not in write and "DeleteObject" not in read


def test_only_read_write_data_deletes_objects():
    for c in m.combinations():
        assert ("DeleteObject" in m.expected_allowed(*c)) == (c[0] == m.READWRITE)


def test_delete_bucket_tagging_follows_put_bucket_tagging():
    for c in m.combinations():
        allowed = m.expected_allowed(*c)
        assert ("DeleteBucketTagging" in allowed) == ("PutBucketTagging" in allowed)


def test_nothing_administrative_or_cross_bucket_is_ever_expected():
    forbidden = set(m.NEVER_ALLOWED_OPS) | set(m.OTHER_BUCKET_OPS)
    for c in m.combinations():
        assert not (m.expected_allowed(*c) & forbidden)
        assert forbidden <= m.expected_denied(*c)


def test_every_operation_is_either_grantable_or_never_allowed_and_listed_once():
    assert len(m.ALL_OPS) == len(set(m.ALL_OPS))
    for c in m.combinations():
        assert m.expected_allowed(*c) <= set(m.GRANTABLE_OPS)


def test_probe_signs_requests_like_sigv4(monkeypatch):
    captured = {}

    class Conn:
        def __init__(self, host, port, timeout):
            captured["host"], captured["port"] = host, port

        def request(self, method, target, body=None, headers=None):
            captured.update(method=method, target=target, headers=headers)

        def getresponse(self):
            return type("R", (), {"status": 403, "read": lambda self: b"denied", "getheaders": lambda self: [("ETag", "x")]})()

        def close(self):
            pass

    monkeypatch.setattr(s3_probe.http.client, "HTTPConnection", Conn)
    status, body = s3_probe.request(("AKIA", "secret", "http://10.0.0.1:8080"), "GET", "/b", [("tagging", "")])
    assert (status, body) == (403, "denied")
    assert captured["target"] == "/b?tagging="
    assert captured["headers"]["authorization"].startswith("AWS4-HMAC-SHA256 Credential=AKIA/")
    assert "x-amz-content-sha256" in captured["headers"]["authorization"]
    assert captured["headers"]["x-amz-content-sha256"] == hashlib.sha256(b"").hexdigest()


def test_probe_reports_every_operation_for_a_key(monkeypatch):
    seen = []
    monkeypatch.setattr(s3_probe, "request", lambda creds, method, path, *a, **k: (seen.append((method, path)) or (403, "")))
    ops, uploads = s3_probe.probe(("a", "b", "http://x"), "bucket", "other", "upload-1")
    assert set(ops) == set(m.ALL_OPS)
    assert uploads == []
    assert ("DELETE", "/bucket") in seen and seen[-1] == ("DELETE", "/bucket")  # DeleteBucket is last


def test_request_full_returns_lower_cased_headers(monkeypatch):
    class Conn:
        def __init__(self, *a, **k):
            pass

        def request(self, *a, **k):
            pass

        def getresponse(self):
            return type("R", (), {"status": 200, "read": lambda self: b"ok", "getheaders": lambda self: [("ETag", '"abc"')]})()

        def close(self):
            pass

    monkeypatch.setattr(s3_probe.http.client, "HTTPConnection", Conn)
    status, headers, body = s3_probe.request_full(("a", "b", "http://h:1"), "PUT", "/b/k")
    assert (status, headers["etag"], body) == (200, '"abc"', "ok")


def test_presign_has_no_authorization_header_and_signs_the_query():
    target = s3_probe.presign(("AKIA", "secret", "http://h:1"), "GET", "/b/k")
    assert target.startswith("/b/k?X-Amz-Algorithm=AWS4-HMAC-SHA256")
    assert "X-Amz-Signature=" in target and "X-Amz-SignedHeaders=host" in target


def test_exec_runs_iam_and_s3_requests(monkeypatch):
    calls = []

    def fake(creds, method, path, query=(), body=b"", extra=None, service="s3"):
        calls.append((service, method, path, body))
        return 200, "<ok/>"

    monkeypatch.setattr(s3_probe, "request", fake)
    out = s3_probe.run_exec(
        {"a": ("k", "s", "http://h", "b")},
        [{"id": "1", "creds": "a", "method": "GET", "path": "/b"},
         {"id": "2", "creds": "a", "service": "iam", "action": "GetUserPolicy", "params": [["UserName", "ba-x"]]}],
    )
    assert [o["status"] for o in out] == [200, 200]
    assert calls[0][0] == "s3" and calls[1][0] == "iam" and b"Action=GetUserPolicy" in calls[1][3]


def test_log_text_handles_bytes_and_bytes_repr():
    from smoke.bucketaccess.support.workload import log_text
    assert log_text("RESULT {}\n") == "RESULT {}\n"
    assert log_text(b"RESULT {}\n") == "RESULT {}\n"
    assert log_text("b'RESULT {\"a\": 1}\\n'") == 'RESULT {"a": 1}\n'


def test_readme_matrix_table_is_the_oracle_rendered():
    from pathlib import Path
    readme = (Path(__file__).parents[1] / "smoke" / "bucketaccess" / "README.md").read_text()
    start, end = readme.index("<!-- matrix:start -->"), readme.index("<!-- matrix:end -->")
    assert readme[start + len("<!-- matrix:start -->"):end].strip() == m.matrix_markdown()
