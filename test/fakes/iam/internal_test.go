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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
)

func TestAPIErrorFormatsCodeAndMessage(t *testing.T) {
	e := &apiError{Status: http.StatusNotFound, Code: "NoSuchEntity", Message: "gone"}
	if got, want := e.Error(), "NoSuchEntity: gone"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}

func TestErrfUsesBadRequestForUnknownCodes(t *testing.T) {
	e := errf("NotInTheTable", "value %d", 7)
	if e.Status != http.StatusBadRequest || e.Code != "NotInTheTable" || e.Message != "value 7" {
		t.Fatalf("errf = %+v, want status 400, the code, and the formatted message", *e)
	}
}

func TestWriteErrorTypesServerFaultsAsReceiver(t *testing.T) {
	cases := []struct{ code, kind string }{
		{"NoSuchEntity", "Sender"},
		{"ServiceFailure", "Receiver"},
		{"ServiceUnavailable", "Receiver"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		writeError(rec, "req-1", errf(tc.code, "m"))
		if want := "<Type>" + tc.kind + "</Type>"; !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: body %q lacks %s", tc.code, rec.Body.String(), want)
		}
	}
}

// TestWriteXMLReportsMarshalFailure covers a branch no action reaches, since the response
// types always marshal. Only a value XML cannot encode exercises it.
func TestWriteXMLReportsMarshalFailure(t *testing.T) {
	rec := httptest.NewRecorder()
	writeXML(rec, http.StatusOK, make(chan int))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func TestCanonicalURIDefaultsToSlash(t *testing.T) {
	if got := canonicalURI(&url.URL{}); got != "/" {
		t.Fatalf("empty path = %q, want /", got)
	}
	if got := canonicalURI(&url.URL{Path: "/a b"}); got != "/a%20b" {
		t.Fatalf("escaped path = %q, want /a%%20b", got)
	}
}

func TestCanonicalQueryIsSortedAndEscaped(t *testing.T) {
	cases := map[string]string{
		"":              "",
		"b=2&a=x+y&a=1": "a=1&a=x%20y&b=2",
		"bad=%zz":       "bad=%zz", // a query that does not parse is passed through unchanged
	}
	for raw, want := range cases {
		if got := canonicalQuery(raw); got != want {
			t.Errorf("canonicalQuery(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestAWSEscapeEncodesSpaceAsPercent20(t *testing.T) {
	if got, want := awsEscape("a b+c~"), "a%20b%2Bc~"; got != want {
		t.Fatalf("awsEscape = %q, want %q", got, want)
	}
}

// TestAccessKeyIDCollisionIsRetried makes the key generator repeat an ID. The second key
// must take the next ID from the generator and must not overwrite the first key.
func TestAccessKeyIDCollisionIsRetried(t *testing.T) {
	ctx := context.Background()
	srv := New(t)
	ids := []string{
		"TESTKEYFIRSTFORTESTS1",
		"TESTKEYFIRSTFORTESTS1",
		"TESTKEYSECONDFORTEST2",
	}
	srv.newKeyID = func() string {
		id := ids[0]
		ids = ids[1:]
		return id
	}
	client := srv.SDKClient("unused", "unused")
	if _, err := client.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
	first, err := client.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String("alice")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String("alice")})
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(first.AccessKey.AccessKeyId); got != "TESTKEYFIRSTFORTESTS1" {
		t.Fatalf("first key = %q, want the first generated ID", got)
	}
	if got := aws.ToString(second.AccessKey.AccessKeyId); got != "TESTKEYSECONDFORTEST2" {
		t.Fatalf("second key = %q, want the ID after the collision", got)
	}
	if n := len(srv.AccessKeyIDs("alice")); n != 2 {
		t.Fatalf("alice has %d keys, want 2", n)
	}
}
