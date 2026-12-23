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
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

const (
	adminKeyID  = "ADMINKEYFORTESTS0001"
	adminSecret = "admin-secret-for-tests"

	sampleDoc = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*",` +
		`"Resource":["arn:aws:s3:::bucket","arn:aws:s3:::bucket/*"]}]}`
)

// authedServer starts a server that requires the admin credential and returns an SDK
// client signed with it.
func authedServer(t *testing.T, opts ...iamfake.Option) (*iamfake.Server, *iam.Client) {
	t.Helper()
	opts = append([]iamfake.Option{iamfake.WithAdminCredentials(adminKeyID, adminSecret)}, opts...)
	srv := iamfake.New(t, opts...)
	return srv, srv.SDKClient(adminKeyID, adminSecret)
}

func codeOf(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return ""
}

func statusOf(err error) int {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		return respErr.HTTPStatusCode()
	}
	return 0
}

// wantAPIError fails unless err carries the IAM error code and HTTP status.
func wantAPIError(t *testing.T, err error, code string, status int) {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want %s", code)
	}
	if got := codeOf(err); got != code {
		t.Fatalf("error code = %q, want %q (err: %v)", got, code, err)
	}
	if got := statusOf(err); got != status {
		t.Fatalf("HTTP status = %d, want %d (err: %v)", got, status, err)
	}
}

func mustCreateUser(t *testing.T, client *iam.Client, name string) {
	t.Helper()
	if _, err := client.CreateUser(context.Background(), &iam.CreateUserInput{UserName: aws.String(name)}); err != nil {
		t.Fatalf("CreateUser(%s): %v", name, err)
	}
}

func mustPutPolicy(t *testing.T, client *iam.Client, user, policy, doc string) {
	t.Helper()
	_, err := client.PutUserPolicy(context.Background(), &iam.PutUserPolicyInput{
		UserName:       aws.String(user),
		PolicyName:     aws.String(policy),
		PolicyDocument: aws.String(doc),
	})
	if err != nil {
		t.Fatalf("PutUserPolicy(%s, %s): %v", user, policy, err)
	}
}

func mustCreateKey(t *testing.T, client *iam.Client, user string) *iamtypes.AccessKey {
	t.Helper()
	out, err := client.CreateAccessKey(context.Background(), &iam.CreateAccessKeyInput{UserName: aws.String(user)})
	if err != nil {
		t.Fatalf("CreateAccessKey(%s): %v", user, err)
	}
	return out.AccessKey
}

// postForm sends a raw IAM request, bypassing the SDK, and returns the status and body.
func postForm(t *testing.T, srv *iamfake.Server, form url.Values, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL(), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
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

func TestCreateAndGetUser(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)

	created, err := client.CreateUser(ctx, &iam.CreateUserInput{
		UserName: aws.String("alice"),
		Path:     aws.String("/team/"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(created.User.Arn); got != "arn:aws:iam::000000000000:user/team/alice" {
		t.Fatalf("Arn = %q", got)
	}
	if id := aws.ToString(created.User.UserId); !strings.HasPrefix(id, "AIDA") || len(id) != 21 {
		t.Fatalf("UserId = %q, want AIDA plus 17 characters", id)
	}

	got, err := client.GetUser(ctx, &iam.GetUserInput{UserName: aws.String("alice")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(got.User.UserId) != aws.ToString(created.User.UserId) {
		t.Fatal("GetUser returned a different user ID than CreateUser")
	}
	if !srv.HasUser("alice") {
		t.Fatal("server does not report alice")
	}
}

func TestCreateUserRejectsDuplicates(t *testing.T) {
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")

	_, err := client.CreateUser(context.Background(), &iam.CreateUserInput{UserName: aws.String("alice")})
	wantAPIError(t, err, "EntityAlreadyExists", http.StatusConflict)

	var exists *iamtypes.EntityAlreadyExistsException
	if !errors.As(err, &exists) {
		t.Fatalf("SDK did not decode EntityAlreadyExistsException: %T", err)
	}
}

func TestNameAndPathValidation(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)

	for _, name := range []string{"", "has space", "semi;colon", strings.Repeat("a", 65)} {
		_, err := client.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String(name)})
		wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
	}
	_, err := client.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("bob"), Path: aws.String("team")})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
}

func TestGetUserMissingIsNoSuchEntity(t *testing.T) {
	srv, client := authedServer(t)

	_, err := client.GetUser(context.Background(), &iam.GetUserInput{UserName: aws.String("ghost")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)

	calls := srv.Calls()
	last := calls[len(calls)-1]
	if last.Action != "GetUser" || last.UserName != "ghost" || last.Status != http.StatusNotFound || last.ErrorCode != "NoSuchEntity" {
		t.Fatalf("last recorded call = %+v", last)
	}
}

// TestDeleteUserRefusesWhileKeysOrPoliciesRemain pins the rule the driver's revoke
// path depends on: keys and policies have to go before the user does.
func TestDeleteUserRefusesWhileKeysOrPoliciesRemain(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustPutPolicy(t, client, "alice", "access", sampleDoc)
	key := mustCreateKey(t, client, "alice")

	_, err := client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")})
	wantAPIError(t, err, "DeleteConflict", http.StatusConflict)
	if !strings.Contains(err.Error(), "access keys") {
		t.Fatalf("expected the access-key conflict first, got %v", err)
	}
	var conflict *iamtypes.DeleteConflictException
	if !errors.As(err, &conflict) {
		t.Fatalf("SDK did not decode DeleteConflictException: %T", err)
	}

	if _, err := client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: key.AccessKeyId,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")})
	wantAPIError(t, err, "DeleteConflict", http.StatusConflict)
	if !strings.Contains(err.Error(), "policies") {
		t.Fatalf("expected the policy conflict once keys are gone, got %v", err)
	}

	if _, err := client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("access"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatalf("DeleteUser after cleanup: %v", err)
	}
	if srv.HasUser("alice") {
		t.Fatal("alice still exists after DeleteUser")
	}

	_, err = client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
}

func TestInlinePolicyRoundTrip(t *testing.T) {
	ctx := context.Background()
	// No admin credential, so the raw request below does not need a signature.
	srv := iamfake.New(t)
	client := srv.SDKClient("unused", "unused")
	mustCreateUser(t, client, "alice")

	// The space and the plus sign are the characters a URL encoder most often gets wrong.
	doc := `{"Statement":[{"Resource":"a+b c"}]}`
	mustPutPolicy(t, client, "alice", "access", doc)

	out, err := client.GetUserPolicy(ctx, &iam.GetUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("access"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// The SDK does not decode the document. The driver does, with PathUnescape, so
	// the fake has to encode it exactly the way IAM does.
	decoded, err := url.PathUnescape(aws.ToString(out.PolicyDocument))
	if err != nil {
		t.Fatal(err)
	}
	if decoded != doc {
		t.Fatalf("decoded policy = %q, want %q", decoded, doc)
	}

	status, body := postForm(t, srv, url.Values{
		"Action": {"GetUserPolicy"}, "UserName": {"alice"}, "PolicyName": {"access"},
	}, nil)
	if status != http.StatusOK || !strings.Contains(body, "%7B%22Statement%22%3A") {
		t.Fatalf("raw GetUserPolicy status=%d, want URL-encoded document in %s", status, body)
	}

	if stored, ok := srv.Policy("alice", "access"); !ok || stored != doc {
		t.Fatalf("server stored %q (ok=%v), want the document as submitted", stored, ok)
	}
}

func TestInlinePolicyReplaceAndDelete(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustPutPolicy(t, client, "alice", "access", sampleDoc)

	replacement := `{"Statement":[{"Effect":"Deny","Action":"s3:*","Resource":"*"}]}`
	mustPutPolicy(t, client, "alice", "access", replacement)
	out, err := client.GetUserPolicy(ctx, &iam.GetUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("access"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := url.PathUnescape(aws.ToString(out.PolicyDocument)); got != replacement {
		t.Fatalf("policy after replace = %q", got)
	}

	if _, err := client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("access"),
	}); err != nil {
		t.Fatal(err)
	}
	_, err = client.GetUserPolicy(ctx, &iam.GetUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("access"),
	})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
	_, err = client.DeleteUserPolicy(ctx, &iam.DeleteUserPolicyInput{
		UserName: aws.String("alice"), PolicyName: aws.String("access"),
	})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
	if names := srv.PolicyNames("alice"); len(names) != 0 {
		t.Fatalf("policies after delete = %v", names)
	}
}

func TestPolicyDocumentValidation(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t, iamfake.WithPolicySizeLimit(120))
	mustCreateUser(t, client, "alice")

	put := func(doc string) error {
		_, err := client.PutUserPolicy(ctx, &iam.PutUserPolicyInput{
			UserName: aws.String("alice"), PolicyName: aws.String("access"), PolicyDocument: aws.String(doc),
		})
		return err
	}
	wantAPIError(t, put(`{"Statement":`), "MalformedPolicyDocument", http.StatusBadRequest)
	wantAPIError(t, put(`{"Version":"2012-10-17"}`), "MalformedPolicyDocument", http.StatusBadRequest)
	wantAPIError(t, put(""), "MalformedPolicyDocument", http.StatusBadRequest)
	wantAPIError(t, put(sampleDoc), "LimitExceeded", http.StatusConflict)
	if err := put(`{"Statement":[]}`); err != nil {
		t.Fatalf("minimal valid document rejected: %v", err)
	}
}

func TestPolicyOnMissingUser(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)

	_, err := client.PutUserPolicy(ctx, &iam.PutUserPolicyInput{
		UserName: aws.String("ghost"), PolicyName: aws.String("access"), PolicyDocument: aws.String(sampleDoc),
	})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
}

func TestAccessKeyLifecycle(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateUser(t, client, "alice")

	key := mustCreateKey(t, client, "alice")
	if id := aws.ToString(key.AccessKeyId); !strings.HasPrefix(id, "AKIA") || len(id) != 20 {
		t.Fatalf("AccessKeyId = %q, want AKIA plus 16 characters", id)
	}
	if secret := aws.ToString(key.SecretAccessKey); len(secret) != 40 {
		t.Fatalf("SecretAccessKey has %d characters, want 40", len(secret))
	}
	if key.Status != iamtypes.StatusTypeActive {
		t.Fatalf("new key status = %s, want Active", key.Status)
	}

	list, err := client.ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String("alice")})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.AccessKeyMetadata) != 1 || aws.ToString(list.AccessKeyMetadata[0].AccessKeyId) != aws.ToString(key.AccessKeyId) {
		t.Fatalf("ListAccessKeys = %+v", list.AccessKeyMetadata)
	}

	if _, err := client.UpdateAccessKey(ctx, &iam.UpdateAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: key.AccessKeyId, Status: iamtypes.StatusTypeInactive,
	}); err != nil {
		t.Fatal(err)
	}
	if status, _ := srv.AccessKeyStatus(aws.ToString(key.AccessKeyId)); status != "Inactive" {
		t.Fatalf("status after update = %q, want Inactive", status)
	}

	_, err = client.UpdateAccessKey(ctx, &iam.UpdateAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: key.AccessKeyId, Status: iamtypes.StatusType("Bogus"),
	})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)

	if _, err := client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: key.AccessKeyId,
	}); err != nil {
		t.Fatal(err)
	}
	if ids := srv.AccessKeyIDs("alice"); len(ids) != 0 {
		t.Fatalf("keys after delete = %v", ids)
	}
	_, err = client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName: aws.String("alice"), AccessKeyId: key.AccessKeyId,
	})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
}

func TestAccessKeyQuotaIsTwoPerUser(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustCreateKey(t, client, "alice")
	mustCreateKey(t, client, "alice")

	_, err := client.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String("alice")})
	wantAPIError(t, err, "LimitExceeded", http.StatusConflict)
	var limit *iamtypes.LimitExceededException
	if !errors.As(err, &limit) {
		t.Fatalf("SDK did not decode LimitExceededException: %T", err)
	}
}

func TestAccessKeysBelongToTheirUser(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustCreateUser(t, client, "bob")
	key := mustCreateKey(t, client, "alice")

	_, err := client.DeleteAccessKey(ctx, &iam.DeleteAccessKeyInput{
		UserName: aws.String("bob"), AccessKeyId: key.AccessKeyId,
	})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
	_, err = client.UpdateAccessKey(ctx, &iam.UpdateAccessKeyInput{
		UserName: aws.String("bob"), AccessKeyId: key.AccessKeyId, Status: iamtypes.StatusTypeInactive,
	})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)

	_, err = client.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: aws.String("ghost")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
}

func TestListUsersPaginates(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	for _, name := range []string{"e", "a", "d", "b", "c"} {
		mustCreateUser(t, client, name)
	}

	var seen []string
	var marker *string
	for page := 0; ; page++ {
		if page > 5 {
			t.Fatal("pagination did not terminate")
		}
		out, err := client.ListUsers(ctx, &iam.ListUsersInput{MaxItems: aws.Int32(2), Marker: marker})
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range out.Users {
			seen = append(seen, aws.ToString(u.UserName))
		}
		if !out.IsTruncated {
			break
		}
		marker = out.Marker
	}
	if got := strings.Join(seen, ","); got != "a,b,c,d,e" {
		t.Fatalf("paged users = %s, want a,b,c,d,e", got)
	}
}

func TestListUsersFiltersByPathPrefix(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	if _, err := client.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("in"), Path: aws.String("/team/")}); err != nil {
		t.Fatal(err)
	}
	mustCreateUser(t, client, "out")

	out, err := client.ListUsers(ctx, &iam.ListUsersInput{PathPrefix: aws.String("/team/")})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Users) != 1 || aws.ToString(out.Users[0].UserName) != "in" {
		t.Fatalf("filtered users = %+v", out.Users)
	}
}

func TestListAccessKeysAndPoliciesPaginate(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t, iamfake.WithAccessKeysPerUser(5))
	mustCreateUser(t, client, "alice")

	var created []string
	for i := 0; i < 4; i++ {
		created = append(created, aws.ToString(mustCreateKey(t, client, "alice").AccessKeyId))
	}
	var listed []string
	var marker *string
	for {
		out, err := client.ListAccessKeys(ctx, &iam.ListAccessKeysInput{
			UserName: aws.String("alice"), MaxItems: aws.Int32(3), Marker: marker,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range out.AccessKeyMetadata {
			listed = append(listed, aws.ToString(k.AccessKeyId))
		}
		if !out.IsTruncated {
			break
		}
		marker = out.Marker
	}
	if strings.Join(listed, ",") != strings.Join(created, ",") {
		t.Fatalf("paged keys = %v, want creation order %v", listed, created)
	}
	if got := srv.AccessKeyIDs("alice"); strings.Join(got, ",") != strings.Join(created, ",") {
		t.Fatalf("AccessKeyIDs = %v, want %v", got, created)
	}

	for _, name := range []string{"c-policy", "a-policy", "b-policy"} {
		mustPutPolicy(t, client, "alice", name, sampleDoc)
	}
	first, err := client.ListUserPolicies(ctx, &iam.ListUserPoliciesInput{UserName: aws.String("alice"), MaxItems: aws.Int32(2)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(first.PolicyNames, ",") != "a-policy,b-policy" || !first.IsTruncated {
		t.Fatalf("first policy page = %v truncated=%v", first.PolicyNames, first.IsTruncated)
	}
	second, err := client.ListUserPolicies(ctx, &iam.ListUserPoliciesInput{
		UserName: aws.String("alice"), MaxItems: aws.Int32(2), Marker: first.Marker,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(second.PolicyNames, ",") != "c-policy" || second.IsTruncated {
		t.Fatalf("second policy page = %v truncated=%v", second.PolicyNames, second.IsTruncated)
	}
}

func TestMaxItemsOutOfRangeIsRejected(t *testing.T) {
	srv := iamfake.New(t)
	for _, raw := range []string{"0", "1001", "many"} {
		status, body := postForm(t, srv, url.Values{"Action": {"ListUsers"}, "MaxItems": {raw}}, nil)
		if status != http.StatusBadRequest || !strings.Contains(body, "<Code>ValidationError</Code>") {
			t.Fatalf("MaxItems=%s: status=%d body=%s", raw, status, body)
		}
	}
}

func TestSigV4Authentication(t *testing.T) {
	ctx := context.Background()

	t.Run("correct credentials are accepted", func(t *testing.T) {
		_, client := authedServer(t)
		if _, err := client.ListUsers(ctx, &iam.ListUsersInput{}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("wrong secret is a signature mismatch", func(t *testing.T) {
		srv := iamfake.New(t, iamfake.WithAdminCredentials(adminKeyID, adminSecret))
		client := srv.SDKClient(adminKeyID, "not-the-secret")
		_, err := client.ListUsers(ctx, &iam.ListUsersInput{})
		wantAPIError(t, err, "SignatureDoesNotMatch", http.StatusForbidden)
	})

	t.Run("unknown key is an invalid token", func(t *testing.T) {
		srv := iamfake.New(t, iamfake.WithAdminCredentials(adminKeyID, adminSecret))
		client := srv.SDKClient("SOMEOTHERKEY", adminSecret)
		_, err := client.ListUsers(ctx, &iam.ListUsersInput{})
		wantAPIError(t, err, "InvalidClientTokenId", http.StatusForbidden)
	})

	t.Run("unsigned request is rejected", func(t *testing.T) {
		srv := iamfake.New(t, iamfake.WithAdminCredentials(adminKeyID, adminSecret))
		status, body := postForm(t, srv, url.Values{"Action": {"ListUsers"}}, nil)
		if status != http.StatusForbidden || !strings.Contains(body, "<Code>MissingAuthenticationToken</Code>") {
			t.Fatalf("status=%d body=%s", status, body)
		}
	})

	t.Run("signed request far from the server clock is skewed", func(t *testing.T) {
		srv := iamfake.New(t,
			iamfake.WithAdminCredentials(adminKeyID, adminSecret),
			iamfake.WithClock(func() time.Time { return time.Now().Add(time.Hour) }))
		client := srv.SDKClient(adminKeyID, adminSecret)
		_, err := client.ListUsers(ctx, &iam.ListUsersInput{})
		wantAPIError(t, err, "RequestTimeTooSkewed", http.StatusForbidden)
	})
}

func TestServerWithoutAdminCredentialsAcceptsUnsignedRequests(t *testing.T) {
	srv := iamfake.New(t)
	status, body := postForm(t, srv, url.Values{"Action": {"ListUsers"}}, nil)
	if status != http.StatusOK || !strings.Contains(body, "<ListUsersResult>") {
		t.Fatalf("status=%d body=%s", status, body)
	}
}

func TestWireFormat(t *testing.T) {
	srv := iamfake.New(t)

	status, body := postForm(t, srv, url.Values{"Action": {"CreateUser"}, "UserName": {"wire"}}, nil)
	if status != http.StatusOK {
		t.Fatalf("CreateUser status = %d, body %s", status, body)
	}
	for _, want := range []string{
		`<CreateUserResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/">`,
		"<UserName>wire</UserName>",
		"<Arn>arn:aws:iam::000000000000:user/wire</Arn>",
		"<RequestId>",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("CreateUser response lacks %q:\n%s", want, body)
		}
	}

	status, body = postForm(t, srv, url.Values{"Action": {"GetUser"}, "UserName": {"ghost"}}, nil)
	if status != http.StatusNotFound {
		t.Fatalf("GetUser(ghost) status = %d", status)
	}
	for _, want := range []string{`<ErrorResponse xmlns=`, "<Type>Sender</Type>", "<Code>NoSuchEntity</Code>"} {
		if !strings.Contains(body, want) {
			t.Fatalf("error response lacks %q:\n%s", want, body)
		}
	}

	status, body = postForm(t, srv, url.Values{"Action": {"Frobnicate"}}, nil)
	if status != http.StatusBadRequest || !strings.Contains(body, "<Code>InvalidAction</Code>") {
		t.Fatalf("unknown action: status=%d body=%s", status, body)
	}
}

func TestInjectedFaultIsRetriedBySDK(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateUser(t, client, "alice")

	srv.InjectFault(iamfake.Fault{Action: "GetUser", Code: "ServiceFailure", Times: 1})
	if _, err := client.GetUser(ctx, &iam.GetUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatalf("SDK should retry the 500 and succeed: %v", err)
	}

	var attempts []iamfake.Call
	for _, c := range srv.Calls() {
		if c.Action == "GetUser" {
			attempts = append(attempts, c)
		}
	}
	if len(attempts) != 2 {
		t.Fatalf("GetUser attempts = %d, want 2: %+v", len(attempts), attempts)
	}
	if attempts[0].Status != http.StatusInternalServerError || attempts[0].ErrorCode != "ServiceFailure" {
		t.Fatalf("first attempt = %+v", attempts[0])
	}
	if attempts[1].Status != http.StatusOK {
		t.Fatalf("second attempt = %+v", attempts[1])
	}
}

func TestPersistentFaultSurfacesAfterRetries(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	srv.InjectFault(iamfake.Fault{Action: "ListUsers", Code: "ServiceUnavailable", Times: iamfake.Forever})

	_, err := client.ListUsers(ctx, &iam.ListUsersInput{})
	wantAPIError(t, err, "ServiceUnavailable", http.StatusServiceUnavailable)

	attempts := 0
	for _, c := range srv.Calls() {
		if c.Action == "ListUsers" {
			attempts++
		}
	}
	if attempts < 2 {
		t.Fatalf("ListUsers attempts = %d, want the SDK to retry", attempts)
	}
}

// TestConcurrentCreateUserHasOneWinner checks that racing creates of one name produce
// exactly one success. Run it with -race.
func TestConcurrentCreateUserHasOneWinner(t *testing.T) {
	_, client := authedServer(t)

	const workers = 20
	var (
		wg         sync.WaitGroup
		mu         sync.Mutex
		wins       int
		duplicates int
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.CreateUser(context.Background(), &iam.CreateUserInput{UserName: aws.String("racer")})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case codeOf(err) == "EntityAlreadyExists":
				duplicates++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins != 1 || duplicates != workers-1 {
		t.Fatalf("wins=%d duplicates=%d, want 1 and %d", wins, duplicates, workers-1)
	}
}

func TestIntrospectionReflectsState(t *testing.T) {
	srv, client := authedServer(t)
	mustCreateUser(t, client, "bob")
	mustCreateUser(t, client, "alice")
	mustPutPolicy(t, client, "alice", "z", sampleDoc)
	mustPutPolicy(t, client, "alice", "a", sampleDoc)
	key := mustCreateKey(t, client, "alice")

	if got := fmt.Sprint(srv.Users()); got != "[alice bob]" {
		t.Fatalf("Users() = %s", got)
	}
	if got := fmt.Sprint(srv.PolicyNames("alice")); got != "[a z]" {
		t.Fatalf("PolicyNames() = %s", got)
	}
	if got := srv.PolicyNames("ghost"); got != nil {
		t.Fatalf("PolicyNames(ghost) = %v, want nil", got)
	}
	if ids := srv.AccessKeyIDs("alice"); len(ids) != 1 || ids[0] != aws.ToString(key.AccessKeyId) {
		t.Fatalf("AccessKeyIDs = %v", ids)
	}
	if _, ok := srv.AccessKeyStatus("AKIANOTEXIST0000000"); ok {
		t.Fatal("AccessKeyStatus reported an unknown key")
	}
}
