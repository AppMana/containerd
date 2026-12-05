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
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
	ocicimlayer "github.com/Microsoft/hcsshim/pkg/ociwclayer/cim"
	"github.com/containerd/errdefs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/windows"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/images/imagetest"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/internal/cimlayer"
	snapshotswindows "github.com/containerd/containerd/v2/plugins/snapshots/windows"
)

var (
	offreg        = windows.NewLazySystemDLL("offreg.dll")
	orCreateHive  = offreg.NewProc("ORCreateHive")
	orSaveHive    = offreg.NewProc("ORSaveHive")
	orCloseHive   = offreg.NewProc("ORCloseHive")
	hiveFileNames = []string{"SYSTEM", "SOFTWARE", "SAM", "SECURITY", "DEFAULT"}
)

// emptyHive returns an empty registry hive file in the format of this host.
func emptyHive(t *testing.T, dir, name string) []byte {
	t.Helper()
	var h uintptr
	if r, _, _ := orCreateHive.Call(uintptr(unsafe.Pointer(&h))); r != 0 {
		t.Fatalf("ORCreateHive: %v", windows.Errno(r))
	}
	p := filepath.Join(dir, name)
	pp, err := windows.UTF16PtrFromString(p)
	if err != nil {
		t.Fatal(err)
	}
	r, _, _ := orSaveHive.Call(h, uintptr(unsafe.Pointer(pp)), 10, 0)
	orCloseHive.Call(h) //nolint:errcheck
	if r != 0 {
		t.Fatalf("ORSaveHive: %v", windows.Errno(r))
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type tarEntry struct {
	name string
	dir  bool
	data []byte
}

func layerTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: tar.TypeReg, Size: int64(len(e.data)), Mode: 0o644}
		if e.dir {
			h = &tar.Header{Name: e.name + "/", Typeflag: tar.TypeDir, Mode: 0o755}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tarNames returns the names of the files and whiteouts in a layer, without
// its directories, which a scratch export writes for every directory whose
// metadata the mount changed, and without its registry hives.
func tarNames(t *testing.T, r io.Reader) []string {
	t.Helper()
	var names []string
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeDir || strings.HasPrefix(h.Name, "Hives/") {
			continue
		}
		names = append(names, h.Name)
	}
	sort.Strings(names)
	return names
}

func readBlob(t *testing.T, ctx context.Context, store content.Store, desc ocispec.Descriptor) []byte {
	t.Helper()
	b, err := content.ReadBlob(ctx, store, desc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mountScratch(t *testing.T, mounts []mount.Mount, change func(root string)) {
	t.Helper()
	ctx := context.Background()
	parentCims, err := mount.GetParentCimPaths(&mounts[0])
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	root, err := ocicimlayer.MountScratch(ctx, mounts[0].Source, parentCims[0], target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ocicimlayer.Unmount(ctx, target); err != nil {
			t.Fatal(err)
		}
	}()
	change(root)
}

// A scratch snapshot committed to a layer CIM keeps its changes for the
// snapshots above it, and both it and its committed view compare to the layer
// it was committed from.
func TestCimDiffCompareCommittedScratch(t *testing.T) {
	if !cimfs.IsCimFSSupported() {
		t.Skip("CimFS is not supported on this host")
	}
	if err := winio.EnableProcessPrivileges([]string{winio.SeBackupPrivilege, winio.SeRestorePrivilege, winio.SeSecurityPrivilege}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	root := t.TempDir()
	store := imagetest.NewContentStore(ctx, t).Store
	sn, err := snapshotswindows.NewCimFSSnapshotter(filepath.Join(root, "snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	defer sn.Close()
	differ, err := NewCimDiff(store)
	if err != nil {
		t.Fatal(err)
	}

	hives := t.TempDir()
	base := []tarEntry{
		{name: "Files", dir: true},
		{name: "Files/Windows", dir: true},
		{name: "Files/Windows/System32", dir: true},
		{name: "Files/Windows/System32/config", dir: true},
		{name: "Files/License.txt", data: []byte("license")},
		{name: "Files/keep.txt", data: []byte("keep")},
		{name: "Files/d", dir: true},
		{name: "Files/d/x.txt", data: []byte("x")},
	}
	for _, h := range hiveFileNames {
		base = append(base, tarEntry{name: "Files/Windows/System32/config/" + h, data: emptyHive(t, hives, h)})
	}
	blob := layerTar(t, base)
	baseDesc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	if err := content.WriteBlob(ctx, store, "base", bytes.NewReader(blob), baseDesc); err != nil {
		t.Fatal(err)
	}
	extractKey := "extract-1 base"
	mounts, err := sn.Prepare(ctx, extractKey, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := differ.Apply(ctx, baseDesc, mounts); err != nil {
		t.Fatal(err)
	}
	if err := sn.Commit(ctx, "base", extractKey); err != nil {
		t.Fatal(err)
	}

	scratch, err := sn.Prepare(ctx, "scratch", "base")
	if err != nil {
		t.Fatal(err)
	}
	mountScratch(t, scratch, func(r string) {
		if err := os.WriteFile(filepath.Join(r, "new.txt"), []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"License.txt", `d\x.txt`} {
			if err := os.Remove(filepath.Join(r, p)); err != nil {
				t.Fatal(err)
			}
		}
	})
	lower, err := sn.View(ctx, "lower", "base")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Files/.wh.License.txt", "Files/d/.wh.x.txt", "Files/new.txt"}

	scratchDesc, err := differ.Compare(ctx, lower, scratch, diff.WithMediaType(ocispec.MediaTypeImageLayer))
	if err != nil {
		t.Fatal(err)
	}
	if got := tarNames(t, bytes.NewReader(readBlob(t, ctx, store, scratchDesc))); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("scratch diff holds %v, want %v", got, want)
	}

	if err := sn.Commit(ctx, "layer", "scratch"); err != nil {
		t.Fatal(err)
	}
	upper, err := sn.View(ctx, "upper", "layer")
	if err != nil {
		t.Fatal(err)
	}
	layerDir, err := upper[0].GetParentPaths()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(layerDir[0], "sandbox.vhdx")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("committed snapshot keeps its scratch: %v", err)
	}
	if _, err := os.Stat(cimlayer.TarPath(layerDir[0])); err != nil {
		t.Errorf("committed snapshot has no layer: %v", err)
	}
	layerDesc, err := differ.Compare(ctx, lower, upper, diff.WithMediaType(ocispec.MediaTypeImageLayerGzip))
	if err != nil {
		t.Fatal(err)
	}
	if layerDesc.MediaType != ocispec.MediaTypeImageLayerGzip {
		t.Errorf("committed layer diff media type %s", layerDesc.MediaType)
	}
	info, err := store.Info(ctx, layerDesc.Digest)
	if err != nil {
		t.Fatal(err)
	}
	ra, err := store.ReaderAt(ctx, layerDesc)
	if err != nil {
		t.Fatal(err)
	}
	defer ra.Close()
	processor := diff.NewProcessorChain(layerDesc.MediaType, content.NewReader(ra))
	if processor, err = diff.GetProcessor(ctx, processor, nil); err != nil {
		t.Fatal(err)
	}
	uncompressed, err := io.ReadAll(processor)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Labels["containerd.io/uncompressed"]; got != digest.FromBytes(uncompressed).String() {
		t.Errorf("uncompressed label %q, want %s", got, digest.FromBytes(uncompressed))
	}
	if got := tarNames(t, bytes.NewReader(uncompressed)); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("committed layer diff holds %v, want %v", got, want)
	}

	child, err := sn.Prepare(ctx, "child", "layer")
	if err != nil {
		t.Fatal(err)
	}
	mountScratch(t, child, func(r string) {
		if b, err := os.ReadFile(filepath.Join(r, "new.txt")); err != nil || string(b) != "new" {
			t.Errorf("new.txt over the committed layer: %q %v", b, err)
		}
		for _, p := range []string{"License.txt", `d\x.txt`} {
			if _, err := os.Stat(filepath.Join(r, p)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s over the committed layer: %v", p, err)
			}
		}
		if b, err := os.ReadFile(filepath.Join(r, "keep.txt")); err != nil || string(b) != "keep" {
			t.Errorf("keep.txt over the committed layer: %q %v", b, err)
		}
	})

	if _, err := differ.Compare(ctx, nil, upper); !errdefs.IsNotImplemented(err) {
		t.Errorf("compare of a layer to no layers below its parent: %v", err)
	}
	if _, err := differ.Compare(ctx, lower, child); !errdefs.IsNotImplemented(err) {
		t.Errorf("compare of a scratch to layers other than its parents: %v", err)
	}

	for _, k := range []string{"child", "upper", "lower", "layer", "base"} {
		if err := sn.Remove(ctx, k); err != nil {
			t.Errorf("remove %s: %v", k, err)
		}
	}
}
