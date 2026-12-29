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

	"gvisor.dev/gvisor/runsc/config"
)

// ValidateIngressFD checks whether the selected network supports ingress.
// A nil descriptor disables ingress; descriptor zero is a valid donation.
func ValidateIngressFD(conf *config.Config, ingressFD *int) error {
	if ingressFD == nil {
		return nil
	}
	if *ingressFD < 0 {
		return fmt.Errorf("invalid ingress FD %d", *ingressFD)
	}
	switch conf.Network {
	case config.NetworkSandbox, config.NetworkNone:
		return nil
	default:
		return fmt.Errorf("--ingress-fd requires network=sandbox or network=none; %s networking has no sandbox netstack to dial", conf.Network)
	}
}
