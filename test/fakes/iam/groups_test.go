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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

// readerARN is the ARN that mustCreatePolicy gives a policy named reader.
const readerARN = "arn:aws:iam::000000000000:policy/reader"

// mustCreateGroup creates a group at the root path.
func mustCreateGroup(t *testing.T, client *iam.Client, name string) {
	t.Helper()
	mustCreateGroupAt(t, client, name, "")
}

// mustCreateGroupAt creates a group at a path. An empty path leaves the default in place.
func mustCreateGroupAt(t *testing.T, client *iam.Client, name, path string) {
	t.Helper()
	in := &iam.CreateGroupInput{GroupName: aws.String(name)}
	if path != "" {
		in.Path = aws.String(path)
	}
	if _, err := client.CreateGroup(context.Background(), in); err != nil {
		t.Fatalf("CreateGroup(%s): %v", name, err)
	}
}

func mustAddToGroup(t *testing.T, client *iam.Client, group, user string) {
	t.Helper()
	if _, err := client.AddUserToGroup(context.Background(), &iam.AddUserToGroupInput{
		GroupName: aws.String(group), UserName: aws.String(user),
	}); err != nil {
		t.Fatalf("AddUserToGroup(%s, %s): %v", group, user, err)
	}
}

func mustPutGroupPolicy(t *testing.T, client *iam.Client, group, policy, doc string) {
	t.Helper()
	if _, err := client.PutGroupPolicy(context.Background(), &iam.PutGroupPolicyInput{
		GroupName: aws.String(group), PolicyName: aws.String(policy), PolicyDocument: aws.String(doc),
	}); err != nil {
		t.Fatalf("PutGroupPolicy(%s, %s): %v", group, policy, err)
	}
}

func TestCreateAndGetGroup(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)

	created, err := client.CreateGroup(ctx, &iam.CreateGroupInput{
		GroupName: aws.String("eng"),
		Path:      aws.String("/teams/"),
	})
	if err != nil {
		t.Fatal(err)
	}
	g := created.Group
	if got, want := aws.ToString(g.Arn), "arn:aws:iam::000000000000:group/teams/eng"; got != want {
		t.Fatalf("Arn = %q, want %q", got, want)
	}
	if id := aws.ToString(g.GroupId); !strings.HasPrefix(id, "AGPA") || len(id) != 21 {
		t.Fatalf("GroupId = %q, want AGPA plus 17 characters", id)
	}

	got, err := client.GetGroup(ctx, &iam.GetGroupInput{GroupName: aws.String("eng")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(got.Group.GroupId) != aws.ToString(g.GroupId) || len(got.Users) != 0 || got.IsTruncated {
		t.Fatalf("GetGroup = %+v, want the created group and no members", got)
	}
	if names := srv.Groups(); strings.Join(names, ",") != "eng" {
		t.Fatalf("Groups() = %v, want [eng]", names)
	}
	if members := srv.GroupMembers("eng"); len(members) != 0 {
		t.Fatalf("GroupMembers(eng) = %v, want none", members)
	}

	// Without a path the group goes at the root.
	root, err := client.CreateGroup(ctx, &iam.CreateGroupInput{GroupName: aws.String("root")})
	if err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(root.Group.Arn); got != "arn:aws:iam::000000000000:group/root" {
		t.Fatalf("root group Arn = %q", got)
	}
}

func TestCreateGroupRejectsBadInput(t *testing.T) {
	_, client := authedServer(t)
	mustCreateGroup(t, client, "eng")

	cases := []struct {
		name   string
		group  string
		path   string
		code   string
		status int
	}{
		{"duplicate", "eng", "", "EntityAlreadyExists", http.StatusConflict},
		{"name with a space", "has space", "", "ValidationError", http.StatusBadRequest},
		{"empty name", "", "", "ValidationError", http.StatusBadRequest},
		{"path without a leading slash", "bad-path", "teams/", "ValidationError", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := &iam.CreateGroupInput{GroupName: aws.String(tc.group)}
			if tc.path != "" {
				in.Path = aws.String(tc.path)
			}
			_, err := client.CreateGroup(context.Background(), in)
			wantAPIError(t, err, tc.code, tc.status)
		})
	}
}

// TestGroupNameLimitIs128 checks the group name length at its edge.
func TestGroupNameLimitIs128(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	if _, err := client.CreateGroup(ctx, &iam.CreateGroupInput{GroupName: aws.String(strings.Repeat("g", 128))}); err != nil {
		t.Fatalf("128-character group name: %v", err)
	}
	_, err := client.CreateGroup(ctx, &iam.CreateGroupInput{GroupName: aws.String(strings.Repeat("g", 129))})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
}

// TestGetGroupPaginatesMembers walks the members of a group by user name, one at a time.
func TestGetGroupPaginatesMembers(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateGroup(t, client, "eng")
	for _, name := range []string{"dave", "bob", "alice", "carol"} {
		mustCreateUser(t, client, name)
		mustAddToGroup(t, client, "eng", name)
	}

	var seen []string
	var marker *string
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatal("pagination did not terminate")
		}
		out, err := client.GetGroup(ctx, &iam.GetGroupInput{
			GroupName: aws.String("eng"), MaxItems: aws.Int32(1), Marker: marker})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Users) > 1 {
			t.Fatalf("page holds %d users, want at most 1", len(out.Users))
		}
		for _, u := range out.Users {
			seen = append(seen, aws.ToString(u.UserName))
		}
		if !out.IsTruncated {
			break
		}
		marker = out.Marker
	}
	if got := strings.Join(seen, ","); got != "alice,bob,carol,dave" {
		t.Fatalf("paged members = %s, want alice,bob,carol,dave", got)
	}
	if got := strings.Join(srv.GroupMembers("eng"), ","); got != "alice,bob,carol,dave" {
		t.Fatalf("GroupMembers(eng) = %s", got)
	}

	_, err := client.GetGroup(ctx, &iam.GetGroupInput{GroupName: aws.String("eng"), MaxItems: aws.Int32(0)})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
	_, err = client.GetGroup(ctx, &iam.GetGroupInput{GroupName: aws.String("ghost")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
	if got := srv.GroupMembers("ghost"); got != nil {
		t.Fatalf("GroupMembers(ghost) = %v, want nil", got)
	}
}

func TestListGroupsPaginatesAndFilters(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateGroup(t, client, "delta")
	mustCreateGroup(t, client, "alpha")
	mustCreateGroupAt(t, client, "charlie", "/team/")
	mustCreateGroup(t, client, "bravo")

	walk := func(prefix *string) []string {
		var seen []string
		var marker *string
		for page := 0; ; page++ {
			if page > 10 {
				t.Fatal("pagination did not terminate")
			}
			out, err := client.ListGroups(ctx, &iam.ListGroupsInput{
				PathPrefix: prefix, MaxItems: aws.Int32(1), Marker: marker})
			if err != nil {
				t.Fatal(err)
			}
			for _, g := range out.Groups {
				seen = append(seen, aws.ToString(g.GroupName))
			}
			if !out.IsTruncated {
				return seen
			}
			marker = out.Marker
		}
	}
	if got := strings.Join(walk(nil), ","); got != "alpha,bravo,charlie,delta" {
		t.Fatalf("paged groups = %s, want alpha,bravo,charlie,delta", got)
	}
	if got := strings.Join(walk(aws.String("/team/")), ","); got != "charlie" {
		t.Fatalf("PathPrefix /team/ = %s, want charlie", got)
	}
	_, err := client.ListGroups(ctx, &iam.ListGroupsInput{MaxItems: aws.Int32(0)})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
}

// TestDeleteGroupRefusedUntilEmpty checks each thing that keeps a group from being
// deleted, and that the group goes once that thing is removed.
func TestDeleteGroupRefusedUntilEmpty(t *testing.T) {
	ctx := context.Background()
	blockers := []struct {
		name    string
		add     func(t *testing.T, client *iam.Client)
		remove  func(t *testing.T, client *iam.Client)
		message string
	}{
		{
			name: "members",
			add: func(t *testing.T, client *iam.Client) {
				mustCreateUser(t, client, "alice")
				mustAddToGroup(t, client, "eng", "alice")
			},
			remove: func(t *testing.T, client *iam.Client) {
				if _, err := client.RemoveUserFromGroup(ctx, &iam.RemoveUserFromGroupInput{
					GroupName: aws.String("eng"), UserName: aws.String("alice")}); err != nil {
					t.Fatal(err)
				}
			},
			message: "must remove users from group first",
		},
		{
			name: "inline policy",
			add: func(t *testing.T, client *iam.Client) {
				mustPutGroupPolicy(t, client, "eng", "access", sampleDoc)
			},
			remove: func(t *testing.T, client *iam.Client) {
				if _, err := client.DeleteGroupPolicy(ctx, &iam.DeleteGroupPolicyInput{
					GroupName: aws.String("eng"), PolicyName: aws.String("access")}); err != nil {
					t.Fatal(err)
				}
			},
			message: "must delete policies first",
		},
		{
			name: "attached managed policy",
			add: func(t *testing.T, client *iam.Client) {
				mustCreatePolicy(t, client, "reader")
				if _, err := client.AttachGroupPolicy(ctx, &iam.AttachGroupPolicyInput{
					GroupName: aws.String("eng"), PolicyArn: aws.String(readerARN)}); err != nil {
					t.Fatal(err)
				}
			},
			remove: func(t *testing.T, client *iam.Client) {
				if _, err := client.DetachGroupPolicy(ctx, &iam.DetachGroupPolicyInput{
					GroupName: aws.String("eng"), PolicyArn: aws.String(readerARN)}); err != nil {
					t.Fatal(err)
				}
			},
			message: "must detach all policies first",
		},
	}
	for _, b := range blockers {
		t.Run(b.name, func(t *testing.T) {
			_, client := authedServer(t)
			mustCreateGroup(t, client, "eng")
			b.add(t, client)

			_, err := client.DeleteGroup(ctx, &iam.DeleteGroupInput{GroupName: aws.String("eng")})
			wantAPIError(t, err, "DeleteConflict", http.StatusConflict)
			if !strings.Contains(err.Error(), b.message) {
				t.Fatalf("DeleteGroup error = %v, want %q", err, b.message)
			}

			b.remove(t, client)
			if _, err := client.DeleteGroup(ctx, &iam.DeleteGroupInput{GroupName: aws.String("eng")}); err != nil {
				t.Fatalf("DeleteGroup after cleanup: %v", err)
			}
			_, err = client.DeleteGroup(ctx, &iam.DeleteGroupInput{GroupName: aws.String("eng")})
			wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
		})
	}
}

// TestGroupMembership covers adding and removing members, including the repeat cases the
// fake accepts, and the missing-entity errors on both sides.
func TestGroupMembership(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateGroup(t, client, "eng")
	mustCreateUser(t, client, "alice")

	mustAddToGroup(t, client, "eng", "alice")
	mustAddToGroup(t, client, "eng", "alice") // already a member: not an error
	if got := strings.Join(srv.GroupMembers("eng"), ","); got != "alice" {
		t.Fatalf("GroupMembers(eng) = %s after adding alice twice, want alice", got)
	}

	if _, err := client.RemoveUserFromGroup(ctx, &iam.RemoveUserFromGroupInput{
		GroupName: aws.String("eng"), UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
	if got := srv.GroupMembers("eng"); len(got) != 0 {
		t.Fatalf("GroupMembers(eng) = %v after removal, want none", got)
	}
	// Removing a user who is not a member is a no-op.
	if _, err := client.RemoveUserFromGroup(ctx, &iam.RemoveUserFromGroupInput{
		GroupName: aws.String("eng"), UserName: aws.String("alice")}); err != nil {
		t.Fatalf("removing a non-member: %v", err)
	}

	add := func(group, user string) error {
		_, err := client.AddUserToGroup(ctx, &iam.AddUserToGroupInput{
			GroupName: aws.String(group), UserName: aws.String(user)})
		return err
	}
	remove := func(group, user string) error {
		_, err := client.RemoveUserFromGroup(ctx, &iam.RemoveUserFromGroupInput{
			GroupName: aws.String(group), UserName: aws.String(user)})
		return err
	}
	wantAPIError(t, add("bad name", "alice"), "ValidationError", http.StatusBadRequest)
	wantAPIError(t, add("ghost", "alice"), "NoSuchEntity", http.StatusNotFound)
	wantAPIError(t, add("eng", "ghost"), "NoSuchEntity", http.StatusNotFound)
	wantAPIError(t, remove("ghost", "alice"), "NoSuchEntity", http.StatusNotFound)
	wantAPIError(t, remove("eng", "ghost"), "NoSuchEntity", http.StatusNotFound)
}

// TestGroupsPerUserQuota checks the per-user group limit. Adding a user to a group they
// are already in does not count against it, and leaving a group frees a slot.
func TestGroupsPerUserQuota(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t, iamfake.WithGroupsPerUser(2))
	mustCreateUser(t, client, "alice")
	mustCreateGroup(t, client, "a")
	mustCreateGroup(t, client, "b")
	mustCreateGroup(t, client, "c")
	mustAddToGroup(t, client, "a", "alice")
	mustAddToGroup(t, client, "b", "alice")

	_, err := client.AddUserToGroup(ctx, &iam.AddUserToGroupInput{
		GroupName: aws.String("c"), UserName: aws.String("alice")})
	wantAPIError(t, err, "LimitExceeded", http.StatusConflict)

	mustAddToGroup(t, client, "a", "alice")

	if _, err := client.RemoveUserFromGroup(ctx, &iam.RemoveUserFromGroupInput{
		GroupName: aws.String("b"), UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
	mustAddToGroup(t, client, "c", "alice")
}

func TestListGroupsForUserPaginates(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustCreateUser(t, client, "bob")
	for _, name := range []string{"charlie", "alpha", "bravo"} {
		mustCreateGroup(t, client, name)
		mustAddToGroup(t, client, name, "alice")
	}
	mustCreateGroup(t, client, "zulu")
	mustAddToGroup(t, client, "zulu", "bob")

	var seen []string
	var marker *string
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatal("pagination did not terminate")
		}
		out, err := client.ListGroupsForUser(ctx, &iam.ListGroupsForUserInput{
			UserName: aws.String("alice"), MaxItems: aws.Int32(1), Marker: marker})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Groups) > 1 {
			t.Fatalf("page holds %d groups, want at most 1", len(out.Groups))
		}
		for _, g := range out.Groups {
			seen = append(seen, aws.ToString(g.GroupName))
		}
		if !out.IsTruncated {
			break
		}
		marker = out.Marker
	}
	if got := strings.Join(seen, ","); got != "alpha,bravo,charlie" {
		t.Fatalf("paged groups = %s, want alpha,bravo,charlie", got)
	}

	_, err := client.ListGroupsForUser(ctx, &iam.ListGroupsForUserInput{UserName: aws.String("ghost")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
	_, err = client.ListGroupsForUser(ctx, &iam.ListGroupsForUserInput{
		UserName: aws.String("alice"), MaxItems: aws.Int32(0)})
	wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
}

func TestGroupInlinePolicies(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateGroup(t, client, "eng")

	replacement := `{"Statement":[{"Effect":"Deny","Action":"s3:*","Resource":"*"}]}`
	mustPutGroupPolicy(t, client, "eng", "access", sampleDoc)
	mustPutGroupPolicy(t, client, "eng", "access", replacement)
	mustPutGroupPolicy(t, client, "eng", "audit", sampleDoc)

	out, err := client.GetGroupPolicy(ctx, &iam.GetGroupPolicyInput{
		GroupName: aws.String("eng"), PolicyName: aws.String("access")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.GroupName) != "eng" || aws.ToString(out.PolicyName) != "access" {
		t.Fatalf("GetGroupPolicy names = %q, %q", aws.ToString(out.GroupName), aws.ToString(out.PolicyName))
	}
	// The SDK passes the document through, so the test decodes it the way the driver does.
	if got, _ := url.PathUnescape(aws.ToString(out.PolicyDocument)); got != replacement {
		t.Fatalf("policy after replace = %q, want %q", got, replacement)
	}

	list, err := client.ListGroupPolicies(ctx, &iam.ListGroupPoliciesInput{GroupName: aws.String("eng")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(list.PolicyNames, ",") != "access,audit" || list.IsTruncated {
		t.Fatalf("ListGroupPolicies = %v truncated=%v", list.PolicyNames, list.IsTruncated)
	}

	if _, err := client.DeleteGroupPolicy(ctx, &iam.DeleteGroupPolicyInput{
		GroupName: aws.String("eng"), PolicyName: aws.String("access")}); err != nil {
		t.Fatal(err)
	}
	_, err = client.GetGroupPolicy(ctx, &iam.GetGroupPolicyInput{
		GroupName: aws.String("eng"), PolicyName: aws.String("access")})
	wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
}

// TestGroupPolicyErrors covers the refusals on the group policy actions. The group size
// limit is set low so that the sample document is over it.
func TestGroupPolicyErrors(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t, iamfake.WithGroupPolicySizeLimit(120))
	mustCreateGroup(t, client, "eng")
	mustPutGroupPolicy(t, client, "eng", "access", minimalDoc)

	cases := []struct {
		name   string
		call   func() error
		code   string
		status int
	}{
		{"put with a bad policy name", func() error {
			_, err := client.PutGroupPolicy(ctx, &iam.PutGroupPolicyInput{
				GroupName: aws.String("eng"), PolicyName: aws.String("bad name"), PolicyDocument: aws.String(minimalDoc)})
			return err
		}, "ValidationError", http.StatusBadRequest},
		{"put into a missing group", func() error {
			_, err := client.PutGroupPolicy(ctx, &iam.PutGroupPolicyInput{
				GroupName: aws.String("ghost"), PolicyName: aws.String("access"), PolicyDocument: aws.String(minimalDoc)})
			return err
		}, "NoSuchEntity", http.StatusNotFound},
		{"put a document that is not JSON", func() error {
			_, err := client.PutGroupPolicy(ctx, &iam.PutGroupPolicyInput{
				GroupName: aws.String("eng"), PolicyName: aws.String("access"), PolicyDocument: aws.String(`{"Statement":`)})
			return err
		}, "MalformedPolicyDocument", http.StatusBadRequest},
		{"put a document over the group size limit", func() error {
			_, err := client.PutGroupPolicy(ctx, &iam.PutGroupPolicyInput{
				GroupName: aws.String("eng"), PolicyName: aws.String("big"), PolicyDocument: aws.String(sampleDoc)})
			return err
		}, "LimitExceeded", http.StatusConflict},
		{"get a missing policy", func() error {
			_, err := client.GetGroupPolicy(ctx, &iam.GetGroupPolicyInput{
				GroupName: aws.String("eng"), PolicyName: aws.String("absent")})
			return err
		}, "NoSuchEntity", http.StatusNotFound},
		{"get with a bad policy name", func() error {
			_, err := client.GetGroupPolicy(ctx, &iam.GetGroupPolicyInput{
				GroupName: aws.String("eng"), PolicyName: aws.String("bad name")})
			return err
		}, "ValidationError", http.StatusBadRequest},
		{"get from a missing group", func() error {
			_, err := client.GetGroupPolicy(ctx, &iam.GetGroupPolicyInput{
				GroupName: aws.String("ghost"), PolicyName: aws.String("access")})
			return err
		}, "NoSuchEntity", http.StatusNotFound},
		{"delete a missing policy", func() error {
			_, err := client.DeleteGroupPolicy(ctx, &iam.DeleteGroupPolicyInput{
				GroupName: aws.String("eng"), PolicyName: aws.String("absent")})
			return err
		}, "NoSuchEntity", http.StatusNotFound},
		{"delete with a bad policy name", func() error {
			_, err := client.DeleteGroupPolicy(ctx, &iam.DeleteGroupPolicyInput{
				GroupName: aws.String("eng"), PolicyName: aws.String("bad name")})
			return err
		}, "ValidationError", http.StatusBadRequest},
		{"delete from a missing group", func() error {
			_, err := client.DeleteGroupPolicy(ctx, &iam.DeleteGroupPolicyInput{
				GroupName: aws.String("ghost"), PolicyName: aws.String("access")})
			return err
		}, "NoSuchEntity", http.StatusNotFound},
		{"list a missing group's policies", func() error {
			_, err := client.ListGroupPolicies(ctx, &iam.ListGroupPoliciesInput{GroupName: aws.String("ghost")})
			return err
		}, "NoSuchEntity", http.StatusNotFound},
		{"list with MaxItems 0", func() error {
			_, err := client.ListGroupPolicies(ctx, &iam.ListGroupPoliciesInput{
				GroupName: aws.String("eng"), MaxItems: aws.Int32(0)})
			return err
		}, "ValidationError", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantAPIError(t, tc.call(), tc.code, tc.status)
		})
	}
}

// TestGroupPolicySizeLimitIsFiveKiB checks the default group policy quota at its edge.
func TestGroupPolicySizeLimitIsFiveKiB(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateGroup(t, client, "eng")
	if _, err := client.PutGroupPolicy(ctx, &iam.PutGroupPolicyInput{
		GroupName: aws.String("eng"), PolicyName: aws.String("edge"), PolicyDocument: aws.String(docOfSize(5120)),
	}); err != nil {
		t.Fatalf("5120-byte document: %v", err)
	}
	_, err := client.PutGroupPolicy(ctx, &iam.PutGroupPolicyInput{
		GroupName: aws.String("eng"), PolicyName: aws.String("over"), PolicyDocument: aws.String(docOfSize(5121)),
	})
	wantAPIError(t, err, "LimitExceeded", http.StatusConflict)
}

func TestListGroupPoliciesPaginates(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateGroup(t, client, "eng")
	for _, name := range []string{"charlie", "alpha", "bravo"} {
		mustPutGroupPolicy(t, client, "eng", name, sampleDoc)
	}

	var seen []string
	var marker *string
	for page := 0; ; page++ {
		if page > 10 {
			t.Fatal("pagination did not terminate")
		}
		out, err := client.ListGroupPolicies(ctx, &iam.ListGroupPoliciesInput{
			GroupName: aws.String("eng"), MaxItems: aws.Int32(1), Marker: marker})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.PolicyNames) > 1 {
			t.Fatalf("page holds %d names, want at most 1", len(out.PolicyNames))
		}
		seen = append(seen, out.PolicyNames...)
		if !out.IsTruncated {
			break
		}
		marker = out.Marker
	}
	if got := strings.Join(seen, ","); got != "alpha,bravo,charlie" {
		t.Fatalf("paged group policies = %s, want alpha,bravo,charlie", got)
	}
}

// TestDeleteUserRefusedByGroupsAndAttachedPolicies checks the two new DeleteUser refusals,
// in the order IAM reports them, and that the user goes once both are cleared.
func TestDeleteUserRefusedByGroupsAndAttachedPolicies(t *testing.T) {
	ctx := context.Background()
	_, client := authedServer(t)
	mustCreateUser(t, client, "alice")
	mustCreateGroup(t, client, "eng")
	mustAddToGroup(t, client, "eng", "alice")
	mustCreatePolicy(t, client, "reader")
	if _, err := client.AttachUserPolicy(ctx, &iam.AttachUserPolicyInput{
		UserName: aws.String("alice"), PolicyArn: aws.String(readerARN)}); err != nil {
		t.Fatal(err)
	}

	// Group membership is reported before the attached policy.
	_, err := client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")})
	wantAPIError(t, err, "DeleteConflict", http.StatusConflict)
	if !strings.Contains(err.Error(), "must remove user from groups first") {
		t.Fatalf("DeleteUser error = %v, want the group conflict first", err)
	}

	if _, err := client.RemoveUserFromGroup(ctx, &iam.RemoveUserFromGroupInput{
		GroupName: aws.String("eng"), UserName: aws.String("alice")}); err != nil {
		t.Fatal(err)
	}
	_, err = client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")})
	wantAPIError(t, err, "DeleteConflict", http.StatusConflict)
	if !strings.Contains(err.Error(), "must detach all policies first") {
		t.Fatalf("DeleteUser error = %v, want the attached-policy conflict", err)
	}

	if _, err := client.DetachUserPolicy(ctx, &iam.DetachUserPolicyInput{
		UserName: aws.String("alice"), PolicyArn: aws.String(readerARN)}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")}); err != nil {
		t.Fatalf("DeleteUser after cleanup: %v", err)
	}
}
