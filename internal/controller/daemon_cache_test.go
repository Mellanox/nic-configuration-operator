/*
2026 NVIDIA CORPORATION & AFFILIATES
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
	"errors"
	"sync"
	"time"

	maintenanceoperator "github.com/Mellanox/maintenance-operator/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	deviceDiscoveryMocks "github.com/Mellanox/nic-configuration-operator/pkg/devicediscovery/mocks"
	hostMocks "github.com/Mellanox/nic-configuration-operator/pkg/host/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/maintenance"
)

const (
	otherNodeName      = "other-node"
	otherRequestorID   = "nvidia.doca-driver-upgrade"
	testProbeNamespace = "ns"
)

func createNodeScopedManager(namespace string) manager.Manager {
	return createNodeScopedManagerWithOptions(namespace, true, true)
}

func createNodeScopedManagerWithOptions(namespace string, scopeNicDevices, scopeNodeMaintenances bool) manager.Manager {
	cacheSelectors := map[client.Object]cache.ByObject{}
	AddNodeScopedCacheObjects(cacheSelectors, namespace, nodeName, scopeNicDevices, scopeNodeMaintenances)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     scheme.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		Cache:      cache.Options{ByObject: cacheSelectors},
	})
	Expect(err).NotTo(HaveOccurred())

	err = mgr.GetCache().IndexField(context.Background(), &v1alpha1.NicDevice{}, "status.node", func(o client.Object) []string {
		return []string{o.(*v1alpha1.NicDevice).Status.Node}
	})
	Expect(err).NotTo(HaveOccurred())

	return mgr
}

func createNicDeviceOnNode(ctx context.Context, c client.Client, namespace, name, node string) {
	device := &v1alpha1.NicDevice{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	Expect(c.Create(ctx, device)).To(Succeed())
	device.Status = v1alpha1.NicDeviceStatus{
		Node:  node,
		Type:  "connectx7",
		Ports: []v1alpha1.NicDevicePortSpec{{PCI: "0000:3b:00.0"}},
	}
	Expect(c.Status().Update(ctx, device)).To(Succeed())
}

func createNodeMaintenance(ctx context.Context, c client.Client, namespace, name, node, requestorID string) *maintenanceoperator.NodeMaintenance {
	nm := &maintenanceoperator.NodeMaintenance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: maintenanceoperator.NodeMaintenanceSpec{
			NodeName:    node,
			RequestorID: requestorID,
		},
	}
	Expect(c.Create(ctx, nm)).To(Succeed())
	return nm
}

var _ = Describe("NicDeviceNodeSelectorSupported", func() {
	listErrorClient := func(listErr error) client.Client {
		return fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return listErr
			},
		}).Build()
	}

	It("should report unsupported when the API server rejects the field selector", func() {
		c := listErrorClient(apierrors.NewBadRequest("field label not supported: status.node"))
		supported, err := NicDeviceNodeSelectorSupported(context.Background(), c, testProbeNamespace, nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(supported).To(BeFalse())
	})

	It("should return other list errors", func() {
		listErr := errors.New("connection refused")
		c := listErrorClient(listErr)
		_, err := NicDeviceNodeSelectorSupported(context.Background(), c, testProbeNamespace, nodeName)
		Expect(err).To(MatchError(listErr))
	})
})

var _ = Describe("NodeMaintenanceSelectorSupported", func() {
	It("should report supported when the API server accepts the field selector", func() {
		var captured client.ListOptions
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, opts ...client.ListOption) error {
				captured.ApplyOptions(opts)
				return nil
			},
		}).Build()

		supported, err := NodeMaintenanceSelectorSupported(context.Background(), c, testProbeNamespace, nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(supported).To(BeTrue())
		Expect(captured.Namespace).To(Equal(testProbeNamespace))
		Expect(captured.Limit).To(Equal(int64(1)))
		Expect(captured.FieldSelector).NotTo(BeNil())
		Expect(captured.FieldSelector.Matches(fields.Set{
			"spec.nodeName":    nodeName,
			"spec.requestorID": consts.MaintenanceRequestor,
		})).To(BeTrue())
		Expect(captured.FieldSelector.Matches(fields.Set{
			"spec.nodeName":    otherNodeName,
			"spec.requestorID": consts.MaintenanceRequestor,
		})).To(BeFalse())
		Expect(captured.FieldSelector.Matches(fields.Set{
			"spec.nodeName":    nodeName,
			"spec.requestorID": otherRequestorID,
		})).To(BeFalse())
	})

	It("should report unsupported when the API server rejects the field selector", func() {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return apierrors.NewBadRequest("field label not supported: spec.nodeName")
			},
		}).Build()

		supported, err := NodeMaintenanceSelectorSupported(context.Background(), c, testProbeNamespace, nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(supported).To(BeFalse())
	})

	It("should return other list errors", func() {
		listErr := errors.New("connection refused")
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return listErr
			},
		}).Build()

		supported, err := NodeMaintenanceSelectorSupported(context.Background(), c, testProbeNamespace, nodeName)
		Expect(err).To(MatchError(listErr))
		Expect(supported).To(BeFalse())
	})
})

var _ = Describe("AddNodeScopedCacheObjects", func() {
	It("should restrict NodeMaintenance to namespace and node/requestor fields when supported", func() {
		cacheSelectors := map[client.Object]cache.ByObject{}
		AddNodeScopedCacheObjects(cacheSelectors, testProbeNamespace, nodeName, true, true)

		var nmCfg cache.ByObject
		var found bool
		for obj, cfg := range cacheSelectors {
			if _, ok := obj.(*maintenanceoperator.NodeMaintenance); ok {
				nmCfg = cfg
				found = true
			}
		}
		Expect(found).To(BeTrue())
		Expect(nmCfg.Namespaces).To(HaveKey(testProbeNamespace))
		Expect(nmCfg.Namespaces).To(HaveLen(1))
		Expect(nmCfg.Field).NotTo(BeNil())
		Expect(nmCfg.Field.Matches(fields.Set{
			"spec.nodeName":    nodeName,
			"spec.requestorID": consts.MaintenanceRequestor,
		})).To(BeTrue())
		Expect(nmCfg.Field.Matches(fields.Set{
			"spec.nodeName":    otherNodeName,
			"spec.requestorID": consts.MaintenanceRequestor,
		})).To(BeFalse())
		Expect(nmCfg.Field.Matches(fields.Set{
			"spec.nodeName":    nodeName,
			"spec.requestorID": otherRequestorID,
		})).To(BeFalse())
	})

	It("should still restrict NodeMaintenance to namespace when field selectors are unsupported", func() {
		cacheSelectors := map[client.Object]cache.ByObject{}
		AddNodeScopedCacheObjects(cacheSelectors, testProbeNamespace, nodeName, true, false)

		var nmCfg cache.ByObject
		var found bool
		for obj, cfg := range cacheSelectors {
			if _, ok := obj.(*maintenanceoperator.NodeMaintenance); ok {
				nmCfg = cfg
				found = true
			}
		}
		Expect(found).To(BeTrue())
		Expect(nmCfg.Namespaces).To(HaveKey(testProbeNamespace))
		Expect(nmCfg.Namespaces).To(HaveLen(1))
		Expect(nmCfg.Field).To(BeNil())
	})
})

var _ = Describe("Node-scoped daemon cache", func() {
	var (
		mgr           manager.Manager
		k8sClient     client.Client
		directClient  client.Client
		ctx           context.Context
		cancel        context.CancelFunc
		namespaceName string
		wg            sync.WaitGroup
		timeout       = time.Second * 10
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.TODO())
		var err error
		directClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		namespaceName = createNodeAndRandomNamespace(ctx, directClient)
		Expect(directClient.Create(ctx, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: otherNodeName}})).To(Succeed())

		mgr = createNodeScopedManager(namespaceName)
		k8sClient = mgr.GetClient()
	})

	AfterEach(func() {
		Expect(directClient.DeleteAllOf(ctx, &maintenanceoperator.NodeMaintenance{}, client.InNamespace(namespaceName))).To(Succeed())
		Expect(directClient.DeleteAllOf(ctx, &v1alpha1.NicDevice{}, client.InNamespace(namespaceName))).To(Succeed())
		Expect(directClient.Delete(ctx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName}})).To(Succeed())
		Expect(directClient.DeleteAllOf(ctx, &v1.Node{})).To(Succeed())
		cancel()
		wg.Wait()
	})

	It("should be supported by the API server with the generated NicDevice CRD", func() {
		supported, err := NicDeviceNodeSelectorSupported(ctx, mgr.GetAPIReader(), namespaceName, nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(supported).To(BeTrue())
	})

	It("should be supported by the API server with the NodeMaintenance CRD", func() {
		supported, err := NodeMaintenanceSelectorSupported(ctx, mgr.GetAPIReader(), namespaceName, nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(supported).To(BeTrue())
	})

	It("should cache only this node's NicDevices and Node object", func() {
		createNicDeviceOnNode(ctx, k8sClient, namespaceName, "local-device", nodeName)
		createNicDeviceOnNode(ctx, k8sClient, namespaceName, "remote-device", otherNodeName)

		startManager(mgr, ctx, &wg)

		Eventually(func(g Gomega) {
			devices := &v1alpha1.NicDeviceList{}
			g.Expect(k8sClient.List(ctx, devices, client.InNamespace(namespaceName))).To(Succeed())
			g.Expect(devices.Items).To(HaveLen(1))
			g.Expect(devices.Items[0].Name).To(Equal("local-device"))
		}).WithTimeout(timeout).Should(Succeed())

		nodes := &v1.NodeList{}
		Expect(k8sClient.List(ctx, nodes)).To(Succeed())
		Expect(nodes.Items).To(HaveLen(1))
		Expect(nodes.Items[0].Name).To(Equal(nodeName))

		allDevices := &v1alpha1.NicDeviceList{}
		Expect(mgr.GetAPIReader().List(ctx, allDevices, client.InNamespace(namespaceName))).To(Succeed())
		Expect(allDevices.Items).To(HaveLen(2))
	})

	It("should cache only this node and requestor's NodeMaintenance in the operator namespace", func() {
		otherNamespaceName := "other-maintenance-ns-" + rand.String(6)
		Expect(directClient.Create(ctx, &v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: otherNamespaceName},
		})).To(Succeed())
		DeferCleanup(func() {
			cleanupCtx := context.Background()
			Expect(directClient.DeleteAllOf(cleanupCtx, &maintenanceoperator.NodeMaintenance{}, client.InNamespace(otherNamespaceName))).To(Succeed())
			Expect(directClient.Delete(cleanupCtx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: otherNamespaceName}})).To(Succeed())
		})

		localNM := createNodeMaintenance(ctx, directClient, namespaceName, "local-maintenance", nodeName, consts.MaintenanceRequestor)
		createNodeMaintenance(ctx, directClient, namespaceName, "remote-node-maintenance", otherNodeName, consts.MaintenanceRequestor)
		createNodeMaintenance(ctx, directClient, namespaceName, "other-requestor-maintenance", nodeName, otherRequestorID)
		createNodeMaintenance(ctx, directClient, otherNamespaceName, "other-ns-maintenance", nodeName, consts.MaintenanceRequestor)

		startManager(mgr, ctx, &wg)

		Eventually(func(g Gomega) {
			cachedInNs := &maintenanceoperator.NodeMaintenanceList{}
			g.Expect(k8sClient.List(ctx, cachedInNs, client.InNamespace(namespaceName))).To(Succeed())
			g.Expect(cachedInNs.Items).To(HaveLen(1))
			g.Expect(cachedInNs.Items[0].Name).To(Equal("local-maintenance"))
		}).WithTimeout(timeout).Should(Succeed())

		Consistently(func(g Gomega) {
			cachedAll := &maintenanceoperator.NodeMaintenanceList{}
			g.Expect(k8sClient.List(ctx, cachedAll)).To(Succeed())
			g.Expect(cachedAll.Items).To(HaveLen(1))
			g.Expect(cachedAll.Items[0].Name).To(Equal("local-maintenance"))
		}).WithTimeout(250 * time.Millisecond).WithPolling(50 * time.Millisecond).Should(Succeed())

		Expect(k8sClient.List(ctx, &maintenanceoperator.NodeMaintenanceList{}, client.InNamespace(otherNamespaceName))).NotTo(Succeed())

		allInNs := &maintenanceoperator.NodeMaintenanceList{}
		Expect(mgr.GetAPIReader().List(ctx, allInNs, client.InNamespace(namespaceName))).To(Succeed())
		Expect(allInNs.Items).To(HaveLen(3))

		allInOtherNs := &maintenanceoperator.NodeMaintenanceList{}
		Expect(mgr.GetAPIReader().List(ctx, allInOtherNs, client.InNamespace(otherNamespaceName))).To(Succeed())
		Expect(allInOtherNs.Items).To(HaveLen(1))

		// Verify MaintenanceManager operates end-to-end against the scoped cache without IndexField.
		maintMgr := maintenance.New(k8sClient, &hostMocks.HostUtils{}, nodeName, namespaceName)
		allowed, err := maintMgr.MaintenanceAllowed(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(allowed).To(BeFalse())

		meta.SetStatusCondition(&localNM.Status.Conditions, metav1.Condition{
			Type:               maintenanceoperator.ConditionTypeReady,
			Status:             metav1.ConditionTrue,
			Reason:             maintenanceoperator.ConditionReasonReady,
			Message:            "Node maintenance ready",
			LastTransitionTime: metav1.Now(),
		})
		Expect(directClient.Status().Update(ctx, localNM)).To(Succeed())

		Eventually(func(g Gomega) {
			ready, checkErr := maintMgr.MaintenanceAllowed(ctx)
			g.Expect(checkErr).NotTo(HaveOccurred())
			g.Expect(ready).To(BeTrue())
		}).WithTimeout(timeout).Should(Succeed())

		Expect(maintMgr.ReleaseMaintenance(ctx)).To(Succeed())
		Eventually(func(g Gomega) {
			cachedInNs := &maintenanceoperator.NodeMaintenanceList{}
			g.Expect(k8sClient.List(ctx, cachedInNs, client.InNamespace(namespaceName))).To(Succeed())
			g.Expect(cachedInNs.Items).To(BeEmpty())
		}).WithTimeout(timeout).Should(Succeed())
	})

	It("should restrict NodeMaintenance cache to the operator namespace on fallback without field selectors", func() {
		otherNamespaceName := "other-fallback-ns-" + rand.String(6)
		Expect(directClient.Create(ctx, &v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: otherNamespaceName},
		})).To(Succeed())
		DeferCleanup(func() {
			cleanupCtx := context.Background()
			Expect(directClient.DeleteAllOf(cleanupCtx, &maintenanceoperator.NodeMaintenance{}, client.InNamespace(otherNamespaceName))).To(Succeed())
			Expect(directClient.Delete(cleanupCtx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: otherNamespaceName}})).To(Succeed())
		})

		createNodeMaintenance(ctx, directClient, namespaceName, "local-maintenance", nodeName, consts.MaintenanceRequestor)
		createNodeMaintenance(ctx, directClient, namespaceName, "remote-node-maintenance", otherNodeName, consts.MaintenanceRequestor)
		createNodeMaintenance(ctx, directClient, otherNamespaceName, "other-ns-maintenance", nodeName, consts.MaintenanceRequestor)

		fallbackCtx, fallbackCancel := context.WithCancel(ctx)
		var fallbackWg sync.WaitGroup
		DeferCleanup(func() {
			fallbackCancel()
			fallbackWg.Wait()
		})

		fallbackMgr := createNodeScopedManagerWithOptions(namespaceName, true, false)
		startManager(fallbackMgr, fallbackCtx, &fallbackWg)

		Eventually(func(g Gomega) {
			cachedAll := &maintenanceoperator.NodeMaintenanceList{}
			g.Expect(fallbackMgr.GetClient().List(fallbackCtx, cachedAll)).To(Succeed())
			g.Expect(cachedAll.Items).To(HaveLen(2))
		}).WithTimeout(timeout).Should(Succeed())

		Expect(fallbackMgr.GetClient().List(fallbackCtx, &maintenanceoperator.NodeMaintenanceList{}, client.InNamespace(otherNamespaceName))).NotTo(Succeed())
	})

	It("should let device discovery adopt a NicDevice whose status.node was never set", func() {
		deviceDiscovery := &deviceDiscoveryMocks.DeviceDiscovery{}
		hostUtils := &hostMocks.HostUtils{}
		discoveryController := NewDeviceDiscoveryController(
			k8sClient, mgr.GetAPIReader(), deviceDiscovery, hostUtils, nodeName, namespaceName)
		Expect(mgr.Add(discoveryController)).To(Succeed())

		pciDevKey := "0000:3b:00"
		deviceType := "connectx7"
		deviceName := discoveryController.getCRName(deviceType, pciDevKey)
		Expect(k8sClient.Create(ctx, &v1alpha1.NicDevice{
			ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespaceName},
		})).To(Succeed())

		deviceDiscovery.On("DiscoverNicDevices").Return(map[string]v1alpha1.NicDevice{
			pciDevKey: {
				Status: v1alpha1.NicDeviceStatus{
					SerialNumber: "orphan-serial",
					Type:         deviceType,
					Ports:        []v1alpha1.NicDevicePortSpec{{PCI: "0000:3b:00.0"}},
				},
			},
		}, nil)
		hostUtils.On("DiscoverOfedVersion").Return("00.00-0.0.0", nil)

		startManager(mgr, ctx, &wg)

		Eventually(func(g Gomega) {
			device := &v1alpha1.NicDevice{}
			g.Expect(mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: deviceName, Namespace: namespaceName}, device)).To(Succeed())
			g.Expect(device.Status.Node).To(Equal(nodeName))
			g.Expect(device.Status.SerialNumber).To(Equal("orphan-serial"))
		}).WithTimeout(timeout).Should(Succeed())
	})
})
