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
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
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

func TestServiceSecretWatcherCacheAndDirectReads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ns := cositypes.DefaultNamespace
	initial := []runtime.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-existing", Namespace: ns}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ns}},
	}
	for i := 0; i < 1000; i++ {
		initial = append(initial, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cosi-cred-%d", i), Namespace: ns}})
	}
	client := fake.NewSimpleClientset(initial...)
	core, logs := observer.New(zap.InfoLevel)
	w := NewServiceSecretWatcher(client, ns, zap.New(core).Sugar())
	w.Start(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
		t.Fatal("sync failed")
	}
	if got := len(w.informer.GetStore().List()); got != 2 {
		t.Fatalf("initial cache has %d entries, want 2", got)
	}
	waitForServiceSecretEvents(t, logs, 1)
	secrets := client.CoreV1().Secrets(ns)
	credentials := NewSecretCredentialStore(secrets)
	want := Credential{AccessKeyID: "access", SecretKey: "secret", GrantFingerprint: "fingerprint"}
	if err := credentials.Put(ctx, "live", want); err != nil {
		t.Fatal(err)
	}
	got, err := credentials.Get(ctx, "live")
	if err != nil || *got != want {
		t.Fatalf("direct credential lookup: %v, %v", got, err)
	}
	want.SecretKey = "rotated"
	if err := credentials.Put(ctx, "live", want); err != nil {
		t.Fatal(err)
	}
	got, err = credentials.Get(ctx, "live")
	if err != nil || *got != want {
		t.Fatalf("updated credential lookup: %v, %v", got, err)
	}
	service, err := secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-live"}, Data: map[string][]byte{"key": []byte("old")}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitForServiceSecretEvents(t, logs, 2)
	assertCachedSecret(t, w, ns, "svc-cosi-live", "old", true)
	service.Data["key"] = []byte("new")
	if _, err := secrets.Update(ctx, service, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForServiceSecretEvents(t, logs, 3)
	assertCachedSecret(t, w, ns, "svc-cosi-live", "new", true)
	if err := secrets.Delete(ctx, service.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForServiceSecretEvents(t, logs, 4)
	assertCachedSecret(t, w, ns, "svc-cosi-live", "", false)
	if err := credentials.Delete(ctx, "live"); err != nil {
		t.Fatal(err)
	}
	if n := len(w.informer.GetStore().List()); n != 2 {
		t.Fatalf("final cache has %d entries, want 2", n)
	}
	for _, event := range []string{"added", "updated", "deleted"} {
		if logs.FilterField(zap.String("name", "svc-cosi-live")).FilterField(zap.String("event", event)).Len() != 1 {
			t.Fatalf("missing %s diagnostic: %v", event, logs.All())
		}
	}
}

func TestServiceSecretResolutionAfterRotationWithWatcher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ns := cositypes.DefaultNamespace
	name := mustSecretName(t, "team", "store", "")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Data: map[string][]byte{
		cositypes.ServiceKeyAccessKey: []byte("access"), cositypes.ServiceKeySecretKey: []byte("secret"),
		cositypes.ServiceKeyIAMEndpoint: []byte("https://iam.example"), cositypes.ServiceKeyS3Endpoint: []byte("https://s3.example"),
		cositypes.ServiceKeyCA: []byte("old-ca"),
	}}
	client := fake.NewSimpleClientset(secret)
	w := NewServiceSecretWatcher(client, ns, nil)
	w.Start(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
		t.Fatal("sync failed")
	}
	secrets := client.CoreV1().Secrets(ns)
	resolver := NewServiceSecretResolver(secrets)
	params := map[string]string{cositypes.ParameterObjectStore: "team/store"}
	cfg, err := resolver.Resolve(ctx, params)
	if err != nil || string(cfg.CA) != "old-ca" {
		t.Fatalf("initial resolve: %v %v", cfg, err)
	}
	secret = secret.DeepCopy()
	secret.Data[cositypes.ServiceKeyCA] = []byte("new-ca")
	secret.Data[cositypes.ServiceKeyS3Endpoint] = []byte("https://new.example")
	if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Do not wait for the informer: the next request must read the API directly.
	cfg, err = resolver.Resolve(ctx, params)
	if err != nil || string(cfg.CA) != "new-ca" || cfg.S3Endpoint != "https://new.example" {
		t.Fatalf("rotated resolve: %v %v", cfg, err)
	}
}

func assertCachedSecret(t *testing.T, w *ServiceSecretWatcher, ns, name, value string, exists bool) {
	t.Helper()
	obj, found, err := w.informer.GetStore().GetByKey(ns + "/" + name)
	if err != nil || found != exists {
		t.Fatalf("cache %s: found=%v err=%v", name, found, err)
	}
	if found && string(obj.(*corev1.Secret).Data["key"]) != value {
		t.Fatalf("cache %s has unexpected data", name)
	}
}

func TestSecretWatchFiltersLifecycleAndStopsWhenBlocked(t *testing.T) {
	upstream := watch.NewRaceFreeFake()
	filtered := filterSecretWatch(upstream)
	defer filtered.Stop()
	workload := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cosi-cred-user"}}
	upstream.Add(workload)
	upstream.Modify(workload)
	upstream.Delete(workload)
	bookmark := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "12"}}
	upstream.Action(watch.Bookmark, bookmark)
	select {
	case event := <-filtered.ResultChan():
		if event.Type != watch.Bookmark || event.Object != bookmark {
			t.Fatalf("unexpected event: %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("bookmark not forwarded")
	}
	upstream.Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-blocked"}})
	filtered.Stop()
	deadline := time.After(time.Second)
	for {
		select {
		case _, ok := <-filtered.ResultChan():
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("filtered watch did not stop")
		}
	}
}

// A resource-version expiration forces a relist. Changes missed during the
// disconnected watch must reconcile the store and produce delete diagnostics.
func TestServiceSecretWatcherRelistAfterExpiredWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ns := cositypes.DefaultNamespace
	client := fake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-before", Namespace: ns}})
	stream := watch.NewRaceFreeFake()
	watchStarted := make(chan struct{}, 1)
	reconnected := make(chan struct{}, 1)
	var watchCalls atomic.Int32
	client.PrependWatchReactor("secrets", func(k8stesting.Action) (bool, watch.Interface, error) {
		if watchCalls.Add(1) > 1 {
			next, err := client.Tracker().Watch(corev1.SchemeGroupVersion.WithResource("secrets"), ns)
			select {
			case reconnected <- struct{}{}:
			default:
			}
			return true, next, err
		}
		select {
		case watchStarted <- struct{}{}:
		default:
		}
		return true, stream, nil
	})
	core, logs := observer.New(zap.InfoLevel)
	w := NewServiceSecretWatcher(client, ns, zap.New(core).Sugar())
	w.Start(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
		t.Fatal("sync failed")
	}
	select {
	case <-watchStarted:
	case <-time.After(time.Second):
		t.Fatal("watch did not start")
	}
	resource := corev1.SchemeGroupVersion.WithResource("secrets")
	if err := client.Tracker().Delete(resource, ns, "svc-cosi-before"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"svc-cosi-after", "cosi-cred-after"} {
		if err := client.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	stream.Error(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonExpired, Code: 410})
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		_, before, _ := w.informer.GetStore().GetByKey(ns + "/svc-cosi-before")
		_, after, _ := w.informer.GetStore().GetByKey(ns + "/svc-cosi-after")
		return !before && after, nil
	}); err != nil {
		t.Fatal(err)
	}
	assertCachedSecret(t, w, ns, "cosi-cred-after", "", false)
	waitForServiceSecretEvents(t, logs, 3)
	if logs.FilterField(zap.String("name", "svc-cosi-before")).FilterField(zap.String("event", "deleted")).Len() != 1 {
		t.Fatalf("missing relist delete: %v", logs.All())
	}
	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not reconnect")
	}
	if _, err := client.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "svc-cosi-reconnected"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		_, found, err := w.informer.GetStore().GetByKey(ns + "/svc-cosi-reconnected")
		return found, err
	}); err != nil {
		t.Fatal(err)
	}
}
