// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package devicediscovery

import (
	"net"

	"github.com/vishvananda/netlink"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
)

// getLinkState returns the carrier state (up, no-carrier, down) of the network interface,
// or an empty string if the interface is unknown or cannot be looked up.
// The lookup runs in the caller's network namespace, so the daemon must use the host network
// to see the host's interfaces.
func getLinkState(lookup func(name string) (netlink.Link, error), interfaceName string) string {
	if interfaceName == "" {
		return ""
	}

	link, err := lookup(interfaceName)
	if err != nil {
		log.Log.Error(err, "getLinkState(): failed to get link state", "interface", interfaceName)
		return ""
	}

	return linkStateFromFlags(link.Attrs().Flags)
}

// linkStateFromFlags maps interface flags to a link state: down when the interface is
// administratively down, no-carrier when it is up without carrier, up otherwise.
func linkStateFromFlags(flags net.Flags) string {
	switch {
	case flags&net.FlagUp == 0:
		return consts.LinkStateDown
	case flags&net.FlagRunning == 0:
		return consts.LinkStateNoCarrier
	default:
		return consts.LinkStateUp
	}
}
