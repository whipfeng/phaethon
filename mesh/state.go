package mesh

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"strconv"
)

// GenerateNodeID generates a random 64-bit integer as a string.
func GenerateNodeID() (string, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).SetUint64(^uint64(0)))
	if err != nil {
		return "", fmt.Errorf("generate node id fail: %w", err)
	}
	return strconv.FormatUint(n.Uint64(), 10), nil
}

// ValidateNodeSubnet 校验节点 subnet 可用于 mesh 地址布局：IPv4，且至少 /28。
// 每段需要容纳固定偏移 .1(VIP)/.2(hostIP)/.3(GIP)/.4(EIP)/.9(LIP)；
// 网段本身可以是任意 CIDR，不要求落在同一个 network 池内（重叠由规划方保证）。
func ValidateNodeSubnet(subnet *net.IPNet) error {
	if subnet == nil {
		return fmt.Errorf("mesh subnet is nil")
	}
	if subnet.IP.To4() == nil {
		return fmt.Errorf("mesh subnet must be IPv4")
	}
	ones, bits := subnet.Mask.Size()
	if bits != 32 {
		return fmt.Errorf("mesh subnet must be IPv4")
	}
	if ones > 28 {
		return fmt.Errorf("mesh subnet %s too small: need /28 or larger (reserved .1/.2/.3/.4/.9)", subnet)
	}
	return nil
}

// AllocateSubnet randomly selects a subnet of subnetPrefixLen from network that is not in usedSubnets.
// For example, network=100.0.0.0/8 with subnetPrefixLen=16 allocates a random /16 from the /8 range.
func AllocateSubnet(network *net.IPNet, subnetPrefixLen int, usedSubnets map[string]bool) (string, error) {
	netBase := network.IP.To4()
	if netBase == nil {
		return "", fmt.Errorf("allocate subnet fail: network is not IPv4")
	}
	networkPrefixLen, totalBits := network.Mask.Size()
	if subnetPrefixLen <= networkPrefixLen || subnetPrefixLen >= totalBits {
		return "", fmt.Errorf("allocate subnet fail: invalid subnet prefix /%d for network /%d", subnetPrefixLen, networkPrefixLen)
	}

	subnetBits := subnetPrefixLen - networkPrefixLen
	numSubnets := uint32(1) << uint(subnetBits)
	baseUint32 := uint32(netBase[0])<<24 | uint32(netBase[1])<<16 | uint32(netBase[2])<<8 | uint32(netBase[3])
	hostBits := uint(totalBits - subnetPrefixLen)
	subnetSize := uint32(1) << hostBits

	candidateAt := func(idx uint32) string {
		subnetBase := baseUint32 + idx*subnetSize
		ip := net.IPv4(byte(subnetBase>>24), byte(subnetBase>>16), byte(subnetBase>>8), byte(subnetBase))
		return fmt.Sprintf("%s/%d", ip.String(), subnetPrefixLen)
	}
	// Random probes first (avoids a fixed allocation pattern); then a full
	// sequential sweep from a random start so a nearly full pool still
	// allocates its last free subnet instead of failing after N random misses.
	maxAttempts := int(numSubnets)
	if maxAttempts > 1000 {
		maxAttempts = 1000
	}
	for attempts := 0; attempts < maxAttempts; attempts++ {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(numSubnets)))
		if err != nil {
			return "", fmt.Errorf("allocate subnet fail: %w", err)
		}
		candidate := candidateAt(uint32(idx.Int64()))
		if !usedSubnets[candidate] {
			return candidate, nil
		}
	}
	startBig, err := rand.Int(rand.Reader, big.NewInt(int64(numSubnets)))
	if err != nil {
		return "", fmt.Errorf("allocate subnet fail: %w", err)
	}
	start := uint32(startBig.Int64())
	for i := uint32(0); i < numSubnets; i++ {
		candidate := candidateAt((start + i) % numSubnets)
		if !usedSubnets[candidate] {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("allocate subnet fail: no available /%d in %s", subnetPrefixLen, network.String())
}
