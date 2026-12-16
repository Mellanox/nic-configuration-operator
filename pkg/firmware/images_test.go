// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package firmware

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	libdevice "github.com/Mellanox/dms-lib/pkg/device"
	libfirmware "github.com/Mellanox/dms-lib/pkg/firmware"
	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
	"github.com/Mellanox/nic-configuration-operator/pkg/firmware/mocks"
	"github.com/Mellanox/nic-configuration-operator/pkg/firmwareimage"
	"github.com/Mellanox/nic-configuration-operator/pkg/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
)

type testImageResolver struct {
	root string
	mu   sync.Mutex
	pins map[string]int
}

func (r *testImageResolver) Acquire(ref string) (string, func(), error) {
	key, err := firmwareimage.ImageKey(ref)
	if err != nil {
		return "", nil, err
	}
	name := filepath.Join(r.root, key, firmwareimage.PayloadName)
	info, err := os.Lstat(name)
	if os.IsNotExist(err) {
		return "", nil, firmwareimage.ErrPending
	}
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", nil, fmt.Errorf("payload must be a regular file")
	}
	r.mu.Lock()
	r.pins[ref]++
	r.mu.Unlock()
	var once sync.Once
	return name, func() { once.Do(func() { r.mu.Lock(); defer r.mu.Unlock(); r.pins[ref]-- }) }, nil
}

var _ = Describe("container firmware resolution", func() {
	const psid = "mt_0000001"
	const version = "28.44.1036"
	const pci = "0000:3b:00.0"
	var (
		backend                 *firmwareBackendStub
		metadata                *mock.Mock
		manager                 firmwareManager
		utils                   *mocks.FirmwareUtils
		device                  *v1alpha1.NicDevice
		firstImage, secondImage string
		resolver                *testImageResolver
	)
	BeforeEach(func() {
		firstImage = "registry.example/fw:cx7-mt_0000001@sha256:" + strings.Repeat("a", 64)
		secondImage = "registry.example/fw:cx8-mt_0000002@sha256:" + strings.Repeat("b", 64)
		utils = &mocks.FirmwareUtils{}
		metadata = &mock.Mock{}
		backend = &firmwareBackendStub{
			binary: func(_ context.Context, name string) (libfirmware.BinaryInfo, error) {
				args := metadata.MethodCalled("InspectBinary", name)
				return libfirmware.BinaryInfo{Version: args.String(0), PSID: args.String(1)}, args.Error(2)
			},
			versions: func(_ context.Context, observed libdevice.Device) (libfirmware.Versions, error) {
				Expect(observed.Ports[0].PCI).To(Equal(pci))
				return libfirmware.Versions{Burned: "older", Running: "older"}, nil
			},
		}
		resolver = &testImageResolver{root: GinkgoT().TempDir(), pins: map[string]int{}}
		manager = firmwareManager{client: nil, backend: backend, utils: utils, cacheRootDir: "", namespace: "", tmpDir: "", images: resolver}
		device = &v1alpha1.NicDevice{
			Spec:   v1alpha1.NicDeviceSpec{Firmware: &v1alpha1.FirmwareTemplateSpec{NicFirmwareSourceRef: "", FirmwareImages: []string{firstImage}, UpdatePolicy: consts.FirmwareUpdatePolicyValidate}},
			Status: v1alpha1.NicDeviceStatus{PSID: psid, Type: "1021", Ports: []v1alpha1.NicDevicePortSpec{{PCI: pci}}},
		}
	})
	AfterEach(func() {
		utils.AssertExpectations(GinkgoT())
		metadata.AssertExpectations(GinkgoT())
		for _, pins := range resolver.pins {
			Expect(pins).To(BeZero(), "image acquisition must be released on every path")
		}
	})
	publish := func(image string) string {
		key, err := firmwareimage.ImageKey(image)
		Expect(err).NotTo(HaveOccurred())
		name := filepath.Join(resolver.root, key, firmwareimage.PayloadName)
		Expect(os.MkdirAll(filepath.Dir(name), 0755)).To(Succeed())
		Expect(os.WriteFile(name, []byte("test firmware"), 0444)).To(Succeed())
		return name
	}
	It("uses actual file metadata and performs validation without firmware writes", func() {
		name := publish(firstImage)
		metadata.On("InspectBinary", name).Return(version, psid, nil).Once()
		utils.On("VerifyImageBootable", name).Return(nil).Once()
		actual, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).NotTo(HaveOccurred())
		Expect(actual).To(Equal(version))

	})
	It("selects one image by PSID without using its tag", func() {
		device.Spec.Firmware.FirmwareImages = []string{firstImage, secondImage}
		first := publish(firstImage)
		second := publish(secondImage)
		metadata.On("InspectBinary", first).Return("other-version", "other-psid", nil).Once()
		metadata.On("InspectBinary", second).Return(version, psid, nil).Once()
		utils.On("VerifyImageBootable", second).Return(nil).Once()
		actual, name, release, err := manager.resolveFirmwareImage(context.Background(), device)
		Expect(err).NotTo(HaveOccurred())
		Expect(actual).To(Equal(version))
		Expect(name).To(Equal(second))
		Expect(resolver.pins[secondImage]).To(Equal(1))
		release()
	})
	It("accepts PSID case variants through validation and the existing install checks", func() {
		device.Status.PSID = strings.ToUpper(psid)
		name := publish(firstImage)
		metadata.On("InspectBinary", name).Return(version, psid, nil).Times(2)
		utils.On("VerifyImageBootable", name).Return(nil).Times(2)
		actual, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).NotTo(HaveOccurred())
		Expect(actual).To(Equal(version))
		backend.install = func(_ context.Context, observed libdevice.Device, options libfirmware.InstallOptions) error {
			Expect(observed.PSID).To(Equal(psid))
			Expect(options).To(Equal(libfirmware.InstallOptions{Path: name, Version: version}))
			return nil
		}
		_, err = manager.InstallFirmware(context.Background(), device, &types.FirmwareInstallOptions{
			Version: version, FwFilePath: "", SkipReset: true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Status.PSID).To(Equal(strings.ToUpper(psid)))
	})
	It("waits for an unpublished image without inspecting hardware", func() {
		_, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(types.IsFirmwareSourceNotReadyError(err)).To(BeTrue())
		Expect(utils.Calls).To(BeEmpty())
	})
	It("rejects duplicate PSIDs even when both images declare the same version", func() {
		device.Spec.Firmware.FirmwareImages = []string{firstImage, secondImage}
		metadata.On("InspectBinary", publish(firstImage)).Return(version, psid, nil).Once()
		metadata.On("InspectBinary", publish(secondImage)).Return(version, strings.ToUpper(psid), nil).Once()
		_, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).To(MatchError(ContainSubstring("same PSID")))
	})
	It("rejects a payload with no matching PSID", func() {
		metadata.On("InspectBinary", publish(firstImage)).Return(version, "wrong-psid", nil).Once()
		_, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).To(MatchError(ContainSubstring("no binary for device PSID")))
	})
	It("rejects malformed metadata and unbootable binaries", func() {
		name := publish(firstImage)
		metadata.On("InspectBinary", name).Return(version, psid, nil).Once()
		utils.On("VerifyImageBootable", name).Return(errors.New("invalid image")).Once()
		_, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).To(MatchError(ContainSubstring("invalid image")))
	})
	It("rejects a symlink payload", func() {
		name := publish(firstImage)
		Expect(os.Remove(name)).To(Succeed())
		Expect(os.Symlink("/etc/passwd", name)).To(Succeed())
		_, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).To(MatchError(ContainSubstring("regular file")))
		Expect(utils.Calls).To(BeEmpty())
	})
	It("rejects mutable image references", func() {
		device.Spec.Firmware.FirmwareImages = []string{"registry.example/fw:latest"}
		_, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).To(HaveOccurred())
		Expect(utils.Calls).To(BeEmpty())
	})
	It("rejects mutually exclusive sources and BlueField container updates", func() {
		device.Spec.Firmware.NicFirmwareSourceRef = "legacy"
		_, err := manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).To(MatchError(ContainSubstring("mutually exclusive")))
		device.Spec.Firmware.NicFirmwareSourceRef = ""
		device.Status.Type = consts.BlueField3DeviceID
		_, err = manager.ValidateRequestedFirmwareSource(context.Background(), device)
		Expect(err).To(MatchError(ContainSubstring("BlueField")))
		Expect(utils.Calls).To(BeEmpty())
	})
	It("rejects a changed requested version before reading or writing the device", func() {
		name := publish(firstImage)
		metadata.On("InspectBinary", name).Return(version, psid, nil).Once()
		utils.On("VerifyImageBootable", name).Return(nil).Once()
		_, err := manager.InstallFirmware(context.Background(), device, &types.FirmwareInstallOptions{Version: "wrong-version", FwFilePath: "", SkipReset: true})
		Expect(err).To(MatchError(ContainSubstring("does not match requested version")))

	})
	It("installs the selected immutable payload through the existing burn flow", func() {
		name := publish(firstImage)
		metadata.On("InspectBinary", name).Return(version, psid, nil).Once()
		utils.On("VerifyImageBootable", name).Return(nil).Once()
		backend.install = func(_ context.Context, observed libdevice.Device, options libfirmware.InstallOptions) error {
			Expect(observed.Ports[0].PCI).To(Equal(pci))
			Expect(options).To(Equal(libfirmware.InstallOptions{Path: name, Version: version}))
			Expect(resolver.pins[firstImage]).To(Equal(1), "keep image alive while firmware tools reopen its path")
			return nil
		}
		_, err := manager.InstallFirmware(context.Background(), device, &types.FirmwareInstallOptions{Version: version, FwFilePath: "", SkipReset: true})
		Expect(err).NotTo(HaveOccurred())
	})
	It("propagates backend rejection and releases the selected payload", func() {
		name := publish(firstImage)
		metadata.On("InspectBinary", name).Return(version, psid, nil).Once()
		utils.On("VerifyImageBootable", name).Return(nil).Once()
		backend.install = func(_ context.Context, _ libdevice.Device, _ libfirmware.InstallOptions) error {
			Expect(resolver.pins[firstImage]).To(Equal(1))
			return errors.New("artifact rejected")
		}
		_, err := manager.InstallFirmware(context.Background(), device, &types.FirmwareInstallOptions{Version: version, SkipReset: true})
		Expect(err).To(MatchError("artifact rejected"))
	})
})

var _ = Describe("pinned firmware backend compatibility", func() {
	DescribeTable("preserves case-insensitive PSID checks without changing the device",
		func(fromImage, matches bool) {
			root := GinkgoT().TempDir()
			calls := filepath.Join(root, "burns")
			GinkgoT().Setenv("FIRMWARE_TEST_CALLS", calls)
			// These are the only executables visible to the real library backend.
			// Every firmware command runs a fixture, including the burn command.
			GinkgoT().Setenv("PATH", root)
			Expect(os.WriteFile(filepath.Join(root, "flint"), []byte(`#!/bin/sh
case "$*" in
  *" q") printf 'FW Version: 28.44.1036\nPSID: MT_0000001\n' ;;
  *" v") exit 0 ;;
  *" burn") printf '%s\n' "$*" >> "$FIRMWARE_TEST_CALLS" ;;
  *) exit 99 ;;
esac
`), 0700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, "mlxfwmanager"), []byte("#!/bin/sh\nprintf 'FW 1.0.0\\nFW (Running) 1.0.0\\n'\n"), 0700)).To(Succeed())
			backend, err := libfirmware.NewManager(libfirmware.Options{})
			Expect(err).NotTo(HaveOccurred())
			ref := "registry.example/fw@sha256:" + strings.Repeat("d", 64)
			resolver := &testImageResolver{root: root, pins: map[string]int{}}
			key, err := firmwareimage.ImageKey(ref)
			Expect(err).NotTo(HaveOccurred())
			payload := filepath.Join(root, key, firmwareimage.PayloadName)
			Expect(os.MkdirAll(filepath.Dir(payload), 0700)).To(Succeed())
			Expect(os.WriteFile(payload, []byte("fixture"), 0400)).To(Succeed())
			manager := NewFirmwareManagerWithImages(nil, backend, "", resolver)
			nic := &v1alpha1.NicDevice{Status: v1alpha1.NicDeviceStatus{
				PSID: "MT_0000001", Type: "1021", Ports: []v1alpha1.NicDevicePortSpec{{PCI: "0000:3b:00.0"}},
			}}
			if !matches {
				nic.Status.PSID = "MT_0000002"
			}
			options := &types.FirmwareInstallOptions{Version: "28.44.1036", FwFilePath: payload, SkipReset: true}
			if fromImage {
				nic.Spec.Firmware = &v1alpha1.FirmwareTemplateSpec{FirmwareImages: []string{ref}, UpdatePolicy: consts.FirmwareUpdatePolicyUpdate}
				options.FwFilePath = ""
			}
			before := nic.DeepCopy()
			_, err = manager.InstallFirmware(context.Background(), nic, options)
			if matches {
				Expect(err).NotTo(HaveOccurred())
				data, readErr := os.ReadFile(calls)
				Expect(readErr).NotTo(HaveOccurred())
				Expect(string(data)).To(ContainSubstring("--image " + payload + " --yes burn"))
			} else {
				Expect(err).To(HaveOccurred())
				_, statErr := os.Stat(calls)
				Expect(os.IsNotExist(statErr)).To(BeTrue(), "mismatched PSID must never reach burn")
			}
			Expect(nic).To(Equal(before))
			for _, pins := range resolver.pins {
				Expect(pins).To(BeZero())
			}
		},
		Entry("OCI accepts case variants", true, true),
		Entry("OCI rejects a different PSID", true, false),
		Entry("direct file accepts case variants", false, true),
		Entry("direct file rejects a different PSID", false, false),
	)
})
