package queue

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/Jinnrry/pmail/models"
	"golang.org/x/net/idna"
)

const (
	rateLimitLifetime = 72 * time.Hour
	manualRetry       = -1
)

var rateLimitDelays = [...]time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour}

func retryJitter(base time.Duration) time.Duration {
	// #nosec G404 -- only spreads retry times; no security-sensitive randomness.
	return time.Duration(rand.Int64N(int64(base/20) + 1))
}

func rateLimitExpired(row models.OutboundQueue, now time.Time) bool {
	return row.RateLimitAttempts > 0 && !now.Before(row.Created.Add(rateLimitLifetime))
}

func recipientDomain(recipient string) string {
	recipient = strings.Trim(strings.TrimSpace(recipient), "<>")
	i := strings.LastIndexByte(recipient, '@')
	if i < 0 {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(recipient[i+1:]), "."))
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return ""
	}
	return ascii
}

type pausedDomain struct {
	until   time.Time
	delay   time.Duration
	probing bool
}

type domainCooldown struct {
	mu     sync.Mutex
	paused map[string]*pausedDomain
}

// Shared across workers and listener reloads, but not persisted across a
// process restart. Only the current half-open probe can reopen the domain.
var deliveryCooldown domainCooldown

func (d *domainCooldown) blocked(domain string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.paused[domain]
	return state != nil && (state.probing || now.Before(state.until))
}

func (d *domainCooldown) begin(domain string, now time.Time, manual bool) (*pausedDomain, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.paused[domain]
	if state == nil {
		return nil, true
	}
	if state.probing || now.Before(state.until) {
		return nil, manual
	}
	state.probing = true
	return state, true
}

func (d *domainCooldown) release(domain string, probe *pausedDomain) {
	if probe == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.paused[domain] == probe {
		probe.probing = false
	}
}

func (d *domainCooldown) succeeded(domain string, probe *pausedDomain) {
	if probe == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.paused[domain] == probe {
		delete(d.paused, domain)
	}
}

func (d *domainCooldown) failed(domain string, probe *pausedDomain, now time.Time, delay, ordinaryDelay time.Duration) {
	if domain == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	current := d.paused[domain]
	if delay == 0 {
		if probe == nil || current != probe {
			return
		}
		// Keep the domain in single-probe mode. A retryable ordinary
		// failure follows the normal interval, not the old throttle delay.
		delay = ordinaryDelay
		if delay == 0 {
			delay = probe.delay
		}
	}
	until := now.Add(delay)
	if current != nil && current.until.After(until) {
		until, delay = current.until, current.delay
	}
	if d.paused == nil {
		d.paused = make(map[string]*pausedDomain)
	}
	d.paused[domain] = &pausedDomain{until: until, delay: delay}
}

func processClaim(ctx context.Context, row models.OutboundQueue, claimedAt time.Time, clock func() time.Time, cooldown *domainCooldown, jitter func(time.Duration) time.Duration) {
	now := clock()
	// An already expired row was claimed for terminal processing only.
	expired := rateLimitExpired(row, claimedAt)
	if ctx.Err() != nil {
		requeueCancelled(row, now, !expired)
		return
	}
	if rateLimitExpired(row, now) {
		if !expired { // The deadline passed between claim and dispatch.
			row.Attempts = max(0, row.Attempts-1)
		}
		handleFailureAt(ctx, row, errors.New(row.LastError), now, jitter, true, func(time.Duration) {})
		return
	}
	domain := recipientDomain(row.RcptTo)
	probe, admitted := cooldown.begin(domain, now, row.RateLimitAttempts == manualRetry)
	if !admitted || ctx.Err() != nil {
		cooldown.release(domain, probe)
		requeueCancelled(row, clock(), true)
		return
	}
	defer cooldown.release(domain, probe)
	if err := deliver(ctx, row); err != nil {
		if ctx.Err() != nil {
			requeueCancelled(row, clock(), true)
			return
		}
		now = clock()
		handleFailureAt(ctx, row, err, now, jitter, false, func(delay time.Duration) {
			var ordinaryDelay time.Duration
			if delay == 0 && row.Attempts < row.MaxAttempts && !permanentError(err) {
				ordinaryDelay = ordinaryRetryDelay(row.Attempts)
			}
			cooldown.failed(domain, probe, now, delay, ordinaryDelay)
		})
		return
	}
	handleSuccessAt(row, clock(), func() { cooldown.succeeded(domain, probe) })
}
