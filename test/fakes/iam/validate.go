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
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxGroupOrPolicyNameLength = 128 // user names are capped at 64, in validateUserName
	maxTagKeyLength            = 128
	maxTagValueLength          = 256
)

// nameRE is the character set IAM allows in user, group and policy names.
var nameRE = regexp.MustCompile(`^[\w+=,.@-]+$`)

// validateName applies the IAM name rules: 1 to maxLen characters from the name set.
// field is the request parameter named in the error.
func validateName(field, name string, maxLen int) *apiError {
	if len(name) < 1 || len(name) > maxLen || !nameRE.MatchString(name) {
		return errf("ValidationError",
			"Value '%s' at '%s' failed to satisfy constraint: must be 1-%d characters from [\\w+=,.@-]",
			name, field, maxLen)
	}
	return nil
}

func validateUserName(name string) *apiError {
	return validateName("userName", name, 64)
}

func validateGroupName(name string) *apiError {
	return validateName("groupName", name, maxGroupOrPolicyNameLength)
}

func validatePolicyName(name string) *apiError {
	return validateName("policyName", name, maxGroupOrPolicyNameLength)
}

// validateTagKey applies the tag key length limit. Lengths count characters.
func validateTagKey(key string) *apiError {
	if utf8.RuneCountInString(key) > maxTagKeyLength {
		return errf("ValidationError", "Tag key must be at most %d characters.", maxTagKeyLength)
	}
	return nil
}

// validateTagValue applies the tag value length limit. Lengths count characters.
func validateTagValue(value string) *apiError {
	if utf8.RuneCountInString(value) > maxTagValueLength {
		return errf("ValidationError", "Tag value must be at most %d characters.", maxTagValueLength)
	}
	return nil
}

func validatePath(path string) *apiError {
	if len(path) < 1 || len(path) > 512 || !strings.HasPrefix(path, "/") ||
		!strings.HasSuffix(path, "/") || strings.ContainsAny(path, " \t\r\n") {
		return errf("ValidationError",
			"Value '%s' at 'path' failed to satisfy constraint: must start and end with '/' and be at most 512 characters", path)
	}
	return nil
}

// validatePolicyDocument applies the checks IAM makes to a policy document, whether
// inline or managed: the size quota first, then JSON syntax and the presence of a
// Statement. maxBytes is the quota for the kind of policy being written.
func validatePolicyDocument(doc string, maxBytes int) *apiError {
	if len(doc) > maxBytes {
		return errf("LimitExceeded", "Cannot exceed quota for PolicySize: %d", maxBytes)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		return errf("MalformedPolicyDocument", "Syntax errors in policy.")
	}
	if _, ok := parsed["Statement"]; !ok {
		return errf("MalformedPolicyDocument", "Policy document must contain a Statement.")
	}
	return nil
}
