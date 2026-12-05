//go:build windows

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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Microsoft/hcsshim/pkg/cimfs"

	"github.com/containerd/containerd/v2/core/mount"
)

func TestGetOptionByPrefix(t *testing.T) {
	cimPath := "C:\\fake\\cim\\path.cim"
	cimPathOpt := mount.LayerCimPathFlag + cimPath
	parentCimPaths := []string{"C:\\fake\\parent1.cim", "C:\\fake\\parent2.cim"}
	parentCimLayersJSON, _ := json.Marshal(parentCimPaths)
	parentCimLayersOpt := mount.ParentLayerCimPathsFlag + string(parentCimLayersJSON)
	m := &mount.Mount{
		Source:  "C:\\foo\\bar",
		Type:    mount.CimFSMountType,
		Options: []string{cimPathOpt, parentCimLayersOpt},
	}

	parsedCimPath, err := mount.GetCimPath(m)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if cimPath != parsedCimPath {
		t.Errorf("Expected `%s`, got `%s`", cimPath, parsedCimPath)
	}

	parsedParentCimPaths, err := mount.GetParentCimPaths(m)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(parsedParentCimPaths) != 2 ||
		parsedParentCimPaths[0] != parentCimPaths[0] ||
		parsedParentCimPaths[1] != parentCimPaths[1] {
		t.Errorf("Expected `%v`, got `%v`", parentCimPaths, parsedParentCimPaths)
	}
}

// Temporary files a CIM writer of an earlier process left would fail the
// writes of this process, so the snapshotter removes them when it starts.
func TestCimFSSnapshotterRemovesLeftoverCimTempFiles(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	root := t.TempDir()
	cimDir := filepath.Join(root, "snapshots", "snapshots", "cim-layers")
	if err := os.MkdirAll(cimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"cim-0.tmp", "cim-1.tmp", "1.cim"} {
		if err := os.WriteFile(filepath.Join(cimDir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sn, err := NewCimFSSnapshotter(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	defer sn.Close()
	es, err := os.ReadDir(cimDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "1.cim" {
		t.Errorf("cim-layers holds %v, want only 1.cim", names)
	}
}
