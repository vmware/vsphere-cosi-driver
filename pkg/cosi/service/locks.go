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

package service

import (
	"context"
	"sync"
)

// TODO(G3): replace this process-local mutex with distributed coordination (for
// example, a Kubernetes Lease or transactional Secret state) before relying on
// multiple driver replicas for grant/revoke idempotency.
//
// keyedMutex serializes work per key. A grant and a revoke of the same user, or two
// grants after a sidecar restart, must not interleave within one process.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedEntry
}

type keyedEntry struct {
	gate chan struct{}
	refs int
}

// lockContext waits until the key is free or ctx is canceled. It returns the
// function that releases the key after a successful acquisition.
func (k *keyedMutex) lockContext(ctx context.Context, key string) (unlock func(), err error) {
	return k.lockContextWithAcquireHook(ctx, key, nil)
}

// lockContextWithAcquireHook is used by tests to synchronize with the point after a
// caller takes the key and before cancellation is checked again.
func (k *keyedMutex) lockContextWithAcquireHook(ctx context.Context, key string, afterAcquire func()) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*keyedEntry{}
	}
	entry, ok := k.locks[key]
	if !ok {
		entry = &keyedEntry{gate: make(chan struct{}, 1)}
		entry.gate <- struct{}{}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	select {
	case <-ctx.Done():
		k.release(key, entry)
		return nil, ctx.Err()
	case <-entry.gate:
		if afterAcquire != nil {
			afterAcquire()
		}
		if err := ctx.Err(); err != nil {
			entry.gate <- struct{}{}
			k.release(key, entry)
			return nil, err
		}
		return func() {
			entry.gate <- struct{}{}
			k.release(key, entry)
		}, nil
	}
}

// lock is retained for callers whose operation has no request context. New
// request paths should use lockContext so cancellation can release waiters.
func (k *keyedMutex) lock(key string) (unlock func()) {
	unlock, err := k.lockContext(context.Background(), key)
	if err != nil {
		panic(err)
	}
	return unlock
}

func (k *keyedMutex) release(key string, entry *keyedEntry) {
	k.mu.Lock()
	entry.refs--
	if entry.refs == 0 && k.locks[key] == entry {
		delete(k.locks, key)
	}
	k.mu.Unlock()
}
