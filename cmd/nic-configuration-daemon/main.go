// Copyright 2025 NVIDIA CORPORATION & AFFILIATES
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"

	maintenanceoperator "github.com/Mellanox/maintenance-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	dmsconfiguration "github.com/Mellanox/dms-lib/pkg/configuration"
	"github.com/Mellanox/dms-lib/pkg/device"
	libfirmware "github.com/Mellanox/dms-lib/pkg/firmware"
	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/internal/controller"
	"github.com/Mellanox/nic-configuration-operator/pkg/configuration"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	"github.com/Mellanox/nic-configuration-operator/pkg/devicediscovery"
	"github.com/Mellanox/nic-configuration-operator/pkg/firmware"
	"github.com/Mellanox/nic-configuration-operator/pkg/firmwareimage"
	"github.com/Mellanox/nic-configuration-operator/pkg/helper"
	"github.com/Mellanox/nic-configuration-operator/pkg/host"
	"github.com/Mellanox/nic-configuration-operator/pkg/maintenance"
	"github.com/Mellanox/nic-configuration-operator/pkg/ncolog"
	"github.com/Mellanox/nic-configuration-operator/pkg/nvconfig"
	"github.com/Mellanox/nic-configuration-operator/pkg/udev"
)

var (
	scheme = runtime.NewScheme()
)

const selectorProbeTimeout = 30 * time.Second

const mlxconfigUsePCIAddressEnv = "MLXCONFIG_USE_PCI_ADDRESS"

func nvConfigOptionsFromEnv() (nvconfig.Options, error) {
	value, found := os.LookupEnv(mlxconfigUsePCIAddressEnv)
	if !found {
		return nvconfig.Options{}, nil
	}
	usePCIAddress, err := strconv.ParseBool(value)
	if err != nil {
		return nvconfig.Options{}, fmt.Errorf("%s must be a boolean: %w", mlxconfigUsePCIAddressEnv, err)
	}
	return nvconfig.Options{UsePCIAddress: usePCIAddress}, nil
}

func main() {
	ncolog.BindFlags(flag.CommandLine)
	flag.Parse()
	ncolog.InitLog()

	nvConfigOptions, err := nvConfigOptionsFromEnv()
	if err != nil {
		log.Log.Error(err, "invalid native mlxconfig configuration")
		os.Exit(1)
	}

	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(maintenanceoperator.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(dmsv1.AddToScheme(scheme))

	// Get the pod name and namespace from the environment variables
	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		log.Log.Error(nil, "NODE_NAME env var required but not set")
		os.Exit(1)
	}

	namespace := os.Getenv("NAMESPACE")
	if namespace == "" {
		log.Log.Error(nil, "NAMESPACE env var required but not set")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()
	restConfig := ctrl.GetConfigOrDie()

	scopeNicDevices, err := probeNicDeviceNodeSelector(ctx, restConfig, namespace, nodeName)
	if err != nil {
		log.Log.Error(err, "failed to probe NicDevice status.node field selector support")
		os.Exit(1)
	}
	if !scopeNicDevices {
		log.Log.Info("API server rejected a status.node field selector on NicDevices, "+
			"caching every NicDevice in the cluster. "+
			"Install the current NicDevice CRD, which declares .status.node as a selectable field, "+
			"to keep daemon memory independent of cluster size", "node", nodeName)
	}

	scopeNodeMaintenances, err := probeNodeMaintenanceSelector(ctx, restConfig, namespace, nodeName)
	if err != nil {
		log.Log.Error(err, "failed to probe NodeMaintenance field selector support")
		os.Exit(1)
	}
	if !scopeNodeMaintenances {
		log.Log.Info("API server rejected spec.nodeName/spec.requestorID field selectors on NodeMaintenances, "+
			"caching every NodeMaintenance in the operator namespace. "+
			"Install a current NodeMaintenance CRD, which declares .spec.nodeName and .spec.requestorID "+
			"as selectable fields, to keep daemon watch traffic independent of cluster size",
			"node", nodeName, "namespace", namespace)
	}

	byObject := controller.DaemonCacheByObject(namespace, nodeName, scopeNicDevices, scopeNodeMaintenances)

	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme: scheme,
		// Setting bind address to 0 disables the health probe / metrics server
		HealthProbeBindAddress: "0",
		Metrics:                metricsserver.Options{BindAddress: "0"},
		Cache:                  cache.Options{ByObject: byObject},
	})
	if err != nil {
		log.Log.Error(err, "unable to create manager")
		os.Exit(1)
	}

	logLevel := os.Getenv("LOG_LEVEL")
	if logLevel != "" {
		err = ncolog.SetLogLevel(logLevel)
		if err != nil {
			log.Log.Error(err, "failed to set log level")
			os.Exit(1)
		}
	}

	//nolint:staticcheck // Callers use record.EventRecorder. GetEventRecorder returns the newer events API.
	eventRecorder := mgr.GetEventRecorderFor("NicDeviceReconciler")

	hostUtils := host.NewHostUtils()
	nvConfigUtils := nvconfig.NewNVConfigUtilsWithOptions(nvConfigOptions)

	deviceDiscovery := devicediscovery.NewDeviceDiscovery(nodeName)

	firmwareBackend, err := libfirmware.NewManager(libfirmware.Options{})
	if err != nil {
		log.Log.Error(err, "initialize firmware library")
		os.Exit(1)
	}

	ccTerminationChan := make(chan string, 10)
	planConfiguration, err := dmsconfiguration.NewManager(dmsconfiguration.Options{
		NativeUsePCIAddress: nvConfigOptions.UsePCIAddress,
		CCTerminationChan:   ccTerminationChan,
	})
	if err != nil {
		log.Log.Error(err, "initialize DMS configuration library")
		os.Exit(1)
	}
	configurationManager := configuration.NewConfigurationManager(
		nvConfigUtils, planConfiguration, firmwareBackend)
	maintenanceManager := maintenance.New(mgr.GetClient(), hostUtils, nodeName, namespace)
	imageTransport, err := firmwareimage.NewTransport(firmwareimage.TransportOptions{
		AuthDir: os.Getenv("FIRMWARE_IMAGE_AUTH_DIR"),
	})
	if err != nil {
		log.Log.Error(err, "invalid firmware image transport configuration")
		os.Exit(1)
	}
	imageRoot := os.Getenv("FIRMWARE_IMAGE_CACHE_DIR")
	if imageRoot == "" {
		imageRoot = firmwareimage.RootDir
	}
	imageOptions, err := firmwareImageStoreOptions(os.Getenv("FIRMWARE_IMAGE_CACHE_SIZE"))
	if err != nil {
		log.Log.Error(err, "invalid firmware image cache size")
		os.Exit(1)
	}
	imageStore, err := firmwareimage.NewStore(imageRoot, imageTransport.Fetch, imageOptions)
	if err != nil {
		log.Log.Error(err, "unable to initialize firmware image cache")
		os.Exit(1)
	}
	if err := mgr.Add(manager.RunnableFunc(imageStore.Run)); err != nil {
		log.Log.Error(err, "unable to add firmware image acquisition runnable")
		os.Exit(1)
	}
	firmwareManager := firmware.NewFirmwareManagerWithImages(mgr.GetClient(), firmwareBackend, namespace, imageStore)

	if err := initNicFwMap(namespace); err != nil {
		log.Log.Error(err, "unable to init NicFwMap")
		os.Exit(1)
	}

	deviceDiscoveryController := controller.NewDeviceDiscoveryController(
		mgr.GetClient(), mgr.GetAPIReader(), deviceDiscovery, hostUtils, nodeName, namespace)
	if err = mgr.Add(deviceDiscoveryController); err != nil {
		log.Log.Error(err, "unable to add device discovery runnable")
		os.Exit(1)
	}

	udevManager := udev.NewUdevManager()

	nicDeviceReconciler := controller.NicDeviceReconciler{
		Client:            mgr.GetClient(),
		APIReader:         mgr.GetAPIReader(),
		PlanConfiguration: planConfiguration,
		DiscoverPlanDevices: func(ctx context.Context) (device.Inventory, error) {
			return device.Discover(ctx, device.Options{})
		},
		Scheme:                    mgr.GetScheme(),
		NodeName:                  nodeName,
		NamespaceName:             namespace,
		ConfigurationManager:      configurationManager,
		CheckRuntimePrerequisites: configuration.ValidateRuntimePrerequisites,
		MaintenanceManager:        maintenanceManager,
		FirmwareManager:           firmwareManager,
		FirmwareImages:            imageStore,
		EventRecorder:             eventRecorder,
		CCTerminationChan:         ccTerminationChan,
		HostUtils:                 hostUtils,
		UdevManager:               udevManager,
		ReadInterfaceNames:        device.ReadInterfaceNames,
	}
	err = nicDeviceReconciler.SetupWithManager(mgr, true)
	if err != nil {
		log.Log.Error(err, "unable to create controller", "controller", "NicDeviceReconciler")
		os.Exit(1)
	}

	nicInterfaceNameTemplateReconciler := &controller.NicInterfaceNameTemplateReconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		NodeName:      nodeName,
		EventRecorder: eventRecorder,
	}
	if err = nicInterfaceNameTemplateReconciler.SetupWithManager(mgr); err != nil {
		log.Log.Error(err, "unable to create controller", "controller", "NicInterfaceNameTemplateReconciler")
		os.Exit(1)
	}

	// Set the nic configuration wait label on the node to true until desired configuration is confirmed to be applied
	err = maintenanceManager.SetNodeWaitLabel(ctx, consts.LabelValueTrue)
	if err != nil {
		log.Log.Error(err, "failed to set the nic configuration wait label on the node to true")
		os.Exit(1)
	}

	err = mgr.GetCache().IndexField(ctx, &v1alpha1.NicDevice{}, "status.node", func(o client.Object) []string {
		return []string{o.(*v1alpha1.NicDevice).Status.Node}
	})
	if err != nil {
		log.Log.Error(err, "failed to index field for cache")
		os.Exit(1)
	}

	if err := mgr.Start(ctx); err != nil {
		log.Log.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func probeNicDeviceNodeSelector(
	ctx context.Context, restConfig *rest.Config, namespace, nodeName string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, selectorProbeTimeout)
	defer cancel()

	probeClient, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return false, err
	}
	return controller.NicDeviceNodeSelectorSupported(ctx, probeClient, namespace, nodeName)
}

func probeNodeMaintenanceSelector(
	ctx context.Context, restConfig *rest.Config, namespace, nodeName string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, selectorProbeTimeout)
	defer cancel()

	probeClient, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return false, err
	}
	return controller.NodeMaintenanceSelectorSupported(ctx, probeClient, namespace, nodeName)
}

func initNicFwMap(namespace string) error {
	kubeclient := kubernetes.NewForConfigOrDie(ctrl.GetConfigOrDie())
	if err := helper.InitNicFwMapFromConfigMap(kubeclient, namespace); err != nil {
		return err
	}

	return nil
}

// firmwareImageStoreOptions keeps the process budget consistent with the rendered
// emptyDir limit. Quantity.Value follows Kubernetes' rounding to whole bytes.
func firmwareImageStoreOptions(size string) (firmwareimage.StoreOptions, error) {
	options := firmwareimage.DefaultStoreOptions()
	if size == "" {
		return options, nil
	}
	quantity, err := resource.ParseQuantity(size)
	if err != nil || quantity.Cmp(*resource.NewQuantity(2<<30, resource.BinarySI)) < 0 ||
		quantity.Cmp(*resource.NewQuantity(math.MaxInt64, resource.BinarySI)) > 0 {
		return options, fmt.Errorf("firmware image cache size must be a Kubernetes quantity from 2Gi through %d bytes",
			int64(math.MaxInt64))
	}
	options.MaxCacheBytes = quantity.Value()
	return options, nil
}
