package cluster

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saiyam1814/kiac/pkg/runtime"
)

const staleResolv = "search example.internal\nnameserver 192.168.64.1\noptions ndots:2 edns0\n"

func movedNode(resolv string) nodeDNSState {
	return nodeDNSState{Resolv: resolv, Gateway: "192.168.65.1", NodeCIDR: "192.168.65.3/24"}
}

func TestDecideNodeDNS(t *testing.T) {
	for _, tc := range []struct {
		name    string
		st      nodeDNSState
		probes  map[string]dnsProbe
		rewrite bool
		warn    bool
		unknown bool
		reason  string
	}{
		{name: "stale gateway healed", st: movedNode(staleResolv),
			probes: map[string]dnsProbe{"192.168.65.1": dnsProbeAnswered}, rewrite: true},
		{name: "a server that answers is never touched", st: movedNode(staleResolv),
			probes: map[string]dnsProbe{"192.168.64.1": dnsProbeAnswered, "192.168.65.1": dnsProbeAnswered}, reason: "answers"},
		{name: "offline: gateway does not answer either", st: movedNode(staleResolv),
			probes: map[string]dnsProbe{}, warn: true, reason: "offline"},
		{name: "probe unavailable", st: movedNode(staleResolv),
			probes: map[string]dnsProbe{"192.168.64.1": dnsProbeUnknown}, unknown: true},
		{name: "explicit public --dns", st: movedNode("nameserver 1.1.1.1\n"),
			probes: map[string]dnsProbe{"192.168.65.1": dnsProbeAnswered}, warn: true, reason: "explicitly configured"},
		{name: "explicit private --dns", st: movedNode("nameserver 10.0.0.53\n"),
			probes: map[string]dnsProbe{"192.168.65.1": dnsProbeAnswered}, warn: true, reason: "explicitly configured"},
		{name: "stale and explicit servers mixed", st: movedNode("nameserver 192.168.64.1\nnameserver 8.8.8.8\n"),
			probes: map[string]dnsProbe{"192.168.65.1": dnsProbeAnswered}, warn: true, reason: "explicitly configured"},
		{name: "gateway on the node's own subnet", st: movedNode("nameserver 192.168.65.1\n"),
			probes: map[string]dnsProbe{}, warn: true, reason: "explicitly configured"},
		{name: "unknown gateway", st: nodeDNSState{Resolv: staleResolv, NodeCIDR: "192.168.65.3/24"},
			probes: map[string]dnsProbe{}, warn: true, reason: "gateway is unknown"},
		{name: "no nameserver lines", st: movedNode("search example.internal\n"),
			probes: map[string]dnsProbe{}, reason: "no nameserver"},
		{name: "IPv6 nameserver left alone", st: movedNode("nameserver fd00::1\n"),
			probes: map[string]dnsProbe{"192.168.65.1": dnsProbeAnswered}, warn: true, reason: "explicitly configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decideNodeDNS(tc.st, tc.probes)
			if d.Rewrite != tc.rewrite || d.Warn != tc.warn || d.Unknown != tc.unknown {
				t.Fatalf("decision = %+v, want rewrite=%v warn=%v unknown=%v", d, tc.rewrite, tc.warn, tc.unknown)
			}
			if !strings.Contains(d.Reason, tc.reason) {
				t.Fatalf("reason %q does not mention %q", d.Reason, tc.reason)
			}
			if d.Rewrite != (d.Content != "") {
				t.Fatalf("content must be set exactly when rewriting: %+v", d)
			}
		})
	}
}

func TestRewriteNameserversKeepsSearchAndOptions(t *testing.T) {
	got := rewriteNameservers(staleResolv+"nameserver 192.168.63.1\n", "192.168.65.1", []string{"192.168.64.1", "192.168.63.1"}, "192.168.65.0/24")
	want := "# kiac resume: replaced stale vmnet gateway 192.168.64.1, 192.168.63.1 with 192.168.65.1 (node subnet 192.168.65.0/24)\n" +
		"search example.internal\nnameserver 192.168.65.1\noptions ndots:2 edns0\n"
	if got != want {
		t.Fatalf("rewrite =\n%s\nwant\n%s", got, want)
	}
	// Healing again (the subnet moved twice) must not stack comments.
	again := rewriteNameservers(got, "192.168.66.1", []string{"192.168.65.1"}, "192.168.66.0/24")
	if strings.Count(again, resolvHealComment) != 1 || !strings.Contains(again, "nameserver 192.168.66.1") {
		t.Fatalf("second heal =\n%s", again)
	}
}

func TestClassifyNslookup(t *testing.T) {
	for out, want := range map[string]dnsProbe{
		"Server:\t192.168.65.1\nName:\tkubernetes.io\nAddress: 1.2.3.4\nKIAC_DNS_RC=0": dnsProbeAnswered,
		"** server can't find kubernetes.io: NXDOMAIN\nKIAC_DNS_RC=1":                  dnsProbeAnswered,
		"** server can't find kubernetes.io: SERVFAIL\nKIAC_DNS_RC=1":                  dnsProbeAnswered,
		";; connection timed out; no servers could be reached\nKIAC_DNS_RC=1":          dnsProbeNoAnswer,
		"KIAC_DNS_RC=124": dnsProbeNoAnswer,
		"** server can't find kubernetes.io: REFUSED\nKIAC_DNS_RC=1":           dnsProbeNoAnswer,
		"nslookup: write to '192.168.64.1': Connection refused\nKIAC_DNS_RC=1": dnsProbeNoAnswer,
		"KIAC_DNS_NO_NSLOOKUP": dnsProbeUnknown,
	} {
		if got := classifyNslookup(out); got != want {
			t.Errorf("classify(%q) = %v, want %v", out, got, want)
		}
	}
}

func TestParseNodeDNSState(t *testing.T) {
	out := staleResolv + nodeDNSRouteMarker + "\n" +
		"default via 192.168.65.1 dev eth0 proto dhcp src 192.168.65.3 metric 100\n" +
		nodeDNSAddrMarker + "\n" +
		"3: cni0    inet 10.42.0.1/24 brd 10.42.0.255 scope global cni0\\       valid_lft forever\n" +
		"2: eth0    inet 192.168.65.3/24 brd 192.168.65.255 scope global eth0\\       valid_lft forever\n"
	st, err := parseNodeDNSState(out)
	if err != nil {
		t.Fatal(err)
	}
	want := nodeDNSState{Resolv: staleResolv, Gateway: "192.168.65.1", NodeCIDR: "192.168.65.3/24"}
	if st != want {
		t.Fatalf("state = %+v, want %+v (CNI bridges must not win)", st, want)
	}
	if _, err := parseNodeDNSState("garbage"); err == nil {
		t.Fatal("unparseable output accepted")
	}
}

// dnsNodeRuntime fakes nodes whose resolv.conf points at a moved gateway.
type dnsNodeRuntime struct {
	runtime.HostRuntime
	mu       sync.Mutex
	resolv   map[string]string
	answers  map[string]bool // nameserver -> answers
	written  map[string]string
	kubectls []string
}

func (r *dnsNodeRuntime) ExecTimeout(node string, _ time.Duration, command ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	joined := strings.Join(command, " ")
	switch {
	case strings.Contains(joined, nodeDNSRouteMarker):
		return r.resolv[node] + nodeDNSRouteMarker + "\ndefault via 192.168.65.1 dev eth0\n" + nodeDNSAddrMarker +
			"\n2: eth0    inet 192.168.65.3/24 brd 192.168.65.255 scope global eth0\n", nil
	case strings.Contains(joined, "nslookup kubernetes.io"):
		server := strings.Fields(joined[strings.Index(joined, "nslookup kubernetes.io"):])[2]
		if r.answers[server] {
			return "Name: kubernetes.io\nKIAC_DNS_RC=0", nil
		}
		return ";; connection timed out; no servers could be reached\nKIAC_DNS_RC=1", nil
	case command[0] == "kubectl":
		r.kubectls = append(r.kubectls, joined)
		return "deployment.apps/coredns restarted", nil
	}
	return "", fmt.Errorf("unexpected command %v", command)
}

func (r *dnsNodeRuntime) ExecStdinTimeout(node string, _ time.Duration, in io.Reader, command ...string) error {
	raw, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	if !strings.Contains(strings.Join(command, " "), "cat > /etc/resolv.conf") || !strings.Contains(strings.Join(command, " "), nodeDNSBackup) {
		return fmt.Errorf("resolv.conf must be rewritten in place with a backup: %v", command)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.written[node] = string(raw)
	return nil
}

func TestHealNodeDNSRewritesStaleNodesAndRestartsCoreDNS(t *testing.T) {
	rt := &dnsNodeRuntime{
		resolv:  map[string]string{"kiac-dev-control-plane": staleResolv, "kiac-dev-worker-1": "nameserver 192.168.65.1\n"},
		answers: map[string]bool{"192.168.65.1": true},
		written: map[string]string{},
	}
	healed, warnings := (&Manager{rt: rt}).healNodeDNS("kiac-dev-control-plane", "k3s",
		[]string{"kiac-dev-control-plane", "kiac-dev-worker-1"})
	if len(healed) != 1 || len(warnings) != 0 {
		t.Fatalf("healed = %q, warnings = %q", healed, warnings)
	}
	got, ok := rt.written["kiac-dev-control-plane"]
	if !ok || !strings.Contains(got, "nameserver 192.168.65.1") || !strings.Contains(got, "search example.internal") {
		t.Fatalf("control plane resolv.conf = %q", got)
	}
	if _, touched := rt.written["kiac-dev-worker-1"]; touched {
		t.Fatal("healthy worker was rewritten")
	}
	want := "kubectl --kubeconfig " + k3sKubeconfig + " -n kube-system rollout restart deployment/coredns"
	if !slices.Equal(rt.kubectls, []string{want}) {
		t.Fatalf("kubectl calls = %q, want one CoreDNS restart", rt.kubectls)
	}

	// Nothing stale: no write and no restart.
	rt.written, rt.kubectls = map[string]string{}, nil
	rt.resolv["kiac-dev-control-plane"] = "nameserver 192.168.65.1\n"
	if healed, _ := (&Manager{rt: rt}).healNodeDNS("kiac-dev-control-plane", "k3s", []string{"kiac-dev-control-plane"}); len(healed) != 0 || len(rt.kubectls) != 0 {
		t.Fatalf("healthy cluster changed: healed %q, kubectl %q", healed, rt.kubectls)
	}
}

func TestVerifyNodesDNSFailsWhenResumeWouldHeal(t *testing.T) {
	rt := &dnsNodeRuntime{
		resolv:  map[string]string{"kiac-dev-control-plane": staleResolv, "kiac-dev-worker-1": "nameserver 192.168.65.1\n"},
		answers: map[string]bool{"192.168.65.1": true},
		written: map[string]string{},
	}
	var report VerificationReport
	(&Manager{rt: rt}).verifyNodesDNS(&report, "dev", []runtime.Info{
		{Name: "kiac-dev-control-plane", Status: "running"},
		{Name: "kiac-dev-worker-1", Status: "running"},
		{Name: "kiac-dev-gpu-1", Status: "running", Backend: runtime.BackendKrunkit},
		{Name: "kiac-dev-worker-2", Status: "stopped"},
	})
	if len(report.Checks) != 2 {
		t.Fatalf("checks = %+v, want running apple/container nodes only", report.Checks)
	}
	cp, worker := report.Checks[0], report.Checks[1]
	if cp.ID != "network.node-dns.control-plane" || cp.Status != VerificationFail || cp.Hint != "run: kiac resume cluster --name dev" {
		t.Fatalf("control plane check = %+v", cp)
	}
	if worker.Status != VerificationPass {
		t.Fatalf("worker check = %+v", worker)
	}
	if len(rt.written) != 0 {
		t.Fatal("verify changed a node")
	}
}
