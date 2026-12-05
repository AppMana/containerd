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

package server

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// addVolatileOptionOnImageVolumeMount is no-op on Windows.
func addVolatileOptionOnImageVolumeMount(mounts []mount.Mount) []mount.Mount {
	return mounts
}

// imageVolumeMountOptions mounts the CimFS snapshot of a read-only image
// volume read-only.
func imageVolumeMountOptions(mounts []mount.Mount, readOnly bool) []mount.Mount {
	if !readOnly {
		return mounts
	}
	out := make([]mount.Mount, len(mounts))
	for i, m := range mounts {
		if m.Type == mount.CimFSMountType {
			m.Options = append(slices.DeleteFunc(slices.Clone(m.Options), func(o string) bool { return o == "rw" || o == "ro" }), "ro")
		}
		out[i] = m
	}
	return out
}

// ensureImageVolumeMounted reports whether target holds a mounted image
// volume. A CimFS mount counts only while its root is reachable.
func ensureImageVolumeMounted(target string) (bool, error) {
	if _, err := os.Stat(target); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to stat %s: %w", target, err)
	}
	root, err := mount.Root(target)
	if err != nil {
		return false, err
	}
	if root == target {
		return true, nil
	}
	_, err = os.Stat(root)
	return err == nil, nil
}

// imageVolumeRoot is the directory holding the image volume mounted at
// target.
func imageVolumeRoot(target string) (string, error) {
	return mount.Root(target)
}

func (c *criService) getImageVolumeSnapshotOpts(ctx context.Context, mount *runtime.Mount) ([]snapshots.Opt, error) {
	return nil, nil
}
