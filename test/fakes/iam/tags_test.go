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
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	iamfake "sigs.k8s.io/vsphere-cosi-driver/test/fakes/iam"
)

// tagPage is one page of a tag listing, reduced to what the tests check.
type tagPage struct {
	tags      []iamtypes.Tag
	truncated bool
	marker    *string
}

// tagTarget is an entity that takes tags: a user, or a managed policy. The two follow the
// same rules, so the tag tests run once for each.
type tagTarget struct {
	kind    string
	missing string // an identifier that names no entity
	create  func(t *testing.T, srv *iamfake.Server, client *iam.Client) string
	tag     func(client *iam.Client, id string, tags []iamtypes.Tag) error
	untag   func(client *iam.Client, id string, keys []string) error
	list    func(client *iam.Client, id string, args listArgs) (tagPage, error)
	stored  func(srv *iamfake.Server, id string) map[string]string
}

// tagsOf builds tags from alternating keys and values.
func tagsOf(kv ...string) []iamtypes.Tag {
	var tags []iamtypes.Tag
	for i := 0; i+1 < len(kv); i += 2 {
		tags = append(tags, iamtypes.Tag{Key: aws.String(kv[i]), Value: aws.String(kv[i+1])})
	}
	return tags
}

// formatTags renders tags as key=value pairs, in the order given.
func formatTags(tags []iamtypes.Tag) string {
	var parts []string
	for _, tg := range tags {
		parts = append(parts, aws.ToString(tg.Key)+"="+aws.ToString(tg.Value))
	}
	return strings.Join(parts, ",")
}

var tagTargets = []tagTarget{
	{
		kind:    "user",
		missing: "ghost",
		create: func(t *testing.T, _ *iamfake.Server, client *iam.Client) string {
			mustCreateUser(t, client, "owner")
			return "owner"
		},
		tag: func(c *iam.Client, id string, tags []iamtypes.Tag) error {
			_, err := c.TagUser(context.Background(), &iam.TagUserInput{UserName: aws.String(id), Tags: tags})
			return err
		},
		untag: func(c *iam.Client, id string, keys []string) error {
			_, err := c.UntagUser(context.Background(), &iam.UntagUserInput{UserName: aws.String(id), TagKeys: keys})
			return err
		},
		list: func(c *iam.Client, id string, args listArgs) (tagPage, error) {
			out, err := c.ListUserTags(context.Background(), &iam.ListUserTagsInput{
				UserName: aws.String(id), MaxItems: args.maxItems, Marker: args.marker})
			if err != nil {
				return tagPage{}, err
			}
			return tagPage{tags: out.Tags, truncated: out.IsTruncated, marker: out.Marker}, nil
		},
		stored: func(srv *iamfake.Server, id string) map[string]string { return srv.UserTags(id) },
	},
	{
		kind:    "managed policy",
		missing: "arn:aws:iam::000000000000:policy/ghost",
		create: func(t *testing.T, _ *iamfake.Server, client *iam.Client) string {
			return mustCreatePolicy(t, client, "owner")
		},
		tag: func(c *iam.Client, id string, tags []iamtypes.Tag) error {
			_, err := c.TagPolicy(context.Background(), &iam.TagPolicyInput{PolicyArn: aws.String(id), Tags: tags})
			return err
		},
		untag: func(c *iam.Client, id string, keys []string) error {
			_, err := c.UntagPolicy(context.Background(), &iam.UntagPolicyInput{PolicyArn: aws.String(id), TagKeys: keys})
			return err
		},
		list: func(c *iam.Client, id string, args listArgs) (tagPage, error) {
			out, err := c.ListPolicyTags(context.Background(), &iam.ListPolicyTagsInput{
				PolicyArn: aws.String(id), MaxItems: args.maxItems, Marker: args.marker})
			if err != nil {
				return tagPage{}, err
			}
			return tagPage{tags: out.Tags, truncated: out.IsTruncated, marker: out.Marker}, nil
		},
		stored: func(srv *iamfake.Server, id string) map[string]string { return srv.PolicyTags(id) },
	},
}

// TestTagTargetsSetOverwriteAndList checks that tags list in key order, and that setting a
// key that exists overwrites it without adding one.
func TestTagTargetsSetOverwriteAndList(t *testing.T) {
	for _, target := range tagTargets {
		t.Run(target.kind, func(t *testing.T) {
			srv, client := authedServer(t)
			id := target.create(t, srv, client)
			if err := target.tag(client, id, tagsOf("team", "eng", "cost", "42", "env", "dev")); err != nil {
				t.Fatal(err)
			}
			page, err := target.list(client, id, listArgs{})
			if err != nil {
				t.Fatal(err)
			}
			if got := formatTags(page.tags); got != "cost=42,env=dev,team=eng" {
				t.Fatalf("listed %s, want the keys in order", got)
			}

			if err := target.tag(client, id, tagsOf("env", "prod")); err != nil {
				t.Fatal(err)
			}
			page, err = target.list(client, id, listArgs{})
			if err != nil {
				t.Fatal(err)
			}
			if got := formatTags(page.tags); got != "cost=42,env=prod,team=eng" {
				t.Fatalf("listed %s after overwrite, want env replaced and nothing added", got)
			}
			want := map[string]string{"cost": "42", "env": "prod", "team": "eng"}
			if got := target.stored(srv, id); !maps.Equal(got, want) {
				t.Fatalf("stored tags = %v, want %v", got, want)
			}
		})
	}
}

func TestTagTargetsUntag(t *testing.T) {
	for _, target := range tagTargets {
		t.Run(target.kind, func(t *testing.T) {
			srv, client := authedServer(t)
			id := target.create(t, srv, client)
			if err := target.tag(client, id, tagsOf("a", "1", "b", "2", "c", "3")); err != nil {
				t.Fatal(err)
			}
			// A key the entity does not have is ignored.
			if err := target.untag(client, id, []string{"a", "absent"}); err != nil {
				t.Fatalf("untag: %v", err)
			}
			want := map[string]string{"b": "2", "c": "3"}
			if got := target.stored(srv, id); !maps.Equal(got, want) {
				t.Fatalf("stored tags = %v, want %v", got, want)
			}
			wantAPIError(t, target.untag(client, target.missing, []string{"a"}), "NoSuchEntity", http.StatusNotFound)
			if got := target.stored(srv, target.missing); got != nil {
				t.Fatalf("stored tags for a missing entity = %v, want nil", got)
			}
		})
	}
}

// TestTagTargetsPaginateTags walks the tag listing one tag at a time, in key order.
func TestTagTargetsPaginateTags(t *testing.T) {
	for _, target := range tagTargets {
		t.Run(target.kind, func(t *testing.T) {
			srv, client := authedServer(t)
			id := target.create(t, srv, client)
			if err := target.tag(client, id, tagsOf("delta", "4", "alpha", "1", "charlie", "3", "bravo", "2")); err != nil {
				t.Fatal(err)
			}

			var seen []string
			var marker *string
			for page := 0; ; page++ {
				if page > 10 {
					t.Fatal("pagination did not terminate")
				}
				out, err := target.list(client, id, listArgs{maxItems: aws.Int32(1), marker: marker})
				if err != nil {
					t.Fatal(err)
				}
				if len(out.tags) > 1 {
					t.Fatalf("page holds %d tags, want at most 1", len(out.tags))
				}
				for _, tg := range out.tags {
					seen = append(seen, aws.ToString(tg.Key))
				}
				if !out.truncated {
					break
				}
				marker = out.marker
			}
			if got := strings.Join(seen, ","); got != "alpha,bravo,charlie,delta" {
				t.Fatalf("paged keys = %s, want alpha,bravo,charlie,delta", got)
			}
			_, err := target.list(client, id, listArgs{maxItems: aws.Int32(0)})
			wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
		})
	}
}

// TestTagTargetsQuota checks the per-entity tag limit. A request that would go over it
// changes nothing, and overwriting an existing key does not count against it.
func TestTagTargetsQuota(t *testing.T) {
	for _, target := range tagTargets {
		t.Run(target.kind, func(t *testing.T) {
			srv, client := authedServer(t, iamfake.WithTagsPerEntity(2))
			id := target.create(t, srv, client)
			if err := target.tag(client, id, tagsOf("a", "1", "b", "2")); err != nil {
				t.Fatal(err)
			}

			wantAPIError(t, target.tag(client, id, tagsOf("c", "3")), "LimitExceeded", http.StatusConflict)
			// Overwriting a is fine, but c and d are new and would take the count past the
			// limit, so the whole request is refused and a is not changed either.
			wantAPIError(t, target.tag(client, id, tagsOf("a", "9", "c", "3", "d", "4")),
				"LimitExceeded", http.StatusConflict)
			if want, got := (map[string]string{"a": "1", "b": "2"}), target.stored(srv, id); !maps.Equal(got, want) {
				t.Fatalf("stored tags = %v after refused requests, want %v", got, want)
			}

			if err := target.tag(client, id, tagsOf("a", "9")); err != nil {
				t.Fatalf("overwrite at the limit: %v", err)
			}
			if err := target.untag(client, id, []string{"b"}); err != nil {
				t.Fatal(err)
			}
			if err := target.tag(client, id, tagsOf("c", "3")); err != nil {
				t.Fatalf("tag after freeing a slot: %v", err)
			}
		})
	}
}

// TestTagTargetsLengthLimits checks the key and value length limits. Lengths count
// characters, so 128 accented letters are a valid key even though they are 256 bytes.
func TestTagTargetsLengthLimits(t *testing.T) {
	for _, target := range tagTargets {
		t.Run(target.kind, func(t *testing.T) {
			srv, client := authedServer(t)
			id := target.create(t, srv, client)
			cases := []struct {
				name  string
				key   string
				value string
				ok    bool
			}{
				{"key of 128 characters", strings.Repeat("k", 128), "v", true},
				{"key of 129 characters", strings.Repeat("k", 129), "v", false},
				{"128 accented letters", strings.Repeat("é", 128), "v", true},
				{"value of 256 characters", "k", strings.Repeat("v", 256), true},
				{"value of 257 characters", "k", strings.Repeat("v", 257), false},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					err := target.tag(client, id, tagsOf(tc.key, tc.value))
					if tc.ok {
						if err != nil {
							t.Fatalf("TagUser: %v", err)
						}
						return
					}
					wantAPIError(t, err, "ValidationError", http.StatusBadRequest)
				})
			}
			wantAPIError(t, target.untag(client, id, []string{strings.Repeat("k", 129)}),
				"ValidationError", http.StatusBadRequest)
		})
	}
}

// TestTagTargetsMissingEntity checks that every tag action on a missing entity is
// NoSuchEntity.
func TestTagTargetsMissingEntity(t *testing.T) {
	for _, target := range tagTargets {
		t.Run(target.kind, func(t *testing.T) {
			srv, client := authedServer(t)
			wantAPIError(t, target.tag(client, target.missing, tagsOf("a", "1")), "NoSuchEntity", http.StatusNotFound)
			wantAPIError(t, target.untag(client, target.missing, []string{"a"}), "NoSuchEntity", http.StatusNotFound)
			_, err := target.list(client, target.missing, listArgs{})
			wantAPIError(t, err, "NoSuchEntity", http.StatusNotFound)
			if got := target.stored(srv, target.missing); got != nil {
				t.Fatalf("stored tags for a missing entity = %v, want nil", got)
			}
		})
	}
}

// TestTagPolicyAndUntagPolicy covers the managed policy tag actions by ARN.
func TestTagPolicyAndUntagPolicy(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	arn := mustCreatePolicy(t, client, "reader")

	if _, err := client.TagPolicy(ctx, &iam.TagPolicyInput{
		PolicyArn: aws.String(arn), Tags: tagsOf("owner", "ops", "env", "prod"),
	}); err != nil {
		t.Fatal(err)
	}
	list, err := client.ListPolicyTags(ctx, &iam.ListPolicyTagsInput{PolicyArn: aws.String(arn)})
	if err != nil {
		t.Fatal(err)
	}
	if got := formatTags(list.Tags); got != "env=prod,owner=ops" || list.IsTruncated {
		t.Fatalf("ListPolicyTags = %s truncated=%v, want env then owner", got, list.IsTruncated)
	}

	if _, err := client.UntagPolicy(ctx, &iam.UntagPolicyInput{
		PolicyArn: aws.String(arn), TagKeys: []string{"env", "absent"},
	}); err != nil {
		t.Fatal(err)
	}
	if want, got := (map[string]string{"owner": "ops"}), srv.PolicyTags(arn); !maps.Equal(got, want) {
		t.Fatalf("PolicyTags = %v, want %v", got, want)
	}
	if got := srv.PolicyTags("arn:aws:iam::000000000000:policy/ghost"); got != nil {
		t.Fatalf("PolicyTags(ghost) = %v, want nil", got)
	}
}

// TestTagUserAndUntagUser covers the user tag actions by name.
func TestTagUserAndUntagUser(t *testing.T) {
	ctx := context.Background()
	srv, client := authedServer(t)
	mustCreateUser(t, client, "alice")

	if _, err := client.TagUser(ctx, &iam.TagUserInput{
		UserName: aws.String("alice"), Tags: tagsOf("team", "eng"),
	}); err != nil {
		t.Fatal(err)
	}
	if want, got := (map[string]string{"team": "eng"}), srv.UserTags("alice"); !maps.Equal(got, want) {
		t.Fatalf("UserTags = %v, want %v", got, want)
	}
	if _, err := client.UntagUser(ctx, &iam.UntagUserInput{
		UserName: aws.String("alice"), TagKeys: []string{"team"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := srv.UserTags("alice"); len(got) != 0 {
		t.Fatalf("UserTags after untag = %v, want none", got)
	}
}

// TestMalformedMemberListsAreValidationErrors sends member lists the SDK never builds, as
// raw forms, and checks that each one is refused with a ValidationError before anything
// changes. The server has no credential here, so the forms need no signature.
func TestMalformedMemberListsAreValidationErrors(t *testing.T) {
	srv := iamfake.New(t)
	client := srv.SDKClient("unused", "unused")
	mustCreateUser(t, client, "alice")
	arn := mustCreatePolicy(t, client, "reader")

	cases := []struct {
		name   string
		action string
		form   url.Values
	}{
		{"non-numeric index", "TagUser",
			url.Values{"Tags.member.x.Key": {"k"}, "Tags.member.x.Value": {"v"}}},
		{"zero index", "TagUser",
			url.Values{"Tags.member.0.Key": {"k"}, "Tags.member.0.Value": {"v"}}},
		{"index with a leading zero", "TagUser",
			url.Values{"Tags.member.01.Key": {"k"}, "Tags.member.01.Value": {"v"}}},
		{"negative index", "TagUser",
			url.Values{"Tags.member.-1.Key": {"k"}, "Tags.member.-1.Value": {"v"}}},
		{"empty index", "TagUser",
			url.Values{"Tags.member..Key": {"k"}, "Tags.member..Value": {"v"}}},
		{"index too large for an int", "TagUser",
			url.Values{"Tags.member.99999999999999999999.Key": {"k"}, "Tags.member.99999999999999999999.Value": {"v"}}},
		{"unknown field", "TagUser",
			url.Values{"Tags.member.1.Name": {"k"}, "Tags.member.1.Value": {"v"}}},
		{"field with a further dot", "TagUser",
			url.Values{"Tags.member.1.Key.more": {"k"}, "Tags.member.1.Value": {"v"}}},
		{"value missing", "TagUser",
			url.Values{"Tags.member.1.Key": {"k"}}},
		{"parameter repeated", "TagUser",
			url.Values{"Tags.member.1.Key": {"a", "b"}, "Tags.member.1.Value": {"v"}}},
		{"bare index where a pair is required", "TagUser",
			url.Values{"Tags.member.1": {"k"}}},
		{"field on a bare key list", "UntagUser",
			url.Values{"TagKeys.member.1.Key": {"k"}}},
		{"trailing dot on a bare key list", "UntagUser",
			url.Values{"TagKeys.member.1.": {"k"}}},
		{"zero index on a policy tag list", "TagPolicy",
			url.Values{"PolicyArn": {arn}, "Tags.member.0.Key": {"k"}, "Tags.member.0.Value": {"v"}}},
		{"bad index on a policy untag list", "UntagPolicy",
			url.Values{"PolicyArn": {arn}, "TagKeys.member.x": {"k"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{"Action": {tc.action}, "UserName": {"alice"}}
			for k, v := range tc.form {
				form[k] = v
			}
			status, body := postForm(t, srv, form, nil)
			if status != http.StatusBadRequest || !strings.Contains(body, "<Code>ValidationError</Code>") {
				t.Fatalf("status=%d body=%s, want 400 ValidationError", status, body)
			}
		})
	}
	if got := srv.UserTags("alice"); len(got) != 0 {
		t.Fatalf("a refused request changed the tags: %v", got)
	}

	// A well-formed raw list is accepted.
	status, body := postForm(t, srv, url.Values{
		"Action": {"TagUser"}, "UserName": {"alice"},
		"Tags.member.1.Key": {"team"}, "Tags.member.1.Value": {"eng"},
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("well-formed TagUser: status=%d body=%s", status, body)
	}
	if got := srv.UserTags("alice")["team"]; got != "eng" {
		t.Fatalf("team tag = %q after a well-formed raw list, want eng", got)
	}
}

// TestTagEntriesApplyInIndexOrder sends two entries for one key, out of order on the wire.
// The entry with the higher index is applied last, so its value is the one kept.
func TestTagEntriesApplyInIndexOrder(t *testing.T) {
	srv := iamfake.New(t)
	mustCreateUser(t, srv.SDKClient("unused", "unused"), "alice")

	status, body := postForm(t, srv, url.Values{
		"Action": {"TagUser"}, "UserName": {"alice"},
		"Tags.member.2.Key": {"k"}, "Tags.member.2.Value": {"second"},
		"Tags.member.1.Key": {"k"}, "Tags.member.1.Value": {"first"},
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := srv.UserTags("alice")["k"]; got != "second" {
		t.Fatalf("k = %q, want second, the entry with the higher index", got)
	}
}
