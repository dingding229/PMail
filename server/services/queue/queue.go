package queue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jinnrry/pmail/config"
	"github.com/Jinnrry/pmail/consts"
	"github.com/Jinnrry/pmail/db"
	"github.com/Jinnrry/pmail/dto/parsemail"
	"github.com/Jinnrry/pmail/models"
	"github.com/Jinnrry/pmail/services/maintenance"
	pcontext "github.com/Jinnrry/pmail/utils/context"
	pmailsmtp "github.com/Jinnrry/pmail/utils/smtp"
	smtp "github.com/emersion/go-smtp"
	log "github.com/sirupsen/logrus"
	"xorm.io/xorm"
)

const (
	KindSend    = "send"
	KindForward = "forward"
	KindBounce  = "bounce"

	StatusPending = "pending"
	StatusSending = "sending"
	StatusSent    = "sent"
	StatusFailed  = "failed"

	claimLease = 10 * time.Minute
)

// ErrQueued is returned in the per-recipient result map for an accepted queue item.
var ErrQueued = errors.New("delivery queued")
var ErrNotFound = errors.New("queue item not found")
var ErrLocalUnavailable = errors.New("local delivery handler is unavailable")

var retryDelays = [...]time.Duration{
	time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
	time.Hour,
	2 * time.Hour,
	4 * time.Hour,
	8 * time.Hour,
}

// ExternalDelivery is intentionally a callback to keep the queue independent
// from the SMTP client package (which enqueues outbound messages).
type ExternalDelivery func(*pcontext.Context, string, []byte, string) error
type BounceHandler func(*pcontext.Context, models.OutboundQueue)
type LocalDeliveryHandler func(*pcontext.Context, *parsemail.Email, *parsemail.User) error

var handlers struct {
	sync.RWMutex
	external ExternalDelivery
	bounce   BounceHandler
	local    LocalDeliveryHandler
}

func SetExternalDelivery(fn ExternalDelivery) {
	handlers.Lock()
	handlers.external = fn
	handlers.Unlock()
}
func SetBounceHandler(fn BounceHandler) { handlers.Lock(); handlers.bounce = fn; handlers.Unlock() }
func SetLocalDelivery(fn LocalDeliveryHandler) {
	handlers.Lock()
	handlers.local = fn
	handlers.Unlock()
}

// ShouldSuppressBounce prevents DSNs from generating another DSN.
func ShouldSuppressBounce(row models.OutboundQueue) bool {
	if strings.TrimSpace(row.MailFrom) == "" || isDaemonEnvelope(row.MailFrom) {
		return true
	}
	return parsemail.IsAutomaticMessage(row.RawData)
}

func isDaemonEnvelope(value string) bool {
	value = strings.Trim(strings.TrimSpace(value), "<>")
	if value == "" {
		return true
	}
	local, _, ok := strings.Cut(value, "@")
	if !ok && strings.HasPrefix(strings.ToUpper(local), "SRS0=") {
		return true
	}
	if strings.HasPrefix(strings.ToUpper(local), "SRS0=") {
		parts := strings.Split(local, "=")
		if len(parts) >= 5 {
			local = parts[len(parts)-1]
		}
	}
	return strings.EqualFold(local, "mailer-daemon") || strings.EqualFold(local, "postmaster")
}

// ReserveBounceNotice atomically records the 24-hour forwarding failure notice window.
func bounceNoticeRecent(created, now time.Time) bool {
	return created.After(now.Add(-24 * time.Hour))
}

func ReserveBounceNotice(userID int, rcptTo string) (bool, error) {
	if userID <= 0 || strings.TrimSpace(rcptTo) == "" {
		return false, nil
	}
	now := time.Now()
	key := fmt.Sprintf("%d:%s", userID, strings.ToLower(strings.TrimSpace(rcptTo)))
	if len(key) > 128 {
		key = fmt.Sprintf("%d:sha256:%s", userID, Fingerprint([]byte(key)))
	}
	for range 3 {
		var row models.BounceNotice
		found, err := db.Instance.Where("notice_key=?", key).Get(&row)
		if err != nil {
			return false, err
		}
		if found {
			last := row.Created
			if row.WindowEpoch > 0 {
				last = time.Unix(row.WindowEpoch, 0)
			}
			if bounceNoticeRecent(last, now) {
				return false, nil
			}
			n, err := db.Instance.ID(row.ID).Where("window_epoch=?", row.WindowEpoch).NoAutoTime().Cols("created", "window_epoch").Update(&models.BounceNotice{WindowEpoch: now.Unix(), Created: now})
			if err != nil || n > 0 {
				return n > 0, err
			}
			continue
		}
		_, err = db.Instance.Insert(&models.BounceNotice{NoticeKey: key, UserID: userID, RcptTo: strings.TrimSpace(rcptTo), Created: now, WindowEpoch: now.Unix()})
		if err == nil {
			return true, nil
		}
		if !db.IsUniqueViolation(err) {
			return false, err
		}
	}
	return false, nil
}

func Enqueue(kind string, userID, emailID int, mailFrom, rcptTo string, raw []byte) (models.OutboundQueue, error) {
	if kind != KindSend && kind != KindForward && kind != KindBounce {
		return models.OutboundQueue{}, fmt.Errorf("invalid queue kind %q", kind)
	}
	if strings.TrimSpace(rcptTo) == "" {
		return models.OutboundQueue{}, errors.New("queue recipient is empty")
	}
	now := time.Now()
	row := models.OutboundQueue{
		Kind: kind, UserID: userID, MailFrom: mailFrom, RcptTo: rcptTo,
		RawData: []byte{0}, Attempts: 0, MaxAttempts: len(retryDelays),
		NextRetryAt: now, Status: StatusPending, Created: now, Updated: now,
	}
	if emailID > 0 {
		row.EmailID = &emailID
	}
	err := db.Transaction(db.Instance, func(tx *xorm.Session) error {
		row.ID = 0
		var err error
		row.PayloadID, err = ensurePayload(tx, raw)
		if err != nil {
			return err
		}
		_, err = tx.Insert(&row)
		return err
	})
	row.RawData = nil
	return row, err
}

func List(userID int, admin bool) ([]models.OutboundQueue, error) {
	var rows []models.OutboundQueue
	q := db.Instance.Desc("id")
	if !admin {
		q = q.Where("user_id=?", userID)
	}
	err := q.Omit("raw_data").Limit(200).Find(&rows)
	return rows, err
}

func Retry(id, userID int, admin bool) error {
	return retryAt(id, userID, admin, time.Now())
}

func retryAt(id, userID int, admin bool, now time.Time) error {
	q := db.Instance.ID(id).Where("status<>?", StatusSending)
	if !admin {
		q = q.Where("user_id=?", userID)
	}
	updated, err := q.Table(&models.OutboundQueue{}).NoAutoTime().Update(map[string]any{
		"status": StatusPending, "attempts": 0, "rate_limit_attempts": manualRetry,
		"next_retry_at": queueDBTime(now), "last_error": "", "lease_until": nil, "lease_epoch": 0, "updated": queueDBTime(now),
	})
	if err == nil && updated == 0 {
		return ErrNotFound
	}
	return err
}

func Delete(id, userID int, admin bool) error {
	return db.Transaction(db.Instance, func(tx *xorm.Session) error {
		filter := func(q *xorm.Session) *xorm.Session {
			q.ID(id).Where("status<>?", StatusSending)
			if !admin {
				q.And("user_id=?", userID)
			}
			return q
		}
		var row models.OutboundQueue
		ok, err := filter(tx).Cols("payload_id").Get(&row)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		if row.PayloadID > 0 {
			// Same order as enqueue: take the payload lock before unlinking.
			q := tx.ID(row.PayloadID).Cols("id")
			if db.Instance.DriverName() != config.DBTypeSQLite {
				q.ForUpdate()
			}
			if _, err = q.Get(&models.OutboundPayload{}); err != nil {
				return err
			}
		}
		n, err := filter(tx).Where("payload_id=?", row.PayloadID).Delete(&models.OutboundQueue{})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if row.PayloadID == 0 {
			return nil
		}
		_, err = tx.Exec("DELETE FROM outbound_payload WHERE id=? AND NOT EXISTS (SELECT 1 FROM outbound_queue WHERE payload_id=?)", row.PayloadID, row.PayloadID)
		return err
	})
}

func DeliverLocal(ctx *pcontext.Context, email *parsemail.Email, recipient string) error {
	handlers.RLock()
	fn := handlers.local
	handlers.RUnlock()
	if fn == nil {
		return ErrLocalUnavailable
	}
	return fn(ctx, email, parsemail.BuilderUser(recipient))
}

func Start(ctx context.Context) <-chan struct{} {
	var wg sync.WaitGroup
	done := make(chan struct{})
	workers := workerCount()
	for i := 0; i < workers; i++ {
		wg.Go(func() { worker(ctx, i) })
	}
	wg.Go(func() { leaseRecovery(ctx) })
	wg.Go(func() { parentReconcileLoop(ctx) })
	wg.Go(func() { maintenance.Work(ctx, migrateLegacyPayloads) })
	go func() { wg.Wait(); close(done) }()
	return done
}

func worker(ctx context.Context, id int) {
	for maintenance.Wait(ctx) {
		delay := time.Second
		maintenance.Work(ctx, func(ctx context.Context) {
			claimedAt := time.Now()
			row, ok, err := claimOneAt(ctx, claimedAt, &deliveryCooldown)
			if err != nil {
				if ctx.Err() == nil {
					log.Errorf("outbound queue worker %d claim failed: %v", id, err)
				}
				delay = 5 * time.Second
				return
			}
			if !ok {
				return
			}
			delay = 0
			processClaim(ctx, row, claimedAt, time.Now, &deliveryCooldown, retryJitter)
		})
		if delay > 0 {
			wait(ctx, delay)
		}
	}
}

func workerCount() int {
	value, _ := strconv.Atoi(os.Getenv("PMAIL_QUEUE_WORKERS"))
	if value <= 0 {
		value = 4
	}
	if value > 32 {
		value = 32
	}
	return value
}

func wait(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func leaseRecovery(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			maintenance.Work(ctx, func(context.Context) {
				if err := recoverExpiredLeases(time.Now()); err != nil {
					log.Errorf("outbound queue lease recovery failed: %v", err)
				}
			})
		}
	}
}

func recoverExpiredLeases(now time.Time) error {
	_, err := db.Instance.Exec("UPDATE outbound_queue SET status=?, lease_until=NULL, lease_epoch=0, updated=? WHERE status=? AND ((lease_epoch>0 AND lease_epoch<=?) OR (lease_epoch=0 AND lease_until IS NOT NULL AND lease_until<?))", StatusPending, now, StatusSending, now.Unix(), now)
	return err
}

// Xorm map updates bind time.Time directly. Use the same database wall clock
// as Xorm's datetime columns, especially for SQLite's UTC text comparisons.
func queueDBTime(value time.Time) string {
	return value.In(db.Instance.GetTZDatabase()).Format("2006-01-02 15:04:05")
}

func claimOneContext(ctx context.Context) (models.OutboundQueue, bool, error) {
	return claimOneAt(ctx, time.Now(), &deliveryCooldown)
}

func claimOneAt(ctx context.Context, now time.Time, cooldown *domainCooldown) (models.OutboundQueue, bool, error) {
	// Keyset scan only narrow due-row metadata. Don't lock, load payloads,
	// mutate retry times, or increment attempts for blocked candidates.
	const batch = 128
	limit, after := 8, 0
	for ctx.Err() == nil {
		var candidates []models.OutboundQueue
		err := db.Instance.Context(ctx).Cols("id", "rcpt_to", "rate_limit_attempts", "created").
			Where("status=? AND next_retry_at<=? AND id>?", StatusPending, queueDBTime(now), after).Asc("id").Limit(limit).Find(&candidates)
		if err != nil {
			return models.OutboundQueue{}, false, err
		}
		for _, candidate := range candidates {
			after = candidate.ID
			if candidate.RateLimitAttempts != manualRetry && !rateLimitExpired(candidate, now) &&
				cooldown.blocked(recipientDomain(candidate.RcptTo), now) {
				continue
			}
			row, err := claimCandidate(ctx, candidate.ID, now, cooldown)
			if err != nil || row.ID != 0 {
				return row, row.ID != 0 && err == nil, err
			}
		}
		if len(candidates) < limit {
			break
		}
		limit = batch
	}
	return models.OutboundQueue{}, false, ctx.Err()
}

func claimCandidate(ctx context.Context, id int, now time.Time, cooldown *domainCooldown) (models.OutboundQueue, error) {
	var row models.OutboundQueue
	lease := now.Add(claimLease)
	err := db.Transaction(db.Instance, func(session *xorm.Session) error {
		session.Context(ctx)
		row = models.OutboundQueue{}
		var found bool
		var err error
		if db.Instance.DriverName() == "sqlite" {
			found, err = session.ID(id).Where("status=? AND next_retry_at<=?", StatusPending, queueDBTime(now)).Get(&row)
		} else {
			found, err = session.SQL("SELECT * FROM outbound_queue WHERE id=? AND status=? AND next_retry_at<=? FOR UPDATE SKIP LOCKED", id, StatusPending, queueDBTime(now)).Get(&row)
		}
		if err != nil {
			return err
		}
		expired := rateLimitExpired(row, now)
		if !found || (!expired && row.RateLimitAttempts != manualRetry && cooldown.blocked(recipientDomain(row.RcptTo), now)) {
			row = models.OutboundQueue{}
			return nil
		}
		if row.PayloadID > 0 {
			var payload models.OutboundPayload
			ok, err := session.ID(row.PayloadID).Cols("wire_data").Get(&payload)
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("outbound payload missing")
			}
			row.RawData = payload.Data
		}
		// Reuse the lease clock for updated; disable Xorm automatic timestamps
		// so PostgreSQL sees only one assignment to that column.
		attempts := row.Attempts
		if !expired {
			attempts++
		}
		n, err := session.Table(&models.OutboundQueue{}).ID(row.ID).Where("status=? AND lease_fence=?", StatusPending, row.LeaseFence).NoAutoTime().Update(map[string]any{
			"status": StatusSending, "attempts": attempts, "lease_until": queueDBTime(lease), "updated": queueDBTime(now), "lease_fence": row.LeaseFence + 1, "lease_epoch": lease.Unix(),
		})
		if err != nil {
			return err
		}
		if n == 0 {
			row = models.OutboundQueue{}
			return nil
		}
		row.Status, row.Attempts, row.LeaseFence, row.LeaseUntil, row.LeaseEpoch = StatusSending, attempts, row.LeaseFence+1, &lease, lease.Unix()
		return nil
	})
	return row, err
}

func deliver(ctx context.Context, row models.OutboundQueue) error {
	handlers.RLock()
	fn := handlers.external
	handlers.RUnlock()
	if fn == nil {
		return errors.New("external delivery handler is unavailable")
	}
	pctx := &pcontext.Context{Context: ctx, UserID: row.UserID}
	return fn(pctx, row.MailFrom, row.RawData, row.RcptTo)
}

func requeueCancelled(row models.OutboundQueue, now time.Time, counted bool) {
	attempts := row.Attempts
	if counted {
		attempts = max(0, attempts-1)
	}
	_, err := db.Instance.Table(&models.OutboundQueue{}).ID(row.ID).Where("status=? AND lease_fence=?", StatusSending, row.LeaseFence).NoAutoTime().Update(map[string]any{"status": StatusPending, "attempts": attempts, "lease_until": nil, "lease_epoch": 0, "updated": queueDBTime(now)})
	if err != nil {
		log.Errorf("requeue cancelled delivery %d: %v", row.ID, err)
	}
}

func handleSuccess(row models.OutboundQueue) {
	handleSuccessAt(row, time.Now(), func() {})
}

func handleSuccessAt(row models.OutboundQueue, now time.Time, committed func()) {
	n, err := db.Instance.Table(&models.OutboundQueue{}).ID(row.ID).Where("status=? AND lease_fence=?", StatusSending, row.LeaseFence).NoAutoTime().Update(map[string]any{
		"status": StatusSent, "lease_until": nil, "lease_epoch": 0, "last_error": "", "rate_limit_attempts": 0, "updated": queueDBTime(now),
	})
	if err != nil {
		log.Errorf("mark outbound queue %d sent failed: %v", row.ID, err)
		return
	}
	if n > 0 {
		committed()
		updateParent(row, false)
	}
}

func handleFailure(ctx context.Context, row models.OutboundQueue, deliveryErr error) {
	handleFailureAt(ctx, row, deliveryErr, time.Now(), retryJitter, false, func(time.Duration) {})
}

func ordinaryRetryDelay(attempts int) time.Duration {
	return retryDelays[min(max(0, attempts-1), len(retryDelays)-1)]
}

func handleFailureAt(ctx context.Context, row models.OutboundQueue, deliveryErr error, now time.Time, jitter func(time.Duration) time.Duration, expired bool, committed func(time.Duration)) {
	final := permanentError(deliveryErr) || row.Attempts >= row.MaxAttempts
	status := StatusPending
	next := now.Add(ordinaryRetryDelay(row.Attempts))
	limitedAttempts := 0
	var cooldown time.Duration
	if expired {
		final, next = true, now
	} else if pmailsmtp.IsRateLimited(deliveryErr) {
		// The claim counts a provisional attempt. An explicit SMTP throttle
		// uses its own retry budget, including when this reply arrives at expiry.
		row.Attempts = max(0, row.Attempts-1)
		limitedAttempts = min(max(0, row.RateLimitAttempts)+1, len(rateLimitDelays))
		base := rateLimitDelays[limitedAttempts-1]
		cooldown = base + jitter(base)
		deadline := row.Created.Add(rateLimitLifetime)
		final = !now.Before(deadline)
		next = now.Add(cooldown)
		if next.After(deadline) {
			next = deadline
			if now.After(deadline) {
				next = now
			}
		}
	}
	if final {
		status, limitedAttempts = StatusFailed, 0
	}
	n, err := db.Instance.Table(&models.OutboundQueue{}).ID(row.ID).Where("status=? AND lease_fence=?", StatusSending, row.LeaseFence).NoAutoTime().Update(map[string]any{
		"status": status, "attempts": row.Attempts, "next_retry_at": queueDBTime(next), "last_error": deliveryErr.Error(), "lease_until": nil, "lease_epoch": 0, "rate_limit_attempts": limitedAttempts, "updated": queueDBTime(now),
	})
	if err != nil {
		log.Errorf("mark outbound queue %d failure failed: %v", row.ID, err)
		return
	}
	if n == 0 {
		return
	}
	committed(cooldown)
	if final {
		row.LastError = deliveryErr.Error()
		updateParent(row, true)
		handlers.RLock()
		bounce := handlers.bounce
		handlers.RUnlock()
		if bounce != nil && row.UserID > 0 {
			if ShouldSuppressBounce(row) {
				log.WithContext(ctx).Infof("suppress bounce for queue=%d: source is empty, daemon, or automatic", row.ID)
			} else {
				bounce(&pcontext.Context{UserID: row.UserID}, row)
			}
		}
	}
}

func permanentError(err error) bool {
	var te *textproto.Error
	if errors.As(err, &te) {
		return te.Code >= 500 && te.Code <= 599
	}
	var se *smtp.SMTPError
	if errors.As(err, &se) {
		return se.Code >= 500 && se.Code <= 599
	}
	var de *net.DNSError
	return errors.As(err, &de) && de.IsNotFound
}

func parentReconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			maintenance.Work(ctx, func(ctx context.Context) {
				var parents []models.UserEmail
				if err := db.Instance.Context(ctx).Where("status=?", consts.EmailStatusDeliveryPending).Limit(200).Find(&parents); err != nil {
					log.Errorf("queue parent reconciliation scan failed: %v", err)
					return
				}
				for _, parent := range parents {
					if ctx.Err() != nil {
						return
					}
					if err := ReconcileParent(parent.EmailID, parent.UserID); err != nil {
						log.Errorf("queue parent reconciliation email=%d user=%d failed: %v", parent.EmailID, parent.UserID, err)
					}
				}
			})
		}
	}
}

// ReconcileParent is idempotent and can safely run before or after queue workers
// finish. It only changes the sender's pending user_email relation.
func ReconcileParent(emailID, userID int) error {
	var email models.Email
	found, err := db.Instance.ID(emailID).Get(&email)
	if err != nil || !found {
		return err
	}
	pending, err := db.Instance.Where("email_id=? AND status IN (?,?)", emailID, StatusPending, StatusSending).Count(&models.OutboundQueue{})
	if err != nil {
		return err
	}
	status := int8(consts.EmailStatusSent)
	// This marker is written while an SMTP submission is still in flight so
	// crash recovery can distinguish an unfinished audit from a normal send.
	// It is not a delivery failure and must not turn a fully delivered parent
	// into status=failed once all queue children are sent.
	const pendingAuditPlaceholder = "delivery result pending; outcome unknown after interruption"
	errorText := email.Error.String
	if strings.TrimSpace(errorText) == pendingAuditPlaceholder {
		errorText = ""
	}
	if pending > 0 {
		status = consts.EmailStatusDeliveryPending
		if email.Error.Valid && strings.TrimSpace(email.Error.String) == pendingAuditPlaceholder {
			errorText = email.Error.String
		}
	} else {
		var failed []models.OutboundQueue
		if err := db.Instance.Where("email_id=? AND status=?", emailID, StatusFailed).Find(&failed); err != nil {
			return err
		}
		if len(failed) > 0 || strings.TrimSpace(errorText) != "" {
			status = consts.EmailStatusFail
			parts := make([]string, 0, len(failed)+1)
			if strings.TrimSpace(errorText) != "" {
				parts = append(parts, errorText)
			}
			for _, row := range failed {
				if strings.TrimSpace(row.LastError) != "" {
					parts = append(parts, row.RcptTo+": "+row.LastError)
				}
			}
			errorText = strings.Join(parts, "; ")
		}
	}
	// Parent email and the sender's mailbox relation are one audit state.
	// Keep both updates in db.Transaction so SQLite BUSY/LOCKED retries the
	// whole pair and a trigger/constraint failure rolls both changes back.
	var nullableError any
	if strings.TrimSpace(errorText) != "" {
		nullableError = errorText
	}
	return db.Transaction(db.Instance, func(tx *xorm.Session) error {
		if _, err := tx.Table(&models.Email{}).ID(emailID).Cols("status", "error").Update(map[string]interface{}{"status": status, "error": nullableError}); err != nil {
			return err
		}
		if _, err := tx.Table(&models.UserEmail{}).Where("email_id=? AND user_id=? AND status=?", emailID, userID, consts.EmailStatusDeliveryPending).Cols("status").Update(map[string]interface{}{"status": status}); err != nil {
			return err
		}
		return nil
	})
}

func updateParent(row models.OutboundQueue, failed bool) {
	if row.Kind != KindSend || row.EmailID == nil {
		return
	}
	if failed && strings.TrimSpace(row.LastError) != "" {
		if _, err := db.Instance.Table(&models.Email{}).ID(*row.EmailID).Cols("error").Update(map[string]interface{}{"error": row.LastError}); err != nil {
			log.Errorf("update parent email error %d failed: %v", *row.EmailID, err)
		}
	}
	if err := ReconcileParent(*row.EmailID, row.UserID); err != nil {
		log.Errorf("reconcile parent email=%d user=%d failed: %v", *row.EmailID, row.UserID, err)
	}
}

// Fingerprint is useful to diagnose duplicate queue rows without exposing raw mail.
func Fingerprint(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}
