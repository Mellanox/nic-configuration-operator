#!/bin/bash
# Copyright 2026 NVIDIA CORPORATION & AFFILIATES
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

set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/bin"
export STARTUP_TEST_DIR="$fixture"
export PATH="$fixture/bin:$PATH"

# Only relocate the final executable; run the production startup logic unchanged.
if [[ $(grep -c '^exec /nic-configuration-daemon ' "$root/entrypoint.sh") != 1 ]]; then
    echo 'Unexpected daemon entrypoint; refusing to run without an isolated executable' >&2
    exit 1
fi
sed "s|exec /nic-configuration-daemon|exec \"$fixture/bin/nic-configuration-daemon\"|" \
    "$root/entrypoint.sh" > "$fixture/entrypoint.sh"

cat > "$fixture/bin/pgrep" <<'EOF'
#!/bin/bash
printf '%s\n' "$@" > "$STARTUP_TEST_DIR/pgrep-args"
exit "$PGREP_STATUS"
EOF
cat > "$fixture/bin/rshim" <<'EOF'
#!/bin/bash
echo rshim >> "$STARTUP_TEST_DIR/rshim-calls"
exit "$RSHIM_STATUS"
EOF
cat > "$fixture/bin/nic-configuration-daemon" <<'EOF'
#!/bin/bash
printf '%s\n' "$@" > "$STARTUP_TEST_DIR/daemon-args"
echo "$$" > "$STARTUP_TEST_DIR/daemon-pid"
exit "$DAEMON_STATUS"
EOF
chmod +x "$fixture/bin/"*

fail() { echo "FAIL: $*" >&2; exit 1; }

run_case() {
    local name=$1 expected_status=$2 expected_starts=$3 expected_daemon=$4
    local pid status=0 starts=0
    rm -f "$fixture/rshim-calls" "$fixture/daemon-args" "$fixture/daemon-pid"
    bash "$fixture/entrypoint.sh" --example 'two words' '' '*' > "$fixture/output" 2>&1 &
    pid=$!
    wait "$pid" || status=$?
    [[ $status == "$expected_status" ]] || fail "$name: exit $status, expected $expected_status"
    printf '%s\n' -x rshim > "$fixture/expected-pgrep-args"
    cmp "$fixture/expected-pgrep-args" "$fixture/pgrep-args" || fail "$name: process match is not exact"
    if [[ -f "$fixture/rshim-calls" ]]; then
        starts=$(wc -l < "$fixture/rshim-calls" | tr -d ' ')
    fi
    [[ $starts == "$expected_starts" ]] || fail "$name: started rshim $starts times"
    if [[ $expected_daemon == yes ]]; then
        [[ -f "$fixture/daemon-pid" ]] || fail "$name: daemon did not start"
        [[ $(cat "$fixture/daemon-pid") == "$pid" ]] || fail "$name: daemon was not exec'd"
        printf '%s\n' --example 'two words' '' '*' > "$fixture/expected-daemon-args"
        cmp "$fixture/expected-daemon-args" "$fixture/daemon-args" || fail "$name: daemon arguments changed"
    else
        [[ ! -f "$fixture/daemon-pid" ]] || fail "$name: daemon started after failure"
    fi
    echo "PASS: $name"
}

export PGREP_STATUS=0 RSHIM_STATUS=99 DAEMON_STATUS=0
run_case 'reuse existing rshim without starting another' 0 0 yes
grep -q 'reusing the existing daemon' "$fixture/output" || fail 'missing reuse diagnostic'

export PGREP_STATUS=1 RSHIM_STATUS=0
run_case 'start rshim when no process exists' 0 1 yes

export RSHIM_STATUS=7
run_case 'stop when rshim startup fails' 1 1 no

export PGREP_STATUS=2
run_case 'stop when process detection fails' 2 0 no
grep -q 'Failed to check' "$fixture/output" || fail 'missing detection failure diagnostic'

export PGREP_STATUS=127
run_case 'stop when the process checker is unavailable' 127 0 no

export PGREP_STATUS=0 DAEMON_STATUS=9
run_case 'preserve daemon failure without restarting rshim' 9 0 yes
