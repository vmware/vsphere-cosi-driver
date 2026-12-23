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
	"fmt"
	"net/url"
	"strings"
)

// groupXML is the Group element returned by the group actions.
type groupXML struct {
	Path       string `xml:"Path"`
	GroupName  string `xml:"GroupName"`
	GroupID    string `xml:"GroupId"`
	Arn        string `xml:"Arn"`
	CreateDate string `xml:"CreateDate"`
}

type createGroupResult struct {
	XMLName xml.Name `xml:"CreateGroupResult"`
	Group   groupXML `xml:"Group"`
}

type getGroupResult struct {
	XMLName     xml.Name  `xml:"GetGroupResult"`
	Group       groupXML  `xml:"Group"`
	Users       []userXML `xml:"Users>member"`
	IsTruncated bool      `xml:"IsTruncated"`
	Marker      string    `xml:"Marker,omitempty"`
}

type listGroupsResult struct {
	XMLName     xml.Name   `xml:"ListGroupsResult"`
	Groups      []groupXML `xml:"Groups>member"`
	IsTruncated bool       `xml:"IsTruncated"`
	Marker      string     `xml:"Marker,omitempty"`
}

type listGroupsForUserResult struct {
	XMLName     xml.Name   `xml:"ListGroupsForUserResult"`
	Groups      []groupXML `xml:"Groups>member"`
	IsTruncated bool       `xml:"IsTruncated"`
	Marker      string     `xml:"Marker,omitempty"`
}

type getGroupPolicyResult struct {
	XMLName        xml.Name `xml:"GetGroupPolicyResult"`
	GroupName      string   `xml:"GroupName"`
	PolicyName     string   `xml:"PolicyName"`
	PolicyDocument string   `xml:"PolicyDocument"`
}

type listGroupPoliciesResult struct {
	XMLName     xml.Name `xml:"ListGroupPoliciesResult"`
	PolicyNames []string `xml:"PolicyNames>member"`
	IsTruncated bool     `xml:"IsTruncated"`
	Marker      string   `xml:"Marker,omitempty"`
}

// xmlGroup returns the Group element for a group.
func xmlGroup(g *group) groupXML {
	return groupXML{
		Path:       g.path,
		GroupName:  g.name,
		GroupID:    g.id,
		Arn:        g.arn,
		CreateDate: g.created.UTC().Format(timeLayout),
	}
}

// createGroup adds a group. Group names are unique per account.
func (s *Server) createGroup(p url.Values) (*createGroupResult, *apiError) {
	name, path := p.Get("GroupName"), p.Get("Path")
	if path == "" {
		path = "/"
	}
	if aerr := validateGroupName(name); aerr != nil {
		return nil, aerr
	}
	if aerr := validatePath(path); aerr != nil {
		return nil, aerr
	}
	if _, exists := s.groups[name]; exists {
		return nil, errf("EntityAlreadyExists", "Group with name %s already exists.", name)
	}
	g := &group{
		name:     name,
		path:     path,
		arn:      fmt.Sprintf("arn:aws:iam::%s:group%s%s", s.accountID, path, name),
		id:       newGroupID(),
		created:  s.clock(),
		members:  map[string]bool{},
		policies: map[string]string{},
	}
	s.groups[name] = g
	return &createGroupResult{Group: xmlGroup(g)}, nil
}

// getGroup returns a group and one page of its members, ordered by user name.
func (s *Server) getGroup(p url.Values) (*getGroupResult, *apiError) {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := paginate(sortedKeys(g.members), func(name string) string { return name }, p)
	if aerr != nil {
		return nil, aerr
	}
	res := &getGroupResult{Group: xmlGroup(g), IsTruncated: truncated, Marker: marker}
	for _, name := range page {
		res.Users = append(res.Users, s.xmlUser(s.users[name]))
	}
	return res, nil
}

// listGroups pages through the groups under a path prefix, ordered by name.
func (s *Server) listGroups(p url.Values) (*listGroupsResult, *apiError) {
	prefix := pathPrefixParam(p)
	var matching []*group
	for _, g := range s.sortedGroups() {
		if strings.HasPrefix(g.path, prefix) {
			matching = append(matching, g)
		}
	}
	page, truncated, marker, aerr := paginate(matching, func(g *group) string { return g.name }, p)
	if aerr != nil {
		return nil, aerr
	}
	res := &listGroupsResult{IsTruncated: truncated, Marker: marker}
	for _, g := range page {
		res.Groups = append(res.Groups, xmlGroup(g))
	}
	return res, nil
}

// deleteGroup removes a group. IAM refuses while the group still has members, inline
// policies or attached managed policies, and a caller must remove those first.
func (s *Server) deleteGroup(p url.Values) *apiError {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return aerr
	}
	if len(g.members) > 0 {
		return errf("DeleteConflict", "Cannot delete entity, must remove users from group first.")
	}
	if len(g.policies) > 0 {
		return errf("DeleteConflict", "Cannot delete entity, must delete policies first.")
	}
	if len(s.attachedToGroup(g.name)) > 0 {
		return errf("DeleteConflict", "Cannot delete entity, must detach all policies first.")
	}
	delete(s.groups, g.name)
	return nil
}

// addUserToGroup makes a user a member of a group. Adding a user who is already a member
// is not an error, and does not count against the groups-per-user quota again.
func (s *Server) addUserToGroup(p url.Values) *apiError {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return aerr
	}
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	if g.members[u.name] {
		return nil
	}
	if len(s.groupsOf(u.name)) >= s.maxGroupsPerUser {
		return errf("LimitExceeded", "Cannot exceed quota for GroupsPerUser: %d", s.maxGroupsPerUser)
	}
	g.members[u.name] = true
	return nil
}

// removeUserFromGroup takes a user out of a group. Removing a user who is not a member is
// a no-op, a simplification of IAM.
func (s *Server) removeUserFromGroup(p url.Values) *apiError {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return aerr
	}
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return aerr
	}
	delete(g.members, u.name)
	return nil
}

// listGroupsForUser pages through the groups a user belongs to, ordered by name.
func (s *Server) listGroupsForUser(p url.Values) (*listGroupsForUserResult, *apiError) {
	u, aerr := s.findUser(p.Get("UserName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := paginate(s.groupsOf(u.name), func(g *group) string { return g.name }, p)
	if aerr != nil {
		return nil, aerr
	}
	res := &listGroupsForUserResult{IsTruncated: truncated, Marker: marker}
	for _, g := range page {
		res.Groups = append(res.Groups, xmlGroup(g))
	}
	return res, nil
}

// putGroupPolicy creates or replaces an inline group policy. It follows the rules for
// inline user policies, with the group policy size quota.
func (s *Server) putGroupPolicy(p url.Values) *apiError {
	policyName := p.Get("PolicyName")
	if aerr := validatePolicyName(policyName); aerr != nil {
		return aerr
	}
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return aerr
	}
	doc := p.Get("PolicyDocument")
	if aerr := validatePolicyDocument(doc, s.groupPolicyMaxBytes); aerr != nil {
		return aerr
	}
	g.policies[policyName] = doc
	return nil
}

func (s *Server) getGroupPolicy(p url.Values) (*getGroupPolicyResult, *apiError) {
	policyName := p.Get("PolicyName")
	if aerr := validatePolicyName(policyName); aerr != nil {
		return nil, aerr
	}
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return nil, aerr
	}
	doc, ok := g.policies[policyName]
	if !ok {
		return nil, errf("NoSuchEntity", "The group policy with name %s cannot be found.", policyName)
	}
	return &getGroupPolicyResult{
		GroupName:      g.name,
		PolicyName:     policyName,
		PolicyDocument: encodePolicy(doc),
	}, nil
}

func (s *Server) deleteGroupPolicy(p url.Values) *apiError {
	policyName := p.Get("PolicyName")
	if aerr := validatePolicyName(policyName); aerr != nil {
		return aerr
	}
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return aerr
	}
	if _, ok := g.policies[policyName]; !ok {
		return errf("NoSuchEntity", "The group policy with name %s cannot be found.", policyName)
	}
	delete(g.policies, policyName)
	return nil
}

// listGroupPolicies pages through a group's inline policy names, ordered by name.
func (s *Server) listGroupPolicies(p url.Values) (*listGroupPoliciesResult, *apiError) {
	g, aerr := s.findGroup(p.Get("GroupName"))
	if aerr != nil {
		return nil, aerr
	}
	page, truncated, marker, aerr := paginate(sortedKeys(g.policies), func(name string) string { return name }, p)
	if aerr != nil {
		return nil, aerr
	}
	return &listGroupPoliciesResult{PolicyNames: page, IsTruncated: truncated, Marker: marker}, nil
}
