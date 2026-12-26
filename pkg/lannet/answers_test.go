package lannet

import (
	"encoding/binary"
	"net"
	"testing"
)

func TestBuildARPProbeAndConflictDetection(t *testing.T) {
	ourMAC := net.HardwareAddr{0x58, 0x9c, 0xfc, 0x10, 0x20, 0x30}
	peerMAC := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	target := net.IPv4(192, 168, 86, 2)
	other := net.IPv4(192, 168, 86, 99)

	probe := buildARPProbe(ourMAC, target)
	if len(probe) != arpFrameLen {
		t.Fatalf("probe len = %d, want %d", len(probe), arpFrameLen)
	}
	// Our own echoed frame must never count as a conflict.
	if isARPConflict(probe, ourMAC, target) {
		t.Fatal("own ARP probe falsely detected as conflict")
	}
	// Concurrent RFC 5227 DAD probe from a different MAC for the same target is a conflict.
	peerProbe := buildARPProbe(peerMAC, target)
	if !isARPConflict(peerProbe, ourMAC, target) {
		t.Fatal("peer DAD probe for target IP should count as conflict")
	}
	// DAD probe from peer for a different target IP is not a conflict.
	otherProbe := buildARPProbe(peerMAC, other)
	if isARPConflict(otherProbe, ourMAC, target) {
		t.Fatal("peer DAD probe for unrelated IP counted as conflict")
	}

	// Standard ARP reply from target IP (OPER=2, SPA=target).
	reply := make([]byte, arpFrameLen)
	copy(reply[0:6], ourMAC)
	copy(reply[6:12], peerMAC)
	binary.BigEndian.PutUint16(reply[12:14], 0x0806)
	binary.BigEndian.PutUint16(reply[14:16], 0x0001)
	binary.BigEndian.PutUint16(reply[16:18], 0x0800)
	reply[18] = 6
	reply[19] = 4
	binary.BigEndian.PutUint16(reply[20:22], 0x0002)
	copy(reply[22:28], peerMAC)
	copy(reply[28:32], target.To4())
	copy(reply[32:38], ourMAC)
	copy(reply[38:42], []byte{0, 0, 0, 0})
	if !isARPConflict(reply, ourMAC, target) {
		t.Fatal("ARP reply from target IP not detected as conflict")
	}
}

func TestParseBPFFramesMultiPacketAlignment(t *testing.T) {
	ourMAC := net.HardwareAddr{0x58, 0x9c, 0xfc, 0x01, 0x02, 0x03}
	peerMAC := net.HardwareAddr{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}
	target := net.IPv4(192, 168, 86, 2)
	unrelated := buildARPProbe(peerMAC, net.IPv4(192, 168, 86, 250))

	reply := buildARPProbe(peerMAC, target)
	binary.BigEndian.PutUint16(reply[20:22], 0x0002)
	copy(reply[28:32], target.To4())

	// Simulate two 26-byte bpf_hdr records aligned to 8-byte boundaries.
	const (
		align   = 8
		minHdr  = 26
		hdrLen  = 26
		capOff  = 16
		hlenOff = 24
	)
	pack := func(frames ...[]byte) []byte {
		var out []byte
		for _, f := range frames {
			hdr := make([]byte, hdrLen)
			binary.LittleEndian.PutUint32(hdr[capOff:capOff+4], uint32(len(f)))
			binary.LittleEndian.PutUint16(hdr[hlenOff:hlenOff+2], uint16(hdrLen))
			rec := append(hdr, f...)
			pad := ((len(rec) + (align - 1)) &^ (align - 1)) - len(rec)
			rec = append(rec, make([]byte, pad)...)
			out = append(out, rec...)
		}
		return out
	}

	buf := pack(unrelated, reply)
	var seen int
	hit := parseBPFFrames(buf, align, minHdr, capOff, hlenOff, func(pkt []byte) bool {
		seen++
		return isARPConflict(pkt, ourMAC, target)
	})
	if !hit || seen != 2 {
		t.Fatalf("parseBPFFrames hit=%v seen=%d, want hit=true seen=2", hit, seen)
	}

	// Truncated buffer stops cleanly without panicking.
	if parseBPFFrames(buf[:15], align, minHdr, capOff, hlenOff, func([]byte) bool { return true }) {
		t.Fatal("truncated header should return false")
	}
}
