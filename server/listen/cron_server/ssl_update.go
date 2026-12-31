package cron_server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"slices"
	"time"

	"github.com/Jinnrry/pmail/config"
	"github.com/Jinnrry/pmail/services/auth"
	"github.com/Jinnrry/pmail/services/del_email"
	"github.com/Jinnrry/pmail/services/domain"
	"github.com/Jinnrry/pmail/services/mailarchive"
	"github.com/Jinnrry/pmail/services/maintenance"
	"github.com/Jinnrry/pmail/services/queue"
	"github.com/Jinnrry/pmail/services/reportmail"
	"github.com/Jinnrry/pmail/services/setup/ssl"
	"github.com/Jinnrry/pmail/services/sitebackup"
	"github.com/Jinnrry/pmail/signal"
	log "github.com/sirupsen/logrus"
)

const (
	certificateCheckInterval = 24 * time.Hour
	certificateRetryMin      = 10 * time.Minute
	certificateRetryMax      = 6 * time.Hour
)

// Start is called for every service generation, independently of the TLS mode.
// Future scheduler workers can share its context and stop on reload or shutdown.
func Start(ctx context.Context, cfg *config.Config, active *tls.Certificate, schedule ssl.CertificateSchedule) func(context.Context) error {
	go certificateMaintenance(ctx, cfg, active, schedule)
	go auth.RunCleanup(ctx)
	archiveDone := make(chan struct{})
	go func() { defer close(archiveDone); archiveCleanup(ctx) }()
	reportDone := reportmail.Start(ctx)
	trashDone := make(chan struct{})
	go func() { defer close(trashDone); del_email.RunCleanup(ctx) }()
	queueDone := queue.Start(ctx)
	return func(wait context.Context) error {
		for _, done := range []<-chan struct{}{queueDone, trashDone, reportDone, archiveDone} {
			select {
			case <-done:
			case <-wait.Done():
				return wait.Err()
			}
		}
		return nil
	}
}

func certificateMaintenance(ctx context.Context, cfg *config.Config, active *tls.Certificate, schedule ssl.CertificateSchedule) {
	if cfg.SSLType == config.SSLTypeDisabled {
		return
	}

	for ctx.Err() == nil {
		if !maintenance.Wait(ctx) {
			return
		}
		delay, reload := certificateCheckInterval, false
		if !maintenance.Work(ctx, func(ctx context.Context) {
			current := *cfg
			current.Domain, current.Domains = domain.DefaultName(), domain.Names()
			now := time.Now()
			cert, err := ssl.ReadCertificate(&current)
			if ssl.CertificateValid(cert, now) && certificateChanged(active, cert) {
				schedule.Resume(&current, cert)
				reload = true
				return
			}
			if !ssl.CertificateValid(cert, now) && ssl.CertificateValid(active, now) {
				cert = active // A failed file read must not drop a usable active SAN.
			}
			retry, backoff := schedule.Resume(&current, cert)
			if now.Before(retry) {
				delay = retry.Sub(now)
				return
			}
			result := ssl.CheckResult{Certificate: cert}
			if ssl.Automatic(cfg) {
				result, err = ssl.MaintainCertificate(ctx, &current, cert, now)
			} else if err == nil && !ssl.CertificateValid(cert, now) {
				err = errors.New("custom TLS certificate is not currently valid")
			}
			if ctx.Err() != nil {
				return
			}
			var next time.Time
			checked := time.Now()
			backoff, delay, next = nextCertificateCheck(checked, backoff, err != nil || result.Missing)
			schedule.Record(result, err, checked, next, backoff)
			reload = result.Replaced && certificateChanged(active, result.Certificate)
			if err != nil {
				log.Warnf("TLS certificate maintenance failed; retrying in %s: %v", delay, err)
			}
		}) {
			continue
		}
		if reload && !maintenance.Default.Active() {
			requestCertificateReload(ctx)
			return
		}
		if ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func nextCertificateCheck(now time.Time, backoff time.Duration, retry bool) (time.Duration, time.Duration, time.Time) {
	if !retry {
		return 0, certificateCheckInterval, time.Time{}
	}
	delay := max(certificateRetryMin, backoff)
	return min(2*delay, certificateRetryMax), delay, now.Add(delay)
}

func certificateChanged(active, loaded *tls.Certificate) bool {
	return active == nil || !slices.EqualFunc(active.Certificate, loaded.Certificate, bytes.Equal)
}

func requestCertificateReload(ctx context.Context) {
	log.Info("TLS certificate is ready or replaced; reloading listeners")
	select {
	case signal.RestartChan <- true:
	case <-ctx.Done():
	}
}

func archiveCleanup(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		maintenance.Work(ctx, func(work context.Context) {
			now := time.Now()
			sitebackup.Jobs.Cleanup(config.ROOT_PATH, now)
			mailarchive.Jobs.Cleanup(config.ROOT_PATH, now)
			if err := reportmail.Purge(work, now); err != nil && work.Err() == nil {
				log.Warn("mail report retention cleanup failed")
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
