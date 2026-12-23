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
	"net/url"
	"strings"
	"testing"
)

// TestParseMemberListOrdersEntriesByIndex checks that entries come back by index, not by
// the order of the parameters or their text, so index 10 follows index 2.
func TestParseMemberListOrdersEntriesByIndex(t *testing.T) {
	p := url.Values{
		"Tags.member.10.Key": {"ten"}, "Tags.member.10.Value": {"x"},
		"Tags.member.2.Key": {"two"}, "Tags.member.2.Value": {"y"},
		"Tags.member.1.Key": {"one"}, "Tags.member.1.Value": {"z"},
		"Action": {"TagUser"},
	}
	entries, aerr := parseMemberList(p, "Tags", "Key", "Value")
	if aerr != nil {
		t.Fatal(aerr)
	}
	var keys []string
	for _, e := range entries {
		keys = append(keys, e["Key"])
	}
	if got := strings.Join(keys, ","); got != "one,two,ten" {
		t.Fatalf("entries in order %s, want one,two,ten", got)
	}
	if entries[2]["Value"] != "x" {
		t.Fatalf("entry at index 10 has value %q, want x", entries[2]["Value"])
	}
}

// TestParseMemberListBareValues checks a list of plain values, such as TagKeys.member.N.
func TestParseMemberListBareValues(t *testing.T) {
	p := url.Values{"TagKeys.member.2": {"b"}, "TagKeys.member.1": {"a"}}
	entries, aerr := parseMemberList(p, "TagKeys")
	if aerr != nil {
		t.Fatal(aerr)
	}
	if len(entries) != 2 || entries[0][""] != "a" || entries[1][""] != "b" {
		t.Fatalf("entries = %v, want a then b", entries)
	}
}

// TestParseMemberListIgnoresOtherParameters checks that a request with no entries of the
// list, including an empty list sent as a bare name, parses to no entries.
func TestParseMemberListIgnoresOtherParameters(t *testing.T) {
	p := url.Values{"Tags": {""}, "TagKeys": {""}, "Action": {"TagUser"}}
	entries, aerr := parseMemberList(p, "Tags", "Key", "Value")
	if aerr != nil {
		t.Fatal(aerr)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %v, want none", entries)
	}
}
