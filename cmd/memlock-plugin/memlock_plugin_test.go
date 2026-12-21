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

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mitchellh/go-ps"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginsv1alpha1 "kubevirt.io/kubevirt/pkg/hooks/plugins/v1alpha1"
	"kubevirt.io/kubevirt/pkg/hypervisor/common"
)

type processStub struct {
	pid, ppid int
	binary    string
}

func (p processStub) Pid() int           { return p.pid }
func (p processStub) PPid() int          { return p.ppid }
func (p processStub) Executable() string { return p.binary }

func joinArgs(args ...string) string {
	out := ""
	for _, arg := range args {
		out += arg + "\x00"
	}
	return out
}

var _ = Describe("memlock-plugin", func() {
	const (
		vmiUID      = "6c63d42f-d327-4223-bf3c-8985cb99335b"
		otherVMIUID = "11111111-2222-3333-4444-555555555555"
	)

	Context("isLauncherForUID", func() {
		DescribeTable("should match only the virt-launcher of the given VMI",
			func(raw string, expected bool) {
				Expect(isLauncherForUID([]byte(raw), vmiUID)).To(Equal(expected))
			},
			Entry("virt-launcher of the VMI",
				joinArgs("/usr/bin/virt-launcher", "--name", "vm", "--uid", vmiUID, "--namespace", "default"), true),
			Entry("virt-launcher of another VMI",
				joinArgs("/usr/bin/virt-launcher", "--name", "vm", "--uid", otherVMIUID), false),
			Entry("virt-launcher-monitor carries the same arguments but is not the launcher",
				joinArgs("/usr/bin/virt-launcher-monitor", "--name", "vm", "--uid", vmiUID), false),
			Entry("--uid is the last argument without a value",
				joinArgs("/usr/bin/virt-launcher", "--uid"), false),
			Entry("unrelated process", joinArgs("/usr/sbin/virtqemud", "-f", "/etc/virtqemud.conf"), false),
			Entry("empty command line", "", false),
		)
	})

	Context("parseVMI", func() {
		It("should return the name and uid", func() {
			vmi, err := parseVMI([]byte(fmt.Sprintf(`{"metadata":{"name":"vm","uid":%q}}`, vmiUID)))
			Expect(err).ToNot(HaveOccurred())
			Expect(vmi).To(Equal(vmiIdentity{name: "vm", uid: vmiUID}))
		})

		It("should fail on invalid JSON", func() {
			_, err := parseVMI([]byte("not json"))
			Expect(err).To(HaveOccurred())
		})

		It("should fail when the uid is missing", func() {
			_, err := parseVMI([]byte(`{"metadata":{"name":"vm"}}`))
			Expect(err).To(HaveOccurred())
		})
	})

	Context("server", func() {
		var (
			s         *server
			processes []ps.Process
			cmdlines  map[int]string
			limited   []int
			limitErr  error
		)

		BeforeEach(func() {
			processes = []ps.Process{
				processStub{pid: 99, ppid: 1, binary: "virt-launcher-m"},
				processStub{pid: 100, ppid: 99, binary: "virt-launcher"},
				processStub{pid: 120, ppid: 100, binary: "virtqemud"},
				processStub{pid: 200, ppid: 1, binary: "virt-launcher"},
				processStub{pid: 220, ppid: 200, binary: "virtqemud"},
			}
			cmdlines = map[int]string{
				99:  joinArgs("/usr/bin/virt-launcher-monitor", "--name", "vm", "--uid", vmiUID),
				100: joinArgs("/usr/bin/virt-launcher", "--name", "vm", "--uid", vmiUID),
				120: joinArgs("/usr/sbin/virtqemud", "-f", "/var/run/libvirt/virtqemud.conf"),
				200: joinArgs("/usr/bin/virt-launcher", "--name", "other", "--uid", otherVMIUID),
				220: joinArgs("/usr/sbin/virtqemud", "-f", "/var/run/libvirt/virtqemud.conf"),
			}
			s = &server{
				lookupTimeout:  50 * time.Millisecond,
				lookupInterval: 5 * time.Millisecond,
				listProcesses:  func() ([]ps.Process, error) { return processes, nil },
				readCmdline: func(pid int) ([]byte, error) {
					raw, ok := cmdlines[pid]
					if !ok {
						return nil, errors.New("no such process")
					}
					return []byte(raw), nil
				},
			}

			limited = nil
			limitErr = nil
			original := common.SetMemlockRLimitFunc
			common.SetMemlockRLimitFunc = func(pid int, size uint64) error {
				limited = append(limited, pid)
				return limitErr
			}
			DeferCleanup(func() { common.SetMemlockRLimitFunc = original })
		})

		request := func(uid string) *pluginsv1alpha1.ExecuteNodeHookRequest {
			return &pluginsv1alpha1.ExecuteNodeHookRequest{
				HookPoint: "PreVMStart",
				Vmi:       []byte(fmt.Sprintf(`{"metadata":{"name":"vm","uid":%q}}`, uid)),
			}
		}

		It("should raise the limit of the virtqemud that belongs to the VMI only", func() {
			_, err := s.ExecuteNodeHook(context.Background(), request(vmiUID))
			Expect(err).ToNot(HaveOccurred())
			Expect(limited).To(Equal([]int{120}))
		})

		It("should pick the virtqemud of the requested VMI when several launchers run", func() {
			_, err := s.ExecuteNodeHook(context.Background(), request(otherVMIUID))
			Expect(err).ToNot(HaveOccurred())
			Expect(limited).To(Equal([]int{220}))
		})

		It("should be idempotent", func() {
			for range 2 {
				_, err := s.ExecuteNodeHook(context.Background(), request(vmiUID))
				Expect(err).ToNot(HaveOccurred())
			}
			Expect(limited).To(Equal([]int{120, 120}))
		})

		It("should return Unavailable when no launcher exists for the VMI", func() {
			_, err := s.ExecuteNodeHook(context.Background(), request("00000000-0000-0000-0000-000000000000"))
			Expect(status.Code(err)).To(Equal(codes.Unavailable))
			Expect(limited).To(BeEmpty())
		})

		It("should return Unavailable when the launcher has no virtqemud", func() {
			processes = processes[:2]
			_, err := s.ExecuteNodeHook(context.Background(), request(vmiUID))
			Expect(status.Code(err)).To(Equal(codes.Unavailable))
			Expect(limited).To(BeEmpty())
		})

		It("should wait for virtqemud to appear", func() {
			full := processes
			calls := 0
			s.listProcesses = func() ([]ps.Process, error) {
				calls++
				if calls < 3 {
					return full[:2], nil
				}
				return full, nil
			}

			s.lookupTimeout = time.Second
			_, err := s.ExecuteNodeHook(context.Background(), request(vmiUID))
			Expect(err).ToNot(HaveOccurred())
			Expect(calls).To(Equal(3))
			Expect(limited).To(Equal([]int{120}))
		})

		It("should return Internal when the rlimit cannot be set", func() {
			limitErr = errors.New("operation not permitted")
			_, err := s.ExecuteNodeHook(context.Background(), request(vmiUID))
			Expect(status.Code(err)).To(Equal(codes.Internal))
		})

		It("should return InvalidArgument for an unreadable VMI", func() {
			_, err := s.ExecuteNodeHook(context.Background(), &pluginsv1alpha1.ExecuteNodeHookRequest{HookPoint: "PreVMStart", Vmi: []byte("x")})
			Expect(status.Code(err)).To(Equal(codes.InvalidArgument))
		})

		It("should return Unavailable when the process list cannot be read", func() {
			s.listProcesses = func() ([]ps.Process, error) { return nil, errors.New("boom") }
			_, err := s.ExecuteNodeHook(context.Background(), request(vmiUID))
			Expect(status.Code(err)).To(Equal(codes.Unavailable))
		})
	})
})
