package queue

import (
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinnrry/pmail/db"
	"github.com/Jinnrry/pmail/models"
	pctx "github.com/Jinnrry/pmail/utils/context"
	pmailsmtp "github.com/Jinnrry/pmail/utils/smtp"
	"github.com/emersion/go-smtp"
	"xorm.io/xorm"
)

func TestIsRateLimited(t *testing.T) {
	for _, tt := range []struct {
		code     int
		enhanced smtp.EnhancedCode
		message  string
		want     bool
	}{
		{421, smtp.EnhancedCode{}, "temporary service shutdown", true},
		{421, smtp.EnhancedCode{4, 7, 1}, "GREYLISTED", true},
		{450, smtp.EnhancedCode{4, 7, 0}, "temporary policy", false},
		{451, smtp.EnhancedCode{4, 7, 1}, "temporary policy", false},
		{452, smtp.EnhancedCode{4, 7, 1}, "temporary policy", false},
		{450, smtp.EnhancedCode{4, 7, 2}, "slow down", true},
		{450, smtp.EnhancedCode{4, 7, 28}, "GREYLISTED, please retry", false},
		{451, smtp.EnhancedCode{4, 7, 500}, "temporarily Graylisted", false},
		{451, smtp.EnhancedCode{4, 7, 28}, "slow down", true},
		{452, smtp.EnhancedCode{4, 7, 500}, "slow down", true},
		{452, smtp.EnhancedCode{4, 7, 650}, "slow down", true},
		{451, smtp.EnhancedCode{4, 3, 2}, "server unavailable", false},
		{452, smtp.EnhancedCode{}, "capacity: 4.7.28 unrelated detail", false},
		{450, smtp.EnhancedCode{}, "4.7.28x invalid enhanced code", false},
		{550, smtp.EnhancedCode{4, 7, 28}, "not delivered", false},
	} {
		text := tt.message
		if tt.enhanced != (smtp.EnhancedCode{}) {
			text = fmt.Sprintf("%d.%d.%d %s", tt.enhanced[0], tt.enhanced[1], tt.enhanced[2], text)
		}
		for _, err := range []error{
			fmt.Errorf("wrapped: %w", &textproto.Error{Code: tt.code, Msg: text}),
			&smtp.SMTPError{Code: tt.code, EnhancedCode: tt.enhanced, Message: tt.message},
			&smtp.SMTPError{Code: tt.code, Message: text}, // Enhanced code appears only in the text.
		} {
			if got := pmailsmtp.IsRateLimited(err); got != tt.want {
				t.Errorf("IsRateLimited(%v) = %v, want %v", err, got, tt.want)
			}
		}
	}
	if pmailsmtp.IsRateLimited(errors.New("421 4.7.28 not a structured SMTP reply")) {
		t.Fatal("accepted an unstructured error as an SMTP reply")
	}
}

func legacyPending(t *testing.T, e *xorm.Engine, now time.Time, rcpt string, attempts int) models.OutboundQueue {
	t.Helper()
	row := models.OutboundQueue{Kind: KindForward, MailFrom: "sender@origin.test", RcptTo: rcpt,
		RawData: []byte("Subject: fixture\r\n\r\nTest"), Attempts: attempts, MaxAttempts: 8,
		Created: now, Updated: now, NextRetryAt: now, Status: StatusPending}
	if _, err := e.NoAutoTime().Insert(&row); err != nil {
		t.Fatal(err)
	}
	return row
}

func queueRow(t *testing.T, e *xorm.Engine, id int) models.OutboundQueue {
	t.Helper()
	var out models.OutboundQueue
	if ok, err := e.ID(id).Get(&out); !ok || err != nil {
		t.Fatalf("load queue %d: %v", id, err)
	}
	return out
}

func testDelivery(t *testing.T, delivery ExternalDelivery) {
	t.Helper()
	handlers.RLock()
	old := handlers.external
	handlers.RUnlock()
	SetExternalDelivery(delivery)
	t.Cleanup(func() { SetExternalDelivery(old) })
}

func TestRateLimitedLegacyRowRetryScheduleAndDeadline(t *testing.T) {
	e := newQueueTestEngine(t)
	start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	jitter := func(time.Duration) time.Duration { return time.Minute }
	gate := &domainCooldown{}
	legacy := legacyPending(t, e, start, "remote@example.net", 7)
	if _, err := e.ID(legacy.ID).Cols("user_id").Update(&models.OutboundQueue{UserID: 32}); err != nil {
		t.Fatal(err)
	}
	handlers.RLock()
	oldBounce := handlers.bounce
	handlers.RUnlock()
	var bounces int
	SetBounceHandler(func(_ *pctx.Context, bounced models.OutboundQueue) {
		bounces++
		if bounced.ID != legacy.ID {
			t.Errorf("unexpected DSN: queue=%d", bounced.ID)
		}
	})
	t.Cleanup(func() { SetBounceHandler(oldBounce) })
	if saved := queueRow(t, e, legacy.ID); !saved.Created.Equal(start) {
		raw, _ := e.QueryString("SELECT CAST(created AS TEXT) AS stored FROM outbound_queue WHERE id=?", legacy.ID)
		t.Fatalf("stored enqueue time %s (%+v) want %s", saved.Created, raw, start)
	}
	var sends int
	testDelivery(t, func(*pctx.Context, string, []byte, string) error {
		sends++
		return &textproto.Error{Code: 421, Msg: "4.7.28 throttling"}
	})
	wantStage := []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour}
	deadline := start.Add(72 * time.Hour)
	for now.Before(deadline) {
		claim, ok, err := claimOneAt(t.Context(), now, gate)
		if err != nil || !ok || claim.ID != legacy.ID || claim.Attempts != legacy.Attempts+1 {
			t.Fatalf("claim=%+v ok=%v err=%v now=%v", claim, ok, err, now)
		}
		processClaim(t.Context(), claim, now, clock, gate, jitter)
		expected := now.Add(wantStage[min(sends, len(wantStage))-1] + time.Minute)
		if expected.After(deadline) {
			expected = deadline
		}
		out := queueRow(t, e, legacy.ID)
		if out.Status != StatusPending || out.Attempts != legacy.Attempts || !out.NextRetryAt.Equal(expected) || bounces != 0 {
			t.Fatalf("attempt %d: status=%s next=%s want=%s", sends, out.Status, out.NextRetryAt, expected)
		}
		if _, ok, err := claimOneAt(t.Context(), expected.Add(-time.Second), gate); err != nil || ok {
			t.Fatalf("claimed before due on attempt %d: %v %v", sends, ok, err)
		}
		now = expected
		if sends > 20 {
			t.Fatal("schedule failed to reach deadline")
		}
	}
	claim, ok, err := claimOneAt(t.Context(), now, gate)
	if err != nil || !ok || claim.Attempts != legacy.Attempts {
		t.Fatalf("terminal claim=%+v %v %v", claim, ok, err)
	}
	before := sends
	processClaim(t.Context(), claim, now, clock, gate, jitter)
	if out := queueRow(t, e, legacy.ID); out.Status != StatusFailed || sends != before || out.Attempts != legacy.Attempts || out.LastError != (&textproto.Error{Code: 421, Msg: "4.7.28 throttling"}).Error() || bounces != 1 {
		t.Fatalf("deadline handling: %+v sends=%d before=%d", out, sends, before)
	}
}

func TestDomainCooldownSkipsBacklogAndOnlyProbesOne(t *testing.T) {
	e := newQueueTestEngine(t)
	start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	jitter := func(time.Duration) time.Duration { return 0 }
	gate := &domainCooldown{}
	first := legacyPending(t, e, start, "first@EXAMPLE.net.", 0)
	var queued []int
	for i := range 140 { // Span multiple scan batches before the unrelated row.
		queued = append(queued, legacyPending(t, e, start, fmt.Sprintf("u%d@example.net", i), 0).ID)
	}
	other := legacyPending(t, e, start, "good@other.net", 0)
	claim := func(want int) models.OutboundQueue {
		t.Helper()
		row, ok, err := claimOneAt(t.Context(), now, gate)
		if err != nil || ok != (want != 0) || row.ID != want {
			t.Fatalf("want claim %d got %+v %v %v", want, row, ok, err)
		}
		return row
	}
	var sent []string
	testDelivery(t, func(_ *pctx.Context, _ string, _ []byte, rcpt string) error {
		sent = append(sent, rcpt)
		if len(sent) == 1 {
			return &textproto.Error{Code: 421, Msg: "4.7.28 limit"}
		}
		if rcpt == first.RcptTo {
			claim(0) // While this SMTP call is in flight, no second domain probe.
		}
		return nil
	})
	processClaim(t.Context(), claim(first.ID), now, clock, gate, jitter)
	processClaim(t.Context(), claim(other.ID), now, clock, gate, jitter)
	claim(0)
	if err := retryAt(queued[5], 0, true, now); err != nil {
		t.Fatal(err)
	}
	processClaim(t.Context(), claim(queued[5]), now, clock, gate, jitter)
	claim(0) // Manual success during the cooldown does not open the floodgate.
	if got := queueRow(t, e, queued[0]); got.Attempts != 0 || !got.NextRetryAt.Equal(start) || got.LeaseFence != 0 {
		t.Fatalf("blocked backlog mutated: %+v", got)
	}
	now = start.Add(30 * time.Minute)
	processClaim(t.Context(), claim(first.ID), now, clock, gate, jitter)
	processClaim(t.Context(), claim(queued[0]), now, clock, gate, jitter)
	if len(sent) != 5 {
		t.Fatalf("unexpected deliveries: %v", sent)
	}
}

func TestConcurrentCooldownProbeAndFailedProbe(t *testing.T) {
	var d domainCooldown
	now := time.Unix(12345, 0)
	const domain = "example.test"
	d.failed(domain, nil, now, time.Hour, 0)
	now = now.Add(time.Hour)
	var admitted atomic.Int32
	var probed atomic.Pointer[pausedDomain]
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if probe, ok := d.begin(domain, now, false); ok {
				admitted.Add(1)
				probed.Store(probe)
			}
		})
	}
	wg.Wait()
	probe := probed.Load()
	if admitted.Load() != 1 || probe == nil {
		t.Fatalf("expected one probe, got %d", admitted.Load())
	}
	d.failed(domain, probe, now, 0, time.Minute) // An ordinary failure did not establish recovery.
	d.succeeded(domain, probe)                   // A stale result cannot reopen the new cooldown.
	if !d.blocked(domain, now) {
		t.Fatal("domain resumed after a failed/stale probe")
	}
	probe, ok := d.begin(domain, now.Add(time.Minute), false)
	if !ok || probe == nil {
		t.Fatal("domain never allowed another probe")
	}
	d.release(domain, probe) // Cancellation must free the probe without opening the domain.
	if _, ok := d.begin(domain, now.Add(time.Minute), false); !ok {
		t.Fatal("cancelled probe left the domain locked")
	}
}

func TestOrdinarySMTPFailurePolicyIsUnchanged(t *testing.T) {
	e := newQueueTestEngine(t)
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	gate := &domainCooldown{}
	for i, tc := range []struct {
		attempts, code int
		wantStatus     string
	}{
		{0, 451, StatusPending}, {7, 451, StatusFailed}, {0, 550, StatusFailed},
	} {
		row := legacyPending(t, e, now, fmt.Sprintf("r%d@example.net", i), tc.attempts)
		claim, ok, err := claimOneAt(t.Context(), now, gate)
		if err != nil || !ok || claim.ID != row.ID {
			t.Fatalf("claim=%+v %v %v", claim, ok, err)
		}
		cooled := false
		handleFailureAt(t.Context(), claim, &textproto.Error{Code: tc.code, Msg: "4.3.2 fixture"}, now,
			func(base time.Duration) time.Duration { return base }, false, func(d time.Duration) { cooled = d > 0 })
		if out := queueRow(t, e, row.ID); out.Status != tc.wantStatus || out.RateLimitAttempts != 0 || cooled || !out.NextRetryAt.Equal(now.Add(retryDelays[tc.attempts])) {
			t.Fatalf("ordinary policy case %d: %+v cooled=%v", i, out, cooled)
		}
	}
}

func TestCooldownAdmissionRaceRequeuesWithoutAnAttempt(t *testing.T) {
	e := newQueueTestEngine(t)
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	gate := &domainCooldown{}
	row := legacyPending(t, e, now, "r@example.net", 3)
	claim, ok, err := claimOneAt(t.Context(), now, gate)
	if err != nil || !ok {
		t.Fatalf("claim=%+v %v %v", claim, ok, err)
	}
	gate.failed("example.net", nil, now, time.Hour, 0)
	testDelivery(t, func(*pctx.Context, string, []byte, string) error {
		t.Error("SMTP called after the domain was paused")
		return nil
	})
	processClaim(context.Background(), claim, now, func() time.Time { return now }, gate, func(time.Duration) time.Duration { return 0 })
	if out := queueRow(t, e, row.ID); out.Status != StatusPending || out.Attempts != row.Attempts || out.LeaseUntil != nil || out.LeaseEpoch != 0 {
		t.Fatalf("blocked after claim: %+v", out)
	}
}

func TestRateLimitColumnBackfillsExistingQueue(t *testing.T) {
	e := newQueueTestEngine(t)
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	legacy := legacyPending(t, e, now, "old@example.net", 7)
	if _, err := e.Exec("ALTER TABLE outbound_queue DROP COLUMN rate_limit_attempts"); err != nil {
		t.Fatal(err)
	}
	if err := db.SyncSchema(e); err != nil {
		t.Fatal(err)
	}
	saved := queueRow(t, e, legacy.ID)
	if saved.Attempts != 7 || saved.Status != StatusPending || saved.RateLimitAttempts != 0 || !saved.Created.Equal(now) {
		t.Fatalf("existing queue row changed during schema sync: %+v", saved)
	}
}

func TestTenThrottlesLeaveTheFirstOrdinaryRetryAvailable(t *testing.T) {
	e := newQueueTestEngine(t)
	start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	now := start
	gate := &domainCooldown{}
	row := legacyPending(t, e, now, "remote@example.net", 0)
	var sends int
	testDelivery(t, func(*pctx.Context, string, []byte, string) error {
		sends++
		if sends <= 10 {
			return &textproto.Error{Code: 451, Msg: "4.7.650 throttled"}
		}
		if sends == 11 {
			return context.DeadlineExceeded
		}
		return nil
	})
	for step := 1; step <= 11; step++ {
		if !now.Before(start.Add(rateLimitLifetime)) {
			t.Fatalf("scenario ran past the rate-limit deadline: %v", now)
		}
		claim, ok, err := claimOneAt(t.Context(), now, gate)
		if err != nil || !ok || claim.Attempts != 1 {
			t.Fatalf("step %d claim=%+v ok=%v err=%v", step, claim, ok, err)
		}
		processClaim(t.Context(), claim, now, func() time.Time { return now }, gate, func(time.Duration) time.Duration { return 0 })
		out := queueRow(t, e, row.ID)
		if sends != step || out.Status != StatusPending {
			t.Fatalf("step %d sends=%d result=%+v", step, sends, out)
		}
		if step <= 10 {
			if out.Attempts != 0 || out.RateLimitAttempts != min(step, len(rateLimitDelays)) {
				t.Fatalf("throttle %d consumed ordinary budget: %+v", step, out)
			}
		} else if out.Attempts != 1 || out.RateLimitAttempts != 0 || !out.NextRetryAt.Equal(now.Add(time.Minute)) {
			t.Fatalf("first ordinary failure must use the first retry interval: %+v", out)
		}
		now = out.NextRetryAt
	}
	if _, ok, err := claimOneAt(t.Context(), now.Add(-time.Second), gate); err != nil || ok {
		t.Fatalf("claimed before the ordinary delay elapsed: ok=%v err=%v", ok, err)
	}
	claim, ok, err := claimOneAt(t.Context(), now, gate)
	if err != nil || !ok || claim.Attempts != 2 {
		t.Fatalf("ordinary retry still blocked after first interval: claim=%+v ok=%v err=%v", claim, ok, err)
	}
	processClaim(t.Context(), claim, now, func() time.Time { return now }, gate, func(time.Duration) time.Duration { return 0 })
	if out := queueRow(t, e, row.ID); sends != 12 || out.Status != StatusSent {
		t.Fatalf("ordinary retry was not delivered: sends=%d result=%+v", sends, out)
	}
}

func TestAlternatingThrottlesPreserveOrdinaryRetryCount(t *testing.T) {
	e := newQueueTestEngine(t)
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	gate := &domainCooldown{}
	row := legacyPending(t, e, now, "remote@example.net", 0)
	for ordinary := 1; ordinary <= len(retryDelays); ordinary++ {
		// Isolate persisted per-message scheduling from the domain gate:
		// give the completion callback an inert gate for this test.
		for _, limited := range []bool{true, false} {
			claim, ok, err := claimOneAt(t.Context(), now, gate)
			if err != nil || !ok || claim.Attempts != ordinary {
				t.Fatalf("ordinary=%d limited=%v claim=%+v ok=%v err=%v", ordinary, limited, claim, ok, err)
			}
			var failure error = &textproto.Error{Code: 451, Msg: "4.7.28 GREYLISTED"}
			wantAttempts, wantLimited, wantDelay, wantStatus := ordinary, 0, retryDelays[ordinary-1], StatusPending
			if limited {
				failure = &textproto.Error{Code: 421, Msg: "slow down"}
				wantAttempts, wantLimited, wantDelay = ordinary-1, 1, 30*time.Minute
			} else if ordinary == len(retryDelays) {
				wantStatus = StatusFailed
			}
			handleFailureAt(t.Context(), claim, failure, now, func(time.Duration) time.Duration { return 0 }, false, func(time.Duration) {})
			out := queueRow(t, e, row.ID)
			if out.Attempts != wantAttempts || out.RateLimitAttempts != wantLimited || out.Status != wantStatus || !out.NextRetryAt.Equal(now.Add(wantDelay)) {
				t.Fatalf("ordinary=%d limited=%v result=%+v, want attempts=%d throttles=%d status=%s delay=%s", ordinary, limited, out, wantAttempts, wantLimited, wantStatus, wantDelay)
			}
			now = out.NextRetryAt
		}
	}
}
