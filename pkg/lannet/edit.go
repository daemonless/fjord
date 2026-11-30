package lannet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/hostnet"
)

// EditPatch holds optional fields to update on an existing LAN network
// conflist. Nil fields keep their current values; non-nil empty strings clear
// optional fields (such as Subnet6, Gateway6, RangeStart, RangeEnd).
type EditPatch struct {
	Parent        *string
	AddressSource *string
	Subnet        *string
	Gateway       *string
	RangeStart    *string
	RangeEnd      *string
	Subnet6       *string
	Gateway6      *string
	MTU           *int
}

// ModeOf returns "dhcp", "static", or "pool" for a parsed hostnet.Network.
func ModeOf(n hostnet.Network) string {
	switch {
	case n.DHCP:
		return "dhcp"
	case n.Static:
		return "static"
	default:
		return "pool"
	}
}

// MergeSpec builds the prospective NetworkSpec produced by applying patch onto
// cur, validating all field constraints (range ordering, MTU bounds, CIDRs).
func MergeSpec(cur hostnet.Network, patch EditPatch) (engine.NetworkSpec, error) {
	isNAT := cur.Type == "bridge"
	spec := engine.NetworkSpec{
		Name:          cur.Name,
		Kind:          "lan",
		Parent:        cur.Bridge,
		AddressSource: ModeOf(cur),
		Subnet:        cur.Subnet,
		Gateway:       cur.Gateway,
		RangeStart:    cur.RangeStart,
		RangeEnd:      cur.RangeEnd,
		Subnet6:       cur.Subnet6,
		Gateway6:      cur.Gateway6,
		MTU:           cur.MTU,
		For:           cur.For,
	}
	if isNAT {
		spec.Kind = "nat"
		spec.Parent = ""
		spec.AddressSource = "pool"
	}
	if patch.Parent != nil {
		p := strings.TrimSpace(*patch.Parent)
		if isNAT {
			if p != "" && p != cur.Bridge {
				return engine.NetworkSpec{}, fmt.Errorf("cannot change the parent bridge on a NAT bridge network")
			}
		} else {
			spec.Parent = p
		}
	}
	if patch.AddressSource != nil {
		mode := strings.TrimSpace(*patch.AddressSource)
		if isNAT {
			if mode != "" && mode != "pool" {
				return engine.NetworkSpec{}, fmt.Errorf("NAT bridge networks only support pool addressing")
			}
		} else {
			if mode != "dhcp" && mode != "pool" && mode != "static" {
				return engine.NetworkSpec{}, fmt.Errorf("unknown address source %q: want dhcp, pool, or static", mode)
			}
			spec.AddressSource = mode
			if mode == "dhcp" {
				// DHCP cannot carry an IPv6 segment or pool range.
				spec.RangeStart = ""
				spec.RangeEnd = ""
				spec.Subnet6 = ""
				spec.Gateway6 = ""
			} else if mode == "static" {
				spec.RangeStart = ""
				spec.RangeEnd = ""
			}
		}
	}
	if patch.Subnet != nil {
		spec.Subnet = strings.TrimSpace(*patch.Subnet)
	}
	if patch.Gateway != nil {
		spec.Gateway = strings.TrimSpace(*patch.Gateway)
	}
	if patch.RangeStart != nil {
		spec.RangeStart = strings.TrimSpace(*patch.RangeStart)
	}
	if patch.RangeEnd != nil {
		spec.RangeEnd = strings.TrimSpace(*patch.RangeEnd)
	}
	if patch.Subnet6 != nil {
		spec.Subnet6 = strings.TrimSpace(*patch.Subnet6)
		if spec.Subnet6 == "" {
			spec.Gateway6 = ""
		}
	}
	if patch.Gateway6 != nil {
		if spec.Subnet6 != "" {
			spec.Gateway6 = strings.TrimSpace(*patch.Gateway6)
		}
	}
	if patch.MTU != nil {
		mtu := *patch.MTU
		if mtu != 0 && (mtu < 576 || mtu > 9000) {
			return engine.NetworkSpec{}, fmt.Errorf("invalid MTU %d: want 0 (default) or 576-9000", mtu)
		}
		spec.MTU = mtu
	}
	if spec.AddressSource == "pool" && spec.RangeStart != "" && spec.RangeEnd != "" {
		s := net.ParseIP(spec.RangeStart).To4()
		e := net.ParseIP(spec.RangeEnd).To4()
		if s == nil {
			return engine.NetworkSpec{}, fmt.Errorf("invalid rangeStart %q", spec.RangeStart)
		}
		if e == nil {
			return engine.NetworkSpec{}, fmt.Errorf("invalid rangeEnd %q", spec.RangeEnd)
		}
		if bytes.Compare(s, e) > 0 {
			return engine.NetworkSpec{}, fmt.Errorf("rangeStart %s must not be after rangeEnd %s", spec.RangeStart, spec.RangeEnd)
		}
	}
	if isNAT {
		if err := ValidateNATSpec(spec); err != nil {
			return engine.NetworkSpec{}, err
		}
		return spec, nil
	}
	// Validate via Conflist rendering so every create-time rule applies equally.
	if _, err := Conflist(spec); err != nil {
		return engine.NetworkSpec{}, err
	}
	return spec, nil
}

// ValidateNATSpec checks all create and edit constraints on a NAT bridge spec.
func ValidateNATSpec(spec engine.NetworkSpec) error {
	if !hostnet.NameRe.MatchString(spec.Name) {
		return fmt.Errorf("invalid network name %q: letters, digits, dot, dash and underscore only", spec.Name)
	}
	var ipnet *net.IPNet
	if spec.Subnet != "" {
		ip, cidr, err := net.ParseCIDR(spec.Subnet)
		if err != nil || ip.To4() == nil {
			return fmt.Errorf("invalid subnet %q: want an IPv4 CIDR like 10.100.0.0/24", spec.Subnet)
		}
		// The runtime claims the first address as the gateway. On a segment
		// that already exists that address is the router's.
		if !ip.IsPrivate() {
			return fmt.Errorf("%s is not a private range: a network the engine creates must be one it owns (10.x, 172.16-31.x, 192.168.x)", spec.Subnet)
		}
		ipnet = cidr
	}
	if spec.Gateway != "" {
		gw := net.ParseIP(spec.Gateway)
		if gw == nil || gw.To4() == nil {
			return fmt.Errorf("invalid gateway %q: want an IPv4 address like 10.100.0.1", spec.Gateway)
		}
		if ipnet == nil {
			return fmt.Errorf("gateway %s requires a subnet", spec.Gateway)
		}
		if !ipnet.Contains(gw) {
			return fmt.Errorf("gateway %s is not inside %s", spec.Gateway, spec.Subnet)
		}
	}
	if (spec.RangeStart != "") != (spec.RangeEnd != "") {
		return fmt.Errorf("give both ends of the range, or neither")
	}
	if spec.RangeStart != "" {
		if ipnet == nil {
			return fmt.Errorf("give a subnet when setting a range")
		}
		s := net.ParseIP(spec.RangeStart).To4()
		if s == nil {
			return fmt.Errorf("invalid rangeStart %q", spec.RangeStart)
		}
		e := net.ParseIP(spec.RangeEnd).To4()
		if e == nil {
			return fmt.Errorf("invalid rangeEnd %q", spec.RangeEnd)
		}
		if bytes.Compare(s, e) > 0 {
			return fmt.Errorf("rangeStart %s must not be after rangeEnd %s", spec.RangeStart, spec.RangeEnd)
		}
		if !ipnet.Contains(s) {
			return fmt.Errorf("%s is not inside %s", spec.RangeStart, spec.Subnet)
		}
		if !ipnet.Contains(e) {
			return fmt.Errorf("%s is not inside %s", spec.RangeEnd, spec.Subnet)
		}
	}
	if spec.Gateway6 != "" && spec.Subnet6 == "" {
		return fmt.Errorf("IPv6 gateway %s requires an IPv6 subnet", spec.Gateway6)
	}
	if _, err := checkSegment6(spec); err != nil {
		return err
	}
	if spec.MTU != 0 && (spec.MTU < 576 || spec.MTU > 9000) {
		return fmt.Errorf("invalid MTU %d: want 0 (default) or 576-9000", spec.MTU)
	}
	return nil
}

// Edit updates an existing CNI conflist in place, preserving any extra plugins
// beyond plugins[0] (such as dnsname or firewall) and existing metadata.
func Edit(name string, patch EditPatch) error {
	if !hostnet.NameRe.MatchString(name) {
		return fmt.Errorf("invalid network name %q", name)
	}
	path := hostnet.ConflistPath(name)
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("no network %q at %s", name, path)
	}
	cur, ok := hostnet.Parse(name, raw)
	if !ok {
		return fmt.Errorf("could not read network %q at %s", name, path)
	}
	spec, err := MergeSpec(cur, patch)
	if err != nil {
		return err
	}
	rendered, err := Conflist(spec)
	if err != nil {
		return err
	}
	var oldDoc, newDoc map[string]any
	if err := json.Unmarshal(raw, &oldDoc); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if err := json.Unmarshal(rendered, &newDoc); err != nil {
		return err
	}
	// Preserve extra plugins (e.g. dnsname, firewall) if the conflist carried them.
	if oldPlugins, _ := oldDoc["plugins"].([]any); len(oldPlugins) > 1 {
		if newPlugins, _ := newDoc["plugins"].([]any); len(newPlugins) > 0 {
			newDoc["plugins"] = append([]any{newPlugins[0]}, oldPlugins[1:]...)
		}
	}
	// Preserve podman_labels / args if present.
	if args, ok := oldDoc["args"]; ok {
		newDoc["args"] = args
	}
	out, err := json.MarshalIndent(newDoc, "", "  ")
	if err != nil {
		return err
	}
	return writeConflist(path, append(out, '\n'))
}
