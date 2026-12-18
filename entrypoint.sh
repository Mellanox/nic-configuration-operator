#!/bin/bash
# Copyright 2025 NVIDIA CORPORATION & AFFILIATES
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# SPDX-License-Identifier: Apache-2.0

set -e

echo "=== NIC Configuration Daemon Startup ==="

# The DaemonSet shares the host PID namespace and /dev. Reuse an existing
# rshim rather than competing for its BlueField PCI functions.
if pgrep -x rshim > /dev/null; then
    echo "rshim is already running; reusing the existing daemon"
else
    status=$?
    if [ "$status" -ne 1 ]; then
        echo "Failed to check for an existing rshim daemon (pgrep exited $status)" >&2
        exit "$status"
    fi

    echo "Starting rshim daemon..."
    if rshim; then
        echo "rshim started"
    else
        echo "Failed to start rshim daemon" >&2
        exit 1
    fi
fi

echo "Starting nic-configuration-daemon..."
exec /nic-configuration-daemon "$@"
