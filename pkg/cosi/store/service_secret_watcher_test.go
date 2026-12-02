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

package store

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

func TestServiceSecretWatcherTracesServiceSecretsOnly(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	client := fake.NewSimpleClientset()
	watcher := NewServiceSecretWatcher(client, cositypes.DefaultNamespace, zap.New(core).Sugar())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watcher.Start(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), watcher.informer.HasSynced) {
		t.Fatal("service Secret watcher did not sync")
	}

	_, err := client.CoreV1().Secrets(cositypes.DefaultNamespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated"},
		Data:       map[string][]byte{"password": []byte("must-not-be-logged")},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceSecret, err := client.CoreV1().Secrets(cositypes.DefaultNamespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-store-a-ns-store-a"},
		Data: map[string][]byte{
			cositypes.ServiceKeyAccessKey: []byte("A"),
			cositypes.ServiceKeySecretKey: []byte("S"),
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}

	serviceSecret = serviceSecret.DeepCopy()
	serviceSecret.Data[cositypes.ServiceKeyRegion] = []byte("region-a")
	if _, err = client.CoreV1().Secrets(cositypes.DefaultNamespace).Update(ctx, serviceSecret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForServiceSecretEvents(t, logs, 2)
	if err = client.CoreV1().Secrets(cositypes.DefaultNamespace).Delete(ctx, serviceSecret.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	waitForServiceSecretEvents(t, logs, 3)
	if logs.FilterMessage("observed ObjectStore service Secret").Len() != 3 {
		t.Fatalf("unexpected watcher events: %v", logs.All())
	}
	for _, event := range []string{"added", "updated", "deleted"} {
		if logs.FilterField(zap.String("event", event)).Len() != 1 {
			t.Fatalf("missing %s event: %v", event, logs.All())
		}
	}
	if logs.FilterMessageSnippet("must-not-be-logged").Len() != 0 {
		t.Fatalf("Secret data was logged: %v", logs.All())
	}

}

func waitForServiceSecretEvents(t *testing.T, logs *observer.ObservedLogs, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, time.Second, true, func(context.Context) (bool, error) {
		return logs.FilterMessage("observed ObjectStore service Secret").Len() >= want, nil
	}); err != nil {
		t.Fatalf("waiting for %d service Secret events: %v; logs=%v", want, err, logs.All())
	}
}
