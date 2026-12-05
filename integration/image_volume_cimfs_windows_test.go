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

package integration

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/hcsshim"
	"github.com/Microsoft/hcsshim/computestorage"
	"github.com/Microsoft/hcsshim/osversion"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// cimfsImageVolumeImages are a process-isolated container image and an image
// volume image for the host's Windows build. The volume image is a Nano Server
// base layer with file layers on top.
func cimfsImageVolumeImages(t *testing.T) (container, volume string) {
	switch b := osversion.Build(); b {
	case osversion.LTSC2022:
		return "mcr.microsoft.com/windows/nanoserver@sha256:0b85b25c76e25efeb8e5f772d1d44bc24a54e0a8e4917385bc810a847952cdea",
			"mcr.microsoft.com/dotnet/runtime@sha256:fe21879454457982345c5bd0f5ad45ec70e6692b406bfc0d7e3cd2f73119e234"
	case osversion.LTSC2025:
		return "mcr.microsoft.com/windows/nanoserver@sha256:5c42e42b31816a3a7619cb71b4f14353793a47293e198dbde8fe4fce2c8935cb",
			"mcr.microsoft.com/dotnet/runtime@sha256:1c3872e0a92ef6327d36feed7a776ac01e6deb91451de643cddf3331d9114021"
	default:
		t.Fatalf("no test images for Windows build %d", b)
		return "", ""
	}
}

const cimfsImageVolumePath = `C:\appmana-plugin`

// startCimfsImageVolumeContainer starts a container with the volume image
// mounted read-only, checks what it sees there and returns the container and
// the root of the CIM volume holding the image volume.
func startCimfsImageVolumeContainer(t *testing.T, sb string, sbConfig *runtime.PodSandboxConfig, name string) (string, string) {
	containerImage, volumeImage := cimfsImageVolumeImages(t)
	cfg := ContainerConfig(name, containerImage,
		WithCommand("cmd", "/c", "ping -t 127.0.0.1"),
		WithImageVolumeMount(volumeImage, "", cimfsImageVolumePath),
	)
	cn, err := runtimeService.CreateContainer(sb, cfg, sbConfig)
	require.NoError(t, err)
	require.NoError(t, runtimeService.StartContainer(cn))

	status, err := runtimeService.ContainerStatus(cn)
	require.NoError(t, err)
	var root string
	for _, m := range status.GetMounts() {
		if strings.EqualFold(m.GetContainerPath(), cimfsImageVolumePath) {
			root = m.GetHostPath()
		}
	}
	listing, listErr, err := runtimeService.ExecSync(cn, []string{"cmd", "/c", "dir /a " + cimfsImageVolumePath}, time.Minute)
	t.Logf("in the container, dir %s (%v): %s %s", cimfsImageVolumePath, err, listing, listErr)
	hostEntries, err := os.ReadDir(root)
	var hostNames []string
	for _, e := range hostEntries {
		hostNames = append(hostNames, e.Name())
	}
	t.Logf("on the host, %s (%v): %v", root, err, hostNames)
	if c, err := GetContainer(cn); err == nil {
		var spec struct {
			Mounts []struct{ Source, Destination string } `json:"mounts"`
		}
		if err := json.Unmarshal(c.Spec.GetValue(), &spec); err == nil {
			t.Logf("spec mounts: %+v", spec.Mounts)
		}
	}

	stdout, stderr, err := runtimeService.ExecSync(cn, []string{"cmd", "/c", `dir /b /s ` + cimfsImageVolumePath + `\dotnet.exe`}, time.Minute)
	require.NoError(t, err, "a file from the volume image's top layer: %s %s", stdout, stderr)
	require.Contains(t, strings.ToLower(string(stdout)), strings.ToLower(cimfsImageVolumePath+`\Program Files\dotnet\dotnet.exe`))
	stdout, stderr, err = runtimeService.ExecSync(cn, []string{"cmd", "/c", `type ` + cimfsImageVolumePath + `\License.txt`}, time.Minute)
	require.NoError(t, err, "a file from the volume image's base layer: %s", stderr)
	require.NotEmpty(t, stdout, "License.txt from the volume image's base layer")

	_, _, err = runtimeService.ExecSync(cn, []string{"cmd", "/c", `echo x>` + cimfsImageVolumePath + `\written.txt`}, time.Minute)
	require.Error(t, err, "a write to the read-only image volume succeeded")

	require.True(t, strings.HasPrefix(root, `\\?\Volume{`), "image volume host path %q is not a mounted CIM volume", root)
	_, err = os.Stat(root)
	require.NoError(t, err)
	return cn, root
}

// TestImageVolumeCimFS runs a read-only image volume on the cimfs snapshotter
// through a container restart, a pod restart and a pod deletion, and checks
// that stopping a pod releases the CIM volume it mounted.
func TestImageVolumeCimFS(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	containerImage, volumeImage := cimfsImageVolumeImages(t)
	EnsureImageExists(t, containerImage)
	EnsureImageExists(t, volumeImage)
	start := startCimfsImageVolumeContainer

	ns := "image-volume-cimfs"
	sbConfig := PodSandboxConfig("sandbox", ns)

	removeContainer := func(t *testing.T, cn string) {
		require.NoError(t, runtimeService.StopContainer(cn, 10))
		require.NoError(t, runtimeService.RemoveContainer(cn))
	}
	released := func(t *testing.T, root string) {
		_, err := os.Stat(root)
		require.Error(t, err, "CIM volume %s is still mounted", root)
		t.Logf("released %s: %v", root, err)
	}

	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	cn, root := start(t, sb, sbConfig, "first")

	t.Log("Restart the container: the pod keeps its CIM volume")
	removeContainer(t, cn)
	cn, again := start(t, sb, sbConfig, "restarted")
	require.Equal(t, root, again)
	removeContainer(t, cn)

	t.Log("Restart the pod: stopping it releases the CIM volume")
	require.NoError(t, runtimeService.StopPodSandbox(sb))
	released(t, root)
	require.NoError(t, runtimeService.RemovePodSandbox(sb))

	stopped := []string{sb}
	sbConfig.Metadata.Attempt++
	sb, err = runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	cn, root = start(t, sb, sbConfig, "after-pod-restart")
	removeContainer(t, cn)

	t.Log("Delete the pod: the CIM volume and the volume's snapshot go")
	require.NoError(t, runtimeService.StopPodSandbox(sb))
	require.NoError(t, runtimeService.RemovePodSandbox(sb))
	released(t, root)
	stopped = append(stopped, sb)

	var leaked []string
	require.NoError(t, containerdClient.SnapshotService("cimfs").Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		for _, id := range stopped {
			if strings.Contains(info.Name, id) {
				leaked = append(leaked, info.Name)
			}
		}
		return nil
	}))
	require.Empty(t, leaked, "image volume snapshots of the stopped pods")
}

// TestImageVolumeCimFSAfterVolumeGone stops and removes a pod whose CIM volume
// is gone, as every CIM volume is after the host restarts.
func TestImageVolumeCimFSAfterVolumeGone(t *testing.T) {
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	containerImage, volumeImage := cimfsImageVolumeImages(t)
	EnsureImageExists(t, containerImage)
	EnsureImageExists(t, volumeImage)
	cfg, err := CRIConfig()
	require.NoError(t, err)

	sbConfig := PodSandboxConfig("sandbox", "image-volume-cimfs-gone")
	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	cn, root := startCimfsImageVolumeContainer(t, sb, sbConfig, "volume-gone")
	require.NoError(t, runtimeService.StopContainer(cn, 10))

	end := strings.Index(root, "}")
	require.Positive(t, end, "CIM root %s is not on a volume", root)
	volume := root[:end+1] + `\`
	require.NoError(t, cimfs.Unmount(volume))
	_, err = os.Stat(root)
	require.Error(t, err, "%s is reachable after its volume was unmounted", root)

	require.NoError(t, runtimeService.StopPodSandbox(sb))
	require.NoError(t, runtimeService.RemovePodSandbox(sb))

	_, err = os.Stat(filepath.Join(cfg.StateDir, "image-volumes", sb))
	require.True(t, os.IsNotExist(err), "image volume directory of the removed pod: %v", err)
	var leaked []string
	require.NoError(t, containerdClient.SnapshotService("cimfs").Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		if strings.Contains(info.Name, sb) {
			leaked = append(leaked, info.Name)
		}
		return nil
	}))
	require.Empty(t, leaked, "image volume snapshots of the removed pod")
}

// cimfsMountRoot returns the host path of the container's mount at
// containerPath.
func cimfsMountRoot(t *testing.T, cn, containerPath string) string {
	t.Helper()
	status, err := runtimeService.ContainerStatus(cn)
	require.NoError(t, err)
	for _, m := range status.GetMounts() {
		if strings.EqualFold(m.GetContainerPath(), containerPath) {
			require.True(t, strings.HasPrefix(m.GetHostPath(), `\\?\Volume{`), "host path %q of %s is not a mounted volume", m.GetHostPath(), containerPath)
			return m.GetHostPath()
		}
	}
	t.Fatalf("container %s has no mount at %s", cn, containerPath)
	return ""
}

// stopCimfsPod stops and removes the pod, and on failure logs what the host
// sees of the scratch volumes at roots.
func stopCimfsPod(t *testing.T, sb string, roots ...string) {
	t.Helper()
	require.NoError(t, stopCimfsPodLogged(t, sb, roots...))
}

func stopCimfsPodLogged(t *testing.T, sb string, roots ...string) error {
	t.Helper()
	err := runtimeService.StopPodSandbox(sb)
	if err == nil {
		err = runtimeService.RemovePodSandbox(sb)
	}
	if err != nil {
		for _, root := range roots {
			for _, c := range []string{
				"dir /a /q " + root,
				"dir /a /q /s " + root + "WcSandboxState",
				"icacls " + root + "WcSandboxState",
				"icacls " + root + `WcSandboxState\Hives`,
				"fsutil reparsepoint query " + root + `WcSandboxState\Hives`,
			} {
				out, cErr := exec.Command("cmd", "/c", c).CombinedOutput()
				t.Logf("%s (%v):\n%s", c, cErr, out)
			}
		}
		out, _ := exec.Command("whoami", "/priv").CombinedOutput()
		t.Logf("whoami /priv:\n%s", out)
	}
	return err
}

func cmdOutput(t *testing.T, cn, command string) string {
	t.Helper()
	stdout, stderr, err := runtimeService.ExecSync(cn, []string{"cmd", "/c", command}, time.Minute)
	require.NoError(t, err, "%s: %s %s", command, stdout, stderr)
	return strings.TrimSpace(strings.ReplaceAll(string(stdout), "\r", ""))
}

func cmdFails(t *testing.T, cn, command string) {
	t.Helper()
	stdout, _, err := runtimeService.ExecSync(cn, []string{"cmd", "/c", command}, time.Minute)
	require.Error(t, err, "%s succeeded: %s", command, stdout)
}

// hostReplaceBaseFile replaces the base layer file on the scratch at root from
// the host, as the first change in the file's directory on that scratch.
func hostReplaceBaseFile(t *testing.T, root string) {
	t.Helper()
	tmp := filepath.Join(root, "host-replace.tmp")
	require.NoError(t, os.WriteFile(tmp, []byte("host"), 0o644))
	target := filepath.Join(root, cimfsBaseFile)
	require.NoError(t, os.Rename(tmp, target), "replace a base layer file first in its directory from the host")
	b, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "host", string(b))
}

// cimfsBaseFile is a file of the volume image's Nano Server base layer.
const cimfsBaseFile = `\Windows\System32\drivers\etc\hosts`

// cimfsNotices types dotnet's ThirdPartyNotices.txt, a file of the volume
// image's top layer that ContainerAdministrator may replace, under the volume
// at dir; cd takes wildcards, so the command needs no quoted path.
func cimfsNotices(dir string) string {
	return `cd /d ` + dir + `\Progr* && cd dotnet && type ThirdPartyNotices.txt`
}

// requireWritableCimFS skips a writable CimFS test on a Windows build where
// containerd refuses writable CimFS mounts; TestImageVolumeCimFSWritableRefused
// covers those builds.
func requireWritableCimFS(t *testing.T) {
	if b := osversion.Build(); b >= osversion.V25H1Server {
		t.Skipf("containerd refuses writable CimFS image volumes on Windows build %d", b)
	}
}

// TestImageVolumeCimFSWritableRefused checks that a writable image volume on
// the cimfs snapshotter fails container creation with a clear error on Windows
// build 26100 and later, where UnionFS over a CIM fails to rename over an
// image file in a directory the scratch has not copied up, and that the pod
// leaves nothing behind.
func TestImageVolumeCimFSWritableRefused(t *testing.T) {
	if b := osversion.Build(); b < osversion.V25H1Server {
		t.Skipf("Windows build %d supports writable CimFS image volumes", b)
	}
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	containerImage, volumeImage := cimfsImageVolumeImages(t)
	EnsureImageExists(t, containerImage)
	EnsureImageExists(t, volumeImage)
	cfg, err := CRIConfig()
	require.NoError(t, err)

	sbConfig := PodSandboxConfig("sandbox", "image-volume-cimfs-writable-refused")
	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	_, err = runtimeService.CreateContainer(sb, ContainerConfig("writer", containerImage,
		WithCommand("cmd", "/c", "ping -t 127.0.0.1"),
		WithWindowsUsername("ContainerAdministrator"),
		WithWritableImageVolumeMount(volumeImage, "scratch", `C:\scratch`)), sbConfig)
	require.ErrorContains(t, err, "writable CimFS mounts are not supported on Windows build 26100 or later")

	reader, err := runtimeService.CreateContainer(sb, ContainerConfig("reader", containerImage,
		WithCommand("cmd", "/c", "ping -t 127.0.0.1"),
		WithImageVolumeMount(volumeImage, "", cimfsImageVolumePath)), sbConfig)
	require.NoError(t, err, "a read-only image volume still mounts")
	require.NoError(t, runtimeService.StartContainer(reader))
	require.NotEmpty(t, cmdOutput(t, reader, `type `+cimfsImageVolumePath+cimfsBaseFile))
	root := cimfsMountRoot(t, reader, cimfsImageVolumePath)
	require.NoError(t, runtimeService.StopContainer(reader, 10))

	stopCimfsPod(t, sb, root)
	_, err = os.Stat(root)
	require.Error(t, err, "%s is still mounted after the pod stopped", root)
	_, err = os.Stat(filepath.Join(cfg.StateDir, "image-volumes", sb))
	require.True(t, os.IsNotExist(err), "image volume directory of the removed pod: %v", err)
	var leaked []string
	require.NoError(t, containerdClient.SnapshotService("cimfs").Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		if strings.Contains(info.Name, sb) {
			leaked = append(leaked, info.Name)
		}
		return nil
	}))
	require.Empty(t, leaked, "image volume snapshots of the removed pod")
}

// TestImageVolumeCimFSWritable gives each writable image volume of a pod its
// own scratch over the image on the cimfs snapshotter: containers of the pod
// share it, other volumes and pods see the image, and stopping the pod
// releases every volume and snapshot.
func TestImageVolumeCimFSWritable(t *testing.T) {
	requireWritableCimFS(t)
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	containerImage, volumeImage := cimfsImageVolumeImages(t)
	EnsureImageExists(t, containerImage)
	EnsureImageExists(t, volumeImage)
	cfg, err := CRIConfig()
	require.NoError(t, err)

	sbConfig := PodSandboxConfig("sandbox", "image-volume-cimfs-writable")
	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	stopped := false
	var roots []string
	defer func() {
		if !stopped {
			if err := stopCimfsPodLogged(t, sb, roots...); err != nil {
				t.Errorf("stop the pod: %v", err)
			}
		}
	}()
	run := func(name string, opts ...ContainerOpts) string {
		cn, err := runtimeService.CreateContainer(sb, ContainerConfig(name, containerImage,
			append([]ContainerOpts{WithCommand("cmd", "/c", "ping -t 127.0.0.1"), WithWindowsUsername("ContainerAdministrator")}, opts...)...), sbConfig)
		require.NoError(t, err)
		require.NoError(t, runtimeService.StartContainer(cn))
		return cn
	}

	first := run("first",
		WithWritableImageVolumeMount(volumeImage, "scratch", `C:\scratch`),
		WithWritableImageVolumeMount(volumeImage, "other", `C:\other`),
		WithImageVolumeMount(volumeImage, "", `C:\ro`))
	second := run("second", WithWritableImageVolumeMount(volumeImage, "scratch", `C:\scratch-again`))
	roots = []string{
		cimfsMountRoot(t, first, `C:\scratch`),
		cimfsMountRoot(t, first, `C:\other`),
		cimfsMountRoot(t, first, `C:\ro`),
	}

	// Build tools delete image files, create directories and files, replace
	// image files by moving a temporary file over them, and create then delete.
	// The volume keeps the image's ACLs: the root License.txt belongs to
	// TrustedInstaller and stays, dotnet's LICENSE.txt goes.
	cmdOutput(t, first, `del /f /s /q C:\scratch\LICENSE.txt`)
	cmdOutput(t, first, `echo new>C:\scratch\new.txt`)
	cmdOutput(t, first, `mkdir C:\scratch\Resources && echo created>C:\scratch\Resources\run.json`)
	cmdOutput(t, first, `echo renamed>C:\scratch\notices.tmp && cd /d C:\scratch\Progr* && cd dotnet && move /y C:\scratch\notices.tmp ThirdPartyNotices.txt`)

	// Copy-on-write of a base layer file: the image grants Administrators
	// full control of it, so ContainerAdministrator may replace it.
	acl := cmdOutput(t, first, `icacls C:\ro`+cimfsBaseFile)
	t.Logf("base layer file ACL: %s", acl)
	require.Regexp(t, `BUILTIN\\Administrators:(\(I\))?\(F\)`, acl, "the base layer file is not Administrators' to replace")
	cmdOutput(t, first, `echo replaced>C:\scratch\base.tmp`)
	hostReplaceBaseFile(t, cimfsMountRoot(t, first, `C:\other`))
	if out, stderr, err := runtimeService.ExecSync(first, []string{"cmd", "/c", `move /y C:\scratch\base.tmp C:\scratch` + cimfsBaseFile}, time.Minute); err != nil {
		for _, c := range []string{`dir /a C:\scratch\base.tmp`, `dir /a C:\scratch\Windows\System32\drivers\etc`, `dir /a C:\ro\Windows\System32\drivers\etc`, `icacls C:\scratch` + cimfsBaseFile} {
			o, e, cErr := runtimeService.ExecSync(first, []string{"cmd", "/c", c}, time.Minute)
			t.Logf("%s (%v): %s %s", c, cErr, o, e)
		}
		t.Fatalf("replace the base layer file: %v: %s %s", err, out, stderr)
	}
	cmdOutput(t, first, `echo x>C:\scratch\transient && del C:\scratch\transient`)

	require.Equal(t, "new", cmdOutput(t, second, `type C:\scratch-again\new.txt`))
	require.Equal(t, "created", cmdOutput(t, second, `type C:\scratch-again\Resources\run.json`))
	require.Equal(t, "renamed", cmdOutput(t, second, cimfsNotices(`C:\scratch-again`)))
	require.Equal(t, "replaced", cmdOutput(t, second, `type C:\scratch-again`+cimfsBaseFile))
	require.NotEmpty(t, cmdOutput(t, second, `type C:\scratch-again\License.txt`))
	cmdFails(t, second, `cd /d C:\scratch-again\Progr* && cd dotnet && dir /b LICENSE.txt`)
	cmdFails(t, second, `dir /b C:\scratch-again\transient`)
	cmdFails(t, second, `dir /b C:\scratch-again\notices.tmp`)
	cmdFails(t, second, `dir /b C:\scratch-again\base.tmp`)
	for _, dir := range []string{`C:\other`, `C:\ro`} {
		require.NotEmpty(t, cmdOutput(t, first, `type `+dir+`\License.txt`), dir)
		require.Equal(t, "LICENSE.txt", cmdOutput(t, first, `cd /d `+dir+`\Progr* && cd dotnet && dir /b LICENSE.txt`), dir)
		require.Contains(t, strings.ToLower(cmdOutput(t, first, `dir /b /s `+dir+`\dotnet.exe`)), `\program files\dotnet\dotnet.exe`, dir)
		require.NotEqual(t, "renamed", cmdOutput(t, first, cimfsNotices(dir)), dir)
		require.NotEqual(t, "replaced", cmdOutput(t, first, `type `+dir+cimfsBaseFile), dir)
		cmdFails(t, first, `dir /b `+dir+`\new.txt`)
		cmdFails(t, first, `dir /b `+dir+`\Resources`)
	}
	cmdFails(t, first, `echo x>C:\ro\denied.txt`)

	require.Equal(t, roots[0], cimfsMountRoot(t, second, `C:\scratch-again`), "containers of a pod share a writable volume")
	require.NotEqual(t, roots[0], roots[1], "each writable volume has its own scratch")

	t.Log("Restart the containers: the scratch stays with the pod")
	for _, cn := range []string{first, second} {
		require.NoError(t, runtimeService.StopContainer(cn, 10))
		require.NoError(t, runtimeService.RemoveContainer(cn))
	}
	third := run("third", WithWritableImageVolumeMount(volumeImage, "scratch", `C:\scratch`))
	require.Equal(t, "new", cmdOutput(t, third, `type C:\scratch\new.txt`))
	require.Equal(t, "renamed", cmdOutput(t, third, cimfsNotices(`C:\scratch`)))
	require.Equal(t, "replaced", cmdOutput(t, third, `type C:\scratch`+cimfsBaseFile))
	cmdFails(t, third, `cd /d C:\scratch\Progr* && cd dotnet && dir /b LICENSE.txt`)
	require.Equal(t, roots[0], cimfsMountRoot(t, third, `C:\scratch`))

	t.Log("Another pod sees the image, not this pod's scratch")
	readerConfig := PodSandboxConfig("reader", "image-volume-cimfs-writable")
	reader, err := runtimeService.RunPodSandbox(readerConfig, *runtimeHandler)
	require.NoError(t, err)
	t.Cleanup(func() {
		runtimeService.StopPodSandbox(reader)
		runtimeService.RemovePodSandbox(reader)
	})
	readerCn, err := runtimeService.CreateContainer(reader, ContainerConfig("reader", containerImage,
		WithCommand("cmd", "/c", "ping -t 127.0.0.1"),
		WithWindowsUsername("ContainerAdministrator"),
		WithWritableImageVolumeMount(volumeImage, "scratch", `C:\scratch`)), readerConfig)
	require.NoError(t, err)
	require.NoError(t, runtimeService.StartContainer(readerCn))
	require.NotEmpty(t, cmdOutput(t, readerCn, `type C:\scratch\License.txt`))
	require.NotEqual(t, "renamed", cmdOutput(t, readerCn, cimfsNotices(`C:\scratch`)))
	require.NotEqual(t, "replaced", cmdOutput(t, readerCn, `type C:\scratch`+cimfsBaseFile))
	cmdFails(t, readerCn, `dir /b C:\scratch\new.txt`)
	require.NotEqual(t, roots[0], cimfsMountRoot(t, readerCn, `C:\scratch`), "pods do not share a writable volume")

	t.Log("Stop the pod: every volume, scratch and snapshot goes")
	require.NoError(t, runtimeService.StopContainer(third, 10))
	stopped = true
	stopCimfsPod(t, sb, roots[:2]...)
	var lingering []string
	for _, root := range roots {
		if _, err := os.Stat(root); err == nil {
			lingering = append(lingering, root)
		}
	}
	// CimFS mounts a CIM once and counts its users: the read-only volume's
	// CIM stays while the reader pod's scratch sits on the same CIM.
	require.Subset(t, roots[2:], lingering, "scratch volumes of the stopped pod still mounted")
	t.Logf("shared with the running reader pod: %v", lingering)
	require.NoError(t, stopCimfsPodLogged(t, reader))
	for _, root := range roots {
		_, err := os.Stat(root)
		require.Error(t, err, "%s is still mounted after the last pod using it stopped", root)
	}
	removed := []string{sb, reader}
	for _, id := range removed {
		_, err = os.Stat(filepath.Join(cfg.StateDir, "image-volumes", id))
		require.True(t, os.IsNotExist(err), "image volume directory of a removed pod: %v", err)
	}
	var leaked []string
	require.NoError(t, containerdClient.SnapshotService("cimfs").Walk(ctx, func(_ context.Context, info snapshots.Info) error {
		for _, id := range removed {
			if strings.Contains(info.Name, id) {
				leaked = append(leaked, info.Name)
			}
		}
		return nil
	}))
	require.Empty(t, leaked, "image volume snapshots of the removed pods")
}

// TestImageVolumeCimFSWritableAfterVolumeGone stops and removes a pod whose
// writable image volume lost its UnionFS filter and scratch activation, as
// after the host restarts.
func TestImageVolumeCimFSWritableAfterVolumeGone(t *testing.T) {
	requireWritableCimFS(t)
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	containerImage, volumeImage := cimfsImageVolumeImages(t)
	EnsureImageExists(t, containerImage)
	EnsureImageExists(t, volumeImage)
	cfg, err := CRIConfig()
	require.NoError(t, err)

	sbConfig := PodSandboxConfig("sandbox", "image-volume-cimfs-writable-gone")
	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	cn, err := runtimeService.CreateContainer(sb, ContainerConfig("writer", containerImage,
		WithCommand("cmd", "/c", "ping -t 127.0.0.1"),
		WithWindowsUsername("ContainerAdministrator"),
		WithWritableImageVolumeMount(volumeImage, "scratch", `C:\scratch`)), sbConfig)
	require.NoError(t, err)
	require.NoError(t, runtimeService.StartContainer(cn))
	cmdOutput(t, cn, `echo new>C:\scratch\new.txt`)
	root := cimfsMountRoot(t, cn, `C:\scratch`)
	require.NoError(t, runtimeService.StopContainer(cn, 10))

	target := filepath.Join(cfg.StateDir, "image-volumes", sb, "volume-scratch")
	mounts, err := containerdClient.SnapshotService("cimfs").Mounts(ctx, target)
	require.NoError(t, err)
	require.Len(t, mounts, 1)
	require.NoError(t, computestorage.DetachOverlayFilter(ctx, root, "UnionFS"))
	home, id := filepath.Split(mounts[0].Source)
	require.NoError(t, hcsshim.DeactivateLayer(hcsshim.DriverInfo{HomeDir: home}, id))
	_, err = os.Stat(root)
	require.Error(t, err, "%s is reachable after its scratch was deactivated", root)

	stopCimfsPod(t, sb, root)
	_, err = os.Stat(filepath.Join(cfg.StateDir, "image-volumes", sb))
	require.True(t, os.IsNotExist(err), "image volume directory of the removed pod: %v", err)
	_, err = containerdClient.SnapshotService("cimfs").Stat(ctx, target)
	require.True(t, errdefs.IsNotFound(err), "snapshot of the removed pod's writable volume: %v", err)
}

// TestImageVolumeCimFSWritableRemountKeepsDeletes deletes a base layer file as
// the first change in its directory on a fresh scratch, has CRI mount the same
// scratch again, and checks that the file stays deleted.
func TestImageVolumeCimFSWritableRemountKeepsDeletes(t *testing.T) {
	requireWritableCimFS(t)
	ctx := namespaces.WithNamespace(context.Background(), "k8s.io")
	containerImage, volumeImage := cimfsImageVolumeImages(t)
	EnsureImageExists(t, containerImage)
	EnsureImageExists(t, volumeImage)
	cfg, err := CRIConfig()
	require.NoError(t, err)
	// The UnionFS state on a scratch admits only SYSTEM; containerd runs as
	// LocalSystem, this test unmounts with backup and restore privileges.
	require.NoError(t, winio.EnableProcessPrivileges([]string{winio.SeBackupPrivilege, winio.SeRestorePrivilege}))

	const deleted = `\Windows\System32\drivers\etc\services`
	sbConfig := PodSandboxConfig("sandbox", "image-volume-cimfs-remount")
	sb, err := runtimeService.RunPodSandbox(sbConfig, *runtimeHandler)
	require.NoError(t, err)
	var roots []string
	defer func() {
		if err := stopCimfsPodLogged(t, sb, roots...); err != nil {
			t.Errorf("stop the pod: %v", err)
		}
	}()
	run := func(name string) string {
		cn, err := runtimeService.CreateContainer(sb, ContainerConfig(name, containerImage,
			WithCommand("cmd", "/c", "ping -t 127.0.0.1"),
			WithWindowsUsername("ContainerAdministrator"),
			WithWritableImageVolumeMount(volumeImage, "tomb", `C:\tomb`),
			WithImageVolumeMount(volumeImage, "", `C:\ro`)), sbConfig)
		require.NoError(t, err)
		require.NoError(t, runtimeService.StartContainer(cn))
		return cn
	}

	first := run("first")
	roots = []string{cimfsMountRoot(t, first, `C:\tomb`)}
	acl := cmdOutput(t, first, `icacls C:\ro`+deleted)
	require.Regexp(t, `BUILTIN\\Administrators:(\(I\))?\(F\)`, acl, "the base layer file is not Administrators' to delete")
	cmdOutput(t, first, `del /f C:\tomb`+deleted)
	cmdFails(t, first, `dir /b C:\tomb`+deleted)
	require.NoError(t, runtimeService.StopContainer(first, 10))
	require.NoError(t, runtimeService.RemoveContainer(first))

	t.Log("Unmount the scratch as sandbox cleanup does, and have CRI mount it again")
	target := filepath.Join(cfg.StateDir, "image-volumes", sb, "volume-tomb")
	require.NoError(t, mount.UnmountAll(target, 0))
	_, err = os.Stat(roots[0])
	require.Error(t, err, "%s is still mounted", roots[0])
	require.NoError(t, os.Remove(target))
	_, err = containerdClient.SnapshotService("cimfs").Stat(ctx, target)
	require.NoError(t, err, "the scratch's snapshot stays with the pod")

	second := run("second")
	roots = append(roots, cimfsMountRoot(t, second, `C:\tomb`))
	cmdFails(t, second, `dir /b C:\tomb`+deleted)
	require.NotEmpty(t, cmdOutput(t, second, `type C:\ro`+deleted), "the read-only volume still has the file")
	require.NoError(t, runtimeService.StopContainer(second, 10))
}
