/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package iamfake_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

// signRequest builds a form-encoded IAM request for target and signs it with the SDK's
// own SigV4 signer, so the fake's verification is checked against an independent
// implementation of the signing rules. An empty payloadHash means the SHA-256 of the
// body. Headers are set before signing, so they are part of the signature.
func signRequest(t *testing.T, target string, form url.Values, secret string, signedAt time.Time,
	payloadHash string, headers http.Header) *http.Request {
	t.Helper()
	body := form.Encode()
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	for name, values := range headers {
		req.Header[name] = values
	}
	if payloadHash == "" {
		sum := sha256.Sum256([]byte(body))
		payloadHash = hex.EncodeToString(sum[:])
	}
	creds := aws.Credentials{AccessKeyID: adminKeyID, SecretAccessKey: secret}
	if err := v4.NewSigner().SignHTTP(context.Background(), creds, req, payloadHash,
		"iam", "us-east-1", signedAt); err != nil {
		t.Fatal(err)
	}
	return req
}

// send issues req with the test server's client and returns the status and body.
func send(t *testing.T, srv *iamfake.Server, req *http.Request) (int, string) {
	t.Helper()
	resp, err := srv.HTTPClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func listUsersForm() url.Values { return url.Values{"Action": {"ListUsers"}} }

// TestSignedRequestsVerify checks signatures over the parts of a request that the
// signer covers: the query string, repeated headers and the payload hash header.
func TestSignedRequestsVerify(t *testing.T) {
	srv := iamfake.New(t, iamfake.WithAdminCredentials(adminKeyID, adminSecret))
	now := time.Now().UTC()

	t.Run("query string with repeated and escaped values", func(t *testing.T) {
		req := signRequest(t, srv.URL()+"/?b=2&a=1&a=0&c=x%20y+z", listUsersForm(), adminSecret, now, "", nil)
		if status, body := send(t, srv, req); status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})

	t.Run("repeated header values", func(t *testing.T) {
		headers := http.Header{"X-Multi": {"one", "two"}}
		req := signRequest(t, srv.URL()+"/", listUsersForm(), adminSecret, now, "", headers)
		if status, body := send(t, srv, req); status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})

	t.Run("payload hash header is the hash that was signed", func(t *testing.T) {
		headers := http.Header{"X-Amz-Content-Sha256": {"UNSIGNED-PAYLOAD"}}
		req := signRequest(t, srv.URL()+"/", listUsersForm(), adminSecret, now, "UNSIGNED-PAYLOAD", headers)
		if status, body := send(t, srv, req); status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})

	t.Run("payload hash header that differs from the signed hash fails", func(t *testing.T) {
		headers := http.Header{"X-Amz-Content-Sha256": {"UNSIGNED-PAYLOAD"}}
		req := signRequest(t, srv.URL()+"/", listUsersForm(), adminSecret, now, "", headers)
		status, body := send(t, srv, req)
		if status != http.StatusForbidden || !strings.Contains(body, "<Code>SignatureDoesNotMatch</Code>") {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})

	t.Run("query string changed after signing fails", func(t *testing.T) {
		// The signer rewrites the query it signs into canonical form, so an unparseable
		// query cannot be sent signed. Replacing the query after signing must fail.
		req := signRequest(t, srv.URL()+"/", listUsersForm(), adminSecret, now, "", nil)
		req.URL.RawQuery = "bad=%zz"
		status, body := send(t, srv, req)
		if status != http.StatusForbidden || !strings.Contains(body, "<Code>SignatureDoesNotMatch</Code>") {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})
}

// TestMalformedAuthorizationIsIncompleteSignature checks each way an Authorization
// header or date can be malformed. Each request is signed correctly first and then
// damaged.
func TestMalformedAuthorizationIsIncompleteSignature(t *testing.T) {
	srv := iamfake.New(t, iamfake.WithAdminCredentials(adminKeyID, adminSecret))
	now := time.Now().UTC()

	damage := map[string]func(*http.Request){
		"unknown scheme": func(r *http.Request) {
			r.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
		},
		"scope not ending in aws4_request": func(r *http.Request) {
			r.Header.Set("Authorization",
				strings.Replace(r.Header.Get("Authorization"), "/aws4_request", "/aws4_other", 1))
		},
		"credential without a scope": func(r *http.Request) {
			r.Header.Set("Authorization",
				"AWS4-HMAC-SHA256 Credential="+adminKeyID+", SignedHeaders=host, Signature=00")
		},
		"no signature": func(r *http.Request) {
			r.Header.Set("Authorization",
				"AWS4-HMAC-SHA256 Credential="+adminKeyID+"/20261222/us-east-1/iam/aws4_request, SignedHeaders=host")
		},
		"date not in ISO 8601 basic format": func(r *http.Request) {
			r.Header.Set("X-Amz-Date", "2026-12-22")
		},
	}
	for name, mutate := range damage {
		t.Run(name, func(t *testing.T) {
			req := signRequest(t, srv.URL()+"/", listUsersForm(), adminSecret, now, "", nil)
			mutate(req)
			status, body := send(t, srv, req)
			if status != http.StatusForbidden || !strings.Contains(body, "<Code>IncompleteSignature</Code>") {
				t.Fatalf("status=%d body=%s", status, body)
			}
		})
	}
}

// TestRequestTimestampedAfterServerClockIsSkewed covers a request dated more than the
// allowed skew ahead of the server clock. The opposite case has its own test.
func TestRequestTimestampedAfterServerClockIsSkewed(t *testing.T) {
	srv := iamfake.New(t,
		iamfake.WithAdminCredentials(adminKeyID, adminSecret),
		iamfake.WithClock(func() time.Time { return time.Now().Add(-time.Hour) }))
	req := signRequest(t, srv.URL()+"/", listUsersForm(), adminSecret, time.Now().UTC(), "", nil)
	status, body := send(t, srv, req)
	if status != http.StatusForbidden || !strings.Contains(body, "<Code>RequestTimeTooSkewed</Code>") {
		t.Fatalf("status=%d body=%s", status, body)
	}
}
