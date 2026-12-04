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
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Mellanox/nic-configuration-operator/pkg/consts"
)

const testBootID = "1d2c3b4a-0000-4000-8000-000000000001"

// Every spec of this suite writes the state file into a temporary directory: ReleaseMaintenance
// writes it too.
var _ = BeforeEach(func() {
	dir := GinkgoT().TempDir()
	origBoot, origState := bootIDPath, stateFilePath
	bootIDPath = filepath.Join(dir, "boot_id")
	stateFilePath = filepath.Join(dir, "var", "lib", "nvidia-nic-configuration", "state")
	Expect(os.WriteFile(bootIDPath, []byte(testBootID+"\n"), 0o644)).To(Succeed())
	DeferCleanup(func() { bootIDPath, stateFilePath = origBoot, origState })
})

var _ = Describe("nic configuration state file", func() {
	It("points at /var/lib/nvidia-nic-configuration/state on the host", func() {
		Expect(consts.NicConfigurationStateFile).To(Equal("/host/var/lib/nvidia-nic-configuration/state"))
	})

	It("writes CONFIGURING then CONFIGURED with the boot id", func() {
		Expect(WriteNicConfigurationState(NicConfigurationStateConfiguring)).To(Succeed())
		b, err := os.ReadFile(stateFilePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal("CONFIGURING " + testBootID + "\n"))

		Expect(WriteNicConfigurationState(NicConfigurationStateConfigured)).To(Succeed())
		b, err = os.ReadFile(stateFilePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal("CONFIGURED " + testBootID + "\n"))
		_, err = os.Stat(stateFilePath + ".tmp")
		Expect(os.IsNotExist(err)).To(BeTrue())
	})
})
