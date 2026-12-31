package ssl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Jinnrry/pmail/config"
	"github.com/go-acme/lego/v4/acme"
)

// Mirror lego v4.35's resolver aggregate, including typed children whose
// unwrap order need not match the sorted display order.
type solverFixture map[string]error

func (s solverFixture) Error() string {
	var names []string
	for name := range s {
		names = append(names, name)
	}
	sort.Strings(names)
	var text strings.Builder
	text.WriteString(legoSolverErrors)
	for _, name := range names {
		fmt.Fprintf(&text, "[%s] %s\n", name, s[name])
	}
	return text.String()
}
func (s solverFixture) Unwrap() []error {
	var children []error
	for _, err := range s {
		children = append(children, err)
	}
	slices.SortFunc(children, func(a, b error) int { return strings.Compare(b.Error(), a.Error()) })
	return children
}

func httpNotFound(name string) error {
	return fmt.Errorf("invalid authorization: %w", &acme.ProblemDetails{
		Type: acmeProblem + "unauthorized", HTTPStatus: 403,
		Detail: "192.0.2.1: Invalid response from http://" + name + "/.well-known/acme-challenge/secret-token: 404",
	})
}

func issueWith(fn issuer) func(func(issuer) (CheckResult, error)) (CheckResult, error) {
	return func(run func(issuer) (CheckResult, error)) (CheckResult, error) { return run(fn) }
}

func fixturePair(now time.Time, days int, names []string) *tls.Certificate {
	return &tls.Certificate{Leaf: &x509.Certificate{DNSNames: slices.Clone(names), NotBefore: now.Add(-48 * time.Hour), NotAfter: now.Add(time.Duration(days) * 24 * time.Hour)}}
}

func TestMaintainPartialIssuance(t *testing.T) {
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	cfg := &config.Config{SSLType: config.SSLTypeAutoHTTP, HttpsEnabled: 2, Domain: "a.test", Domains: []string{"a.test", "b.test"}}
	all := certificateDomains(cfg)
	existing, added := all[:3], all[3:]
	lookup, addresses := hostLookup, serverAddresses
	t.Cleanup(func() { hostLookup, serverAddresses = lookup, addresses })
	v4 := netip.MustParseAddr("192.0.2.1")
	serverAddresses = func(context.Context) (netip.Addr, netip.Addr) { return v4, netip.Addr{} }
	hostLookup = func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{v4}, nil }
	newFailures := solverFixture{}
	for _, n := range added {
		newFailures[n] = httpNotFound(n)
	}
	oldFailure := solverFixture{existing[0]: httpNotFound(existing[0]), added[0]: httpNotFound(added[0])}
	var unknown = errors.New("unstructured error mentioning " + added[0])
	mixed := solverFixture{added[0]: httpNotFound(added[0]), added[1]: &net.DNSError{IsTimeout: true}}
	limited := solverFixture{added[0]: httpNotFound(added[0]), added[1]: &acme.RateLimitedError{ProblemDetails: &acme.ProblemDetails{Type: acme.RateLimitedErr}}}
	account := solverFixture{added[0]: &acme.ProblemDetails{Type: acmeProblem + "unauthorized", Detail: "account is not authorized"}}
	for _, tc := range []struct {
		name   string
		days   int
		first  error
		retry  []string
		reason string
	}{
		{"healthy - all additions failed, no reissue", 45, newFailures, nil, "http_challenge"},
		{"30 days - safe expansion", 30, solverFixture{added[0]: httpNotFound(added[0])}, append(slices.Clone(existing), added[1:]...), "http_challenge"},
		{"29 days - renew despite missing additions", 29, newFailures, existing, "http_challenge"},
		{"14 days - still protect existing SAN", 14, oldFailure, nil, "http_challenge"},
		{"13 days - renew viable subset", 13, oldFailure, []string{existing[1], existing[2], added[1], added[2]}, "http_challenge"},
		{"expired certificate", -1, oldFailure, []string{existing[1], existing[2], added[1], added[2]}, "http_challenge"},
		{"unknown", 29, unknown, nil, "other"},
		{"mixed network failure", 29, mixed, nil, "other"},
		{"mixed rate limit", 29, limited, nil, "rate_limited"},
		{"account failure", 29, account, nil, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := fixturePair(now, tc.days, existing)
			calls := 0
			result, err := maintain(t.Context(), cfg, old, now, issueWith(func(_ context.Context, names []string) (*tls.Certificate, error) {
				calls++
				if calls == 1 {
					if !slices.Equal(names, all) {
						t.Fatalf("first order = %v; want %v", names, all)
					}
					return nil, tc.first
				}
				if !slices.Equal(names, tc.retry) {
					t.Fatalf("fallback = %v; want %v", names, tc.retry)
				}
				return fixturePair(now, 90, names), nil
			}))
			if tc.retry == nil {
				if calls != 1 || result.Replaced || (err == nil || err.Error() != tc.first.Error()) || result.Certificate != old {
					t.Fatalf("preserve original result: %+v, %v calls=%d", result, err, calls)
				}
			} else if calls != 2 || !result.Missing || !result.Replaced || err != nil {
				t.Fatalf("partial renewal: %+v, %v calls=%d", result, err, calls)
			}
			if len(result.Failed) == 0 || result.Failed[0].Reason != tc.reason || strings.Contains(result.Failed[0].Detail, "secret-token") {
				t.Fatalf("diagnostics: %+v", result.Failed)
			}
			if tc.reason == "http_challenge" && !strings.Contains(result.Failed[0].Detail, "404") {
				t.Fatalf("lost upstream response code: %+v", result.Failed)
			}
		})
	}

	initial, err := maintain(t.Context(), cfg, nil, now, issueWith(func(_ context.Context, names []string) (*tls.Certificate, error) {
		if len(names) == len(all) {
			return nil, newFailures
		}
		return fixturePair(now, 90, names), nil
	}))
	if err != nil || !initial.Replaced || !initial.Missing || !slices.Equal(initial.Certificate.Leaf.DNSNames, existing) {
		t.Fatalf("initial = %+v %v", initial, err)
	}
	repaired, err := maintain(t.Context(), cfg, initial.Certificate, now.Add(6*time.Hour), issueWith(func(_ context.Context, names []string) (*tls.Certificate, error) {
		return fixturePair(now, 90, names), nil
	}))
	if err != nil || !repaired.Replaced || repaired.Missing || len(repaired.Failed) != 0 || !slices.Equal(repaired.Certificate.Leaf.DNSNames, all) {
		t.Fatalf("repaired = %+v %v", repaired, err)
	}
	calls := 0
	if out, err := maintain(t.Context(), cfg, nil, now, issueWith(func(context.Context, []string) (*tls.Certificate, error) {
		calls++
		if calls == 1 {
			return nil, oldFailure
		}
		return nil, newFailures
	})); calls != 2 || out.Replaced || err == nil || !strings.Contains(err.Error(), oldFailure.Error()) || !strings.Contains(err.Error(), newFailures.Error()) {
		t.Fatalf("at most one fallback: %+v %v calls=%d", out, err, calls)
	}
}

func TestTLSStatusSurvivesListenerReload(t *testing.T) {
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	cfg := &config.Config{SSLType: config.SSLTypeAutoHTTP, HttpsEnabled: 2, Domain: "a.test", Domains: []string{"a.test"}}
	all := certificateDomains(cfg)
	oldLookup, oldAddresses := hostLookup, serverAddresses
	t.Cleanup(func() { hostLookup, serverAddresses = oldLookup, oldAddresses })
	v4, wrong := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	serverAddresses = func(context.Context) (netip.Addr, netip.Addr) { return v4, netip.Addr{} }
	hostLookup = func(_ context.Context, name string) ([]netip.Addr, error) {
		if name == all[1] {
			return []netip.Addr{wrong}, nil
		}
		return []netip.Addr{v4}, nil
	}
	first := BeginCertificateSchedule(cfg, nil)
	if empty := statusAt(now, cfg.Domains); empty.State != "none" || empty.Names == nil || empty.Failed == nil || empty.CheckedAt != nil || empty.NextRetryAt != nil || empty.NotAfter != nil {
		t.Fatalf("empty = %+v", empty)
	}
	result, err := maintain(t.Context(), cfg, nil, now, issueWith(func(_ context.Context, names []string) (*tls.Certificate, error) {
		return fixturePair(now, 90, names), nil
	}))
	if err != nil || !result.Replaced || !result.Missing {
		t.Fatalf("DNS partial result = %+v %v", result, err)
	}
	retry := now.Add(6 * time.Hour)
	first.Record(result, nil, now, retry, 6*time.Hour)
	second := BeginCertificateSchedule(cfg, result.Certificate)
	first.Record(CheckResult{}, nil, now, time.Time{}, 0) // Old generation must not overwrite.
	if scheduled, delay := second.Resume(cfg, result.Certificate); scheduled != retry || delay != 6*time.Hour {
		t.Fatalf("retry lost on reload: %s %s", scheduled, delay)
	}
	if view := statusAt(now, cfg.Domains); view.State != "partial" || view.CheckedAt == nil || view.NextRetryAt == nil || view.NotAfter == nil || len(view.Failed) != 1 || view.Failed[0].Name != all[1] || view.Failed[0].Reason != "dns" {
		t.Fatalf("partial = %+v", view)
	}
	full := fixturePair(now, 29, all)
	second.Record(CheckResult{Certificate: full}, errors.New("failed renewal"), now, retry, 6*time.Hour)
	if view := statusAt(now, cfg.Domains); view.State != "failing" {
		t.Fatalf("failing = %+v", view)
	}
	if view := statusAt(full.Leaf.NotAfter, cfg.Domains); view.State != "expired" {
		t.Fatalf("expired = %+v", view)
	}
	cfg.SSLType = config.SSLTypeDisabled
	BeginCertificateSchedule(cfg, nil)
	if view := statusAt(now, cfg.Domains); view.Mode != "disabled" || view.State != "disabled" || view.CheckedAt != nil || view.NextRetryAt != nil {
		t.Fatalf("disabled = %+v", view)
	}
}

func TestDNSChallengeFailureVersusNetworkError(t *testing.T) {
	const host = "imap.a.test"
	for _, tt := range []struct {
		detail string
		want   bool
	}{
		{"authoritative nameservers: NS ns.a.test:53 did not return the expected TXT record [fqdn: _acme-challenge.imap.a.test., value: secret-token]:", true},
		{"authoritative nameservers: NS ns.a.test:53 returned NXDOMAIN for _acme-challenge.imap.a.test.", true},
		{"authoritative nameservers: NS ns.a.test:53 returned SERVFAIL for _acme-challenge.imap.a.test.", false},
		{"initial recursive nameserver: DNS call error: i/o timeout", false},
	} {
		fixture := solverFixture{host: errors.New("propagation: time limit exceeded: last error: " + tt.detail)}
		issues, ok := identifyFailures(fixture, []string{host}, config.SSLTypeAutoDNS)
		if ok != tt.want || len(issues) != 1 || (ok && (issues[0].Name != host || issues[0].Reason != "dns" || strings.Contains(issues[0].Detail, "secret-token"))) {
			t.Fatalf("identify %q = %+v %v", tt.detail, issues, ok)
		}
	}
}
