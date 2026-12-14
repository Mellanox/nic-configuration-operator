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

package maintenance

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
)

// States written to the NIC configuration state file, followed by the boot ID.
const (
	// NicConfigurationStateConfiguring is written when the daemon starts, before it touches a NIC.
	NicConfigurationStateConfiguring = "CONFIGURING"
	// NicConfigurationStateConfigured is written each time the daemon releases the wait label.
	NicConfigurationStateConfigured = "CONFIGURED"
)

var (
	// bootIDPath is the kernel's random ID of the current boot. It is the same inside and outside
	// containers, and changes on every boot.
	bootIDPath = "/proc/sys/kernel/random/boot_id"
	// stateFilePath is where the state is written; a variable so that tests can move it.
	stateFilePath = consts.NicConfigurationStateFile
)

// WriteNicConfigurationState writes "<state> <boot id>\n" to the state file
// (/var/lib/nvidia-nic-configuration/state on the host), atomically (temporary file and rename),
// so that a reader never sees a partial line.
//
// The file lives on persistent storage: its presence marks a node this daemon manages, and the
// boot ID tells a reader whether the state belongs to the current boot. After a reboot it still
// reads "CONFIGURED <previous boot id>", which a reader must treat as not configured.
func WriteNicConfigurationState(state string) error {
	path := stateFilePath
	b, err := os.ReadFile(bootIDPath)
	if err != nil {
		return fmt.Errorf("read boot id: %w", err)
	}
	bootID := strings.TrimSpace(string(b))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(state+" "+bootID+"\n"), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	log.Log.Info("nic configuration state written", "path", path, "state", state, "bootID", bootID)
	return nil
}
