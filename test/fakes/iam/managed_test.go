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
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

// minimalDoc is the smallest policy document the fake accepts: JSON with a Statement.
const minimalDoc = `{"Statement":[]}`

// docOfSize returns a valid policy document of exactly n bytes.
func docOfSize(n int) string {
	const head, tail = `{"Statement":[],"Pad":"`, `"}`
	return head + strings.Repeat("x", n-len(head)-len(tail)) + tail
}

// mustCreatePolicy creates a managed policy at the root path, with the sample document,
// and returns its ARN.
func mustCreatePolicy(t *testing.T, client *iam.Client, name string) string {
	t.Helper()
	return mustCreatePolicyDoc(t, client, name, "", sampleDoc)
}

// mustCreatePolicyDoc creates a managed policy and returns its ARN. An empty path leaves
// the default in place.
func mustCreatePolicyDoc(t *testing.T, client *iam.Client, name, path, doc string) string {
	t.Helper()
	in := &iam.CreatePolicyInput{PolicyName: aws.String(name), PolicyDocument: aws.String(doc)}
	if path != "" {
		in.Path = aws.String(path)
	}
	out, err := client.CreatePolicy(context.Background(), in)
	if err != nil {
		t.Fatalf("CreatePolicy(%s): %v", name, err)
	}
	return aws.ToString(out.Policy.Arn)
}

// listArgs are the paging and filter arguments of a listing.
type listArgs struct {
	pathPrefix *string
	maxItems   *int32
	marker     *string
}

// attachedPage is one page of an attached-policy listing, reduced to what the tests check.
type attachedPage struct {
	names     []string
	truncated bool
	marker    *string
}

// holder is an entity that managed policies attach to: a user or a group. The two follow
// the same rules, so the attachment tests run once for each.
type holder struct {
	kind   string
	create func(t *testing.T, client *iam.Client, name string)
	attach func(client *iam.Client, name, arn string) error
	detach func(client *iam.Client, name, arn string) error
	list   func(client *iam.Client, name string, args listArgs) (attachedPage, error)
}

func attachedPageOf(policies []iamtypes.AttachedPolicy, truncated bool, marker *string) attachedPage {
	page := attachedPage{truncated: truncated, marker: marker}
	for _, p := range policies {
		page.names = append(page.names, aws.ToString(p.PolicyName))
	}
	return page
}

var holders = []holder{
	{
		kind:   "user",
		create: mustCreateUser,
		attach: func(c *iam.Client, name, arn string) error {
			_, err := c.AttachUserPolicy(context.Background(), &iam.AttachUserPolicyInput{
				UserName: aws.String(name), PolicyArn: aws.String(arn)})
			return err
		},
		detach: func(c *iam.Client, name, arn string) error {
			_, err := c.DetachUserPolicy(context.Background(), &iam.DetachUserPolicyInput{
				UserName: aws.String(name), PolicyArn: aws.String(arn)})
			return err
		},
		list: func(c *iam.Client, name string, args listArgs) (attachedPage, error) {
			out, err := c.ListAttachedUserPolicies(context.Background(), &iam.ListAttachedUserPoliciesInput{
				UserName: aws.String(name), PathPrefix: args.pathPrefix, MaxItems: args.maxItems, Marker: args.marker})
			if err != nil {
				return attachedPage{}, err
			}
			return attachedPageOf(out.AttachedPolicies, out.IsTruncated, out.Marker), nil
		},
	},
	{
		kind:   "group",
		create: mustCreateGroup,
		attach: func(c *iam.Client, name, arn string) error {
			_, err := c.AttachGroupPolicy(context.Background(), &iam.AttachGroupPolicyInput{
				GroupName: aws.String(name), PolicyArn: aws.String(arn)})
			return err
		},
		detach: func(c *iam.Client, name, arn string) error {
			_, err := c.DetachGroupPolicy(context.Background(), &iam.DetachGroupPolicyInput{
				GroupName: aws.String(name), PolicyArn: aws.String(arn)})
			return err
		},
		list: func(c *iam.Client, name string, args listArgs) (attachedPage, error) {
			out, err := c.ListAttachedGroupPolicies(context.Background(), &iam.ListAttachedGroupPoliciesInput{
				GroupName: aws.String(name), PathPrefix: args.pathPrefix, MaxItems: args.maxItems, Marker: args.marker})
			if err != nil {
				return attachedPage{}, err
			}
			return attachedPageOf(out.AttachedPolicies, out.IsTruncated, out.Marker), nil
		},
	},
}

// mustAttach attaches a policy to a holder and fails the test on error.
func mustAttach(t *testing.T, h holder, client *iam.Client, name, arn string) {
	t.Helper()
	if err := h.attach(client, name, arn); err != nil {
		t.Fatalf("attach %s to %s %s: %v", arn, h.kind, name, err)
	}
}

// walkAttached pages through an attached-policy listing one entry at a time and returns
// the names it sees, in the order they arrive.
func walkAttached(t *testing.T, h holder, client *iam.Client, name string, prefix *string) []string {
	t.Helper()
	var seen []string
	var marker *string
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatal("pagination did not terminate")
		}
		out, err := h.list(client, name, listArgs{pathPrefix: prefix, maxItems: aws.Int32(1), marker: marker})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.names) > 1 {
			t.Fatalf("page holds %d entries, want at most 1", len(out.names))
		}
		seen = append(seen, out.names...)
		if !out.truncated {
			return seen
		}
		marker = out.marker
	}
}

func TestCreateAndGetManagedPolicy(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)

	created, err := client.CreatePolicy(ctx, &iam.CreatePolicyInput{
		PolicyName:     aws.String("reader"),
		Path:           aws.String("/team/"),
		PolicyDocument: aws.String(sampleDoc),
		Description:    aws.String("reads things"),
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.Policy
	if got, want := aws.ToString(p.Arn), "arn:aws:iam::000000000000:policy/team/reader"; got != want {
		t.Fatalf("Arn = %q, want %q", got, want)
	}
	if id := aws.ToString(p.PolicyId); !strings.HasPrefix(id, "ANPA") || len(id) != 21 {
		t.Fatalf("PolicyId = %q, want ANPA plus 17 characters", id)
	}
	if v := aws.ToString(p.DefaultVersionId); v != "v1" {
		t.Fatalf("DefaultVersionId = %q, want v1", v)
	}
	if n := aws.ToInt32(p.AttachmentCount); n != 0 || !p.IsAttachable || aws.ToString(p.Description) != "reads things" {
		t.Fatalf("new policy: attachments=%d attachable=%v description=%q", n, p.IsAttachable, aws.ToString(p.Description))
	}

	got, err := client.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: p.Arn})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(got.Policy.PolicyId) != aws.ToString(p.PolicyId) || aws.ToString(got.Policy.PolicyName) != "reader" {
		t.Fatalf("GetPolicy returned %+v, want the policy CreatePolicy made", got.Policy)
	}

	// Without a path the policy goes at the root.
	root, err := client.CreatePolicy(ctx, &iam.CreatePolicyInput{
		PolicyName: aws.String("root"), PolicyDocument: aws.String(minimalDoc)})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := aws.ToString(root.Policy.Arn), "arn:aws:iam::000000000000:policy/root"; got != want {
		t.Fatalf("root policy Arn = %q, want %q", got, want)
	}
	if got := strings.Join(srv.ManagedPolicies(), ","); got !=
		"arn:aws:iam::000000000000:policy/root,arn:aws:iam::000000000000:policy/team/reader" {
		t.Fatalf("ManagedPolicies() = %s", got)
	}
}

func TestCreatePolicyRejectsBadInput(t *testing.T) {
	_, client := authedServer(t, iamfake.WithManagedPolicySizeLimit(120))
	mustCreatePolicyDoc(t, client, "taken", "", minimalDoc)

	cases := []struct {
		name       string
		policyName string
		path       string
		doc        string
		code       string
		status     int
	}{
		{"duplicate name", "taken", "", minimalDoc, "EntityAlreadyExists", http.StatusConflict},
		{"duplicate name under another path", "taken", "/other/", minimalDoc, "EntityAlreadyExists", http.StatusConflict},
		{"name with a space", "has space", "", minimalDoc, "ValidationError", http.StatusBadRequest},
		{"empty name", "", "", minimalDoc, "ValidationError", http.StatusBadRequest},
		{"path without a leading slash", "bad-path", "team/", minimalDoc, "ValidationError", http.StatusBadRequest},
		{"document that is not JSON", "bad-json", "", `{"Statement":`, "MalformedPolicyDocument", http.StatusBadRequest},
		{"document without a Statement", "no-statement", "", `{"Version":"2012-10-17"}`,
			"MalformedPolicyDocument", http.StatusBadRequest},
		{"document over the size limit", "too-big", "", sampleDoc, "LimitExceeded", http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := &iam.CreatePolicyInput{PolicyName: aws.String(tc.policyName), PolicyDocument: aws.String(tc.doc)}
			if tc.path != "" {
				in.Path = aws.String(tc.path)
			}
			_, err := client.CreatePolicy(context.Background(), in)
			wantAPIError(t, err, tc.code, tc.status)
		})
	}
}

// TestManagedPolicySizeLimitIsSixKiB checks the default managed policy quota at its edge.
func TestManagedPolicySizeLimitIsSixKiB(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	if _, err := client.CreatePolicy(ctx, &iam.CreatePolicyInput{
		PolicyName: aws.String("edge"), PolicyDocument: aws.String(docOfSize(6144)),
	}); err != nil {
		t.Fatalf("6144-byte document: %v", err)
	}
	_, err := client.CreatePolicy(ctx, &iam.CreatePolicyInput{
		PolicyName: aws.String("over"), PolicyDocument: aws.String(docOfSize(6145)),
	})
	wantAPIError(t, err, "LimitExceeded", http.StatusConflict)
}

func TestGetAndDeleteManagedPolicy(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	arn := mustCreatePolicy(t, client, "reader")
	const ghost = "arn:aws:iam::000000000000:policy/ghost"

	_, err := client.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(ghost)})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
	_, err = client.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(ghost)})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)

	if _, err := client.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)}); err != nil {
		t.Fatal(err)
	}
	_, err = client.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
	if got := srv.ManagedPolicies(); len(got) != 0 {
		t.Fatalf("ManagedPolicies() = %v after delete, want none", got)
	}
}

func TestListPoliciesPaginatesAndFilters(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreatePolicy(t, client, "delta")
	mustCreatePolicy(t, client, "alpha")
	mustCreatePolicyDoc(t, client, "charlie", "/team/", sampleDoc)
	mustCreatePolicy(t, client, "bravo")

	walk := func(prefix *string) []string {
		var seen []string
		var marker *string
		for page := 0; ; page++ {
			if page > 10 {
				t.Fatal("pagination did not terminate")
			}
			out, err := client.ListPolicies(ctx, &iam.ListPoliciesInput{
				PathPrefix: prefix, MaxItems: aws.Int32(1), Marker: marker})
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range out.Policies {
				seen = append(seen, aws.ToString(p.PolicyName))
			}
			if !out.IsTruncated {
				return seen
			}
			marker = out.Marker
		}
	}
	if got := strings.Join(walk(nil), ","); got != "alpha,bravo,charlie,delta" {
		t.Fatalf("paged policies = %s, want alpha,bravo,charlie,delta", got)
	}
	if got := strings.Join(walk(aws.String("/team/")), ","); got != "charlie" {
		t.Fatalf("PathPrefix /team/ = %s, want charlie", got)
	}
	_, err := client.ListPolicies(ctx, &iam.ListPoliciesInput{MaxItems: aws.Int32(0)})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
}

// TestDeletePolicyRefusedWhileAttached checks the conflict rule for a policy attached to a
// user or to a group, and that it lifts once the attachment is gone.
func TestDeletePolicyRefusedWhileAttached(t *testing.T) {
	for _, h := range holders {
		t.Run(h.kind, func(t *testing.T) {
			ctx := context.Background()
			_, client := authedServer(t)
			h.create(t, client, "owner")
			arn := mustCreatePolicy(t, client, "reader")
			mustAttach(t, h, client, "owner", arn)

			_, err := client.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)})
			wantAPIError(t, err, "DeleteConflict", http.StatusConflict)
			if !strings.Contains(err.Error(), "Cannot delete a policy attached to entities.") {
				t.Fatalf("DeletePolicy error = %v", err)
			}

			if err := h.detach(client, "owner", arn); err != nil {
				t.Fatal(err)
			}
			if _, err := client.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)}); err != nil {
				t.Fatalf("DeletePolicy after detach: %v", err)
			}
		})
	}
}

// TestDeletePolicyNeedsEveryAttachmentGone checks that a policy attached to both a user
// and a group stays refused until both attachments are removed.
func TestDeletePolicyNeedsEveryAttachmentGone(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustCreateGroup(t, client, "eng")
	arn := mustCreatePolicy(t, client, "reader")
	mustAttach(t, holders[0], client, "alice", arn)
	mustAttach(t, holders[1], client, "eng", arn)

	if err := holders[0].detach(client, "alice", arn); err != nil {
		t.Fatal(err)
	}
	_, err := client.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)})
	wantAPIError(t, err, "DeleteConflict", http.StatusConflict)

	if err := holders[1].detach(client, "eng", arn); err != nil {
		t.Fatal(err)
	}
	if _, err := client.DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(arn)}); err != nil {
		t.Fatalf("DeletePolicy after both detaches: %v", err)
	}
}

// TestAttachAndDetachManagedPolicy covers the success path for users and groups. Attaching
// a policy twice is not an error, and the attachment count reflects one attachment.
func TestAttachAndDetachManagedPolicy(t *testing.T) {
	for _, h := range holders {
		t.Run(h.kind, func(t *testing.T) {
			ctx := context.Background()
			_, client := authedServer(t)
			h.create(t, client, "owner")
			arn := mustCreatePolicy(t, client, "reader")

			mustAttach(t, h, client, "owner", arn)
			mustAttach(t, h, client, "owner", arn)

			out, err := client.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
			if err != nil {
				t.Fatal(err)
			}
			if got := aws.ToInt32(out.Policy.AttachmentCount); got != 1 {
				t.Fatalf("AttachmentCount = %d after attaching twice, want 1", got)
			}
			page, err := h.list(client, "owner", listArgs{})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(page.names, ",") != "reader" || page.truncated {
				t.Fatalf("attached = %v truncated=%v, want [reader]", page.names, page.truncated)
			}

			if err := h.detach(client, "owner", arn); err != nil {
				t.Fatal(err)
			}
			wantAPIError(t, h.detach(client, "owner", arn), "NoSuchEntity", http.StatusNotFound)
			out, err = client.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
			if err != nil {
				t.Fatal(err)
			}
			if got := aws.ToInt32(out.Policy.AttachmentCount); got != 0 {
				t.Fatalf("AttachmentCount = %d after detach, want 0", got)
			}
		})
	}
}

// TestAttachRefusesMissingEntities checks that each attachment call names a holder and a
// policy that exist, and that a missing one is NoSuchEntity.
func TestAttachRefusesMissingEntities(t *testing.T) {
	const ghostPolicy = "arn:aws:iam::000000000000:policy/ghost"
	for _, h := range holders {
		t.Run(h.kind, func(t *testing.T) {
			_, client := authedServer(t)
			h.create(t, client, "owner")
			arn := mustCreatePolicy(t, client, "reader")

			wantAPIError(t, h.attach(client, "ghost", arn), "NoSuchEntity", http.StatusNotFound)
			wantAPIError(t, h.attach(client, "owner", ghostPolicy), "NoSuchEntity", http.StatusNotFound)
			wantAPIError(t, h.detach(client, "ghost", arn), "NoSuchEntity", http.StatusNotFound)
			wantAPIError(t, h.detach(client, "owner", ghostPolicy), "NoSuchEntity", http.StatusNotFound)
			_, err := h.list(client, "ghost", listArgs{})
			wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
		})
	}
}

// TestAttachedPoliciesPaginate walks the attached-policy listings with MaxItems 1, and
// filters them by path prefix.
func TestAttachedPoliciesPaginate(t *testing.T) {
	for _, h := range holders {
		t.Run(h.kind, func(t *testing.T) {
			_, client := authedServer(t)
			h.create(t, client, "owner")
			for _, name := range []string{"charlie", "alpha", "bravo"} {
				mustAttach(t, h, client, "owner", mustCreatePolicy(t, client, name))
			}
			mustAttach(t, h, client, "owner", mustCreatePolicyDoc(t, client, "delta", "/team/", minimalDoc))

			if got := strings.Join(walkAttached(t, h, client, "owner", nil), ","); got != "alpha,bravo,charlie,delta" {
				t.Fatalf("walked %s, want alpha,bravo,charlie,delta", got)
			}
			if got := strings.Join(walkAttached(t, h, client, "owner", aws.String("/team/")), ","); got != "delta" {
				t.Fatalf("path-filtered walk = %s, want delta", got)
			}
			_, err := h.list(client, "owner", listArgs{maxItems: aws.Int32(0)})
			wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
		})
	}
}

// TestAttachedPolicyQuota checks the per-entity limit on attached policies. Attaching a
// policy the entity already has is not a new attachment, so it still succeeds at the limit.
func TestAttachedPolicyQuota(t *testing.T) {
	for _, h := range holders {
		t.Run(h.kind, func(t *testing.T) {
			_, client := authedServer(t, iamfake.WithAttachedPoliciesPerEntity(2))
			h.create(t, client, "owner")
			a := mustCreatePolicy(t, client, "a")
			b := mustCreatePolicy(t, client, "b")
			c := mustCreatePolicy(t, client, "c")
			mustAttach(t, h, client, "owner", a)
			mustAttach(t, h, client, "owner", b)

			wantAPIError(t, h.attach(client, "owner", c), "LimitExceeded", http.StatusConflict)
			mustAttach(t, h, client, "owner", a)

			if err := h.detach(client, "owner", b); err != nil {
				t.Fatal(err)
			}
			mustAttach(t, h, client, "owner", c)
		})
	}
}

// TestManagedPolicyCallsAcceptSigV4 signs a call to each of two new actions with the
// admin credential, and checks that a call signed with the wrong secret is refused before
// its action runs.
func TestManagedPolicyCallsAcceptSigV4(t *testing.T) {
	srv := iamfake.New(t, iamfake.WithAdminCredentials(adminKeyID, adminSecret))
	now := time.Now().UTC()
	const arn = "arn:aws:iam::000000000000:policy/signed"

	create := url.Values{"Action": {"CreatePolicy"}, "PolicyName": {"signed"}, "PolicyDocument": {minimalDoc}}
	if status, body := send(t, srv, signRequest(t, srv.URL()+"/", create, adminSecret, now, "", nil)); status != http.StatusOK {
		t.Fatalf("signed CreatePolicy: status=%d body=%s", status, body)
	}
	tag := url.Values{
		"Action": {"TagPolicy"}, "PolicyArn": {arn},
		"Tags.member.1.Key": {"owner"}, "Tags.member.1.Value": {"ops"},
	}
	if status, body := send(t, srv, signRequest(t, srv.URL()+"/", tag, adminSecret, now, "", nil)); status != http.StatusOK {
		t.Fatalf("signed TagPolicy: status=%d body=%s", status, body)
	}
	if got := srv.PolicyTags(arn); got["owner"] != "ops" {
		t.Fatalf("PolicyTags after signed TagPolicy = %v", got)
	}

	tag["Tags.member.1.Value"] = []string{"hijacked"}
	status, body := send(t, srv, signRequest(t, srv.URL()+"/", tag, "not-the-secret", now, "", nil))
	if status != http.StatusForbidden || !strings.Contains(body, "<Code>SignatureDoesNotMatch</Code>") {
		t.Fatalf("wrong secret: status=%d body=%s", status, body)
	}
	if got := srv.PolicyTags(arn); got["owner"] != "ops" {
		t.Fatalf("a refused request changed the tags: %v", got)
	}
}
