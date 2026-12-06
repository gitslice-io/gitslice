package checkexec

import (
	"os"
	"strings"
)

// HostNetwork reports whether checks run on the host's network
// (GITSLICE_CHECK_HOST_NETWORK=1). A runner whose container engine cannot
// set up NAT for bridge networks, such as Docker inside a Cloudflare
// container (no iptables, design/32_ci_dispatch_on_cloudflare.md layer 2),
// sets it: image builds, checks that may use the network and services then
// use the host's network, and services are reached by name at 127.0.0.1.
// Checks without network access run on the host network too: --network=none
// needs a fresh network namespace, and on the runners this flag is for, the
// engine cannot create one at all (the OCI runtime cannot bring up loopback
// without CAP_NET_ADMIN), so --network=none fails at container creation.
// That trades away the check's network isolation on every host-network
// runner, including ones where --network=none would have worked; only set
// the flag where that is acceptable.
func HostNetwork() bool {
	return strings.TrimSpace(os.Getenv("GITSLICE_CHECK_HOST_NETWORK")) == "1"
}

const hostNetwork = "host"
