"""In-pod S3 workload that probes what each BucketAccess key may do.

Copied once into a long-lived runner pod (python image, standard library only) and started with
`kubectl exec` for every probe. The caller writes a JSON payload file,
{"creds": {<label>: {AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_ENDPOINT_URL, BUCKET_NAME?}},
"spec": ...}, and passes its path as <payload>. For each combination the probe seeds state with the
all-ReadWrite key (ID "XXX"), runs every operation with the combination's own key, and
records the HTTP status. The pytest side judges the result: 403 means denied, anything
else means the request was authorized (a missing key is 404, a missing tag set is 404,
and so on, which still proves the policy let the call through).

Modes (argv[1]):
  matrix <payload> <other-bucket>  probe every combination (see above)
  exec <payload>                   run the requests in spec (JSON list) and report each status
  lifecycle <payload>              end-to-end object workflow from spec (multipart, copy, tags, presign)
  empty <payload>                  delete every object in spec["bucket"] using the credentials labelled "k"

Output: one line "RESULT <json>".
"""

import base64
import datetime
import hashlib
import hmac
import http.client
import json
import os
import re
import sys
import time
import urllib.parse

REGION = "us-east-1"
SEEDER = "XXX"
KEY = "probe-object"
TAGS = '<Tagging><TagSet><Tag><Key>k</Key><Value>v</Value></Tag></TagSet></Tagging>'
VERSIONING = '<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>'
POLICY = '{"Version":"2012-10-17","Statement":[]}'


def _h(key, msg):
    return hmac.new(key, msg.encode(), hashlib.sha256).digest()


def request(creds, method, path, query=(), body=b"", extra=None, service="s3"):
    """One SigV4 request, path style. Returns (status, response body)."""
    status, _, text = request_full(creds, method, path, query, body, extra, service)
    return status, text


def request_full(creds, method, path, query=(), body=b"", extra=None, service="s3"):
    """Like request(), also returning the response headers (lower-cased keys)."""
    access, secret, endpoint = creds
    parsed = urllib.parse.urlsplit(endpoint)
    now = datetime.datetime.now(datetime.timezone.utc)
    amz, date = now.strftime("%Y%m%dT%H%M%SZ"), now.strftime("%Y%m%d")
    payload_hash = hashlib.sha256(body).hexdigest()
    headers = {"host": parsed.netloc, "x-amz-content-sha256": payload_hash, "x-amz-date": amz}
    headers.update(extra or {})
    cquery = "&".join(
        f"{urllib.parse.quote(k, safe='-_.~')}={urllib.parse.quote(v, safe='-_.~')}"
        for k, v in sorted(query)
    )
    signed = ";".join(sorted(headers))
    canonical = "\n".join([
        method, urllib.parse.quote(path, safe="/-_.~"), cquery,
        "".join(f"{k}:{headers[k]}\n" for k in sorted(headers)), signed, payload_hash,
    ])
    scope = f"{date}/{REGION}/{service}/aws4_request"
    to_sign = "\n".join(["AWS4-HMAC-SHA256", amz, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    key = _h(_h(_h(_h(("AWS4" + secret).encode(), date), REGION), service), "aws4_request")
    headers["authorization"] = (
        f"AWS4-HMAC-SHA256 Credential={access}/{scope}, SignedHeaders={signed}, "
        f"Signature={hmac.new(key, to_sign.encode(), hashlib.sha256).hexdigest()}"
    )
    conn = http.client.HTTPConnection(parsed.hostname, parsed.port or 80, timeout=30)
    try:
        conn.request(method, path + ("?" + cquery if cquery else ""), body=body or None, headers=headers)
        response = conn.getresponse()
        return (response.status, {k.lower(): v for k, v in response.getheaders()},
                response.read().decode("utf-8", "replace"))
    finally:
        conn.close()


def md5_header(body):
    return {"content-md5": base64.b64encode(hashlib.md5(body).digest()).decode()}


def load(path):
    """Read the payload file: ({label: (access key, secret key, endpoint, bucket)}, spec)."""
    with open(path, encoding="utf-8") as handle:
        payload = json.load(handle)
    creds = {label: (c["AWS_ACCESS_KEY_ID"], c["AWS_SECRET_ACCESS_KEY"], c["AWS_ENDPOINT_URL"],
                     c.get("BUCKET_NAME", ""))
             for label, c in sorted(payload["creds"].items())}
    return creds, payload.get("spec", {})


def upload_id(body):
    match = re.search(r"<UploadId>([^<]+)</UploadId>", body)
    return match.group(1) if match else ""


def seed(owner, bucket):
    """Reset the shared state every combination is probed against; returns an upload ID."""
    request(owner, "PUT", f"/{bucket}/{KEY}", body=b"seed")
    request(owner, "PUT", f"/{bucket}/{KEY}", [("tagging", "")], TAGS.encode(), md5_header(TAGS.encode()))
    request(owner, "PUT", f"/{bucket}", [("tagging", "")], TAGS.encode(), md5_header(TAGS.encode()))
    _, body = request(owner, "POST", f"/{bucket}/{KEY}", [("uploads", "")])
    return upload_id(body)


def probe(creds, bucket, other, upload):
    """Run every operation with one key. `other` is a second bucket the key must never reach."""
    ops = {}
    new_uploads = []

    def run(name, *args, **kwargs):
        status, body = request(creds, *args, **kwargs)
        ops[name] = status
        return body

    key = f"/{bucket}/{KEY}"
    run("HeadBucket", "HEAD", f"/{bucket}")
    run("ListObjectsV2", "GET", f"/{bucket}", [("list-type", "2")])
    run("GetObject", "GET", key)
    run("PutObject", "PUT", key, body=b"probe")
    run("UploadPart", "PUT", key, [("partNumber", "1"), ("uploadId", upload)], b"part")
    run("ListParts", "GET", key, [("uploadId", upload)])
    created = run("CreateMultipartUpload", "POST", key, [("uploads", "")])
    if upload_id(created):
        new_uploads.append(upload_id(created))
    run("GetObjectTagging", "GET", key, [("tagging", "")])
    run("PutObjectTagging", "PUT", key, [("tagging", "")], TAGS.encode(), md5_header(TAGS.encode()))
    run("GetBucketTagging", "GET", f"/{bucket}", [("tagging", "")])
    run("PutBucketTagging", "PUT", f"/{bucket}", [("tagging", "")], TAGS.encode(), md5_header(TAGS.encode()))
    # Destructive operations last, each after the state it needs is back in place.
    run("DeleteObjectTagging", "DELETE", key, [("tagging", "")])
    run("DeleteBucketTagging", "DELETE", f"/{bucket}", [("tagging", "")])
    run("DeleteObject", "DELETE", key)
    run("AbortMultipartUpload", "DELETE", key, [("uploadId", upload)])
    # Never granted.
    run("ListMultipartUploads", "GET", f"/{bucket}", [("uploads", "")])
    run("GetBucketLocation", "GET", f"/{bucket}", [("location", "")])
    run("GetBucketPolicy", "GET", f"/{bucket}", [("policy", "")])
    run("PutBucketPolicy", "PUT", f"/{bucket}", [("policy", "")], POLICY.encode(), md5_header(POLICY.encode()))
    run("GetBucketAcl", "GET", f"/{bucket}", [("acl", "")])
    run("PutBucketAcl", "PUT", f"/{bucket}", [("acl", "")], b"", {"x-amz-acl": "public-read"})
    run("PutBucketVersioning", "PUT", f"/{bucket}", [("versioning", "")], VERSIONING.encode(), md5_header(VERSIONING.encode()))
    run("ListAllMyBuckets", "GET", "/")
    # Another bucket in the same account.
    run("OtherBucketHead", "HEAD", f"/{other}")
    run("OtherBucketList", "GET", f"/{other}", [("list-type", "2")])
    run("OtherBucketGet", "GET", f"/{other}/{KEY}")
    run("OtherBucketPut", "PUT", f"/{other}/{KEY}", body=b"probe")
    # DeleteBucket last: it must be refused for every key.
    run("DeleteBucket", "DELETE", f"/{bucket}")
    return ops, new_uploads


def presign(creds, method, path, expires=300):
    """A SigV4 query-string presigned URL path+query for `method path` (path style)."""
    access, secret, endpoint = creds
    parsed = urllib.parse.urlsplit(endpoint)
    now = datetime.datetime.now(datetime.timezone.utc)
    amz, date = now.strftime("%Y%m%dT%H%M%SZ"), now.strftime("%Y%m%d")
    scope = f"{date}/{REGION}/s3/aws4_request"
    params = {
        "X-Amz-Algorithm": "AWS4-HMAC-SHA256", "X-Amz-Credential": f"{access}/{scope}",
        "X-Amz-Date": amz, "X-Amz-Expires": str(expires), "X-Amz-SignedHeaders": "host",
    }
    cquery = "&".join(f"{urllib.parse.quote(k, safe='-_.~')}={urllib.parse.quote(v, safe='-_.~')}"
                      for k, v in sorted(params.items()))
    canonical = "\n".join([method, urllib.parse.quote(path, safe="/-_.~"), cquery,
                           f"host:{parsed.netloc}\n", "host", "UNSIGNED-PAYLOAD"])
    to_sign = "\n".join(["AWS4-HMAC-SHA256", amz, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    key = _h(_h(_h(_h(("AWS4" + secret).encode(), date), REGION), "s3"), "aws4_request")
    return f"{path}?{cquery}&X-Amz-Signature={hmac.new(key, to_sign.encode(), hashlib.sha256).hexdigest()}"


def unsigned_get_or_put(endpoint, method, target, body=b""):
    """Fetch a presigned URL with no Authorization header."""
    parsed = urllib.parse.urlsplit(endpoint)
    conn = http.client.HTTPConnection(parsed.hostname, parsed.port or 80, timeout=30)
    try:
        conn.request(method, target, body=body or None)
        response = conn.getresponse()
        return response.status, response.read()
    finally:
        conn.close()


def run_exec(creds, spec):
    """Run each request of the spec with the named credentials."""
    out = []
    for item in spec:
        if "sleep" in item:
            time.sleep(item["sleep"])
            continue
        who = creds[item["creds"]]
        body = item.get("body", "").encode()
        extra = dict(item.get("headers", {}))
        if item.get("service") == "iam":
            form = [("Action", item["action"]), ("Version", "2010-05-08")] + [tuple(p) for p in item.get("params", [])]
            body = urllib.parse.urlencode(form).encode()
            extra["content-type"] = "application/x-www-form-urlencoded"
            status, text = request(who[:3], "POST", "/", (), body, extra, service="iam")
        else:
            if item.get("md5"):
                extra.update(md5_header(body))
            status, text = request(who[:3], item["method"], item["path"], [tuple(q) for q in item.get("query", [])], body, extra)
        out.append({"id": item["id"], "status": status, "body": text[:item.get("body_limit", 600)]})
    return out


def run_empty(creds, spec):
    """Delete every object in a bucket (the driver never does). Returns {"deleted": n}."""
    who, bucket, deleted = creds["k"][:3], spec["bucket"], 0
    while True:
        status, text = request(who, "GET", f"/{bucket}", [("list-type", "2")])
        keys = re.findall(r"<Key>(.*?)</Key>", text)
        if status != 200 or not keys:
            return {"deleted": deleted, "last_status": status}
        for key in keys:
            request(who, "DELETE", f"/{bucket}/{key}")
            deleted += 1


def run_lifecycle(creds, spec):
    """Multipart, copy, tags and presigned URLs, end to end. Returns {step: detail}."""
    rw, ro = creds[spec["rw"]][:3], creds[spec["ro"]][:3]
    bucket = spec["bucket"]
    steps = {}
    big = b"a" * (5 * 1024 * 1024)
    tail = b"tail-part"
    prefix = "lifecycle"

    status, text = request(rw, "POST", f"/{bucket}/{prefix}/mp", [("uploads", "")])
    uid = upload_id(text)
    steps["create_multipart"] = status
    parts = []
    for number, data in ((1, big), (2, tail)):
        status, headers, _ = request_full(rw, "PUT", f"/{bucket}/{prefix}/mp",
                                          [("partNumber", str(number)), ("uploadId", uid)], data)
        steps[f"upload_part_{number}"] = status
        parts.append((number, headers.get("etag", "")))
    xml = "<CompleteMultipartUpload>" + "".join(
        f"<Part><PartNumber>{n}</PartNumber><ETag>{e}</ETag></Part>" for n, e in parts) + "</CompleteMultipartUpload>"
    steps["complete_multipart"], _ = request(rw, "POST", f"/{bucket}/{prefix}/mp", [("uploadId", uid)], xml.encode())
    status, _, _ = request_full(rw, "GET", f"/{bucket}/{prefix}/mp")
    steps["get_assembled"] = status
    conn_status, data = unsigned_get_or_put(rw[2], "GET", presign(rw, "GET", f"/{bucket}/{prefix}/mp"))
    steps["presigned_get_rw"] = conn_status
    steps["presigned_get_size_ok"] = len(data) == len(big) + len(tail)
    steps["presigned_get_ro"], _ = unsigned_get_or_put(ro[2], "GET", presign(ro, "GET", f"/{bucket}/{prefix}/mp"))
    steps["presigned_put_ro_denied"], _ = unsigned_get_or_put(
        ro[2], "PUT", presign(ro, "PUT", f"/{bucket}/{prefix}/ro-upload"), b"x")
    steps["copy_rw"], _ = request(rw, "PUT", f"/{bucket}/{prefix}/copy", extra={"x-amz-copy-source": f"/{bucket}/{prefix}/mp"})
    steps["copy_ro_denied"], _ = request(ro, "PUT", f"/{bucket}/{prefix}/ro-copy", extra={"x-amz-copy-source": f"/{bucket}/{prefix}/mp"})
    steps["complete_ro_denied"], _ = request(ro, "POST", f"/{bucket}/{prefix}/mp", [("uploadId", uid)], xml.encode())

    tags = '<Tagging><TagSet><Tag><Key>ключ</Key><Value>値-ünï</Value></Tag><Tag><Key>team</Key><Value>a b+c=d</Value></Tag></TagSet></Tagging>'
    steps["put_object_tags"], _ = request(rw, "PUT", f"/{bucket}/{prefix}/mp", [("tagging", "")], tags.encode(), md5_header(tags.encode()))
    _, text = request(rw, "GET", f"/{bucket}/{prefix}/mp", [("tagging", "")])
    steps["object_tags_roundtrip"] = all(t in text for t in ("ключ", "値-ünï", "a b+c=d"))
    # VBOSS bucket tags are stricter than object tags (it rejected '&' and, here, non-ASCII/'+'/'='
    # values with 400), so the bucket uses a plain value.
    btags = '<Tagging><TagSet><Tag><Key>team</Key><Value>a b-c</Value></Tag></TagSet></Tagging>'
    steps["put_bucket_tags"], _ = request(rw, "PUT", f"/{bucket}", [("tagging", "")], btags.encode(), md5_header(btags.encode()))
    _, text = request(rw, "GET", f"/{bucket}", [("tagging", "")])
    steps["bucket_tags_roundtrip"] = "a b-c" in text
    steps["ro_cannot_retag"], _ = request(ro, "PUT", f"/{bucket}/{prefix}/mp", [("tagging", "")], tags.encode(), md5_header(tags.encode()))

    for key in ("mp", "copy"):
        request(rw, "DELETE", f"/{bucket}/{prefix}/{key}")
    request(rw, "DELETE", f"/{bucket}", [("tagging", "")])
    return steps


def main(argv):
    mode, payload = argv[1], argv[2]
    creds, spec = load(payload)
    if mode == "exec":
        print("RESULT " + json.dumps(run_exec(creds, spec)))
        return 0
    if mode == "empty":
        print("RESULT " + json.dumps(run_empty(creds, spec)))
        return 0
    if mode == "lifecycle":
        print("RESULT " + json.dumps(run_lifecycle(creds, spec), sort_keys=True))
        return 0
    other_bucket = argv[3]
    owner = creds[SEEDER]
    bucket = owner[3]
    results = {}
    for combo, (access, secret, endpoint, _) in creds.items():
        upload = seed(owner[:3], bucket)
        ops, extra_uploads = probe((access, secret, endpoint), bucket, other_bucket, upload)
        for stale in [upload] + extra_uploads:
            if stale:
                request(owner[:3], "DELETE", f"/{bucket}/{KEY}", [("uploadId", stale)])
        results[combo] = ops
    # The driver never deletes objects, so leave the bucket empty for its deletion.
    request(owner[:3], "DELETE", f"/{bucket}/{KEY}")
    print("RESULT " + json.dumps(results, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
