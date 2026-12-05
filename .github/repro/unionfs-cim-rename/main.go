// Command unionfs-cim-rename reproduces a UnionFS failure on Windows Server
// 2025 (build 26100): with a fresh scratch layer attached by UnionFS over a
// mounted CIM, renaming a file over a file that comes from the CIM, as the
// first change in that file's directory, fails with ERROR_FILE_NOT_FOUND. The
// same program succeeds on Windows Server 2022 (build 20348).
//
// Usage, as Administrator (or LocalSystem):
//
//	unionfs-cim-rename <work dir> <Nano Server base layer blob, .tar.gz>
package main

import (
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/Microsoft/go-winio/vhd"
	"github.com/Microsoft/hcsshim"
	"github.com/Microsoft/hcsshim/computestorage"
	"github.com/Microsoft/hcsshim/osversion"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
	ocicim "github.com/Microsoft/hcsshim/pkg/ociwclayer/cim"
	"golang.org/x/sys/windows"
)

// The base layer file to replace, in a directory nothing has changed yet.
const baseFile = `Windows\System32\drivers\etc\hosts`

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: unionfs-cim-rename <work dir> <base layer .tar.gz>")
		os.Exit(2)
	}
	if err := run(context.Background(), os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("PASS")
}

func run(ctx context.Context, work, blob string) error {
	fmt.Printf("Windows build %d\n", osversion.Build())
	if err := winio.EnableProcessPrivileges([]string{winio.SeBackupPrivilege, winio.SeRestorePrivilege}); err != nil {
		return err
	}

	// 1. Import the base layer as a CIM.
	layerDir := filepath.Join(work, "layer")
	cimPath := filepath.Join(work, "cim", "layer.cim")
	if err := os.MkdirAll(filepath.Dir(cimPath), 0o755); err != nil {
		return err
	}
	f, err := os.Open(blob)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if _, err := ocicim.ImportCimLayerFromTar(ctx, gz, layerDir, cimPath, nil, nil); err != nil {
		return fmt.Errorf("import the base layer: %w", err)
	}

	// 2. Mount the CIM.
	g, err := guid.NewV4()
	if err != nil {
		return err
	}
	volume, err := cimfs.Mount(cimPath, g, 0)
	if err != nil {
		return fmt.Errorf("mount the CIM: %w", err)
	}
	defer cimfs.Unmount(volume)
	fmt.Println("CIM volume", volume)

	// 3. A fresh, NTFS formatted scratch layer.
	scratchDir := filepath.Join(work, "scratch")
	if err := os.MkdirAll(scratchDir, 0o755); err != nil {
		return err
	}
	if err := createScratch(ctx, filepath.Join(scratchDir, "sandbox.vhdx")); err != nil {
		return err
	}
	di := hcsshim.DriverInfo{HomeDir: work}
	if err := hcsshim.ActivateLayer(di, "scratch"); err != nil {
		return fmt.Errorf("activate the scratch: %w", err)
	}
	defer hcsshim.DeactivateLayer(di, "scratch")
	root, err := hcsshim.GetLayerMountPath(di, "scratch")
	if err != nil {
		return err
	}
	if !strings.HasSuffix(root, `\`) {
		root += `\`
	}

	// 4. Attach UnionFS with the CIM's Files directory as the only parent.
	ld := computestorage.LayerData{
		FilterType: "UnionFS",
		Layers: []computestorage.Layer{{
			Id:   strings.TrimSuffix(strings.TrimPrefix(volume, `\\?\Volume{`), `}\`),
			Path: filepath.Join(volume, "Files"),
		}},
	}
	if err := computestorage.AttachOverlayFilter(ctx, root, ld); err != nil {
		return fmt.Errorf("attach UnionFS: %w", err)
	}
	defer computestorage.DetachOverlayFilter(ctx, root, "UnionFS")
	fmt.Println("union root", root)

	target := filepath.Join(root, baseFile)
	if b, err := os.ReadFile(target); err != nil || len(b) == 0 {
		return fmt.Errorf("read %s through the union: %v", target, err)
	}

	// 5. Write a new file at the root, then rename it over the base file.
	tmp := filepath.Join(root, "replacement.tmp")
	if err := os.WriteFile(tmp, []byte("replaced"), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return fmt.Errorf("rename %s over %s: %w (errno %d)", tmp, target, err, errno(err))
	}
	b, err := os.ReadFile(target)
	if err != nil {
		return err
	}
	if string(b) != "replaced" {
		return fmt.Errorf("%s holds %q after the rename", target, b)
	}
	return nil
}

func createScratch(ctx context.Context, path string) error {
	h, err := vhd.CreateVirtualDisk(path, vhd.VirtualDiskAccessNone, vhd.CreateVirtualDiskFlagNone,
		&vhd.CreateVirtualDiskParameters{Version: 2, Version2: vhd.CreateVersion2{
			MaximumSize: 20 << 30, BlockSizeInBytes: 1 << 20,
		}})
	if err != nil {
		return fmt.Errorf("create the scratch VHD: %w", err)
	}
	defer syscall.CloseHandle(h)
	if err := computestorage.FormatWritableLayerVhd(ctx, windows.Handle(h)); err != nil {
		return fmt.Errorf("format the scratch VHD: %w", err)
	}
	return nil
}

func errno(err error) uintptr {
	var e syscall.Errno
	for err != nil {
		if x, ok := err.(syscall.Errno); ok {
			e = x
			break
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			break
		}
		err = u.Unwrap()
	}
	return uintptr(e)
}
