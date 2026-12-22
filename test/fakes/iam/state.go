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
	"crypto/rand"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	timeLayout              = "2006-01-02T15:04:05Z"
	defaultMaxItems         = 100
	maxItemsLimit           = 1000
	accessKeyStatusActive   = "Active"
	accessKeyStatusInactive = "Inactive"

	alphaNumUpper  = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	secretAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	hexAlphabet    = "0123456789abcdef"
)

// user is an IAM user. Policies are keyed by name, and tags by tag key.
type user struct {
	name     string
	path     string
	id       string
	created  time.Time
	policies map[string]string
	tags     map[string]string
}

// accessKey is an access key. seq orders keys by creation.
type accessKey struct {
	id      string
	secret  string
	user    string
	status  string
	created time.Time
	seq     uint64
}

// managedPolicy is a customer managed policy with its one version, v1. The server keys
// policies by ARN. Attachments live on the policy, in sets keyed by user name and by
// group name, so DeletePolicy can check them in one place.
type managedPolicy struct {
	name        string
	path        string
	arn         string
	id          string
	description string
	document    string
	created     time.Time
	users       map[string]bool
	groups      map[string]bool
	tags        map[string]string
}

// group is an IAM group. Members are keyed by user name, and inline policies by policy
// name. Managed policies attached to a group are recorded on the policy.
type group struct {
	name     string
	path     string
	arn      string
	id       string
	created  time.Time
	members  map[string]bool
	policies map[string]string
}

// userXML is the User element shared by CreateUser, GetUser and ListUsers.
type userXML struct {
	Path       string `xml:"Path"`
	UserName   string `xml:"UserName"`
	UserID     string `xml:"UserId"`
	Arn        string `xml:"Arn"`
	CreateDate string `xml:"CreateDate"`
}

// accessKeyXML is the AccessKey element returned by CreateAccessKey. Only that
// response carries the secret.
type accessKeyXML struct {
	UserName        string `xml:"UserName"`
	AccessKeyID     string `xml:"AccessKeyId"`
	Status          string `xml:"Status"`
	SecretAccessKey string `xml:"SecretAccessKey"`
	CreateDate      string `xml:"CreateDate"`
}

// accessKeyMetaXML is the AccessKeyMetadata element returned by ListAccessKeys.
type accessKeyMetaXML struct {
	UserName    string `xml:"UserName"`
	AccessKeyID string `xml:"AccessKeyId"`
	Status      string `xml:"Status"`
	CreateDate  string `xml:"CreateDate"`
}

func (s *Server) nextSeq() uint64 {
	s.seq++
	return s.seq
}

// findUser returns the named user, or the NoSuchEntity error IAM returns for one that
// does not exist. The caller must hold s.mu.
func (s *Server) findUser(name string) (*user, *apiError) {
	if aerr := validateUserName(name); aerr != nil {
		return nil, aerr
	}
	u, ok := s.users[name]
	if !ok {
		return nil, errf("NoSuchEntity", "The user with name %s cannot be found.", name)
	}
	return u, nil
}

// sortedUsers returns every user ordered by name, the order ListUsers pages through.
// The caller must hold s.mu.
func (s *Server) sortedUsers() []*user {
	users := make([]*user, 0, len(s.users))
	for _, u := range s.users {
		users = append(users, u)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].name < users[j].name })
	return users
}

// userKeys returns a user's access keys in creation order. The caller must hold s.mu.
func (s *Server) userKeys(userName string) []*accessKey {
	var keys []*accessKey
	for _, k := range s.keys {
		if k.user == userName {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].seq < keys[j].seq })
	return keys
}

// findUserKey returns an access key owned by userName. IAM reports a key that belongs
// to someone else the same way as one that does not exist. The caller must hold s.mu.
func (s *Server) findUserKey(userName, id string) (*accessKey, *apiError) {
	k, ok := s.keys[id]
	if !ok || k.user != userName {
		return nil, errf("NoSuchEntity", "The Access Key with id %s cannot be found.", id)
	}
	return k, nil
}

// findGroup returns the named group, or the NoSuchEntity error IAM returns for one that
// does not exist. The caller must hold s.mu.
func (s *Server) findGroup(name string) (*group, *apiError) {
	if aerr := validateGroupName(name); aerr != nil {
		return nil, aerr
	}
	g, ok := s.groups[name]
	if !ok {
		return nil, errf("NoSuchEntity", "The group with name %s cannot be found.", name)
	}
	return g, nil
}

// findPolicy returns the managed policy with this ARN, or NoSuchEntity. The caller must
// hold s.mu.
func (s *Server) findPolicy(arn string) (*managedPolicy, *apiError) {
	mp, ok := s.managed[arn]
	if !ok {
		return nil, errf("NoSuchEntity", "Policy %s was not found.", arn)
	}
	return mp, nil
}

// sortedGroups returns every group ordered by name. The caller must hold s.mu.
func (s *Server) sortedGroups() []*group {
	groups := make([]*group, 0, len(s.groups))
	for _, g := range s.groups {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].name < groups[j].name })
	return groups
}

// sortedManagedPolicies returns every managed policy ordered by name. The caller must
// hold s.mu.
func (s *Server) sortedManagedPolicies() []*managedPolicy {
	policies := make([]*managedPolicy, 0, len(s.managed))
	for _, mp := range s.managed {
		policies = append(policies, mp)
	}
	sort.Slice(policies, func(i, j int) bool { return policies[i].name < policies[j].name })
	return policies
}

// groupsOf returns the groups a user belongs to, ordered by name. The caller must hold
// s.mu.
func (s *Server) groupsOf(userName string) []*group {
	var out []*group
	for _, g := range s.sortedGroups() {
		if g.members[userName] {
			out = append(out, g)
		}
	}
	return out
}

// attachedToUser returns the managed policies attached to a user, ordered by name. The
// caller must hold s.mu.
func (s *Server) attachedToUser(userName string) []*managedPolicy {
	var out []*managedPolicy
	for _, mp := range s.sortedManagedPolicies() {
		if mp.users[userName] {
			out = append(out, mp)
		}
	}
	return out
}

// attachedToGroup returns the managed policies attached to a group, ordered by name. The
// caller must hold s.mu.
func (s *Server) attachedToGroup(groupName string) []*managedPolicy {
	var out []*managedPolicy
	for _, mp := range s.sortedManagedPolicies() {
		if mp.groups[groupName] {
			out = append(out, mp)
		}
	}
	return out
}

// sortedKeys returns the keys of m in ascending order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// pathPrefixParam returns the PathPrefix filter of a list request. IAM defaults it to
// "/", which every path starts with.
func pathPrefixParam(p url.Values) string {
	if prefix := p.Get("PathPrefix"); prefix != "" {
		return prefix
	}
	return "/"
}

func sortedPolicyNames(u *user) []string {
	names := make([]string, 0, len(u.policies))
	for name := range u.policies {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *Server) xmlUser(u *user) userXML {
	return userXML{
		Path:       u.path,
		UserName:   u.name,
		UserID:     u.id,
		Arn:        fmt.Sprintf("arn:aws:iam::%s:user%s%s", s.accountID, u.path, u.name),
		CreateDate: u.created.UTC().Format(timeLayout),
	}
}

// keySortKey gives access keys a string sort key that orders like their creation
// sequence. Pagination compares keys as strings.
func keySortKey(k *accessKey) string {
	return fmt.Sprintf("%020d", k.seq)
}

// paginate returns one page of items sorted by key. MaxItems defaults to 100 and is
// limited to 1000, as in IAM. Marker is the key of the last item on a truncated page,
// and the next page starts after it.
func paginate[T any](items []T, key func(T) string, p url.Values) ([]T, bool, string, *apiError) {
	maxItems := defaultMaxItems
	if raw := p.Get("MaxItems"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxItemsLimit {
			return nil, false, "", errf("ValidationError",
				"Value '%s' at 'maxItems' failed to satisfy constraint: must be between 1 and %d",
				raw, maxItemsLimit)
		}
		maxItems = n
	}
	start := 0
	if m := p.Get("Marker"); m != "" {
		start = sort.Search(len(items), func(i int) bool { return key(items[i]) > m })
	}
	end := min(start+maxItems, len(items))
	truncated := end < len(items)
	marker := ""
	if truncated {
		marker = key(items[end-1])
	}
	return items[start:end], truncated, marker, nil
}

// encodePolicy URL-encodes a policy document the way IAM returns it. The SDK passes
// the value through unchanged, and the driver decodes it, so the encoding must
// round-trip exactly.
func encodePolicy(doc string) string {
	return strings.ReplaceAll(url.QueryEscape(doc), "+", "%20")
}

// randomString returns n characters drawn from alphabet, using crypto/rand.
func randomString(alphabet string, n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("iamfake: reading random bytes: %v", err))
	}
	out := make([]byte, n)
	for i, b := range buf {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out)
}

func newUserID() string      { return "AIDA" + randomString(alphaNumUpper, 17) }
func newGroupID() string     { return "AGPA" + randomString(alphaNumUpper, 17) }
func newPolicyID() string    { return "ANPA" + randomString(alphaNumUpper, 17) }
func newAccessKeyID() string { return "AKIA" + randomString(alphaNumUpper, 16) }
func newSecret() string      { return randomString(secretAlphabet, 40) }

func newRequestID() string {
	h := randomString(hexAlphabet, 32)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
