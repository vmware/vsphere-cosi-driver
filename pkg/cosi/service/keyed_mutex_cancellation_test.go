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
	"errors"
	"testing"
	"time"
)

// TestKeyedMutexRefusesCanceledContext checks that a caller whose context is already canceled
// does not take the key, and leaves nothing behind in the lock table.
func TestKeyedMutexRefusesCanceledContext(t *testing.T) {
	var k keyedMutex
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	unlock, err := k.lockContext(ctx, "a")
	if !errors.Is(err, context.Canceled) || unlock != nil {
		t.Fatalf("lockContext(canceled) = unlock %v, err %v; want no unlock and context.Canceled", unlock != nil, err)
	}
	if len(k.locks) != 0 {
		t.Fatalf("a refused caller left %d lock entries", len(k.locks))
	}
}

// TestKeyedMutexReleasesKeyWhenCanceledAfterAcquire checks that a caller canceled after it
// takes the key gives the key back, so the next caller is not blocked.
func TestKeyedMutexReleasesKeyWhenCanceledAfterAcquire(t *testing.T) {
	var k keyedMutex
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	unlock, err := k.lockContextWithAcquireHook(ctx, "a", cancel)
	if !errors.Is(err, context.Canceled) || unlock != nil {
		t.Fatalf("lockContext = unlock %v, err %v; want no unlock and context.Canceled", unlock != nil, err)
	}
	if len(k.locks) != 0 {
		t.Fatalf("the canceled caller left %d lock entries", len(k.locks))
	}

	// A bounded wait, so a leaked key fails the test instead of hanging it.
	waitCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := k.lockContext(waitCtx, "a")
	if err != nil {
		t.Fatalf("the key stayed held after the canceled caller returned: %v", err)
	}
	release()
}

// refsOn returns how many callers hold or wait for key, read under the table lock.
func (k *keyedMutex) refsOn(key string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	if entry := k.locks[key]; entry != nil {
		return entry.refs
	}
	return 0
}

// waitForRefs polls until want callers are registered on key, then fails after one second.
func waitForRefs(t *testing.T, k *keyedMutex, key string, want int) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if k.refsOn(key) == want {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("key %q: want %d callers registered after one second, have %d", key, want, k.refsOn(key))
		}
	}
}

// TestKeyedMutexHandsKeyToWaiterWhenAcquirerIsCanceled checks the case that matters for
// serialized grants and revokes: a caller canceled just after it takes the key must pass the
// key on to a waiter already queued for it.
func TestKeyedMutexHandsKeyToWaiterWhenAcquirerIsCanceled(t *testing.T) {
	var k keyedMutex
	holderUnlock, err := k.lockContext(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		unlock func()
		err    error
	}
	waiterOutcome := make(chan outcome, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	acquired := make(chan struct{})

	acquirerErr := make(chan error, 1)
	go func() {
		_, err := k.lockContextWithAcquireHook(ctx, "a", func() {
			close(acquired)
			<-ctx.Done()
		})
		acquirerErr <- err
	}()
	// The acquirer must be queued behind the holder before the holder lets go.
	waitForRefs(t, &k, "a", 2)
	holderUnlock()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("acquirer did not take the key after the holder released it")
	}

	go func() {
		unlock, err := k.lockContext(context.Background(), "a")
		waiterOutcome <- outcome{unlock: unlock, err: err}
	}()
	// The acquired caller and queued waiter are both registered on the key.
	waitForRefs(t, &k, "a", 2)
	cancel()

	select {
	case err := <-acquirerErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("acquirer error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled acquirer did not return")
	}
	select {
	case got := <-waiterOutcome:
		if got.err != nil {
			t.Fatalf("queued caller failed: %v", got.err)
		}
		got.unlock()
	case <-time.After(time.Second):
		t.Fatal("the canceled caller did not pass the key to the queued caller")
	}
}
