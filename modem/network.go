package modem

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

var usbInterfaceRe = regexp.MustCompile(`^(eth[1-9][0-9]*|usb[0-9]+|enx[0-9a-fA-F]+)$`)

// NetworkManager abstracts Linux interface, DHCP, and policy-based routing commands.
type NetworkManager interface {
	WakeAllInterfaces(ctx context.Context) error
	WakeMissingInterfaces(ctx context.Context) error
	RecoverInterface(ctx context.Context, gatewayIP, tableName string) (localIP string, err error)
}

// CommandRunner executes an external command without a shell.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// LinuxNetworkManager manages USB modem interfaces and Linux policy-based routing
// using direct exec.CommandContext calls (no shell interpolation).
type LinuxNetworkManager struct {
	Run        CommandRunner
	CmdTimeout time.Duration
	PollDelay  time.Duration
}

// NewLinuxNetworkManager returns a production LinuxNetworkManager.
func NewLinuxNetworkManager() *LinuxNetworkManager {
	return &LinuxNetworkManager{
		Run:        defaultCommandRunner,
		CmdTimeout: 15 * time.Second,
		PollDelay:  2 * time.Second,
	}
}

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func (n *LinuxNetworkManager) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	timeout := n.CmdTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	runner := n.Run
	if runner == nil {
		runner = defaultCommandRunner
	}
	return runner(cmdCtx, name, args...)
}

// ParseUSBInterfaces extracts USB modem network interface names from `ip -o link show`.
func ParseUSBInterfaces(output string) []string {
	var ifaces []string
	for _, line := range strings.Split(output, "\n") {
		parts := strings.SplitN(line, ": ", 3)
		if len(parts) < 2 {
			continue
		}
		name := strings.SplitN(strings.TrimSpace(parts[1]), "@", 2)[0]
		if usbInterfaceRe.MatchString(name) {
			ifaces = append(ifaces, name)
		}
	}
	return ifaces
}

// FindInterfaceBySubnet parses `ip -4 -o addr show` output to find the interface and IPv4
// address matching the given /24 prefix (e.g. "192.168.69.").
func FindInterfaceBySubnet(output, subnet string) (localIP, iface string, ok bool) {
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		// Expected format: <idx>: <iface> inet <ip>/<prefix> ...
		if len(fields) < 4 || fields[2] != "inet" {
			continue
		}
		ip := strings.SplitN(fields[3], "/", 2)[0]
		if strings.HasPrefix(ip, subnet) {
			return ip, fields[1], true
		}
	}
	return "", "", false
}

// HasRule checks whether `ip rule show` output already contains a rule for localIP and tableName.
func HasRule(output, localIP, tableName string) bool {
	needleFrom := "from " + localIP
	needleTable := "lookup " + tableName
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, needleFrom) && strings.Contains(line, needleTable) {
			return true
		}
	}
	return false
}

func (n *LinuxNetworkManager) listUSBInterfaces(ctx context.Context) ([]string, error) {
	out, err := n.run(ctx, "ip", "-o", "link", "show")
	if err != nil {
		return nil, fmt.Errorf("ip link show: %w", err)
	}
	return ParseUSBInterfaces(string(out)), nil
}

// WakeAllInterfaces brings up all detected USB modem interfaces and requests a DHCP lease.
func (n *LinuxNetworkManager) WakeAllInterfaces(ctx context.Context) error {
	ifaces, err := n.listUSBInterfaces(ctx)
	if err != nil {
		return err
	}
	for _, iface := range ifaces {
		_, _ = n.run(ctx, "ip", "link", "set", "dev", iface, "up")
		_, _ = n.run(ctx, "dhclient", "-1", iface)
	}
	return nil
}

// WakeMissingInterfaces brings up USB modem interfaces and runs `dhclient -1`
// only on those that do not yet have an IPv4 address.
func (n *LinuxNetworkManager) WakeMissingInterfaces(ctx context.Context) error {
	ifaces, err := n.listUSBInterfaces(ctx)
	if err != nil {
		return err
	}
	for _, iface := range ifaces {
		_, _ = n.run(ctx, "ip", "link", "set", "dev", iface, "up")
		addrOut, _ := n.run(ctx, "ip", "-4", "-o", "addr", "show", "dev", iface)
		if !strings.Contains(string(addrOut), "inet ") {
			_, _ = n.run(ctx, "dhclient", "-1", iface)
		}
	}
	return nil
}

// RecoverInterface discovers the modem's local IP/interface and updates its
// policy-based routing table using `ip route replace` and idempotent `ip rule add`.
func (n *LinuxNetworkManager) RecoverInterface(ctx context.Context, gatewayIP, tableName string) (string, error) {
	subnet := gatewaySubnet(gatewayIP)

	// Best-effort wake & DHCP refresh for this subnet's interface (or any USB interface if not yet assigned).
	ifaces, _ := n.listUSBInterfaces(ctx)
	for _, iface := range ifaces {
		_, _ = n.run(ctx, "ip", "link", "set", "dev", iface, "up")
	}

	addrOut, _ := n.run(ctx, "ip", "-4", "-o", "addr", "show")
	if _, iface, ok := FindInterfaceBySubnet(string(addrOut), subnet); ok {
		_, _ = n.run(ctx, "dhclient", "-1", iface)
	} else {
		for _, iface := range ifaces {
			_, _ = n.run(ctx, "dhclient", "-1", iface)
		}
	}

	localIP, iface, err := n.discoverInterface(ctx, subnet)
	if err != nil {
		return "", err
	}

	if out, err := n.run(ctx, "ip", "route", "replace", "default", "via", gatewayIP, "dev", iface, "table", tableName); err != nil {
		return "", fmt.Errorf("ip route replace (table %s): %w (%s)", tableName, err, strings.TrimSpace(string(out)))
	}

	rulesOut, err := n.run(ctx, "ip", "rule", "show")
	if err != nil || !HasRule(string(rulesOut), localIP, tableName) {
		if out, err := n.run(ctx, "ip", "rule", "add", "from", localIP, "table", tableName); err != nil {
			// Ignore "File exists" in case of concurrent rule insertion.
			if !strings.Contains(string(out), "File exists") {
				return "", fmt.Errorf("ip rule add (table %s): %w (%s)", tableName, err, strings.TrimSpace(string(out)))
			}
		}
	}

	return localIP, nil
}

func (n *LinuxNetworkManager) discoverInterface(ctx context.Context, subnet string) (localIP, iface string, err error) {
	pollDelay := n.PollDelay
	if pollDelay <= 0 {
		pollDelay = 2 * time.Second
	}
	for i := 0; i < 5; i++ {
		out, err := n.run(ctx, "ip", "-4", "-o", "addr", "show")
		if err == nil {
			if ip, ifName, ok := FindInterfaceBySubnet(string(out), subnet); ok {
				return ip, ifName, nil
			}
		}
		if i < 4 {
			if err := sleepCtx(ctx, pollDelay); err != nil {
				return "", "", err
			}
		}
	}
	return "", "", fmt.Errorf("no interface found for subnet %s after 5 attempts", subnet)
}

func gatewaySubnet(gatewayIP string) string {
	lastDot := strings.LastIndex(gatewayIP, ".")
	if lastDot == -1 {
		return gatewayIP
	}
	return gatewayIP[:lastDot+1]
}
