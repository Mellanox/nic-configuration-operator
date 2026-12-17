// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	dmsconfiguration "github.com/Mellanox/dms-lib/pkg/configuration"
	"github.com/Mellanox/dms-lib/pkg/device"
	"github.com/Mellanox/dms-lib/pkg/plan"
	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	configurationMocks "github.com/Mellanox/nic-configuration-operator/pkg/configuration/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	maintenanceMocks "github.com/Mellanox/nic-configuration-operator/pkg/maintenance/mocks"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type planManagerStub struct {
	dmsconfiguration.Manager
	defaults     func(device.Port) (map[string]string, error)
	validateNV   func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Validation, error)
	applyNV      func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Result, error)
	applyRuntime func(dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error)
}

func (m *planManagerStub) QueryNVDefaults(_ context.Context, p device.Port) (map[string]string, error) {
	return m.defaults(p)
}
func (m *planManagerStub) ValidateNVConfiguration(_ context.Context, r dmsconfiguration.NVConfigRequest, o dmsconfiguration.NVConfigOptions) (dmsconfiguration.Validation, error) {
	return m.validateNV(r, o)
}
func (m *planManagerStub) ApplyNVConfiguration(_ context.Context, r dmsconfiguration.NVConfigRequest, o dmsconfiguration.NVConfigOptions) (dmsconfiguration.Result, error) {
	return m.applyNV(r, o)
}
func (m *planManagerStub) ApplyRuntimeConfiguration(_ context.Context, r dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
	return m.applyRuntime(r)
}

var _ = Describe("DMS plan configuration", func() {
	var ctx context.Context
	var c client.Client
	var r *NicDeviceReconciler
	var library *planManagerStub
	var inventory device.Inventory
	var namespace *corev1.Namespace
	var node *corev1.Node
	var params *dmsv1.DMSPlanParams
	var blueprint *corev1.ConfigMap
	var status *nicDeviceConfigurationStatus
	BeforeEach(func() {
		ctx = context.Background()
		GinkgoT().Setenv("DMS_SCHEMA_PATH", "testdata/dms/yang")
		var err error
		c, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		namespace = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "plan-"}}
		Expect(c.Create(ctx, namespace)).To(Succeed())
		node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{GenerateName: "plan-node-"}}
		Expect(c.Create(ctx, node)).To(Succeed())
		inventory = device.Inventory{Complete: true, Devices: []device.Device{{ID: "rail0", Type: "1023", Ports: []device.Port{{PCI: "0000:03:00.0", PFIndex: ptr.To(0), PhysicalPortIndex: ptr.To(0)}}}, {ID: "rail1", Type: "1023", Ports: []device.Port{{PCI: "0000:04:00.0", PFIndex: ptr.To(0), PhysicalPortIndex: ptr.To(0)}}}}}
		data, err := os.ReadFile("testdata/dms/blueprint.yaml")
		Expect(err).NotTo(HaveOccurred())
		blueprint = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "blueprint", Namespace: namespace.Name}, Data: map[string]string{"blueprint.yaml": string(data)}}
		Expect(c.Create(ctx, blueprint)).To(Succeed())
		params = &dmsv1.DMSPlanParams{ObjectMeta: metav1.ObjectMeta{Name: "params", Namespace: namespace.Name}, Spec: dmsv1.DMSPlanSpec{NodeSelector: map[string]string{}, BlueprintRef: blueprint.Name}}
		Expect(c.Create(ctx, params)).To(Succeed())
		loaded, err := plan.Load(data)
		Expect(err).NotTo(HaveOccurred())
		compiled, err := plan.BuildFromInventory(ctx, loaded, inventory, plan.BuildOptions{Environment: "host-k8s"})
		Expect(err).NotTo(HaveOccurred())
		bound, err := compiled.TargetMap()
		Expect(err).NotTo(HaveOccurred())
		encoded, err := json.Marshal(bound)
		Expect(err).NotTo(HaveOccurred())
		host := dmsv1.HostTargetMap{NodeUID: node.UID, ObservedGeneration: params.Generation, BlueprintDigest: fmt.Sprintf("%x", sha256.Sum256(data)), Conditions: []metav1.Condition{{Type: "Resolved", Status: metav1.ConditionTrue, Reason: "Resolved", ObservedGeneration: params.Generation, LastTransitionTime: metav1.Now()}}}
		Expect(json.Unmarshal(encoded, &host.TargetMap)).To(Succeed())
		params.Status.TargetMapByHost = map[string]dmsv1.HostTargetMap{node.Name: host}
		// Another host can be unresolved without blocking this host's binding.
		params.Status.Conditions = []metav1.Condition{{Type: "Resolved", Status: metav1.ConditionFalse, Reason: "OtherHost", LastTransitionTime: metav1.Now()}}
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		nic := &v1alpha1.NicDevice{ObjectMeta: metav1.ObjectMeta{Name: "selected", Namespace: namespace.Name}, Spec: v1alpha1.NicDeviceSpec{Configuration: &v1alpha1.NicDeviceConfigurationSpec{PlanRef: params.Name}}}
		Expect(c.Create(ctx, nic)).To(Succeed())
		nic.Status.Ports = []v1alpha1.NicDevicePortSpec{{PCI: "0000:03:00.0"}}
		Expect(c.Status().Update(ctx, nic)).To(Succeed())
		status = &nicDeviceConfigurationStatus{device: nic, firmwareValidationSuccessful: true}
		library = &planManagerStub{}
		r = &NicDeviceReconciler{Client: c, APIReader: c, NodeName: node.Name, PlanConfiguration: library, CheckRuntimePrerequisites: func(*v1alpha1.NicDevice) error { return nil }, DiscoverPlanDevices: func(context.Context) (device.Inventory, error) { return inventory, nil }}
	})
	AfterEach(func() { Expect(c.Delete(ctx, node)).To(Succeed()); Expect(c.Delete(ctx, namespace)).To(Succeed()) })
	It("compiles the host once and projects execution to only the selected rail", func() {
		calls := 0
		r.DiscoverPlanDevices = func(context.Context) (device.Inventory, error) { calls++; return inventory, nil }
		legacy, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		Expect(legacy).To(BeEmpty())
		Expect(calls).To(Equal(1))
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].nv.Plan.Info().DeviceIDs).To(ConsistOf("rail0", "rail1"))
		Expect(groups[0].nv.Devices).To(Equal(inventory.Devices[:1]))
		Expect(groups[0].runtime.Devices).To(Equal(inventory.Devices[:1]))
		Expect(groups[0].runtime.Ports).To(BeEmpty())
		_, err = groups[0].runtime.Plan.Requirements(groups[0].runtime.Devices)
		Expect(err).NotTo(HaveOccurred())
	})
	It("records the compiled revision only after successful runtime apply without changing the reboot snapshot", func() {
		prepare := func() []*planConfigurationGroup {
			_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
			Expect(err).NotTo(HaveOccurred())
			return groups
		}
		readDevice := func() *v1alpha1.NicDevice {
			dev := &v1alpha1.NicDevice{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(status.device), dev)).To(Succeed())
			return dev
		}
		revision := func() string {
			return fmt.Sprintf("%s:%d:%s", params.UID, params.Generation, params.Status.TargetMapByHost[node.Name].BlueprintDigest)
		}
		library.applyRuntime = func(dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: dmsconfiguration.Unchanged}}}, nil
		}
		initial := prepare()
		first := revision()
		Expect(readDevice().Annotations).NotTo(HaveKey(consts.AppliedPlanRevisionAnnotation))

		// Advance the plan after compilation. The original apply must not acknowledge the new generation.
		params.Spec.Parameters = map[string]string{"value": "9"}
		Expect(c.Update(ctx, params)).To(Succeed())
		host := params.Status.TargetMapByHost[node.Name]
		host.ObservedGeneration = params.Generation
		host.Conditions[0].ObservedGeneration = params.Generation
		params.Status.TargetMapByHost[node.Name] = host
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		Expect(revision()).NotTo(Equal(first))
		Expect(r.applyPlanRuntime(ctx, initial)).To(Succeed())
		applied := readDevice()
		Expect(applied.Annotations).To(HaveKeyWithValue(consts.AppliedPlanRevisionAnnotation, first))

		second := prepare()
		Expect(readDevice().Annotations).To(HaveKeyWithValue(consts.AppliedPlanRevisionAnnotation, first))
		Expect(r.applyPlanRuntime(ctx, second)).To(Succeed())
		current := readDevice()
		Expect(current.Annotations).To(HaveKeyWithValue(consts.AppliedPlanRevisionAnnotation, revision()))
		Expect(current.Annotations[consts.LastAppliedStateAnnotation]).To(Equal(applied.Annotations[consts.LastAppliedStateAnnotation]))
		Expect(current.Generation).To(Equal(applied.Generation))
		Expect(status.rebootRequired).To(BeFalse())

		// A ConfigMap-only change leaves the plan generation untouched.
		blueprint.Data["blueprint.yaml"] += "\n# revised\n"
		Expect(c.Update(ctx, blueprint)).To(Succeed())
		host.BlueprintDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(blueprint.Data["blueprint.yaml"])))
		params.Status.TargetMapByHost[node.Name] = host
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		updated := prepare()
		Expect(r.applyPlanRuntime(ctx, updated)).To(Succeed())
		Expect(readDevice().Annotations).To(HaveKeyWithValue(consts.AppliedPlanRevisionAnnotation, revision()))
		Expect(status.rebootRequired).To(BeFalse())
		Expect(r.stripLastAppliedStateAnnotation(ctx, status)).To(Succeed())
		Expect(readDevice().Annotations).NotTo(HaveKey(consts.AppliedPlanRevisionAnnotation))
	})

	It("does not acknowledge partial or failed plan application", func() {
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		library.applyRuntime = func(dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: dmsconfiguration.Failed, Err: errors.New("runtime failed")}}}, nil
		}
		Expect(r.applyPlanRuntime(ctx, groups)).To(MatchError(ContainSubstring("runtime failed")))
		Expect(status.device.Annotations).NotTo(HaveKey(consts.AppliedPlanRevisionAnnotation))
		status.unsupportedNvParams = []string{"unsupported"}
		library.applyRuntime = func(dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: dmsconfiguration.Applied}}}, nil
		}
		Expect(r.applyPlanRuntime(ctx, groups)).To(Succeed())
		Expect(status.device.Annotations).NotTo(HaveKey(consts.AppliedPlanRevisionAnnotation))
	})

	It("keeps plan-backed runtime blocked by the existing carrier prerequisite", func() {
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		r.CheckRuntimePrerequisites = func(*v1alpha1.NicDevice) error { return errors.New("NO-CARRIER") }
		library.applyRuntime = func(dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			Fail("carrier failure must prevent runtime writes")
			return dmsconfiguration.Result{}, nil
		}
		Expect(r.applyPlanRuntime(ctx, groups)).To(MatchError(ContainSubstring("NO-CARRIER")))
		Expect(status.device.Annotations).NotTo(HaveKey(consts.LastAppliedStateAnnotation))
	})
	It("rejects an unknown externally owned group before configuration validation or writes", func() {
		data := strings.Replace(blueprint.Data["blueprint.yaml"], "link-runtime: {stage: configure,", "link-runtime: {owner: package-owned-runtime, stage: configure,", 1)
		data = strings.ReplaceAll(data, "link-runtime", "external-required")
		blueprint.Data["blueprint.yaml"] = data
		Expect(c.Update(ctx, blueprint)).To(Succeed())
		host := params.Status.TargetMapByHost[node.Name]
		host.BlueprintDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
		params.Status.TargetMapByHost[node.Name] = host
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		// The unset library methods panic if validation/application is reached.
		_, err := r.reconcileConfiguration(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).To(MatchError(ContainSubstring("unsupported external plan requirement configure/external-required/package-runtime/external-required")))
		Expect(status.device.Annotations).NotTo(HaveKey(consts.LastAppliedStateAnnotation))
	})
	It("rejects a CC service with no compiled startup endpoints", func() {
		data := strings.ReplaceAll(blueprint.Data["blueprint.yaml"], "link-runtime", "cc")
		data = strings.Replace(data, "- type: knob\n        path: /nvidia/cc/slot/[0]\n        values: {enabled: true}", "- type: service\n        service_name: spcx-cc-late\n        template: cc.service.j2", 1)
		data = strings.Replace(data, "templates: {}", "templates: {cc.service.j2: '[Service]'}", 1)
		blueprint.Data["blueprint.yaml"] = data
		Expect(c.Update(ctx, blueprint)).To(Succeed())
		host := params.Status.TargetMapByHost[node.Name]
		host.BlueprintDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
		params.Status.TargetMapByHost[node.Name] = host
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		_, err := r.reconcileConfiguration(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).To(MatchError(ContainSubstring("has no eligible compiled CC endpoints")))
	})
	DescribeTable("validates CC services and non-service requirements", func(requirement plan.Requirement, supported bool) {
		err := validateConfigurationRequirements([]plan.Requirement{requirement})
		if supported {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
		}
	},
		Entry("delegated eswitch", plan.Requirement{Stage: "configure", Group: "eswitch", Kind: "package-runtime", Reference: "eswitch"}, true),
		Entry("delegated xplane runtime", plan.Requirement{Stage: "configure", Group: "xplane", Kind: "package-runtime", Reference: "xplane"}, true),
		Entry("host LLDP wrapper", plan.Requirement{Stage: "configure", Group: "preflight", Kind: "service", Reference: "spcx-lldp-config"}, true),
		Entry("operator-managed XPlane service", plan.Requirement{Stage: "configure", Group: "xplane", Kind: "service", Reference: "new-xplane-service"}, true),
		Entry("unrelated host service", plan.Requirement{Stage: "prepare", Group: "other", Kind: "service", Reference: "unknown"}, true),
		Entry("direct CC service", plan.Requirement{Stage: "configure", Group: "cc", Kind: "service", Reference: "doca_spcx_cc"}, true),
		Entry("existing CC owner", plan.Requirement{Stage: "configure", Group: "cc", Kind: "service", Reference: "spcx-cc-late"}, true),
		Entry("unknown CC service", plan.Requirement{Stage: "configure", Group: "cc", Kind: "service", Reference: "unknown"}, false),
		Entry("known name in the wrong phase", plan.Requirement{Stage: "prepare", Group: "cc", Kind: "service", Reference: "spcx-cc-late"}, false),
		Entry("unknown artifact", plan.Requirement{Stage: "prepare", Group: "breakout", Kind: "artifact", Reference: "unknown"}, false),
		Entry("unknown external dependency", plan.Requirement{Stage: "configure", Group: "cc", Kind: "dependency", Reference: "unknown"}, false),
	)
	It("still rejects unsupported CC services after skipping a host service", func() {
		err := validateConfigurationRequirements([]plan.Requirement{
			{Stage: "configure", Group: "preflight", Kind: "service", Reference: "spcx-lldp-config"},
			{Stage: "configure", Group: "cc", Kind: "service", Reference: "unknown"},
		})
		Expect(err).To(MatchError("unsupported external plan requirement configure/cc/service/unknown"))
	})
	It("matches plan-backed templates only to devices in their namespace", func() {
		template := &nicConfigurationTemplate{template: v1alpha1.NicConfigurationTemplate{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name},
			Spec: v1alpha1.NicConfigurationTemplateSpec{
				PlanRef:     params.Name,
				NicSelector: &v1alpha1.NicSelectorSpec{NicType: "1023"},
			},
		}}
		nic := status.device.DeepCopy()
		nic.Status.Type = "1023"
		Expect(deviceMatchesConfigurationTemplateSelectors(nic, template, node)).To(BeTrue())

		nic.Namespace = "default"
		Expect(deviceMatchesConfigurationTemplateSelectors(nic, template, node)).To(BeFalse())

		template.template.Spec.PlanRef = ""
		Expect(deviceMatchesConfigurationTemplateSelectors(nic, template, node)).To(BeTrue())
	})

	It("copies plan-only intent without retaining a legacy template", func() {
		status.device.Spec.Configuration.Template = &v1alpha1.ConfigurationTemplateSpec{NumVfs: 8}
		template := &nicConfigurationTemplate{template: v1alpha1.NicConfigurationTemplate{Spec: v1alpha1.NicConfigurationTemplateSpec{PlanRef: "different"}}}
		Expect(template.applyToDevice(status.device)).To(BeTrue())
		Expect(status.device.Spec.Configuration.Template).To(BeNil())
		Expect(status.device.Spec.Configuration.PlanRef).To(Equal(template.template.Spec.PlanRef))
		template.template.Spec.PlanRef = "mutated"
		Expect(status.device.Spec.Configuration.PlanRef).To(Equal("different"))
	})

	It("leaves ordinary configuration independent of optional plan APIs", func() {
		status.device.Spec.Configuration.PlanRef = ""
		status.device.Spec.Configuration.Template = &v1alpha1.ConfigurationTemplateSpec{}
		r.APIReader = nil
		library.defaults = func(device.Port) (map[string]string, error) { return nil, nil }
		legacy, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		Expect(legacy).To(BeEmpty())
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].nv.Plan).To(BeNil())
		Expect(groups[0].runtime.Plan).To(BeNil())
	})
	It("preserves ordinary unbound PF policy without changing required plan intent", func() {
		status.device.Spec.Configuration.Template = &v1alpha1.ConfigurationTemplateSpec{
			LinkType:                    "Ethernet",
			PciPerformanceOptimized:     &v1alpha1.PciPerformanceOptimizedSpec{Enabled: true},
			RoceOptimized:               &v1alpha1.RoceOptimizedSpec{Enabled: true, RoceMode: 2, Qos: &v1alpha1.QosSpec{Trust: "dscp", CableLen: 7}},
			RuntimePerformanceOptimized: &v1alpha1.RuntimePerformanceOptimizedSpec{Enabled: true, RxRingSize: 1024},
		}
		library.defaults = func(device.Port) (map[string]string, error) {
			return map[string]string{consts.LinkTypeP1Param: "2"}, nil
		}
		_, planned, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		Expect(planned[0].runtime.Ports[0].RoCEMode).NotTo(BeNil())
		Expect(planned[0].runtime.Ports[0].CableLengthMeters).NotTo(BeNil())
		Expect(planned[0].runtime.Ports[0].RXRingSize).NotTo(BeNil())
		status.device.Spec.Configuration.PlanRef = ""
		_, ordinary, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		port := ordinary[0].runtime.Ports[0]
		Expect(port.RoCEMode).To(BeNil())
		Expect(port.CableLengthMeters).To(BeNil())
		Expect(port.RXRingSize).To(BeNil())
		Expect(port.MaxReadRequestBytes).To(Equal(ptr.To(uint32(4096))))
		Expect(port.Trust).To(Equal(ptr.To("dscp")))
	})
	It("keeps ordinary Force NV queries in the compatibility path", func() {
		status.device.Spec.Configuration.PlanRef = ""
		status.device.Spec.Configuration.Template = &v1alpha1.ConfigurationTemplateSpec{Force: true}
		library.defaults = func(device.Port) (map[string]string, error) {
			Fail("ordinary Force must not query library defaults")
			return nil, errors.New("unavailable")
		}
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].options.Force).To(BeTrue())
		Expect(groups[0].nv.Overrides["rail0"]).To(BeEmpty())
	})
	DescribeTable("keeps ordinary ASIC runtime independent of paired NV grouping", func(networkBay bool, failure string) {
		status.device.Spec.Configuration.PlanRef = ""
		status.device.Spec.Configuration.Template = &v1alpha1.ConfigurationTemplateSpec{LinkType: "Ethernet", PciPerformanceOptimized: &v1alpha1.PciPerformanceOptimizedSpec{Enabled: true}}
		if networkBay {
			status.device.Spec.Configuration.Template.LinkType = ""
			status.device.Spec.Configuration.Template.NetworkBay = &v1alpha1.NetworkBaySpec{Conf: "conf3"}
		}
		peer := status.device.DeepCopy()
		peer.Annotations = map[string]string{consts.AppliedPlanRevisionAnnotation: "previous-plan"}
		peer.ResourceVersion, peer.UID = "", ""
		peer.Name = "peer"
		Expect(c.Create(ctx, peer)).To(Succeed())
		peer.Status.Ports = []v1alpha1.NicDevicePortSpec{{PCI: "0000:04:00.0"}}
		Expect(c.Status().Update(ctx, peer)).To(Succeed())
		library.defaults = func(device.Port) (map[string]string, error) {
			return map[string]string{consts.LinkTypeP1Param: "2"}, nil
		}
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status, {device: peer}})
		Expect(err).NotTo(HaveOccurred())
		if networkBay {
			Expect(groups).To(HaveLen(1))
			Expect(groups[0].nv.Devices).To(HaveLen(2))
		} else {
			Expect(groups).To(HaveLen(2))
		}
		status.rebootRequired = failure == "reboot"
		r.CheckRuntimePrerequisites = func(nic *v1alpha1.NicDevice) error {
			if nic.Name == status.device.Name && failure == "carrier" {
				return errors.New("NO-CARRIER")
			}
			return nil
		}
		var applied []string
		library.applyRuntime = func(request dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			Expect(request.Devices).To(HaveLen(1))
			Expect(request.Ports).To(HaveLen(1))
			Expect(request.Ports[0].PCI).To(Equal(request.Devices[0].Ports[0].PCI))
			id := request.Devices[0].ID
			applied = append(applied, id)
			row := dmsconfiguration.DeviceResult{DeviceID: id, Status: dmsconfiguration.Unchanged}
			if id == "rail0" && failure == "apply" {
				row.Status, row.Err = dmsconfiguration.Failed, errors.New("runtime write failed")
			}
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{row}}, row.Err
		}
		err = r.applyPlanRuntime(ctx, groups)
		Expect(peer.Annotations).NotTo(HaveKey(consts.AppliedPlanRevisionAnnotation))
		switch failure {
		case "carrier":
			Expect(err).To(MatchError(ContainSubstring("NO-CARRIER")))
			Expect(applied).To(Equal([]string{"rail1"}))
		case "reboot":
			Expect(err).NotTo(HaveOccurred())
			Expect(applied).To(Equal([]string{"rail1"}))
		default:
			if failure == "apply" {
				Expect(err).To(MatchError(ContainSubstring("runtime write failed")))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(applied).To(Equal([]string{"rail0", "rail1"}))
		}
		if networkBay {
			Expect(groups[0].nv.Devices).To(HaveLen(2))
			Expect(groups[0].runtime.Devices).To(HaveLen(2))
			Expect(groups[0].runtime.Ports).To(HaveLen(2))
		}
	}, Entry("ordinary carrier failure", false, "carrier"),
		Entry("NetworkBay carrier failure", true, "carrier"),
		Entry("NetworkBay pending reboot", true, "reboot"),
		Entry("NetworkBay runtime apply failure", true, "apply"),
		Entry("healthy NetworkBay pair", true, ""))

	DescribeTable("rejects outdated reference input", func(change func(*dmsv1.HostTargetMap)) {
		host := params.Status.TargetMapByHost[node.Name]
		change(&host)
		params.Status.TargetMapByHost[node.Name] = host
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		_, _, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).To(MatchError(ContainSubstring("no current resolved binding")))
	}, Entry("node incarnation", func(h *dmsv1.HostTargetMap) { h.NodeUID = types.UID("old") }), Entry("generation", func(h *dmsv1.HostTargetMap) { h.ObservedGeneration-- }), Entry("digest", func(h *dmsv1.HostTargetMap) { h.BlueprintDigest = "old" }), Entry("condition generation", func(h *dmsv1.HostTargetMap) { h.Conditions[0].ObservedGeneration-- }), Entry("failed resolution", func(h *dmsv1.HostTargetMap) { h.Conditions[0].Status = metav1.ConditionFalse }), Entry("missing stage", func(h *dmsv1.HostTargetMap) { h.InventoryStage = "" }))
	It("rejects changed blueprint bytes and deleted references", func() {
		blueprint.Data["blueprint.yaml"] += "\n# changed\n"
		Expect(c.Update(ctx, blueprint)).To(Succeed())
		_, _, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).To(MatchError(ContainSubstring("no current resolved binding")))
		Expect(c.Delete(ctx, params)).To(Succeed())
		_, _, err = r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).To(HaveOccurred())
	})
	It("passes planner strings and preserves exact recorded target map values", func() {
		spec := dmsv1.DMSPlanSpec{Parameters: map[string]string{
			"SP_XGS": "false", "planes": "2", "overlay": "none", "value": "8",
		}}
		options := configurationPlanOptions(spec)
		Expect(options.Parameters).To(Equal(map[string]any{"SP_XGS": "false", "planes": "2", "overlay": "none", "value": "8"}))
		Expect(options.TargetMap).To(Equal(plan.TargetMap{}))

		var recorded dmsv1.TargetMap
		Expect(json.Unmarshal([]byte(`{
			"schema_version":1,
			"pre_breakout":{
				"targets":[{"id":"rail0","rail":0}],
				"devices":[{"match":{"bdf":"0000:03:00.0"},"extensions":[9007199254740993,null,{"enabled":false}]}]
			},
			"defaults":{"value":{"count":9007199254740993}},
			"runtime":{"optional":null}
		}`), &recorded)).To(Succeed())
		bound, err := planTargetMap(recorded)
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.PreBreakout.Targets[0].Rail).To(HaveValue(Equal(0)))
		Expect(bound.PreBreakout.Devices[0]).To(HaveKeyWithValue("extensions", []any{json.Number("9007199254740993"), nil, map[string]any{"enabled": false}}))
		Expect(bound.Defaults).To(HaveKeyWithValue("value", map[string]any{"count": json.Number("9007199254740993")}))
		Expect(bound.Runtime).To(HaveKeyWithValue("optional", BeNil()))
		Expect(bound.PostBreakout).To(BeNil())
		raw, err := json.Marshal(bound)
		Expect(err).NotTo(HaveOccurred())
		var roundTrip dmsv1.TargetMap
		Expect(json.Unmarshal(raw, &roundTrip)).To(Succeed())
		restored, err := planTargetMap(roundTrip)
		Expect(err).NotTo(HaveOccurred())
		Expect(restored).To(Equal(bound))
	})
	It("requires refreshed status for explicit intent and compiles the published host binding", func() {
		host := params.Status.TargetMapByHost[node.Name]
		generation := params.Generation
		params.Spec.TargetMap = host.TargetMap.DeepCopy()
		params.Spec.TargetMap.InventoryStage = ""
		params.Spec.TargetMap.Description = "operator-supplied topology"
		params.Spec.Parameters = map[string]string{"value": "8"}
		Expect(c.Update(ctx, params)).To(Succeed())
		Expect(params.Generation).To(BeNumerically(">", generation))
		_, _, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).To(MatchError(ContainSubstring("no current resolved binding")))

		// The recorded map can identify a binding even when two catalog maps match.
		data := blueprint.Data["blueprint.yaml"]
		_, catalog, found := strings.Cut(data, "targetMaps:\n")
		Expect(found).To(BeTrue())
		catalog, _, found = strings.Cut(catalog, "templates:")
		Expect(found).To(BeTrue())
		data = strings.Replace(data, "templates:", strings.Replace(catalog, "test.yaml:", "also-matches.yaml:", 1)+"templates:", 1)
		loaded, err := plan.Load([]byte(data))
		Expect(err).NotTo(HaveOccurred())
		_, err = plan.BuildFromInventory(ctx, loaded, inventory, configurationPlanOptions(params.Spec))
		Expect(err).To(MatchError(ContainSubstring("exactly one matching target map")))
		blueprint.Data["blueprint.yaml"] = data
		Expect(c.Update(ctx, blueprint)).To(Succeed())

		host.Description = "published host binding"
		host.BlueprintDigest = fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
		host.ObservedGeneration = params.Generation
		host.Conditions[0].ObservedGeneration = params.Generation
		params.Status.TargetMapByHost[node.Name] = host
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(params), params)).To(Succeed())
		Expect(params.Spec.TargetMap).NotTo(BeNil())
		Expect(params.Spec.Parameters).To(Equal(map[string]string{"value": "8"}))
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(1))
		compiled := groups[0].runtime.Plan
		bound, err := compiled.TargetMap()
		Expect(err).NotTo(HaveOccurred())
		Expect(bound.Description).To(Equal(host.Description))
		Expect(compiled.Info().DeviceIDs).To(ConsistOf("rail0", "rail1"))
		Expect(groups[0].nv.Devices).To(Equal(inventory.Devices[:1]))
		Expect(groups[0].runtime.Devices).To(Equal(inventory.Devices[:1]))
	})

	It("groups only matching apply options and keeps complete selected pairs together", func() {
		peer := status.device.DeepCopy()
		peer.Name = "peer"
		peer.ResourceVersion = ""
		peer.UID = ""
		peer.Status = v1alpha1.NicDeviceStatus{}
		Expect(c.Create(ctx, peer)).To(Succeed())
		peer.Status.Ports = []v1alpha1.NicDevicePortSpec{{PCI: "0000:04:00.0"}}
		Expect(c.Status().Update(ctx, peer)).To(Succeed())
		statuses := nicDeviceConfigurationStatuses{status, {device: peer}}
		library.defaults = func(device.Port) (map[string]string, error) { return nil, nil }
		status.device.Spec.Configuration.Template = &v1alpha1.ConfigurationTemplateSpec{Force: true, NetworkBay: &v1alpha1.NetworkBaySpec{Conf: "conf3"}}
		peer.Spec.Configuration.Template = status.device.Spec.Configuration.Template.DeepCopy()
		_, groups, err := r.preparePlanConfigurations(ctx, statuses)
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(1))
		Expect(groups[0].nv.Devices).To(HaveLen(2))
		Expect(statuses[0].planRevision).NotTo(BeEmpty())
		Expect(statuses[1].planRevision).To(Equal(statuses[0].planRevision))
		Expect(groups[0].options.Force).To(BeTrue())
		Expect(groups[0].options.WithDefault).To(BeFalse())
		peer.Spec.Configuration.Template.Force = false
		_, groups, err = r.preparePlanConfigurations(ctx, statuses)
		Expect(err).NotTo(HaveOccurred())
		Expect(groups).To(HaveLen(2))
		Expect(groups[0].nv.Devices).To(HaveLen(1))
		Expect(groups[1].nv.Devices).To(HaveLen(1))
	})
	It("preserves the baseline successful configuration polling interval for plan references", func() {
		maintenance := &maintenanceMocks.MaintenanceManager{}
		maintenance.On("ReleaseMaintenance", mock.Anything).Return(nil).Once()
		r.MaintenanceManager = maintenance
		library.validateNV = func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Validation, error) {
			return dmsconfiguration.Validation{Devices: []dmsconfiguration.DeviceValidation{{DeviceID: "rail0"}}}, nil
		}
		library.applyRuntime = func(request dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			Expect(request.Devices).To(Equal(inventory.Devices[:1]))
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: dmsconfiguration.Unchanged}}}, nil
		}
		result, err := r.reconcileConfiguration(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(20 * time.Minute))
		Expect(status.device.Annotations).To(HaveKey(consts.AppliedPlanRevisionAnnotation))
		Expect(status.rebootRequired).To(BeFalse())
		maintenance.AssertExpectations(GinkgoT())
	})

	It("returns to reconciliation after successful in-process reset before using runtime bindings", func() {
		GinkgoT().Setenv(consts.FEATURE_GATE_FW_RESET_AFTER_CONFIG_UPDATE, consts.LabelValueTrue)
		maintenance := &maintenanceMocks.MaintenanceManager{}
		maintenance.On("ScheduleMaintenance", mock.Anything).Return(nil).Once()
		maintenance.On("MaintenanceAllowed", mock.Anything).Return(true, nil).Once()
		manager := &configurationMocks.ConfigurationManager{}
		manager.On("ResetNicFirmware", mock.Anything, status.device).Return(nil).Once()
		r.MaintenanceManager = maintenance
		r.ConfigurationManager = manager
		library.validateNV = func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Validation, error) {
			return dmsconfiguration.Validation{Devices: []dmsconfiguration.DeviceValidation{{DeviceID: "rail0", UpdateNeeded: true}}}, nil
		}
		library.applyNV = func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Result, error) {
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: dmsconfiguration.Applied}}}, nil
		}
		result, err := r.reconcileConfiguration(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(shortRequeueTime))
		Expect(status.device.Annotations).NotTo(HaveKey(consts.AppliedPlanRevisionAnnotation))
		maintenance.AssertExpectations(GinkgoT())
		manager.AssertExpectations(GinkgoT())
	})

	It("validates every options partition before any write", func() {
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		calls := 0
		library.validateNV = func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Validation, error) {
			calls++
			return dmsconfiguration.Validation{Devices: []dmsconfiguration.DeviceValidation{{DeviceID: "rail0", Err: errors.New("projection rejected")}}}, errors.New("invalid group")
		}
		err = r.validatePlanNV(ctx, append(groups, groups...))
		Expect(err).To(HaveOccurred())
		Expect(calls).To(Equal(2))
	})
	It("retains reboot and all row errors from a partial NV apply", func() {
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		status.nvConfigUpdateRequired = true
		library.applyNV = func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Result, error) {
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: dmsconfiguration.Partial, RebootNeeded: true, Err: errors.New("write failed")}}}, errors.New("aggregate failure")
		}
		_, err = r.applyPlanNV(ctx, groups)
		Expect(err).To(MatchError(And(ContainSubstring("aggregate failure"), ContainSubstring("write failed"))))
		Expect(status.rebootRequired).To(BeTrue())
	})
	It("rejects missing and foreign result rows", func() {
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		err = r.recordPlanResults(ctx, groups[0], dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "unselected", Status: dmsconfiguration.Applied}}}, nil, false)
		Expect(err).To(MatchError(And(ContainSubstring("invalid configuration result identity"), ContainSubstring("missing configuration result"))))
	})
	It("checks compiled configure readiness before the existing spec-change reboot", func() {
		data, err := os.ReadFile("testdata/dms/blueprint.yaml")
		Expect(err).NotTo(HaveOccurred())
		data = []byte(strings.ReplaceAll(string(data), "bdf: '0000:03:00.0', device_id: '0x1023', role: ew, rail: 0, plane: 0", "bdf: '0000:03:00.1', device_id: '0x1023', role: ew, rail: 0, plane: 0"))
		loaded, err := plan.Load(data)
		Expect(err).NotTo(HaveOccurred())
		compiled, err := plan.BuildFromInventory(ctx, loaded, inventory, plan.BuildOptions{Environment: "host-k8s"})
		Expect(err).NotTo(HaveOccurred())
		Expect(compiled.Info().RuntimeReady).To(BeFalse())
		status.device.Annotations = map[string]string{consts.LastAppliedStateAnnotation: "previous-spec"}
		Expect(c.Update(ctx, status.device)).To(Succeed())

		bound, err := compiled.TargetMap()
		Expect(err).NotTo(HaveOccurred())
		encoded, err := json.Marshal(bound)
		Expect(err).NotTo(HaveOccurred())
		host := params.Status.TargetMapByHost[node.Name]
		Expect(json.Unmarshal(encoded, &host.TargetMap)).To(Succeed())
		host.BlueprintDigest = fmt.Sprintf("%x", sha256.Sum256(data))
		params.Status.TargetMapByHost[node.Name] = host
		blueprint.Data["blueprint.yaml"] = string(data)
		Expect(c.Update(ctx, blueprint)).To(Succeed())
		Expect(c.Status().Update(ctx, params)).To(Succeed())
		library.validateNV = func(dmsconfiguration.NVConfigRequest, dmsconfiguration.NVConfigOptions) (dmsconfiguration.Validation, error) {
			return dmsconfiguration.Validation{Devices: []dmsconfiguration.DeviceValidation{{DeviceID: "rail0"}}}, nil
		}
		_, err = r.reconcileConfiguration(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).To(MatchError(ContainSubstring("configure plan is not ready")))
		Expect(status.rebootRequired).To(BeFalse())
		Expect(status.device.Annotations[consts.LastAppliedStateAnnotation]).To(Equal("previous-spec"))
	})
	DescribeTable("delegates CC process and parameter handling to the library", func(outcome dmsconfiguration.ApplyStatus, applyErr error) {
		nic := &inventory.Devices[0]
		nic.Ports[0].PFIndex = ptr.To(1)
		nic.Ports = append(nic.Ports, device.Port{PCI: "0000:03:00.1", PFIndex: ptr.To(0), PhysicalPortIndex: ptr.To(1), RDMA: "roce0"})
		// Both PFs have CC settings. Only the logical main PF has an RDMA interface.
		data := strings.NewReplacer(
			"link-runtime", "cc",
			"- type: knob\n        path: /nvidia/cc", `- type: service
        service_name: spcx-cc-late
        template: cc.service.j2
      - type: knob
        path: /nvidia/cc`,
			"templates: {}", `      - {id: main0, bdf: '0000:03:00.1', device_id: '0x1023', role: ew, rail: 0, plane: 1, port: 2}
templates: {cc.service.j2: '[Service]'}`,
		).Replace(blueprint.Data["blueprint.yaml"])
		loaded, err := plan.Load([]byte(data))
		Expect(err).NotTo(HaveOccurred())
		compiled, err := plan.BuildFromInventory(ctx, loaded, inventory, plan.BuildOptions{Environment: "host-k8s"})
		Expect(err).NotTo(HaveOccurred())
		selected := inventory.Devices[:1]
		targets, err := compiled.RuntimeGroupPorts("cc", selected)
		Expect(err).NotTo(HaveOccurred())
		Expect(targets).To(Equal(nic.Ports))
		group := &planConfigurationGroup{
			members: map[string]*nicDeviceConfigurationStatus{"rail0": status},
			runtime: dmsconfiguration.RuntimeRequest{Plan: compiled, Devices: selected},
		}
		calls := 0
		library.applyRuntime = func(request dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			calls++
			Expect(request.Plan).To(BeIdenticalTo(compiled))
			Expect(request.Devices).To(Equal(selected))
			Expect(request.BeforeGroup).To(BeEmpty())
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: outcome, Err: applyErr}}}, applyErr
		}
		err = r.applyPlanRuntime(ctx, []*planConfigurationGroup{group})
		Expect(calls).To(Equal(1))
		if applyErr != nil {
			Expect(err).To(MatchError(applyErr))
			Expect(status.device.Annotations).NotTo(HaveKey(consts.LastAppliedStateAnnotation))
		} else {
			Expect(err).NotTo(HaveOccurred())
			Expect(status.device.Annotations).To(HaveKey(consts.LastAppliedStateAnnotation))
		}
	},
		Entry("CC applied", dmsconfiguration.Applied, nil),
		Entry("CC already converged", dmsconfiguration.Unchanged, nil),
		Entry("CC process failed", dmsconfiguration.Partial, errors.New("CC process exited during apply")))

	It("uses runtime Apply directly and never treats a separate read-only prerequisite check as a gate", func() {
		_, groups, err := r.preparePlanConfigurations(ctx, nicDeviceConfigurationStatuses{status})
		Expect(err).NotTo(HaveOccurred())
		calls := 0
		library.applyRuntime = func(request dmsconfiguration.RuntimeRequest) (dmsconfiguration.Result, error) {
			calls++
			Expect(request.Devices).To(Equal(inventory.Devices[:1]))
			return dmsconfiguration.Result{Devices: []dmsconfiguration.DeviceResult{{DeviceID: "rail0", Status: dmsconfiguration.Unchanged}}}, nil
		}
		Expect(r.applyPlanRuntime(ctx, groups)).To(Succeed())
		Expect(calls).To(Equal(1))
		Expect(status.device.Annotations).To(HaveKey(consts.LastAppliedStateAnnotation))
	})
})
