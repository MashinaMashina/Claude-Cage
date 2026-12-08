package managedproxy

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
	"go.yaml.in/yaml/v3"
)

// The core accepts a local connection before it dials the node, so whatever
// stops it from reaching the node looks the same to the caller: a connection
// that closes or stays silent. The reason is only in the core's log. Each
// failed dial is classified by the step it stopped at, in the order the core
// takes them.
const (
	// Leaving this machine through the network interface the core is bound to.
	DialStageBind = "bind"
	// Finding the node's address.
	DialStageResolve = "resolve"
	// Reaching the node's port.
	DialStageConnect = "connect"
	// Being accepted by the node: TLS, REALITY or the protocol's own sign-in.
	DialStageHandshake = "handshake"
)

// The hop of the applied route a failure belongs to.
const (
	RouteHopSingle = "single"
	RouteHopRelay  = "relay"
	RouteHopExit   = "exit"
)

// DialFailure is why the core could not reach a node. Stage and Cause are
// fixed words, never text from the log; Hop is empty when the log does not
// name exactly one hop of the applied route. DomainServer marks a failed
// server given by domain name: the core had resolved it before it connected.
type DialFailure struct {
	Stage        string
	Cause        string
	Hop          string
	DomainServer bool
}

// DialFailureMarker prefixes the proxy log record that carries a classified
// failure. Only fixed words follow it, so it survives diagnostic redaction
// while node names and addresses do not.
const DialFailureMarker = "cage-dial-failure="

func (f DialFailure) marker() string {
	marker := DialFailureMarker + f.Stage + "/" + f.Cause
	if f.Hop != "" {
		marker += " hop=" + f.Hop
	}
	if f.DomainServer {
		marker += " server=domain"
	}
	return marker
}

// ParseDialFailure reads a record written by CoreLogStream.
func ParseDialFailure(message string) (DialFailure, bool) {
	rest, ok := strings.CutPrefix(message, DialFailureMarker)
	if !ok {
		return DialFailure{}, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return DialFailure{}, false
	}
	stage, cause, ok := strings.Cut(fields[0], "/")
	failure := DialFailure{Stage: stage, Cause: cause}
	for _, field := range fields[1:] {
		if hop, found := strings.CutPrefix(field, "hop="); found {
			failure.Hop = hop
		}
		failure.DomainServer = failure.DomainServer || field == "server=domain"
	}
	return failure, ok
}

const realityFailure = `reality\b[\s:]*(?:authentication|auth|verification)\s+failed`

var (
	// "[TCP] dial <group> (match <rule>) <source> --> <target> error: <cause>".
	dialFailureLine = regexp.MustCompile(`\[(?:TCP|UDP)\] dial .*? error: (.*)$`)
	// Mihomo's outbounds wrap dial failures as "<server:port> connect error:
	// <cause>"; through dialer-proxy the relay's endpoint is the innermost one.
	dialFailureEndpoint = regexp.MustCompile(`(\S+) connect error:\s*`)
	realityFailureLine  = regexp.MustCompile(`(?i)\b` + realityFailure)
)

// The first rule that matches the cause decides. The operating system's own
// words differ between platforms, and Windows gives them in the system's
// language when it has no English ones, so the frequent failures are listed
// in both and the system call that failed ("bind:") decides where it can.
var dialFailureRules = []struct {
	pattern      *regexp.Regexp
	stage, cause string
}{
	{realityFailureLine, DialStageHandshake, "reality"},
	// Go's TLS: "EncryptedClientHelloConfigList contains no valid configs",
	// "server rejected ECH" and other ECH failures.
	{regexp.MustCompile(`EncryptedClientHello|\bECH\b`), DialStageHandshake, "ech"},

	{regexp.MustCompile(`(?i)couldn't find ip|no such host`), DialStageResolve, "not-found"},
	{regexp.MustCompile(`(?i)dns resolve failed|all DNS requests failed`), DialStageResolve, "unavailable"},

	{regexp.MustCompile(`(?i)no such device|interface not found|no such network interface|addr not found`), DialStageBind, "interface-missing"},
	// Windows words the same refusal differently and also gives it for a
	// node name resolved to 0.0.0.0: InterfaceDialRefused reads that one.
	{regexp.MustCompile(`(?i)can(?:no|')t assign requested address`), DialStageBind, "address-unavailable"},
	{regexp.MustCompile(`\bbind: `), DialStageBind, "refused"},

	{regexp.MustCompile(`(?i)connection refused|actively refused|积极拒绝`), DialStageConnect, "refused"},
	{regexp.MustCompile(`(?i)network is unreachable|no route to host|unreachable network|unreachable host|无法连接的网络|无法连接的主机`), DialStageConnect, "unreachable"},
	{regexp.MustCompile(`(?i)i/o timeout|operation timed out|did not properly respond|没有正确答复`), DialStageConnect, "timeout"},
	{regexp.MustCompile(`(?i)connection reset|forcibly closed|强迫关闭`), DialStageConnect, "reset"},

	{regexp.MustCompile(`(?i)x509: |failed to verify certificate|bad certificate`), DialStageHandshake, "certificate"},
	{regexp.MustCompile(`(?i)first record does not look like a TLS handshake`), DialStageHandshake, "not-tls"},
	{regexp.MustCompile(`(?i)authentication failed|auth failed|unauthorized`), DialStageHandshake, "rejected"},
	{regexp.MustCompile(`(?i)\btls: |remote error: `), DialStageHandshake, "tls"},
	// The port answered, or the protocol has no connection to open first, and
	// the handshake then got no reply in time.
	{regexp.MustCompile(`(?i)context deadline exceeded`), DialStageHandshake, "timeout"},
	{regexp.MustCompile(`\bEOF\b`), DialStageHandshake, "closed"},
}

// ClassifyDialFailure reads one line of the core's log. It reports false for
// lines that are not a failed dial and for causes it does not know.
func ClassifyDialFailure(line string) (DialFailure, bool) {
	cause := ""
	if match := dialFailureLine.FindStringSubmatch(line); match != nil {
		cause = match[1]
		if nested := dialFailureEndpoint.FindAllStringIndex(cause, -1); nested != nil {
			cause = cause[nested[len(nested)-1][1]:]
		}
	} else if !realityFailureLine.MatchString(line) {
		// A REALITY failure is also recognized on its own, as older cores and
		// redacted records write it.
		return DialFailure{}, false
	} else {
		cause = line
	}
	for _, rule := range dialFailureRules {
		if rule.pattern.MatchString(cause) {
			return DialFailure{Stage: rule.stage, Cause: rule.cause}, true
		}
	}
	return DialFailure{}, false
}

// CoreLogStream records the core's output under the "proxy" source. Before
// redaction it classifies each failed dial and maps the failed endpoint to
// its role in the applied route, so a later probe can name the step and the
// hop without the address.
func CoreLogStream(store *diagnostics.Store, profile, level string) *diagnostics.Stream {
	runtimePath := filepath.Join(Dir(profile), "config.yaml")
	return diagnostics.NewStreamWithConsumer(store, "proxy", level, nil, func(line string) bool {
		if failure, ok := ClassifyDialFailure(line); ok {
			failure.Hop = failedHop(line, runtimePath)
			failure.DomainServer = failedServerIsDomain(line)
			_ = store.Record("warn", "proxy", failure.marker())
		}
		return false
	})
}

// failedServerIsDomain reports whether the endpoint the core failed to reach
// names its server by domain, as configured, rather than by address.
func failedServerIsDomain(line string) bool {
	endpoints := dialFailureEndpoint.FindAllStringSubmatch(line, -1)
	if endpoints == nil {
		return false
	}
	host, _, err := net.SplitHostPort(endpoints[len(endpoints)-1][1])
	return err == nil && host != "" && net.ParseIP(host) == nil
}

// failedHop returns "" unless the failed endpoint belongs to exactly one hop
// of the selected route.
func failedHop(line, runtimePath string) string {
	endpoints := dialFailureEndpoint.FindAllStringSubmatch(line, -1)
	if endpoints == nil {
		return ""
	}
	endpoint := endpoints[len(endpoints)-1][1]
	hops := runtimeRouteHops(runtimePath)
	failed, found := -1, 0
	for i, candidates := range hops {
		for _, hop := range candidates {
			if strings.EqualFold(hop, endpoint) {
				failed, found = i, found+1
				break
			}
		}
	}
	switch {
	case found != 1:
		return ""
	case len(hops) == 1:
		return RouteHopSingle
	case failed == len(hops)-1:
		return RouteHopExit
	default:
		return RouteHopRelay
	}
}

// runtimeRouteHops lists the candidate server endpoints for each hop from entry
// to exit of the group's selected node, following dialer-proxy across both
// individual nodes and relay proxy-groups (such as CAGE-RELAY-*).
func runtimeRouteHops(path string) [][]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var config struct {
		Proxies []struct {
			Name   string `yaml:"name"`
			Server string `yaml:"server"`
			Port   any    `yaml:"port"`
			Dialer string `yaml:"dialer-proxy"`
		} `yaml:"proxies"`
		Groups []struct {
			Name    string   `yaml:"name"`
			Proxies []string `yaml:"proxies"`
		} `yaml:"proxy-groups"`
	}
	if yaml.Unmarshal(data, &config) != nil {
		return nil
	}
	type proxyInfo struct {
		endpoint string
		dialer   string
	}
	proxies := make(map[string]proxyInfo, len(config.Proxies))
	for _, p := range config.Proxies {
		proxies[p.Name] = proxyInfo{
			endpoint: net.JoinHostPort(strings.Trim(p.Server, "[]"), fmt.Sprint(p.Port)),
			dialer:   p.Dialer,
		}
	}
	groups := make(map[string][]string, len(config.Groups))
	selected := ""
	for _, group := range config.Groups {
		groups[group.Name] = group.Proxies
		if group.Name == Group && len(group.Proxies) == 1 {
			selected = group.Proxies[0]
		}
	}
	var reversed [][]string
	seen := map[string]bool{}
	for name := selected; name != "" && !seen[name]; {
		seen[name] = true
		if p, ok := proxies[name]; ok {
			reversed = append(reversed, []string{p.endpoint})
			name = p.dialer
			continue
		}
		members, ok := groups[name]
		if !ok {
			break
		}
		var hopEndpoints []string
		next := ""
		haveNext, sameNext := false, true
		for _, member := range members {
			p, ok := proxies[member]
			if !ok {
				continue
			}
			hopEndpoints = append(hopEndpoints, p.endpoint)
			if !haveNext {
				next, haveNext = p.dialer, true
			} else if p.dialer != next {
				sameNext = false
			}
		}
		if len(hopEndpoints) == 0 {
			break
		}
		reversed = append(reversed, hopEndpoints)
		if sameNext {
			name = next
		} else {
			name = ""
		}
	}
	hops := make([][]string, len(reversed))
	for i, candidates := range reversed {
		hops[len(reversed)-1-i] = candidates
	}
	return hops
}
