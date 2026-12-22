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
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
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

// TestServiceSecretWatcherWorksWithoutLogger checks that a nil logger falls back to a
// no-op logger instead of failing when events arrive.
func TestServiceSecretWatcherWorksWithoutLogger(t *testing.T) {
	watcher := NewServiceSecretWatcher(fake.NewSimpleClientset(), cositypes.DefaultNamespace, nil)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "svc-cosi-team-a-store-a-0123456789ab", Namespace: cositypes.DefaultNamespace,
	}}

	watcher.add(secret)
	watcher.update(secret, secret)
	watcher.delete(secret)
}

// TestServiceSecretWatcherReportsStopBeforeSync checks that a watcher stopped before its
// first list completes says so, and does not claim to have synced. The list is refused
// so that the cache can never sync.
func TestServiceSecretWatcherReportsStopBeforeSync(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("list refused")
	})
	watcher := NewServiceSecretWatcher(client, cositypes.DefaultNamespace, zap.New(core).Sugar())
	ctx, cancel := context.WithCancel(context.Background())
	watcher.Start(ctx)
	cancel()

	waitForLogMessage(t, logs, "service Secret watcher stopped before initial sync")
	if n := logs.FilterMessage("service Secret watcher synced").Len(); n != 0 {
		t.Fatalf("the watcher logged a sync that never happened: %v", logs.All())
	}
}

// TestServiceSecretWatcherTracesDeletesOfServiceSecrets covers the delete events the
// informer delivers. After a missed watch, the informer wraps the last known object in a
// tombstone, either by value or by pointer.
func TestServiceSecretWatcherTracesDeletesOfServiceSecrets(t *testing.T) {
	service := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "svc-cosi-team-a-store-a-0123456789ab", Namespace: cositypes.DefaultNamespace,
	}}
	unrelated := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "unrelated", Namespace: cositypes.DefaultNamespace,
	}}

	tests := []struct {
		name       string
		obj        interface{}
		wantTraced bool
	}{
		{name: "service Secret", obj: service, wantTraced: true},
		{name: "tombstone of a service Secret", obj: cache.DeletedFinalStateUnknown{Key: "ns/svc", Obj: service}, wantTraced: true},
		{name: "pointer tombstone of a service Secret", obj: &cache.DeletedFinalStateUnknown{Key: "ns/svc", Obj: service}, wantTraced: true},
		{name: "tombstone of an unrelated Secret", obj: cache.DeletedFinalStateUnknown{Key: "ns/unrelated", Obj: unrelated}},
		{name: "tombstone of another object", obj: cache.DeletedFinalStateUnknown{Key: "ns/cm", Obj: &corev1.ConfigMap{}}},
		{name: "another object", obj: &corev1.ConfigMap{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			watcher := NewServiceSecretWatcher(fake.NewSimpleClientset(), cositypes.DefaultNamespace, zap.New(core).Sugar())

			watcher.delete(tc.obj)

			traced := logs.FilterMessage("observed ObjectStore service Secret").Len()
			if !tc.wantTraced {
				if traced != 0 {
					t.Fatalf("traced %d events, want none: %v", traced, logs.All())
				}
				return
			}
			if traced != 1 || logs.FilterField(zap.String("event", "deleted")).Len() != 1 {
				t.Fatalf("traced %d events, want one deleted event: %v", traced, logs.All())
			}
		})
	}
}

// TestServiceSecretWatcherIgnoresObjectsThatAreNotSecrets checks that add and update
// events for other kinds of object are not traced.
func TestServiceSecretWatcherIgnoresObjectsThatAreNotSecrets(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	watcher := NewServiceSecretWatcher(fake.NewSimpleClientset(), cositypes.DefaultNamespace, zap.New(core).Sugar())
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "svc-cosi-team-a-store-a-0123456789ab", Namespace: cositypes.DefaultNamespace,
	}}

	watcher.add(configMap)
	watcher.update(nil, configMap)

	if logs.Len() != 0 {
		t.Fatalf("traced non-Secret objects: %v", logs.All())
	}
}

func waitForLogMessage(t *testing.T, logs *observer.ObservedLogs, message string) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, time.Second, true, func(context.Context) (bool, error) {
		return logs.FilterMessage(message).Len() > 0, nil
	}); err != nil {
		t.Fatalf("waiting for log %q: %v; logs=%v", message, err, logs.All())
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
