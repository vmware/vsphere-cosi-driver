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
	"encoding/xml"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// tagXML is the Tag element of the tag listings.
type tagXML struct {
	Key   string `xml:"Key"`
	Value string `xml:"Value"`
}

type listUserTagsResult struct {
	XMLName     xml.Name `xml:"ListUserTagsResult"`
	Tags        []tagXML `xml:"Tags>member"`
	IsTruncated bool     `xml:"IsTruncated"`
	Marker      string   `xml:"Marker,omitempty"`
}

type listPolicyTagsResult struct {
	XMLName     xml.Name `xml:"ListPolicyTagsResult"`
	Tags        []tagXML `xml:"Tags>member"`
	IsTruncated bool     `xml:"IsTruncated"`
	Marker      string   `xml:"Marker,omitempty"`
}

// tagUser sets tags on a user. A key the user already has is overwritten.
func (s *Server) tagUser(p url.Values) *apiError {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	tags, aerr := s.applyTags(u.tags, p, "TagsPerUser")
	if aerr != nil {
		return aerr
	}
	u.tags = tags
	return nil
}

// untagUser removes tags by key. A key the user does not have is ignored.
func (s *Server) untagUser(p url.Values) *apiError {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	keys, aerr := tagKeysParam(p)
	if aerr != nil {
		return aerr
	}
	for _, k := range keys {
		delete(u.tags, k)
	}
	return nil
}

// listUserTags pages through a user's tags, ordered by key.
func (s *Server) listUserTags(p url.Values) (*listUserTagsResult, *apiError) {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := pageTags(u.tags, p)
	if aerr != nil {
		return nil, aerr
	}
	return &listUserTagsResult{Tags: page, IsTruncated: truncated, Marker: marker}, nil
}

// tagPolicy sets tags on a managed policy, with the rules for user tags.
func (s *Server) tagPolicy(p url.Values) *apiError {
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return aerr
	}
	tags, aerr := s.applyTags(mp.tags, p, "TagsPerPolicy")
	if aerr != nil {
		return aerr
	}
	mp.tags = tags
	return nil
}

// untagPolicy removes tags from a managed policy by key.
func (s *Server) untagPolicy(p url.Values) *apiError {
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return aerr
	}
	keys, aerr := tagKeysParam(p)
	if aerr != nil {
		return aerr
	}
	for _, k := range keys {
		delete(mp.tags, k)
	}
	return nil
}

// listPolicyTags pages through a managed policy's tags, ordered by key.
func (s *Server) listPolicyTags(p url.Values) (*listPolicyTagsResult, *apiError) {
	mp, aerr := s.findPolicy(p.Get("PolicyArn"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := pageTags(mp.tags, p)
	if aerr != nil {
		return nil, aerr
	}
	return &listPolicyTagsResult{Tags: page, IsTruncated: truncated, Marker: marker}, nil
}

// applyTags returns the tag set that a TagUser or TagPolicy request leaves behind. Every
// entry is checked before the result is returned, so a request that fails changes
// nothing. Entries apply in index order, so a later entry for a key wins.
func (s *Server) applyTags(current map[string]string, p url.Values, quota string) (map[string]string, *apiError) {
	entries, aerr := parseMemberList(p, "Tags", "Key", "Value")
	if aerr != nil {
		return nil, aerr
	}
	next := make(map[string]string, len(current)+len(entries))
	maps.Copy(next, current)
	for _, e := range entries {
		if aerr := validateTagKey(e["Key"]); aerr != nil {
			return nil, aerr
		}
		if aerr := validateTagValue(e["Value"]); aerr != nil {
			return nil, aerr
		}
		next[e["Key"]] = e["Value"]
	}
	if len(next) > s.maxTags {
		return nil, errf("LimitExceeded", "Cannot exceed quota for %s: %d", quota, s.maxTags)
	}
	return next, nil
}

// tagKeysParam reads the TagKeys list of an untag request and checks each key.
func tagKeysParam(p url.Values) ([]string, *apiError) {
	entries, aerr := parseMemberList(p, "TagKeys")
	if aerr != nil {
		return nil, aerr
	}
	keys := make([]string, 0, len(entries))
	for _, e := range entries {
		if aerr := validateTagKey(e[""]); aerr != nil {
			return nil, aerr
		}
		keys = append(keys, e[""])
	}
	return keys, nil
}

// pageTags returns one page of a tag set, ordered by key.
func pageTags(tags map[string]string, p url.Values) ([]tagXML, bool, string, *apiError) {
	page, truncated, marker, aerr := paginate(sortedKeys(tags), func(k string) string { return k }, p)
	if aerr != nil {
		return nil, false, "", aerr
	}
	out := make([]tagXML, 0, len(page))
	for _, k := range page {
		out = append(out, tagXML{Key: k, Value: tags[k]})
	}
	return out, truncated, marker, nil
}

// parseMemberList reads an indexed list parameter and returns its entries ordered by
// index. The list Tags, for example, arrives as Tags.member.N.Key and Tags.member.N.Value.
// Each entry maps every name in fields to the value sent for it. With no fields the list
// holds bare values, as TagKeys.member.N does, and each entry maps the name "" to its value.
//
// An index must be a positive integer written without leading zeros. Every entry must
// carry every field. Any other parameter with the list's prefix is malformed, and so is a
// parameter that repeats. Each of those is a ValidationError. Parameters that do not carry
// the prefix are not part of the list and are ignored.
func parseMemberList(p url.Values, list string, fields ...string) ([]map[string]string, *apiError) {
	names := fields
	if len(names) == 0 {
		names = []string{""}
	}
	prefix := list + ".member."
	byIndex := map[int]map[string]string{}
	for _, param := range sortedKeys(p) {
		if !strings.HasPrefix(param, prefix) {
			continue
		}
		index, field, dotted := strings.Cut(strings.TrimPrefix(param, prefix), ".")
		n, err := strconv.Atoi(index)
		if err != nil || n < 1 || strconv.Itoa(n) != index {
			return nil, errf("ValidationError", "Index in %s must be a positive integer.", param)
		}
		if dotted != (len(fields) > 0) || !slices.Contains(names, field) || len(p[param]) != 1 {
			return nil, errf("ValidationError", "Invalid list parameter %s.", param)
		}
		if byIndex[n] == nil {
			byIndex[n] = map[string]string{}
		}
		byIndex[n][field] = p[param][0]
	}

	indexes := make([]int, 0, len(byIndex))
	for n := range byIndex {
		indexes = append(indexes, n)
	}
	slices.Sort(indexes)
	entries := make([]map[string]string, 0, len(indexes))
	for _, n := range indexes {
		for _, name := range names {
			if _, ok := byIndex[n][name]; !ok {
				return nil, errf("ValidationError", "Missing parameter %s.member.%d.%s.", list, n, name)
			}
		}
		entries = append(entries, byIndex[n])
	}
	return entries, nil
}
