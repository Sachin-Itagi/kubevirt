/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

// memlock-plugin is a node hook plugin for ppc64le. libvirt always applies a
// RLIMIT_MEMLOCK to the QEMU process of a ppc64 KVM guest (hash page table and
// DMA window accounting). The non-root virt-launcher inherits a small hard
// limit and has no CAP_SYS_RESOURCE, so libvirt cannot raise it and the guest
// fails to start. Before the domain is defined, this plugin raises the
// RLIMIT_MEMLOCK of the VMI's virtqemud to unlimited, which lets libvirt set
// the limit on the QEMU child without any extra capability.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mitchellh/go-ps"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginsv1alpha1 "kubevirt.io/kubevirt/pkg/hooks/plugins/v1alpha1"
	"kubevirt.io/kubevirt/pkg/hypervisor/common"
	grpcutil "kubevirt.io/kubevirt/pkg/util/net/grpc"
)

const (
	defaultSocketPath = "/var/run/kubevirt-private/ppc64le-memlock/hook.sock"

	// virtqemud is started together with the launcher pod, but the hook can run
	// before it shows up, so the lookup is retried for a short time.
	defaultLookupTimeout  = 8 * time.Second
	defaultLookupInterval = 500 * time.Millisecond

	launcherBinary = "virt-launcher"
	launcherUIDArg = "--uid"
)

type server struct {
	lookupTimeout  time.Duration
	lookupInterval time.Duration
	listProcesses  func() ([]ps.Process, error)
	readCmdline    func(pid int) ([]byte, error)
}

func newServer() *server {
	return &server{
		lookupTimeout:  defaultLookupTimeout,
		lookupInterval: defaultLookupInterval,
		listProcesses:  ps.Processes,
		readCmdline: func(pid int) ([]byte, error) {
			return os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		},
	}
}

func (s *server) ExecuteNodeHook(ctx context.Context, req *pluginsv1alpha1.ExecuteNodeHookRequest) (*pluginsv1alpha1.ExecuteNodeHookResponse, error) {
	vmi, err := parseVMI(req.Vmi)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}

	pid, err := s.waitForVirtqemud(ctx, vmi.uid)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "vmi %s: %v", vmi.name, err)
	}

	if err := common.SetProcessMemoryLockUnlimited(pid); err != nil {
		return nil, status.Errorf(codes.Internal, "vmi %s: virtqemud pid %d: %v", vmi.name, pid, err)
	}

	log.Printf("%s: set RLIMIT_MEMLOCK=unlimited on virtqemud pid %d (vmi %s)", req.HookPoint, pid, vmi.name)
	return &pluginsv1alpha1.ExecuteNodeHookResponse{}, nil
}

func (s *server) waitForVirtqemud(ctx context.Context, uid string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, s.lookupTimeout)
	defer cancel()

	ticker := time.NewTicker(s.lookupInterval)
	defer ticker.Stop()

	for {
		pid, err := s.findVirtqemud(uid)
		if err == nil {
			return pid, nil
		}
		select {
		case <-ctx.Done():
			return 0, err
		case <-ticker.C:
		}
	}
}

// findVirtqemud returns the pid of the virtqemud started by the virt-launcher of the VMI with the given UID.
func (s *server) findVirtqemud(uid string) (int, error) {
	processes, err := s.listProcesses()
	if err != nil {
		return 0, fmt.Errorf("listing processes: %w", err)
	}

	launcherPid := 0
	for _, process := range processes {
		cmdline, err := s.readCmdline(process.Pid())
		if err != nil {
			// the process may have exited in the meantime
			continue
		}
		if isLauncherForUID(cmdline, uid) {
			launcherPid = process.Pid()
			break
		}
	}
	if launcherPid == 0 {
		return 0, fmt.Errorf("%s for VMI uid %s not found", launcherBinary, uid)
	}

	virtqemud, err := common.FindVirtqemudProcess(processes, launcherPid)
	if err != nil {
		return 0, err
	}
	if virtqemud == nil {
		return 0, fmt.Errorf("virtqemud not found under %s pid %d", launcherBinary, launcherPid)
	}
	return virtqemud.Pid(), nil
}

// isLauncherForUID reports whether the NUL separated /proc/<pid>/cmdline belongs to the virt-launcher
// of the VMI with the given UID. virt-launcher-monitor is started with the same arguments, so the
// binary name is checked as well.
func isLauncherForUID(cmdline []byte, uid string) bool {
	args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
	if filepath.Base(string(args[0])) != launcherBinary {
		return false
	}
	for i := 0; i+1 < len(args); i++ {
		if string(args[i]) == launcherUIDArg && string(args[i+1]) == uid {
			return true
		}
	}
	return false
}

type vmiIdentity struct {
	name string
	uid  string
}

func parseVMI(raw []byte) (vmiIdentity, error) {
	var vmi struct {
		Metadata struct {
			Name string `json:"name"`
			UID  string `json:"uid"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &vmi); err != nil {
		return vmiIdentity{}, fmt.Errorf("decoding VMI: %w", err)
	}
	if vmi.Metadata.UID == "" {
		return vmiIdentity{}, errors.New("VMI has no metadata.uid")
	}
	return vmiIdentity{name: vmi.Metadata.Name, uid: vmi.Metadata.UID}, nil
}

func main() {
	socketPath := flag.String("socket", defaultSocketPath, "Path to the gRPC unix socket")
	flag.Parse()

	lis, err := grpcutil.CreateSocket(*socketPath)
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", *socketPath, err)
	}
	defer lis.Close()

	grpcServer := grpc.NewServer()
	pluginsv1alpha1.RegisterNodeHookServiceServer(grpcServer, newServer())

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		log.Println("Received shutdown signal")
		grpcServer.GracefulStop()
	}()

	log.Printf("listening on %s", *socketPath)
	if err := grpcServer.Serve(lis); err != nil {
		log.Fatalf("gRPC server failed: %v", err)
	}
}
