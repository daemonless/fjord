//go:build freebsd

package doctor

import "testing"

func TestVendorFromPCIConf(t *testing.T) {
	t.Run("amd lucienne after intel host bridge with no blank lines", func(t *testing.T) {
		out := `hostb0@pci0:0:0:0:	class=0x060000 rev=0x00 hdr=0x00 vendor=0x8086 device=0x4601
    vendor     = 'Intel Corporation'
    class      = bridge
vgapci0@pci0:4:0:0:	class=0x030000 rev=0xc1 hdr=0x00 vendor=0x1002 device=0x164c subvendor=0x1f66 subdevice=0x0031
    vendor     = 'Advanced Micro Devices, Inc. [AMD/ATI]'
    device     = 'Lucienne'
    class      = display
`
		if got := vendorFromPCIConf(out); got != "AMD" {
			t.Fatalf("got %q, want AMD", got)
		}
	})

	t.Run("nvidia corporation text fallback does not match ati", func(t *testing.T) {
		out := `hostb0@pci0:0:0:0:	class=0x060000 rev=0x00 hdr=0x00 vendor=0x1022 device=0x1480
    vendor     = 'Advanced Micro Devices, Inc. [AMD]'
    class      = bridge
vgapci0@pci0:1:0:0:	class=0x030000 rev=0xa1 hdr=0x00 vendor=0x0000 device=0x2684
    vendor     = 'NVIDIA Corporation'
    class      = display
`
		if got := vendorFromPCIConf(out); got != "NVIDIA" {
			t.Fatalf("got %q, want NVIDIA", got)
		}
	})

	t.Run("bhyve virtual framebuffer is ignored", func(t *testing.T) {
		out := `vgapci0@pci0:0:4:0:	class=0x030000 rev=0x00 hdr=0x00 vendor=0xfb5d device=0x40fb subvendor=0x0000 subdevice=0x0000
    class      = display
    subclass   = VGA
`
		if got := vendorFromPCIConf(out); got != "" {
			t.Fatalf("expected bhyve virtual framebuffer to be ignored, got %q", got)
		}
	})
}
