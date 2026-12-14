package mesh

// ClampTCPSMSS lowers the MSS option of a TCP SYN/SYN-ACK carried by pkt so the
// peer never sends a segment larger than mtu allows.
//
// Forwarded (L3) flows never reach a TCP endpoint, so neither the host kernel
// nor the gVisor stack derives an MSS from the route MTU for them. A LAN client
// on a 1500-byte NIC that reaches the mesh through a 1400-byte TUN keeps
// advertising mss=1460; every full-size segment it receives is then 1500 bytes
// on the overlay and is dropped at the TUN ingress. Clamping the SYN options at
// the TUN boundary is the same operation as `iptables TCPMSS
// --clamp-mss-to-pmtu`, done once for every platform.
//
// The value is only ever lowered. Returns true when the packet was rewritten
// and its TCP checksum fixed up.
func ClampTCPSMSS(pkt []byte, mtu int) bool {
	if mtu <= 0 || len(pkt) < 40 {
		return false
	}
	switch pkt[0] >> 4 {
	case 4:
		ipHdrLen := int(pkt[0]&0x0f) * 4
		if ipHdrLen < 20 || len(pkt) < ipHdrLen+20 || pkt[9] != 6 {
			return false
		}
		// Non-initial fragment has no TCP header to parse.
		if (uint16(pkt[6]&0x1f)<<8 | uint16(pkt[7])) != 0 {
			return false
		}
		tcp := pkt[ipHdrLen:]
		// Match xt_TCPMSS: MSS = MTU - IPv4 header - fixed 20-byte TCP header.
		if !clampMSSOption(tcp, mtu-ipHdrLen-20) {
			return false
		}
		tcpChecksum4(pkt, ipHdrLen)
		return true
	case 6:
		// Fixed IPv6 header; extension headers are not expected on TCP SYNs.
		if len(pkt) < 60 || pkt[6] != 6 {
			return false
		}
		tcp := pkt[40:]
		if !clampMSSOption(tcp, mtu-60) {
			return false
		}
		tcpChecksum6(pkt)
		return true
	}
	return false
}

// clampMSSOption rewrites the MSS option in a TCP header. It returns false when
// there is nothing to do: not a SYN, no MSS option, or the advertised value
// already fits.
func clampMSSOption(tcp []byte, maxMSS int) bool {
	if maxMSS < 1 || len(tcp) < 20 {
		return false
	}
	if tcp[13]&0x02 == 0 { // SYN
		return false
	}
	dataOff := int(tcp[12]>>4) * 4
	if dataOff < 20 || dataOff > len(tcp) {
		return false
	}
	for i := 20; i < dataOff; {
		kind := tcp[i]
		if kind == 0 { // End of option list
			break
		}
		if kind == 1 { // NOP
			i++
			continue
		}
		if i+1 >= dataOff {
			break
		}
		length := int(tcp[i+1])
		if length < 2 || i+length > dataOff {
			break
		}
		if kind == 2 && length == 4 {
			mss := int(tcp[i+2])<<8 | int(tcp[i+3])
			if mss <= maxMSS {
				return false
			}
			tcp[i+2] = byte(maxMSS >> 8)
			tcp[i+3] = byte(maxMSS)
			return true
		}
		i += length
	}
	return false
}

func tcpChecksum4(pkt []byte, ipHdrLen int) {
	tcp := pkt[ipHdrLen:]
	tcp[16], tcp[17] = 0, 0
	sum := mssChecksumAdd(0, pkt[12:20]) // src + dst
	sum += 6                             // protocol
	sum += uint32(len(tcp))              // TCP length
	sum = mssChecksumAdd(sum, tcp)
	csum := mssChecksumFold(sum)
	tcp[16] = byte(csum >> 8)
	tcp[17] = byte(csum)
}

func tcpChecksum6(pkt []byte) {
	tcp := pkt[40:]
	tcp[16], tcp[17] = 0, 0
	sum := mssChecksumAdd(0, pkt[8:40]) // src + dst
	sum += 6                            // next header: TCP
	sum += uint32(len(tcp))             // upper-layer length
	sum = mssChecksumAdd(sum, tcp)
	csum := mssChecksumFold(sum)
	tcp[16] = byte(csum >> 8)
	tcp[17] = byte(csum)
}

func mssChecksumAdd(sum uint32, b []byte) uint32 {
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	return sum
}

func mssChecksumFold(sum uint32) uint16 {
	for sum > 0xffff {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}
