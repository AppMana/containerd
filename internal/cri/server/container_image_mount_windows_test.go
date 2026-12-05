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
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/stretchr/testify/assert"
)

func TestImageVolumeMountOptionsReadOnlyCimFS(t *testing.T) {
	cim := mount.Mount{Type: mount.CimFSMountType, Source: `C:\sn\1`, Options: []string{"rw", mount.ParentLayerCimPathsFlag + `["C:\\cim\\2.cim"]`}}
	layer := mount.Mount{Type: "windows-layer", Source: `C:\sn\2`, Options: []string{"rw"}}

	got := imageVolumeMountOptions([]mount.Mount{cim, layer}, true)
	assert.True(t, got[0].ReadOnly())
	assert.Equal(t, []string{mount.ParentLayerCimPathsFlag + `["C:\\cim\\2.cim"]`, "ro"}, got[0].Options)
	assert.Equal(t, layer, got[1], "only CimFS mounts change")
	assert.Equal(t, []string{"rw", mount.ParentLayerCimPathsFlag + `["C:\\cim\\2.cim"]`}, cim.Options, "the input is not modified")

	assert.Equal(t, []mount.Mount{cim}, imageVolumeMountOptions([]mount.Mount{cim}, false))
}
