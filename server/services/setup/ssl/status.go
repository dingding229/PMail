package ssl

import (
	"crypto/tls"
	"crypto/x509"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Jinnrry/pmail/config"
	"github.com/Jinnrry/pmail/services/domain"
	"github.com/Jinnrry/pmail/utils/isotime"
)

type NameFailure struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

type TLSStatus struct {
	Mode        string        `json:"mode"`
	State       string        `json:"state"`
	Names       []string      `json:"names"`
	NotAfter    *time.Time    `json:"not_after"`
	Failed      []NameFailure `json:"failed"`
	CheckedAt   *time.Time    `json:"checked_at"`
	NextRetryAt *time.Time    `json:"next_retry_at"`
}

// CertificateSchedule survives listener reloads. Its generation guard keeps a
// cancelled scheduler from publishing results over its replacement.
var certificateStatus struct {
	sync.RWMutex
	generation uint64
	cfgKey     string
	mode       string
	leaf       *x509.Certificate
	failed     []NameFailure
	checkError bool
	checked    time.Time
	retry      time.Time
	delay      time.Duration
}

type CertificateSchedule uint64

func BeginCertificateSchedule(cfg *config.Config, active *tls.Certificate) CertificateSchedule {
	s := &certificateStatus
	s.Lock()
	defer s.Unlock()
	s.generation++
	resetStatusConfigLocked(cfg)
	if active != nil {
		s.leaf = active.Leaf
	}
	return CertificateSchedule(s.generation)
}

func resetStatusConfigLocked(cfg *config.Config) {
	s := &certificateStatus
	names := certificateDomains(cfg)
	key := strings.Join(append([]string{cfg.SSLType, cfg.Domain, cfg.SSLPublicKeyPath, cfg.SSLPrivateKeyPath}, names...), "\x00")
	if s.cfgKey == key {
		return
	}
	s.cfgKey, s.mode = key, statusMode(cfg)
	s.leaf, s.failed, s.checkError = nil, nil, false
	s.checked, s.retry, s.delay = time.Time{}, time.Time{}, 0
}

func (g CertificateSchedule) Resume(cfg *config.Config, cert *tls.Certificate) (time.Time, time.Duration) {
	s := &certificateStatus
	s.Lock()
	defer s.Unlock()
	if uint64(g) != s.generation {
		return time.Time{}, 0
	}
	resetStatusConfigLocked(cfg)
	if cert != nil {
		s.leaf = cert.Leaf
	}
	return s.retry, s.delay
}

func (g CertificateSchedule) Record(result CheckResult, err error, now, retry time.Time, delay time.Duration) {
	s := &certificateStatus
	s.Lock()
	defer s.Unlock()
	if uint64(g) != s.generation {
		return
	}
	if result.Certificate == nil {
		s.leaf = nil
	} else {
		s.leaf = result.Certificate.Leaf
	}
	s.failed = slices.Clone(result.Failed)
	s.checkError, s.checked, s.retry, s.delay = err != nil, now, retry, delay
}

func statusMode(cfg *config.Config) string {
	switch cfg.SSLType {
	case config.SSLTypeDisabled:
		return "disabled"
	case config.SSLTypeUser:
		return "custom"
	case config.SSLTypeAutoDNS:
		return "auto_dns"
	default:
		return "auto_http"
	}
}

func Status() TLSStatus { return statusAt(time.Now(), domain.Names()) }

func statusAt(now time.Time, mailDomains []string) TLSStatus {
	s := &certificateStatus
	s.RLock()
	defer s.RUnlock()
	out := TLSStatus{Mode: s.mode, State: "none", Names: []string{}, Failed: []NameFailure{}}
	if out.Mode == "" {
		out.Mode = "auto_http"
	}
	if out.Mode == "disabled" {
		out.State = "disabled"
		return out
	}
	out.CheckedAt, out.NextRetryAt = isotime.UTC(s.checked), isotime.UTC(s.retry)
	out.Failed = append(out.Failed, s.failed...)
	if s.leaf != nil {
		out.Names = append(out.Names, s.leaf.DNSNames...)
		out.NotAfter = isotime.UTC(s.leaf.NotAfter)
		switch {
		case !now.Before(s.leaf.NotAfter):
			out.State = "expired"
		case now.Before(s.leaf.NotBefore):
			// Not yet valid: there is currently no usable certificate.
		case missingName(mailCertificateDomains(mailDomains), s.leaf):
			out.State = "partial"
		case out.Mode != "custom" && s.checkError && s.leaf.NotAfter.Sub(now) < renewWindow:
			out.State = "failing"
		default:
			out.State = "ok"
		}
	}
	return out
}
