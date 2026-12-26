package lannet

import (
	"bytes"
	"encoding/binary"
	"net"
)

const arpFrameLen = 42

var zeroIPv4 = []byte{0, 0, 0, 0}

// buildARPProbe returns a 42-byte Ethernet RFC 5227 ARP Probe frame asking who
// holds targetIP4 from sender IP 0.0.0.0 so the probe never claims targetIP4
// or pollutes peer ARP caches.
func buildARPProbe(srcMAC net.HardwareAddr, targetIP4 net.IP) []byte {
	ip4 := targetIP4.To4()
	if len(srcMAC) != 6 || ip4 == nil {
		return nil
	}
	pkt := make([]byte, arpFrameLen)
	for i := 0; i < 6; i++ {
		pkt[i] = 0xff
	}
	copy(pkt[6:12], srcMAC)
	binary.BigEndian.PutUint16(pkt[12:14], 0x0806) // EtherType: ARP
	binary.BigEndian.PutUint16(pkt[14:16], 0x0001) // HTYPE: Ethernet
	binary.BigEndian.PutUint16(pkt[16:18], 0x0800) // PTYPE: IPv4
	pkt[18] = 6                                    // HLEN
	pkt[19] = 4                                    // PLEN
	binary.BigEndian.PutUint16(pkt[20:22], 0x0001) // OPER: Request
	copy(pkt[22:28], srcMAC)                       // SHA
	// SPA [28:32] and THA [32:38] stay zero (0.0.0.0 and 00:00:00:00:00:00).
	copy(pkt[38:42], ip4) // TPA
	return pkt
}

// isARPConflict reports whether an Ethernet frame is an ARP packet proving
// another station on the segment holds or is concurrently probing targetIP4.
func isARPConflict(pkt []byte, ourMAC net.HardwareAddr, targetIP4 net.IP) bool {
	ip4 := targetIP4.To4()
	if len(pkt) < arpFrameLen || len(ourMAC) != 6 || ip4 == nil {
		return false
	}
	if binary.BigEndian.Uint16(pkt[12:14]) != 0x0806 {
		return false
	}
	if binary.BigEndian.Uint16(pkt[14:16]) != 0x0001 || binary.BigEndian.Uint16(pkt[16:18]) != 0x0800 {
		return false
	}
	if pkt[18] != 6 || pkt[19] != 4 {
		return false
	}
	oper := binary.BigEndian.Uint16(pkt[20:22])
	sha := pkt[22:28]
	spa := pkt[28:32]
	tpa := pkt[38:42]
	if bytes.Equal(sha, ourMAC) {
		return false
	}
	if bytes.Equal(spa, ip4) {
		return true
	}
	// RFC 5227 simultaneous DAD probe from another MAC for the same target IP.
	return oper == 1 && bytes.Equal(spa, zeroIPv4) && bytes.Equal(tpa, ip4)
}

// parseBPFFrames walks a raw BPF read buffer of back-to-back bpf_hdr records
// and returns true as soon as visit reports a matching packet.
func parseBPFFrames(buf []byte, align, minHdr, capOff, hlenOff int, visit func([]byte) bool) bool {
	if align <= 0 || minHdr < 6 || capOff < 0 || hlenOff < 0 {
		return false
	}
	for off := 0; off+minHdr <= len(buf); {
		if off+capOff+4 > len(buf) || off+hlenOff+2 > len(buf) {
			return false
		}
		caplen := int(binary.LittleEndian.Uint32(buf[off+capOff : off+capOff+4]))
		hdrlen := int(binary.LittleEndian.Uint16(buf[off+hlenOff : off+hlenOff+2]))
		if hdrlen < minHdr || caplen < 0 || off+hdrlen > len(buf) || caplen > len(buf)-(off+hdrlen) {
			return false
		}
		if visit(buf[off+hdrlen : off+hdrlen+caplen]) {
			return true
		}
		step := ((hdrlen + caplen) + (align - 1)) &^ (align - 1)
		if step <= 0 {
			return false
		}
		off += step
	}
	return false
}
