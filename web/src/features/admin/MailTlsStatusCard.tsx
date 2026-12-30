import { useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import dayjs from 'dayjs'
import {
  AlertTriangle,
  Clock,
  Info,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  ShieldOff,
} from 'lucide-react'
import { adminTlsApi, type AdminTlsFailure, type AdminTlsStatus } from '@/api'
import { queryKeys } from '@/hooks/useMailQueries'
import { formatMailFullTime } from '@/lib/date'
import { cn } from '@/lib/cn'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  SectionCard,
  SectionHeader,
  SectionLoadingState,
} from '@/components/settings'

const WARNING_STATES = new Set(['partial', 'failing', 'expired', 'none'])
const DANGER_STATES = new Set(['failing', 'expired'])

function computeDaysRemaining(notAfter: string | null): number | null {
  if (!notAfter) return null
  const parsed = dayjs(notAfter)
  if (!parsed.isValid()) return null
  return Math.ceil(parsed.diff(dayjs(), 'hour', true) / 24)
}

function getFailureMessage(
  item: AdminTlsFailure,
  t: (key: string, opts?: Record<string, unknown>) => string,
): { summary: string; detailText: string | null } {
  switch (item.reason) {
    case 'http_challenge':
      return {
        summary: t('admin.tls.reasons.httpChallenge'),
        detailText: null,
      }
    case 'dns':
      return {
        summary: t('admin.tls.reasons.dns'),
        detailText: null,
      }
    case 'rate_limited':
      return {
        summary: t('admin.tls.reasons.rateLimited'),
        detailText: null,
      }
    case 'other':
    default: {
      const detail = (item.detail ?? '').trim()
      return {
        summary: detail || t('admin.tls.reasons.otherFallback'),
        detailText: null,
      }
    }
  }
}

export function MailTlsStatusCard() {
  const { t, i18n } = useTranslation()

  const { data, isLoading, isError, isFetching, refetch } = useQuery({
    queryKey: queryKeys.adminTlsStatus,
    queryFn: ({ signal }) => adminTlsApi.status(signal),
    retry: false,
  })

  const state = data?.state ?? 'none'
  const isWarning = Boolean(data && WARNING_STATES.has(state))
  const isDanger = Boolean(data && DANGER_STATES.has(state))
  const isDisabled = state === 'disabled'

  const names = (data?.names ?? []).filter(Boolean)
  const failed = data?.failed ?? []
  const daysRemaining = computeDaysRemaining(data?.not_after ?? null)
  const expiryDateText =
    data?.not_after && dayjs(data.not_after).isValid()
      ? dayjs(data.not_after).format('YYYY-MM-DD')
      : null

  const badgeVariant: 'success' | 'warning' | 'danger' | 'default' =
    state === 'ok'
      ? 'success'
      : isDanger
        ? 'danger'
        : isWarning
          ? 'warning'
          : 'default'

  const stateLabelKey =
    state === 'ok' ||
    state === 'partial' ||
    state === 'failing' ||
    state === 'expired' ||
    state === 'none' ||
    state === 'disabled'
      ? `admin.tls.states.${state}`
      : 'admin.tls.states.none'

  const modeLabelKey =
    data?.mode === 'auto_http' ||
    data?.mode === 'auto_dns' ||
    data?.mode === 'custom' ||
    data?.mode === 'disabled'
      ? `admin.tls.modes.${data.mode}`
      : null

  const HeaderIcon = isDisabled
    ? ShieldOff
    : isDanger
      ? ShieldAlert
      : isWarning
        ? AlertTriangle
        : ShieldCheck

  return (
    <SectionCard
      data-tls-card="true"
      data-tls-state={data?.state ?? ''}
      className={cn(
        isDanger && 'border-[var(--danger)]/50',
        !isDanger && isWarning && 'border-[var(--warning)]/55',
      )}
    >
      <SectionHeader
        icon={HeaderIcon}
        title={t('admin.tls.title')}
        description={t('admin.tls.desc')}
        badge={
          data ? (
            <Badge variant={badgeVariant}>{t(stateLabelKey)}</Badge>
          ) : undefined
        }
        action={
          <Button
            type="button"
            variant="outline"
            size="xs"
            disabled={isFetching}
            onClick={() => void refetch()}
          >
            <RefreshCw className={cn('h-3.5 w-3.5', isFetching && 'animate-spin')} />
            {t('common.refresh')}
          </Button>
        }
      />

      {isLoading ? (
        <SectionLoadingState rows={2} rowHeight="h-12" />
      ) : isError || !data ? (
        <div
          role="alert"
          className="flex flex-col gap-3 rounded-[var(--radius-md)] border border-[var(--danger)]/35 bg-[var(--danger-soft)]/60 px-4 py-3.5 sm:flex-row sm:items-center sm:justify-between"
        >
          <div className="flex items-start gap-2.5 text-[12.5px] text-[var(--danger)]">
            <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0" />
            <span>{t('admin.tls.loadError')}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="xs"
            className="shrink-0 self-start sm:self-auto"
            onClick={() => void refetch()}
          >
            <RefreshCw className="h-3.5 w-3.5" />
            {t('common.retry')}
          </Button>
        </div>
      ) : isDisabled ? (
        <div className="flex items-start gap-2.5 rounded-[var(--radius-md)] border border-[var(--border-hairline)] bg-[var(--surface-subtle)]/55 px-3.5 py-3 text-[12.5px] text-[var(--ink-secondary)]">
          <Info className="mt-0.5 h-4 w-4 shrink-0 text-[var(--ink-muted)]" />
          <span>{t('admin.tls.disabledHint')}</span>
        </div>
      ) : (
        <TlsStatusBody
          data={data}
          names={names}
          failed={failed}
          modeLabel={modeLabelKey ? t(modeLabelKey) : null}
          expiryDateText={expiryDateText}
          daysRemaining={daysRemaining}
          isWarning={isWarning}
          isDanger={isDanger}
          lang={i18n.language}
        />
      )}
    </SectionCard>
  )
}

function TlsStatusBody({
  data,
  names,
  failed,
  modeLabel,
  expiryDateText,
  daysRemaining,
  isWarning,
  isDanger,
  lang,
}: {
  data: AdminTlsStatus
  names: string[]
  failed: AdminTlsFailure[]
  modeLabel: string | null
  expiryDateText: string | null
  daysRemaining: number | null
  isWarning: boolean
  isDanger: boolean
  lang: string
}) {
  const { t } = useTranslation()

  const remainingText =
    daysRemaining === null
      ? null
      : daysRemaining < 0
        ? t('admin.tls.expiredDaysAgo', { days: Math.abs(daysRemaining) })
        : daysRemaining === 0
          ? t('admin.tls.expiresToday')
          : t('admin.tls.daysRemaining', { days: daysRemaining })

  const warningBannerKey =
    data.state === 'partial'
      ? 'admin.tls.banners.partial'
      : data.state === 'failing'
        ? 'admin.tls.banners.failing'
        : data.state === 'expired'
          ? 'admin.tls.banners.expired'
          : data.state === 'none'
            ? 'admin.tls.banners.none'
            : null

  return (
    <div className="space-y-3.5">
      {isWarning && warningBannerKey && (
        <div
          role="alert"
          className={cn(
            'flex items-start gap-2.5 rounded-[var(--radius-md)] border px-3.5 py-2.5 text-[12.5px]',
            isDanger
              ? 'border-[var(--danger)]/40 bg-[var(--danger-soft)] text-[var(--danger)]'
              : 'border-[var(--warning)]/45 bg-[var(--warning-soft)] text-[var(--ink-primary)]',
          )}
        >
          {isDanger ? (
            <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-[var(--danger)]" />
          ) : (
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-[var(--warning)]" />
          )}
          <span className="min-w-0 break-words">{t(warningBannerKey)}</span>
        </div>
      )}

      {/* Key metadata row: expiry, mode, next retry */}
      <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
        <div className="min-w-0 rounded-[var(--radius-md)] border border-[var(--border-hairline)] bg-[var(--surface-subtle)]/45 px-3.5 py-2.5">
          <div className="text-[11.5px] text-[var(--ink-muted)]">{t('admin.tls.expiryLabel')}</div>
          <div className="mt-1 flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
            {expiryDateText ? (
              <>
                <span className="font-mono text-[13px] font-semibold text-[var(--ink-primary)]">
                  {expiryDateText}
                </span>
                {remainingText && (
                  <span
                    className={cn(
                      'text-[12px] font-medium',
                      daysRemaining !== null && daysRemaining <= 14
                        ? 'text-[var(--danger)]'
                        : daysRemaining !== null && daysRemaining <= 30
                          ? 'text-[var(--warning)]'
                          : 'text-[var(--success)]',
                    )}
                  >
                    {remainingText}
                  </span>
                )}
              </>
            ) : (
              <span className="text-[12.5px] text-[var(--ink-muted)]">
                {t('admin.tls.noExpiry')}
              </span>
            )}
          </div>
        </div>

        {modeLabel && (
          <div className="min-w-0 rounded-[var(--radius-md)] border border-[var(--border-hairline)] bg-[var(--surface-subtle)]/45 px-3.5 py-2.5">
            <div className="text-[11.5px] text-[var(--ink-muted)]">{t('admin.tls.modeLabel')}</div>
            <div className="mt-1 text-[13px] font-medium text-[var(--ink-primary)]">
              {modeLabel}
            </div>
          </div>
        )}

        {data.next_retry_at && (
          <div className="min-w-0 rounded-[var(--radius-md)] border border-[var(--border-hairline)] bg-[var(--surface-subtle)]/45 px-3.5 py-2.5">
            <div className="flex items-center gap-1 text-[11.5px] text-[var(--ink-muted)]">
              <Clock className="h-3 w-3 shrink-0" />
              <span>{t('admin.tls.nextRetryLabel')}</span>
            </div>
            <div className="mt-1 font-mono text-[12.5px] font-medium text-[var(--ink-primary)]">
              {formatMailFullTime(data.next_retry_at, lang)}
            </div>
          </div>
        )}
      </div>

      {/* Covered certificate hostnames */}
      {names.length > 0 && (
        <div className="space-y-1.5">
          <div className="text-[12px] font-medium text-[var(--ink-secondary)]">
            {t('admin.tls.namesLabel')}
          </div>
          <div className="flex flex-wrap gap-1.5">
            {names.map((host) => (
              <span
                key={host}
                className="max-w-full break-all rounded-[var(--radius-sm)] border border-[var(--border-hairline)] bg-[var(--surface-subtle)] px-2 py-0.5 font-mono text-[12px] text-[var(--ink-primary)]"
              >
                {host}
              </span>
            ))}
          </div>
        </div>
      )}

      {/* Failed hostnames & actionable reasons */}
      {failed.length > 0 && (
        <div className="space-y-2">
          <div className="text-[12px] font-medium text-[var(--danger)]">
            {t('admin.tls.failedLabel', { count: failed.length })}
          </div>
          <ul className="space-y-2">
            {failed.map((item, idx) => {
              const { summary } = getFailureMessage(item, t)
              return (
                <li
                  key={`${item.name}-${idx}`}
                  data-tls-failed-host={item.name}
                  className="min-w-0 space-y-1 rounded-[var(--radius-md)] border border-[var(--danger)]/35 bg-[var(--danger-soft)]/50 px-3.5 py-2.5"
                >
                  <div className="break-all font-mono text-[12.5px] font-semibold text-[var(--ink-primary)]">
                    {item.name}
                  </div>
                  <p className="whitespace-pre-wrap break-words [overflow-wrap:anywhere] text-[12.5px] leading-relaxed text-[var(--ink-secondary)]">
                    {summary}
                  </p>
                </li>
              )
            })}
          </ul>
        </div>
      )}

      {data.checked_at && (
        <div className="text-[11.5px] text-[var(--ink-muted)]">
          {t('admin.tls.checkedAt', { time: formatMailFullTime(data.checked_at, lang) })}
        </div>
      )}
    </div>
  )
}
