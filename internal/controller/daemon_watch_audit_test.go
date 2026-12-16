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

package controller

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	"github.com/Mellanox/dms-lib/pkg/device"
	maintenanceoperator "github.com/Mellanox/maintenance-operator/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	configurationMocks "github.com/Mellanox/nic-configuration-operator/pkg/configuration/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	deviceDiscoveryMocks "github.com/Mellanox/nic-configuration-operator/pkg/devicediscovery/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/firmware"
	hostMocks "github.com/Mellanox/nic-configuration-operator/pkg/host/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/maintenance"
	udevMocks "github.com/Mellanox/nic-configuration-operator/pkg/udev/mocks"
)

// nodeFieldByResource maps per-node resources to the field selector required on daemon LIST and WATCH calls.
var nodeFieldByResource = map[string]string{
	"nodes":            "metadata.name",
	"nicdevices":       "status.node",
	"nodemaintenances": "spec.nodeName",
	"pods":             "spec.nodeName",
}

// allowedUnscopedResources lists low-cardinality cluster config CRDs that do not scale with node count.
var allowedUnscopedResources = map[string]struct{}{
	"nicfirmwaresources":        {},
	"nicinterfacenametemplates": {},
}

type apiRequest struct {
	verb, resource, namespace, fieldSelector, labelSelector string
}

func (r apiRequest) String() string {
	return fmt.Sprintf("%s %s namespace=%q fieldSelector=%q labelSelector=%q",
		r.verb, r.resource, r.namespace, r.fieldSelector, r.labelSelector)
}

func (r apiRequest) problem(ownNode string) string {
	if field, perNode := nodeFieldByResource[r.resource]; perNode {
		selector, err := fields.ParseSelector(r.fieldSelector)
		if err != nil {
			return err.Error()
		}
		// Label selectors can match every node, so per-node resources must filter on their node field.
		if value, found := selector.RequiresExactMatch(field); !found || value != ownNode {
			return "does not select " + field + "=" + ownNode
		}
		return ""
	}
	if _, allowed := allowedUnscopedResources[r.resource]; !allowed {
		return "unexpected resource without an explicit daemon watch rule"
	}
	return ""
}

// listOrWatch extracts collection LIST and WATCH calls and ignores single-object reads, discovery, and writes.
func listOrWatch(req *http.Request) (apiRequest, bool) {
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	switch {
	case req.Method != http.MethodGet:
		return apiRequest{}, false
	case len(parts) > 2 && parts[0] == "api":
		parts = parts[2:]
	case len(parts) > 3 && parts[0] == "apis":
		parts = parts[3:]
	default:
		return apiRequest{}, false
	}
	namespace := ""
	if len(parts) == 3 && parts[0] == "namespaces" {
		namespace, parts = parts[1], parts[2:]
	}
	if len(parts) != 1 {
		return apiRequest{}, false
	}
	query := req.URL.Query()
	verb := "list"
	if query.Get("watch") == "true" || query.Get("watch") == "1" {
		verb = "watch"
	}
	return apiRequest{
		verb:          verb,
		resource:      parts[0],
		namespace:     namespace,
		fieldSelector: query.Get("fieldSelector"),
		labelSelector: query.Get("labelSelector"),
	}, true
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type requestRecorder struct {
	mu   sync.Mutex
	seen map[apiRequest]bool
}

func (r *requestRecorder) wrap(restConfig *rest.Config) *rest.Config {
	wrapped := rest.CopyConfig(restConfig)
	wrapped.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if request, ok := listOrWatch(req); ok {
				r.mu.Lock()
				r.seen[request] = true
				r.mu.Unlock()
			}
			return next.RoundTrip(req)
		})
	})
	return wrapped
}

func (r *requestRecorder) requests() []apiRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.SortedFunc(maps.Keys(r.seen), func(a, b apiRequest) int {
		return strings.Compare(a.String(), b.String())
	})
}

// Lazy informers open on first cached read after startup, so wait until request discovery stabilizes.
func (r *requestRecorder) waitUntilSettled(quiet, timeout time.Duration) {
	GinkgoHelper()
	count, changedAt := -1, time.Now()
	Eventually(func() bool {
		if n := len(r.requests()); n != count {
			count, changedAt = n, time.Now()
		}
		return time.Since(changedAt) >= quiet
	}).WithTimeout(timeout).WithPolling(100*time.Millisecond).Should(BeTrue(),
		"daemon kept issuing new LIST or WATCH requests")
}

func expectOwnNodeRequests(recorder *requestRecorder, watchedKinds ...string) {
	GinkgoHelper()
	recorder.waitUntilSettled(3*time.Second, 30*time.Second)

	By("checking every LIST and WATCH request sent by the daemon")
	watched := map[string]bool{}
	var problems []string
	for _, request := range recorder.requests() {
		GinkgoWriter.Println(request)
		if request.verb == "watch" {
			watched[request.resource] = true
		}
		if problem := request.problem(nodeName); problem != "" {
			problems = append(problems, request.String()+": "+problem)
		}
	}
	Expect(problems).To(BeEmpty(), "unscoped or unexpected daemon LIST/WATCH requests")
	Expect(slices.Collect(maps.Keys(watched))).To(ConsistOf(watchedKinds),
		"watched resources do not match expected daemon informers")
}

func ownNicStatus() v1alpha1.NicDeviceStatus {
	return v1alpha1.NicDeviceStatus{
		Node:  nodeName,
		Type:  "connectx7",
		Ports: []v1alpha1.NicDevicePortSpec{{PCI: "0000:3b:00.0"}},
	}
}

// startDaemon mirrors cmd/nic-configuration-daemon/main.go against envtest with host dependencies mocked.
func startDaemon(ctx context.Context, wg *sync.WaitGroup, restConfig *rest.Config, namespace string,
	configurationManager *configurationMocks.ConfigurationManager) manager.Manager {
	GinkgoHelper()
	probeClient, err := client.New(restConfig, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	scopeNicDevices, err := NicDeviceNodeSelectorSupported(ctx, probeClient, namespace, nodeName)
	Expect(err).NotTo(HaveOccurred())
	scopeNodeMaintenances, err := NodeMaintenanceSelectorSupported(ctx, probeClient, namespace, nodeName)
	Expect(err).NotTo(HaveOccurred())

	byObject := DaemonCacheByObject(namespace, nodeName, scopeNicDevices, scopeNodeMaintenances)

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme.Scheme,
		HealthProbeBindAddress: "0",
		Metrics:                metricsserver.Options{BindAddress: "0"},
		Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
		Cache:                  cache.Options{ByObject: byObject},
	})
	Expect(err).NotTo(HaveOccurred())
	//nolint:staticcheck // Callers require record.EventRecorder.
	eventRecorder := mgr.GetEventRecorderFor("NicDeviceReconciler")

	hostUtils := &hostMocks.HostUtils{}
	hostUtils.On("DiscoverOfedVersion").Return("")
	deviceDiscovery := &deviceDiscoveryMocks.DeviceDiscovery{}
	// Return a fresh map per call because DeviceDiscoveryController deletes processed entries.
	deviceDiscovery.On("DiscoverNicDevices").Return(func() (map[string]v1alpha1.NicDevice, error) {
		return map[string]v1alpha1.NicDevice{"0000:3b:00": {Status: ownNicStatus()}}, nil
	})
	Expect(mgr.Add(NewDeviceDiscoveryController(
		mgr.GetClient(), mgr.GetAPIReader(), deviceDiscovery, hostUtils, nodeName, namespace))).To(Succeed())

	udevManager := &udevMocks.UdevManager{}
	udevManager.On("ApplyUdevRules", mock.Anything, mock.Anything).Return(nil, false, nil)
	maintenanceManager := maintenance.New(mgr.GetClient(), hostUtils, nodeName, namespace)
	nicDeviceReconciler := &NicDeviceReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		PlanConfiguration: &planManagerStub{defaults: func(device.Port) (map[string]string, error) {
			return nil, nil
		}},
		DiscoverPlanDevices: func(context.Context) (device.Inventory, error) {
			return device.Inventory{
				Complete: true,
				Devices: []device.Device{{
					ID:    "0000:3b:00",
					Type:  "connectx7",
					Ports: []device.Port{{PCI: "0000:3b:00.0"}},
				}},
			}, nil
		},
		NodeName:                  nodeName,
		NamespaceName:             namespace,
		ConfigurationManager:      configurationManager,
		CheckRuntimePrerequisites: func(*v1alpha1.NicDevice) error { return nil },
		MaintenanceManager:        maintenanceManager,
		FirmwareManager:           firmware.NewFirmwareManager(mgr.GetClient(), nil, namespace),
		EventRecorder:             eventRecorder,
		CCTerminationChan:         make(chan string),
		HostUtils:                 hostUtils,
		UdevManager:               udevManager,
		ReadInterfaceNames: func(context.Context, string) (device.InterfaceNames, error) {
			return device.InterfaceNames{}, nil
		},
	}
	Expect(nicDeviceReconciler.SetupWithManager(mgr, true)).To(Succeed())
	Expect((&NicInterfaceNameTemplateReconciler{
		Client: mgr.GetClient(), Scheme: mgr.GetScheme(), NodeName: nodeName, EventRecorder: eventRecorder,
	}).SetupWithManager(mgr)).To(Succeed())

	Expect(maintenanceManager.SetNodeWaitLabel(ctx, consts.LabelValueTrue)).To(Succeed())
	Expect(mgr.GetCache().IndexField(ctx, &v1alpha1.NicDevice{}, "status.node", func(o client.Object) []string {
		return []string{o.(*v1alpha1.NicDevice).Status.Node}
	})).To(Succeed())

	startManager(mgr, ctx, wg)
	return mgr
}

var _ = Describe("Daemon LIST and WATCH requests", func() {
	Context("against envtest", func() {
		const peerNodes = 3
		var (
			ctx           context.Context
			cancel        context.CancelFunc
			wg            sync.WaitGroup
			directClient  client.Client
			namespaceName string
			recorder      *requestRecorder
		)

		createOwnDevice := func(spec v1alpha1.NicDeviceSpec) {
			device := &v1alpha1.NicDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "own-device", Namespace: namespaceName},
				Spec:       spec,
			}
			Expect(directClient.Create(ctx, device)).To(Succeed())
			device.Status = ownNicStatus()
			Expect(directClient.Status().Update(ctx, device)).To(Succeed())
		}

		BeforeEach(func() {
			// Shorten the discovery interval so periodic discovery runs within the quiet window regardless of spec order.
			savedDiscoveryTime := deviceDiscoveryReconcileTime
			deviceDiscoveryReconcileTime = time.Second
			DeferCleanup(func() { deviceDiscoveryReconcileTime = savedDiscoveryTime })

			ctx, cancel = context.WithCancel(context.Background())
			var err error
			directClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			namespaceName = createNodeAndRandomNamespace(ctx, directClient)
			recorder = &requestRecorder{seen: map[apiRequest]bool{}}

			for i := range peerNodes {
				peer := fmt.Sprintf("peer-node-%d", i)
				Expect(directClient.Create(ctx, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: peer}})).To(Succeed())
				createNicDeviceOnNode(ctx, directClient, namespaceName, peer+"-device", peer)
				createNodeMaintenance(ctx, directClient, namespaceName, peer+"-maintenance", peer, consts.MaintenanceRequestor)
			}
		})

		AfterEach(func() {
			cancel()
			wg.Wait()
			cleanupCtx := context.Background()
			Expect(directClient.DeleteAllOf(cleanupCtx, &maintenanceoperator.NodeMaintenance{}, client.InNamespace(namespaceName))).To(Succeed())
			Expect(directClient.DeleteAllOf(cleanupCtx, &v1alpha1.NicDevice{}, client.InNamespace(namespaceName))).To(Succeed())
			Expect(directClient.Delete(cleanupCtx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName}})).To(Succeed())
			Expect(directClient.DeleteAllOf(cleanupCtx, &v1.Node{})).To(Succeed())
		})

		It("should select its own node when firmware validation fails", func() {
			// A missing NicFirmwareSource triggers a lazy informer read and exits validation cleanly.
			createOwnDevice(v1alpha1.NicDeviceSpec{Firmware: &v1alpha1.FirmwareTemplateSpec{
				NicFirmwareSourceRef: "absent-source", UpdatePolicy: consts.FirmwareUpdatePolicyValidate,
			}})
			mgr := startDaemon(ctx, &wg, recorder.wrap(cfg), namespaceName, &configurationMocks.ConfigurationManager{})

			By("waiting for the NicDevice reconciler to validate firmware and release maintenance")
			Eventually(func(g Gomega) {
				node := &v1.Node{}
				g.Expect(directClient.Get(ctx, client.ObjectKey{Name: nodeName}, node)).To(Succeed())
				g.Expect(node.Labels).To(HaveKeyWithValue(consts.NodeNicConfigurationWaitLabel, consts.LabelValueFalse))
			}).WithTimeout(20 * time.Second).Should(Succeed())

			expectOwnNodeRequests(recorder, "nicdevices", "nicfirmwaresources",
				"nicinterfacenametemplates", "nodemaintenances", "nodes")

			By("checking that the daemon cache holds its own Node and NicDevices and none of its peers'")
			nodes := &v1.NodeList{}
			Expect(mgr.GetClient().List(ctx, nodes)).To(Succeed())
			Expect(nodes.Items).To(ConsistOf(HaveField("ObjectMeta.Name", nodeName)))
			devices := &v1alpha1.NicDeviceList{}
			Expect(mgr.GetClient().List(ctx, devices)).To(Succeed())
			Expect(devices.Items).To(HaveEach(HaveField("Status.Node", nodeName)))
			Expect(devices.Items).To(ContainElement(HaveField("ObjectMeta.Name", "own-device")))
		})

		It("should select its own node when it requests maintenance", func() {
			// A pending NVConfig reset triggers NodeMaintenance creation without host side effects.
			createOwnDevice(v1alpha1.NicDeviceSpec{Configuration: &v1alpha1.NicDeviceConfigurationSpec{ResetToDefault: true}})
			configurationManager := &configurationMocks.ConfigurationManager{}
			configurationManager.On("ValidateDeviceNvSpec", mock.Anything, mock.Anything).Return(true, false, nil, nil)
			mgr := startDaemon(ctx, &wg, recorder.wrap(cfg), namespaceName, configurationManager)

			By("waiting for the NicDevice reconciler to request maintenance for its node")
			ownMaintenance := client.ObjectKey{Namespace: namespaceName, Name: consts.MaintenanceRequestName + "-" + nodeName}
			Eventually(func(g Gomega) {
				g.Expect(directClient.Get(ctx, ownMaintenance, &maintenanceoperator.NodeMaintenance{})).To(Succeed())
			}).WithTimeout(20 * time.Second).Should(Succeed())

			expectOwnNodeRequests(recorder, "nicdevices",
				"nicinterfacenametemplates", "nodemaintenances", "nodes")

			By("checking that the daemon cache holds its own NodeMaintenance and none of its peers'")
			allMaintenances := &maintenanceoperator.NodeMaintenanceList{}
			Expect(directClient.List(ctx, allMaintenances, client.InNamespace(namespaceName))).To(Succeed())
			Expect(allMaintenances.Items).To(HaveLen(peerNodes + 1))
			Eventually(func(g Gomega) {
				cached := &maintenanceoperator.NodeMaintenanceList{}
				g.Expect(mgr.GetClient().List(ctx, cached)).To(Succeed())
				g.Expect(cached.Items).To(ConsistOf(HaveField("ObjectMeta.Name", ownMaintenance.Name)))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("should read DMSPlanParams and blueprint ConfigMaps without watching them", func() {
			// Plan resolution must fetch DMSPlanParams and blueprint ConfigMaps through APIReader without opening informers.
			blueprint := &v1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "test-blueprint", Namespace: namespaceName},
			}
			Expect(directClient.Create(ctx, blueprint)).To(Succeed())
			planParams := &dmsv1.DMSPlanParams{
				ObjectMeta: metav1.ObjectMeta{Name: "test-plan", Namespace: namespaceName},
				Spec:       dmsv1.DMSPlanSpec{NodeSelector: map[string]string{}, BlueprintRef: blueprint.Name},
			}
			Expect(directClient.Create(ctx, planParams)).To(Succeed())
			DeferCleanup(func() {
				cleanupCtx := context.Background()
				Expect(directClient.Delete(cleanupCtx, planParams)).To(Succeed())
				Expect(directClient.Delete(cleanupCtx, blueprint)).To(Succeed())
			})
			createOwnDevice(v1alpha1.NicDeviceSpec{
				Configuration: &v1alpha1.NicDeviceConfigurationSpec{PlanRef: planParams.Name},
			})
			startDaemon(ctx, &wg, recorder.wrap(cfg), namespaceName, &configurationMocks.ConfigurationManager{})

			By("waiting for the NicDevice reconciler to read DMSPlanParams and blueprint ConfigMap")
			Eventually(func(g Gomega) {
				nic := &v1alpha1.NicDevice{}
				g.Expect(directClient.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: "own-device"}, nic)).To(Succeed())
				cond := meta.FindStatusCondition(nic.Status.Conditions, consts.ConfigUpdateInProgressCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Reason).To(Equal(consts.SpecValidationFailed))
				g.Expect(cond.Message).To(ContainSubstring("no current resolved binding"))
			}).WithTimeout(20 * time.Second).Should(Succeed())

			expectOwnNodeRequests(recorder, "nicdevices",
				"nicinterfacenametemplates", "nodemaintenances", "nodes")
		})
	})

	DescribeTable("apiRequest problem",
		func(request apiRequest, want string) {
			Expect(request.problem(nodeName)).To(Equal(want))
		},
		Entry("own node by name", apiRequest{resource: "nodes", fieldSelector: "metadata.name=" + nodeName}, ""),
		Entry("every worker node by label", apiRequest{resource: "nodes", labelSelector: "!node-role.kubernetes.io/control-plane"},
			"does not select metadata.name="+nodeName),
		Entry("devices of another node", apiRequest{resource: "nicdevices", fieldSelector: "status.node=" + otherNodeName},
			"does not select status.node="+nodeName),
		Entry("own maintenance among other fields",
			apiRequest{resource: "nodemaintenances", fieldSelector: "spec.requestorID=x,spec.nodeName=" + nodeName}, ""),
		Entry("pods of every node", apiRequest{resource: "pods"}, "does not select spec.nodeName="+nodeName),
		Entry("ConfigMaps read via cache instead of APIReader", apiRequest{resource: "configmaps"},
			"unexpected resource without an explicit daemon watch rule"),
		Entry("DMSPlanParams read via cache instead of APIReader", apiRequest{resource: "dmsplanparams"},
			"unexpected resource without an explicit daemon watch rule"),
		Entry("allowed cluster config CRD without a selector", apiRequest{resource: "nicinterfacenametemplates"}, ""),
		Entry("unexpected resource with a label selector", apiRequest{resource: "leases", labelSelector: "app=agent"},
			"unexpected resource without an explicit daemon watch rule"),
	)

	DescribeTable("listOrWatch",
		func(method, url string, want apiRequest, wantOK bool) {
			req, err := http.NewRequest(method, url, nil)
			Expect(err).NotTo(HaveOccurred())
			got, ok := listOrWatch(req)
			Expect(ok).To(Equal(wantOK))
			Expect(got).To(Equal(want))
		},
		Entry("cluster list", http.MethodGet, "https://host/api/v1/nodes?fieldSelector=metadata.name%3D"+nodeName,
			apiRequest{verb: "list", resource: "nodes", fieldSelector: "metadata.name=" + nodeName}, true),
		Entry("namespaced list", http.MethodGet,
			"https://host/apis/maintenance.nvidia.com/v1alpha1/namespaces/ns/nodemaintenances?labelSelector=a%3Db",
			apiRequest{verb: "list", resource: "nodemaintenances", namespace: "ns", labelSelector: "a=b"}, true),
		Entry("watch", http.MethodGet, "https://host/apis/configuration.net.nvidia.com/v1alpha1/nicdevices?watch=true",
			apiRequest{verb: "watch", resource: "nicdevices"}, true),
		Entry("single object", http.MethodGet, "https://host/api/v1/nodes/"+nodeName, apiRequest{}, false),
		Entry("status subresource", http.MethodGet,
			"https://host/apis/configuration.net.nvidia.com/v1alpha1/namespaces/ns/nicdevices/dev/status", apiRequest{}, false),
		Entry("create", http.MethodPost, "https://host/api/v1/namespaces/ns/events", apiRequest{}, false),
		Entry("discovery", http.MethodGet, "https://host/apis/configuration.net.nvidia.com/v1alpha1", apiRequest{}, false),
	)
})
