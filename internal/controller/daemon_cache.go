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

	maintenanceoperator "github.com/Mellanox/maintenance-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
)

const (
	nodeMaintenanceNodeNameField    = "spec.nodeName"
	nodeMaintenanceRequestorIDField = "spec.requestorID"
)

// NicDeviceNodeSelectorSupported reports whether the API server accepts a status.node field
// selector on NicDevices. It is false when the installed NicDevice CRD does not declare
// .status.node in selectableFields, or the API server does not support CRD selectable fields.
func NicDeviceNodeSelectorSupported(ctx context.Context, reader client.Reader, namespace, nodeName string) (bool, error) {
	err := reader.List(ctx, &v1alpha1.NicDeviceList{},
		client.InNamespace(namespace),
		client.MatchingFields{"status.node": nodeName},
		client.Limit(1))
	if err == nil {
		return true, nil
	}
	if apierrors.IsBadRequest(err) {
		return false, nil
	}
	return false, err
}

// NodeMaintenanceSelectorSupported reports whether the API server accepts spec.nodeName and
// spec.requestorID field selectors on NodeMaintenances. It is false when the installed
// NodeMaintenance CRD does not declare those paths in selectableFields, or the API server
// does not support CRD selectable fields.
func NodeMaintenanceSelectorSupported(ctx context.Context, reader client.Reader, namespace, nodeName string) (bool, error) {
	err := reader.List(ctx, &maintenanceoperator.NodeMaintenanceList{},
		client.InNamespace(namespace),
		client.MatchingFields{
			nodeMaintenanceNodeNameField:    nodeName,
			nodeMaintenanceRequestorIDField: consts.MaintenanceRequestor,
		},
		client.Limit(1))
	if err == nil {
		return true, nil
	}
	if apierrors.IsBadRequest(err) {
		return false, nil
	}
	return false, err
}

// AddNodeScopedCacheObjects limits the Node informer, the NicDevice informer when
// scopeNicDevices is true, and the NodeMaintenance informer to objects managed by this daemon.
// Without it every daemon caches cluster-wide objects, so per-pod memory and watch traffic grow
// with cluster size. A NicDevice enters the scoped cache only once its status.node is set, so a
// device that has not been assigned a node yet must be read through an uncached reader.
// NodeMaintenance objects are always restricted to namespace when non-empty, and further scoped
// to spec.nodeName and spec.requestorID when scopeNodeMaintenances is true.
func AddNodeScopedCacheObjects(
	byObject map[client.Object]cache.ByObject,
	namespace, nodeName string,
	scopeNicDevices, scopeNodeMaintenances bool,
) {
	byObject[&corev1.Node{}] = cache.ByObject{
		Field: fields.OneTermEqualSelector("metadata.name", nodeName),
	}
	if scopeNicDevices {
		byObject[&v1alpha1.NicDevice{}] = cache.ByObject{
			Field: fields.OneTermEqualSelector("status.node", nodeName),
		}
	}

	var nodeMaintenanceByObject cache.ByObject
	if namespace != "" {
		nodeMaintenanceByObject.Namespaces = map[string]cache.Config{
			namespace: {},
		}
	}
	if scopeNodeMaintenances {
		nodeMaintenanceByObject.Field = fields.SelectorFromSet(fields.Set{
			nodeMaintenanceNodeNameField:    nodeName,
			nodeMaintenanceRequestorIDField: consts.MaintenanceRequestor,
		})
	}
	if nodeMaintenanceByObject.Namespaces != nil || nodeMaintenanceByObject.Field != nil {
		byObject[&maintenanceoperator.NodeMaintenance{}] = nodeMaintenanceByObject
	}
}

// DaemonCacheByObject returns the informer cache options for nic-configuration-daemon.
func DaemonCacheByObject(
	namespace, nodeName string,
	scopeNicDevices, scopeNodeMaintenances bool,
) map[client.Object]cache.ByObject {
	byObject := make(map[client.Object]cache.ByObject)
	AddNodeScopedCacheObjects(byObject, namespace, nodeName, scopeNicDevices, scopeNodeMaintenances)
	return byObject
}
