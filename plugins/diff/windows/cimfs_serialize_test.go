/*
   Copyright The containerd Authors.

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

package windows

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCimDiffGateSerializesConcurrentImports(t *testing.T) {
	gate := newCimDiffGate()
	var active atomic.Int32
	var maxObserved atomic.Int32

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			err := gate.Do(context.Background(), func() error {
				cur := active.Add(1)
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				active.Add(-1)
				return nil
			})
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := maxObserved.Load(); got != 1 {
		t.Fatalf("expected max concurrency 1, got %d", got)
	}
}

func TestCimDiffGateRespectsContextCancellation(t *testing.T) {
	gate := newCimDiffGate()
	entered := make(chan struct{})
	release := make(chan struct{})

	go func() {
		_ = gate.Do(context.Background(), func() error {
			close(entered)
			<-release
			return nil
		})
	}()

	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := gate.Do(ctx, func() error {
		t.Error("callback must not execute when context cancels while waiting")
		return nil
	})
	close(release)

	if err == nil {
		t.Fatal("expected context deadline error while waiting on gate")
	}
}
