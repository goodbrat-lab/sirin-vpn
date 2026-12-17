package main

import (
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
)

// DeviceRule задаёт индивидуальную политику маршрутизации для устройства домашней сети по MAC-адресу.
type DeviceRule struct {
	MAC    string `toml:"mac" json:"mac"`
	Name   string `toml:"name,omitempty" json:"name,omitempty"`
	Policy string `toml:"policy" json:"policy"` // "default" | "vpn" | "direct"
}

// LANDevice объединяет обнаруженное в домашней сети устройство (DHCP/ARP) и его политику Sirin.
type LANDevice struct {
	MAC    string `json:"mac"`
	IP     string `json:"ip"`
	Name   string `json:"name"`
	Online bool   `json:"online"`
	Policy string `json:"policy"` // "default" | "vpn" | "direct"
}

var (
	dhcpLeasesPath = "/tmp/dhcp.leases"
	procNetARPPath = "/proc/net/arp"
)

func normalizeMAC(raw string) (string, error) {
	hw, err := net.ParseMAC(strings.TrimSpace(raw))
	if err != nil || len(hw) != 6 {
		return "", fmt.Errorf("некорректный MAC-адрес: %q", raw)
	}
	return strings.ToLower(hw.String()), nil
}

func normalizeDevicePolicy(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case "", "default":
		return "default", nil
	case "vpn", "direct":
		return p, nil
	default:
		return "", fmt.Errorf("неизвестная политика устройства: %q (ожидается default|vpn|direct)", raw)
	}
}

// DiscoverLANDevices собирает устройства домашней сети из /tmp/dhcp.leases и /proc/net/arp,
// объединяя их с сохранёнными правилами DeviceRules из client.toml.
func DiscoverLANDevices(rules []DeviceRule, lanIface string) []LANDevice {
	byMAC := make(map[string]*LANDevice)

	// 1. Читаем /tmp/dhcp.leases: <expiry> <mac> <ip> <hostname> <client-id>
	if data, err := os.ReadFile(dhcpLeasesPath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			mac, err := normalizeMAC(fields[1])
			if err != nil {
				continue
			}
			name := fields[3]
			if name == "*" {
				name = ""
			}
			byMAC[mac] = &LANDevice{
				MAC:    mac,
				IP:     fields[2],
				Name:   name,
				Online: true,
				Policy: "default",
			}
		}
	}

	// 2. Дополняем из /proc/net/arp (если устройство со статическим IP)
	if data, err := os.ReadFile(procNetARPPath); err == nil {
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if i == 0 {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 6 {
				continue
			}
			if lanIface != "" && fields[5] != lanIface {
				continue
			}
			if fields[2] == "0x0" {
				continue
			}
			mac, err := normalizeMAC(fields[3])
			if err != nil || mac == "00:00:00:00:00:00" {
				continue
			}
			if dev, ok := byMAC[mac]; ok {
				if dev.IP == "" {
					dev.IP = fields[0]
				}
				dev.Online = true
			} else {
				byMAC[mac] = &LANDevice{
					MAC:    mac,
					IP:     fields[0],
					Name:   "",
					Online: true,
					Policy: "default",
				}
			}
		}
	}

	// 3. Накладываем сохранённые правила из client.toml
	for _, r := range rules {
		mac, err := normalizeMAC(r.MAC)
		if err != nil {
			continue
		}
		pol, err := normalizeDevicePolicy(r.Policy)
		if err != nil {
			continue
		}
		if dev, ok := byMAC[mac]; ok {
			dev.Policy = pol
			if strings.TrimSpace(r.Name) != "" && dev.Name == "" {
				dev.Name = strings.TrimSpace(r.Name)
			}
		} else if pol != "default" {
			byMAC[mac] = &LANDevice{
				MAC:    mac,
				IP:     "—",
				Name:   strings.TrimSpace(r.Name),
				Online: false,
				Policy: pol,
			}
		}
	}

	out := make([]LANDevice, 0, len(byMAC))
	for _, d := range byMAC {
		if d.Name == "" {
			d.Name = d.IP
		}
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Online != out[j].Online {
			return out[i].Online
		}
		if out[i].Policy != out[j].Policy {
			return out[i].Policy != "default"
		}
		return out[i].IP < out[j].IP
	})
	return out
}
