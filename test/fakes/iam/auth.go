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

package iamfake

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	sigv4Algorithm = "AWS4-HMAC-SHA256"
	amzDateLayout  = "20060102T150405Z"
	maxClockSkew   = 15 * time.Minute
)

// authenticate checks an AWS Signature Version 4 signature when the server has an
// admin credential. The fake recomputes the signature from the request, so a client
// that signs with the wrong secret, or with a key the server does not know, is
// rejected. It does not check per-action permissions.
func (s *Server) authenticate(r *http.Request, body []byte) *apiError {
	if s.adminKeyID == "" {
		return nil
	}
	header := r.Header.Get("Authorization")
	if header == "" {
		return errf("MissingAuthenticationToken", "Missing Authentication Token")
	}
	if !strings.HasPrefix(header, sigv4Algorithm+" ") {
		return errf("IncompleteSignature", "Authorization header requires the %s algorithm.", sigv4Algorithm)
	}
	fields := parseAuthFields(strings.TrimPrefix(header, sigv4Algorithm+" "))
	credential := strings.Split(fields["Credential"], "/")
	signedHeaders, signature := fields["SignedHeaders"], fields["Signature"]
	if len(credential) != 5 || credential[4] != "aws4_request" || signedHeaders == "" || signature == "" {
		return errf("IncompleteSignature", "Authorization header is malformed.")
	}
	if credential[0] != s.adminKeyID {
		return errf("InvalidClientTokenId", "The security token included in the request is invalid.")
	}

	amzDate := r.Header.Get("X-Amz-Date")
	signedAt, err := time.Parse(amzDateLayout, amzDate)
	if err != nil {
		return errf("IncompleteSignature", "X-Amz-Date must be in ISO 8601 basic format.")
	}
	if skew := s.clock().Sub(signedAt); skew > maxClockSkew || skew < -maxClockSkew {
		return errf("RequestTimeTooSkewed",
			"The difference between the request time and the current time is too large.")
	}

	stringToSign := strings.Join([]string{
		sigv4Algorithm,
		amzDate,
		strings.Join(credential[1:], "/"),
		sha256Hex([]byte(canonicalRequest(r, body, signedHeaders))),
	}, "\n")
	key := signingKey(s.adminSecret, credential[1], credential[2], credential[3])
	expected := hex.EncodeToString(hmacSHA256(key, stringToSign))
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return errf("SignatureDoesNotMatch",
			"The request signature we calculated does not match the signature you provided. Check your AWS Secret Access Key and signing method.")
	}
	return nil
}

// parseAuthFields splits "Credential=..., SignedHeaders=..., Signature=..." into its
// parts.
func parseAuthFields(s string) map[string]string {
	fields := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if key, value, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			fields[key] = value
		}
	}
	return fields
}

// canonicalRequest builds the SigV4 canonical request for the signed headers.
func canonicalRequest(r *http.Request, body []byte, signedHeaders string) string {
	var b strings.Builder
	b.WriteString(r.Method + "\n")
	b.WriteString(canonicalURI(r.URL) + "\n")
	b.WriteString(canonicalQuery(r.URL.RawQuery) + "\n")
	for _, name := range strings.Split(signedHeaders, ";") {
		b.WriteString(name + ":" + canonicalHeaderValue(r, name) + "\n")
	}
	b.WriteString("\n")
	b.WriteString(signedHeaders + "\n")
	b.WriteString(payloadHash(r, body))
	return b.String()
}

func canonicalURI(u *url.URL) string {
	if p := u.EscapedPath(); p != "" {
		return p
	}
	return "/"
}

func canonicalQuery(raw string) string {
	if raw == "" {
		return ""
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pairs []string
	for _, k := range keys {
		vs := append([]string(nil), values[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			pairs = append(pairs, awsEscape(k)+"="+awsEscape(v))
		}
	}
	return strings.Join(pairs, "&")
}

// awsEscape encodes a query component the way SigV4 requires: space as %20, and
// everything outside the unreserved set escaped.
func awsEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// canonicalHeaderValue returns a signed header's value with surrounding and repeated
// whitespace collapsed, as SigV4 requires.
func canonicalHeaderValue(r *http.Request, name string) string {
	if name == "host" {
		return strings.Join(strings.Fields(r.Host), " ")
	}
	return strings.Join(strings.Fields(strings.Join(r.Header.Values(name), ",")), " ")
}

// payloadHash returns the payload hash to check the signature against. A request that carries
// X-Amz-Content-Sha256 is trusted, so a body changed after signing is not caught in that case.
// Real AWS checks the body against the signed hash; this fake does not re-hash it.
func payloadHash(r *http.Request, body []byte) string {
	if h := r.Header.Get("X-Amz-Content-Sha256"); h != "" {
		return h
	}
	return sha256Hex(body)
}

func signingKey(secret, date, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), date)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
