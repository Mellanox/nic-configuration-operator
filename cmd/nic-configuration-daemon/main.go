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
	"maps"
	"os"
	"slices"
	"strconv"
	"time"

	maintenanceoperator "github.com/Mellanox/maintenance-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/internal/controller"
	"github.com/Mellanox/nic-configuration-operator/pkg/configuration"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	"github.com/Mellanox/nic-configuration-operator/pkg/devicediscovery"
	"github.com/Mellanox/nic-configuration-operator/pkg/dms"
	"github.com/Mellanox/nic-configuration-operator/pkg/firmware"
	"github.com/Mellanox/nic-configuration-operator/pkg/helper"
	"github.com/Mellanox/nic-configuration-operator/pkg/host"
	"github.com/Mellanox/nic-configuration-operator/pkg/maintenance"
	"github.com/Mellanox/nic-configuration-operator/pkg/ncolog"
	"github.com/Mellanox/nic-configuration-operator/pkg/nvconfig"
	"github.com/Mellanox/nic-configuration-operator/pkg/spectrumx"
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

	// Restrict the cached ConfigMap informer to objects carrying the doSPCX data label
	// (any value), so the daemon doesn't watch/cache every ConfigMap in the cluster. The
	// firmware-map ConfigMap is read via a raw client (helper.InitNicFwMapFromConfigMap), not
	// the cached client, so this narrowing is safe.
	dospcxDataReq, err := labels.NewRequirement(consts.DospcxDataLabel, selection.Exists, nil)
	if err != nil {
		log.Log.Error(err, "unable to build doSPCX data label selector")
		os.Exit(1)
	}

	// Get the pod name and namespace from the environment variables
	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		log.Log.Error(err, "NODE_NAME env var required but not set")
		os.Exit(1)
	}

	namespace := os.Getenv("NAMESPACE")
	if namespace == "" {
		log.Log.Error(err, "NAMESPACE env var required but not set")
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

	byObject := map[client.Object]cache.ByObject{
		&corev1.ConfigMap{}: {
			Label: labels.NewSelector().Add(*dospcxDataReq),
		},
	}
	controller.AddNodeScopedCacheObjects(byObject, namespace, nodeName, scopeNicDevices, scopeNodeMaintenances)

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

	// Before touching any NIC: mark the node CONFIGURING in this boot, so that node-local consumers
	// wait for this daemon instance to finish, not only for a previous one.
	if err := maintenance.WriteNicConfigurationState(maintenance.NicConfigurationStateConfiguring); err != nil {
		log.Log.Error(err, "failed to write the nic configuration state file")
		os.Exit(1)
	}

	deviceDiscovery := devicediscovery.NewDeviceDiscovery(nodeName, nvConfigUtils)

	// Initialize DMS server
	dmsServer := dms.NewDMSServer()

	// Start DMS server for all discovered devices
	devices, err := deviceDiscovery.DiscoverNicDevices()
	if err != nil {
		log.Log.Error(err, "failed to discover NIC devices")
		os.Exit(1)
	}

	if err := dmsServer.StartDMSServer(slices.Collect(maps.Values(devices))); err != nil {
		log.Log.Error(err, "failed to start DMS server")
		os.Exit(1)
	}

	// Ensure DMS server is stopped when the program exits
	defer func() {
		if err := dmsServer.StopDMSServer(); err != nil {
			log.Log.Error(err, "failed to stop DMS server")
		}
	}()

	spectrumXConfigManager := spectrumx.NewSpectrumXConfigManager()
	configurationManager := configuration.NewConfigurationManager(
		eventRecorder, dmsServer, nvConfigUtils, spectrumXConfigManager)
	maintenanceManager := maintenance.New(mgr.GetClient(), hostUtils, nodeName, namespace)
	firmwareManager := firmware.NewFirmwareManager(mgr.GetClient(), dmsServer, namespace)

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
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		NodeName:             nodeName,
		NamespaceName:        namespace,
		ConfigurationManager: configurationManager,
		MaintenanceManager:   maintenanceManager,
		FirmwareManager:      firmwareManager,
		EventRecorder:        eventRecorder,
		SpectrumXManager:     spectrumXConfigManager,
		HostUtils:            hostUtils,
		UdevManager:          udevManager,
		DeviceDiscoveryUtils: devicediscovery.NewDeviceDiscoveryUtils(),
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

	dospcxDataReconciler := &controller.DospcxDataReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		SpectrumXManager: spectrumXConfigManager,
	}
	if err = dospcxDataReconciler.SetupWithManager(mgr); err != nil {
		log.Log.Error(err, "unable to create controller", "controller", "DospcxDataReconciler")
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
