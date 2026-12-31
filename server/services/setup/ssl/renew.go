package ssl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jinnrry/pmail/config"
)

const (
	renewWindow = 30 * 24 * time.Hour
	dropWindow  = 14 * 24 * time.Hour
)

type issuer func(context.Context, []string) (*tls.Certificate, error)

type CheckResult struct {
	Certificate *tls.Certificate
	Replaced    bool
	Missing     bool
	Failed      []NameFailure
}

func CertificateValid(cert *tls.Certificate, now time.Time) bool {
	return cert != nil && validLeaf(cert.Leaf, now)
}

func validLeaf(leaf *x509.Certificate, now time.Time) bool {
	return leaf != nil && !now.Before(leaf.NotBefore) && now.Before(leaf.NotAfter)
}

func covers(leaf *x509.Certificate, name string) bool {
	return leaf != nil && leaf.VerifyHostname(name) == nil
}

func missingName(all []string, leaf *x509.Certificate) bool {
	return slices.ContainsFunc(all, func(name string) bool { return !covers(leaf, name) })
}

func allowedSubset(all, names []string, leaf *x509.Certificate, now time.Time) bool {
	if len(names) == 0 {
		return false
	}
	if !validLeaf(leaf, now) {
		return true
	}
	left := leaf.NotAfter.Sub(now)
	if left >= dropWindow && slices.ContainsFunc(all, func(name string) bool {
		return covers(leaf, name) && !slices.Contains(names, name)
	}) {
		return false
	}
	return left < renewWindow || slices.ContainsFunc(names, func(name string) bool { return !covers(leaf, name) })
}

// renewalPlan uses one DNS snapshot. An uncertain DNS result must never
// remove an existing name, even in the last 14 days.
func renewalPlan(ctx context.Context, cfg *config.Config, leaf *x509.Certificate, now time.Time) ([]string, []NameFailure, error) {
	all := certificateDomains(cfg)
	expiring := !validLeaf(leaf, now) || leaf.NotAfter.Sub(now) < renewWindow
	if !expiring && !missingName(all, leaf) {
		return nil, nil, nil
	}
	names, skipped, uncertain := requestDomains(ctx, cfg)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	logSkipped(skipped)
	failed := make([]NameFailure, 0, len(skipped)+len(uncertain))
	for _, item := range skipped {
		failed = append(failed, NameFailure{item.Name, "dns", "DNS does not point to this server (or has no A/AAAA record)"})
	}
	for _, name := range uncertain {
		failed = append(failed, NameFailure{name, "dns", "Could not confirm DNS or the server's public addresses"})
	}
	if expiring && validLeaf(leaf, now) && slices.ContainsFunc(uncertain, func(name string) bool { return covers(leaf, name) }) {
		return nil, failed, fmt.Errorf("could not verify DNS/public addresses for TLS names %s; deferring renewal", strings.Join(uncertain, ", "))
	}
	if !allowedSubset(all, names, leaf, now) {
		if expiring {
			return nil, failed, errors.New("no safe set of confirmed certificate names; deferring renewal")
		}
		return nil, failed, nil
	}
	return names, failed, nil
}

// MaintainCertificate never restarts listeners. The caller schedules the next
// check even after successful issuance when some configured names are absent.
func MaintainCertificate(ctx context.Context, cfg *config.Config, cert *tls.Certificate, now time.Time) (CheckResult, error) {
	return maintain(ctx, cfg, cert, now, func(run func(issuer) (CheckResult, error)) (CheckResult, error) {
		return withIssuer(ctx, cfg, run)
	})
}

func maintain(ctx context.Context, cfg *config.Config, cert *tls.Certificate, now time.Time, using func(func(issuer) (CheckResult, error)) (CheckResult, error)) (CheckResult, error) {
	all := certificateDomains(cfg)
	var leaf *x509.Certificate
	if cert != nil {
		leaf = cert.Leaf
	}
	names, failed, err := renewalPlan(ctx, cfg, leaf, now)
	base := CheckResult{Certificate: cert, Missing: missingName(all, leaf), Failed: failed}
	if err != nil || len(names) == 0 {
		return base, err
	}
	result, err := using(func(obtain issuer) (CheckResult, error) {
		replacement, firstErr := obtain(ctx, names)
		if firstErr != nil {
			failures, identifiable := identifyFailures(firstErr, names, cfg.SSLType)
			base.Failed = append(base.Failed, failures...)
			remaining := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
				return slices.ContainsFunc(failures, func(f NameFailure) bool { return f.Name == name })
			})
			if !identifiable || !allowedSubset(all, remaining, leaf, now) || ctx.Err() != nil {
				return base, firstErr
			}
			var retryErr error
			replacement, retryErr = obtain(ctx, remaining)
			if retryErr != nil {
				more, _ := identifyFailures(retryErr, remaining, cfg.SSLType)
				base.Failed = append(base.Failed, more...)
				return base, errors.Join(firstErr, retryErr)
			}
		}
		base.Certificate, base.Replaced, base.Missing = replacement, true, missingName(all, replacement.Leaf)
		return base, nil
	})
	if err != nil && len(result.Failed) == 0 {
		// Called before an order existed (e.g. account registration failed).
		result = base
		result.Failed, _ = identifyFailures(err, nil, cfg.SSLType)
		result.Failed = append(failed, result.Failed...)
	}
	return result, err
}
