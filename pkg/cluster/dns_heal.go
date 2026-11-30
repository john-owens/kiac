package cluster

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/saiyam1814/kiac/pkg/runtime"
	"github.com/saiyam1814/kiac/pkg/ui"
)

// Node DNS after the vmnet subnet moves.
//
// Without --dns, apple/container pins the network gateway as the node's
// nameserver when the VM is created. After a host reboot vmnet can move the
// default network to a new subnet (192.168.64.0/24 -> 192.168.65.0/24), and
// the node's resolv.conf keeps pointing at a gateway that no longer answers,
// so every external lookup in the cluster fails. Resume rewrites such a
// stale gateway to the node's current gateway, but only when nothing in
// resolv.conf answers and the new gateway does.

type dnsProbe int

const (
	// dnsProbeNoAnswer is the zero value, so an unprobed server never
	// counts as healthy.
	dnsProbeNoAnswer dnsProbe = iota
	dnsProbeAnswered
	dnsProbeUnknown // the node has no nslookup; nothing can be concluded
)

// nodeDNSState is what one bounded exec reads from a node.
type nodeDNSState struct {
	Resolv   string // /etc/resolv.conf as-is
	Gateway  string // IPv4 default gateway
	NodeCIDR string // the default interface's IPv4 address, e.g. 192.168.65.3/24
}

type dnsDecision struct {
	Rewrite bool     // replace Stale with the gateway; Content is the new file
	Warn    bool     // DNS is broken but resume will not touch it
	Unknown bool     // could not be probed; nothing was concluded
	Stale   []string // nameservers that look like an old vmnet gateway
	Reason  string
	Content string
}

// decideNodeDNS is the pure healing rule.
func decideNodeDNS(st nodeDNSState, probes map[string]dnsProbe) dnsDecision {
	servers := resolvNameservers(st.Resolv)
	if len(servers) == 0 {
		return dnsDecision{Reason: "resolv.conf lists no nameserver"}
	}
	unknown := false
	for _, ns := range servers {
		switch probes[ns] {
		case dnsProbeAnswered:
			return dnsDecision{Reason: ns + " answers"} // healthy: never touch
		case dnsProbeUnknown:
			unknown = true
		}
	}
	if unknown {
		return dnsDecision{Unknown: true, Reason: "could not probe the node's nameservers (no nslookup)"}
	}
	none := "no nameserver answers (" + strings.Join(servers, ", ") + ")"
	_, nodeNet, _ := net.ParseCIDR(st.NodeCIDR)
	gw := net.ParseIP(st.Gateway).To4()
	if gw == nil || nodeNet == nil || !nodeNet.Contains(gw) {
		return dnsDecision{Warn: true, Reason: none + " and the node's gateway is unknown"}
	}
	var stale []string
	for _, ns := range servers {
		if looksLikeStaleVMNetGateway(ns, nodeNet) {
			stale = append(stale, ns)
		}
	}
	if len(stale) != len(servers) {
		return dnsDecision{Warn: true, Reason: none + "; they look explicitly configured (--dns), so resume leaves them alone"}
	}
	if probes[gw.String()] != dnsProbeAnswered {
		return dnsDecision{Warn: true, Stale: stale, Reason: none + " and the gateway " + gw.String() + " does not answer either (offline?)"}
	}
	return dnsDecision{
		Rewrite: true,
		Stale:   stale,
		Content: rewriteNameservers(st.Resolv, gw.String(), stale, nodeNet.String()),
		Reason:  fmt.Sprintf("nameserver %s is a stale vmnet gateway; the node is on %s, whose gateway %s answers", strings.Join(stale, ", "), nodeNet, gw),
	}
}

// looksLikeStaleVMNetGateway recognises an old vmnet gateway by its shape:
// a private IPv4 .1 address outside the node's current subnet. Anything
// else (public resolvers, IPv6, a gateway on the node's own subnet) is left
// alone.
func looksLikeStaleVMNetGateway(ns string, nodeNet *net.IPNet) bool {
	ip := net.ParseIP(ns).To4()
	return ip != nil && ip.IsPrivate() && ip[3] == 1 && !nodeNet.Contains(ip)
}

// resolvNameservers lists the parseable nameserver addresses in file order.
func resolvNameservers(resolv string) []string {
	var out []string
	for _, line := range strings.Split(resolv, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "nameserver" {
			if ip := net.ParseIP(f[1]); ip != nil {
				out = append(out, ip.String())
			}
		}
	}
	return out
}

const resolvHealComment = "# kiac resume: replaced stale vmnet gateway"

// rewriteNameservers swaps the stale nameserver lines for one gateway line
// and keeps search, options, and everything else as it was.
func rewriteNameservers(resolv, gateway string, stale []string, nodeCIDR string) string {
	isStale := map[string]bool{}
	for _, ns := range stale {
		isStale[ns] = true
	}
	var body []string
	placed := false
	for _, line := range strings.Split(strings.TrimRight(resolv, "\n"), "\n") {
		if strings.HasPrefix(line, resolvHealComment) {
			continue // replaced below, so repeated heals do not pile up
		}
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "nameserver" {
			if ip := net.ParseIP(f[1]); ip != nil && isStale[ip.String()] {
				if !placed {
					body = append(body, "nameserver "+gateway)
					placed = true
				}
				continue
			}
		}
		body = append(body, line)
	}
	comment := fmt.Sprintf("%s %s with %s (node subnet %s)", resolvHealComment, strings.Join(stale, ", "), gateway, nodeCIDR)
	return comment + "\n" + strings.Join(body, "\n") + "\n"
}

const (
	nodeDNSRouteMarker = "---kiac-route---"
	nodeDNSAddrMarker  = "---kiac-addr---"
	nodeDNSReadScript  = "cat /etc/resolv.conf; echo " + nodeDNSRouteMarker + "; ip -4 route show default; echo " + nodeDNSAddrMarker + "; ip -4 -o addr show scope global"
	nodeDNSBackup      = "/etc/resolv.conf.kiac-bak"
	nodeDNSProbeWait   = 4 * time.Second
)

// parseNodeDNSState splits the read script's output. The address comes from
// the default route's interface: k3s nodes also carry global CNI bridges.
func parseNodeDNSState(out string) (nodeDNSState, error) {
	resolv, rest, ok := strings.Cut(out, nodeDNSRouteMarker+"\n")
	if !ok {
		return nodeDNSState{}, fmt.Errorf("unexpected node network output")
	}
	route, addrs, _ := strings.Cut(rest, nodeDNSAddrMarker)
	st := nodeDNSState{Resolv: resolv}
	dev := ""
	for _, line := range strings.Split(route, "\n") {
		f := strings.Fields(line)
		for i := 0; i+1 < len(f); i++ {
			switch f[i] {
			case "via":
				if st.Gateway == "" {
					st.Gateway = f[i+1]
				}
			case "dev":
				if dev == "" {
					dev = f[i+1]
				}
			}
		}
	}
	first := ""
	for _, line := range strings.Split(addrs, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[2] != "inet" {
			continue
		}
		if first == "" {
			first = f[3]
		}
		if f[1] == dev {
			st.NodeCIDR = f[3]
			break
		}
	}
	if st.NodeCIDR == "" {
		st.NodeCIDR = first
	}
	return st, nil
}

// nodeDNSProbeScript asks server for a public name. The exit status is
// echoed because nslookup exits non-zero on NXDOMAIN, which still proves
// the server answers.
func nodeDNSProbeScript(server string) string {
	return fmt.Sprintf("command -v nslookup >/dev/null 2>&1 || { echo KIAC_DNS_NO_NSLOOKUP; exit 0; }; "+
		"timeout %d nslookup kubernetes.io %s 2>&1; echo KIAC_DNS_RC=$?", int(nodeDNSProbeWait.Seconds()), server)
}

// classifyNslookup turns probe output into a verdict. Any reply counts as
// an answer, NXDOMAIN and SERVFAIL included; a timeout or refusal does not.
func classifyNslookup(out string) dnsProbe {
	if strings.Contains(out, "KIAC_DNS_NO_NSLOOKUP") {
		return dnsProbeUnknown
	}
	if strings.Contains(out, "KIAC_DNS_RC=0") {
		return dnsProbeAnswered
	}
	lower := strings.ToLower(out)
	for _, noAnswer := range []string{"refused", "timed out", "no servers could be reached", "kiac_dns_rc=124"} {
		if strings.Contains(lower, noAnswer) {
			return dnsProbeNoAnswer
		}
	}
	for _, answer := range []string{"nxdomain", "servfail", "can't find"} {
		if strings.Contains(lower, answer) {
			return dnsProbeAnswered
		}
	}
	return dnsProbeNoAnswer
}

func (m *Manager) probeNodeDNS(node, server string) dnsProbe {
	out, err := m.rt.ExecTimeout(node, nodeDNSProbeWait+2*time.Second, "sh", "-c", nodeDNSProbeScript(server))
	if err != nil && !strings.Contains(out, "KIAC_DNS") {
		return dnsProbeNoAnswer
	}
	return classifyNslookup(out)
}

// inspectNodeDNS reads one node and applies the rule. Servers are probed
// concurrently and the gateway only when none answers, so a broken node
// costs about two probe timeouts.
func (m *Manager) inspectNodeDNS(node string) (dnsDecision, error) {
	out, err := m.rt.ExecTimeout(node, 10*time.Second, "sh", "-c", nodeDNSReadScript)
	if err != nil {
		return dnsDecision{}, fmt.Errorf("reading node DNS: %w", err)
	}
	st, err := parseNodeDNSState(out)
	if err != nil {
		return dnsDecision{}, err
	}
	servers := resolvNameservers(st.Resolv)
	probes := make(map[string]dnsProbe, len(servers)+1)
	results := make([]dnsProbe, len(servers))
	_ = inParallel(len(servers), func(i int) error {
		results[i] = m.probeNodeDNS(node, servers[i])
		return nil
	})
	answered := false
	for i, ns := range servers {
		probes[ns] = results[i]
		answered = answered || results[i] != dnsProbeNoAnswer
	}
	if gw := net.ParseIP(st.Gateway).To4(); !answered && gw != nil {
		if _, seen := probes[gw.String()]; !seen {
			probes[gw.String()] = m.probeNodeDNS(node, gw.String())
		}
	}
	return decideNodeDNS(st, probes), nil
}

// healNodeDNS rewrites stale nameservers in place (/etc/resolv.conf can be
// a bind mount), keeping a one-time backup, then restarts CoreDNS because
// pods copy the node's DNS file when they start. It reports what it did and
// returns warnings rather than errors: DNS healing never fails a resume.
func (m *Manager) healNodeDNS(cp, distro string, nodes []string) (healed, warnings []string) {
	decisions := make([]dnsDecision, len(nodes))
	errs := make([]error, len(nodes))
	_ = inParallel(len(nodes), func(i int) error {
		d, err := m.inspectNodeDNS(nodes[i])
		if err == nil && d.Rewrite {
			script := fmt.Sprintf("set -e; [ -e %[1]s ] || cp /etc/resolv.conf %[1]s; cat > /etc/resolv.conf", nodeDNSBackup)
			if werr := m.rt.ExecStdinTimeout(nodes[i], 10*time.Second, strings.NewReader(d.Content), "sh", "-c", script); werr != nil {
				err = fmt.Errorf("rewriting resolv.conf: %w", werr)
			}
		}
		decisions[i], errs[i] = d, err
		return nil
	})
	for i, node := range nodes {
		switch {
		case errs[i] != nil:
			warnings = append(warnings, fmt.Sprintf("node DNS on %s not checked: %v", node, errs[i]))
		case decisions[i].Rewrite:
			healed = append(healed, fmt.Sprintf("%s: %s", node, decisions[i].Reason))
		case decisions[i].Warn:
			warnings = append(warnings, fmt.Sprintf("node DNS on %s: %s", node, decisions[i].Reason))
		}
	}
	if len(healed) > 0 {
		if _, err := m.diagnosticKubectl(cp, distro, 30*time.Second, "-n", "kube-system", "rollout", "restart", "deployment/coredns"); err != nil {
			warnings = append(warnings, fmt.Sprintf("node DNS healed, but restarting CoreDNS failed (%v); run: kubectl -n kube-system rollout restart deployment/coredns", err))
		}
	}
	return healed, warnings
}

// healNodeDNSStep is the resume step; it only ever prints.
func (m *Manager) healNodeDNSStep(cp, distro string, nodes []string) {
	var healed, warnings []string
	_ = ui.Step("Checking node DNS", func() error {
		healed, warnings = m.healNodeDNS(cp, distro, nodes)
		return nil
	})
	for _, h := range healed {
		ui.Infof("healed node DNS on %s; CoreDNS restarted", h)
	}
	for _, w := range warnings {
		ui.Warnf("%s", w)
	}
}

// verifyNodesDNS reports each running apple/container node's DNS as
// network.node-dns.<node>, probing nodes concurrently. A node fails when
// resume would heal it and warns when DNS is broken for another reason;
// verify never changes the node. krunkit GPU VMs keep their own DNS.
func (m *Manager) verifyNodesDNS(report *VerificationReport, name string, infos []runtime.Info) {
	var nodes []string
	for _, info := range infos {
		if strings.EqualFold(info.Status, "running") && info.Backend != runtime.BackendKrunkit {
			nodes = append(nodes, info.Name)
		}
	}
	decisions := make([]dnsDecision, len(nodes))
	errs := make([]error, len(nodes))
	_ = inParallel(len(nodes), func(i int) error {
		decisions[i], errs[i] = m.inspectNodeDNS(nodes[i])
		return nil
	})
	for i, node := range nodes {
		addNodeDNSCheck(report, name, strings.TrimPrefix(node, prefix(name)), node, decisions[i], errs[i])
	}
}

func addNodeDNSCheck(report *VerificationReport, name, short, node string, d dnsDecision, err error) {
	id := "network.node-dns." + short
	label := "node DNS: " + node
	switch {
	case err != nil:
		report.add(VerificationWarn, id, label, compactError(err), "")
	case d.Rewrite:
		report.add(VerificationFail, id, label, d.Reason, "run: kiac resume cluster --name "+name)
	case d.Warn:
		report.add(VerificationWarn, id, label, d.Reason, "")
	case d.Unknown:
		report.add(VerificationSkip, id, label, d.Reason, "")
	default:
		report.add(VerificationPass, id, label, d.Reason, "")
	}
}
