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
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	cositypes "sigs.k8s.io/vsphere-cosi-driver/pkg/cosi/types"
)

// ServiceSecretWatcher traces the arrival, update, and deletion of per-ObjectStore
// svc-cosi Secrets in the driver's namespace. It deliberately logs only
// metadata and key names; credential values are never written to logs.
type ServiceSecretWatcher struct {
	namespace string
	factory   informers.SharedInformerFactory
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
	factory := informers.NewSharedInformerFactoryWithOptions(client, 10*time.Minute,
		informers.WithNamespace(namespace))
	informer := factory.Core().V1().Secrets().Informer()
	watcher := &ServiceSecretWatcher{
		namespace: namespace,
		factory:   factory,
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
	w.factory.Start(ctx.Done())
	go func() {
		if !cache.WaitForCacheSync(ctx.Done(), w.informer.HasSynced) {
			w.log.Warnw("service Secret watcher stopped before initial sync", "namespace", w.namespace)
			return
		}
		w.log.Infow("service Secret watcher synced", "namespace", w.namespace)
	}()
}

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
