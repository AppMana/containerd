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

// Package cimlayer holds what the CimFS snapshotter and differ share.
package cimlayer

import "context"

// gate serializes concurrent CimFS layer imports in-process so that
// Windows Server 2022 cimfs.sys does not receive overlapping image-creation
// IRPs on the shared cim-layers directory (which triggers 0x44
// MULTIPLE_IRP_COMPLETE_REQUESTS and 0x1ca SYNTHETIC_WATCHDOG_TIMEOUT).
type gate struct {
	sem chan struct{}
}

func newGate() *gate {
	return &gate{sem: make(chan struct{}, 1)}
}

func (g *gate) Do(ctx context.Context, fn func() error) error {
	select {
	case g.sem <- struct{}{}:
		defer func() { <-g.sem }()
		return fn()
	case <-ctx.Done():
		return ctx.Err()
	}
}

var defaultGate = newGate()

// Do runs fn when no other CimFS layer import of this process runs, unless ctx
// ends first. Every import into a layer CIM, by a differ or a snapshotter, must
// run through Do.
func Do(ctx context.Context, fn func() error) error {
	return defaultGate.Do(ctx, fn)
}
