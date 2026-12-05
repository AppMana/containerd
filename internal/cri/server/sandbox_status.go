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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/containerd/log"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"

	podsandboxtypes "github.com/containerd/containerd/v2/internal/cri/server/podsandbox/types"
	sandboxstore "github.com/containerd/containerd/v2/internal/cri/store/sandbox"
	"github.com/containerd/containerd/v2/pkg/netns"
	"github.com/containerd/errdefs"
)

// PodSandboxStatus returns the status of the PodSandbox.
func (c *criService) PodSandboxStatus(ctx context.Context, r *runtime.PodSandboxStatusRequest) (*runtime.PodSandboxStatusResponse, error) {
	sandbox, err := c.sandboxStore.Get(r.GetPodSandboxId())
	if err != nil {
		return nil, fmt.Errorf("an error occurred when try to find sandbox: %w", err)
	}

	ip, additionalIPs, err := c.getIPs(sandbox)
	if err != nil {
		return nil, fmt.Errorf("failed to get sandbox ip: %w", err)
	}

	var (
		createdAt time.Time
		state     string
		info      map[string]string
	)
	cstatus, err := c.sandboxService.SandboxStatus(ctx, sandbox.Sandboxer, sandbox.ID, r.GetVerbose())
	if err != nil {
		// If the shim died unexpectedly (segfault etc.) let's set the state as
		// NOTREADY and not just error out to make k8s and clients like crictl
		// happy. If we get back ErrNotFound from controller.Status above while
		// we're using the shim-mode controller, this is a decent indicator it
		// exited unexpectedly. We can use the fact that we successfully retrieved
		// the sandbox object from the store above to tell that this is true, otherwise
		// if we followed the normal k8s convention of StopPodSandbox -> RemovePodSandbox,
		// we wouldn't have that object in the store anymore.
		if !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("failed to query controller status: %w", err)
		}
		state = runtime.PodSandboxState_SANDBOX_NOTREADY.String()
		if r.GetVerbose() {
			info, err = toDeletedCRISandboxInfo(sandbox)
			if err != nil {
				return nil, err
			}
		}
	} else {
		state = cstatus.State
		createdAt = cstatus.CreatedAt
		info = cstatus.Info
	}

	if info == nil {
		info = make(map[string]string)
	}
	if err := setUpdatedResources(ctx, sandbox, info); err != nil {
		return nil, err
	}
	if state == runtime.PodSandboxState_SANDBOX_READY.String() {
		if err := c.checkPodSandboxNetwork(ctx, sandbox); err != nil {
			log.G(ctx).WithError(err).Warnf("CNI CHECK failed for sandbox %q, reporting sandbox not ready", sandbox.ID)
			state = runtime.PodSandboxState_SANDBOX_NOTREADY.String()
		}
	}

	status := toCRISandboxStatus(sandbox.Metadata, state, createdAt, ip, additionalIPs)
	if status.GetCreatedAt() == 0 {
		// CRI doesn't allow CreatedAt == 0.
		sandboxInfo, err := c.client.SandboxStore().Get(ctx, sandbox.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to get sandbox %q from metadata store: %w", sandbox.ID, err)
		}
		status.CreatedAt = sandboxInfo.CreatedAt.UnixNano()
	}

	return &runtime.PodSandboxStatusResponse{
		Status: status,
		Info:   info,
	}, nil
}

func (c *criService) getIPs(sandbox sandboxstore.Sandbox) (string, []string, error) {
	config := sandbox.Config

	// For sandboxes using the node network we are not
	// responsible for reporting the IP.
	if hostNetwork(config) {
		return "", nil, nil
	}

	if closed, err := sandbox.NetNS.Closed(); err != nil {
		return "", nil, fmt.Errorf("check network namespace closed: %w", err)
	} else if closed {
		return "", nil, nil
	}

	return sandbox.IP, sandbox.AdditionalIPs, nil
}

// setUpdatedResources sets updated pod sandbox resources in the sandbox info.
func setUpdatedResources(ctx context.Context, sandbox sandboxstore.Sandbox, info map[string]string) error {
	var sbInfo podsandboxtypes.SandboxInfo
	if info == nil {
		return nil
	}
	if i, ok := info["info"]; ok {
		if err := json.Unmarshal([]byte(i), &sbInfo); err != nil {
			return fmt.Errorf("failed to unmarshal sandbox info: %w", err)
		}
	}

	if overhead := sandbox.Status.Get().Overhead; overhead != nil {
		sbInfo.Overhead = overhead
	}
	if resources := sandbox.Status.Get().Resources; resources != nil {
		sbInfo.Resources = resources
	}

	infoBytes, err := json.Marshal(sbInfo)
	if err != nil {
		return fmt.Errorf("failed to marshal sandbox info: %w", err)
	}
	info["info"] = string(infoBytes)

	return nil
}

// sandboxNetNSClosed reports whether a sandbox's network namespace is gone.
// On Windows it queries HNS.
var sandboxNetNSClosed = (*netns.NetNS).Closed

// checkPodSandboxNetwork returns an error only when the network plugin ran CNI
// CHECK and reported the sandbox network broken. Failures to reach a verdict,
// such as an HNS query error or a plugin that could not start, keep the sandbox
// ready: kubelet recreates a not-ready sandbox and kills all of its containers.
func (c *criService) checkPodSandboxNetwork(ctx context.Context, sandbox sandboxstore.Sandbox) error {
	if c.config.CniConfig.NetworkPluginDisableCheckPodStatus || hostNetwork(sandbox.Config) || sandbox.CNIResult == nil {
		return nil
	}
	netPlugin := c.getNetworkPlugin(sandbox.RuntimeHandler)
	if netPlugin == nil {
		return nil
	}
	opts, err := cniNamespaceOpts(sandbox.ID, sandbox.Config)
	if err != nil {
		return fmt.Errorf("get cni namespace options: %w", err)
	}
	return c.sandboxNetworkChecks.check(ctx, sandbox.ID, func(ctx context.Context) error {
		if sandbox.NetNS != nil {
			closed, err := netNSClosed(ctx, sandbox.NetNS)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
				log.G(ctx).WithError(err).Warnf("Skipping CNI CHECK for sandbox %q: network namespace query failed", sandbox.ID)
				return nil
			}
			if closed {
				return nil
			}
		}
		err := netPlugin.Check(ctx, sandbox.ID, sandbox.NetNSPath, opts...)
		if err == nil || isCNIPluginCheckUnsupported(err) {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !isCNIPluginCheckVerdict(err) {
			log.G(ctx).WithError(err).Warnf("CNI CHECK for sandbox %q reached no verdict, keeping sandbox ready", sandbox.ID)
			return nil
		}
		return err
	})
}

func netNSClosed(ctx context.Context, n *netns.NetNS) (bool, error) {
	type result struct {
		closed bool
		err    error
	}
	query := sandboxNetNSClosed
	done := make(chan result, 1)
	go func() {
		closed, err := query(n)
		done <- result{closed, err}
	}()
	select {
	case r := <-done:
		return r.closed, r.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// isCNIPluginCheckVerdict reports whether err is an error result the plugin
// returned from CHECK. libcni reports a plugin that exited without an error
// result, or could not be started, with code 0.
func isCNIPluginCheckVerdict(err error) bool {
	var pluginErr *cnitypes.Error
	return errors.As(err, &pluginErr) && pluginErr.Code != 0
}

func isCNIPluginCheckUnsupported(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "does not support the check command") ||
		strings.Contains(msg, "unknown cni_command") ||
		strings.Contains(msg, "unknown cni command") ||
		strings.Contains(msg, "unsupported cni command")
}

// toCRISandboxStatus converts sandbox metadata into CRI pod sandbox status.
func toCRISandboxStatus(meta sandboxstore.Metadata, status string, createdAt time.Time, ip string, additionalIPs []string) *runtime.PodSandboxStatus {
	// Set sandbox state to NOTREADY by default.
	state := runtime.PodSandboxState_SANDBOX_NOTREADY
	if value, ok := runtime.PodSandboxState_value[status]; ok {
		state = runtime.PodSandboxState(value)
	}
	nsOpts := meta.Config.GetLinux().GetSecurityContext().GetNamespaceOptions()
	var ips []*runtime.PodIP
	for _, additionalIP := range additionalIPs {
		ips = append(ips, &runtime.PodIP{Ip: additionalIP})
	}
	return &runtime.PodSandboxStatus{
		Id:        meta.ID,
		Metadata:  meta.Config.GetMetadata(),
		State:     state,
		CreatedAt: createdAt.UnixNano(),
		Network: &runtime.PodSandboxNetworkStatus{
			Ip:            ip,
			AdditionalIps: ips,
		},
		Linux: &runtime.LinuxPodSandboxStatus{
			Namespaces: &runtime.Namespace{
				Options: nsOpts,
			},
		},
		Labels:         meta.Config.GetLabels(),
		Annotations:    meta.Config.GetAnnotations(),
		RuntimeHandler: meta.RuntimeHandler,
	}
}

// toDeletedCRISandboxInfo converts cached sandbox to CRI sandbox status response info map.
// In most cases, controller.Status() with verbose=true should have SandboxInfo in the return,
// but if controller.Status() returns a NotFound error,
// we should fallback to get SandboxInfo from cached sandbox itself.
func toDeletedCRISandboxInfo(sandbox sandboxstore.Sandbox) (map[string]string, error) {
	si := &podsandboxtypes.SandboxInfo{
		Pid:       sandbox.Status.Get().Pid,
		Config:    sandbox.Config,
		CNIResult: sandbox.CNIResult,
	}

	// If processStatus is empty, it means that the task is deleted. Apply "deleted"
	// status which does not exist in containerd.
	si.Status = "deleted"

	if sandbox.NetNS != nil {
		// Add network closed information if sandbox is not using host network.
		closed, err := sandbox.NetNS.Closed()
		if err != nil {
			return nil, fmt.Errorf("failed to check network namespace closed: %w", err)
		}
		si.NetNSClosed = closed
	}

	si.Metadata = &sandbox.Metadata

	infoBytes, err := json.Marshal(si)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal info %v: %w", si, err)
	}

	return map[string]string{
		"info": string(infoBytes),
	}, nil
}
