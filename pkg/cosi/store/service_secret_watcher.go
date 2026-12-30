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
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// ServiceSecretWatcher traces the arrival, update, and deletion of per-ObjectStore
// svc-cosi Secrets in the driver's namespace. It deliberately logs only
// metadata and key names; credential values are never written to logs.
type ServiceSecretWatcher struct {
	namespace string
	informer  cache.SharedIndexInformer
	log       *zap.SugaredLogger
}

// NewServiceSecretWatcher watches only the driver's namespace. Resolution still
// reads the Secret directly on each request so rotations are visible immediately;
// this watcher exists for startup/readiness diagnostics.
func NewServiceSecretWatcher(client kubernetes.Interface, namespace string, log *zap.SugaredLogger) *ServiceSecretWatcher {
	if log == nil {
		log = zap.NewNop().Sugar()
	}
	secrets := client.CoreV1().Secrets(namespace)
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			list, err := secrets.List(ctx, options)
			if err != nil {
				return nil, err
			}
			// Allocate a new slice: retaining a subslice would keep the excluded
			// Secrets (and their data) alive through the list's backing array.
			kept := make([]corev1.Secret, 0)
			for _, secret := range list.Items {
				if !isWorkloadSecret(secret.Name) {
					kept = append(kept, secret)
				}
			}
			list.Items = kept
			return list, nil
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			stream, err := secrets.Watch(ctx, options)
			if err != nil {
				return nil, err
			}
			return filterSecretWatch(stream), nil
		},
	}
	// Use list/watch rather than streaming initial lists: every relist is
	// filtered and retains its original resource version and continue token.
	informer := cache.NewSharedIndexInformer(secretListWatch{lw}, &corev1.Secret{}, 10*time.Minute,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	watcher := &ServiceSecretWatcher{
		namespace: namespace,
		informer:  informer,
		log:       log,
	}
	_, _ = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    watcher.add,
		UpdateFunc: watcher.update,
		DeleteFunc: watcher.delete,
	})
	return watcher
}

// Start begins watching the driver's namespace. It is safe to call once.
func (w *ServiceSecretWatcher) Start(ctx context.Context) {
	go w.informer.Run(ctx.Done())
	go func() {
		if !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
			w.log.Warnw("service Secret watcher stopped before initial sync", "namespace", w.namespace)
			return
		}
		w.log.Infow("service Secret watcher synced", "namespace", w.namespace)
	}()
}

type secretListWatch struct{ *cache.ListWatch }

func (secretListWatch) IsWatchListSemanticsUnSupported() bool { return true }

func isWorkloadSecret(name string) bool {
	return strings.HasPrefix(name, cositypes.CredentialSecretPrefix)
}

// Names are immutable, so a Secret cannot enter or leave the filter on update.
// Errors and bookmarks must pass through for reflector recovery and progress.
type secretWatch struct {
	upstream watch.Interface
	result   chan watch.Event
	done     chan struct{}
	once     sync.Once
}

func filterSecretWatch(upstream watch.Interface) watch.Interface {
	w := &secretWatch{upstream: upstream, result: make(chan watch.Event), done: make(chan struct{})}
	go func() {
		defer close(w.result)
		for {
			select {
			case <-w.done:
				return
			case event, ok := <-upstream.ResultChan():
				if !ok {
					return
				}
				if event.Type == watch.Added || event.Type == watch.Modified || event.Type == watch.Deleted {
					if secret, ok := event.Object.(*corev1.Secret); ok && isWorkloadSecret(secret.Name) {
						continue
					}
				}
				select {
				case w.result <- event:
				case <-w.done:
					return
				}
			}
		}
	}()
	return w
}

func (w *secretWatch) Stop() {
	w.once.Do(func() { close(w.done); w.upstream.Stop() })
}

func (w *secretWatch) ResultChan() <-chan watch.Event { return w.result }

func (w *ServiceSecretWatcher) add(obj interface{}) {
	secret, ok := obj.(*corev1.Secret)
	if ok {
		w.trace("added", secret)
	}
}

func (w *ServiceSecretWatcher) update(_, obj interface{}) {
	secret, ok := obj.(*corev1.Secret)
	if ok {
		w.trace("updated", secret)
	}
}

func (w *ServiceSecretWatcher) delete(obj interface{}) {
	switch deleted := obj.(type) {
	case *corev1.Secret:
		w.trace("deleted", deleted)
	case cache.DeletedFinalStateUnknown:
		secret, ok := deleted.Obj.(*corev1.Secret)
		if ok {
			w.trace("deleted", secret)
		}
	case *cache.DeletedFinalStateUnknown:
		secret, ok := deleted.Obj.(*corev1.Secret)
		if ok {
			w.trace("deleted", secret)
		}
	}
}

func (w *ServiceSecretWatcher) trace(event string, secret *corev1.Secret) {
	if !strings.HasPrefix(secret.Name, cositypes.ServiceSecretPrefix+"-") {
		return
	}
	keys := make([]string, 0, len(secret.Data))
	for key := range secret.Data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	w.log.Infow("observed ObjectStore service Secret", "event", event,
		"namespace", secret.Namespace, "name", secret.Name, "keys", keys,
		"resourceVersion", secret.ResourceVersion)
}
