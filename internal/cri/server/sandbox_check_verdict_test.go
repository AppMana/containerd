// Copyright The containerd Authors.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	servertesting "github.com/containerd/containerd/v2/internal/cri/testing"
	"github.com/containerd/containerd/v2/pkg/netns"
	cni "github.com/containerd/go-cni"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/stretchr/testify/require"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// checkVerdict is the error libcni returns when a plugin ran CHECK and
// reported the network broken.
func checkVerdict(msg string) error {
	return &cnitypes.Error{Code: cnitypes.ErrInternal, Msg: msg}
}

func listedState(t *testing.T, c *criService, id string) runtime.PodSandboxState {
	t.Helper()
	response, err := c.ListPodSandbox(context.Background(), &runtime.ListPodSandboxRequest{})
	require.NoError(t, err)
	for _, item := range response.Items {
		if item.Id == id {
			return item.State
		}
	}
	t.Fatalf("sandbox %q not listed", id)
	return 0
}

func TestCheckOnlyPluginVerdictReportsNotReady(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		state runtime.PodSandboxState
	}{
		{"plugin verdict", checkVerdict("pod IP is outside current enabled IPPools"), runtime.PodSandboxState_SANDBOX_NOTREADY},
		{"wrapped plugin verdict", fmt.Errorf("plugin type=%q failed (check): %w", "calico", checkVerdict("stale IPv6")), runtime.PodSandboxState_SANDBOX_NOTREADY},
		{"plugin exited without a verdict", &cnitypes.Error{Msg: "netplugin failed with no error message: exit status 0xc000013a"}, runtime.PodSandboxState_SANDBOX_READY},
		{"plugin could not start", &cnitypes.Error{Msg: `netplugin failed: "fork/exec C:\\opt\\cni\\bin\\calico.exe: The paging file is too small"`}, runtime.PodSandboxState_SANDBOX_READY},
		{"libcni error before exec", errors.New(`failed to get network "Calico" cached result: decoding version from network config: unexpected end of JSON input`), runtime.PodSandboxState_SANDBOX_READY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCRIService()
			plugin := newCountingCheckPlugin()
			plugin.setErr(tc.err)
			c.netPlugin[defaultNetworkPlugin] = plugin
			addReadyCheckSandbox(t, c, "sandbox")
			require.Equal(t, tc.state, listedState(t, c, "sandbox"))
			require.Equal(t, 1, plugin.count("sandbox"))
		})
	}
}

func addReadyCheckSandboxWithNetNS(t *testing.T, c *criService, id string) {
	t.Helper()
	sb := sandboxstore.NewSandbox(
		sandboxstore.Metadata{
			ID:        id,
			Name:      "name-" + id,
			Config:    &runtime.PodSandboxConfig{Metadata: &runtime.PodSandboxMetadata{Name: "pod-" + id, Namespace: "test", Uid: "uid-" + id}},
			NetNSPath: "netns-" + id,
			CNIResult: &cni.Result{},
		},
		sandboxstore.Status{State: sandboxstore.StateReady, CreatedAt: time.Now()},
	)
	sb.NetNS = netns.LoadNetNS("netns-" + id)
	require.NoError(t, c.sandboxStore.Add(sb))
}

func stubNetNSClosed(t *testing.T, closed func(*netns.NetNS) (bool, error)) {
	t.Helper()
	previous := sandboxNetNSClosed
	sandboxNetNSClosed = closed
	t.Cleanup(func() { sandboxNetNSClosed = previous })
}

func TestCheckNetNSQueryErrorKeepsSandboxReady(t *testing.T) {
	stubNetNSClosed(t, func(*netns.NetNS) (bool, error) {
		return false, errors.New("hcnOpenNamespace failed in Win32: The RPC server is unavailable. (0x6ba)")
	})
	c := newTestCRIService()
	plugin := servertesting.NewFakeCNIPlugin()
	c.netPlugin[defaultNetworkPlugin] = plugin
	addReadyCheckSandboxWithNetNS(t, c, "sandbox")
	require.Equal(t, runtime.PodSandboxState_SANDBOX_READY, listedState(t, c, "sandbox"))
}

func TestCheckNetNSQueryIsCachedWithTheVerdict(t *testing.T) {
	var queries atomic.Int32
	stubNetNSClosed(t, func(*netns.NetNS) (bool, error) {
		queries.Add(1)
		return false, nil
	})
	c := newTestCRIService()
	clock := &fakeCheckClock{t: time.Now()}
	c.sandboxNetworkChecks = newNetworkCheckCache(podSandboxNetworkCheckTTL, clock.now)
	c.netPlugin[defaultNetworkPlugin] = servertesting.NewFakeCNIPlugin()
	addReadyCheckSandboxWithNetNS(t, c, "sandbox")
	for range 10 {
		require.Equal(t, runtime.PodSandboxState_SANDBOX_READY, listedState(t, c, "sandbox"))
	}
	require.EqualValues(t, 1, queries.Load())
	clock.advance(podSandboxNetworkCheckTTL)
	require.Equal(t, runtime.PodSandboxState_SANDBOX_READY, listedState(t, c, "sandbox"))
	require.EqualValues(t, 2, queries.Load())
}

func TestCheckNetNSQueryHonorsCallerDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	stubNetNSClosed(t, func(*netns.NetNS) (bool, error) {
		<-release
		return false, nil
	})
	c := newTestCRIService()
	c.netPlugin[defaultNetworkPlugin] = servertesting.NewFakeCNIPlugin()
	addReadyCheckSandboxWithNetNS(t, c, "sandbox")
	sb, err := c.sandboxStore.Get("sandbox")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- c.checkPodSandboxNetwork(ctx, sb) }()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("network namespace query lost caller deadline")
	}
}
