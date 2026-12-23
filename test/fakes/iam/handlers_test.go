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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

// unknownKeyID is a key ID that no test creates. It is not shaped like a real AWS key ID,
// so secret scanners do not flag it.
const unknownKeyID = "TESTKEYIDNOTREAL0001"

// TestMissingUserIsNoSuchEntityForUserActions checks the user lookup that every action
// taking a user name performs first.
func TestMissingUserIsNoSuchEntityForUserActions(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	const ghost = "ghost"

	calls := map[string]func() error{
		"PutUserPolicy": func() error {
			_, err := client.PutUserPolicy(ctx, &iam.PutUserPolicyInput{
				UserName: aws.String(ghost), PolicyName: aws.String("p"), PolicyDocument: aws.String(sampleDoc)})
			return err
		},
		"GetUserPolicy": func() error {
			_, err := client.GetUserPolicy(ctx, &iam.GetUserPolicyInput{
				UserName: aws.String(ghost), PolicyName: aws.String("p")})
			return err
		},
		"DeleteUserPolicy": func() error {
			_, err := client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{
				UserName: aws.String(ghost), PolicyName: aws.String("p")})
			return err
		},
		"ListUserPolicies": func() error {
			_, err := client.ListUserPolicies(ctx, &iam.ListUserPoliciesInput{UserName: aws.String(ghost)})
			return err
		},
		"CreateAccessKey": func() error {
			_, err := client.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String(ghost)})
			return err
		},
		"ListAccessKeys": func() error {
			_, err := client.ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String(ghost)})
			return err
		},
		"UpdateAccessKey": func() error {
			_, err := client.UpdateAccessKey(ctx, &iam.UpdateAccessKeyInput{
				UserName: aws.String(ghost), AccessKeyId: aws.String(unknownKeyID), Status: "Active"})
			return err
		},
		"DeleteAccessKey": func() error {
			_, err := client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
				UserName: aws.String(ghost), AccessKeyId: aws.String(unknownKeyID)})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			wantAPIError(t, call(), "NoSuchEntity", http.StatusNotFound)
		})
	}
}

// TestInvalidNamesAreValidationErrors checks the name rules that actions apply before
// they look anything up.
func TestInvalidNamesAreValidationErrors(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	const bad = "bad name" // a space is not allowed in a user or policy name

	calls := map[string]func() error{
		"GetUser": func() error {
			_, err := client.GetUser(ctx, &iam.GetUserInput{UserName: aws.String(bad)})
			return err
		},
		"CreateAccessKey": func() error {
			_, err := client.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String(bad)})
			return err
		},
		"PutUserPolicy": func() error {
			_, err := client.PutUserPolicy(ctx, &iam.PutUserPolicyInput{
				UserName: aws.String("alice"), PolicyName: aws.String(bad), PolicyDocument: aws.String(sampleDoc)})
			return err
		},
		"GetUserPolicy": func() error {
			_, err := client.GetUserPolicy(ctx, &iam.GetUserPolicyInput{
				UserName: aws.String("alice"), PolicyName: aws.String(bad)})
			return err
		},
		"DeleteUserPolicy": func() error {
			_, err := client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{
				UserName: aws.String("alice"), PolicyName: aws.String(bad)})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			wantAPIError(t, call(), "ValidationError", http.StatusBadRequest)
		})
	}
}

// TestMissingPolicyAndKeyAreNoSuchEntity checks lookups that fail once the user exists.
func TestMissingPolicyAndKeyAreNoSuchEntity(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")

	_, err := client.GetUserPolicy(ctx, &iam.GetUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("absent")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)

	_, err = client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("absent")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)

	_, err = client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: aws.String(unknownKeyID)})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
}

// TestKeysCannotBeChangedThroughAnotherUser checks that one user's key is reported as
// missing to another user, as IAM does, and is left untouched.
func TestKeysCannotBeChangedThroughAnotherUser(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustCreateUser(t, client, "bob")
	bobKey := mustCreateKey(t, client, "bob")

	_, err := client.UpdateAccessKey(ctx, &iam.UpdateAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: bobKey.AccessKeyId, Status: "Inactive"})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)

	_, err = client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: bobKey.AccessKeyId})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)

	if status, ok := srv.AccessKeyStatus(aws.ToString(bobKey.AccessKeyId)); !ok || status != "Active" {
		t.Fatalf("bob's key: status=%q exists=%v, want Active and still present", status, ok)
	}
}

// TestUpdateAccessKeyRejectsUnknownStatus checks the Active and Inactive enum.
func TestUpdateAccessKeyRejectsUnknownStatus(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	key := mustCreateKey(t, client, "alice")

	_, err := client.UpdateAccessKey(ctx, &iam.UpdateAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: key.AccessKeyId, Status: "Disabled"})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
	if status, _ := srv.AccessKeyStatus(aws.ToString(key.AccessKeyId)); status != "Active" {
		t.Fatalf("status = %q after a rejected update, want Active", status)
	}
}

// TestPagingLimitsOnKeysAndPolicies checks the MaxItems range on the two lists the
// user-list test does not reach.
func TestPagingLimitsOnKeysAndPolicies(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")

	_, err := client.ListAccessKeys(ctx, &iam.ListAccessKeysInput{
		UserName: aws.String("alice"), MaxItems: aws.Int32(0)})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)

	_, err = client.ListUserPolicies(ctx, &iam.ListUserPoliciesInput{
		UserName: aws.String("alice"), MaxItems: aws.Int32(0)})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
}

// TestFaultWithZeroTimesFailsOnce checks that a fault with no count applies to one
// request. The raw request bypasses the SDK's retries, which would hide the failure.
func TestFaultWithZeroTimesFailsOnce(t *testing.T) {
	srv := iamfake.New(t)
	srv.InjectFault(iamfake.Fault{Action: "ListUsers", Code: "ServiceUnavailable"})

	status, body := postForm(t, srv, url.Values{"Action": {"ListUsers"}}, nil)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "<Code>ServiceUnavailable</Code>") {
		t.Fatalf("first request: status=%d body=%s", status, body)
	}
	status, body = postForm(t, srv, url.Values{"Action": {"ListUsers"}}, nil)
	if status != http.StatusOK {
		t.Fatalf("second request: status=%d body=%s, want 200", status, body)
	}
}

// TestFaultOnlyMatchesItsAction checks that a fault for one action leaves the others
// alone.
func TestFaultOnlyMatchesItsAction(t *testing.T) {
	srv := iamfake.New(t)
	srv.InjectFault(iamfake.Fault{Action: "GetUser", Code: "ServiceFailure", Times: iamfake.Forever})

	status, body := postForm(t, srv, url.Values{"Action": {"ListUsers"}}, nil)
	if status != http.StatusOK {
		t.Fatalf("ListUsers: status=%d body=%s, want 200", status, body)
	}
	status, body = postForm(t, srv, url.Values{"Action": {"GetUser"}, "UserName": {"alice"}}, nil)
	if status != http.StatusInternalServerError || !strings.Contains(body, "<Type>Receiver</Type>") {
		t.Fatalf("GetUser: status=%d body=%s, want 500 with a Receiver fault", status, body)
	}
}

// TestWithAccountIDSetsARNs checks that the account ID appears in the ARNs IAM returns.
func TestWithAccountIDSetsARNs(t *testing.T) {
	ctx := context.Background()
	srv := iamfake.New(t, iamfake.WithAccountID("123456789012"))
	client := srv.SDKClient("unused", "unused")
	out, err := client.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("alice")})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := aws.ToString(out.User.Arn), "arn:aws:iam::123456789012:user/alice"; got != want {
		t.Fatalf("Arn = %q, want %q", got, want)
	}
}

// TestPolicyOfMissingUserIsAbsent checks the introspection helper for a user that does
// not exist.
func TestPolicyOfMissingUserIsAbsent(t *testing.T) {
	srv := iamfake.New(t)
	if doc, ok := srv.Policy("ghost", "p"); ok || doc != "" {
		t.Fatalf("Policy(ghost, p) = %q, %v; want empty and false", doc, ok)
	}
}

// fatalCapture records a Fatal call and stops the caller the way testing.T does, by
// panicking with a sentinel, so a test can observe New's failure path.
type fatalCapture struct {
	testing.TB
	msg string
}

var errFatalCaptured = errors.New("fatal captured")

func (f *fatalCapture) Fatal(args ...any) {
	f.msg = fmt.Sprint(args...)
	panic(errFatalCaptured)
}

// TestNewRejectsHalfOfAnAdminCredential checks that the server refuses a key without its
// secret and a secret without its key.
func TestNewRejectsHalfOfAnAdminCredential(t *testing.T) {
	for _, opt := range []iamfake.Option{
		iamfake.WithAdminCredentials(adminKeyID, ""),
		iamfake.WithAdminCredentials("", adminSecret),
	} {
		fake := &fatalCapture{TB: t}
		func() {
			defer func() {
				if r := recover(); r != errFatalCaptured {
					t.Fatalf("New did not fail; recovered %v", r)
				}
			}()
			iamfake.New(fake, opt)
		}()
		if !strings.Contains(fake.msg, "needs both") {
			t.Fatalf("New failed with %q, want the credential-pair message", fake.msg)
		}
	}
}

// TestMalformedBodyIsInvalidInput checks a form body that cannot be parsed.
func TestMalformedBodyIsInvalidInput(t *testing.T) {
	srv := iamfake.New(t)
	resp, err := srv.HTTPClient().Post(srv.URL(), "application/x-www-form-urlencoded",
		strings.NewReader("Action=%zz"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "<Code>InvalidInput</Code>") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
}

// failingReader stands in for a request body whose connection breaks mid-read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

// TestUnreadableBodyIsInvalidInput calls the handler directly, because a broken body
// cannot be sent over a real connection.
func TestUnreadableBodyIsInvalidInput(t *testing.T) {
	srv := iamfake.New(t)
	req := httptest.NewRequest(http.MethodPost, "/", failingReader{})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "<Code>InvalidInput</Code>") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
