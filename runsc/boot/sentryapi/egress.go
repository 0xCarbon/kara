// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sentryapi

import (
	"fmt"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// ValidateEgressGateSpec rejects container specs that grant CAP_NET_ADMIN in
// any capability set when the egress flow gate (--egress-fd) is active.
func ValidateEgressGateSpec(spec *specs.Spec) error {
	if spec == nil || spec.Process == nil || spec.Process.Capabilities == nil {
		return nil
	}
	caps := spec.Process.Capabilities
	for _, set := range [][]string{
		caps.Bounding,
		caps.Effective,
		caps.Inheritable,
		caps.Permitted,
		caps.Ambient,
	} {
		for _, c := range set {
			if c == "CAP_NET_ADMIN" {
				return fmt.Errorf("--egress-fd is incompatible with CAP_NET_ADMIN in container spec")
			}
		}
	}
	return nil
}
