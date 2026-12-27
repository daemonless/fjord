//go:build freebsd

package lannet

import (
	"context"
	"errors"
	"net"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	arpProbeInterval = 500 * time.Millisecond
	arpProbeTotal    = 1000 * time.Millisecond
	arpReadSlice     = 100 * time.Millisecond
	bpfReqBufLen     = 4096
	bpfMaxReadBuf    = 4 << 20
)

// CanCheck reports whether /dev/bpf can be opened for L2 ARP probing.
func CanCheck() bool {
	fd, err := syscall.Open("/dev/bpf", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	_ = syscall.Close(fd)
	return true
}

// Answers sends RFC 5227 0.0.0.0 ARP probes out iface via /dev/bpf and reports
// whether another station on the bridge or wire holds ip.
func Answers(ctx context.Context, iface, ip string) (held, checked bool) {
	target := net.ParseIP(ip).To4()
	if iface == "" || len(iface) >= 16 || target == nil {
		return false, false
	}
	ifi, err := net.InterfaceByName(iface)
	if err != nil || len(ifi.HardwareAddr) != 6 || ifi.Flags&net.FlagUp == 0 {
		return false, false
	}
	srcMAC := ifi.HardwareAddr[:6]
	probe := buildARPProbe(srcMAC, target)
	if len(probe) == 0 {
		return false, false
	}

	fd, err := syscall.Open("/dev/bpf", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false, false
	}
	defer syscall.Close(fd)

	// Request a small read buffer before BIOCSETIF so hosts tuned with a large
	// net.bpf.bufsize (>= 1 MiB) do not fail BIOCGBLEN or over-allocate per probe.
	blen := uint32(bpfReqBufLen)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.BIOCSBLEN, uintptr(unsafe.Pointer(&blen))); errno != 0 {
		return false, false
	}

	var ifr [32]byte
	copy(ifr[:16], iface)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.BIOCSETIF, uintptr(unsafe.Pointer(&ifr[0]))); errno != 0 {
		return false, false
	}

	var dlt uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.BIOCGDLT, uintptr(unsafe.Pointer(&dlt))); errno != 0 || dlt != syscall.DLT_EN10MB {
		return false, false
	}

	one := uint32(1)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.BIOCIMMEDIATE, uintptr(unsafe.Pointer(&one))); errno != 0 {
		return false, false
	}

	// Filter non-ARP traffic in kernel so busy bridges never wake userspace.
	filter := []syscall.BpfInsn{
		{Code: syscall.BPF_LD | syscall.BPF_H | syscall.BPF_ABS, K: 12},
		{Code: syscall.BPF_JMP | syscall.BPF_JEQ | syscall.BPF_K, Jt: 0, Jf: 1, K: 0x0806},
		{Code: syscall.BPF_RET | syscall.BPF_K, K: 0x40000},
		{Code: syscall.BPF_RET | syscall.BPF_K, K: 0},
	}
	prog := syscall.BpfProgram{
		Len:   uint32(len(filter)),
		Insns: &filter[0],
	}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.BIOCSETF, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(filter)
	if errno != 0 {
		return false, false
	}

	blen = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.BIOCGBLEN, uintptr(unsafe.Pointer(&blen))); errno != 0 || blen == 0 || blen > bpfMaxReadBuf {
		return false, false
	}

	tv := syscall.NsecToTimeval(int64(arpReadSlice))
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.BIOCSRTIMEOUT, uintptr(unsafe.Pointer(&tv))); errno != 0 {
		return false, false
	}

	if _, err := syscall.Write(fd, probe); err != nil {
		return false, false
	}

	start := time.Now()
	deadline := start.Add(arpProbeTotal)
	secondSent := false
	buf := make([]byte, int(blen))
	capOff := int(unsafe.Offsetof(syscall.BpfHdr{}.Caplen))
	hlenOff := int(unsafe.Offsetof(syscall.BpfHdr{}.Hdrlen))
	minHdr := hlenOff + 2

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false, false
		}
		if !secondSent && time.Since(start) >= arpProbeInterval {
			_, _ = syscall.Write(fd, probe)
			secondSent = true
		}
		n, rerr := syscall.Read(fd, buf)
		if n > 0 {
			if parseBPFFrames(buf[:n], syscall.BPF_ALIGNMENT, minHdr, capOff, hlenOff, func(pkt []byte) bool {
				return isARPConflict(pkt, srcMAC, target)
			}) {
				return true, true
			}
		}
		if rerr != nil && !errors.Is(rerr, syscall.EINTR) && !errors.Is(rerr, syscall.EAGAIN) {
			return false, false
		}
	}
	if ctx.Err() != nil {
		return false, false
	}
	return false, true
}
