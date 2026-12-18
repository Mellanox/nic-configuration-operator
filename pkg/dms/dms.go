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
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	execUtils "k8s.io/utils/exec"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	"github.com/Mellanox/nic-configuration-operator/pkg/utils"
)

const (
	basePort      = 9339
	dmsServerPath = "/opt/mellanox/doca/services/dms/dmsd"
	imagesDir     = "/tmp/images"
)

// DMSManager provides per-device DMS client lookup (used by all consumers)
type DMSManager interface {
	// GetDMSClientByPCIAddress returns the DMS client for a device identified by its PCI
	// device address (Domain:Bus:Device, function stripped). This is the NIC uniqueness
	// key used throughout the operator; it remains unique on systems where multiple cards
	// share a flashed serial number (e.g. embedded NICs on HGX B300).
	GetDMSClientByPCIAddress(pciDeviceAddr string) (DMSClient, error)
}

// GetDMSClientForDevice is a convenience wrapper that derives the PCI device key
// from device.Status.Ports[0].PCI and looks up the DMS client for it.
func GetDMSClientForDevice(mgr DMSManager, device *v1alpha1.NicDevice) (DMSClient, error) {
	if device == nil || len(device.Status.Ports) == 0 {
		return nil, fmt.Errorf("device has no ports")
	}
	client, err := mgr.GetDMSClientByPCIAddress(utils.PCIDeviceAddress(device.Status.Ports[0].PCI))
	if err != nil {
		return nil, err
	}
	if dmsClient, ok := client.(*dmsClient); ok {
		dmsClient.deviceMutex.Lock()
		dmsClient.device = *device.Status.DeepCopy()
		dmsClient.deviceMutex.Unlock()
	}
	return client, nil
}

// DMSServer extends DMSManager with server lifecycle management
type DMSServer interface {
	DMSManager
	// StartDMSServer starts a single DMS server for all given NIC devices
	StartDMSServer(devices []v1alpha1.NicDevice) error
	// StopDMSServer stops the running DMS server
	StopDMSServer() error
	// IsRunning returns whether the DMS server is running
	IsRunning() bool
}

// ServerOptions controls client target selection for a local DMS server.
type ServerOptions struct {
	// UsePCIAddress selects PCI addresses for gNMI even when fwctl is available.
	UsePCIAddress bool
}

type dmsServer struct {
	usePCIAddress bool
	clients       map[string]*dmsClient
	mutex         sync.RWMutex
	serverPort    int
	execInterface execUtils.Interface

	// DMS server process state
	cmd      execUtils.Cmd
	running  atomic.Bool
	errMutex sync.RWMutex
	cmdErr   error
}

// NewDMSServer creates a new instance of DMSServer that manages a local DMS server process
func NewDMSServer() DMSServer {
	return NewDMSServerWithOptions(ServerOptions{})
}

// NewDMSServerWithOptions creates a local DMS server with explicit client target selection.
func NewDMSServerWithOptions(options ServerOptions) DMSServer {
	log.Log.V(2).Info("Creating new DMS Server")
	return &dmsServer{
		usePCIAddress: options.UsePCIAddress,
		clients:       make(map[string]*dmsClient),
		serverPort:    basePort,
		execInterface: execUtils.New(),
	}
}

// externalDMSManager implements DMSManager for an already-running external DMS server
type externalDMSManager struct {
	clients map[string]*dmsClient
}

// NewExternalDMSManager creates a DMSManager that connects to an external DMS server.
// devices: NIC devices to create clients for
// address: bind address of the external DMS server (e.g. "remotehost:9339")
// authParams: authentication/security flags passed to dmsc (e.g. []string{"--insecure"} or
// []string{"--tls-ca", "/path/ca.pem", "--tls-cert", "/path/cert.pem", "--tls-key", "/path/key.pem"})
func NewExternalDMSManager(devices []v1alpha1.NicDevice, address string, authParams []string) DMSManager {
	log.Log.V(2).Info("Creating new External DMS Manager", "address", address, "deviceCount", len(devices))
	clients := make(map[string]*dmsClient)
	for _, device := range devices {
		if len(device.Status.Ports) == 0 {
			log.Log.Error(nil, "device has no ports, skipping", "serialNumber", device.Status.SerialNumber)
			continue
		}
		client := &dmsClient{
			device:        device.Status,
			targetPCI:     device.Status.Ports[0].PCI,
			bindAddress:   address,
			authParams:    authParams,
			execInterface: execUtils.New(),
		}
		clients[utils.PCIDeviceAddress(device.Status.Ports[0].PCI)] = client
	}
	return &externalDMSManager{clients: clients}
}

// GetDMSClientByPCIAddress returns the DMS client for a device identified by its PCI device address.
func (m *externalDMSManager) GetDMSClientByPCIAddress(pciDeviceAddr string) (DMSClient, error) {
	log.Log.V(2).Info("GetDMSClientByPCIAddress", "pciDeviceAddr", pciDeviceAddr)
	client, ok := m.clients[pciDeviceAddr]
	if !ok {
		log.Log.V(2).Info("No DMS client found", "pciDeviceAddr", pciDeviceAddr)
		return nil, fmt.Errorf("no DMS client found for device with PCI address %s", pciDeviceAddr)
	}
	log.Log.V(2).Info("Found DMS client", "pciDeviceAddr", pciDeviceAddr)
	return client, nil
}

// isDMSDRunning checks if a dmsd process is already running on the host
func (m *dmsServer) isDMSDRunning() bool {
	cmd := m.execInterface.Command("pgrep", "-x", "dmsd")
	output, err := cmd.Output()
	if err != nil {
		// pgrep returns exit code 1 when no processes found - this is expected
		return false
	}
	log.Log.V(2).Info("Found existing dmsd process", "pids", strings.TrimSpace(string(output)))
	return true
}

// StartDMSServer starts a single DMS server for all given NIC devices
func (m *dmsServer) StartDMSServer(devices []v1alpha1.NicDevice) error {
	log.Log.V(2).Info("StartDMSServer", "deviceCount", len(devices))
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if m.running.Load() {
		log.Log.V(2).Info("DMS server already running")
		return nil
	}

	if m.isDMSDRunning() {
		return fmt.Errorf("dmsd process already running on host, cannot start a new instance")
	}

	if len(devices) == 0 {
		log.Log.V(2).Info("No devices to start DMS server for")
		return nil
	}

	// Find available port
	bindAddress := ""
	log.Log.V(2).Info("Finding available port", "port", m.serverPort)
	for {
		bindAddress = fmt.Sprintf("localhost:%d", m.serverPort)
		m.serverPort++

		if !isPortInUse(bindAddress) {
			log.Log.V(2).Info("Found available port", "address", bindAddress)
			break
		}
		log.Log.V(2).Info("Port in use, trying next", "port", m.serverPort)
	}

	// Create shared images directory
	err := os.MkdirAll(imagesDir, 0755)
	if err != nil {
		log.Log.Error(err, "failed to create images directory", "directory", imagesDir)
		return fmt.Errorf("failed to create images directory: %v", err)
	}

	// Collect all first-port PCI addresses
	pciAddresses := make([]string, 0, len(devices))
	for _, device := range devices {
		if len(device.Status.Ports) == 0 {
			log.Log.Error(nil, "device has no ports, skipping", "serialNumber", device.Status.SerialNumber)
			continue
		}
		pciAddresses = append(pciAddresses, device.Status.Ports[0].PCI)
	}
	targetPCI := strings.Join(pciAddresses, ",")

	log.Log.V(2).Info("Starting DMS server", "path", dmsServerPath, "bindAddress", bindAddress, "targetPCI", targetPCI)
	cmd := m.execInterface.Command(dmsServerPath,
		"-bind_address", bindAddress,
		"-target_pci", targetPCI,
		"-auth", "credentials",
		"-noauth", "-tls_enabled=false",
		"--image_folder", imagesDir)

	m.cmd = cmd
	m.running.Store(true)

	go func() {
		output, err := m.cmd.CombinedOutput()
		if err != nil {
			m.errMutex.Lock()
			m.cmdErr = err
			m.errMutex.Unlock()
		}
		log.Log.V(2).Info("DMS server output", "bind_address", bindAddress, "output", string(output))
		m.running.Store(false)
	}()

	log.Log.V(2).Info("Waiting for DMS server to start")
	time.Sleep(3 * time.Second)

	if !m.running.Load() {
		m.errMutex.RLock()
		cmdErr := m.cmdErr
		m.errMutex.RUnlock()

		if cmdErr != nil {
			log.Log.Error(cmdErr, "Failed to start DMS server")
			return fmt.Errorf("failed to start DMS server: %v", cmdErr)
		}
		return fmt.Errorf("failed to start DMS server: unknown error")
	}

	// Create clients for each device
	for _, device := range devices {
		if len(device.Status.Ports) == 0 {
			continue
		}
		client := &dmsClient{
			device:        device.Status,
			targetPCI:     device.Status.Ports[0].PCI,
			bindAddress:   bindAddress,
			authParams:    []string{"--insecure"},
			usePCIAddress: m.usePCIAddress,
			execInterface: m.execInterface,
		}
		m.clients[utils.PCIDeviceAddress(device.Status.Ports[0].PCI)] = client
	}

	log.Log.Info("Started DMS server", "bind_address", bindAddress, "targetPCI", targetPCI, "clientCount", len(m.clients))
	return nil
}

// StopDMSServer sends SIGTERM to the running DMS server
func (m *dmsServer) StopDMSServer() error {
	log.Log.V(2).Info("StopDMSServer")
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if !m.running.Load() {
		log.Log.V(2).Info("DMS server not running, nothing to stop")
		return nil
	}

	if m.cmd != nil {
		m.cmd.Stop()
	}

	log.Log.Info("Stopped DMS server")
	return nil
}

// IsRunning returns whether the DMS server is running
func (m *dmsServer) IsRunning() bool {
	return m.running.Load()
}

// GetDMSClientByPCIAddress returns the DMS client for a device identified by its PCI device address.
func (m *dmsServer) GetDMSClientByPCIAddress(pciDeviceAddr string) (DMSClient, error) {
	log.Log.V(2).Info("GetDMSClientByPCIAddress", "pciDeviceAddr", pciDeviceAddr)
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	if !m.running.Load() {
		return nil, fmt.Errorf("DMS server is not running")
	}

	client, ok := m.clients[pciDeviceAddr]
	if !ok {
		log.Log.V(2).Info("No DMS client found", "pciDeviceAddr", pciDeviceAddr)
		return nil, fmt.Errorf("no DMS client found for device with PCI address %s", pciDeviceAddr)
	}

	log.Log.V(2).Info("Found DMS client", "pciDeviceAddr", pciDeviceAddr)
	return client, nil
}

// isPortInUse checks if a port is already in use
func isPortInUse(addr string) bool {
	log.Log.V(2).Info("Checking if port is in use", "addr", addr)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Log.V(2).Info("Port is in not available", "addr", addr, "err", err)
		return true
	}
	_ = ln.Close()
	log.Log.V(2).Info("Port is available", "addr", addr)
	return false
}
