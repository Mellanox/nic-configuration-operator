// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package devicediscovery

import (
	"errors"
	"net"

	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vishvananda/netlink"
)

var _ = Describe("Link state", func() {
	linkWithFlags := func(flags net.Flags) func(string) (netlink.Link, error) {
		return func(name string) (netlink.Link, error) {
			return &netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: name, Flags: flags}}, nil
		}
	}

	DescribeTable("maps interface flags to a link state",
		func(flags net.Flags, expected string) {
			Expect(linkStateFromFlags(flags)).To(Equal(expected))
			Expect(getLinkState(linkWithFlags(flags), "eth0")).To(Equal(expected))
		},
		Entry("admin up with carrier", net.FlagUp|net.FlagRunning, consts.LinkStateUp),
		Entry("admin up without carrier", net.FlagUp, consts.LinkStateNoCarrier),
		Entry("admin down", net.Flags(0), consts.LinkStateDown),
		Entry("admin down with stale running flag", net.FlagRunning, consts.LinkStateDown),
	)

	It("returns an empty state without a lookup for an empty interface name", func() {
		lookup := func(string) (netlink.Link, error) {
			Fail("lookup must not be called for an empty interface name")
			return nil, nil
		}
		Expect(getLinkState(lookup, "")).To(BeEmpty())
	})

	It("returns an empty state when the interface lookup fails", func() {
		var looked string
		lookup := func(name string) (netlink.Link, error) {
			looked = name
			return nil, errors.New("link not found")
		}
		Expect(getLinkState(lookup, "eth9")).To(BeEmpty())
		Expect(looked).To(Equal("eth9"))
	})
})
