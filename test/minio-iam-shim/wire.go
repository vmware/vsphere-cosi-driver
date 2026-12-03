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

package main

import (
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"
)

// response is the IAM query-protocol envelope: <ActionResponse> holding an optional
// <ActionResult> and the request ID.
type response struct {
	XMLName  xml.Name
	Result   any              `xml:",omitempty"`
	Metadata responseMetadata `xml:"ResponseMetadata"`
}

type responseMetadata struct {
	RequestID string `xml:"RequestId"`
}

type errorResponse struct {
	XMLName   xml.Name    `xml:"https://iam.amazonaws.com/doc/2010-05-08/ ErrorResponse"`
	Error     errorDetail `xml:"Error"`
	RequestID string      `xml:"RequestId"`
}

type errorDetail struct {
	Type    string `xml:"Type"`
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

type iamUser struct {
	Path       string `xml:"Path"`
	UserName   string `xml:"UserName"`
	CreateDate string `xml:"CreateDate"`
}

type accessKey struct {
	UserName        string `xml:"UserName"`
	AccessKeyID     string `xml:"AccessKeyId"`
	Status          string `xml:"Status"`
	SecretAccessKey string `xml:"SecretAccessKey,omitempty"`
	CreateDate      string `xml:"CreateDate,omitempty"`
}

type createUserResult struct {
	XMLName xml.Name `xml:"CreateUserResult"`
	User    iamUser  `xml:"User"`
}

type createAccessKeyResult struct {
	XMLName   xml.Name  `xml:"CreateAccessKeyResult"`
	AccessKey accessKey `xml:"AccessKey"`
}

type listAccessKeysResult struct {
	XMLName     xml.Name    `xml:"ListAccessKeysResult"`
	AccessKeys  []accessKey `xml:"AccessKeyMetadata>member"`
	IsTruncated bool        `xml:"IsTruncated"`
}

// writeError reports err as an IAM error. Anything that is not an *iamError is a
// failure of the shim or of MinIO, which IAM calls ServiceFailure.
func writeError(w http.ResponseWriter, err error) {
	var iamErr *iamError
	if !errors.As(err, &iamErr) {
		iamErr = &iamError{status: http.StatusInternalServerError, code: "ServiceFailure", message: err.Error()}
	}
	kind := "Sender"
	if iamErr.status >= http.StatusInternalServerError {
		kind = "Receiver"
	}
	writeXML(w, iamErr.status, errorResponse{
		Error:     errorDetail{Type: kind, Code: iamErr.code, Message: iamErr.message},
		RequestID: requestID(),
	})
}

func writeXML(w http.ResponseWriter, status int, body any) {
	out, err := xml.Marshal(body)
	if err != nil {
		slog.Error("unable to encode an IAM response", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = w.Write(append([]byte(xml.Header), out...))
}
