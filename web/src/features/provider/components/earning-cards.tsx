/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { CalendarDays, Coins, Percent } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { StatCard } from '@/features/dashboard/components/ui/stat-card'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber, formatPercent, formatQuota } from '@/lib/format'

import type { ProviderEarningSummary } from '../types'

type EarningCardsProps = {
  summary?: ProviderEarningSummary
  loading: boolean
  error: boolean
}

// Today's and all-time earnings plus the share the provider receives.
export function EarningCards(props: EarningCardsProps) {
  const { t, i18n } = useTranslation()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const today = props.summary?.since
  const total = props.summary?.total
  return (
    <div className='grid gap-3 sm:grid-cols-3'>
      <StatCard
        title={t('Earned today')}
        value={formatQuota(today?.quota ?? 0)}
        description={t('Since midnight, your local time')}
        icon={CalendarDays}
        tone='accent-1'
        loading={props.loading}
        error={props.error}
        details={[
          {
            label: t('Requests'),
            value: formatNumber(today?.requests ?? 0, locale),
          },
          {
            label: t('Tokens'),
            value: formatNumber(today?.tokens ?? 0, locale),
          },
        ]}
      />
      <StatCard
        title={t('Total earned')}
        value={formatQuota(total?.quota ?? 0)}
        description={t('All requests your nodes served')}
        icon={Coins}
        tone='accent-2'
        loading={props.loading}
        error={props.error}
        details={[
          {
            label: t('Requests'),
            value: formatNumber(total?.requests ?? 0, locale),
          },
          {
            label: t('Customers paid'),
            value: formatQuota(total?.customer_quota ?? 0),
          },
        ]}
      />
      <StatCard
        title={t('Your share')}
        value={formatPercent((props.summary?.revenue_share ?? 0) * 100)}
        description={t('Of what customers pay for requests your nodes serve')}
        icon={Percent}
        tone='accent-3'
        loading={props.loading}
        error={props.error}
      />
    </div>
  )
}
