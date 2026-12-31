package cron_server

import (
	"testing"
	"time"
)

func TestPartialCertificateUsesRetryBackoff(t *testing.T) {
	now := time.Unix(100, 0)
	var backoff time.Duration
	for _, want := range []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, 80 * time.Minute, 160 * time.Minute, 320 * time.Minute, 6 * time.Hour, 6 * time.Hour} {
		var delay time.Duration
		var next time.Time
		backoff, delay, next = nextCertificateCheck(now, backoff, true)
		if delay != want || next != now.Add(delay) {
			t.Fatalf("delay=%s next=%s; want %s", delay, next, want)
		}
	}
	if reset, delay, next := nextCertificateCheck(now, backoff, false); reset != 0 || delay != 24*time.Hour || !next.IsZero() {
		t.Fatalf("healthy scheduling = %s %s %s", reset, delay, next)
	}
}
