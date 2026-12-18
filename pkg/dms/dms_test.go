/*
2025 NVIDIA CORPORATION & AFFILIATES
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

package dms

import (
	"errors"
	"net"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/utils/exec"
	execTesting "k8s.io/utils/exec/testing"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/pkg/types"
)

// pgrepNotFound returns a FakeCommandAction that simulates pgrep finding no dmsd process
func pgrepNotFound() execTesting.FakeCommandAction {
	return func(cmd string, args ...string) exec.Cmd {
		return &execTesting.FakeCmd{
			OutputScript: []execTesting.FakeAction{
				func() ([]byte, []byte, error) {
					return nil, nil, errors.New("exit status 1")
				},
			},
		}
	}
}

var _ = Describe("DMSServer", func() {
	var (
		server       *dmsServer
		fakeExec     *execTesting.FakeExec
		testDevices  []v1alpha1.NicDevice
		testStatuses []v1alpha1.NicDeviceStatus
	)

	BeforeEach(func() {
		fakeExec = &execTesting.FakeExec{}
		server = &dmsServer{
			clients:       make(map[string]*dmsClient),
			serverPort:    basePort,
			execInterface: fakeExec,
		}

		testStatuses = []v1alpha1.NicDeviceStatus{
			{
				SerialNumber: "test-serial-1",
				Ports: []v1alpha1.NicDevicePortSpec{
					{
						PCI:              "0000:01:00.0",
						NetworkInterface: "enp1s0f0np0",
					},
				},
			},
			{
				SerialNumber: "test-serial-2",
				Ports: []v1alpha1.NicDevicePortSpec{
					{
						PCI:              "0000:02:00.0",
						NetworkInterface: "enp2s0f0np0",
					},
				},
			},
		}

		testDevices = []v1alpha1.NicDevice{
			{Status: testStatuses[0]},
			{Status: testStatuses[1]},
		}
	})

	Describe("StartDMSServer", func() {
		Context("when DMS server starts successfully", func() {
			var stopChan chan struct{}

			BeforeEach(func() {
				stopChan = make(chan struct{})

				cmdAction := func(cmd string, args ...string) exec.Cmd {
					// Verify it's calling the DMS server binary
					Expect(cmd).To(Equal(dmsServerPath))

					// Verify comma-separated PCI addresses in -target_pci arg
					for i, arg := range args {
						if arg == "-target_pci" {
							Expect(args[i+1]).To(Equal("0000:01:00.0,0000:02:00.0"))
						}
					}

					return &execTesting.FakeCmd{
						CombinedOutputScript: []execTesting.FakeAction{
							func() ([]byte, []byte, error) {
								<-stopChan
								return []byte("DMS server stopped"), nil, nil
							},
						},
					}
				}

				fakeExec.CommandScript = []execTesting.FakeCommandAction{pgrepNotFound(), cmdAction}
			})

			AfterEach(func() {
				close(stopChan)
			})

			It("should start a single DMS server and create clients for all devices", func() {
				err := server.StartDMSServer(testDevices)
				Expect(err).NotTo(HaveOccurred())

				// Verify clients were created for both devices, keyed by PCI device address.
				Expect(server.clients).To(HaveLen(2))
				Expect(server.clients).To(HaveKey("0000:01:00"))
				Expect(server.clients).To(HaveKey("0000:02:00"))

				// Verify server is running
				Expect(server.running.Load()).To(BeTrue())

				// Verify clients have correct target PCI
				Expect(server.clients["0000:01:00"].targetPCI).To(Equal("0000:01:00.0"))
				Expect(server.clients["0000:02:00"].targetPCI).To(Equal("0000:02:00.0"))
			})

			DescribeTable("propagates the configured PCI preference to all local clients",
				func(usePCIAddress bool) {
					server = NewDMSServerWithOptions(ServerOptions{UsePCIAddress: usePCIAddress}).(*dmsServer)
					server.execInterface = fakeExec
					for idx := range testDevices {
						testDevices[idx].Status.Ports[0].FwctlDevice = "/dev/fwctl/fwctl3"
					}
					Expect(server.StartDMSServer(testDevices)).To(Succeed())
					Expect(server.clients).To(HaveLen(2))
					for _, client := range server.clients {
						Expect(client.usePCIAddress).To(Equal(usePCIAddress))
						expected := "fwctl3"
						if usePCIAddress {
							expected = client.targetPCI
						}
						Expect(client.gnmiTarget(client.deviceSnapshot())).To(Equal(expected))
					}
				},
				Entry("explicit PCI", true),
				Entry("default fwctl preference", false),
			)

			It("should keep distinct clients for devices with empty VPD metadata", func() {
				for i := range testDevices {
					testDevices[i].Status.SerialNumber = ""
					testDevices[i].Status.PartNumber = ""
					testDevices[i].Status.ModelName = ""
				}
				Expect(server.StartDMSServer(testDevices)).To(Succeed())
				Expect(server.clients).To(HaveLen(2))
				first, err := server.GetDMSClientByPCIAddress("0000:01:00")
				Expect(err).NotTo(HaveOccurred())
				second, err := server.GetDMSClientByPCIAddress("0000:02:00")
				Expect(err).NotTo(HaveOccurred())
				Expect(first).NotTo(BeIdenticalTo(second))
				Expect(server.clients["0000:01:00"].targetPCI).To(Equal("0000:01:00.0"))
				Expect(server.clients["0000:02:00"].targetPCI).To(Equal("0000:02:00.0"))
			})

			It("should not start another server if already running", func() {
				err := server.StartDMSServer(testDevices)
				Expect(err).NotTo(HaveOccurred())

				// Try to start again — should be a no-op
				err = server.StartDMSServer(testDevices)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when DMS server fails to start", func() {
			BeforeEach(func() {
				cmdAction := func(cmd string, args ...string) exec.Cmd {
					return &execTesting.FakeCmd{
						CombinedOutputScript: []execTesting.FakeAction{
							func() ([]byte, []byte, error) {
								return nil, nil, errors.New("failed to start DMS server")
							},
						},
					}
				}

				fakeExec.CommandScript = []execTesting.FakeCommandAction{pgrepNotFound(), cmdAction}
			})

			It("should return an error", func() {
				err := server.StartDMSServer(testDevices)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to start DMS server"))
			})

			It("should not have a running server after failure", func() {
				err := server.StartDMSServer(testDevices)
				Expect(err).To(HaveOccurred())
				Expect(server.running.Load()).To(BeFalse())
			})
		})

		Context("when dmsd is already running on the host", func() {
			BeforeEach(func() {
				// pgrep returns success (exit code 0) when process is found
				pgrepAction := func(cmd string, args ...string) exec.Cmd {
					Expect(cmd).To(Equal("pgrep"))
					return &execTesting.FakeCmd{
						OutputScript: []execTesting.FakeAction{
							func() ([]byte, []byte, error) {
								return []byte("12345\n"), nil, nil
							},
						},
					}
				}

				fakeExec.CommandScript = []execTesting.FakeCommandAction{pgrepAction}
			})

			It("should return an error", func() {
				err := server.StartDMSServer(testDevices)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("dmsd process already running on host"))
			})
		})

		Context("when no devices are provided", func() {
			BeforeEach(func() {
				fakeExec.CommandScript = []execTesting.FakeCommandAction{pgrepNotFound()}
			})

			It("should return nil without starting a server", func() {
				err := server.StartDMSServer([]v1alpha1.NicDevice{})
				Expect(err).NotTo(HaveOccurred())
				Expect(server.running.Load()).To(BeFalse())
			})
		})

		Context("when port is already in use", func() {
			var listener net.Listener
			var stopChan chan struct{}

			BeforeEach(func() {
				stopChan = make(chan struct{})

				// Occupy the port that would be used
				var err error
				listener, err = net.Listen("tcp", "localhost:9339")
				Expect(err).NotTo(HaveOccurred())

				cmdAction := func(cmd string, args ...string) exec.Cmd {
					return &execTesting.FakeCmd{
						CombinedOutputScript: []execTesting.FakeAction{
							func() ([]byte, []byte, error) {
								<-stopChan
								return []byte("DMS server stopped"), nil, nil
							},
						},
					}
				}

				fakeExec.CommandScript = []execTesting.FakeCommandAction{pgrepNotFound(), cmdAction}
			})

			AfterEach(func() {
				close(stopChan)
				if listener != nil {
					_ = listener.Close()
				}
			})

			It("should try next available port", func() {
				err := server.StartDMSServer(testDevices[:1])
				Expect(err).NotTo(HaveOccurred())

				// Port should have been incremented past the in-use port
				Expect(server.serverPort).To(BeNumerically(">", basePort))
			})
		})

		Context("when -target_pci contains all device PCIs", func() {
			var stopChan chan struct{}
			var capturedArgs []string

			BeforeEach(func() {
				stopChan = make(chan struct{})

				cmdAction := func(cmd string, args ...string) exec.Cmd {
					capturedArgs = args
					return &execTesting.FakeCmd{
						CombinedOutputScript: []execTesting.FakeAction{
							func() ([]byte, []byte, error) {
								<-stopChan
								return []byte("DMS server stopped"), nil, nil
							},
						},
					}
				}

				fakeExec.CommandScript = []execTesting.FakeCommandAction{pgrepNotFound(), cmdAction}
			})

			AfterEach(func() {
				close(stopChan)
			})

			It("should pass comma-separated PCI addresses", func() {
				err := server.StartDMSServer(testDevices)
				Expect(err).NotTo(HaveOccurred())

				// Find -target_pci value in captured args
				for i, arg := range capturedArgs {
					if arg == "-target_pci" {
						pciValue := capturedArgs[i+1]
						pcis := strings.Split(pciValue, ",")
						Expect(pcis).To(HaveLen(2))
						Expect(pcis).To(ContainElement("0000:01:00.0"))
						Expect(pcis).To(ContainElement("0000:02:00.0"))
					}
				}
			})
		})
	})

	Describe("StopDMSServer", func() {
		Context("when server is running", func() {
			BeforeEach(func() {
				fakeCmd := &execTesting.FakeCmd{}
				server.cmd = fakeCmd
				server.running.Store(true)
			})

			It("should stop the server", func() {
				err := server.StopDMSServer()
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when server is not running", func() {
			It("should not return an error", func() {
				err := server.StopDMSServer()
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})

	Describe("IsRunning", func() {
		It("should return false when server is not running", func() {
			Expect(server.IsRunning()).To(BeFalse())
		})

		It("should return true when server is running", func() {
			server.running.Store(true)
			Expect(server.IsRunning()).To(BeTrue())
		})
	})

	Describe("GetDMSClientByPCIAddress", func() {
		Context("when server is running and the device exists", func() {
			BeforeEach(func() {
				client := &dmsClient{
					device:        testStatuses[0],
					targetPCI:     testStatuses[0].Ports[0].PCI,
					bindAddress:   "localhost:9339",
					authParams:    []string{"--insecure"},
					execInterface: fakeExec,
				}
				server.clients["0000:01:00"] = client
				server.running.Store(true)
			})

			It("should return the client for the device", func() {
				client, err := server.GetDMSClientByPCIAddress("0000:01:00")
				Expect(err).NotTo(HaveOccurred())
				Expect(client).To(Equal(server.clients["0000:01:00"]))
			})
		})

		Context("when server is running and the device does not exist", func() {
			BeforeEach(func() {
				server.running.Store(true)
			})

			It("should return an error", func() {
				client, err := server.GetDMSClientByPCIAddress("0000:ff:ff")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("no DMS client found for device"))
				Expect(client).To(BeNil())
			})
		})

		Context("when server is not running", func() {
			It("should return an error", func() {
				client, err := server.GetDMSClientByPCIAddress("0000:01:00")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("DMS server is not running"))
				Expect(client).To(BeNil())
			})
		})
	})

	Describe("GetDMSClientForDevice", func() {
		It("should refresh the concrete client's cached device status from the provided device", func() {
			staleStatus := *testStatuses[0].DeepCopy()
			client := &dmsClient{
				device:        staleStatus,
				targetPCI:     testStatuses[0].Ports[0].PCI,
				bindAddress:   "localhost:9339",
				authParams:    []string{"--insecure"},
				execInterface: fakeExec,
			}
			server.clients["0000:01:00"] = client
			server.running.Store(true)

			refreshedStatus := *testStatuses[0].DeepCopy()
			refreshedDevice := &v1alpha1.NicDevice{
				Status: refreshedStatus,
			}
			refreshedDevice.Status.Ports[0].NetworkInterface = "nic_p0_r0"
			Expect(client.deviceSnapshot().Ports[0].NetworkInterface).To(Equal("enp1s0f0np0"))

			dmsClient, err := GetDMSClientForDevice(server, refreshedDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(dmsClient).To(Equal(client))
			Expect(client.deviceSnapshot().Ports[0].NetworkInterface).To(Equal("nic_p0_r0"))

			fakeExec.CommandScript = []execTesting.FakeCommandAction{
				func(cmd string, args ...string) exec.Cmd {
					Expect(strings.Join(args, " ")).To(ContainSubstring("/interfaces/interface[name=nic_p0_r0]/nvidia/qos/config/trust-mode:::string:::dscp"))
					Expect(strings.Join(args, " ")).NotTo(ContainSubstring("enp1s0f0np0"))
					return &execTesting.FakeCmd{
						CombinedOutputScript: []execTesting.FakeAction{
							func() ([]byte, []byte, error) {
								return nil, nil, nil
							},
						},
					}
				},
			}

			err = dmsClient.SetParameters([]types.ConfigurationParameter{
				{
					DMSPath:   "/interfaces/interface/nvidia/qos/config/trust-mode",
					Value:     "dscp",
					ValueType: ValueTypeString,
				},
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

var _ = Describe("ExternalDMSManager", func() {
	var extTestDevices []v1alpha1.NicDevice

	BeforeEach(func() {
		extTestDevices = []v1alpha1.NicDevice{
			{
				Status: v1alpha1.NicDeviceStatus{
					SerialNumber: "test-serial-1",
					Ports: []v1alpha1.NicDevicePortSpec{
						{
							PCI:              "0000:01:00.0",
							NetworkInterface: "enp1s0f0np0",
						},
					},
				},
			},
		}
	})

	It("should create clients for all devices", func() {
		mgr := NewExternalDMSManager(extTestDevices, "remotehost:9339", []string{"--insecure"})
		client, err := mgr.GetDMSClientByPCIAddress("0000:01:00")
		Expect(err).NotTo(HaveOccurred())
		Expect(client).NotTo(BeNil())
	})

	It("should return error for unknown PCI address", func() {
		mgr := NewExternalDMSManager(extTestDevices, "remotehost:9339", []string{"--insecure"})
		client, err := mgr.GetDMSClientByPCIAddress("0000:ff:ff")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no DMS client found for device"))
		Expect(client).To(BeNil())
	})

	It("should pass custom auth params to clients", func() {
		authParams := []string{"--tls-ca", "/path/ca.pem", "--tls-cert", "/path/cert.pem", "--tls-key", "/path/key.pem"}
		mgr := NewExternalDMSManager(extTestDevices, "remotehost:9339", authParams)
		client, err := mgr.GetDMSClientByPCIAddress("0000:01:00")
		Expect(err).NotTo(HaveOccurred())
		// Verify auth params are stored on the client
		dmsC := client.(*dmsClient)
		Expect(dmsC.authParams).To(Equal(authParams))
		Expect(dmsC.bindAddress).To(Equal("remotehost:9339"))
	})
})

var _ = Describe("Utility Functions", func() {
	Describe("isPortInUse", func() {
		Context("when port is available", func() {
			It("should return false", func() {
				// Use a high port number unlikely to be in use
				result := isPortInUse("localhost:50123")
				Expect(result).To(BeFalse())
			})
		})

		Context("when port is in use", func() {
			var listener net.Listener

			BeforeEach(func() {
				var err error
				listener, err = net.Listen("tcp", "localhost:50124")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				if listener != nil {
					_ = listener.Close()
				}
			})

			It("should return true", func() {
				result := isPortInUse("localhost:50124")
				Expect(result).To(BeTrue())
			})
		})
	})
})
