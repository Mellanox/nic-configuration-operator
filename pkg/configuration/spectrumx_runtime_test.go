/*
Copyright 2026 NVIDIA CORPORATION & AFFILIATES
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

package configuration

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	execUtils "k8s.io/utils/exec"
	execTesting "k8s.io/utils/exec/testing"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	configurationmocks "github.com/Mellanox/nic-configuration-operator/pkg/configuration/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	"github.com/Mellanox/nic-configuration-operator/pkg/dmscli"
	"github.com/Mellanox/nic-configuration-operator/pkg/spectrumx"
	spectrumxmocks "github.com/Mellanox/nic-configuration-operator/pkg/spectrumx/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/types"
)

func runtimeFakeCommand(output string, calls *[][]string) execTesting.FakeCommandAction {
	return func(executable string, args ...string) execUtils.Cmd {
		*calls = append(*calls, append([]string{executable}, args...))
		command := &execTesting.FakeCmd{}
		command.RunScript = append(command.RunScript, func() ([]byte, []byte, error) {
			return []byte(output), nil, nil
		})
		return command
	}
}

func spectrumXRuntimeTestDevice() *v1alpha1.NicDevice {
	return &v1alpha1.NicDevice{
		Spec: v1alpha1.NicDeviceSpec{Configuration: &v1alpha1.NicDeviceConfigurationSpec{
			Template: &v1alpha1.ConfigurationTemplateSpec{SpectrumXOptimized: &v1alpha1.SpectrumXOptimizedSpec{
				Enabled: true, MultiplaneMode: consts.MultiplaneModeHwplb,
			}},
		}},
		Status: v1alpha1.NicDeviceStatus{Ports: []v1alpha1.NicDevicePortSpec{
			{PCI: "0000:64:00.0", RdmaInterface: "roce_r0"},
			{PCI: "0000:64:00.1"},
		}},
	}
}

func spectrumXRuntimeTargetNames(targets []spectrumXRuntimeTarget) []string {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, target.name)
	}
	return names
}

type runtimeContextExec struct {
	execUtils.Interface
	command func(context.Context, string, ...string) execUtils.Cmd
}

func (e runtimeContextExec) CommandContext(ctx context.Context, name string, args ...string) execUtils.Cmd {
	return e.command(ctx, name, args...)
}

var _ = Describe("doSPCX runtime configuration", func() {
	DescribeTable("cancels and joins parallel sections on mismatch or error", func(fail bool) {
		started := make(chan struct{})
		exited := make(chan struct{})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		manager := configurationManager{execInterface: runtimeContextExec{command: func(ctx context.Context, _ string, args ...string) execUtils.Cmd {
			cmd := &execTesting.FakeCmd{}
			cmd.RunScript = []execTesting.FakeAction{func() ([]byte, []byte, error) {
				if args[3] == "/nvidia/link/physical" {
					close(started)
					<-ctx.Done()
					close(exited)
					return nil, nil, ctx.Err()
				}
				select {
				case <-started:
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
				if fail {
					return nil, nil, fmt.Errorf("fixture read failed")
				}
				return []byte(`{"admin":12}`), nil, nil
			}}
			return cmd
		}}}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{
			{Name: "blocked", Scope: spectrumXRuntimeScopePerDevice, Operations: []dmscli.XPathOperation{{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "up"}, TargetClass: spectrumXRuntimeTargetPFRDMAScope}}},
			{Name: "mismatch", Scope: spectrumXRuntimeScopePerDevice, Operations: []dmscli.XPathOperation{{Path: "/nvidia/link/ipg", Values: map[string]any{"admin": 25}, TargetClass: spectrumXRuntimeTargetPFRDMAScope}}},
		}}
		matches, err := manager.validateSpectrumXRuntimeConfig(ctx, spectrumXRuntimeTestDevice(), plan)
		Expect(matches).To(BeFalse())
		if fail {
			Expect(err).To(MatchError(ContainSubstring("fixture read failed")))
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(ctx.Err()).NotTo(HaveOccurred())
		Expect(exited).To(BeClosed())
	}, Entry("mismatch", false), Entry("error", true))

	It("returns immediately when a required CC process is absent without querying or starting it", func() {
		device := spectrumXRuntimeTestDevice()
		managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
		managerMock.On("IsDocaSpcXCCRunning", device.Status.Ports[0].RdmaInterface).Return(false).Once()
		manager := configurationManager{spectrumXConfigManager: managerMock, execInterface: &execTesting.FakeExec{}}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{Name: spectrumXRuntimeGroupCC, Scope: spectrumXRuntimeScopePerRDMABond, Operations: []dmscli.XPathOperation{{Path: "/nvidia/cc/algo/slot/[0]", Values: map[string]any{"enabled": true}, TargetClass: spectrumXRuntimeTargetPFRDMAScope}}}}}
		matches, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)
		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeFalse())
	})

	It("validates final writes across runtime groups", func() {
		calls := [][]string{}
		manager := configurationManager{execInterface: &execTesting.FakeExec{CommandScript: []execTesting.FakeCommandAction{
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
		}}}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{
			{Name: "link-runtime", Scope: spectrumXRuntimeScopePerDevice, Operations: []dmscli.XPathOperation{
				{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "down"}, TargetClass: spectrumXRuntimeTargetPFNetdevAll},
			}},
			{Name: "link-event", Scope: spectrumXRuntimeScopePerDevice, Operations: []dmscli.XPathOperation{
				{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "up"}, TargetClass: spectrumXRuntimeTargetPFNetdevAll},
			}},
		}}
		matches, err := manager.validateSpectrumXRuntimeConfig(context.Background(), spectrumXRuntimeTestDevice(), plan)
		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeTrue())
		Expect(calls).To(HaveLen(2))
	})
	DescribeTable("keeps final runtime writes scoped to their targets across groups",
		func(secondaryState string, expected bool) {
			calls := [][]string{}
			var mu sync.Mutex
			manager := configurationManager{execInterface: runtimeContextExec{command: func(_ context.Context, executable string, args ...string) execUtils.Cmd {
				mu.Lock()
				defer mu.Unlock()
				state := "up"
				if args[2] == "pci/0000:64:00.1" {
					state = secondaryState
				}
				return runtimeFakeCommand(`{"admin-status":"`+state+`"}`, &calls)(executable, args...)
			}}}

			plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{
				{Name: "link-runtime", Scope: spectrumXRuntimeScopePerDevice, Operations: []dmscli.XPathOperation{
					{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "down"}, TargetClass: spectrumXRuntimeTargetPFNetdevAll},
				}},
				{Name: "link-event", Scope: spectrumXRuntimeScopePerDevice, Operations: []dmscli.XPathOperation{
					{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "up"}, TargetClass: spectrumXRuntimeTargetPFRDMAScope},
				}},
			}}
			matches, err := manager.validateSpectrumXRuntimeConfig(context.Background(), spectrumXRuntimeTestDevice(), plan)
			Expect(err).NotTo(HaveOccurred())
			Expect(matches).To(Equal(expected))
			Expect(calls).To(ContainElement(ContainElement("pci/0000:64:00.1")))
			if expected {
				Expect(calls).To(HaveLen(2))
				Expect(calls).To(ContainElement(ContainElement("pci/0000:64:00.0")))
			}
		},
		Entry("converged", "down", true),
		Entry("drift on a target not overwritten by the later group", "up", false),
	)

	It("validates the final value of an ordered operation sequence", func() {
		operations := []dmscli.XPathOperation{
			{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "down"}},
			{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "up"}},
		}

		queries, desired := spectrumXRuntimeQueries(operations)

		Expect(queries).To(Equal([]dmscli.XPathQuery{{
			Path: "/nvidia/link/physical", Leaves: []string{"admin-status"},
		}}))
		Expect(desired["/nvidia/link/physical"]).To(HaveKeyWithValue("admin-status", "up"))
	})

	It("partitions operations by scope and target class", func() {
		device := spectrumXRuntimeTestDevice()
		group := spectrumx.OperationGroup{
			Name:  "link-event",
			Scope: spectrumXRuntimeScopePerDevice,
			Operations: []dmscli.XPathOperation{
				{
					Path: "/nvidia/qos", Values: map[string]any{"trust-mode": "dscp"},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: spectrumXRuntimeTargetPFNetdevAll,
				},
				{
					Path: "/nvidia/roce/tos", Values: map[string]any{"traffic-class": 96},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: spectrumXRuntimeTargetPFRDMAScope,
				},
				{
					Path: "/nvidia/cc/algo/slot/[0]", Values: map[string]any{"enabled": true},
					Scope: spectrumXRuntimeScopePerRDMABond, TargetClass: spectrumXRuntimeTargetPFRDMAScope,
				},
			},
		}

		batches, err := spectrumXRuntimeOperationBatches(context.Background(), device, group)
		Expect(err).NotTo(HaveOccurred())
		Expect(batches).To(HaveLen(3))
		Expect(batches[0].scope).To(Equal(spectrumXRuntimeScopePerDevice))
		Expect(batches[0].targetClass).To(Equal(spectrumXRuntimeTargetPFNetdevAll))
		Expect(batches[0].operations).To(HaveLen(1))
		Expect(spectrumXRuntimeTargetNames(batches[0].targets)).To(Equal([]string{
			"pci/0000:64:00.0", "pci/0000:64:00.1",
		}))
		Expect(batches[1].scope).To(Equal(spectrumXRuntimeScopePerDevice))
		Expect(batches[1].targetClass).To(Equal(spectrumXRuntimeTargetPFRDMAScope))
		Expect(batches[1].operations).To(HaveLen(1))
		Expect(spectrumXRuntimeTargetNames(batches[1].targets)).To(Equal([]string{"pci/0000:64:00.0"}))
		Expect(batches[2].scope).To(Equal(spectrumXRuntimeScopePerRDMABond))
		Expect(batches[2].targetClass).To(Equal(spectrumXRuntimeTargetPFRDMAScope))
		Expect(batches[2].operations).To(HaveLen(1))
		Expect(spectrumXRuntimeTargetNames(batches[2].targets)).To(Equal([]string{"pci/0000:64:00.0"}))
	})

	It("resolves one representative target per RDMA bond", func() {
		device := spectrumXRuntimeTestDevice()
		device.Status.Ports = append(device.Status.Ports,
			v1alpha1.NicDevicePortSpec{PCI: "0000:65:00.0", RdmaInterface: "roce_r0"},
			v1alpha1.NicDevicePortSpec{PCI: "0000:66:00.0", RdmaInterface: "roce_r1"})

		targets, err := resolveTargets(
			device, spectrumXRuntimeScopePerRDMABond, spectrumXRuntimeTargetPFNetdevAll)

		Expect(err).NotTo(HaveOccurred())
		Expect(spectrumXRuntimeTargetNames(targets)).To(Equal([]string{
			"pci/0000:64:00.0", "pci/0000:66:00.0",
		}))
	})

	It("fails target resolution only when no RDMA-backed function exists", func() {
		device := spectrumXRuntimeTestDevice()
		device.Status.Ports[0].RdmaInterface = ""

		targets, err := resolveTargets(
			device, spectrumXRuntimeScopePerRDMABond, spectrumXRuntimeTargetPFNetdevAll)

		Expect(targets).To(BeNil())
		Expect(err).To(MatchError(ContainSubstring("has no targets")))
	})

	It("never batches different scope and target-class pairs into one command", func() {
		device := spectrumXRuntimeTestDevice()
		calls := [][]string{}
		manager := configurationManager{execInterface: &execTesting.FakeExec{
			CommandScript: []execTesting.FakeCommandAction{
				runtimeFakeCommand(`{"status":"ok"}`, &calls),
				runtimeFakeCommand(`{"status":"ok"}`, &calls),
				runtimeFakeCommand(`{"status":"ok"}`, &calls),
			},
		}}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name:  "link-event",
			Scope: spectrumXRuntimeScopePerDevice,
			Operations: []dmscli.XPathOperation{
				{
					Path: "/nvidia/qos", Values: map[string]any{"trust-mode": "dscp"},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: spectrumXRuntimeTargetPFNetdevAll,
				},
				{
					Path: "/nvidia/roce/tos", Values: map[string]any{"traffic-class": 96},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: spectrumXRuntimeTargetPFRDMAScope,
				},
			},
		}}}

		Expect(manager.applySpectrumXRuntimeConfig(context.Background(), device, plan)).To(Succeed())

		Expect(calls).To(HaveLen(3))
		Expect(calls[0]).To(ContainElements("pci/0000:64:00.0", "/nvidia/qos", "trust-mode=dscp"))
		Expect(calls[1]).To(ContainElements("pci/0000:64:00.1", "/nvidia/qos", "trust-mode=dscp"))
		Expect(calls[2]).To(ContainElements("pci/0000:64:00.0", "/nvidia/roce/tos", "traffic-class=96"))
		for _, call := range calls {
			Expect(call).NotTo(And(ContainElement("/nvidia/qos"), ContainElement("/nvidia/roce/tos")))
		}
	})

	It("validates different target classes on their own target sets", func() {
		device := spectrumXRuntimeTestDevice()
		calls := [][]string{}
		manager := configurationManager{execInterface: &execTesting.FakeExec{
			CommandScript: []execTesting.FakeCommandAction{
				runtimeFakeCommand(`{"trust-mode":"dscp"}`, &calls),
				runtimeFakeCommand(`{"trust-mode":"dscp"}`, &calls),
				runtimeFakeCommand(`{"traffic-class":96}`, &calls),
			},
		}}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name:  "link-event",
			Scope: spectrumXRuntimeScopePerDevice,
			Operations: []dmscli.XPathOperation{
				{
					Path: "/nvidia/qos", Values: map[string]any{"trust-mode": "dscp"},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: spectrumXRuntimeTargetPFNetdevAll,
				},
				{
					Path: "/nvidia/roce/tos", Values: map[string]any{"traffic-class": 96},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: spectrumXRuntimeTargetPFRDMAScope,
				},
			},
		}}}

		matches, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)

		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeTrue())
		Expect(calls).To(HaveLen(3))
		Expect(calls[0]).To(ContainElements("pci/0000:64:00.0", "/nvidia/qos", "trust-mode"))
		Expect(calls[1]).To(ContainElements("pci/0000:64:00.1", "/nvidia/qos", "trust-mode"))
		Expect(calls[2]).To(ContainElements("pci/0000:64:00.0", "/nvidia/roce/tos", "traffic-class"))
	})

	It("validates only the final write per target across scope and target-class batches", func() {
		device := spectrumXRuntimeTestDevice()
		calls := [][]string{}
		manager := configurationManager{execInterface: &execTesting.FakeExec{
			CommandScript: []execTesting.FakeCommandAction{
				runtimeFakeCommand(`{"traffic-class":96}`, &calls),
				runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
				runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
			},
		}}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name:  "link-event",
			Scope: spectrumXRuntimeScopePerDevice,
			Operations: []dmscli.XPathOperation{
				{
					Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "down"},
					TargetClass: spectrumXRuntimeTargetPFNetdevAll,
				},
				{
					Path: "/nvidia/roce/tos", Values: map[string]any{"traffic-class": 96},
					TargetClass: spectrumXRuntimeTargetPFRDMAScope,
				},
				{
					Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "up"},
					TargetClass: spectrumXRuntimeTargetPFNetdevAll,
				},
			},
		}}}

		matches, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)

		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeTrue())
		// The initial link-down batch is shadowed by the final link-up batch on
		// both targets. The RDMA-only query remains a distinct DMS command.
		Expect(calls).To(HaveLen(3))
		Expect(calls[0]).To(ContainElements(
			"pci/0000:64:00.0", "/nvidia/roce/tos", "traffic-class"))
		Expect(calls[1]).To(ContainElements(
			"pci/0000:64:00.0", "/nvidia/link/physical", "admin-status"))
		Expect(calls[2]).To(ContainElements(
			"pci/0000:64:00.1", "/nvidia/link/physical", "admin-status"))
	})

	It("rejects unsupported scope and target-class metadata during apply and validation", func() {
		device := spectrumXRuntimeTestDevice()
		manager := configurationManager{execInterface: &execTesting.FakeExec{}}
		plans := []*spectrumx.Plan{
			{RuntimeConfig: []spectrumx.OperationGroup{{
				Name: "link-event",
				Operations: []dmscli.XPathOperation{{
					Path: "/nvidia/qos", Values: map[string]any{"trust-mode": "dscp"},
					Scope: "system", TargetClass: spectrumXRuntimeTargetPFNetdevAll,
				}},
			}}},
			{RuntimeConfig: []spectrumx.OperationGroup{{
				Name: "link-event",
				Operations: []dmscli.XPathOperation{{
					Path: "/nvidia/qos", Values: map[string]any{"trust-mode": "dscp"},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: "vf_netdev",
				}},
			}}},
		}

		for _, plan := range plans {
			Expect(manager.applySpectrumXRuntimeConfig(context.Background(), device, plan)).
				To(MatchError(ContainSubstring("unsupported")))
			_, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)
			Expect(err).To(MatchError(ContainSubstring("unsupported")))
		}
	})

	It("skips per-VF and per-eSwitch operations during apply and validation", func() {
		device := spectrumXRuntimeTestDevice()
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name:  "link-event",
			Scope: spectrumXRuntimeScopePerDevice,
			Operations: []dmscli.XPathOperation{
				{
					Path: "/nvidia/data-direct", Values: map[string]any{"enabled": true},
					Scope: spectrumXRuntimeScopePerVF, TargetClass: "vf_rep",
				},
				{
					Path: "/nvidia/eswitch", Values: map[string]any{"multiport": true},
					Scope: spectrumXRuntimeScopePerDevice, TargetClass: spectrumXRuntimeTargetPerESwitch,
				},
			},
		}}}
		manager := configurationManager{execInterface: &execTesting.FakeExec{}}

		Expect(manager.applySpectrumXRuntimeConfig(context.Background(), device, plan)).To(Succeed())
		matches, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)

		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeTrue())
	})

	It("starts CC and applies its group only on the RDMA-bond owner", func() {
		device := spectrumXRuntimeTestDevice()
		managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
		managerMock.On("RunDocaSpcXCC", device.Status.Ports[0]).Return(nil).Once()
		calls := [][]string{}
		manager := configurationManager{
			spectrumXConfigManager: managerMock,
			execInterface: &execTesting.FakeExec{CommandScript: []execTesting.FakeCommandAction{
				runtimeFakeCommand(`{"status":"ok"}`, &calls),
			}},
		}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name:  spectrumXRuntimeGroupCC,
			Scope: spectrumXRuntimeScopePerRDMABond,
			Operations: []dmscli.XPathOperation{{
				Path: "/nvidia/cc/algo/slot/[0]", Values: map[string]any{"enabled": true},
				TargetClass: spectrumXRuntimeTargetPFNetdevAll,
			}},
		}}}

		Expect(manager.applySpectrumXRuntimeConfig(context.Background(), device, plan)).To(Succeed())
		Expect(calls).To(HaveLen(1))
		Expect(calls[0]).To(ContainElements(
			"pci/0000:64:00.0", "/nvidia/cc/algo/slot/[0]", "enabled=true"))
		Expect(calls[0]).NotTo(ContainElement("pci/0000:64:00.1"))
	})

	It("checks CC and validates its group only on the RDMA-bond owner", func() {
		device := spectrumXRuntimeTestDevice()
		managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
		managerMock.On("IsDocaSpcXCCRunning", device.Status.Ports[0].RdmaInterface).Return(true).Once()
		calls := [][]string{}
		manager := configurationManager{
			spectrumXConfigManager: managerMock,
			execInterface: &execTesting.FakeExec{CommandScript: []execTesting.FakeCommandAction{
				runtimeFakeCommand(`{"enabled":true}`, &calls),
			}},
		}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name:  spectrumXRuntimeGroupCC,
			Scope: spectrumXRuntimeScopePerRDMABond,
			Operations: []dmscli.XPathOperation{{
				Path: "/nvidia/cc/algo/slot/[0]", Values: map[string]any{"enabled": true},
				TargetClass: spectrumXRuntimeTargetPFNetdevAll,
			}},
		}}}

		applied, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)

		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(BeTrue())
		Expect(calls).To(HaveLen(1))
		Expect(calls[0]).To(ContainElements(
			"pci/0000:64:00.0", "/nvidia/cc/algo/slot/[0]", "enabled"))
		Expect(calls[0]).NotTo(ContainElement("pci/0000:64:00.1"))
	})

	It("uses readable slot 0 as the validation proxy for the write-only slot 15 disable", func() {
		device := spectrumXRuntimeTestDevice()
		managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
		managerMock.On("IsDocaSpcXCCRunning", device.Status.Ports[0].RdmaInterface).Return(true).Once()
		calls := [][]string{}
		manager := configurationManager{
			spectrumXConfigManager: managerMock,
			execInterface: &execTesting.FakeExec{CommandScript: []execTesting.FakeCommandAction{
				runtimeFakeCommand(`{"enabled":true}`, &calls),
			}},
		}
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name:  spectrumXRuntimeGroupCC,
			Scope: spectrumXRuntimeScopePerRDMABond,
			Operations: []dmscli.XPathOperation{
				{
					Path: spectrumXRuntimeWriteOnlyPPCCSlot15, Values: map[string]any{"enabled": false},
					TargetClass: spectrumXRuntimeTargetPFRDMAScope,
				},
				{
					Path: "/nvidia/cc/algo/slot/[0]", Values: map[string]any{"enabled": true},
					TargetClass: spectrumXRuntimeTargetPFRDMAScope,
				},
			},
		}}}

		applied, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)

		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(BeTrue())
		Expect(calls).To(HaveLen(1))
		Expect(calls[0]).To(ContainElements(
			"pci/0000:64:00.0", "/nvidia/cc/algo/slot/[0]", "enabled"))
		Expect(calls[0]).NotTo(ContainElement(spectrumXRuntimeWriteOnlyPPCCSlot15))
	})

	It("queries indexed paths separately and detects a mismatch on a later index", func() {
		const (
			target     = "pci/0000:64:00.0"
			firstIndex = "/nvidia/cc/algo/slot/[0]/param/[0]"
			lastIndex  = "/nvidia/cc/algo/slot/[0]/param/[1]"
		)
		queries := []dmscli.XPathQuery{
			{Path: "/nvidia/qos", Leaves: []string{"trust-mode"}},
			{Path: firstIndex, Leaves: []string{"value"}},
			{Path: "/nvidia/roce", Leaves: []string{"adaptive-routing"}},
			{Path: lastIndex, Leaves: []string{"value"}},
		}
		desired := map[string]map[string]any{
			"/nvidia/qos":  {"trust-mode": "dscp"},
			firstIndex:     {"value": 400},
			"/nvidia/roce": {"adaptive-routing": true},
			lastIndex:      {"value": 6553},
		}
		calls := [][]string{}
		manager := configurationManager{execInterface: &execTesting.FakeExec{
			CommandScript: []execTesting.FakeCommandAction{
				runtimeFakeCommand(`{"/nvidia/qos":{"trust-mode":"dscp"},"/nvidia/roce":{"adaptive-routing":true}}`, &calls),
				runtimeFakeCommand(`{"value":400}`, &calls),
				runtimeFakeCommand(`{"value":999}`, &calls),
			},
		}}

		matches, err := manager.validateSpectrumXRuntimeTarget(context.Background(), target, queries, desired)

		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeFalse())
		Expect(calls).To(HaveLen(3))
		Expect(calls[0]).To(ContainElements("/nvidia/qos", "/nvidia/roce", ";"))
		Expect(calls[0]).NotTo(ContainElement(firstIndex))
		Expect(calls[0]).NotTo(ContainElement(lastIndex))
		Expect(calls[1]).To(ContainElement(firstIndex))
		Expect(calls[1]).NotTo(ContainElement(";"))
		Expect(calls[2]).To(ContainElement(lastIndex))
		Expect(calls[2]).NotTo(ContainElement(";"))
	})

	It("rejects deferred configure plans before runtime validation or changes", func() {
		device := spectrumXRuntimeTestDevice()
		deferredErr := fmt.Errorf("target map fingerprint mismatch: no live device matches plane1")
		plan := &spectrumx.Plan{ConfigureError: deferredErr}
		managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
		managerMock.On("GetPreparedPlan", device).Return(plan, nil).Once()
		validationMock := &configurationmocks.ConfigValidation{}
		manager := configurationManager{configValidation: validationMock, spectrumXConfigManager: managerMock}

		result, err := manager.ApplyRuntimeConfiguration(context.Background(), device)
		Expect(result.Status).To(Equal(types.ApplyStatusFailed))
		Expect(err).To(MatchError(ContainSubstring(deferredErr.Error())))
		validationMock.AssertNotCalled(GinkgoT(), "RuntimeConfigApplied", device)
		matches, err := manager.validateSpectrumXRuntimeConfig(context.Background(), device, plan)
		Expect(matches).To(BeFalse())
		Expect(err).To(MatchError(ContainSubstring(deferredErr.Error())))
		Expect(manager.applySpectrumXRuntimeConfig(context.Background(), device, plan)).
			To(MatchError(ContainSubstring(deferredErr.Error())))
	})

	It("batches link-event operations and post-validates the prepared runtime plan", func() {
		device := spectrumXRuntimeTestDevice()
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name: "link-event",
			Operations: []dmscli.XPathOperation{
				{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "down"}},
				{Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "up"}},
			},
		}}}
		managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
		managerMock.On("GetPreparedPlan", device).Return(plan, nil).Once()
		validationMock := &configurationmocks.ConfigValidation{}
		validationMock.On("RuntimeConfigApplied", device).Return(true, nil).Once()

		calls := [][]string{}
		executor := &execTesting.FakeExec{CommandScript: []execTesting.FakeCommandAction{
			// Initial validation stops on the first mismatching target.
			runtimeFakeCommand(`{"admin-status":"down"}`, &calls),
			// Apply the full ordered group to both target functions.
			runtimeFakeCommand(`{"status":"ok"}`, &calls),
			runtimeFakeCommand(`{"status":"ok"}`, &calls),
			// Post-validation checks both target functions.
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
		}}
		manager := configurationManager{
			configValidation: validationMock, spectrumXConfigManager: managerMock, execInterface: executor,
		}

		result, err := manager.ApplyRuntimeConfiguration(context.Background(), device)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal(types.ApplyStatusSuccess))
		Expect(calls).To(HaveLen(5))
		Expect(calls[1]).To(ContainElements("admin-status=down", "admin-status=up"))
		Expect(calls[2]).To(ContainElements("admin-status=down", "admin-status=up"))
	})

	It("reapplies doSPCX after changing generic runtime configuration", func() {
		device := spectrumXRuntimeTestDevice()
		plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{{
			Name: "link-runtime",
			Operations: []dmscli.XPathOperation{{
				Path: "/nvidia/link/physical", Values: map[string]any{"admin-status": "up"},
			}},
		}}}
		managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
		managerMock.On("GetPreparedPlan", device).Return(plan, nil).Once()
		validationMock := &configurationmocks.ConfigValidation{}
		validationMock.On("RuntimeConfigApplied", device).Return(false, nil).Once()
		validationMock.On("CalculateDesiredRuntimeConfig", device).Return(types.DesiredRuntimeConfig{}).Once()

		calls := [][]string{}
		executor := &execTesting.FakeExec{CommandScript: []execTesting.FakeCommandAction{
			// The plan initially matches both functions.
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
			// It is still applied after generic runtime configuration to preserve final precedence.
			runtimeFakeCommand(`{"status":"ok"}`, &calls),
			runtimeFakeCommand(`{"status":"ok"}`, &calls),
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
			runtimeFakeCommand(`{"admin-status":"up"}`, &calls),
		}}
		manager := configurationManager{
			configurationUtils: &configurationmocks.ConfigurationUtils{},
			configValidation:   validationMock, spectrumXConfigManager: managerMock, execInterface: executor,
		}

		result, err := manager.ApplyRuntimeConfiguration(context.Background(), device)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal(types.ApplyStatusSuccess))
		Expect(calls).To(HaveLen(6))
		Expect(calls[2]).To(ContainElement("admin-status=up"))
	})

	Context("when only part of the runtime plan differs", func() {
		const (
			linkPath = "/nvidia/link/physical"
			ccPath   = "/nvidia/cc/algo/slot/[0]"
			acclPath = "/nvidia/roce/accl"
		)

		var (
			mu    sync.Mutex
			calls [][]string
			state map[string]string
		)

		// stateExec answers DMS reads from the per-path state and applies DMS writes to it,
		// recording every command. Runtime groups are validated in parallel, so responses must
		// not depend on command order.
		stateExec := func(onSet map[string]string) runtimeContextExec {
			return runtimeContextExec{command: func(_ context.Context, executable string, args ...string) execUtils.Cmd {
				mu.Lock()
				defer mu.Unlock()
				// args: --json -t <target> <path> <leaves...>
				path := args[3]
				isSet := false
				for _, arg := range args[4:] {
					if strings.Contains(arg, "=") {
						isSet = true
					}
				}
				output := state[path]
				if isSet {
					output = `{"status":"ok"}`
					if newState, found := onSet[path]; found {
						state[path] = newState
					}
				}
				return runtimeFakeCommand(output, &calls)(executable, args...)
			}}
		}

		linkRuntimeGroup := spectrumx.OperationGroup{
			Name: "link-runtime", Scope: spectrumXRuntimeScopePerDevice,
			Operations: []dmscli.XPathOperation{
				{Path: linkPath, Values: map[string]any{"admin-status": "down"}, TargetClass: spectrumXRuntimeTargetPFNetdevAll},
				{Path: linkPath, Values: map[string]any{"admin-status": "up"}, TargetClass: spectrumXRuntimeTargetPFNetdevAll},
			},
		}
		ccGroup := spectrumx.OperationGroup{
			Name: spectrumXRuntimeGroupCC, Scope: spectrumXRuntimeScopePerRDMABond,
			Operations: []dmscli.XPathOperation{
				{Path: ccPath, Values: map[string]any{"enabled": true}, TargetClass: spectrumXRuntimeTargetPFRDMAScope},
			},
		}
		linkEventGroup := spectrumx.OperationGroup{
			Name: "link-event", Scope: spectrumXRuntimeScopePerDevice,
			Operations: []dmscli.XPathOperation{
				{Path: acclPath, Values: map[string]any{"tx-window": true}, TargetClass: spectrumXRuntimeTargetPFNetdevAll},
			},
		}

		callsContaining := func(element string) [][]string {
			mu.Lock()
			defer mu.Unlock()
			matching := [][]string{}
			for _, call := range calls {
				for _, arg := range call {
					if arg == element {
						matching = append(matching, call)
						break
					}
				}
			}
			return matching
		}

		BeforeEach(func() {
			calls = [][]string{}
			state = map[string]string{
				linkPath: `{"admin-status":"up"}`,
				ccPath:   `{"enabled":true}`,
				acclPath: `{"tx-window":true}`,
			}
		})

		It("starts a missing CC process without replaying the applied link-runtime group", func() {
			device := spectrumXRuntimeTestDevice()
			plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{linkRuntimeGroup, ccGroup, linkEventGroup}}
			managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
			managerMock.On("GetPreparedPlan", device).Return(plan, nil).Once()
			// Not tracked before apply (e.g. after a daemon restart), running after apply.
			managerMock.On("IsDocaSpcXCCRunning", device.Status.Ports[0].RdmaInterface).Return(false).Once()
			managerMock.On("RunDocaSpcXCC", device.Status.Ports[0]).Return(nil).Once()
			managerMock.On("IsDocaSpcXCCRunning", device.Status.Ports[0].RdmaInterface).Return(true).Once()
			validationMock := &configurationmocks.ConfigValidation{}
			validationMock.On("RuntimeConfigApplied", device).Return(true, nil).Once()
			manager := configurationManager{
				configValidation: validationMock, spectrumXConfigManager: managerMock, execInterface: stateExec(nil),
			}

			result, err := manager.ApplyRuntimeConfiguration(context.Background(), device)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Status).To(Equal(types.ApplyStatusSuccess))
			Expect(callsContaining("admin-status=down")).To(BeEmpty())
			Expect(callsContaining("admin-status=up")).To(BeEmpty())
			Expect(callsContaining("enabled=true")).To(HaveLen(1))
			// Groups after the CC group keep their authored order and are replayed too.
			Expect(callsContaining("tx-window=true")).To(HaveLen(2))
		})

		It("replays the plan only from the first mismatching group", func() {
			device := spectrumXRuntimeTestDevice()
			state[acclPath] = `{"tx-window":false}`
			plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{linkRuntimeGroup, linkEventGroup}}
			managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
			managerMock.On("GetPreparedPlan", device).Return(plan, nil).Once()
			validationMock := &configurationmocks.ConfigValidation{}
			validationMock.On("RuntimeConfigApplied", device).Return(true, nil).Once()
			manager := configurationManager{
				configValidation: validationMock, spectrumXConfigManager: managerMock,
				execInterface: stateExec(map[string]string{acclPath: `{"tx-window":true}`}),
			}

			result, err := manager.ApplyRuntimeConfiguration(context.Background(), device)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Status).To(Equal(types.ApplyStatusSuccess))
			Expect(callsContaining("admin-status=down")).To(BeEmpty())
			Expect(callsContaining("tx-window=true")).To(HaveLen(2))
		})

		It("reports the first group when it differs and skips reads of later groups", func() {
			device := spectrumXRuntimeTestDevice()
			state[linkPath] = `{"admin-status":"down"}`
			plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{linkRuntimeGroup, ccGroup, linkEventGroup}}
			managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
			managerMock.On("IsDocaSpcXCCRunning", device.Status.Ports[0].RdmaInterface).Return(false).Once()
			manager := configurationManager{spectrumXConfigManager: managerMock, execInterface: stateExec(nil)}

			firstUnapplied, err := manager.spectrumXRuntimeFirstUnappliedGroup(context.Background(), device, plan, false)

			Expect(err).NotTo(HaveOccurred())
			Expect(firstUnapplied).To(Equal(0))
			Expect(callsContaining(ccPath)).To(BeEmpty())
			Expect(callsContaining(acclPath)).To(BeEmpty())
		})

		It("reports the whole plan as applied when every group matches", func() {
			device := spectrumXRuntimeTestDevice()
			plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{linkRuntimeGroup, ccGroup, linkEventGroup}}
			managerMock := spectrumxmocks.NewSpectrumXManager(GinkgoT())
			managerMock.On("IsDocaSpcXCCRunning", device.Status.Ports[0].RdmaInterface).Return(true).Once()
			manager := configurationManager{spectrumXConfigManager: managerMock, execInterface: stateExec(nil)}

			firstUnapplied, err := manager.spectrumXRuntimeFirstUnappliedGroup(context.Background(), device, plan, false)

			Expect(err).NotTo(HaveOccurred())
			Expect(firstUnapplied).To(Equal(len(plan.RuntimeConfig)))
		})

		It("rejects an out-of-range start group", func() {
			plan := &spectrumx.Plan{RuntimeConfig: []spectrumx.OperationGroup{linkRuntimeGroup}}
			manager := configurationManager{execInterface: stateExec(nil)}

			Expect(manager.applySpectrumXRuntimeGroups(context.Background(), spectrumXRuntimeTestDevice(), plan, 2)).
				To(MatchError(ContainSubstring("out of range")))
			Expect(calls).To(BeEmpty())
		})
	})
})
